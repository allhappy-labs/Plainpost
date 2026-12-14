package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/google/uuid"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const calendarConnection calendar.ConnectionID = "10000000-0000-0000-0000-000000000001"

func calendarLiveStore(t *testing.T) (*Repository, calendar.Store) {
	t.Helper()
	r, _ := liveRepository(t)
	var version string
	if err := r.pool.QueryRow(context.Background(), "SHOW server_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(version, "18.") {
		t.Fatalf("calendar live owner requires PG18, got %s", version)
	}
	s, ok := any(r).(calendar.Store)
	if !ok {
		t.Fatal("PostgreSQL repository does not implement calendar.Store")
	}
	return r, s
}

func calendarLiveConnection(account identity.AccountID) calendar.Connection {
	return calendar.Connection{ID: calendarConnection, Account: account, Generation: 1, Kind: "caldav", Endpoint: "https://calendar.example.test", Username: "fixture", Delivery: "email", Enabled: true}
}

func calendarLiveOperation() calendar.OperationRecord {
	c := calendar.Command{OperationID: "op-1", Connection: calendarConnection, Generation: 1, Event: "event-1", Revision: "etag-1", Scope: "series", Edit: &calendar.Edit{Title: "changed"}}
	body, _ := json.Marshal(c)
	return calendar.OperationRecord{Account: liveAccount, Command: c, Digest: sha256.Sum256(body), Generation: 1, RequestBody: body, Receipt: calendar.Receipt{OperationID: c.OperationID, Owner: "email", Calendar: "pending", Delivery: "pending", Event: c.Event}}
}

