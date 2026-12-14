package calendarsqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/storerules"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The port of internal/node/postgres/calendar.go. The writer's transactions are IMMEDIATE on its one connection,
// so every write is serialized: what the Node does with row locks (FOR UPDATE) and advisory locks is the
// transaction itself here; the generation checks stay inside it.

var (
	_ calendar.Store                      = (*DB)(nil)
	_ calendar.CollectionSyncFailureStore = (*DB)(nil)
	_ calendar.HiddenResourceStore        = (*DB)(nil)
)

// lockConnection checks, inside the caller's transaction, that a connection is enabled at generation.
func lockConnection(ctx context.Context, q querier, account identity.AccountID, id calendar.ConnectionID, generation uint64) error {
	if !storerules.ConnectionValid(account, id) || generation == 0 || generation >= math.MaxInt64 {
		return calendar.ErrInvalid
	}
	var current uint64
	var enabled bool
	err := q.QueryRowContext(ctx, "SELECT generation,enabled FROM calendar_connections WHERE account_id=? AND id=?", account.String(), string(id)).Scan(&current, &enabled)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!enabled || current != generation) {
		return calendar.ErrStaleGeneration
	}
	return err
}

func mailboxValue(id identity.LogicalMailboxID) any {
	if id == (identity.LogicalMailboxID{}) {
		return nil
	}
	return id.Bytes()
}

// PutConnection uses expected current generation; zero creates generation one.
func (d *DB) PutConnection(ctx context.Context, c calendar.Connection, expected uint64) error {
	if !storerules.ConnectionValid(c.Account, c.ID) || expected >= math.MaxInt64-1 || c.Generation != expected+1 || (c.Kind != "google" && c.Kind != "caldav") || !storerules.OwnerValid(c.Delivery) {
		return calendar.ErrInvalid
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		args := []any{c.Account.String(), string(c.ID), c.Generation, c.Enabled, string(c.Kind), c.Endpoint, c.Username, mailboxValue(c.SendingMailbox), c.AttendeeAddress, string(c.Delivery)}
		query := "INSERT INTO calendar_connections(account_id,id,generation,enabled,provider_kind,endpoint,username,sending_mailbox,attendee_address,delivery_owner) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING"
		if expected != 0 {
			// Disabled UUIDs are terminal: SecretRef has no generation, so reconnect must use a fresh UUID rather
			// than revive an old credential reference.
			query = "UPDATE calendar_connections SET generation=?3,enabled=?4,provider_kind=?5,endpoint=?6,username=?7,sending_mailbox=?8,attendee_address=?9,delivery_owner=?10 WHERE account_id=?1 AND id=?2 AND generation=?11 AND enabled"
			args = append(args, expected)
		}
		result, err := tx.ExecContext(ctx, query, args...)
		if err == nil && rowsAffected(result) != 1 {
			return calendar.ErrStaleGeneration
		}
		return err
	})
}

const connectionColumns = `c.id,c.generation,c.enabled,c.provider_kind,c.endpoint,c.username,c.sending_mailbox,c.attendee_address,c.delivery_owner,
 NOT c.enabled AND EXISTS(SELECT 1 FROM calendar_setup s WHERE s.account_id=c.account_id AND s.connection_id=c.id AND s.generation=c.generation AND s.expected_generation=0 AND s.state IN ('failed','uncertain'))`

func scanConnection(rows interface{ Scan(...any) error }, account identity.AccountID) (calendar.Connection, error) {
	c := calendar.Connection{Account: account}
	var mailbox []byte
	if err := rows.Scan(&c.ID, &c.Generation, &c.Enabled, &c.Kind, &c.Endpoint, &c.Username, &mailbox, &c.AttendeeAddress, &c.Delivery, &c.SetupFailed); err != nil {
		return c, err
	}
	if mailbox != nil {
		id, err := identity.NewLogicalMailboxID(mailbox)
		if err != nil {
			return c, err
		}
		c.SendingMailbox = id
	}
	return c, nil
}

func (d *DB) Connections(ctx context.Context, account identity.AccountID) ([]calendar.Connection, error) {
	if account.IsZero() {
		return nil, calendar.ErrInvalid
	}
	return connections(ctx, d.db, account)
}

