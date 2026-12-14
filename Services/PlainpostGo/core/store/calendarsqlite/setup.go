package calendarsqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/storerules"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The port of internal/node/postgres/calendar_api.go: the setup and disconnect journals. The Node's per-account
// advisory lock is the writer's serialized transaction here. The trust epoch the Node stamps is kept as a column so
// an exact retry compares the same fields on both adapters; the device passes a constant one.

var _ calendar.SetupStore = (*DB)(nil)

func (d *DB) CalendarSetup(ctx context.Context, a identity.AccountID, id string) (calendar.SetupRecord, error) {
	return readSetup(ctx, d.db, a, id)
}

func readSetup(ctx context.Context, q querier, a identity.AccountID, id string) (calendar.SetupRecord, error) {
	record := calendar.SetupRecord{Account: a, OperationID: id}
	var digest, codeDigest, result []byte
	err := q.QueryRowContext(ctx, "SELECT connection_id,expected_generation,generation,trust_epoch,request_digest,state,authorization_digest,terminal_result FROM calendar_setup WHERE account_id=? AND operation_id=?", a.String(), id).
		Scan(&record.Connection, &record.ExpectedGeneration, &record.Generation, &record.TrustEpoch, &digest, &record.State, &codeDigest, &result)
	if errors.Is(err, sql.ErrNoRows) {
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

func setupResultValue(result string) any {
	if result == "" {
		return nil
	}
	return []byte(result)
}

func digestValue(d [32]byte) any {
	if d == ([32]byte{}) {
		return nil
	}
	return d[:]
}

func (d *DB) BeginCalendarSetup(ctx context.Context, record calendar.SetupRecord, c calendar.Connection) (calendar.SetupRecord, error) {
	if !storerules.ConnectionValid(record.Account, record.Connection) || c.Account != record.Account || c.ID != record.Connection || c.Generation != record.Generation || record.Generation != record.ExpectedGeneration+1 || record.Generation > nodecalendarv1.CounterMaximum || record.TrustEpoch == 0 || len(record.OperationID) == 0 || len(record.OperationID) > 128 || record.State != "pending" {
		return record, calendar.ErrInvalid
	}
	out := record
	err := d.update(ctx, func(tx *sql.Tx) error {
		old, err := readSetup(ctx, tx, record.Account, record.OperationID)
		if err == nil {
			out = old
			if old.Digest != record.Digest || old.TrustEpoch != record.TrustEpoch || old.Connection != record.Connection || old.ExpectedGeneration != record.ExpectedGeneration {
				return calendar.ErrConflict
			}
			return nil
		}
		if !errors.Is(err, calendar.ErrNotFound) {
			return err
		}
		var active, consumed bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM calendar_setup WHERE account_id=?1 AND connection_id=?2 AND state IN ('pending','in_flight')),EXISTS(SELECT 1 FROM calendar_setup WHERE account_id=?1 AND authorization_digest=?3)",
			record.Account.String(), string(record.Connection), digestValue(record.AuthorizationDigest)).Scan(&active, &consumed); err != nil {
			return err
		}
		if active || consumed {
			return calendar.ErrConflict
		}
		if record.ExpectedGeneration > 0 {
			// A reconnect never changes the working connection before it completes: the generation advances only in
			// CompleteCalendarSetup.
			if err := lockConnection(ctx, tx, c.Account, c.ID, record.ExpectedGeneration); err != nil {
				return err
			}
		} else {
			result, err := tx.ExecContext(ctx, "INSERT INTO calendar_connections(account_id,id,generation,enabled,provider_kind,endpoint,username,sending_mailbox,attendee_address,delivery_owner) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING",
				c.Account.String(), string(c.ID), c.Generation, c.Enabled, string(c.Kind), c.Endpoint, c.Username, mailboxValue(c.SendingMailbox), c.AttendeeAddress, string(c.Delivery))
			if err != nil {
				return err
			}
			if rowsAffected(result) != 1 {
				return calendar.ErrConflict
			}
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO calendar_setup(account_id,operation_id,connection_id,expected_generation,generation,trust_epoch,request_digest,state,authorization_digest) VALUES(?,?,?,?,?,?,?,?,?)",
			record.Account.String(), record.OperationID, string(record.Connection), record.ExpectedGeneration, record.Generation, record.TrustEpoch, record.Digest[:], string(record.State), digestValue(record.AuthorizationDigest))
		return err
	})
	return out, err
}