func TestCalendarLiveOperationBodyConflict(t *testing.T) {
	repository, s := calendarLiveStore(t)
	ctx := context.Background()
	if err := s.PutConnection(ctx, calendarLiveConnection(liveAccount), 0); err != nil {
		t.Fatal(err)
	}
	op := calendarLiveOperation()
	first, err := s.BeginOperation(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.BeginOperation(ctx, op)
	if err != nil || first.Receipt != second.Receipt || !first.CreatedAt.Equal(second.CreatedAt) {
		t.Fatalf("retry receipt %v %v", second, err)
	}
	pool, account := repository.pool, liveAccount
	var count int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM node_calendar_operations WHERE account_id=$1 AND operation_id=$2`, account.String(), "op-1").Scan(&count)
	if err != nil || count != 1 {
		t.Fatalf("operation count=%d err=%v", count, err)
	}
	op.Digest[0] ^= 1
	if _, err = s.BeginOperation(ctx, op); !errors.Is(err, calendar.ErrConflict) {
		t.Fatalf("changed digest: %v", err)
	}
	op = calendarLiveOperation()
	op.Command.Edit.Title = "different"
	if _, err = s.BeginOperation(ctx, op); !errors.Is(err, calendar.ErrConflict) {
		t.Fatalf("immutable command: %v", err)
	}
}

func TestCalendarLiveBatchIsolationAndGeneration(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, "DROP INDEX node_account_singleton"); err != nil {
		t.Fatal(err)
	}
	other := mustAccountID("20000000-0000-0000-0000-000000000002")
	if _, err := r.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", other.String()); err != nil {
		t.Fatal(err)
	}
	for _, a := range []identity.AccountID{liveAccount, other} {
		if err := s.PutConnection(ctx, calendarLiveConnection(a), 0); err != nil {
			t.Fatal(err)
		}
		if err := s.PutCollections(ctx, a, calendarConnection, 1, []calendar.Collection{{ID: "calendar-1", Connection: calendarConnection, ProviderID: "/calendar/", Name: "Test"}}); err != nil {
			t.Fatal(err)
		}
	}
	resource := calendar.Resource{Account: liveAccount, Connection: calendarConnection, Calendar: "calendar-1", Kind: "caldav", ProviderID: "/calendar/event.ics", Revision: "v1", ScheduleTag: "s1", Data: []byte("original resource")}
	batch := calendar.Batch{Resources: []calendar.Resource{resource}, Checkpoint: "complete-1", Complete: true}
	if err := s.CommitBatch(ctx, liveAccount, calendarConnection, 1, "calendar-1", batch); err != nil {
		t.Fatal(err)
	}
	incomplete := batch
	incomplete.Complete = false
	incomplete.Checkpoint = "incomplete"
	incomplete.Resources = []calendar.Resource{resource}
	incomplete.Resources[0].Data = []byte("partial")
	if err := s.CommitBatch(ctx, liveAccount, calendarConnection, 1, "calendar-1", incomplete); !errors.Is(err, calendar.ErrIncompleteBatch) {
		t.Fatalf("incomplete: %v", err)
	}
	got, err := s.Resources(ctx, liveAccount, []calendar.CalendarID{"calendar-1"})
	if err != nil || len(got) != 1 || string(got[0].Data) != "original resource" || got[0].ScheduleTag != "s1" {
		t.Fatalf("last complete changed: %v %v", got, err)
	}
	foreign, err := s.Resources(ctx, other, []calendar.CalendarID{"calendar-1"})
	if err != nil || len(foreign) != 0 {
		t.Fatalf("cross-account resource: %v %v", foreign, err)
	}
	if err := s.CommitBatch(ctx, other, calendarConnection, 1, "calendar-1", batch); !errors.Is(err, calendar.ErrInvalid) {
		t.Fatalf("foreign resource admitted: %v", err)
	}
	c := calendarLiveConnection(liveAccount)
	c.Generation = 2
	if err := s.PutConnection(ctx, c, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBatch(ctx, liveAccount, calendarConnection, 1, "calendar-1", batch); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatalf("stale batch: %v", err)
	}
	if err := s.PutCollections(ctx, liveAccount, calendarConnection, 1, nil); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatalf("stale catalog: %v", err)
	}
	if err := s.PutConnection(ctx, c, 1); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatalf("stale config: %v", err)
	}
	var checkpoint string
	if err := r.pool.QueryRow(ctx, "SELECT checkpoint FROM node_calendar_sync_generations WHERE account_id=$1 AND connection_id=$2 AND calendar_id='calendar-1'", liveAccount.String(), string(calendarConnection)).Scan(&checkpoint); err != nil || checkpoint != "complete-1" {
		t.Fatalf("checkpoint %q %v", checkpoint, err)
	}
}

func TestCalendarLiveConcurrentIntentCASAndDisconnect(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	if err := s.PutConnection(ctx, calendarLiveConnection(liveAccount), 0); err != nil {
		t.Fatal(err)
	}
	op := calendarLiveOperation()
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := s.BeginOperation(ctx, op); errs <- err }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	next := op.Receipt
	next.Calendar = "in_flight"
	if err := s.AdvanceOperation(ctx, liveAccount, "op-1", op.Receipt, next); err != nil {
		t.Fatal(err)
	}
	stale := op.Receipt
	stale.Delivery = "confirmed"
	if err := s.AdvanceOperation(ctx, liveAccount, "op-1", stale, next); !errors.Is(err, calendar.ErrConflict) {
		t.Fatalf("CAS ignored prior delivery: %v", err)
	}
	persisted, err := s.Operation(ctx, liveAccount, "op-1")
	if err != nil || persisted.Receipt.Calendar != "in_flight" {
		t.Fatalf("intent not durable %v %v", persisted, err)
	}
	var count int
	if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM node_calendar_operations WHERE operation_id='op-1'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("concurrent count %d %v", count, err)
	}
	if err := s.Disconnect(ctx, liveAccount, calendarConnection, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginOperation(ctx, op); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatalf("late operation: %v", err)
	}
	if err := s.AdvanceOperation(ctx, liveAccount, "op-1", next, next); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatalf("late receipt: %v", err)
	}
	connections, err := s.Connections(ctx, liveAccount)
	if err != nil || len(connections) != 1 || connections[0].Enabled || connections[0].Generation != 2 {
		t.Fatalf("disconnect fence: %v %v", connections, err)
	}
	if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM node_calendar_operations WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil || count != 0 {
		t.Fatalf("disconnect operations %d %v", count, err)
	}
}

type calendarKeySource struct{ keys secrets.KeySet }

func (s calendarKeySource) LoadMasterKeys() (secrets.KeySet, error) { return s.keys, nil }

func TestCalendarLiveSecretsRotationAndErasure(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	first := calendarLiveConnection(liveAccount)
	second := first
	second.ID = "10000000-0000-0000-0000-000000000002"
	for _, c := range []calendar.Connection{first, second} {
		if err := s.PutConnection(ctx, c, 0); err != nil {
			t.Fatal(err)
		}
	}
	key1 := secrets.KeySet{CurrentVersion: 1, Current: [32]byte{1}}
	store, err := secrets.NewPostgresSecretStore(ctx, r.pool, calendarKeySource{key1}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	a, _ := secrets.NewCalendarSecretRef(liveAccount, uuid.MustParse(string(first.ID)), secrets.SecretKindCalendarPassword)
	b, _ := secrets.NewCalendarSecretRef(liveAccount, uuid.MustParse(string(second.ID)), secrets.SecretKindCalendarPassword)
	for _, ref := range []secrets.SecretRef{a, b} {
		if err := store.Put(ctx, ref, []byte("fixture credential")); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Put(ctx, a, []byte("updated credential")); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Get(ctx, b); err != nil || string(got) != "fixture credential" {
		t.Fatalf("scope overwritten: %q %v", got, err)
	}
	// Copy the encrypted columns under another valid connection reference. AAD
	// must reject it, even though both rows belong to the same account and kind.
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM node_secrets WHERE account_id=$1 AND calendar_connection=$2", liveAccount.String(), string(second.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "UPDATE node_secrets SET calendar_connection=$2 WHERE account_id=$1 AND calendar_connection=$3", liveAccount.String(), string(second.ID), string(first.ID)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, b); !errors.Is(err, secrets.ErrCorrupt) {
		t.Fatalf("relocated ciphertext decrypted: %v", err)
	}
	if _, err := r.pool.Exec(ctx, "UPDATE node_secrets SET calendar_connection=$2 WHERE account_id=$1 AND calendar_connection=$3", liveAccount.String(), string(first.ID), string(second.ID)); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, b, []byte("second")); err != nil {
		t.Fatal(err)
	}
	store.Close()
	key2 := secrets.KeySet{CurrentVersion: 2, Current: [32]byte{2}, HasPrevious: true, PreviousVersion: 1, Previous: [32]byte{1}}
	rotated, err := secrets.NewPostgresSecretStore(ctx, r.pool, calendarKeySource{key2}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer rotated.Close()
	if err := rotated.Rotate(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if got, err := rotated.Get(ctx, a); err != nil || string(got) != "updated credential" {
		t.Fatalf("rotation: %q %v", got, err)
	}
	if err := s.Disconnect(ctx, liveAccount, first.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := rotated.Get(ctx, a); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("disconnect secret persists: %v", err)
	}
	if err := rotated.Put(ctx, a, []byte("late")); !errors.Is(err, secrets.ErrConflict) {
		t.Fatalf("late credential repopulated: %v", err)
	}
	if got, err := rotated.Get(ctx, b); err != nil || string(got) != "second" {
		t.Fatalf("other connection erased: %q %v", got, err)
	}
	if _, err := r.PurgeAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	if err := r.pool.QueryRow(ctx, "SELECT enabled FROM node_calendar_connections WHERE account_id=$1 AND id=$2", liveAccount.String(), string(second.ID)).Scan(&enabled); err != nil || enabled {
		t.Fatalf("account purge did not fence calendar: %v %v", enabled, err)
	}
	if err := r.PurgeSecretsAndRoot(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM node_calendar_connections").Scan(&count); err != nil || count != 0 {
		t.Fatalf("calendar roots remain: %d %v", count, err)
	}
}

func TestCalendarLiveSchemaStagingMappingAndCASConstraints(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	c := calendarLiveConnection(liveAccount)
	if err := s.PutConnection(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.PutCollections(ctx, liveAccount, c.ID, 1, []calendar.Collection{{ID: "cal", Connection: c.ID, ProviderID: "/cal"}}); err != nil {
		t.Fatal(err)
	}
	resource := calendar.Resource{Account: liveAccount, Connection: c.ID, Kind: "caldav", Calendar: "cal", ProviderID: "/e", Revision: "e1", Data: []byte("resource")}
	if err := s.CommitBatch(ctx, liveAccount, c.ID, 1, "cal", calendar.Batch{Resources: []calendar.Resource{resource}, Complete: true, Checkpoint: "first"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, "INSERT INTO node_calendar_events(account_id,connection_id,calendar_id,event_id,provider_id,recurrence_id,event) VALUES($1,$2,'cal','event-1','/e','20260913T120000Z',$3)", liveAccount.String(), string(c.ID), []byte("projected event")); err != nil {
		t.Fatal(err)
	}
	foreign := mustAccountID("20000000-0000-0000-0000-000000000002")
	if _, err := r.pool.Exec(ctx, "INSERT INTO node_calendar_events(account_id,connection_id,calendar_id,event_id,provider_id,recurrence_id,event) VALUES($1,$2,'cal','foreign','/e','',$3)", foreign.String(), string(c.ID), []byte("foreign")); err == nil {
		t.Fatal("foreign mapping admitted")
	}
	if _, err := r.pool.Exec(ctx, "INSERT INTO node_calendar_sync_staging(account_id,connection_id,calendar_id,generation,provider_id,resource) VALUES($1,$2,'cal',1,'/partial',$3)", liveAccount.String(), string(c.ID), []byte("partial")); err != nil {
		t.Fatal(err)
	}
	got, err := s.Resources(ctx, liveAccount, []calendar.CalendarID{"cal"})
	if err != nil || len(got) != 1 || got[0].ProviderID != "/e" {
		t.Fatalf("staging exposed: %v %v", got, err)
	}
	batch := calendar.Batch{Complete: true, Checkpoint: "bad", Resources: []calendar.Resource{resource, resource}}
	batch.Resources[0].Data = []byte("must rollback")
	if err := s.CommitBatch(ctx, liveAccount, c.ID, 1, "cal", batch); !errors.Is(err, calendar.ErrInvalid) {
		t.Fatalf("duplicate batch: %v", err)
	}
	got, err = s.Resources(ctx, liveAccount, []calendar.CalendarID{"cal"})
	if err != nil || string(got[0].Data) != "resource" {
		t.Fatalf("partial transaction persisted: %v %v", got, err)
	}
	op := calendarLiveOperation()
	if _, err := s.BeginOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{"UPDATE node_calendar_operations SET calendar_state='typo'", "UPDATE node_calendar_operations SET delivery_state='typo'", "UPDATE node_calendar_operations SET command='different'::bytea", "UPDATE node_calendar_operations SET delivery_owner='google'"} {
		if _, err := r.pool.Exec(ctx, statement); err == nil {
			t.Fatalf("constraint accepted %s", statement)
		}
	}
	inflight := op.Receipt
	inflight.Calendar = "in_flight"
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { errs <- s.AdvanceOperation(ctx, liveAccount, "op-1", op.Receipt, inflight) }()
	}
	a, b := <-errs, <-errs
	if !((a == nil && errors.Is(b, calendar.ErrConflict)) || (b == nil && errors.Is(a, calendar.ErrConflict))) {
		t.Fatalf("CAS winners %v %v", a, b)
	}
	if _, err := s.Operation(ctx, foreign, "op-1"); !errors.Is(err, calendar.ErrNotFound) {
		t.Fatalf("foreign receipt %v", err)
	}
	if err := s.Disconnect(ctx, liveAccount, c.ID, 1); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"node_calendar_events", "node_calendar_sync_staging", "node_calendar_sync_generations", "node_calendar_resources", "node_calendar_collections", "node_calendar_invitation_links", "node_calendar_operations"} {
		var n int
		if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE account_id=$1", liveAccount.String()).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s retains %d: %v", table, n, err)
		}
	}
}

func TestCalendarLiveDisconnectSerializesWithLateBatch(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	c := calendarLiveConnection(liveAccount)
	if err := s.PutConnection(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.PutCollections(ctx, liveAccount, c.ID, 1, []calendar.Collection{{ID: "cal", Connection: c.ID, ProviderID: "/cal"}}); err != nil {
		t.Fatal(err)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT 1 FROM node_calendar_connections WHERE account_id=$1 AND id=$2 FOR UPDATE", liveAccount.String(), string(c.ID)); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		done <- s.CommitBatch(ctx, liveAccount, c.ID, 1, "cal", calendar.Batch{Complete: true, Checkpoint: "late"})
	}()
	<-started
	// Commit the exact fence while the writer is forced to wait on its lock.
	if _, err := tx.Exec(ctx, "UPDATE node_calendar_connections SET generation=2,enabled=false WHERE account_id=$1 AND id=$2", liveAccount.String(), string(c.ID)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, calendar.ErrStaleGeneration) {
			t.Fatalf("late batch %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("late writer deadlocked")
	}
}

func TestCalendarLiveOperationRejectsNonCommandRequestBody(t *testing.T) {
	_, s := calendarLiveStore(t)
	ctx := context.Background()
	if err := s.PutConnection(ctx, calendarLiveConnection(liveAccount), 0); err != nil {
		t.Fatal(err)
	}
	op := calendarLiveOperation()
	op.RequestBody = []byte(`{"password":"must never be stored"}`)
	op.Digest = sha256.Sum256(op.RequestBody)
	if _, err := s.BeginOperation(ctx, op); !errors.Is(err, calendar.ErrInvalid) {
		t.Fatalf("non-command request body accepted: %v", err)
	}
}

func TestCalendarLiveDisconnectedConnectionUUIDIsTerminal(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	connection := calendarLiveConnection(liveAccount)
	if err := s.PutConnection(ctx, connection, 0); err != nil {
		t.Fatal(err)
	}
	key := secrets.KeySet{CurrentVersion: 1, Current: [32]byte{1}}
	store, err := secrets.NewPostgresSecretStore(ctx, r.pool, calendarKeySource{key}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	staleRef, err := secrets.NewCalendarSecretRef(liveAccount, uuid.MustParse(string(connection.ID)), secrets.SecretKindCalendarPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, staleRef, []byte("old credential")); err != nil {
		t.Fatal(err)
	}
	if err := s.Disconnect(ctx, liveAccount, connection.ID, 1); err != nil {
		t.Fatal(err)
	}
	// Even knowledge of the current post-disconnect generation must not permit
	// UUID reuse: SecretRef deliberately has no generation coordinate.
	connection.Generation = 3
	connection.Username = "replacement"
	for _, enabled := range []bool{true, false} {
		connection.Enabled = enabled
		if err := s.PutConnection(ctx, connection, 2); !errors.Is(err, calendar.ErrStaleGeneration) {
			t.Errorf("disabled UUID update enabled=%v: %v", enabled, err)
		}
	}
	if err := store.Put(ctx, staleRef, []byte("stale credential")); !errors.Is(err, secrets.ErrConflict) {
		t.Errorf("stale secret reference accepted: %v", err)
	}
	var enabled bool
	var generation uint64
	if err := r.pool.QueryRow(ctx, "SELECT enabled,generation FROM node_calendar_connections WHERE account_id=$1 AND id=$2", liveAccount.String(), string(connection.ID)).Scan(&enabled, &generation); err != nil || enabled || generation != 2 {
		t.Errorf("terminal fence changed: enabled=%v generation=%d err=%v", enabled, generation, err)
	}
	var oldSecrets int
	if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM node_secrets WHERE account_id=$1 AND calendar_connection=$2", liveAccount.String(), string(connection.ID)).Scan(&oldSecrets); err != nil || oldSecrets != 0 {
		t.Errorf("disconnected secret count=%d err=%v", oldSecrets, err)
	}
	replacement := calendarLiveConnection(liveAccount)
	replacement.ID = calendar.ConnectionID(uuid.NewString())
	if err := s.PutConnection(ctx, replacement, 0); err != nil {
		t.Fatal(err)
	}
	newRef, err := secrets.NewCalendarSecretRef(liveAccount, uuid.MustParse(string(replacement.ID)), secrets.SecretKindCalendarPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, newRef, []byte("new credential")); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Get(ctx, newRef); err != nil || string(got) != "new credential" {
		t.Fatalf("fresh UUID credential roundtrip: %q %v", got, err)
	}
	if err := store.Put(ctx, staleRef, []byte("still stale")); !errors.Is(err, secrets.ErrConflict) {
		t.Errorf("fresh connection revived stale reference: %v", err)
	}
}

// calendarLiveBlockedBy counts backends transitively waiting behind holder.
func calendarLiveBlockedBy(t *testing.T, r *Repository, holder int) int {
	t.Helper()
	var count int
	if err := r.pool.QueryRow(context.Background(), `WITH RECURSIVE blocked(pid) AS (
 SELECT pid FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid))
 UNION SELECT a.pid FROM pg_stat_activity a JOIN blocked b ON b.pid = ANY(pg_blocking_pids(a.pid)))
 SELECT count(*) FROM blocked`, holder).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// Disconnect during pending work: a worker has claimed and dispatched an
// operation, a sync holds a fetched page, and a credential refresh is in
// progress. Every effect that commits after the disconnect fence must fail
// with the stale generation and must not resurrect erased rows or secrets.
func TestCalendarLiveDisconnectPreventsLateWrite(t *testing.T) {
	r, s := calendarLiveDeliveryStore(t)
	ctx := context.Background()
	source := calendar.Resource{Account: liveAccount, Connection: calendarConnection, Calendar: "cal", Kind: "caldav", ProviderID: "/cal/event.ics", Revision: "etag-1", Data: []byte("BEGIN:VCALENDAR original")}
	event := calendar.Event{ID: "event-1", Key: calendar.EventKey{Account: liveAccount, Connection: calendarConnection, Calendar: "cal", ProviderID: source.ProviderID, UID: "uid-1"}, Revision: source.Revision}
	if err := s.PublishProjection(ctx, liveAccount, calendarConnection, 1, "cal", "", &calendar.Batch{Complete: true, Checkpoint: "cp-1", Resources: []calendar.Resource{source}}, time.Now(), []calendar.Event{event}); err != nil {
		t.Fatal(err)
	}
	keys, err := secrets.NewPostgresSecretStore(ctx, r.pool, calendarKeySource{secrets.KeySet{CurrentVersion: 1, Current: [32]byte{7}}}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Close()
	credential, err := secrets.NewCalendarGenerationSecretRef(liveAccount, uuid.MustParse(string(calendarConnection)), 1, secrets.SecretKindCalendarPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.Put(ctx, credential, []byte("generation one credential")); err != nil {
		t.Fatal(err)
	}
	op := calendarLiveResponse(liveAccount, "late-op", "accepted")
	if _, err := s.BeginOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimPending(ctx, "late-worker", time.Now())
	if err != nil || len(claimed) != 1 || claimed[0].Command.OperationID != "late-op" {
		t.Fatalf("claim = %v %v", claimed, err)
	}
	inFlight := claimed[0].Receipt
	inFlight.Calendar = "in_flight"
	if err := s.AdvanceOperation(ctx, liveAccount, "late-op", claimed[0].Receipt, inFlight); err != nil {
		t.Fatal(err)
	}

	// Hold the connection fence, queue the real disconnect first, then queue
	// every late writer behind it.
	holder, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	var holderPID int
	if err := holder.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, "SELECT 1 FROM node_calendar_connections WHERE account_id=$1 AND id=$2 FOR UPDATE", liveAccount.String(), string(calendarConnection)); err != nil {
		t.Fatal(err)
	}
	waitBlocked := func(want int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for calendarLiveBlockedBy(t, r, holderPID) < want {
			if time.Now().After(deadline) {
				t.Fatalf("expected %d writers queued behind the connection fence", want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	type disconnected struct {
		connection calendar.Connection
		err        error
	}
	disconnectDone := make(chan disconnected, 1)
	go func() {
		c, err := r.DisconnectCalendar(ctx, calendar.SetupRecord{Account: liveAccount, Connection: calendarConnection, ExpectedGeneration: 1, Generation: 2, TrustEpoch: 1, OperationID: "disconnect-late", Digest: sha256.Sum256([]byte("disconnect-late"))})
		disconnectDone <- disconnected{c, err}
	}()
	waitBlocked(1)
	late := map[string]func() error{
		"provider result settle": func() error {
			confirmed := inFlight
			confirmed.Calendar, confirmed.Revision = "confirmed", "etag-2"
			return s.AdvanceOperation(ctx, liveAccount, "late-op", inFlight, confirmed)
		},
		"sync page commit": func() error {
			changed := source
			changed.Revision, changed.Data = "etag-late", []byte("BEGIN:VCALENDAR late")
			return s.CommitBatch(ctx, liveAccount, calendarConnection, 1, "cal", calendar.Batch{Complete: true, Checkpoint: "cp-late", Resources: []calendar.Resource{changed}})
		},
		"window projection": func() error {
			extra := event
			extra.ID, extra.Key.RecurrenceID = "event-late", "late"
			return s.PublishProjection(ctx, liveAccount, calendarConnection, 1, "cal", "cp-1", nil, time.Time{}, []calendar.Event{extra})
		},
		"credential refresh": func() error {
			return keys.Put(ctx, credential, []byte("refreshed after disconnect"))
		},
	}
	results := make(chan struct {
		name string
		err  error
	}, len(late))
	for name, write := range late {
		go func() {
			results <- struct {
				name string
				err  error
			}{name, write()}
		}()
	}
	waitBlocked(1 + len(late))
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var d disconnected
	select {
	case d = <-disconnectDone:
	case <-time.After(10 * time.Second):
		t.Fatal("disconnect deadlocked behind late writers")
	}
	if d.err != nil || d.connection.Enabled || d.connection.Generation != 2 {
		t.Fatalf("disconnect = %+v %v", d.connection, d.err)
	}
	for range late {
		select {
		case got := <-results:
			if !errors.Is(got.err, calendar.ErrStaleGeneration) && !errors.Is(got.err, secrets.ErrConflict) {
				t.Errorf("%s committed after disconnect: %v", got.name, got.err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("late writer deadlocked")
		}
	}

	// Sequential late effects with the old generation are also fenced.
	if _, err := s.BeginOperation(ctx, calendarLiveResponse(liveAccount, "after-op", "declined")); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Errorf("late admission: %v", err)
	}
	if err := s.PutCollections(ctx, liveAccount, calendarConnection, 1, []calendar.Collection{{ID: "cal", Connection: calendarConnection, ProviderID: "/cal/"}}); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Errorf("late catalog: %v", err)
	}
	if err := s.PutCollections(ctx, liveAccount, calendarConnection, 2, []calendar.Collection{{ID: "cal", Connection: calendarConnection, ProviderID: "/cal/"}}); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Errorf("post-disconnect generation catalog: %v", err)
	}
	if again, err := s.ClaimPending(ctx, "late-worker-2", time.Now().Add(24*time.Hour)); err != nil || len(again) != 0 {
		t.Errorf("disconnected work claimable: %v %v", again, err)
	}
	if _, err := keys.Get(ctx, credential); !errors.Is(err, secrets.ErrNotFound) {
		t.Errorf("credential survived disconnect: %v", err)
	}
	if _, err := r.CalendarEvent(ctx, liveAccount, event.ID); !errors.Is(err, calendar.ErrNotFound) {
		t.Errorf("disconnected event readable: %v", err)
	}
	for _, table := range []string{"node_calendar_collections", "node_calendar_resources", "node_calendar_events", "node_calendar_sync_generations", "node_calendar_sync_staging"} {
		var n int
		if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE account_id=$1", liveAccount.String()).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s resurrected %d rows: %v", table, n, err)
		}
	}
	// A possibly dispatched response survives only as a scrubbed receipt.
	var unscrubbed, withPayload int
	if err := r.pool.QueryRow(ctx, "SELECT count(*) FILTER (WHERE NOT payload_scrubbed), count(*) FILTER (WHERE position('exact MIME' in convert_from(frozen_operation,'UTF8'))>0) FROM node_calendar_operations WHERE account_id=$1", liveAccount.String()).Scan(&unscrubbed, &withPayload); err != nil || unscrubbed != 0 || withPayload != 0 {
		t.Errorf("disconnect kept unscrubbed operations=%d payloads=%d: %v", unscrubbed, withPayload, err)
	}
	var secretsLeft int
	if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM node_secrets WHERE account_id=$1 AND calendar_connection=$2", liveAccount.String(), string(calendarConnection)).Scan(&secretsLeft); err != nil || secretsLeft != 0 {
		t.Errorf("secret rows after disconnect=%d %v", secretsLeft, err)
	}
	rows, err := s.Connections(ctx, liveAccount)
	if err != nil || len(rows) != 1 || rows[0].Enabled || rows[0].Generation != 2 {
		t.Errorf("terminal connection = %+v %v", rows, err)
	}
}
