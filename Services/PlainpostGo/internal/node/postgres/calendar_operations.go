package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/storerules"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
)

const calendarOperationColumns = "connection_id,connection_generation,request_digest,command,request_body,delivery_owner,calendar_state,delivery_state,result_code,event_id,revision,created_at,resolved_event,frozen_operation,sent_copy,attempts,lease_until,reconcile_attempts"

func readCalendarOperation(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, account identity.AccountID, id string) (calendar.OperationRecord, error) {
	op := calendar.OperationRecord{Account: account}
	op.Receipt.OperationID = id
	var connection string
	var digest, command, resolved, frozen []byte
	var lease *time.Time
	err := q.QueryRow(ctx, "SELECT "+calendarOperationColumns+" FROM node_calendar_operations WHERE account_id=$1 AND operation_id=$2", account.String(), id).Scan(&connection, &op.Generation, &digest, &command, &op.RequestBody, &op.Receipt.Owner, &op.Receipt.Calendar, &op.Receipt.Delivery, &op.Receipt.Code, &op.Receipt.Event, &op.Receipt.Revision, &op.CreatedAt, &resolved, &frozen, &op.Receipt.SentCopy, &op.Attempts, &lease, &op.ReconcileAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return op, calendar.ErrNotFound
	}
	if err != nil {
		return op, err
	}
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
		if !calendarOperationSourceValid(op) {
			return op, calendar.ErrInvalid
		}
	}
	if lease != nil {
		op.LeaseUntil = *lease
	}
	copy(op.Digest[:], digest)
	return op, nil
}