func connections(ctx context.Context, q querier, account identity.AccountID) ([]calendar.Connection, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+connectionColumns+` FROM calendar_connections c WHERE c.account_id=? ORDER BY c.id`, account.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []calendar.Connection{}
	for rows.Next() {
		c, err := scanConnection(rows, account)
		if err != nil {
			return nil, err
		}
		result = append(result, c)
	}
	return result, rows.Err()
}

func (d *DB) PutCollections(ctx context.Context, account identity.AccountID, connection calendar.ConnectionID, generation uint64, collections []calendar.Collection) error {
	if len(collections) > calendar.MaxConnectionCalendars {
		return calendar.ErrCalendarLimit
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		if err := lockConnection(ctx, tx, account, connection, generation); err != nil {
			return err
		}
		seen := map[calendar.CalendarID]bool{}
		for _, c := range collections {
			if c.ID == "" || c.Connection != connection || c.ProviderID == "" || seen[c.ID] {
				return calendar.ErrInvalid
			}
			seen[c.ID] = true
			if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_collections(account_id,connection_id,id,resource_url,name,color,timezone,writable,scheduling,sync_collection,unreadable) VALUES(?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(account_id,connection_id,id) DO UPDATE SET resource_url=excluded.resource_url,name=excluded.name,color=excluded.color,timezone=excluded.timezone,writable=excluded.writable,scheduling=excluded.scheduling,sync_collection=excluded.sync_collection,unreadable=excluded.unreadable`,
				account.String(), string(connection), string(c.ID), c.ProviderID, c.Name, c.Color, c.Timezone, c.Writable, c.Scheduling, c.SyncCollection, c.Unreadable); err != nil {
				if isConstraint(err) {
					// The calendar ID is another connection's (one ID per account).
					return calendar.ErrConflict
				}
				return err
			}
		}
		return nil
	})
}

func (d *DB) CommitBatch(ctx context.Context, account identity.AccountID, connection calendar.ConnectionID, generation uint64, id calendar.CalendarID, batch calendar.Batch) error {
	if !batch.Complete {
		return calendar.ErrIncompleteBatch
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		if err := lockConnection(ctx, tx, account, connection, generation); err != nil {
			return err
		}
		return commitBatch(ctx, tx, account, connection, generation, id, batch, d.now())
	})
}

func commitBatch(ctx context.Context, tx *sql.Tx, account identity.AccountID, connection calendar.ConnectionID, generation uint64, id calendar.CalendarID, batch calendar.Batch, completedAt time.Time) error {
	if !batch.Complete {
		return calendar.ErrIncompleteBatch
	}
	var collection int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM calendar_collections WHERE account_id=? AND connection_id=? AND id=?", account.String(), string(connection), string(id)).Scan(&collection); err != nil {
		return err
	}
	if collection == 0 {
		// The Node's foreign key refuses a batch of an unknown calendar.
		return calendar.ErrInvalid
	}
	if batch.Reset {
		if _, err := tx.ExecContext(ctx, "DELETE FROM calendar_resources WHERE account_id=? AND connection_id=? AND calendar_id=?", account.String(), string(connection), string(id)); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, resource := range batch.Resources {
		if resource.Account != account || resource.Connection != connection || resource.Calendar != id || resource.ProviderID == "" || seen[resource.ProviderID] || (resource.Kind != "caldav" && resource.Kind != "google") {
			return calendar.ErrInvalid
		}
		seen[resource.ProviderID] = true
		// A tombstone without bytes keeps its stored bytes, and so its span.
		spanStart, spanEnd := storerules.ResourceSpan(resource)
		if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_resources(account_id,connection_id,calendar_id,provider_id,provider_kind,original_bytes,etag,schedule_tag,tombstone,span_start,span_end) VALUES(?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(account_id,connection_id,calendar_id,provider_id) DO UPDATE SET provider_kind=excluded.provider_kind,original_bytes=CASE WHEN excluded.tombstone AND length(excluded.original_bytes)=0 THEN calendar_resources.original_bytes ELSE excluded.original_bytes END,etag=excluded.etag,schedule_tag=excluded.schedule_tag,tombstone=excluded.tombstone,
 span_start=CASE WHEN excluded.tombstone AND length(excluded.original_bytes)=0 THEN calendar_resources.span_start ELSE excluded.span_start END,
 span_end=CASE WHEN excluded.tombstone AND length(excluded.original_bytes)=0 THEN calendar_resources.span_end ELSE excluded.span_end END`,
			account.String(), string(connection), string(id), resource.ProviderID, string(resource.Kind), nonNilBytes(resource.Data), resource.Revision, resource.ScheduleTag, resource.Deleted, spanStart, spanEnd); err != nil {
			return err
		}
		// Any resource revision invalidates its prior projected event coordinates.
		if _, err := tx.ExecContext(ctx, "DELETE FROM calendar_events WHERE account_id=? AND connection_id=? AND calendar_id=? AND provider_id=?", account.String(), string(connection), string(id), resource.ProviderID); err != nil {
			return err
		}
		// The UID index is rebuilt from exactly the committed bytes.
		if err := indexResource(ctx, tx, account, resource); err != nil {
			return err
		}
	}
	// A batch fetched from an empty checkpoint (first synchronization, or reset) or a reset batch enumerates the
	// whole collection, so its committed index is complete.
	var previous string
	if err := tx.QueryRowContext(ctx, "SELECT checkpoint FROM calendar_sync_generations WHERE account_id=? AND connection_id=? AND calendar_id=?", account.String(), string(connection), string(id)).Scan(&previous); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	complete := batch.Reset || previous == ""
	if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_sync_generations(account_id,connection_id,calendar_id,connection_generation,revision,checkpoint,completed_at,uid_indexed) VALUES(?,?,?,?,1,?,?,?)
 ON CONFLICT(account_id,connection_id,calendar_id) DO UPDATE SET connection_generation=excluded.connection_generation,revision=calendar_sync_generations.revision+1,checkpoint=excluded.checkpoint,completed_at=excluded.completed_at,uid_indexed=calendar_sync_generations.uid_indexed OR excluded.uid_indexed`,
		account.String(), string(connection), string(id), generation, batch.Checkpoint, nanos(completedAt), complete); err != nil {
		return err
	}
	// A complete synchronization proves the calendar can be synced again.
	_, err := tx.ExecContext(ctx, "UPDATE calendar_collections SET sync_blocked='' WHERE account_id=? AND connection_id=? AND id=? AND sync_blocked<>''", account.String(), string(connection), string(id))
	return err
}

// MarkCollectionUnsyncable records a permanent synchronization failure for one calendar of the current
// connection generation.
func (d *DB) MarkCollectionUnsyncable(ctx context.Context, conn calendar.Connection, id calendar.CalendarID, code string) error {
	if conn.Account.IsZero() || id == "" || code == "" || len(code) > 64 {
		return calendar.ErrInvalid
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE calendar_collections SET sync_blocked=? WHERE account_id=? AND connection_id=? AND id=?
 AND EXISTS(SELECT 1 FROM calendar_connections c WHERE c.account_id=calendar_collections.account_id AND c.id=calendar_collections.connection_id AND c.enabled AND c.generation=?)`,
			code, conn.Account.String(), string(conn.ID), string(id), conn.Generation)
		return err
	})
}