// setupRowGeneration is the connection generation before a setup completes: one for a creation, the expected
// generation for a reconnect.
func setupRowGeneration(record calendar.SetupRecord) uint64 {
	if record.ExpectedGeneration > 0 {
		return record.ExpectedGeneration
	}
	return record.Generation
}

func (d *DB) AdvanceCalendarSetup(ctx context.Context, record calendar.SetupRecord, from, to calendar.StepState) error {
	if !(from == "pending" && to == "in_flight" || from == "in_flight" && (to == "confirmed" || to == "uncertain" || to == "failed")) {
		return calendar.ErrConflict
	}
	var retired []calendar.ConnectionID
	err := d.update(ctx, func(tx *sql.Tx) error {
		// Before completion the connection row keeps its pre-setup generation.
		if err := lockConnection(ctx, tx, record.Account, record.Connection, setupRowGeneration(record)); err != nil {
			return err
		}
		var expected uint64
		err := tx.QueryRowContext(ctx, "UPDATE calendar_setup SET state=?1,terminal_result=?9 WHERE account_id=?2 AND operation_id=?3 AND connection_id=?4 AND generation=?5 AND trust_epoch=?6 AND request_digest=?7 AND state=?8 RETURNING expected_generation",
			string(to), record.Account.String(), record.OperationID, string(record.Connection), record.Generation, record.TrustEpoch, record.Digest[:], string(from), setupResultValue(record.Result)).Scan(&expected)
		if errors.Is(err, sql.ErrNoRows) {
			return calendar.ErrConflict
		}
		if err != nil {
			return err
		}
		if expected == 0 && (to == "uncertain" || to == "failed") {
			// A failed creation stays visible with its failure state but is never enabled for sync, responses or
			// identity.
			if _, err := tx.ExecContext(ctx, "UPDATE calendar_connections SET enabled=0 WHERE account_id=? AND id=?", record.Account.String(), string(record.Connection)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM calendar_collections WHERE account_id=? AND connection_id=?", record.Account.String(), string(record.Connection)); err != nil {
				return err
			}
			retired = append(retired, record.Connection)
			superseded, err := supersedeFailedCreations(ctx, tx, record.Account, record.Connection)
			if err != nil {
				return err
			}
			retired = append(retired, superseded...)
		}
		return nil
	})
	if err == nil {
		d.secretsRetired(record.Account, retired...)
	}
	return err
}

