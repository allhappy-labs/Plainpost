package calendarsqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/storerules"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The port of internal/node/postgres/calendar_operations.go: the operation journal, its aliases, the claim and
// the hidden declined copies.

const operationColumns = "connection_id,connection_generation,request_digest,command,request_body,delivery_owner,calendar_state,delivery_state,result_code,event_id,revision,created_at,resolved_event,frozen_operation,sent_copy,attempts,lease_until,reconcile_attempts"

func readOperation(ctx context.Context, q querier, account identity.AccountID, id string) (calendar.OperationRecord, error) {
	op := calendar.OperationRecord{Account: account}
	op.Receipt.OperationID = id
	var connection string
	var digest, command, resolved, frozen []byte
	var lease sql.NullInt64
	var created int64
	err := q.QueryRowContext(ctx, "SELECT "+operationColumns+" FROM calendar_operations WHERE account_id=? AND operation_id=?", account.String(), id).
		Scan(&connection, &op.Generation, &digest, &command, &op.RequestBody, &op.Receipt.Owner, &op.Receipt.Calendar, &op.Receipt.Delivery, &op.Receipt.Code, &op.Receipt.Event, &op.Receipt.Revision, &created, &resolved, &frozen, &op.Receipt.SentCopy, &op.Attempts, &lease, &op.ReconcileAttempts)
	if errors.Is(err, sql.ErrNoRows) {
		return op, calendar.ErrNotFound
	}
	if err != nil {
		return op, err
	}
	op.CreatedAt = fromNanos(created)
	if len(digest) != 32 || json.Unmarshal(command, &op.Command) != nil || string(op.Command.Connection) != connection || op.Command.Generation != op.Generation || op.Command.OperationID != id {
		return op, calendar.ErrConflict
	}
	if len(frozen) > 0 {
		op.Frozen = &calendar.FrozenOperation{}
		if json.Unmarshal(frozen, op.Frozen) != nil {
			return op, calendar.ErrInvalid
		}
	}
	if len(resolved) > 0 {
		var source calendar.Event
		if json.Unmarshal(resolved, &source) != nil {
			return op, calendar.ErrInvalid
		}
		op.ResolvedEvent = &source
		if !storerules.OperationSourceValid(op) {
			return op, calendar.ErrInvalid
		}
	}
	if lease.Valid {
		op.LeaseUntil = fromNanos(lease.Int64)
	}
	copy(op.Digest[:], digest)
	return op, nil
}

func readAlias(ctx context.Context, q querier, account identity.AccountID, id string) (calendar.OperationRecord, bool, error) {
	var canonical string
	var digest []byte
	err := q.QueryRowContext(ctx, "SELECT canonical_id,request_digest FROM calendar_operation_aliases WHERE account_id=? AND operation_id=?", account.String(), id).Scan(&canonical, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return calendar.OperationRecord{}, false, nil
	}
	if err != nil {
		return calendar.OperationRecord{}, false, err
	}
	op, err := readOperation(ctx, q, account, canonical)
	if err != nil {
		return op, false, err
	}
	copy(op.Digest[:], digest)
	return op, true, nil
}