// hiddenByConfirmedDecline is the condition that hides a resource x: a confirmed declined copy at its revision.
const hiddenByConfirmedDecline = `EXISTS(SELECT 1 FROM calendar_operations o WHERE o.account_id=x.account_id AND o.connection_id=x.connection_id AND o.hidden_provider_id=x.provider_id AND o.calendar_state='confirmed' AND o.revision=x.etag)`

// Resources is the window's read: the stored resources of calendars on enabled connections, without hidden declined
// copies.
func (d *DB) Resources(ctx context.Context, account identity.AccountID, calendars []calendar.CalendarID) ([]calendar.Resource, error) {
	if account.IsZero() {
		return nil, calendar.ErrInvalid
	}
	result := []calendar.Resource{}
	if len(calendars) == 0 {
		return result, nil
	}
	rows, err := d.db.QueryContext(ctx, resourcesQuery(len(calendars)), append([]any{account.String()}, stringArgs(calendars)...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		resource := calendar.Resource{Account: account}
		if err := rows.Scan(&resource.Connection, &resource.Calendar, &resource.ProviderID, &resource.Kind, &resource.Data, &resource.Revision, &resource.ScheduleTag, &resource.Deleted); err != nil {
			return nil, err
		}
		result = append(result, resource)
	}
	return result, rows.Err()
}

// WindowResources is Resources narrowed to the resources whose stored span (storerules.ResourceSpan) overlaps w:
// the window read's selection, through calendar_resources_window rather than the calendar's every resource.
func (d *DB) WindowResources(ctx context.Context, account identity.AccountID, calendars []calendar.CalendarID, w calendar.Window) ([]calendar.Resource, error) {
	if account.IsZero() {
		return nil, calendar.ErrInvalid
	}
	result := []calendar.Resource{}
	if len(calendars) == 0 {
		return result, nil
	}
	args := append([]any{account.String()}, stringArgs(calendars)...)
	args = append(args, nanos(w.Start), nanos(w.End))
	rows, err := d.db.QueryContext(ctx, windowResourcesQuery(len(calendars)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		resource := calendar.Resource{Account: account}
		if err := rows.Scan(&resource.Connection, &resource.Calendar, &resource.ProviderID, &resource.Kind, &resource.Data, &resource.Revision, &resource.ScheduleTag, &resource.Deleted); err != nil {
			return nil, err
		}
		result = append(result, resource)
	}
	return result, rows.Err()
}

func windowResourcesQuery(n int) string {
	return `SELECT x.connection_id,x.calendar_id,x.provider_id,x.provider_kind,x.original_bytes,x.etag,x.schedule_tag,x.tombstone
 FROM calendar_resources x INDEXED BY calendar_resources_window JOIN calendar_connections c ON c.account_id=x.account_id AND c.id=x.connection_id
 WHERE x.account_id=? AND x.calendar_id IN (` + placeholders(n) + `) AND x.span_end>? AND x.span_start<? AND c.enabled AND NOT ` + hiddenByConfirmedDecline + `
 ORDER BY x.calendar_id,x.provider_id`
}

func resourcesQuery(n int) string {
	return `SELECT x.connection_id,x.calendar_id,x.provider_id,x.provider_kind,x.original_bytes,x.etag,x.schedule_tag,x.tombstone
 FROM calendar_resources x JOIN calendar_connections c ON c.account_id=x.account_id AND c.id=x.connection_id
 WHERE x.account_id=? AND x.calendar_id IN (` + placeholders(n) + `) AND c.enabled AND NOT ` + hiddenByConfirmedDecline + `
 ORDER BY x.calendar_id,x.provider_id`
}

func (d *DB) Disconnect(ctx context.Context, account identity.AccountID, connection calendar.ConnectionID, generation uint64) error {
	if generation >= math.MaxInt64 {
		return calendar.ErrInvalid
	}
	err := d.update(ctx, func(tx *sql.Tx) error {
		if err := lockConnection(ctx, tx, account, connection, generation); err != nil {
			return err
		}
		return retireConnection(ctx, tx, account, connection)
	})
	if err == nil {
		d.secretsRetired(account, connection)
	}
	return err
}

func (d *DB) secretsRetired(account identity.AccountID, connections ...calendar.ConnectionID) {
	if d.opts.SecretsRetired != nil && len(connections) > 0 {
		d.opts.SecretsRetired(account, connections)
	}
}

// lockRemovableConnection checks a connection the person can remove: a working one at the expected generation, or
// the visible failed row of a connection-creation attempt (Settings shows it as "Setup didn't finish").
func lockRemovableConnection(ctx context.Context, tx *sql.Tx, account identity.AccountID, id calendar.ConnectionID, generation uint64) error {
	if !storerules.ConnectionValid(account, id) || generation == 0 || generation >= math.MaxInt64 {
		return calendar.ErrInvalid
	}
	var current uint64
	var enabled, failed bool
	err := tx.QueryRowContext(ctx, `SELECT c.generation,c.enabled,
 EXISTS(SELECT 1 FROM calendar_setup s WHERE s.account_id=c.account_id AND s.connection_id=c.id AND s.generation=c.generation AND s.expected_generation=0 AND s.state IN ('failed','uncertain'))
 FROM calendar_connections c WHERE c.account_id=? AND c.id=?`, account.String(), string(id)).Scan(&current, &enabled, &failed)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!(enabled || failed) || current != generation) {
		return calendar.ErrStaleGeneration
	}
	return err
}

// scrubFrozen removes a frozen operation's provider payloads and MIME, as the Node's jsonb #- does.
func scrubFrozen(frozen []byte) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(frozen, &doc); err != nil {
		return nil, err
	}
	drop := func(key, member string) error {
		raw, ok := doc[key]
		if !ok {
			return nil
		}
		var inner map[string]json.RawMessage
		if err := json.Unmarshal(raw, &inner); err != nil || inner == nil {
			return err
		}
		delete(inner, member)
		b, err := json.Marshal(inner)
		doc[key] = b
		return err
	}
	for _, path := range [][2]string{{"Source", "data"}, {"Prepared", "data"}, {"Mail", "MIME"}} {
		if err := drop(path[0], path[1]); err != nil {
			return nil, err
		}
	}
	return json.Marshal(doc)
}