func (r *Repository) BeginOperation(ctx context.Context, op calendar.OperationRecord) (calendar.OperationRecord, error) {
	if !calendarOperationSourceValid(op) || calendar.ValidateCommand(op.Command) != nil || op.Account.IsZero() || len(op.Command.OperationID) > 128 || op.Generation != op.Command.Generation || op.Receipt.OperationID != op.Command.OperationID || !calendarOwnerValid(op.Receipt.Owner) || !calendarStepValid(op.Receipt.Calendar) || !calendarStepValid(op.Receipt.Delivery) {
		return op, calendar.ErrInvalid
	}
	command, err := json.Marshal(op.Command)
	if err != nil {
		return op, calendar.ErrInvalid
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return op, err
	}
	defer tx.Rollback(ctx)
	if err := lockCalendarConnection(ctx, tx, op.Account, op.Command.Connection, op.Generation); err != nil {
		return op, err
	}
	if existing, found, err := readCalendarAlias(ctx, tx, op.Account, op.Command.OperationID); err != nil {
		return op, err
	} else if found {
		if existing.Digest != op.Digest {
			return existing, calendar.ErrConflict
		}
		return existing, tx.Commit(ctx)
	}
	prior, err := readCalendarOperation(ctx, tx, op.Account, op.Command.OperationID)
	if err == nil {
		old, _ := json.Marshal(prior.Command)
		if prior.Digest != op.Digest || !bytes.Equal(old, command) || !bytes.Equal(prior.RequestBody, op.RequestBody) || prior.Generation != op.Generation || prior.Receipt.Owner != op.Receipt.Owner {
			return prior, calendar.ErrConflict
		}
		return prior, tx.Commit(ctx)
	}
	if !errors.Is(err, calendar.ErrNotFound) {
		return op, err
	}
	if !bytes.Equal(op.RequestBody, command) || op.Digest != sha256.Sum256(command) {
		return op, calendar.ErrInvalid
	}
	if op.Command.Create != nil && op.Frozen != nil && len(op.Frozen.Mail.To) > 0 {
		sent, err := countCreateInvitations(ctx, tx, op.Account)
		if err != nil {
			return op, err
		}
		allowance := op.InvitationAllowance
		if allowance <= 0 {
			allowance = calendar.MaxDailyInvitations
		}
		if sent+len(op.Frozen.Mail.To) > allowance {
			return op, calendar.ErrCreateInvitationAllowance
		}
	}
	var frozen, intent []byte
	var hidden any
	if op.Frozen != nil {
		if frozen, err = json.Marshal(op.Frozen); err != nil || len(frozen) > 12<<20 || !calendarFrozenValid(op) {
			return op, calendar.ErrInvalid
		}
		digest := calendarIntentDigest(op)
		intent = digest[:]
		if op.Frozen.Hidden {
			hidden = op.Frozen.Prepared.ProviderID
		}
		// The connection lock serializes same-intent admissions. A repeated click
		// replays the unfailed canonical operation; a failed one admits a retry.
		var canonical string
		e := tx.QueryRow(ctx, `SELECT operation_id FROM node_calendar_operations WHERE account_id=$1 AND intent_digest=$2 AND calendar_state<>'failed' AND delivery_state<>'failed' ORDER BY created_at,operation_id LIMIT 1`, op.Account.String(), intent).Scan(&canonical)
		if e == nil {
			existing, e := readCalendarOperation(ctx, tx, op.Account, canonical)
			if e != nil {
				return op, e
			}
			if _, e = tx.Exec(ctx, `INSERT INTO node_calendar_operation_aliases(account_id,operation_id,canonical_id,request_digest) VALUES($1,$2,$3,$4)`, op.Account.String(), op.Command.OperationID, canonical, op.Digest[:]); e != nil {
				return op, e
			}
			existing.Digest = op.Digest
			return existing, tx.Commit(ctx)
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return op, e
		}
	}
	var owner calendar.DeliveryOwner
	if err := tx.QueryRow(ctx, "SELECT delivery_owner FROM node_calendar_connections WHERE account_id=$1 AND id=$2", op.Account.String(), string(op.Command.Connection)).Scan(&owner); err != nil {
		return op, err
	}
	if owner != op.Receipt.Owner {
		var serverOwned bool
		// A CalDAV connection can contain both basic and scheduling collections.
		// Select ownership from persisted collection state, never the UI: the
		// opaque event mapping for edits, or the frozen target collection.
		if owner == "email" && op.Receipt.Owner == "caldav_server" {
			if op.Frozen != nil {
				err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_calendar_collections col
              JOIN node_calendar_connections c ON c.account_id=col.account_id AND c.id=col.connection_id
              WHERE col.account_id=$1 AND col.connection_id=$2 AND col.id=$3 AND col.scheduling AND c.provider_kind='caldav')`, op.Account.String(), string(op.Command.Connection), string(op.Frozen.Target.ID)).Scan(&serverOwned)
			} else {
				err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_calendar_events e
              JOIN node_calendar_collections col ON col.account_id=e.account_id AND col.connection_id=e.connection_id AND col.id=e.calendar_id
              JOIN node_calendar_connections c ON c.account_id=e.account_id AND c.id=e.connection_id
              WHERE e.account_id=$1 AND e.event_id=$2 AND e.connection_id=$3 AND col.scheduling AND c.provider_kind='caldav')`, op.Account.String(), string(op.Command.Event), string(op.Command.Connection)).Scan(&serverOwned)
			}
			if err != nil {
				return op, err
			}
		}
		if !serverOwned {
			return op, calendar.ErrConflict
		}
	}
	// Admission records only undispatched intent. Each external step must CAS to
	// in_flight durably before a provider call can be made.
	if (op.Receipt.Calendar != "pending" && op.Receipt.Calendar != "not_needed") || (op.Receipt.Delivery != "pending" && op.Receipt.Delivery != "not_needed") {
		return op, calendar.ErrInvalid
	}
	body := op.RequestBody
	if body == nil {
		body = []byte{}
	}
	var resolved []byte
	if op.ResolvedEvent != nil {
		resolved, err = json.Marshal(op.ResolvedEvent)
		if err != nil || len(resolved) > 65536 {
			return op, calendar.ErrInvalid
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO node_calendar_operations(account_id,operation_id,connection_id,connection_generation,request_digest,command,request_body,delivery_owner,calendar_state,delivery_state,result_code,event_id,revision,resolved_event,frozen_operation,intent_digest,hidden_provider_id)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`, op.Account.String(), op.Command.OperationID, string(op.Command.Connection), op.Generation, op.Digest[:], command, body, string(op.Receipt.Owner), string(op.Receipt.Calendar), string(op.Receipt.Delivery), op.Receipt.Code, string(op.Receipt.Event), op.Receipt.Revision, resolved, frozen, intent, hidden)
	if err != nil {
		return op, err
	}
	stored, err := readCalendarOperation(ctx, tx, op.Account, op.Command.OperationID)
	if err != nil {
		return op, err
	}
	return stored, tx.Commit(ctx)
}

func readCalendarAlias(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, account identity.AccountID, id string) (calendar.OperationRecord, bool, error) {
	var canonical string
	var digest []byte
	err := q.QueryRow(ctx, "SELECT canonical_id,request_digest FROM node_calendar_operation_aliases WHERE account_id=$1 AND operation_id=$2", account.String(), id).Scan(&canonical, &digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return calendar.OperationRecord{}, false, nil
	}
	if err != nil {
		return calendar.OperationRecord{}, false, err
	}
	op, err := readCalendarOperation(ctx, q, account, canonical)
	if err != nil {
		return op, false, err
	}
	copy(op.Digest[:], digest)
	return op, true, nil
}

func (r *Repository) Operation(ctx context.Context, account identity.AccountID, id string) (calendar.OperationRecord, error) {
	if account.IsZero() || id == "" || len(id) > 128 {
		return calendar.OperationRecord{}, calendar.ErrInvalid
	}
	op, err := readCalendarOperation(ctx, r.pool, account, id)
	if !errors.Is(err, calendar.ErrNotFound) {
		return op, err
	}
	aliased, found, err := readCalendarAlias(ctx, r.pool, account, id)
	if err != nil {
		return aliased, err
	}
	if !found {
		return op, calendar.ErrNotFound
	}
	return aliased, nil
}

func (r *Repository) AdvanceOperation(ctx context.Context, account identity.AccountID, id string, prior, next calendar.Receipt) error {
	if account.IsZero() || id == "" || prior.OperationID != id || next.OperationID != id || prior.Owner != next.Owner || !calendarOwnerValid(next.Owner) || !calendarStepValid(next.Calendar) || !calendarStepValid(next.Delivery) || !calendarSentCopyValid(next.SentCopy) {
		return calendar.ErrInvalid
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Read without a row lock, then take the common connection lock first. This
	// matches admission/disconnect lock order and avoids deadlocks.
	op, err := readCalendarOperation(ctx, tx, account, id)
	if errors.Is(err, calendar.ErrNotFound) {
		return calendar.ErrStaleGeneration
	}
	if err != nil {
		return err
	}
	if err := lockCalendarConnection(ctx, tx, account, op.Command.Connection, op.Generation); err != nil {
		return err
	}
	if !calendarReceiptTransition(op, prior, next) {
		return calendar.ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE node_calendar_operations SET calendar_state=$3,delivery_state=$4,result_code=$5,event_id=$6,revision=$7,sent_copy=$14
 WHERE account_id=$1 AND operation_id=$2 AND calendar_state=$8 AND delivery_state=$9 AND delivery_owner=$10 AND result_code=$11 AND event_id=$12 AND revision=$13 AND sent_copy=$15`, account.String(), id, string(next.Calendar), string(next.Delivery), next.Code, string(next.Event), next.Revision, string(prior.Calendar), string(prior.Delivery), string(prior.Owner), prior.Code, string(prior.Event), prior.Revision, next.SentCopy, prior.SentCopy)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return calendar.ErrConflict
	}
	return tx.Commit(ctx)
}

