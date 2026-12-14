package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
)

var _ calendar.Store = (*Repository)(nil)

// Locking the connection serializes all commits with configuration changes and
// disconnect. The generation check happens inside the transaction, not before it.
func lockCalendarConnection(ctx context.Context, tx pgx.Tx, account identity.AccountID, id calendar.ConnectionID, generation uint64) error {
	if !calendarConnectionValid(account, id) || generation == 0 {
		return calendar.ErrInvalid
	}
	var current uint64
	var enabled bool
	err := tx.QueryRow(ctx, "SELECT generation,enabled FROM node_calendar_connections WHERE account_id=$1 AND id=$2 FOR UPDATE", account.String(), string(id)).Scan(&current, &enabled)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!enabled || current != generation) {
		return calendar.ErrStaleGeneration
	}
	return err
}

func (r *Repository) PutConnection(ctx context.Context, c calendar.Connection, expected uint64) error {
	if !calendarConnectionValid(c.Account, c.ID) || expected >= math.MaxInt64 || c.Generation != expected+1 || (c.Kind != "google" && c.Kind != "caldav") || !calendarOwnerValid(c.Delivery) {
		return calendar.ErrInvalid
	}
	var mailbox any
	if c.SendingMailbox != (identity.LogicalMailboxID{}) {
		mailbox = c.SendingMailbox.Bytes()
	}
	var query string
	if expected == 0 {
		query = "INSERT INTO node_calendar_connections(account_id,id,generation,enabled,provider_kind,endpoint,username,sending_mailbox,attendee_address,delivery_owner) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT DO NOTHING"
	} else {
		// Disabled UUIDs are terminal: SecretRef has no generation, so reconnect
		// must use a fresh UUID rather than revive an old credential reference.
		query = "UPDATE node_calendar_connections SET generation=$3,enabled=$4,provider_kind=$5,endpoint=$6,username=$7,sending_mailbox=$8,attendee_address=$9,delivery_owner=$10 WHERE account_id=$1 AND id=$2 AND generation=$11 AND enabled"
	}
	args := []any{c.Account.String(), string(c.ID), c.Generation, c.Enabled, string(c.Kind), c.Endpoint, c.Username, mailbox, c.AttendeeAddress, string(c.Delivery)}
	if expected != 0 {
		args = append(args, expected)
	}
	tag, err := r.pool.Exec(ctx, query, args...)
	if err == nil && tag.RowsAffected() != 1 {
		return calendar.ErrStaleGeneration
	}
	return err
}