func (d *DB) BeginOperation(ctx context.Context, op calendar.OperationRecord) (calendar.OperationRecord, error) {
	if !storerules.BeginValid(op) {
		return op, calendar.ErrInvalid
	}
	command, err := json.Marshal(op.Command)
	if err != nil {
		return op, calendar.ErrInvalid
	}
	out := op
	err = d.update(ctx, func(tx *sql.Tx) error {
		if err := lockConnection(ctx, tx, op.Account, op.Command.Connection, op.Generation); err != nil {
			return err
		}
		if existing, found, err := readAlias(ctx, tx, op.Account, op.Command.OperationID); err != nil {
			return err
		} else if found {
			out = existing
			if existing.Digest != op.Digest {
				return calendar.ErrConflict
			}
			return nil
		}
		prior, err := readOperation(ctx, tx, op.Account, op.Command.OperationID)
		if err == nil {
			out = prior
			old, _ := json.Marshal(prior.Command)
			if prior.Digest != op.Digest || !bytes.Equal(old, command) || !bytes.Equal(prior.RequestBody, op.RequestBody) || prior.Generation != op.Generation || prior.Receipt.Owner != op.Receipt.Owner {
				return calendar.ErrConflict
			}
			return nil
		}
		if !errors.Is(err, calendar.ErrNotFound) {
			return err
		}
		if !bytes.Equal(op.RequestBody, command) || op.Digest != sha256.Sum256(command) {
			return calendar.ErrInvalid
		}
		now := d.now()
		if op.Command.Create != nil && op.Frozen != nil && len(op.Frozen.Mail.To) > 0 {
			sent, err := countCreateInvitations(ctx, tx, op.Account, now)
			if err != nil {
				return err
			}
			allowance := op.InvitationAllowance
			if allowance <= 0 {
				allowance = calendar.MaxDailyInvitations
			}
			if sent+len(op.Frozen.Mail.To) > allowance {
				return calendar.ErrCreateInvitationAllowance
			}
		}
		var frozen, intent []byte
		var hidden any
		if op.Frozen != nil {
			if frozen, err = json.Marshal(op.Frozen); err != nil || len(frozen) > storerules.MaxFrozenBytes || !storerules.FrozenValid(op) {
				return calendar.ErrInvalid
			}
			digest := storerules.IntentDigest(op)
			intent = digest[:]
			if op.Frozen.Hidden {
				hidden = op.Frozen.Prepared.ProviderID
			}
			// Same-intent admissions are serialized by the writer's transaction. A repeated click replays the
			// unfailed canonical operation; a failed one admits a retry.
			var canonical string
			e := tx.QueryRowContext(ctx, intentQuery, op.Account.String(), intent).Scan(&canonical)
			if e == nil {
				existing, e := readOperation(ctx, tx, op.Account, canonical)
				if e != nil {
					return e
				}
				if _, e = tx.ExecContext(ctx, `INSERT INTO calendar_operation_aliases(account_id,operation_id,canonical_id,request_digest) VALUES(?,?,?,?)`, op.Account.String(), op.Command.OperationID, canonical, op.Digest[:]); e != nil {
					return e
				}
				existing.Digest = op.Digest
				out = existing
				return nil
			}
			if !errors.Is(e, sql.ErrNoRows) {
				return e
			}
		}
		var owner calendar.DeliveryOwner
		if err := tx.QueryRowContext(ctx, "SELECT delivery_owner FROM calendar_connections WHERE account_id=? AND id=?", op.Account.String(), string(op.Command.Connection)).Scan(&owner); err != nil {
			return err
		}
		if owner != op.Receipt.Owner {
			var serverOwned bool
			// A CalDAV connection can contain both basic and scheduling collections. Select ownership from persisted
			// collection state, never the UI: the opaque event mapping for edits, or the frozen target collection.
			if owner == "email" && op.Receipt.Owner == "caldav_server" {
				if op.Frozen != nil {
					err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM calendar_collections col JOIN calendar_connections c ON c.account_id=col.account_id AND c.id=col.connection_id
 WHERE col.account_id=? AND col.connection_id=? AND col.id=? AND col.scheduling AND c.provider_kind='caldav')`, op.Account.String(), string(op.Command.Connection), string(op.Frozen.Target.ID)).Scan(&serverOwned)
				} else {
					err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM calendar_events e
 JOIN calendar_collections col ON col.account_id=e.account_id AND col.connection_id=e.connection_id AND col.id=e.calendar_id
 JOIN calendar_connections c ON c.account_id=e.account_id AND c.id=e.connection_id
 WHERE e.account_id=? AND e.event_id=? AND e.connection_id=? AND col.scheduling AND c.provider_kind='caldav')`, op.Account.String(), string(op.Command.Event), string(op.Command.Connection)).Scan(&serverOwned)
				}
				if err != nil {
					return err
				}
			}
			if !serverOwned {
				return calendar.ErrConflict
			}
		}
		// Admission records only undispatched intent. Each external step must CAS to in_flight durably before a
		// provider call can be made.
		if (op.Receipt.Calendar != "pending" && op.Receipt.Calendar != "not_needed") || (op.Receipt.Delivery != "pending" && op.Receipt.Delivery != "not_needed") {
			return calendar.ErrInvalid
		}
		var resolved []byte
		if op.ResolvedEvent != nil {
			resolved, err = json.Marshal(op.ResolvedEvent)
			if err != nil || len(resolved) > storerules.MaxResolvedEventBytes {
				return calendar.ErrInvalid
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_operations(account_id,operation_id,connection_id,connection_generation,request_digest,command,request_body,delivery_owner,calendar_state,delivery_state,result_code,event_id,revision,resolved_event,frozen_operation,intent_digest,hidden_provider_id,created_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, op.Account.String(), op.Command.OperationID, string(op.Command.Connection), op.Generation, op.Digest[:], command, nonNilBytes(op.RequestBody), string(op.Receipt.Owner), string(op.Receipt.Calendar), string(op.Receipt.Delivery), op.Receipt.Code, string(op.Receipt.Event), op.Receipt.Revision, nilIfEmpty(resolved), nilIfEmpty(frozen), nilIfEmpty(intent), hidden, nanos(now)); err != nil {
			return err
		}
		stored, err := readOperation(ctx, tx, op.Account, op.Command.OperationID)
		if err != nil {
			return err
		}
		out = stored
		return nil
	})
	return out, err
}