// supersedeFailedCreations keeps only the newest failed or abandoned connection-creation attempt visible: an older
// one is retired like a disconnect, while its non-secret setup row and redacted terminal result remain for exact
// retries and code-reuse fences. Failed reconfiguration of an existing connection is never superseded.
func supersedeFailedCreations(ctx context.Context, tx *sql.Tx, account identity.AccountID, newest calendar.ConnectionID) ([]calendar.ConnectionID, error) {
	rows, err := tx.QueryContext(ctx, `UPDATE calendar_connections SET enabled=0,generation=generation+1
 WHERE account_id=?1 AND id<>?2 AND NOT enabled AND EXISTS(SELECT 1 FROM calendar_setup s
 WHERE s.account_id=calendar_connections.account_id AND s.connection_id=calendar_connections.id AND s.generation=calendar_connections.generation
 AND s.expected_generation=0 AND s.state IN ('uncertain','failed'))
 RETURNING id`, account.String(), string(newest))
	if err != nil {
		return nil, err
	}
	var retired []calendar.ConnectionID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		retired = append(retired, calendar.ConnectionID(id))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(retired) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM calendar_collections WHERE account_id=? AND connection_id IN (`+placeholders(len(retired))+`)`, append([]any{account.String()}, stringArgs(retired)...)...); err != nil {
			return nil, err
		}
	}
	return retired, nil
}

func (d *DB) CalendarEvent(ctx context.Context, a identity.AccountID, id calendar.EventID) (calendar.Event, error) {
	var data []byte
	var etag string
	err := d.db.QueryRowContext(ctx, eventQuery, a.String(), string(id)).Scan(&data, &etag)
	if errors.Is(err, sql.ErrNoRows) {
		return calendar.Event{}, calendar.ErrNotFound
	}
	if err != nil {
		return calendar.Event{}, err
	}
	var event calendar.Event
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&event); err != nil || event.Key.Account != a || event.ID != id {
		return calendar.Event{}, calendar.ErrInvalid
	}
	if event.Revision != etag {
		return calendar.Event{}, calendar.ErrConflict
	}
	return event, nil
}

func (d *DB) CompleteCalendarSetup(ctx context.Context, record calendar.SetupRecord, c calendar.Connection, cols []calendar.Collection) error {
	if c.Account != record.Account || c.ID != record.Connection || c.Generation != record.Generation {
		return calendar.ErrInvalid
	}
	if len(cols) > calendar.MaxConnectionCalendars {
		return calendar.ErrCalendarLimit
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		old, err := readSetup(ctx, tx, record.Account, record.OperationID)
		if err != nil {
			return err
		}
		if old.Digest != record.Digest || old.TrustEpoch != record.TrustEpoch || old.State != "in_flight" || old.Connection != record.Connection || old.Generation != record.Generation || old.ExpectedGeneration != record.ExpectedGeneration {
			return calendar.ErrConflict
		}
		if err := lockConnection(ctx, tx, c.Account, c.ID, setupRowGeneration(record)); err != nil {
			return err
		}
		// The generation advances only here, atomically with the new configuration.
		if _, err := tx.ExecContext(ctx, "UPDATE calendar_connections SET generation=?,enabled=1,provider_kind=?,endpoint=?,username=?,sending_mailbox=?,attendee_address=?,delivery_owner=? WHERE account_id=? AND id=?",
			c.Generation, string(c.Kind), c.Endpoint, c.Username, mailboxValue(c.SendingMailbox), c.AttendeeAddress, string(c.Delivery), c.Account.String(), string(c.ID)); err != nil {
			return err
		}
		if record.ExpectedGeneration > 0 {
			// Email delivery may already be in the outbox while still pending here (a crash
			// after enqueue). Preserve it as queued so the outbox decides its outcome.
			// Work admitted under the replaced generation can never run: settle it so receipts resolve. A step that
			// may have started stays uncertain.
			if _, err := tx.ExecContext(ctx, `UPDATE calendar_operations SET
 calendar_state=CASE calendar_state WHEN 'pending' THEN 'failed' WHEN 'in_flight' THEN 'uncertain' ELSE calendar_state END,
 delivery_state=CASE WHEN delivery_state='pending' AND calendar_state='pending' THEN 'not_needed' WHEN delivery_state='pending' AND calendar_state='confirmed' AND delivery_owner='email' THEN 'queued' WHEN delivery_state='pending' THEN 'failed' WHEN delivery_state='in_flight' THEN 'uncertain' ELSE delivery_state END,
 result_code='stale_generation',lease_owner=NULL,lease_until=NULL
 WHERE account_id=? AND connection_id=? AND connection_generation<>? AND (calendar_state IN ('pending','in_flight','uncertain') OR delivery_state IN ('pending','in_flight'))`,
				c.Account.String(), string(c.ID), c.Generation); err != nil {
				return err
			}
		}
		// A new setup generation must not retain collections from old credentials.
		if _, err := tx.ExecContext(ctx, "DELETE FROM calendar_collections WHERE account_id=? AND connection_id=?", c.Account.String(), string(c.ID)); err != nil {
			return err
		}
		for _, col := range cols {
			if col.Connection != c.ID || col.ID == "" || col.ProviderID == "" {
				return calendar.ErrInvalid
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO calendar_collections(account_id,connection_id,id,resource_url,name,color,timezone,writable,scheduling,sync_collection,unreadable) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
				c.Account.String(), string(c.ID), string(col.ID), col.ProviderID, col.Name, col.Color, col.Timezone, col.Writable, col.Scheduling, col.SyncCollection, col.Unreadable); err != nil {
				if isConstraint(err) {
					return calendar.ErrConflict
				}
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE calendar_setup SET state='confirmed',terminal_result=? WHERE account_id=? AND operation_id=?", setupResultValue(record.Result), record.Account.String(), record.OperationID)
		return err
	})
}

func (d *DB) DisconnectCalendar(ctx context.Context, op calendar.SetupRecord) (calendar.Connection, error) {
	if !storerules.ConnectionValid(op.Account, op.Connection) || op.ExpectedGeneration == 0 || op.Generation != op.ExpectedGeneration+1 || op.Generation > nodecalendarv1.CounterMaximum || op.TrustEpoch == 0 || len(op.OperationID) == 0 || len(op.OperationID) > 128 {
		return calendar.Connection{}, calendar.ErrInvalid
	}
	var out calendar.Connection
	retired := false
	err := d.update(ctx, func(tx *sql.Tx) error {
		var digest, result []byte
		var connection string
		var epoch, generation uint64
		err := tx.QueryRowContext(ctx, "SELECT connection_id,generation,trust_epoch,request_digest,result FROM calendar_disconnect WHERE account_id=? AND operation_id=?", op.Account.String(), op.OperationID).Scan(&connection, &generation, &epoch, &digest, &result)
		if err == nil {
			if connection != string(op.Connection) || generation != op.Generation || epoch != op.TrustEpoch || !bytes.Equal(digest, op.Digest[:]) {
				return calendar.ErrConflict
			}
			if json.Unmarshal(result, &out) != nil || out.Account != op.Account {
				return calendar.ErrInvalid
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// A failed creation attempt's row is removable too, else it stays listed forever.
		if err := lockRemovableConnection(ctx, tx, op.Account, op.Connection, op.ExpectedGeneration); err != nil {
			return err
		}
		c := calendar.Connection{ID: op.Connection, Account: op.Account, Generation: op.Generation, Enabled: false}
		var mailbox []byte
		if err := tx.QueryRowContext(ctx, "SELECT provider_kind,endpoint,username,sending_mailbox,attendee_address,delivery_owner FROM calendar_connections WHERE account_id=? AND id=?", op.Account.String(), string(op.Connection)).
			Scan(&c.Kind, &c.Endpoint, &c.Username, &mailbox, &c.AttendeeAddress, &c.Delivery); err != nil {
			return err
		}
		if mailbox != nil {
			if c.SendingMailbox, err = identity.NewLogicalMailboxID(mailbox); err != nil {
				return err
			}
		}
		if err := retireConnection(ctx, tx, op.Account, op.Connection); err != nil {
			return err
		}
		if result, err = json.Marshal(c); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO calendar_disconnect(account_id,operation_id,connection_id,generation,trust_epoch,request_digest,result) VALUES(?,?,?,?,?,?,?)",
			op.Account.String(), op.OperationID, string(op.Connection), op.Generation, op.TrustEpoch, op.Digest[:], result); err != nil {
			return err
		}
		out, retired = c, true
		return nil
	})
	if err == nil && retired {
		d.secretsRetired(op.Account, op.Connection)
	}
	return out, err
}

// EventResource resolves only a persisted, account-scoped opaque mapping. The event and raw source are read
// together so a concurrent sync cannot mix revisions.
func (d *DB) EventResource(ctx context.Context, a identity.AccountID, id calendar.EventID) (calendar.Event, calendar.Resource, error) {
	var data []byte
	source := calendar.Resource{Account: a}
	err := d.db.QueryRowContext(ctx, `SELECT e.event,x.connection_id,x.calendar_id,x.provider_id,x.provider_kind,x.original_bytes,x.etag,x.schedule_tag,x.tombstone
 FROM calendar_events e JOIN calendar_resources x ON x.account_id=e.account_id AND x.connection_id=e.connection_id AND x.calendar_id=e.calendar_id AND x.provider_id=e.provider_id
 JOIN calendar_connections c ON c.account_id=e.account_id AND c.id=e.connection_id
 WHERE e.account_id=? AND e.event_id=? AND c.enabled AND NOT x.tombstone`, a.String(), string(id)).
		Scan(&data, &source.Connection, &source.Calendar, &source.ProviderID, &source.Kind, &source.Data, &source.Revision, &source.ScheduleTag, &source.Deleted)
	if errors.Is(err, sql.ErrNoRows) {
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

// eventQuery reads one projected event with its resource's current revision.
const eventQuery = `SELECT e.event,r.etag FROM calendar_events e JOIN calendar_connections c ON c.account_id=e.account_id AND c.id=e.connection_id
 JOIN calendar_resources r ON r.account_id=e.account_id AND r.connection_id=e.connection_id AND r.calendar_id=e.calendar_id AND r.provider_id=e.provider_id
 WHERE e.account_id=? AND e.event_id=? AND c.enabled AND NOT r.tombstone`
