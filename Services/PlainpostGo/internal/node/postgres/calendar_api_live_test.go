package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/google/uuid"
)

func TestCalendarLiveSetupJournalReplayIsolationAndErasure(t *testing.T) {
	r, _ := calendarLiveStore(t)
	ctx := context.Background()
	conn := calendarLiveConnection(liveAccount)
	record := calendar.SetupRecord{Account: liveAccount, OperationID: "setup-1", Connection: conn.ID, Generation: 1, TrustEpoch: 2, Digest: sha256.Sum256([]byte("setup body")), State: "pending"}
	got, err := r.BeginCalendarSetup(ctx, record, conn)
	if err != nil || got.Connection != conn.ID {
		t.Fatal(got, err)
	}
	reopened := &Repository{pool: r.pool}
	again, err := reopened.BeginCalendarSetup(ctx, record, conn)
	if err != nil || got != again {
		t.Fatal("restart replay", err)
	}
	changed := record
	changed.Digest[0] ^= 1
	if _, err = r.BeginCalendarSetup(ctx, changed, conn); !errors.Is(err, calendar.ErrConflict) {
		t.Fatal("digest mismatch accepted", err)
	}
	changed = record
	changed.TrustEpoch++
	if _, err = r.BeginCalendarSetup(ctx, changed, conn); !errors.Is(err, calendar.ErrConflict) {
		t.Fatal("epoch mismatch accepted", err)
	}
	if err = r.AdvanceCalendarSetup(ctx, record, "pending", "in_flight"); err != nil {
		t.Fatal(err)
	}
	if err = r.AdvanceCalendarSetup(ctx, record, "pending", "confirmed"); !errors.Is(err, calendar.ErrConflict) {
		t.Fatal("CAS ignored", err)
	}
	foreign := mustAccountID("20000000-0000-0000-0000-000000000002")
	if _, err = r.CalendarSetup(ctx, foreign, "setup-1"); !errors.Is(err, calendar.ErrNotFound) {
		t.Fatal("foreign journal visible", err)
	}
	var key [32]byte
	key[0] = 42
	ss, err := secrets.NewPostgresSecretStore(ctx, r.pool, calendarKeySource{keys: secrets.KeySet{CurrentVersion: 1, Current: key}}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := secrets.NewCalendarSecretRef(liveAccount, uuid.MustParse(string(conn.ID)), secrets.SecretKindCalendarSetupJournal)
	if err != nil {
		t.Fatal(err)
	}
	if err = ss.Put(ctx, ref, []byte("sensitive setup code")); err != nil {
		t.Fatal(err)
	}
	raw, err := ss.Get(ctx, ref)
	if err != nil || string(raw) != "sensitive setup code" {
		t.Fatal("journal roundtrip", err)
	}
	var leaked int
	if err = r.pool.QueryRow(ctx, "SELECT count(*) FROM node_secrets WHERE position($1::bytea in payload_ciphertext)>0", []byte("sensitive setup code")).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatal("plaintext journal", err)
	}
	if err = r.Disconnect(ctx, liveAccount, conn.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err = ss.Get(ctx, ref); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatal("journal secret retained", err)
	}
	if retained, err := r.CalendarSetup(ctx, liveAccount, "setup-1"); err != nil || retained.State != "uncertain" || retained.Digest != record.Digest {
		t.Fatal("non-secret setup dedup metadata lost", err)
	}
}

