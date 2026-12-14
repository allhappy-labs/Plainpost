package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
)

func (r *Repository) CalendarSetup(ctx context.Context, a identity.AccountID, id string) (calendar.SetupRecord, error) {
	return readCalendarSetup(ctx, r.pool, a, id)
}

type calendarSetupQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func readCalendarSetup(ctx context.Context, q calendarSetupQuerier, a identity.AccountID, id string) (calendar.SetupRecord, error) {
	record := calendar.SetupRecord{Account: a, OperationID: id}
	var digest, codeDigest, result []byte
	err := q.QueryRow(ctx, "SELECT connection_id,expected_generation,generation,trust_epoch,request_digest,state,authorization_digest,terminal_result FROM node_calendar_setup WHERE account_id=$1 AND operation_id=$2", a.String(), id).Scan(&record.Connection, &record.ExpectedGeneration, &record.Generation, &record.TrustEpoch, &digest, &record.State, &codeDigest, &result)
	if errors.Is(err, pgx.ErrNoRows) {
		return record, calendar.ErrNotFound
	}
	if err != nil {
		return record, err
	}
	if len(digest) != 32 {
		return record, calendar.ErrInvalid
	}
	record.Result = string(result)
	copy(record.Digest[:], digest)
	copy(record.AuthorizationDigest[:], codeDigest)
	return record, nil
}
func (r *Repository) BeginCalendarSetup(ctx context.Context, record calendar.SetupRecord, c calendar.Connection) (calendar.SetupRecord, error) {
	if !calendarConnectionValid(record.Account, record.Connection) || c.Account != record.Account || c.ID != record.Connection || c.Generation != record.Generation || record.Generation != record.ExpectedGeneration+1 || record.Generation > nodecalendarv1.CounterMaximum || record.TrustEpoch == 0 || len(record.OperationID) == 0 || len(record.OperationID) > 128 || record.State != "pending" {
		return record, calendar.ErrInvalid
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return record, err
	}
	defer tx.Rollback(ctx)
	// Serialize setup admission per account, including operation-ID races across
	// distinct generated connection UUIDs. The lock protects metadata only.
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(coalesce(current_setting('plainpost.tenant_id', true), '') || '/' || $1, $2))", record.Account.String()+"/calendar-setup", int64(0)); err != nil {
		return record, err
	}
	old, err := readCalendarSetup(ctx, tx, record.Account, record.OperationID)
	if err == nil {
		if old.Digest != record.Digest || old.TrustEpoch != record.TrustEpoch || old.Connection != record.Connection || old.ExpectedGeneration != record.ExpectedGeneration {
			return old, calendar.ErrConflict
		}
		return old, tx.Commit(ctx)
	}
	if !errors.Is(err, calendar.ErrNotFound) {
		return record, err
	}
	var active, consumed bool
	var authDigest any
	if record.AuthorizationDigest != ([32]byte{}) {
		authDigest = record.AuthorizationDigest[:]
	}
	err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_calendar_setup WHERE account_id=$1 AND connection_id=$2 AND state IN ('pending','in_flight')),EXISTS(SELECT 1 FROM node_calendar_setup WHERE account_id=$1 AND authorization_digest=$3)", record.Account.String(), string(record.Connection), authDigest).Scan(&active, &consumed)
	if err != nil {
		return record, err
	}
	if active || consumed {
		return record, calendar.ErrConflict
	}
	var mailbox any
	if c.SendingMailbox != (identity.LogicalMailboxID{}) {
		mailbox = c.SendingMailbox.Bytes()
	}
	if record.ExpectedGeneration > 0 {
		// A reconnect never changes the working connection before it completes:
		// the generation advances only in CompleteCalendarSetup.
		if err = lockCalendarConnection(ctx, tx, c.Account, c.ID, record.ExpectedGeneration); err != nil {
			return record, err
		}
	} else {
		args := []any{c.Account.String(), string(c.ID), c.Generation, c.Enabled, string(c.Kind), c.Endpoint, c.Username, mailbox, c.AttendeeAddress, string(c.Delivery)}
		tag, err := tx.Exec(ctx, "INSERT INTO node_calendar_connections(account_id,id,generation,enabled,provider_kind,endpoint,username,sending_mailbox,attendee_address,delivery_owner) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT DO NOTHING", args...)
		if err != nil {
			return record, err
		}
		if tag.RowsAffected() != 1 {
			return record, calendar.ErrConflict
		}
	}
	var code any
	if record.AuthorizationDigest != ([32]byte{}) {
		code = record.AuthorizationDigest[:]
	}
	_, err = tx.Exec(ctx, "INSERT INTO node_calendar_setup(account_id,operation_id,connection_id,expected_generation,generation,trust_epoch,request_digest,state,authorization_digest) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)", record.Account.String(), record.OperationID, string(record.Connection), record.ExpectedGeneration, record.Generation, record.TrustEpoch, record.Digest[:], string(record.State), code)
	if err != nil {
		return record, err
	}
	return record, tx.Commit(ctx)
}
func (r *Repository) AdvanceCalendarSetup(ctx context.Context, record calendar.SetupRecord, from, to calendar.StepState) error {
	if !(from == "pending" && to == "in_flight" || from == "in_flight" && (to == "confirmed" || to == "uncertain" || to == "failed")) {
		return calendar.ErrConflict
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Same lock order as admission and disconnect: account setup lock, then the
	// connection row, then (for supersession) other connection rows.
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(coalesce(current_setting('plainpost.tenant_id', true), '') || '/' || $1, $2))", record.Account.String()+"/calendar-setup", int64(0)); err != nil {
		return err
	}
	// Before completion the connection row keeps its pre-setup generation.
	if err = lockCalendarConnection(ctx, tx, record.Account, record.Connection, calendarSetupRowGeneration(record)); err != nil {
		return err
	}
	var expected uint64
	err = tx.QueryRow(ctx, "UPDATE node_calendar_setup SET state=$1,terminal_result=$9 WHERE account_id=$2 AND operation_id=$3 AND connection_id=$4 AND generation=$5 AND trust_epoch=$6 AND request_digest=$7 AND state=$8 RETURNING expected_generation", string(to), record.Account.String(), record.OperationID, string(record.Connection), record.Generation, record.TrustEpoch, record.Digest[:], string(from), calendarSetupResultValue(record.Result)).Scan(&expected)
	if errors.Is(err, pgx.ErrNoRows) {
		return calendar.ErrConflict
	}
	if err != nil {
		return err
	}
	if expected == 0 && (to == "uncertain" || to == "failed") {
		// A failed creation stays visible with its failure state but is never
		// enabled for sync, responses or identity.
		if _, err = tx.Exec(ctx, "UPDATE node_calendar_connections SET enabled=false WHERE account_id=$1 AND id=$2", record.Account.String(), string(record.Connection)); err != nil {
			return err
		}
		for _, statement := range []string{
			"DELETE FROM node_calendar_collections WHERE account_id=$1 AND connection_id=$2",
			"DELETE FROM node_secrets WHERE account_id=$1 AND scope='calendar' AND calendar_connection=$2",
		} {
			if _, err = tx.Exec(ctx, statement, record.Account.String(), string(record.Connection)); err != nil {
				return err
			}
		}
		if err = supersedeFailedCalendarCreations(ctx, tx, record.Account, record.Connection); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// calendarSetupRowGeneration is the connection generation before a setup
// completes: one for a creation, the expected generation for a reconnect.
func calendarSetupRowGeneration(record calendar.SetupRecord) uint64 {
	if record.ExpectedGeneration > 0 {
		return record.ExpectedGeneration
	}
	return record.Generation
}

// supersedeFailedCalendarCreations keeps only the newest failed or abandoned
// connection-creation attempt visible. An older attempt is one whose current
// generation was created by a setup (expected generation zero) that settled
// uncertain or failed; it is retired like a disconnect (generation fenced,
// disabled, setup material and catalog erased) while its non-secret setup row
// and redacted terminal result remain for exact retries and code-reuse fences.
// Failed reconfiguration of an existing connection is never superseded.
func supersedeFailedCalendarCreations(ctx context.Context, tx pgx.Tx, account identity.AccountID, newest calendar.ConnectionID) error {
	rows, err := tx.Query(ctx, `UPDATE node_calendar_connections c SET enabled=false,generation=c.generation+1
 FROM node_calendar_setup s
 WHERE c.account_id=$1 AND c.id<>$2 AND NOT c.enabled
 AND s.account_id=c.account_id AND s.connection_id=c.id AND s.generation=c.generation
 AND s.expected_generation=0 AND s.state IN ('uncertain','failed')
 RETURNING c.id::text`, account.String(), string(newest))
	if err != nil {
		return err
	}
	var retired []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		retired = append(retired, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, statement := range []string{
		"DELETE FROM node_calendar_collections WHERE account_id=$1 AND connection_id::text=ANY($2)",
		"DELETE FROM node_secrets WHERE account_id=$1 AND scope='calendar' AND calendar_connection::text=ANY($2)",
	} {
		if _, err = tx.Exec(ctx, statement, account.String(), retired); err != nil {
			return err
		}
	}
	return nil
}
func (r *Repository) CalendarEvent(ctx context.Context, a identity.AccountID, id calendar.EventID) (calendar.Event, error) {
	return r.calendarEvent(ctx, a, id, true)
}
func (r *Repository) calendarEvent(ctx context.Context, a identity.AccountID, id calendar.EventID, current bool) (calendar.Event, error) {
	var data []byte
	var etag string
	err := r.pool.QueryRow(ctx, `SELECT e.event,r.etag FROM node_calendar_events e JOIN node_calendar_connections c ON c.account_id=e.account_id AND c.id=e.connection_id JOIN node_calendar_resources r ON r.account_id=e.account_id AND r.connection_id=e.connection_id AND r.calendar_id=e.calendar_id AND r.provider_id=e.provider_id WHERE e.account_id=$1 AND e.event_id=$2 AND c.enabled AND NOT r.tombstone`, a.String(), string(id)).Scan(&data, &etag)
	if errors.Is(err, pgx.ErrNoRows) {
		return calendar.Event{}, calendar.ErrNotFound
	}
	if err != nil {
		return calendar.Event{}, err
	}
	var event calendar.Event
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err = d.Decode(&event); err != nil || event.Key.Account != a || event.ID != id {
		return calendar.Event{}, calendar.ErrInvalid
	}
	if current && event.Revision != etag {
		return calendar.Event{}, calendar.ErrConflict
	}
	return event, nil
}

var _ calendar.SetupStore = (*Repository)(nil)

func (r *Repository) CompleteCalendarSetup(ctx context.Context, record calendar.SetupRecord, c calendar.Connection, cols []calendar.Collection) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if c.Account != record.Account || c.ID != record.Connection || c.Generation != record.Generation {
		return calendar.ErrInvalid
	}
	if len(cols) > calendar.MaxConnectionCalendars {
		return calendar.ErrCalendarLimit
	}
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(coalesce(current_setting('plainpost.tenant_id', true), '') || '/' || $1, $2))", record.Account.String()+"/calendar-setup", int64(0)); err != nil {
		return err
	}
	old, err := readCalendarSetup(ctx, tx, record.Account, record.OperationID)
	if err != nil {
		return err
	}
	if old.Digest != record.Digest || old.TrustEpoch != record.TrustEpoch || old.State != "in_flight" || old.Connection != record.Connection || old.Generation != record.Generation || old.ExpectedGeneration != record.ExpectedGeneration {
		return calendar.ErrConflict
	}
	if err = lockCalendarConnection(ctx, tx, c.Account, c.ID, calendarSetupRowGeneration(record)); err != nil {
		return err
	}
	var mailbox any
	if c.SendingMailbox != (identity.LogicalMailboxID{}) {
		mailbox = c.SendingMailbox.Bytes()
	}
	// The generation advances only here, atomically with the new configuration.
	if _, err = tx.Exec(ctx, "UPDATE node_calendar_connections SET generation=$3,enabled=true,provider_kind=$4,endpoint=$5,username=$6,sending_mailbox=$7,attendee_address=$8,delivery_owner=$9 WHERE account_id=$1 AND id=$2", c.Account.String(), string(c.ID), c.Generation, string(c.Kind), c.Endpoint, c.Username, mailbox, c.AttendeeAddress, string(c.Delivery)); err != nil {
		return err
	}
	if record.ExpectedGeneration > 0 {
		// Work admitted under the replaced generation can never run: settle it so
		// receipts resolve. A step that may have started stays uncertain.
		if _, err = tx.Exec(ctx, `UPDATE node_calendar_operations SET
 calendar_state=CASE calendar_state WHEN 'pending' THEN 'failed' WHEN 'in_flight' THEN 'uncertain' ELSE calendar_state END,
 delivery_state=CASE WHEN delivery_state='pending' AND calendar_state='pending' THEN 'not_needed' WHEN delivery_state='pending' THEN 'failed' WHEN delivery_state='in_flight' THEN 'uncertain' ELSE delivery_state END,
 result_code='stale_generation',lease_owner=NULL,lease_until=NULL
 WHERE account_id=$1 AND connection_id=$2 AND connection_generation<>$3 AND (calendar_state IN ('pending','in_flight','uncertain') OR delivery_state IN ('pending','in_flight'))`, c.Account.String(), string(c.ID), c.Generation); err != nil {
			return err
		}
	}
	// A new setup generation must not retain collections from old credentials.
	if _, err = tx.Exec(ctx, "DELETE FROM node_calendar_collections WHERE account_id=$1 AND connection_id=$2", c.Account.String(), string(c.ID)); err != nil {
		return err
	}
	for _, col := range cols {
		if col.Connection != c.ID || col.ID == "" || col.ProviderID == "" {
			return calendar.ErrInvalid
		}
		_, err = tx.Exec(ctx, "INSERT INTO node_calendar_collections(account_id,connection_id,id,resource_url,name,color,timezone,writable,scheduling,sync_collection,unreadable) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)", c.Account.String(), string(c.ID), string(col.ID), col.ProviderID, col.Name, col.Color, col.Timezone, col.Writable, col.Scheduling, col.SyncCollection, col.Unreadable)
		if err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, "UPDATE node_calendar_setup SET state='confirmed',terminal_result=$3 WHERE account_id=$1 AND operation_id=$2", record.Account.String(), record.OperationID, calendarSetupResultValue(record.Result)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *Repository) DisconnectCalendar(ctx context.Context, op calendar.SetupRecord) (calendar.Connection, error) {
	if !calendarConnectionValid(op.Account, op.Connection) || op.ExpectedGeneration == 0 || op.Generation != op.ExpectedGeneration+1 || op.Generation > nodecalendarv1.CounterMaximum || op.TrustEpoch == 0 || len(op.OperationID) == 0 || len(op.OperationID) > 128 {
		return calendar.Connection{}, calendar.ErrInvalid
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return calendar.Connection{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(coalesce(current_setting('plainpost.tenant_id', true), '') || '/' || $1, $2))", op.Account.String()+"/calendar-setup", int64(0)); err != nil {
		return calendar.Connection{}, err
	}
	var digest, result []byte
	var connection string
	var epoch, generation uint64
	err = tx.QueryRow(ctx, "SELECT connection_id,generation,trust_epoch,request_digest,result FROM node_calendar_disconnect WHERE account_id=$1 AND operation_id=$2", op.Account.String(), op.OperationID).Scan(&connection, &generation, &epoch, &digest, &result)
	if err == nil {
		if connection != string(op.Connection) || generation != op.Generation || epoch != op.TrustEpoch || !bytes.Equal(digest, op.Digest[:]) {
			return calendar.Connection{}, calendar.ErrConflict
		}
		var c calendar.Connection
		if json.Unmarshal(result, &c) != nil || c.Account != op.Account {
			return c, calendar.ErrInvalid
		}
		return c, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return calendar.Connection{}, err
	}
	// A failed creation attempt's row is removable too, else it stays listed forever.
	if err = lockRemovableCalendarConnection(ctx, tx, op.Account, op.Connection, op.ExpectedGeneration); err != nil {
		return calendar.Connection{}, err
	}
	c := calendar.Connection{ID: op.Connection, Account: op.Account, Generation: op.Generation, Enabled: false}
	var mailbox []byte
	err = tx.QueryRow(ctx, "SELECT provider_kind,endpoint,username,sending_mailbox,attendee_address,delivery_owner FROM node_calendar_connections WHERE account_id=$1 AND id=$2", op.Account.String(), string(op.Connection)).Scan(&c.Kind, &c.Endpoint, &c.Username, &mailbox, &c.AttendeeAddress, &c.Delivery)
	if err != nil {
		return c, err
	}
	if mailbox != nil {
		c.SendingMailbox, err = identity.NewLogicalMailboxID(mailbox)
		if err != nil {
			return c, err
		}
	}
	if err = retireCalendarConnectionTx(ctx, tx, op.Account, op.Connection); err != nil {
		return c, err
	}
	result, err = json.Marshal(c)
	if err != nil {
		return c, err
	}
	_, err = tx.Exec(ctx, "INSERT INTO node_calendar_disconnect(account_id,operation_id,connection_id,generation,trust_epoch,request_digest,result) VALUES($1,$2,$3,$4,$5,$6,$7)", op.Account.String(), op.OperationID, string(op.Connection), op.Generation, op.TrustEpoch, op.Digest[:], result)
	if err != nil {
		return c, err
	}
	return c, tx.Commit(ctx)
}

