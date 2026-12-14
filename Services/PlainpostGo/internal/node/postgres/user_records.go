package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ApplyUserRecordWrite stores one put or delete under the next revision of
// its scope: the account's (member records) or the tenant's (tenant records,
// written by account). An exact retry of an operation ID returns its first
// result; a reused ID with a different request is userrecord.ErrConflict. A
// write whose expected revision is not the record's changes nothing and
// answers a *userrecord.RevisionConflict with the stored record.
func (r *Repository) ApplyUserRecordWrite(ctx context.Context, account identity.AccountID, write userrecord.Write) (userrecord.Record, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return userrecord.Record{}, userrecord.ErrInvalid
	}
	if err := write.Validate(); err != nil {
		return userrecord.Record{}, err
	}
	var result userrecord.Record
	err := r.transact(ctx, func(tx pgx.Tx) error {
		var err error
		result, err = r.applyUserRecordWrite(ctx, tx, account, write)
		return err
	})
	if err != nil {
		var stale *userrecord.RevisionConflict
		if errors.As(err, &stale) {
			return userrecord.Record{}, stale
		}
		if errors.Is(err, userrecord.ErrConflict) || errors.Is(err, userrecord.ErrDeparted) {
			return userrecord.Record{}, err
		}
		return userrecord.Record{}, err
	}
	return result, nil
}

// UserRecordChanges pages every record (tombstones included) whose revision
// is after since, oldest first. A cursor ahead of the head means the device
// last synced with a different database (a restore); it must start over.
//
// A record whose payload does not open fails the whole page, a corrupt one
// (contentseal.ErrCorrupt) included, unlike the rule and notification queues
// that skip one: the device's cursor would move past a skipped record for
// good, and it would never sync that record again.
func (r *Repository) UserRecordChanges(ctx context.Context, account identity.AccountID, since uint64, limit int) (userrecord.Page, error) {
	if r == nil || r.pool == nil || account.IsZero() || limit < 1 || limit > userrecord.MaxPageSize || since > 1<<62 {
		return userrecord.Page{}, userrecord.ErrInvalid
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return userrecord.Page{}, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	var head int64
	if err := tx.QueryRow(ctx, "SELECT revision FROM node_user_record_heads WHERE account_id=$1", account.String()).Scan(&head); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return userrecord.Page{}, normalizeNodeError(err)
	}
	generation, err := readRestoreGeneration(ctx, tx)
	if err != nil {
		return userrecord.Page{}, err
	}
	if since > uint64(head) {
		return userrecord.Page{}, userrecord.ErrStaleCursor
	}
	rows, err := tx.Query(ctx, "SELECT kind,record_id,revision,payload,payload_sealed,deleted,updated_at FROM node_user_records WHERE account_id=$1 AND revision>$2 ORDER BY revision LIMIT $3", account.String(), int64(since), limit+1)
	if err != nil {
		return userrecord.Page{}, normalizeNodeError(err)
	}
	records, err := r.scanUserRecords(ctx, account, rows)
	if err != nil {
		return userrecord.Page{}, err
	}
	page := userrecord.Page{Records: records, Revision: uint64(head), Generation: generation}
	if len(records) > limit {
		page.Records, page.More = records[:limit], true
		page.Revision = records[limit-1].Revision
	}
	if page.Records == nil {
		page.Records = []userrecord.Record{}
	}
	return page, nil
}

// readRestoreGeneration is the database's restore generation as tx sees it (0 before the first restore): a
// changes page carries it, so a device notices a cursor it read before a restore (issue #84).
func readRestoreGeneration(ctx context.Context, tx pgx.Tx) (uint64, error) {
	var generation int64
	if err := tx.QueryRow(ctx, "SELECT COALESCE((SELECT generation FROM node_restore_generation),0)").Scan(&generation); err != nil {
		return 0, normalizeNodeError(err)
	}
	return uint64(generation), nil
}

// UserRecordQuerier is satisfied by pgx.Tx, so Node features can read records
// inside their own transaction (the rules evaluator runs in the ingest commit).
type UserRecordQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// userRecordsOfKind lists the live (not deleted) records of one kind through q.
func (r *Repository) userRecordsOfKind(ctx context.Context, q UserRecordQuerier, account identity.AccountID, kind string) ([]userrecord.Record, error) {
	if q == nil || account.IsZero() || !userrecord.ValidKind(kind) {
		return nil, userrecord.ErrInvalid
	}
	rows, err := q.Query(ctx, "SELECT kind,record_id,revision,payload,payload_sealed,deleted,updated_at FROM node_user_records WHERE account_id=$1 AND kind=$2 AND NOT deleted ORDER BY record_id", account.String(), kind)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	return r.scanUserRecords(ctx, account, rows)
}