func TestCalendarLiveSetupCodeCannotBeReusedAcrossOperations(t *testing.T) {
	r, _ := calendarLiveStore(t)
	ctx := context.Background()
	c := calendarLiveConnection(liveAccount)
	record := calendar.SetupRecord{Account: liveAccount, OperationID: "setup-1", Connection: c.ID, Generation: 1, TrustEpoch: 2, Digest: sha256.Sum256([]byte("request")), AuthorizationDigest: sha256.Sum256([]byte("single-use code")), State: "pending"}
	if _, err := r.BeginCalendarSetup(ctx, record, c); err != nil {
		t.Fatal(err)
	}
	if err := r.AdvanceCalendarSetup(ctx, record, "pending", "in_flight"); err != nil {
		t.Fatal(err)
	}
	if err := r.CompleteCalendarSetup(ctx, record, c, nil); err != nil {
		t.Fatal(err)
	}
	other := record
	other.OperationID = "setup-2"
	other.Connection = calendar.ConnectionID(uuid.NewString())
	other.Digest = sha256.Sum256([]byte("another request"))
	c.ID = other.Connection
	if _, err := r.BeginCalendarSetup(ctx, other, c); !errors.Is(err, calendar.ErrConflict) {
		t.Fatal("single-use code did not return conflict", err)
	}
	reopened := &Repository{pool: r.pool}
	got, err := reopened.CalendarSetup(ctx, liveAccount, "setup-1")
	if err != nil || got.State != "confirmed" {
		t.Fatal("completion not durable", err)
	}
}
func TestCalendarLiveCredentialGenerationFence(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	c := calendarLiveConnection(liveAccount)
	if err := s.PutConnection(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	ss, err := secrets.NewPostgresSecretStore(ctx, r.pool, calendarKeySource{keys: secrets.KeySet{CurrentVersion: 1, Current: [32]byte{42}}}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	stale, err := secrets.NewCalendarGenerationSecretRef(liveAccount, uuid.MustParse(string(c.ID)), 1, secrets.SecretKindCalendarOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err = ss.Put(ctx, stale, []byte("old credential")); err != nil {
		t.Fatal(err)
	}
	c.Generation = 2
	if err = s.PutConnection(ctx, c, 1); err != nil {
		t.Fatal(err)
	}
	fresh, _ := secrets.NewCalendarGenerationSecretRef(liveAccount, uuid.MustParse(string(c.ID)), 2, secrets.SecretKindCalendarOAuthCredential)
	if err = ss.Put(ctx, fresh, []byte("new credential")); err != nil {
		t.Fatal(err)
	}
	if err = ss.Put(ctx, stale, []byte("late refreshed old credential")); !errors.Is(err, secrets.ErrConflict) {
		t.Fatal("stale credential overwrote generation", err)
	}
	if err = ss.Delete(ctx, stale); err != nil {
		t.Fatal(err)
	}
	value, err := ss.Get(ctx, fresh)
	if err != nil || string(value) != "new credential" {
		t.Fatal("credential lost", err)
	}
}

func TestCalendarLiveDisconnectOperationIsIdempotent(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	c := calendarLiveConnection(liveAccount)
	if err := s.PutConnection(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	op := calendar.SetupRecord{Account: liveAccount, Connection: c.ID, ExpectedGeneration: 1, Generation: 2, TrustEpoch: 2, OperationID: "disconnect-1", Digest: sha256.Sum256([]byte("disconnect body"))}
	first, err := r.DisconnectCalendar(ctx, op)
	if err != nil || first.Enabled || first.Generation != 2 {
		t.Fatal("disconnect failed", err)
	}
	next := &Repository{pool: r.pool}
	again, err := next.DisconnectCalendar(ctx, op)
	if err != nil || again != first {
		t.Fatal("replay failed", err)
	}
	op.Digest[0] ^= 1
	if _, err = next.DisconnectCalendar(ctx, op); !errors.Is(err, calendar.ErrConflict) {
		t.Fatal("changed replay body accepted", err)
	}
}

func TestCalendarLiveEventReadIsScopedAndDisconnectedEventsDisappear(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	c := calendarLiveConnection(liveAccount)
	if err := s.PutConnection(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	col := calendar.Collection{ID: "opaque-cal", Connection: c.ID, ProviderID: "https://private.example/calendar", Timezone: "UTC"}
	if err := s.PutCollections(ctx, liveAccount, c.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	resource := calendar.Resource{Account: liveAccount, Connection: c.ID, Calendar: col.ID, Kind: "caldav", ProviderID: "https://private.example/event", Revision: "etag", Data: []byte("original")}
	event := calendar.Event{ID: "opaque-event", Key: calendar.EventKey{Account: liveAccount, Connection: c.ID, Calendar: col.ID, ProviderID: resource.ProviderID, UID: "uid"}, Revision: "etag", Title: "Private event"}
	if err := s.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "", &calendar.Batch{Resources: []calendar.Resource{resource}, Checkpoint: "cp", Complete: true}, time.Now(), []calendar.Event{event}); err != nil {
		t.Fatal(err)
	}
	got, err := r.CalendarEvent(ctx, liveAccount, event.ID)
	if err != nil || got.Title != event.Title {
		t.Fatal("read failed", err)
	}
	foreign := mustAccountID("20000000-0000-0000-0000-000000000002")
	if _, err = r.CalendarEvent(ctx, foreign, event.ID); !errors.Is(err, calendar.ErrNotFound) {
		t.Fatal("foreign event exposed", err)
	}
	if err = s.Disconnect(ctx, liveAccount, c.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err = r.CalendarEvent(ctx, liveAccount, event.ID); !errors.Is(err, calendar.ErrNotFound) {
		t.Fatal("disconnected event exposed", err)
	}
}

func TestCalendarLiveEventResourceResolvesOpaqueMapping(t *testing.T) {
	r, _ := liveRepository(t)
	ctx := context.Background()
	c := calendar.Connection{Account: liveAccount, ID: "10000000-0000-4000-8000-000000000099", Generation: 1, Kind: "caldav", Enabled: true, Delivery: "email"}
	if err := r.PutConnection(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	col := calendar.Collection{ID: "edit-col", Connection: c.ID, ProviderID: "https://calendar.example.test/private/"}
	if err := r.PutCollections(ctx, liveAccount, c.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	source := calendar.Resource{Account: liveAccount, Connection: c.ID, Calendar: col.ID, Kind: "caldav", ProviderID: col.ProviderID + "opaque.ics", Revision: "v1", Data: []byte("raw")}
	e := calendar.Event{ID: "opaque-edit", Key: calendar.EventKey{Account: liveAccount, Connection: c.ID, Calendar: col.ID, ProviderID: source.ProviderID, UID: "uid"}, Revision: "v1", Start: calendar.CalendarTime{Kind: "date", Value: "2026-09-14", Timezone: "UTC"}, End: calendar.CalendarTime{Kind: "date", Value: "2026-09-15", Timezone: "UTC"}}
	if err := r.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "", &calendar.Batch{Resources: []calendar.Resource{source}, Complete: true}, time.Now(), []calendar.Event{e}); err != nil {
		t.Fatal(err)
	}
	got, raw, err := r.EventResource(ctx, liveAccount, e.ID)
	if err != nil || got.ID != e.ID || raw.ProviderID != source.ProviderID || string(raw.Data) != "raw" {
		t.Fatal(got, raw, err)
	}
	if _, _, err = r.EventResource(ctx, liveAccount, calendar.EventID(source.ProviderID)); err == nil {
		t.Fatal("provider path accepted as event ID")
	}
	col.Scheduling = true
	if err = r.PutCollections(ctx, liveAccount, c.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	q := calendar.Command{OperationID: "edit-server", Connection: c.ID, Generation: 1, Event: e.ID, Revision: "v1", Scope: "occurrence", Edit: &calendar.Edit{Title: "Changed"}}
	body, _ := json.Marshal(q)
	op := calendar.OperationRecord{Account: liveAccount, Command: q, Generation: 1, RequestBody: body, Digest: sha256.Sum256(body), Receipt: calendar.Receipt{OperationID: q.OperationID, Owner: "caldav_server", Calendar: "pending", Delivery: "not_needed", Event: e.ID, Revision: q.Revision}}
	if _, err = r.BeginOperation(ctx, op); err != nil {
		t.Fatal("scheduling collection must own delivery", err)
	}
	if err = r.Disconnect(ctx, liveAccount, c.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err = r.EventResource(ctx, liveAccount, e.ID); err == nil {
		t.Fatal("disconnected mapping resolved")
	}
}

// No storage path admits more calendars per connection than the closed
// catalog can carry, and a failed creation retires only older failed
// creations, never an established connection or a failed reconfiguration.
func TestCalendarLiveCatalogAdmissionBounds(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	c := calendarLiveConnection(liveAccount)
	c.ID = "10000000-0000-4000-8000-0000000000c1"
	if err := s.PutConnection(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	over := []calendar.Collection{}
	for i := 0; i <= calendar.MaxConnectionCalendars; i++ {
		over = append(over, calendar.Collection{ID: calendar.CalendarID(fmt.Sprintf("cal-%03d", i)), Connection: c.ID, ProviderID: fmt.Sprintf("/cal/%03d/", i)})
	}
	count := func() int {
		t.Helper()
		var n int
		if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM node_calendar_collections WHERE account_id=$1", liveAccount.String()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := s.PutCollections(ctx, liveAccount, c.ID, 1, over); !errors.Is(err, calendar.ErrCalendarLimit) || count() != 0 {
		t.Fatalf("201 calendars via PutCollections: %v persisted=%d", err, count())
	}
	if err := s.PutCollections(ctx, liveAccount, c.ID, 1, over[:calendar.MaxConnectionCalendars]); err != nil || count() != calendar.MaxConnectionCalendars {
		t.Fatalf("200 calendars via PutCollections: %v persisted=%d", err, count())
	}

	begin := func(operation string, connection calendar.ConnectionID, expected uint64) calendar.SetupRecord {
		t.Helper()
		record := calendar.SetupRecord{Account: liveAccount, OperationID: operation, Connection: connection, ExpectedGeneration: expected, Generation: expected + 1, TrustEpoch: 1, Digest: sha256.Sum256([]byte(operation)), State: "pending"}
		if _, err := r.BeginCalendarSetup(ctx, record, calendar.Connection{Account: liveAccount, ID: connection, Generation: expected + 1, Kind: "caldav", Delivery: "email", Enabled: true}); err != nil {
			t.Fatal(err)
		}
		if err := r.AdvanceCalendarSetup(ctx, record, "pending", "in_flight"); err != nil {
			t.Fatal(err)
		}
		record.State = "in_flight"
		return record
	}
	completing := begin("complete-over", "10000000-0000-4000-8000-0000000000c2", 0)
	if err := r.CompleteCalendarSetup(ctx, completing, calendar.Connection{Account: liveAccount, ID: completing.Connection, Generation: 1, Kind: "caldav", Delivery: "email", Enabled: true}, over); !errors.Is(err, calendar.ErrCalendarLimit) {
		t.Fatalf("201 calendars via setup completion: %v", err)
	}
	if got, err := r.CalendarSetup(ctx, liveAccount, completing.OperationID); err != nil || got.State != "in_flight" || count() != calendar.MaxConnectionCalendars {
		t.Fatalf("rejected completion changed state: %+v %v persisted=%d", got, err, count())
	}

	// Failed reconfiguration of the established connection is kept.
	update := begin("update-fails", c.ID, 1)
	update.Result = "{}"
	if err := r.AdvanceCalendarSetup(ctx, update, "in_flight", "uncertain"); err != nil {
		t.Fatal(err)
	}
	var retiredIDs []calendar.ConnectionID
	for i := 0; i < 3; i++ {
		attempt := begin(fmt.Sprintf("create-fails-%d", i), calendar.ConnectionID(fmt.Sprintf("10000000-0000-4000-8000-0000000000d%d", i)), 0)
		attempt.Result = "{}"
		if err := r.AdvanceCalendarSetup(ctx, attempt, "in_flight", "failed"); err != nil {
			t.Fatal(err)
		}
		retiredIDs = append(retiredIDs, attempt.Connection)
	}
	rows, err := s.Connections(ctx, liveAccount)
	if err != nil {
		t.Fatal(err)
	}
	state := map[calendar.ConnectionID]calendar.Connection{}
	for _, row := range rows {
		state[row.ID] = row
	}
	// A failed reconfiguration never advanced the working connection.
	if !state[c.ID].Enabled || state[c.ID].Generation != 1 {
		t.Fatalf("failed reconfiguration was superseded: %+v", state[c.ID])
	}
	if !state["10000000-0000-4000-8000-0000000000c2"].Enabled {
		t.Fatal("in-flight creation attempt was superseded")
	}
	for i, id := range retiredIDs {
		want := i == len(retiredIDs)-1
		// Failed creations are never enabled; only the newest stays visible.
		if state[id].Enabled || state[id].SetupFailed != want || (!want && state[id].Generation != 2) {
			t.Fatalf("attempt %d enabled=%v visible=%v generation=%d, want visible=%v", i, state[id].Enabled, state[id].SetupFailed, state[id].Generation, want)
		}
		if got, err := r.CalendarSetup(ctx, liveAccount, fmt.Sprintf("create-fails-%d", i)); err != nil || got.State != "failed" || got.Result != "{}" {
			t.Fatalf("superseded setup history lost: %+v %v", got, err)
		}
	}
	if err := s.PutCollections(ctx, liveAccount, retiredIDs[0], 1, nil); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatalf("superseded attempt still writable: %v", err)
	}
}

func TestCalendarLiveFailedCreationCanBeRemoved(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	id := calendar.ConnectionID("10000000-0000-4000-8000-0000000000e1")
	record := calendar.SetupRecord{Account: liveAccount, OperationID: "create-fails", Connection: id, Generation: 1, TrustEpoch: 1, Digest: sha256.Sum256([]byte("create-fails")), State: "pending"}
	if _, err := r.BeginCalendarSetup(ctx, record, calendar.Connection{Account: liveAccount, ID: id, Generation: 1, Kind: "google", Delivery: "google", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := r.AdvanceCalendarSetup(ctx, record, "pending", "in_flight"); err != nil {
		t.Fatal(err)
	}
	record.State, record.Result = "in_flight", "{}"
	if err := r.AdvanceCalendarSetup(ctx, record, "in_flight", "failed"); err != nil {
		t.Fatal(err)
	}
	visible := func() (calendar.Connection, bool) {
		t.Helper()
		rows, err := s.Connections(ctx, liveAccount)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.ID == id {
				return row, row.Enabled || row.SetupFailed
			}
		}
		return calendar.Connection{}, false
	}
	row, shown := visible()
	if !shown || row.Enabled || row.Generation != 1 {
		t.Fatalf("failed creation not listed as failed: %+v", row)
	}
	op := calendar.SetupRecord{Account: liveAccount, Connection: id, ExpectedGeneration: 1, Generation: 2, TrustEpoch: 1, OperationID: "remove-failed", Digest: sha256.Sum256([]byte("remove-failed"))}
	got, err := r.DisconnectCalendar(ctx, op)
	if err != nil || got.Enabled || got.Generation != 2 {
		t.Fatalf("removing failed creation: %+v %v", got, err)
	}
	if row, shown = visible(); shown {
		t.Fatalf("removed failed creation still listed: %+v", row)
	}
	if again, err := r.DisconnectCalendar(ctx, op); err != nil || again != got {
		t.Fatalf("replay: %+v %v", again, err)
	}
	// A row that is neither working nor a failed creation stays unremovable.
	op.OperationID, op.ExpectedGeneration, op.Generation = "remove-again", 2, 3
	if _, err := r.DisconnectCalendar(ctx, op); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatalf("retired row removed again: %v", err)
	}
	if got, err := r.CalendarSetup(ctx, liveAccount, "create-fails"); err != nil || got.State != "failed" {
		t.Fatalf("setup history lost: %+v %v", got, err)
	}
}