func calendarSetupResultValue(result string) any {
	if result == "" {
		return nil
	}
	return []byte(result)
}

// EventResource resolves only a persisted, account-scoped opaque mapping. Read
// the event and raw source together so a concurrent sync cannot mix revisions.
func (r *Repository) EventResource(ctx context.Context, a identity.AccountID, id calendar.EventID) (calendar.Event, calendar.Resource, error) {
	var data []byte
	source := calendar.Resource{Account: a}
	err := r.pool.QueryRow(ctx, `SELECT e.event,x.connection_id,x.calendar_id,x.provider_id,x.provider_kind,x.original_bytes,x.etag,x.schedule_tag,x.tombstone
 FROM node_calendar_events e JOIN node_calendar_resources x ON x.account_id=e.account_id AND x.connection_id=e.connection_id AND x.calendar_id=e.calendar_id AND x.provider_id=e.provider_id
 JOIN node_calendar_connections c ON c.account_id=e.account_id AND c.id=e.connection_id
 WHERE e.account_id=$1 AND e.event_id=$2 AND c.enabled AND NOT x.tombstone`, a.String(), string(id)).Scan(&data, &source.Connection, &source.Calendar, &source.ProviderID, &source.Kind, &source.Data, &source.Revision, &source.ScheduleTag, &source.Deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return calendar.Event{}, calendar.Resource{}, calendar.ErrNotFound
	}
	if err != nil {
		return calendar.Event{}, calendar.Resource{}, err
	}
	var event calendar.Event
	if json.Unmarshal(data, &event) != nil || event.ID != id || event.Key.Account != a || event.Key.Connection != source.Connection || event.Key.Calendar != source.Calendar || event.Key.ProviderID != source.ProviderID || event.Revision != source.Revision {
		return event, source, calendar.ErrConflict
	}
	return event, source, nil
}