func nilIfEmpty(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func (d *DB) Operation(ctx context.Context, account identity.AccountID, id string) (calendar.OperationRecord, error) {
	if account.IsZero() || id == "" || len(id) > storerules.MaxOperationIDBytes {
		return calendar.OperationRecord{}, calendar.ErrInvalid
	}
	op, err := readOperation(ctx, d.db, account, id)
	if !errors.Is(err, calendar.ErrNotFound) {
		return op, err
	}
	aliased, found, err := readAlias(ctx, d.db, account, id)
	if err != nil {
		return aliased, err
	}
	if !found {
		return op, calendar.ErrNotFound
	}
	return aliased, nil
}

func (d *DB) AdvanceOperation(ctx context.Context, account identity.AccountID, id string, prior, next calendar.Receipt) error {
	// The device's step graph: the delivery step may be queued in the device outbox (storerules/device.go).
	if !storerules.DeviceAdvanceValid(account, id, prior, next) {
		return calendar.ErrInvalid
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		op, err := readOperation(ctx, tx, account, id)
		if errors.Is(err, calendar.ErrNotFound) {
			return calendar.ErrStaleGeneration
		}
		if err != nil {
			return err
		}
		// A queued delivery's outcome is the outbox's record of what already happened (or was cancelled): it settles
		// whatever became of the connection since (a reconnect, a disconnect), so it isn't fenced by its generation.
		queuedOutcome := prior.Delivery == storerules.Queued && next.Delivery != storerules.Queued && prior.Calendar == next.Calendar
		if !queuedOutcome {
			if err := lockConnection(ctx, tx, account, op.Command.Connection, op.Generation); err != nil {
				return err
			}
		}
		if !storerules.DeviceReceiptTransition(op, prior, next) {
			return calendar.ErrConflict
		}
		result, err := tx.ExecContext(ctx, `UPDATE calendar_operations SET calendar_state=?3,delivery_state=?4,result_code=?5,event_id=?6,revision=?7,sent_copy=?14
 WHERE account_id=?1 AND operation_id=?2 AND calendar_state=?8 AND delivery_state=?9 AND delivery_owner=?10 AND result_code=?11 AND event_id=?12 AND revision=?13 AND sent_copy=?15`,
			account.String(), id, string(next.Calendar), string(next.Delivery), next.Code, string(next.Event), next.Revision, string(prior.Calendar), string(prior.Delivery), string(prior.Owner), prior.Code, string(prior.Event), prior.Revision, next.SentCopy, prior.SentCopy)
		if err != nil {
			return err
		}
		if rowsAffected(result) != 1 {
			return calendar.ErrConflict
		}
		return nil
	})
}

