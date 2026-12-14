package postgres

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Tenant-scope user records (0105): node_user_records' semantics over the
// tenant's own revision sequence. Every statement names the context's tenant
// (plainpost_current_tenant()) besides the row-level policy that enforces it.

// tenantRecordRow is the row key of node_tenant_records.
func tenantRecordRow(kind, recordID string) contentseal.RowKey {
	return contentseal.Row(kind, recordID)
}

// applyTenantRecordWrite is ApplyUserRecordWrite for a tenant-scope write, by
// account's device, in the caller's transaction. The head row lock orders
// every write to the tenant's records.
func (r *Repository) applyTenantRecordWrite(ctx context.Context, tx pgx.Tx, account identity.AccountID, write userrecord.Write) (userrecord.Record, error) {
	digest := write.Digest()
	if _, err := tx.Exec(ctx, "INSERT INTO node_tenant_record_heads DEFAULT VALUES ON CONFLICT DO NOTHING"); err != nil {
		return userrecord.Record{}, err
	}
	var head int64
	if err := tx.QueryRow(ctx, "SELECT revision FROM node_tenant_record_heads WHERE tenant_id=plainpost_current_tenant() FOR UPDATE").Scan(&head); err != nil {
		return userrecord.Record{}, err
	}
	var storedDigest []byte
	var storedKind, storedID string
	var storedRevision int64
	var storedDeleted bool
	err := tx.QueryRow(ctx, `SELECT request_digest,kind,record_id,result_revision,result_deleted FROM node_tenant_record_operations
		WHERE tenant_id=plainpost_current_tenant() AND account_id=$1 AND operation_id=$2`, account.String(), write.OperationID).
		Scan(&storedDigest, &storedKind, &storedID, &storedRevision, &storedDeleted)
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
		current, err := r.storedTenantRecord(ctx, tx, write.Kind, write.RecordID)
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
		if sealed, err = r.sealBytes(ctx, contentseal.TenantRecordPayload, tenantRecordRow(write.Kind, write.RecordID), write.Payload); err != nil {
			return userrecord.Record{}, err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_tenant_records(kind,record_id,revision,payload,payload_sealed,deleted,updated_by_account,updated_by_device) VALUES($1,$2,$3,NULL,$4,$5,$6,$7)
		ON CONFLICT(tenant_id,kind,record_id) DO UPDATE SET revision=EXCLUDED.revision,payload_sealed=EXCLUDED.payload_sealed,deleted=EXCLUDED.deleted,updated_at=clock_timestamp(),
		updated_by_account=EXCLUDED.updated_by_account,updated_by_device=EXCLUDED.updated_by_device`,
		write.Kind, write.RecordID, next, sealed, write.Deleting(), account.String(), write.Device.String()); err != nil {
		return userrecord.Record{}, err
	}
	if _, err := tx.Exec(ctx, "UPDATE node_tenant_record_heads SET revision=$1 WHERE tenant_id=plainpost_current_tenant()", next); err != nil {
		return userrecord.Record{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_tenant_record_operations(account_id,operation_id,request_digest,kind,record_id,result_revision,result_deleted)
		VALUES($1,$2,$3,$4,$5,$6,$7)`, account.String(), write.OperationID, digest[:], write.Kind, write.RecordID, next, write.Deleting()); err != nil {
		return userrecord.Record{}, err
	}
	result := userrecord.Record{Kind: write.Kind, RecordID: write.RecordID, Revision: uint64(next), Deleted: write.Deleting()}
	if !write.Deleting() {
		result.Payload = append([]byte(nil), write.Payload...)
	}
	return result, nil
}

// TenantRecordChanges is UserRecordChanges over the context tenant's records:
// every record (tombstones included) after since, oldest first, and the same
// stale-cursor and unopenable-payload rules.
func (r *Repository) TenantRecordChanges(ctx context.Context, since uint64, limit int) (userrecord.Page, error) {
	if r == nil || r.pool == nil || limit < 1 || limit > userrecord.MaxPageSize || since > 1<<62 {
		return userrecord.Page{}, userrecord.ErrInvalid
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return userrecord.Page{}, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	var head int64
	if err := tx.QueryRow(ctx, "SELECT revision FROM node_tenant_record_heads WHERE tenant_id=plainpost_current_tenant()").Scan(&head); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return userrecord.Page{}, normalizeNodeError(err)
	}
	generation, err := readRestoreGeneration(ctx, tx)
	if err != nil {
		return userrecord.Page{}, err
	}
	if since > uint64(head) {
		return userrecord.Page{}, userrecord.ErrStaleCursor
	}
	rows, err := tx.Query(ctx, `SELECT kind,record_id,revision,payload_sealed,deleted,updated_at FROM node_tenant_records
		WHERE tenant_id=plainpost_current_tenant() AND revision>$1 ORDER BY revision LIMIT $2`, int64(since), limit+1)
	if err != nil {
		return userrecord.Page{}, normalizeNodeError(err)
	}
	records, err := r.scanTenantRecords(ctx, rows)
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

// storedTenantRecord reads one tenant record, opened, tombstones included, in
// tx; nil when the tenant holds none.
func (r *Repository) storedTenantRecord(ctx context.Context, tx pgx.Tx, kind, recordID string) (*userrecord.Record, error) {
	rows, err := tx.Query(ctx, `SELECT kind,record_id,revision,payload_sealed,deleted,updated_at FROM node_tenant_records
		WHERE tenant_id=plainpost_current_tenant() AND kind=$1 AND record_id=$2`, kind, recordID)
	if err != nil {
		return nil, err
	}
	records, err := r.scanTenantRecords(ctx, rows)
	if err != nil || len(records) == 0 {
		return nil, err
	}
	return &records[0], nil
}

// scanTenantRecords reads rows of (kind, record_id, revision, payload_sealed,
// deleted, updated_at) and opens the payloads once the rows are closed.
func (r *Repository) scanTenantRecords(ctx context.Context, rows pgx.Rows) ([]userrecord.Record, error) {
	defer rows.Close()
	var records []userrecord.Record
	var sealed [][]byte
	for rows.Next() {
		var record userrecord.Record
		var revision int64
		var updated time.Time
		var payloadSealed []byte
		if err := rows.Scan(&record.Kind, &record.RecordID, &revision, &payloadSealed, &record.Deleted, &updated); err != nil {
			return nil, normalizeNodeError(err)
		}
		record.Revision, record.UpdatedAt = uint64(revision), updated.UTC()
		records = append(records, record)
		sealed = append(sealed, payloadSealed)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	rows.Close()
	for i := range records {
		if records[i].Deleted {
			continue
		}
		payload, err := r.openBytes(ctx, contentseal.TenantRecordPayload, tenantRecordRow(records[i].Kind, records[i].RecordID), nil, sealed[i])
		if err != nil {
			return nil, err
		}
		records[i].Payload = payload
	}
	return records, nil
}