// SavePrepared verifies the exact provider payload and MIME frozen atomically
// by BeginOperation. It is idempotent and can never replace frozen outputs.
func (r *Repository) SavePrepared(ctx context.Context, a identity.AccountID, id string, res calendar.Resource, m calendar.MailSubmission) error {
	op, err := r.Operation(ctx, a, id)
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

// Unprovable provider state is re-read with capped backoff and bounded tries
// (the lease is storerules.ClaimLeaseFor, as on the device).
const calendarReconcileAttempts = calendar.MaxReconcileAttempts

// ClaimPending leases one due operation. In the same transaction an expired
// in-flight phase becomes explicit reconciliation work: a calendar write is
// marked uncertain for read-back, and an SMTP submission becomes uncertain and
// is never returned for dispatch again.
func (r *Repository) ClaimPending(ctx context.Context, worker string, now time.Time) ([]calendar.OperationRecord, error) {
	if r == nil || r.pool == nil || worker == "" || len(worker) > 128 || now.IsZero() {
		return nil, calendar.ErrInvalid
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var out []calendar.OperationRecord
	err = func() error {
		for {
			var account, id, calendarState, deliveryState string
			var attempts, reconcileAttempts int64
			err := tx.QueryRow(ctx, `SELECT o.account_id::text,o.operation_id,o.calendar_state,o.delivery_state,o.attempts,o.reconcile_attempts FROM node_calendar_operations o
 JOIN node_calendar_connections c ON c.account_id=o.account_id AND c.id=o.connection_id
 WHERE c.enabled AND c.generation=o.connection_generation AND o.frozen_operation IS NOT NULL
 AND (o.lease_until IS NULL OR o.lease_until<=$1)
 AND (o.calendar_state IN ('pending','in_flight') OR (o.calendar_state='uncertain' AND o.reconcile_attempts<$2) OR (o.calendar_state='confirmed' AND o.delivery_state IN ('pending','in_flight')))
 ORDER BY o.created_at,o.operation_id LIMIT 1 FOR UPDATE OF o SKIP LOCKED`, now, calendarReconcileAttempts).Scan(&account, &id, &calendarState, &deliveryState, &attempts, &reconcileAttempts)
			if errors.Is(err, pgx.ErrNoRows) {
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
				if _, err = tx.Exec(ctx, `UPDATE node_calendar_operations SET delivery_state='uncertain',result_code='acceptance_unknown',sent_copy='unknown',lease_owner=NULL,lease_until=NULL WHERE account_id=$1 AND operation_id=$2`, account, id); err != nil {
					return err
				}
				continue
			}
			// Pending dispatch retries and reconciliation of an uncertain write
			// have separate counters and bounded exponential backoff.
			reconciling := calendarState == "in_flight" || calendarState == "uncertain"
			lease := storerules.ClaimLeaseFor(reconciling, attempts, reconcileAttempts)
			if _, err = tx.Exec(ctx, `UPDATE node_calendar_operations SET
 calendar_state=CASE WHEN calendar_state='in_flight' THEN 'uncertain' ELSE calendar_state END,
 result_code=CASE WHEN calendar_state='in_flight' THEN 'reconciliation_required' ELSE result_code END,
 lease_owner=$3,lease_until=$4,
 attempts=CASE WHEN $5 THEN attempts ELSE attempts+1 END,
 reconcile_attempts=CASE WHEN $5 THEN reconcile_attempts+1 ELSE reconcile_attempts END
 WHERE account_id=$1 AND operation_id=$2`, account, id, worker, now.Add(lease), reconciling); err != nil {
				return err
			}
			op, err := readCalendarOperation(ctx, tx, a, id)
			if err != nil {
				return err
			}
			out = append(out, op)
			return nil
		}
	}()
	if err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// ResponseInvitation resolves private invitation evidence by account and opaque
// ID with the same public derivation as Invitations: a present, untombstoned
// message copy, and no uncertain or review reconciliation job.
func (r *Repository) ResponseInvitation(ctx context.Context, a identity.AccountID, id calendar.InvitationID) (calendar.Invitation, error) {
	if a.IsZero() || id == "" || len(id) > 512 {
		return calendar.Invitation{}, calendar.ErrInvalid
	}
	rows, err := r.pool.Query(ctx, `SELECT i.invitation,COALESCE(j.state,'pending') FROM node_calendar_invitations i LEFT JOIN node_calendar_invitation_jobs j ON j.account_id=i.account_id AND j.invitation_id=i.invitation_id WHERE i.account_id=$1 AND i.invitation_id=$2 AND EXISTS(SELECT 1 FROM node_memberships m JOIN node_provider_mailboxes p ON p.account_id=m.account_id AND p.logical_mailbox=m.logical_mailbox AND p.provider_mailbox_id=m.provider_mailbox_id AND p.epoch=m.epoch AND p.active WHERE m.account_id=i.account_id AND m.message_id=i.message_id) AND NOT EXISTS(SELECT 1 FROM node_tombstones t WHERE t.account_id=i.account_id AND t.message_id=i.message_id) ORDER BY i.message_id LIMIT 257`, a.String(), string(id))
	if err != nil {
		return calendar.Invitation{}, err
	}
	defer rows.Close()
	var copies []calendar.Invitation
	for rows.Next() {
		var b []byte
		var workState string
		if err := rows.Scan(&b, &workState); err != nil {
			return calendar.Invitation{}, err
		}
		v, err := invitationValue(b)
		if err != nil {
			return calendar.Invitation{}, err
		}
		copies = append(copies, storerules.InvitationWorkState(v, workState))
	}
	if err := rows.Err(); err != nil {
		return calendar.Invitation{}, err
	}
	out, ok, err := storerules.ResponseInvitationCopies(copies)
	if err != nil {
		return calendar.Invitation{}, err
	}
	if !ok {
		return calendar.Invitation{}, calendar.ErrNotFound
	}
	return out, nil
}

// ResponseEvent resolves the single stored resource an invitation applies to on
// one connection through the UID index, so a response updates that resource
// (series master, exception or generated occurrence) instead of importing a
// duplicate attendee copy. The event carries the provider's native recurrence
// identity of the target component.
func (r *Repository) ResponseEvent(ctx context.Context, a identity.AccountID, connection calendar.ConnectionID, v calendar.Invitation) (calendar.Event, calendar.Resource, error) {
	match, err := r.ResolveInvitation(ctx, a, connection, v)
	if err != nil {
		return calendar.Event{}, calendar.Resource{}, err
	}
	resource, err := r.calendarResource(ctx, a, connection, match.Calendar, match.ProviderID)
	if errors.Is(err, calendar.ErrNotFound) {
		return calendar.Event{}, calendar.Resource{}, calendar.ErrConflict
	}
	if err != nil {
		return calendar.Event{}, calendar.Resource{}, err
	}
	native := match.Identity.NativeRecurrenceID
	if match.Occurrence {
		if native, err = calendarOccurrenceNativeID(resource, v.UID, match.RecurrenceKey); err != nil {
			return calendar.Event{}, calendar.Resource{}, calendar.ErrConflict
		}
	}
	event := calendar.Event{
		Key:      calendar.EventKey{Account: a, Connection: connection, Calendar: match.Calendar, ProviderID: match.ProviderID, UID: v.UID, Organizer: match.Identity.Organizer, RecurrenceID: native},
		Revision: resource.Revision, Recurring: match.Identity.Recurring || match.Occurrence || match.Identity.RecurrenceKey != "", Cancelled: match.Identity.Cancelled,
		OccurrenceOfSeries: match.Occurrence,
	}
	return event, resource, nil
}

// CalendarResourceHidden reports a declined copy of a not-yet-visible invitation
// whose confirmed revision is still current.
func (r *Repository) CalendarResourceHidden(ctx context.Context, res calendar.Resource) (bool, error) {
	var hidden bool
	e := r.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_calendar_operations o WHERE o.account_id=$1 AND o.connection_id=$2 AND o.hidden_provider_id=$3 AND o.calendar_state='confirmed' AND o.revision=$4)`, res.Account.String(), string(res.Connection), res.ProviderID, res.Revision).Scan(&hidden)
	return hidden, e
}

// CalendarHiddenResources lists, in one query per collection pass, the
// confirmed revisions of declined copies hidden on this connection.
func (r *Repository) CalendarHiddenResources(ctx context.Context, conn calendar.Connection, _ calendar.CalendarID) (map[string]map[string]bool, error) {
	rows, err := r.pool.Query(ctx, `SELECT hidden_provider_id,COALESCE(revision,'') FROM node_calendar_operations WHERE account_id=$1 AND connection_id=$2 AND hidden_provider_id IS NOT NULL AND calendar_state='confirmed'`, conn.Account.String(), string(conn.ID))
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

// countCreateInvitations sums the guests of new events whose invitation Plainpost
// itself mails, admitted in the last 24 hours.
func countCreateInvitations(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, a identity.AccountID) (int, error) {
	var count int
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(jsonb_array_length(convert_from(command,'UTF8')::jsonb->'create'->'guests')),0)::bigint FROM node_calendar_operations
 WHERE account_id=$1 AND created_at>=clock_timestamp()-interval '24 hours' AND delivery_owner='email' AND delivery_state<>'not_needed' AND position('"create":'::bytea in command)>0`, a.String()).Scan(&count)
	return count, err
}

var _ calendar.HiddenResourceStore = (*Repository)(nil)