// SavePrepared verifies the exact provider payload and MIME frozen atomically by BeginOperation. It is idempotent
// and can never replace frozen outputs.
func (d *DB) SavePrepared(ctx context.Context, a identity.AccountID, id string, res calendar.Resource, m calendar.MailSubmission) error {
	op, err := d.Operation(ctx, a, id)
	if err != nil {
		return err
	}
	if op.Frozen == nil {
		return calendar.ErrConflict
	}
	want, _ := json.Marshal(struct {
		Resource calendar.Resource
		Mail     calendar.MailSubmission
	}{op.Frozen.Prepared, op.Frozen.Mail})
	got, _ := json.Marshal(struct {
		Resource calendar.Resource
		Mail     calendar.MailSubmission
	}{res, m})
	if !bytes.Equal(want, got) {
		return calendar.ErrConflict
	}
	return nil
}

// claimQuery walks the claim index: its WHERE repeats the index's own condition word for word, so SQLite uses the
// partial index (TestQueryPlansUseIndexes), then narrows to what may be claimed now (enabled connection at the
// operation's generation, no live lease, reconcile attempts left).
const claimQuery = `SELECT o.account_id,o.operation_id,o.calendar_state,o.delivery_state,o.attempts,o.reconcile_attempts
 FROM calendar_operations o INDEXED BY calendar_operations_claim
 JOIN calendar_connections c ON c.account_id=o.account_id AND c.id=o.connection_id
 WHERE o.frozen_operation IS NOT NULL AND NOT o.payload_scrubbed AND (o.calendar_state IN ('pending','in_flight') OR (o.calendar_state='uncertain' AND o.reconcile_attempts<12) OR (o.calendar_state='confirmed' AND o.delivery_state IN ('pending','in_flight')))
 AND c.enabled AND c.generation=o.connection_generation
 AND (o.lease_until IS NULL OR o.lease_until<=?1)
 AND (o.calendar_state IN ('pending','in_flight') OR (o.calendar_state='uncertain' AND o.reconcile_attempts<?2) OR (o.calendar_state='confirmed' AND o.delivery_state IN ('pending','in_flight')))
 ORDER BY o.created_at,o.operation_id LIMIT 1`