// UserRecordsOfKind lists the live (not deleted) records of one kind.
func (r *Repository) UserRecordsOfKind(ctx context.Context, account identity.AccountID, kind string) ([]userrecord.Record, error) {
	if r == nil || r.pool == nil {
		return nil, userrecord.ErrInvalid
	}
	return r.userRecordsOfKind(ctx, r.pool, account, kind)
}

// scanUserRecords reads rows of (kind, record_id, revision, payload,
// payload_sealed, deleted, updated_at). Payloads are opened after the rows
// are closed, so a key lookup never waits on the connection the rows hold.
func (r *Repository) scanUserRecords(ctx context.Context, account identity.AccountID, rows pgx.Rows) ([]userrecord.Record, error) {
	return r.scanUserRecordsBounded(ctx, account, rows, -1)
}

// scanUserRecordsBounded is scanUserRecords that stops with ErrDataExportTooLarge, before
// reading further rows or opening anything, once the plaintext payload bytes of the rows read
// pass maxBytes (negative is unbounded). A sealed payload's plaintext is its length minus
// contentseal.Overhead.
func (r *Repository) scanUserRecordsBounded(ctx context.Context, account identity.AccountID, rows pgx.Rows, maxBytes int) ([]userrecord.Record, error) {
	defer rows.Close()
	total := 0
	var records []userrecord.Record
	var sealed [][]byte
	for rows.Next() {
		var record userrecord.Record
		var revision int64
		var updated time.Time
		var payloadSealed []byte
		if err := rows.Scan(&record.Kind, &record.RecordID, &revision, &record.Payload, &payloadSealed, &record.Deleted, &updated); err != nil {
			return nil, normalizeNodeError(err)
		}
		record.Revision, record.UpdatedAt = uint64(revision), updated.UTC()
		if maxBytes >= 0 && !record.Deleted {
			if len(payloadSealed) > 0 {
				total += max(len(payloadSealed)-contentseal.Overhead, 0)
			} else {
				total += len(record.Payload)
			}
			if total > maxBytes {
				return nil, ErrDataExportTooLarge
			}
		}
		records = append(records, record)
		sealed = append(sealed, payloadSealed)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	rows.Close()
	for i := range records {
		if records[i].Deleted {
			records[i].Payload = nil
			continue
		}
		payload, err := r.openBytes(ctx, contentseal.UserRecordPayload, userRecordRow(account.String(), records[i].Kind, records[i].RecordID), records[i].Payload, sealed[i])
		if err != nil {
			return nil, err
		}
		records[i].Payload = payload
	}
	return records, nil
}

// applyUserRecordWrite is ApplyUserRecordWrite in the caller's transaction.
func (r *Repository) applyUserRecordWrite(ctx context.Context, tx pgx.Tx, account identity.AccountID, write userrecord.Write) (userrecord.Record, error) {
	if write.Tenant() {
		return r.applyTenantRecordWrite(ctx, tx, account, write)
	}
	digest := write.Digest()
	if _, err := tx.Exec(ctx, "INSERT INTO node_user_record_heads(account_id) VALUES($1) ON CONFLICT DO NOTHING", account.String()); err != nil {
		return userrecord.Record{}, err
	}
	var head int64
	if err := tx.QueryRow(ctx, "SELECT revision FROM node_user_record_heads WHERE account_id=$1 FOR UPDATE", account.String()).Scan(&head); err != nil {
		return userrecord.Record{}, err
	}
	if err := r.refuseDepartedWriter(ctx, tx, account, write.Person, userrecord.ErrDeparted); err != nil {
		return userrecord.Record{}, err
	}
	var storedDigest []byte
	var storedKind, storedID string
	var storedRevision int64
	var storedDeleted bool
	err := tx.QueryRow(ctx, "SELECT request_digest,kind,record_id,result_revision,result_deleted FROM node_user_record_operations WHERE account_id=$1 AND operation_id=$2", account.String(), write.OperationID).Scan(&storedDigest, &storedKind, &storedID, &storedRevision, &storedDeleted)
	if err == nil {
		if !bytes.Equal(storedDigest, digest[:]) {
			return userrecord.Record{}, userrecord.ErrConflict
		}
		return userrecord.Record{Kind: storedKind, RecordID: storedID, Revision: uint64(storedRevision), Deleted: storedDeleted}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return userrecord.Record{}, err
	}
	if write.ExpectedRevision != nil {
		current, err := r.storedUserRecord(ctx, tx, account, write.Kind, write.RecordID)
		if err != nil {
			return userrecord.Record{}, err
		}
		if err := revisionConflict(write, current); err != nil {
			return userrecord.Record{}, err
		}
	}
	next := head + 1
	var sealed []byte
	if !write.Deleting() {
		if sealed, err = r.sealBytes(ctx, contentseal.UserRecordPayload, userRecordRow(account.String(), write.Kind, write.RecordID), write.Payload); err != nil {
			return userrecord.Record{}, err
		}
	}
	var person any
	if write.Person != "" {
		person = write.Person
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_user_records(account_id,kind,record_id,revision,payload,payload_sealed,deleted,updated_by_device,updated_by_person) VALUES($1,$2,$3,$4,NULL,$5,$6,$7,$8)
		ON CONFLICT(tenant_id,account_id,kind,record_id) DO UPDATE SET revision=EXCLUDED.revision,payload=NULL,payload_sealed=EXCLUDED.payload_sealed,deleted=EXCLUDED.deleted,updated_at=clock_timestamp(),updated_by_device=EXCLUDED.updated_by_device,updated_by_person=EXCLUDED.updated_by_person`,
		account.String(), write.Kind, write.RecordID, next, sealed, write.Deleting(), write.Device.String(), person); err != nil {
		return userrecord.Record{}, err
	}
	if _, err := tx.Exec(ctx, "UPDATE node_user_record_heads SET revision=$2 WHERE account_id=$1", account.String(), next); err != nil {
		return userrecord.Record{}, err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO node_user_record_operations(account_id,operation_id,request_digest,kind,record_id,result_revision,result_deleted) VALUES($1,$2,$3,$4,$5,$6,$7)", account.String(), write.OperationID, digest[:], write.Kind, write.RecordID, next, write.Deleting()); err != nil {
		return userrecord.Record{}, err
	}
	result := userrecord.Record{Kind: write.Kind, RecordID: write.RecordID, Revision: uint64(next), Payload: append([]byte(nil), write.Payload...), Deleted: write.Deleting()}
	if write.Deleting() {
		result.Payload = nil
	}
	return result, nil
}

// storedUserRecord reads one member record, opened, tombstones included, in
// tx; nil when the account holds none.
func (r *Repository) storedUserRecord(ctx context.Context, tx pgx.Tx, account identity.AccountID, kind, recordID string) (*userrecord.Record, error) {
	rows, err := tx.Query(ctx, "SELECT kind,record_id,revision,payload,payload_sealed,deleted,updated_at FROM node_user_records WHERE account_id=$1 AND kind=$2 AND record_id=$3",
		account.String(), kind, recordID)
	if err != nil {
		return nil, err
	}
	records, err := r.scanUserRecords(ctx, account, rows)
	if err != nil || len(records) == 0 {
		return nil, err
	}
	return &records[0], nil
}

// revisionConflict is the compare-and-set: nil when write may go ahead over
// current (nil: no record, revision 0), else the conflict carrying current.
func revisionConflict(write userrecord.Write, current *userrecord.Record) error {
	revision := uint64(0)
	if current != nil {
		revision = current.Revision
	}
	if write.Expects(revision) {
		return nil
	}
	return &userrecord.RevisionConflict{Current: current}
}

// WriteReminderReturn writes a snooze's reminder_return.v1, in a savepoint of the caller's
// transaction, as this Node: the client API refuses this kind from devices. One record per job. A
// failure leaves the caller's transaction usable.
func (r *Repository) WriteReminderReturn(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string, payload []byte, node identity.DeviceID) error {
	if tx == nil || account.IsZero() {
		return userrecord.ErrInvalid
	}
	write := userrecord.Write{OperationID: reminderRecordOperation("return", userrecord.KindReminderReturn, jobID, 0), Kind: userrecord.KindReminderReturn, RecordID: jobID, Payload: payload, Device: node}
	if err := write.Validate(); err != nil {
		return err
	}
	savepoint, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if _, err := r.applyUserRecordWrite(ctx, savepoint, account, write); err != nil {
		_ = savepoint.Rollback(ctx)
		return err
	}
	return savepoint.Commit(ctx)
}

// reminderRecordOperation is an operation ID within the spelling's 128 characters however long
// the record ID is.
func reminderRecordOperation(action, kind, recordID string, revision uint64) string {
	digest := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%d", action, kind, recordID, revision))
	return "reminder-" + action + "-" + hex.EncodeToString(digest[:16])
}

// tombstoneExpiredReminderRecords ends at most limit live reminder records last changed before
// cutoff, each a delete under a new revision so devices hear, keeping the record's author. One
// short transaction per record, and an account's records wait on its revision head anyway. The
// candidates are read outside those transactions, so each record is ended only while it is still
// the expired version the read found (tombstoneReminderRecordIfExpired): a device that rewrote it
// meanwhile keeps its write. It reports how many it ended.
func (r *Repository) tombstoneExpiredReminderRecords(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	rows, err := r.pool.Query(ctx, `SELECT account_id::text,kind,record_id,revision,updated_by_device::text FROM node_user_records
		WHERE kind IN ($1,$2,$3) AND NOT deleted AND updated_at < $4 ORDER BY updated_at LIMIT $5`,
		userrecord.KindReminderReturn, userrecord.KindReminderSeen, userrecord.KindAutoDone, cutoff.UTC(), limit)
	if err != nil {
		return 0, normalizeNodeError(err)
	}
	var doomed []expiredReminderRecord
	for rows.Next() {
		var row expiredReminderRecord
		if err := rows.Scan(&row.account, &row.kind, &row.recordID, &row.revision, &row.device); err != nil {
			rows.Close()
			return 0, normalizeNodeError(err)
		}
		doomed = append(doomed, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, normalizeNodeError(err)
	}
	if afterReminderRetentionRead != nil {
		afterReminderRetentionRead()
	}
	ended := 0
	for _, row := range doomed {
		account, err := identity.ParseAccountID(row.account)
		if err != nil {
			return ended, mail.ErrConflict
		}
		device, err := identity.ParseDeviceID(row.device)
		if err != nil {
			return ended, mail.ErrConflict
		}
		tombstoned, err := r.tombstoneReminderRecordIfExpired(ctx, account, device, row, cutoff)
		if err != nil {
			return ended, err
		}
		if tombstoned {
			ended++
		}
	}
	return ended, nil
}

// expiredReminderRecord is one candidate tombstoneExpiredReminderRecords read.
type expiredReminderRecord struct {
	account, kind, recordID, device string
	revision                        int64
}

// afterReminderRetentionRead, set only by tests, runs between the candidate read and the first
// tombstone, where a device's write races retention.
var afterReminderRetentionRead func()

// tombstoneReminderRecordIfExpired ends row's record in one transaction, but only when, under the
// account's revision head lock, the record is still live at row's revision and last changed before
// cutoff. Otherwise it changes nothing and reports false: a device rewrote the record after the
// candidate read, and that write stands.
func (r *Repository) tombstoneReminderRecordIfExpired(ctx context.Context, account identity.AccountID, device identity.DeviceID, row expiredReminderRecord, cutoff time.Time) (bool, error) {
	write := userrecord.Write{
		OperationID: reminderRecordOperation("retention", row.kind, row.recordID, uint64(row.revision)),
		Kind:        row.kind, RecordID: row.recordID, Device: device,
	}
	if err := write.Validate(); err != nil {
		return false, err
	}
	tombstoned := false
	err := r.transact(ctx, func(tx pgx.Tx) error {
		tombstoned = false
		if _, err := tx.Exec(ctx, "INSERT INTO node_user_record_heads(account_id) VALUES($1) ON CONFLICT DO NOTHING", account.String()); err != nil {
			return err
		}
		// The head lock orders this check before any write to the account's records.
		if _, err := tx.Exec(ctx, "SELECT revision FROM node_user_record_heads WHERE account_id=$1 FOR UPDATE", account.String()); err != nil {
			return err
		}
		var current bool
		err := tx.QueryRow(ctx, `SELECT revision=$4 AND NOT deleted AND updated_at < $5 FROM node_user_records
			WHERE account_id=$1 AND kind=$2 AND record_id=$3`, account.String(), row.kind, row.recordID, row.revision, cutoff.UTC()).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !current {
			return nil
		}
		if _, err := r.applyUserRecordWrite(ctx, tx, account, write); err != nil {
			return err
		}
		tombstoned = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return tombstoned, nil
}

var _ notification.DeviceFilterSource = (*Repository)(nil)

// NotificationFilterRecord reads device's own notification_filter.v1 record,
// opened: the one whose record ID is the device's ID. A record some other
// device wrote under that ID reads as none (a device sets only its own filter),
// so the producer alerts as if there were no filter.
func (r *Repository) NotificationFilterRecord(ctx context.Context, account identity.AccountID, device identity.DeviceID) ([]byte, bool, error) {
	if r == nil || r.pool == nil || account.IsZero() || device.IsZero() {
		return nil, false, userrecord.ErrInvalid
	}
	recordID := device.String()
	var payload, sealed []byte
	var author string
	err := r.pool.QueryRow(ctx, `SELECT payload,payload_sealed,updated_by_device::text FROM node_user_records WHERE account_id=$1 AND kind=$2 AND record_id=$3 AND NOT deleted`,
		account.String(), userrecord.KindNotificationFilter, recordID).Scan(&payload, &sealed, &author)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, normalizeNodeError(err)
	}
	if author != recordID {
		return nil, false, nil
	}
	payload, err = r.openBytes(ctx, contentseal.UserRecordPayload, userRecordRow(account.String(), userrecord.KindNotificationFilter, recordID), payload, sealed)
	if err != nil {
		return nil, false, err
	}
	return payload, true, nil
}