// retireConnection fences and erases a connection inside the caller's transaction.
func retireConnection(ctx context.Context, tx *sql.Tx, account identity.AccountID, connection calendar.ConnectionID) error {
	// Fence first, then erase.
	if _, err := tx.ExecContext(ctx, "UPDATE calendar_connections SET enabled=0,generation=generation+1 WHERE account_id=? AND id=?", account.String(), string(connection)); err != nil {
		return err
	}
	// Non-secret operation/code digests and redacted terminal results survive a disconnect so delayed setup
	// requests cannot recreate the connection or exchange a consumed authorization code.
	if _, err := tx.ExecContext(ctx, "UPDATE calendar_setup SET state='uncertain' WHERE account_id=? AND connection_id=? AND state IN ('pending','in_flight')", account.String(), string(connection)); err != nil {
		return err
	}
	// A response whose external effect may have happened keeps its receipt and dedupe identity, so the same intent
	// after reconnecting cannot send again. Its frozen provider payloads and MIME are scrubbed; other work is erased.
	rows, err := tx.QueryContext(ctx, `SELECT operation_id,frozen_operation FROM calendar_operations WHERE account_id=? AND connection_id=? AND frozen_operation IS NOT NULL AND NOT payload_scrubbed
 AND (calendar_state IN ('in_flight','uncertain','confirmed') OR delivery_state IN ('in_flight','uncertain','confirmed'))`, account.String(), string(connection))
	if err != nil {
		return err
	}
	type scrub struct {
		id     string
		frozen []byte
	}
	var scrubs []scrub
	for rows.Next() {
		var s scrub
		if err := rows.Scan(&s.id, &s.frozen); err != nil {
			rows.Close()
			return err
		}
		scrubs = append(scrubs, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, s := range scrubs {
		scrubbed, err := scrubFrozen(s.frozen)
		if err != nil {
			return calendar.ErrInvalid
		}
		if _, err := tx.ExecContext(ctx, "UPDATE calendar_operations SET payload_scrubbed=1,lease_owner=NULL,lease_until=NULL,frozen_operation=? WHERE account_id=? AND operation_id=?", scrubbed, account.String(), s.id); err != nil {
			return err
		}
	}
	// Email delivery may already be in the outbox while still pending here (a crash
	// after enqueue). Preserve it as queued so the outbox decides its outcome.
	// Retained work can never run again on this connection, so every retained receipt becomes terminal, as a
	// reconnect settles old-generation work: a step that may have started is uncertain, an undispatched one failed.
	if _, err := tx.ExecContext(ctx, `UPDATE calendar_operations SET
 calendar_state=CASE calendar_state WHEN 'pending' THEN 'failed' WHEN 'in_flight' THEN 'uncertain' ELSE calendar_state END,
 delivery_state=CASE WHEN delivery_state='pending' AND calendar_state='pending' THEN 'not_needed' WHEN delivery_state='pending' AND calendar_state='confirmed' AND delivery_owner='email' THEN 'queued' WHEN delivery_state='pending' THEN 'failed' WHEN delivery_state='in_flight' THEN 'uncertain' ELSE delivery_state END,
 result_code='disconnected',lease_owner=NULL,lease_until=NULL
 WHERE account_id=? AND connection_id=? AND payload_scrubbed
 AND (calendar_state IN ('pending','in_flight','uncertain') OR delivery_state IN ('pending','in_flight'))`, account.String(), string(connection)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM calendar_operations WHERE account_id=? AND connection_id=? AND NOT payload_scrubbed", account.String(), string(connection)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM calendar_collections WHERE account_id=? AND connection_id=?", account.String(), string(connection))
	return err
}

// PublishProjection atomically publishes coordinates derived only from trusted provider resources. The connection
// check fences disconnect and every writer; checkpoint and resource revisions fence stale bounded-window readers.
func (d *DB) PublishProjection(ctx context.Context, account identity.AccountID, connection calendar.ConnectionID, generation uint64, id calendar.CalendarID, expected string, batch *calendar.Batch, completedAt time.Time, events []calendar.Event) error {
	if batch != nil && completedAt.IsZero() {
		return calendar.ErrInvalid
	}
	if batch != nil && !batch.Complete {
		return calendar.ErrIncompleteBatch
	}
	key := publishedKey{account: account, connection: connection, calendar: id}
	if batch == nil && d.published.unchanged(key, generation, expected, events) {
		return nil
	}
	var before uint64
	write := d.updateCounted
	if batch == nil {
		// An extending publication writes only its calendar's rows, which its own record keeps: it doesn't count as
		// another write for the memo (published.go).
		before = d.published.writes.Load()
		write = d.updateUncounted
	}
	after, err := write(ctx, func(tx *sql.Tx) error {
		if err := lockConnection(ctx, tx, account, connection, generation); err != nil {
			return err
		}
		var checkpoint string
		var completedGeneration uint64
		err := tx.QueryRowContext(ctx, "SELECT checkpoint,connection_generation FROM calendar_sync_generations WHERE account_id=? AND connection_id=? AND calendar_id=?", account.String(), string(connection), string(id)).Scan(&checkpoint, &completedGeneration)
		if errors.Is(err, sql.ErrNoRows) {
			if batch == nil || expected != "" {
				return calendar.ErrConflict
			}
		} else if err != nil {
			return err
		} else if checkpoint != expected || (batch == nil && completedGeneration != generation) {
			return calendar.ErrConflict
		}
		if batch != nil {
			if err := commitBatch(ctx, tx, account, connection, generation, id, *batch, completedAt); err != nil {
				return err
			}
			// A new resource generation invalidates the old bounded projection as a whole: an exception can
			// suppress a slot mapped to a different resource.
			if _, err := tx.ExecContext(ctx, "DELETE FROM calendar_events WHERE account_id=? AND connection_id=? AND calendar_id=?", account.String(), string(connection), string(id)); err != nil {
				return err
			}
		}
		seen := map[calendar.EventID]bool{}
		for _, event := range events {
			if event.ID == "" || event.Key.Account != account || event.Key.Connection != connection || event.Key.Calendar != id || event.Key.ProviderID == "" || event.Key.UID == "" || seen[event.ID] {
				return calendar.ErrInvalid
			}
			seen[event.ID] = true
			var revision string
			var tombstone bool
			err := tx.QueryRowContext(ctx, "SELECT etag,tombstone FROM calendar_resources WHERE account_id=? AND connection_id=? AND calendar_id=? AND provider_id=?", account.String(), string(connection), string(id), event.Key.ProviderID).Scan(&revision, &tombstone)
			if errors.Is(err, sql.ErrNoRows) || err == nil && (tombstone || revision != event.Revision) {
				return calendar.ErrConflict
			}
			if err != nil {
				return err
			}
			data, err := json.Marshal(event)
			if err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `INSERT INTO calendar_events(account_id,connection_id,calendar_id,event_id,provider_id,recurrence_id,event) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(account_id,event_id) DO UPDATE SET event=excluded.event
 WHERE calendar_events.connection_id=excluded.connection_id AND calendar_events.calendar_id=excluded.calendar_id AND calendar_events.provider_id=excluded.provider_id AND calendar_events.recurrence_id=excluded.recurrence_id`,
				account.String(), string(connection), string(id), string(event.ID), event.Key.ProviderID, event.Key.RecurrenceID, data)
			if err != nil {
				return err
			}
			if rowsAffected(result) != 1 {
				return calendar.ErrConflict
			}
		}
		return nil
	})
	if err == nil && batch == nil && d.role == store.Writer {
		d.published.record(key, before, after, generation, expected, events)
	}
	return err
}

func (d *DB) Collections(ctx context.Context, account identity.AccountID, ids []calendar.CalendarID) ([]calendar.Collection, error) {
	if account.IsZero() {
		return nil, calendar.ErrInvalid
	}
	return collections(ctx, d.db, account, ids)
}

// collections: a nil selection means every enabled collection; an empty one selects none.
func collections(ctx context.Context, q querier, account identity.AccountID, ids []calendar.CalendarID) ([]calendar.Collection, error) {
	out := []calendar.Collection{}
	if ids != nil && len(ids) == 0 {
		return out, nil
	}
	query := `SELECT x.id,x.connection_id,x.resource_url,x.name,x.color,x.timezone,x.writable,x.scheduling,x.sync_collection,x.unreadable
 FROM calendar_collections x JOIN calendar_connections c ON c.account_id=x.account_id AND c.id=x.connection_id WHERE x.account_id=? AND c.enabled`
	args := []any{account.String()}
	if ids != nil {
		query += ` AND x.id IN (` + placeholders(len(ids)) + `)`
		args = append(args, stringArgs(ids)...)
	}
	rows, err := q.QueryContext(ctx, query+` ORDER BY x.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c calendar.Collection
		if err := rows.Scan(&c.ID, &c.Connection, &c.ProviderID, &c.Name, &c.Color, &c.Timezone, &c.Writable, &c.Scheduling, &c.SyncCollection, &c.Unreadable); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (d *DB) Checkpoint(ctx context.Context, account identity.AccountID, id calendar.CalendarID) (string, error) {
	if account.IsZero() {
		return "", calendar.ErrInvalid
	}
	var checkpoint string
	err := d.db.QueryRowContext(ctx, checkpointQuery, account.String(), string(id)).Scan(&checkpoint)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return checkpoint, err
}

func (d *DB) RefreshedAt(ctx context.Context, account identity.AccountID, id calendar.CalendarID) (time.Time, error) {
	if account.IsZero() {
		return time.Time{}, calendar.ErrInvalid
	}
	var at int64
	err := d.db.QueryRowContext(ctx, refreshedAtQuery, account.String(), string(id)).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return fromNanos(at), nil
}

// isConstraint matches a constraint failure (UNIQUE, CHECK, FOREIGN KEY, NOT NULL) by its message: the driver's
// typed errors don't exist without cgo, and this package builds there.
func isConstraint(err error) bool {
	return err != nil && containsAny(err.Error(), "constraint failed", "FOREIGN KEY constraint")
}

// checkpointQuery is a calendar's sync checkpoint on an enabled connection (a window read).
const checkpointQuery = `SELECT g.checkpoint FROM calendar_sync_generations g INDEXED BY calendar_sync_generations_calendar JOIN calendar_connections c ON c.account_id=g.account_id AND c.id=g.connection_id WHERE g.account_id=? AND g.calendar_id=? AND c.enabled`

// refreshedAtQuery is when a calendar last synchronized completely at its connection's generation.
const refreshedAtQuery = `SELECT g.completed_at FROM calendar_sync_generations g INDEXED BY calendar_sync_generations_calendar JOIN calendar_connections c ON c.account_id=g.account_id AND c.id=g.connection_id WHERE g.account_id=? AND g.calendar_id=? AND c.enabled AND c.generation=g.connection_generation`