// ClaimPending leases one due operation. In the same transaction an expired in-flight phase becomes explicit
// reconciliation work: a calendar write is marked uncertain for read-back, and an SMTP submission becomes uncertain
// and is never returned for dispatch again.
func (d *DB) ClaimPending(ctx context.Context, worker string, now time.Time) ([]calendar.OperationRecord, error) {
	if d == nil || worker == "" || len(worker) > 128 || now.IsZero() {
		return nil, calendar.ErrInvalid
	}
	var out []calendar.OperationRecord
	err := d.update(ctx, func(tx *sql.Tx) error {
		for {
			var account, id, calendarState, deliveryState string
			var attempts, reconcileAttempts int64
			err := tx.QueryRowContext(ctx, claimQuery, nanos(now), calendar.MaxReconcileAttempts).Scan(&account, &id, &calendarState, &deliveryState, &attempts, &reconcileAttempts)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			a, err := identity.ParseAccountID(account)
			if err != nil {
				return err
			}
			if deliveryState == "in_flight" {
				// Acceptance cannot be read back; the claim ends this delivery as uncertain.
				if _, err = tx.ExecContext(ctx, `UPDATE calendar_operations SET delivery_state='uncertain',result_code='acceptance_unknown',sent_copy='unknown',lease_owner=NULL,lease_until=NULL WHERE account_id=? AND operation_id=?`, account, id); err != nil {
					return err
				}
				continue
			}
			reconciling := calendarState == "in_flight" || calendarState == "uncertain"
			lease := storerules.ClaimLeaseFor(reconciling, attempts, reconcileAttempts)
			if _, err = tx.ExecContext(ctx, `UPDATE calendar_operations SET
 calendar_state=CASE WHEN calendar_state='in_flight' THEN 'uncertain' ELSE calendar_state END,
 result_code=CASE WHEN calendar_state='in_flight' THEN 'reconciliation_required' ELSE result_code END,
 lease_owner=?3,lease_until=?4,
 attempts=CASE WHEN ?5 THEN attempts ELSE attempts+1 END,
 reconcile_attempts=CASE WHEN ?5 THEN reconcile_attempts+1 ELSE reconcile_attempts END
 WHERE account_id=?1 AND operation_id=?2`, account, id, worker, nanos(now.Add(lease)), reconciling); err != nil {
				return err
			}
			op, err := readOperation(ctx, tx, a, id)
			if err != nil {
				return err
			}
			out = append(out, op)
			return nil
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CalendarResourceHidden reports a declined copy of a not-yet-visible invitation whose confirmed revision is still
// current.
func (d *DB) CalendarResourceHidden(ctx context.Context, res calendar.Resource) (bool, error) {
	var hidden bool
	err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM calendar_operations o WHERE o.account_id=? AND o.connection_id=? AND o.hidden_provider_id=? AND o.calendar_state='confirmed' AND o.revision=?)`,
		res.Account.String(), string(res.Connection), res.ProviderID, res.Revision).Scan(&hidden)
	return hidden, err
}

// CalendarHiddenResources lists, in one query per collection pass, the confirmed revisions of declined copies hidden
// on this connection.
func (d *DB) CalendarHiddenResources(ctx context.Context, conn calendar.Connection, _ calendar.CalendarID) (map[string]map[string]bool, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT hidden_provider_id,revision FROM calendar_operations WHERE account_id=? AND connection_id=? AND hidden_provider_id IS NOT NULL AND calendar_state='confirmed'`, conn.Account.String(), string(conn.ID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var provider, revision string
		if err := rows.Scan(&provider, &revision); err != nil {
			return nil, err
		}
		if out[provider] == nil {
			out[provider] = map[string]bool{}
		}
		out[provider][revision] = true
	}
	return out, rows.Err()
}

// countCreateInvitations sums the guests of new events whose invitation Plainpost itself mails, admitted in the last
// 24 hours.
func countCreateInvitations(ctx context.Context, tx *sql.Tx, a identity.AccountID, now time.Time) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT command FROM calendar_operations WHERE account_id=? AND created_at>=? AND delivery_owner='email' AND delivery_state<>'not_needed' AND instr(command, CAST('"create":' AS BLOB))>0`,
		a.String(), nanos(now.Add(-24*time.Hour)))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return 0, err
		}
		var command calendar.Command
		if json.Unmarshal(raw, &command) == nil && command.Create != nil {
			count += len(command.Create.Guests)
		}
	}
	return count, rows.Err()
}

// intentQuery finds the unfailed canonical operation of one intent.
const intentQuery = `SELECT operation_id FROM calendar_operations INDEXED BY calendar_operations_intent WHERE account_id=? AND intent_digest=? AND calendar_state<>'failed' AND delivery_state<>'failed' ORDER BY created_at,operation_id LIMIT 1`

// QueuedDelivery is one operation whose delivery waits in the device outbox (storerules.Queued).
type QueuedDelivery struct {
	Account     identity.AccountID
	OperationID string
	// SubmissionID is the frozen MIME submission's ID: the outbox row's key.
	SubmissionID string
}

// queuedDeliveriesQuery walks the partial index of queued deliveries.
const queuedDeliveriesQuery = `SELECT account_id,operation_id FROM calendar_operations INDEXED BY calendar_operations_delivery_queued
 WHERE delivery_state='queued' AND (account_id,operation_id) > (?,?) ORDER BY account_id,operation_id LIMIT ?`

// QueuedDeliveries lists at most limit operations whose delivery is queued in the device outbox: the worker
// reconciles them against the outbox's state for their submission (at start, and after each outcome the hook
// could not deliver). The exclusive cursor permits bounded passes without repeatedly
// visiting only the first page; a zero cursor starts a new walk.
func (d *DB) QueuedDeliveries(ctx context.Context, limit int, after QueuedDelivery) ([]QueuedDelivery, error) {
	if limit <= 0 {
		return nil, calendar.ErrInvalid
	}
	rows, err := d.db.QueryContext(ctx, queuedDeliveriesQuery, after.Account.String(), after.OperationID, limit)
	if err != nil {
		return nil, err
	}
	type key struct{ account, id string }
	var keys []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.account, &k.id); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]QueuedDelivery, 0, len(keys))
	for _, k := range keys {
		a, err := identity.ParseAccountID(k.account)
		if err != nil {
			return nil, err
		}
		op, err := readOperation(ctx, d.db, a, k.id)
		if err != nil {
			return nil, err
		}
		// The submission's ID is its operation's (storerules.FrozenValid), also once a disconnect scrubbed the payload.
		entry := QueuedDelivery{Account: a, OperationID: k.id, SubmissionID: k.id}
		if op.Frozen != nil && op.Frozen.Mail.ID != "" {
			entry.SubmissionID = op.Frozen.Mail.ID
		}
		out = append(out, entry)
	}
	return out, nil
}

func operationReceiptsQuery(n int) string {
	return `SELECT operation_id,connection_id,connection_generation,length(request_digest),command,delivery_owner,calendar_state,delivery_state,result_code,event_id,revision,sent_copy,lease_until,reconcile_attempts
 FROM calendar_operations WHERE account_id=? AND operation_id IN (` + placeholders(n) + `)`
}

// OperationReceipts is calendar.ReceiptStore's: the receipts of operations stored under their own IDs, in one read
// (G5: CalendarReceipts with 200 IDs). Each record carries what a receipt read needs (the receipt, the generation,
// the reconcile attempts, the lease); the command's identity is checked as readOperation checks it, without decoding
// the frozen operation or the resolved event. An ID missing from the answer is an alias or unknown: Operation says
// which.
func (d *DB) OperationReceipts(ctx context.Context, account identity.AccountID, ids []string) (map[string]calendar.OperationRecord, error) {
	out := make(map[string]calendar.OperationRecord, len(ids))
	if account.IsZero() {
		return nil, calendar.ErrInvalid
	}
	for _, id := range ids {
		if id == "" || len(id) > storerules.MaxOperationIDBytes {
			return nil, calendar.ErrInvalid
		}
	}
	for _, batch := range chunks(ids, 400) {
		rows, err := d.db.QueryContext(ctx, operationReceiptsQuery(len(batch)), append([]any{account.String()}, stringArgs(batch)...)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			op := calendar.OperationRecord{Account: account}
			var id, connection string
			var digest int
			var command []byte
			var lease sql.NullInt64
			if err := rows.Scan(&id, &connection, &op.Generation, &digest, &command, &op.Receipt.Owner, &op.Receipt.Calendar, &op.Receipt.Delivery, &op.Receipt.Code,
				&op.Receipt.Event, &op.Receipt.Revision, &op.Receipt.SentCopy, &lease, &op.ReconcileAttempts); err != nil {
				rows.Close()
				return nil, err
			}
			var identity struct {
				Connection  calendar.ConnectionID `json:"connectionID"`
				Generation  uint64                `json:"generation"`
				OperationID string                `json:"operationID"`
			}
			if digest != 32 || json.Unmarshal(command, &identity) != nil || string(identity.Connection) != connection || identity.Generation != op.Generation || identity.OperationID != id {
				rows.Close()
				return nil, calendar.ErrConflict
			}
			op.Receipt.OperationID = id
			if lease.Valid {
				op.LeaseUntil = fromNanos(lease.Int64)
			}
			out[id] = op
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