func (r *Repository) Connections(ctx context.Context, account identity.AccountID) ([]calendar.Connection, error) {
	if account.IsZero() {
		return nil, calendar.ErrInvalid
	}
	rows, err := r.pool.Query(ctx, `SELECT c.id,c.generation,c.enabled,c.provider_kind,c.endpoint,c.username,c.sending_mailbox,c.attendee_address,c.delivery_owner,
 NOT c.enabled AND EXISTS(SELECT 1 FROM node_calendar_setup s WHERE s.account_id=c.account_id AND s.connection_id=c.id AND s.generation=c.generation AND s.expected_generation=0 AND s.state IN ('failed','uncertain'))
 FROM node_calendar_connections c WHERE c.account_id=$1 ORDER BY c.id`, account.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []calendar.Connection{}
	for rows.Next() {
		c := calendar.Connection{Account: account}
		var mailbox []byte
		if err := rows.Scan(&c.ID, &c.Generation, &c.Enabled, &c.Kind, &c.Endpoint, &c.Username, &mailbox, &c.AttendeeAddress, &c.Delivery, &c.SetupFailed); err != nil {
			return nil, err
		}
		if mailbox != nil {
			c.SendingMailbox, err = identity.NewLogicalMailboxID(mailbox)
			if err != nil {
				return nil, err
			}
		}
		result = append(result, c)
	}
	return result, rows.Err()
}

func (r *Repository) PutCollections(ctx context.Context, account identity.AccountID, connection calendar.ConnectionID, generation uint64, collections []calendar.Collection) error {
	if len(collections) > calendar.MaxConnectionCalendars {
		return calendar.ErrCalendarLimit
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockCalendarConnection(ctx, tx, account, connection, generation); err != nil {
		return err
	}
	seen := map[calendar.CalendarID]bool{}
	for _, c := range collections {
		if c.ID == "" || c.Connection != connection || c.ProviderID == "" || seen[c.ID] {
			return calendar.ErrInvalid
		}
		seen[c.ID] = true
		_, err = tx.Exec(ctx, `INSERT INTO node_calendar_collections(account_id,connection_id,id,resource_url,name,color,timezone,writable,scheduling,sync_collection,unreadable) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
   ON CONFLICT(tenant_id,account_id,connection_id,id) DO UPDATE SET resource_url=excluded.resource_url,name=excluded.name,color=excluded.color,timezone=excluded.timezone,writable=excluded.writable,scheduling=excluded.scheduling,sync_collection=excluded.sync_collection,unreadable=excluded.unreadable`, account.String(), string(connection), string(c.ID), c.ProviderID, c.Name, c.Color, c.Timezone, c.Writable, c.Scheduling, c.SyncCollection, c.Unreadable)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (r *Repository) CommitBatch(ctx context.Context, account identity.AccountID, connection calendar.ConnectionID, generation uint64, id calendar.CalendarID, batch calendar.Batch) error {
	if !batch.Complete {
		return calendar.ErrIncompleteBatch
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockCalendarConnection(ctx, tx, account, connection, generation); err != nil {
		return err
	}
	if err := commitCalendarBatch(ctx, tx, account, connection, generation, id, batch, time.Now()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func commitCalendarBatch(ctx context.Context, tx pgx.Tx, account identity.AccountID, connection calendar.ConnectionID, generation uint64, id calendar.CalendarID, batch calendar.Batch, completedAt time.Time) error {
	if !batch.Complete {
		return calendar.ErrIncompleteBatch
	}
	if batch.Reset {
		if _, err := tx.Exec(ctx, "DELETE FROM node_calendar_resources WHERE account_id=$1 AND connection_id=$2 AND calendar_id=$3", account.String(), string(connection), string(id)); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, resource := range batch.Resources {
		if resource.Account != account || resource.Connection != connection || resource.Calendar != id || resource.ProviderID == "" || seen[resource.ProviderID] || (resource.Kind != "caldav" && resource.Kind != "google") {
			return calendar.ErrInvalid
		}
		seen[resource.ProviderID] = true
		data := resource.Data
		if data == nil {
			data = []byte{}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO node_calendar_resources(account_id,connection_id,calendar_id,provider_id,provider_kind,original_bytes,etag,schedule_tag,tombstone) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)
  ON CONFLICT(tenant_id,account_id,connection_id,calendar_id,provider_id) DO UPDATE SET provider_kind=excluded.provider_kind,original_bytes=CASE WHEN excluded.tombstone AND octet_length(excluded.original_bytes)=0 THEN node_calendar_resources.original_bytes ELSE excluded.original_bytes END,etag=excluded.etag,schedule_tag=excluded.schedule_tag,tombstone=excluded.tombstone`, account.String(), string(connection), string(id), resource.ProviderID, string(resource.Kind), data, resource.Revision, resource.ScheduleTag, resource.Deleted); err != nil {
			return err
		}
		// Any resource revision invalidates its prior projected event coordinates.
		if _, err := tx.Exec(ctx, "DELETE FROM node_calendar_events WHERE account_id=$1 AND connection_id=$2 AND calendar_id=$3 AND provider_id=$4", account.String(), string(connection), string(id), resource.ProviderID); err != nil {
			return err
		}
		// The UID index is rebuilt from exactly the committed bytes.
		if err := indexCalendarResource(ctx, tx, account, resource); err != nil {
			return err
		}
	}
	// A batch fetched from an empty checkpoint (first synchronization, or reset
	// after the UID index was introduced) or a reset batch enumerates the whole
	// collection, so its committed index is complete.
	var previous string
	if err := tx.QueryRow(ctx, "SELECT checkpoint FROM node_calendar_sync_generations WHERE account_id=$1 AND connection_id=$2 AND calendar_id=$3", account.String(), string(connection), string(id)).Scan(&previous); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	complete := batch.Reset || previous == ""
	if _, err := tx.Exec(ctx, `INSERT INTO node_calendar_sync_generations(account_id,connection_id,calendar_id,connection_generation,revision,checkpoint,completed_at,uid_indexed) VALUES($1,$2,$3,$4,1,$5,$6,$7)
 ON CONFLICT(tenant_id,account_id,connection_id,calendar_id) DO UPDATE SET connection_generation=excluded.connection_generation,revision=node_calendar_sync_generations.revision+1,checkpoint=excluded.checkpoint,completed_at=excluded.completed_at,uid_indexed=node_calendar_sync_generations.uid_indexed OR excluded.uid_indexed`, account.String(), string(connection), string(id), generation, batch.Checkpoint, completedAt, complete); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM node_calendar_sync_staging WHERE account_id=$1 AND connection_id=$2 AND calendar_id=$3", account.String(), string(connection), string(id)); err != nil {
		return err
	}
	// A complete synchronization proves the calendar can be synced again.
	if _, err := tx.Exec(ctx, "UPDATE node_calendar_collections SET sync_blocked='' WHERE account_id=$1 AND connection_id=$2 AND id=$3 AND sync_blocked<>''", account.String(), string(connection), string(id)); err != nil {
		return err
	}
	return nil
}

// MarkCollectionUnsyncable records a permanent synchronization failure for one
// calendar of the current connection generation.
func (r *Repository) MarkCollectionUnsyncable(ctx context.Context, conn calendar.Connection, id calendar.CalendarID, code string) error {
	if conn.Account.IsZero() || id == "" || code == "" || len(code) > 64 {
		return calendar.ErrInvalid
	}
	_, err := r.pool.Exec(ctx, `UPDATE node_calendar_collections col SET sync_blocked=$4 FROM node_calendar_connections c
 WHERE col.account_id=$1 AND col.connection_id=$2 AND col.id=$3 AND c.account_id=col.account_id AND c.id=col.connection_id AND c.enabled AND c.generation=$5`, conn.Account.String(), string(conn.ID), string(id), code, conn.Generation)
	return err
}

var _ calendar.CollectionSyncFailureStore = (*Repository)(nil)

func (r *Repository) Resources(ctx context.Context, account identity.AccountID, calendars []calendar.CalendarID) ([]calendar.Resource, error) {
	if account.IsZero() {
		return nil, calendar.ErrInvalid
	}
	ids := make([]string, len(calendars))
	for i, id := range calendars {
		ids[i] = string(id)
	}
	rows, err := r.pool.Query(ctx, `SELECT x.connection_id,x.calendar_id,x.provider_id,x.provider_kind,x.original_bytes,x.etag,x.schedule_tag,x.tombstone FROM node_calendar_resources x JOIN node_calendar_connections c ON c.account_id=x.account_id AND c.id=x.connection_id WHERE x.account_id=$1 AND x.calendar_id=ANY($2) AND c.enabled AND NOT EXISTS(SELECT 1 FROM node_calendar_operations o WHERE o.account_id=x.account_id AND o.connection_id=x.connection_id AND o.hidden_provider_id=x.provider_id AND o.calendar_state='confirmed' AND o.revision=x.etag) ORDER BY x.calendar_id,x.provider_id`, account.String(), ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []calendar.Resource{}
	for rows.Next() {
		resource := calendar.Resource{Account: account}
		if err := rows.Scan(&resource.Connection, &resource.Calendar, &resource.ProviderID, &resource.Kind, &resource.Data, &resource.Revision, &resource.ScheduleTag, &resource.Deleted); err != nil {
			return nil, err
		}
		result = append(result, resource)
	}
	return result, rows.Err()
}

func (r *Repository) Disconnect(ctx context.Context, account identity.AccountID, connection calendar.ConnectionID, generation uint64) error {
	if generation >= math.MaxInt64 {
		return calendar.ErrInvalid
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = disconnectCalendarTx(ctx, tx, account, connection, generation); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func disconnectCalendarTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, connection calendar.ConnectionID, generation uint64) error {
	if err := lockCalendarConnection(ctx, tx, account, connection, generation); err != nil {
		return err
	}
	return retireCalendarConnectionTx(ctx, tx, account, connection)
}

// lockRemovableCalendarConnection locks a connection the person can remove: a
// working one at the expected generation, or the visible failed row of a
// connection-creation attempt (Settings shows it as "Setup didn't finish").
func lockRemovableCalendarConnection(ctx context.Context, tx pgx.Tx, account identity.AccountID, id calendar.ConnectionID, generation uint64) error {
	if !calendarConnectionValid(account, id) || generation == 0 {
		return calendar.ErrInvalid
	}
	var current uint64
	var enabled, failed bool
	err := tx.QueryRow(ctx, `SELECT c.generation,c.enabled,
 EXISTS(SELECT 1 FROM node_calendar_setup s WHERE s.account_id=c.account_id AND s.connection_id=c.id AND s.generation=c.generation AND s.expected_generation=0 AND s.state IN ('failed','uncertain'))
 FROM node_calendar_connections c WHERE c.account_id=$1 AND c.id=$2 FOR UPDATE OF c`, account.String(), string(id)).Scan(&current, &enabled, &failed)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!(enabled || failed) || current != generation) {
		return calendar.ErrStaleGeneration
	}
	return err
}

// retireCalendarConnectionTx fences and erases a locked connection.
func retireCalendarConnectionTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, connection calendar.ConnectionID) error {
	// Fence first, then erase. Writers and credential puts acquire this same row
	// lock, so none can commit after disconnect with the old generation.
	if _, err := tx.Exec(ctx, "UPDATE node_calendar_connections SET enabled=false,generation=generation+1 WHERE account_id=$1 AND id=$2", account.String(), string(connection)); err != nil {
		return err
	}
	// Non-secret operation/code digests and redacted terminal results survive a
	// disconnect so delayed setup requests cannot recreate the connection or
	// exchange a consumed authorization code. Account erasure still cascades them.
	if _, err := tx.Exec(ctx, "UPDATE node_calendar_setup SET state='uncertain' WHERE account_id=$1 AND connection_id=$2 AND state IN ('pending','in_flight')", account.String(), string(connection)); err != nil {
		return err
	}
	// A response whose external effect may have happened keeps its receipt and
	// dedupe identity, so the same intent after reconnecting cannot send again.
	// Its frozen provider payloads and MIME are scrubbed; other work is erased.
	if _, err := tx.Exec(ctx, `UPDATE node_calendar_operations SET payload_scrubbed=true,lease_owner=NULL,lease_until=NULL,
 frozen_operation=convert_to(((convert_from(frozen_operation,'UTF8')::jsonb #- '{Source,data}') #- '{Prepared,data}' #- '{Mail,MIME}')::text,'UTF8')
 WHERE account_id=$1 AND connection_id=$2 AND frozen_operation IS NOT NULL AND NOT payload_scrubbed
 AND (calendar_state IN ('in_flight','uncertain','confirmed') OR delivery_state IN ('in_flight','uncertain','confirmed'))`, account.String(), string(connection)); err != nil {
		return err
	}
	// Retained work can never run again on this connection, so every retained
	// receipt becomes terminal, as a reconnect settles old-generation work: a
	// step that may have started is uncertain, an undispatched one failed. A
	// never-sent (failed) delivery no longer absorbs a new response intent.
	if _, err := tx.Exec(ctx, `UPDATE node_calendar_operations SET
 calendar_state=CASE calendar_state WHEN 'pending' THEN 'failed' WHEN 'in_flight' THEN 'uncertain' ELSE calendar_state END,
 delivery_state=CASE WHEN delivery_state='pending' AND calendar_state='pending' THEN 'not_needed' WHEN delivery_state='pending' THEN 'failed' WHEN delivery_state='in_flight' THEN 'uncertain' ELSE delivery_state END,
 result_code='disconnected',lease_owner=NULL,lease_until=NULL
 WHERE account_id=$1 AND connection_id=$2 AND payload_scrubbed
 AND (calendar_state IN ('pending','in_flight','uncertain') OR delivery_state IN ('pending','in_flight'))`, account.String(), string(connection)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM node_calendar_operations WHERE account_id=$1 AND connection_id=$2 AND NOT payload_scrubbed", account.String(), string(connection)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM node_calendar_collections WHERE account_id=$1 AND connection_id=$2", account.String(), string(connection)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM node_secrets WHERE account_id=$1 AND scope='calendar' AND calendar_connection=$2", account.String(), string(connection)); err != nil {
		return err
	}
	return nil
}

// PublishProjection atomically publishes coordinates derived only from trusted
// provider resources. The connection lock fences disconnect and every writer;
// checkpoint and resource revisions fence stale bounded-window readers.
func (r *Repository) PublishProjection(ctx context.Context, account identity.AccountID, connection calendar.ConnectionID, generation uint64, id calendar.CalendarID, expected string, batch *calendar.Batch, completedAt time.Time, events []calendar.Event) error {
	if batch != nil && completedAt.IsZero() {
		return calendar.ErrInvalid
	}
	if batch != nil && !batch.Complete {
		return calendar.ErrIncompleteBatch
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockCalendarConnection(ctx, tx, account, connection, generation); err != nil {
		return err
	}
	var checkpoint string
	var completedGeneration uint64
	err = tx.QueryRow(ctx, "SELECT checkpoint,connection_generation FROM node_calendar_sync_generations WHERE account_id=$1 AND connection_id=$2 AND calendar_id=$3", account.String(), string(connection), string(id)).Scan(&checkpoint, &completedGeneration)
	if errors.Is(err, pgx.ErrNoRows) {
		if batch == nil || expected != "" {
			return calendar.ErrConflict
		}
	} else if err != nil {
		return err
	} else if checkpoint != expected || (batch == nil && completedGeneration != generation) {
		return calendar.ErrConflict
	}
	if batch != nil {
		if err := commitCalendarBatch(ctx, tx, account, connection, generation, id, *batch, completedAt); err != nil {
			return err
		}
		// A new resource generation invalidates the old bounded projection as a
		// whole: an exception can suppress a slot mapped to a different resource.
		if _, err := tx.Exec(ctx, "DELETE FROM node_calendar_events WHERE account_id=$1 AND connection_id=$2 AND calendar_id=$3", account.String(), string(connection), string(id)); err != nil {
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
		err := tx.QueryRow(ctx, "SELECT etag,tombstone FROM node_calendar_resources WHERE account_id=$1 AND connection_id=$2 AND calendar_id=$3 AND provider_id=$4", account.String(), string(connection), string(id), event.Key.ProviderID).Scan(&revision, &tombstone)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (tombstone || revision != event.Revision) {
			return calendar.ErrConflict
		}
		if err != nil {
			return err
		}
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO node_calendar_events(account_id,connection_id,calendar_id,event_id,provider_id,recurrence_id,event) VALUES($1,$2,$3,$4,$5,$6,$7)
   ON CONFLICT(tenant_id,account_id,event_id) DO UPDATE SET event=excluded.event
   WHERE node_calendar_events.connection_id=excluded.connection_id AND node_calendar_events.calendar_id=excluded.calendar_id AND node_calendar_events.provider_id=excluded.provider_id AND node_calendar_events.recurrence_id=excluded.recurrence_id`, account.String(), string(connection), string(id), string(event.ID), event.Key.ProviderID, event.Key.RecurrenceID, data)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return calendar.ErrConflict
		}
	}
	return tx.Commit(ctx)
}

func (r *Repository) Collections(ctx context.Context, account identity.AccountID, ids []calendar.CalendarID) ([]calendar.Collection, error) {
	if account.IsZero() {
		return nil, calendar.ErrInvalid
	}
	// A nil selection means every enabled collection; an empty one selects none.
	var keys []string
	if ids != nil {
		keys = make([]string, len(ids))
	}
	for i, id := range ids {
		keys[i] = string(id)
	}
	rows, err := r.pool.Query(ctx, `SELECT x.id,x.connection_id,x.resource_url,x.name,x.color,x.timezone,x.writable,x.scheduling,x.sync_collection,x.unreadable FROM node_calendar_collections x JOIN node_calendar_connections c ON c.account_id=x.account_id AND c.id=x.connection_id WHERE x.account_id=$1 AND ($2::text[] IS NULL OR x.id=ANY($2)) AND c.enabled ORDER BY x.id`, account.String(), keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []calendar.Collection{}
	for rows.Next() {
		var c calendar.Collection
		if err := rows.Scan(&c.ID, &c.Connection, &c.ProviderID, &c.Name, &c.Color, &c.Timezone, &c.Writable, &c.Scheduling, &c.SyncCollection, &c.Unreadable); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
func (r *Repository) Checkpoint(ctx context.Context, account identity.AccountID, id calendar.CalendarID) (string, error) {
	if account.IsZero() {
		return "", calendar.ErrInvalid
	}
	var checkpoint string
	err := r.pool.QueryRow(ctx, `SELECT g.checkpoint FROM node_calendar_sync_generations g JOIN node_calendar_connections c ON c.account_id=g.account_id AND c.id=g.connection_id WHERE g.account_id=$1 AND g.calendar_id=$2 AND c.enabled`, account.String(), string(id)).Scan(&checkpoint)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return checkpoint, err
}
func (r *Repository) RefreshedAt(ctx context.Context, account identity.AccountID, id calendar.CalendarID) (time.Time, error) {
	if account.IsZero() {
		return time.Time{}, calendar.ErrInvalid
	}
	var at time.Time
	err := r.pool.QueryRow(ctx, `SELECT g.completed_at FROM node_calendar_sync_generations g JOIN node_calendar_connections c ON c.account_id=g.account_id AND c.id=g.connection_id WHERE g.account_id=$1 AND g.calendar_id=$2 AND c.enabled AND c.generation=g.connection_generation`, account.String(), string(id)).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	return at, err
}
