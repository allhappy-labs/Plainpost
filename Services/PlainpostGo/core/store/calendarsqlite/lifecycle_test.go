package calendarsqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	connID calendar.ConnectionID = "10000000-0000-4000-8000-000000000001"
	calID  calendar.CalendarID   = "calendar-1"
)

var bg = context.Background()

func seedConnection(t *testing.T, d *DB, owner calendar.DeliveryOwner) {
	t.Helper()
	c := calendar.Connection{ID: connID, Account: testAccount, Generation: 1, Kind: "caldav", Endpoint: "https://dav.example.test", Delivery: owner, AttendeeAddress: "me@example.test", Enabled: true}
	if err := d.PutConnection(bg, c, 0); err != nil {
		t.Fatal(err)
	}
	if err := d.PutCollections(bg, testAccount, connID, 1, []calendar.Collection{{ID: calID, Connection: connID, ProviderID: "/cal/", Name: "Work", Writable: true, SyncCollection: true}}); err != nil {
		t.Fatal(err)
	}
	r := calendar.Resource{Account: testAccount, Connection: connID, Calendar: calID, Kind: "caldav", ProviderID: "/cal/e.ics", Revision: "etag-1", Data: []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")}
	if err := d.CommitBatch(bg, testAccount, connID, 1, calID, calendar.Batch{Resources: []calendar.Resource{r}, Checkpoint: "c-1", Complete: true}); err != nil {
		t.Fatal(err)
	}
}

// frozenResponse is a frozen RSVP (connection owner caldav_server) in its first state.
func frozenResponse(id string, response calendar.Participation) calendar.OperationRecord {
	c := calendar.Command{OperationID: id, Connection: connID, Generation: 1, Event: calendar.EventID("event-" + id), Invitation: calendar.InvitationID("inv-" + id), Revision: "etag-1", Scope: "series", Response: &response}
	source := calendar.Resource{Account: testAccount, Connection: connID, Calendar: calID, Kind: "caldav", ProviderID: "/cal/" + id + ".ics", Revision: "etag-1", Data: []byte("x")}
	prepared := source
	prepared.Data = []byte("prepared")
	op := calendar.OperationRecord{Account: testAccount, Command: c, Generation: 1,
		Receipt: calendar.Receipt{OperationID: id, Owner: "caldav_server", Calendar: "pending", Delivery: "not_needed", Event: c.Event},
		Frozen:  &calendar.FrozenOperation{Source: source, Prepared: prepared, Target: calendar.Collection{ID: calID, Connection: connID}, TrustEpoch: 1, Attendee: "me@example.test", InvitationRevision: "r-" + id}}
	body, _ := json.Marshal(c)
	op.RequestBody, op.Digest = body, sha256.Sum256(body)
	return op
}

func begin(t *testing.T, d *DB, op calendar.OperationRecord) calendar.OperationRecord {
	t.Helper()
	got, err := d.BeginOperation(bg, op)
	if err != nil {
		t.Fatalf("begin %s: %v", op.Command.OperationID, err)
	}
	return got
}

func advance(t *testing.T, d *DB, op calendar.OperationRecord, calendarState calendar.StepState) calendar.OperationRecord {
	t.Helper()
	next := op.Receipt
	next.Calendar = calendarState
	if err := d.AdvanceOperation(bg, testAccount, op.Receipt.OperationID, op.Receipt, next); err != nil {
		t.Fatalf("advance %s to %s: %v", op.Receipt.OperationID, calendarState, err)
	}
	op.Receipt = next
	return op
}

// seedJournal leaves operations in every unsettled state, a settled one, an alias and a setup in flight.
func seedJournal(t *testing.T, d *DB) {
	t.Helper()
	seedConnection(t, d, "caldav_server")
	begin(t, d, frozenResponse("pending", "accepted"))
	advance(t, d, begin(t, d, frozenResponse("in-flight", "accepted")), "in_flight")
	advance(t, d, advance(t, d, begin(t, d, frozenResponse("uncertain", "accepted")), "in_flight"), "uncertain")
	advance(t, d, advance(t, d, begin(t, d, frozenResponse("confirmed", "declined")), "in_flight"), "confirmed")
	repeat := frozenResponse("pending", "accepted")
	repeat.Command.OperationID, repeat.Receipt.OperationID = "pending-again", "pending-again"
	body, _ := json.Marshal(repeat.Command)
	repeat.RequestBody, repeat.Digest = body, sha256.Sum256(body)
	if got := begin(t, d, repeat); got.Receipt.OperationID != "pending" {
		t.Fatalf("alias = %+v", got.Receipt)
	}
	// A claimed (leased) one.
	if claimed, err := d.ClaimPending(bg, "worker", time.Now()); err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %v %v", claimed, err)
	}
	setup := calendar.SetupRecord{Account: testAccount, OperationID: "setup-1", Connection: "10000000-0000-4000-8000-000000000009", Generation: 1, TrustEpoch: 1, State: "pending", Digest: sha256.Sum256([]byte("setup-1"))}
	conn := calendar.Connection{ID: setup.Connection, Account: testAccount, Generation: 1, Kind: "caldav", Delivery: "email", Enabled: true}
	if _, err := d.BeginCalendarSetup(bg, setup, conn); err != nil {
		t.Fatal(err)
	}
	if err := d.AdvanceCalendarSetup(bg, setup, "pending", "in_flight"); err != nil {
		t.Fatal(err)
	}
}

func journal(t *testing.T, d *DB) map[string]calendar.Receipt {
	t.Helper()
	out := map[string]calendar.Receipt{}
	for _, id := range []string{"pending", "in-flight", "uncertain", "confirmed", "pending-again"} {
		op, err := d.Operation(bg, testAccount, id)
		if err != nil {
			t.Fatalf("operation %s after: %v", id, err)
		}
		if !op.LeaseUntil.IsZero() && id != "pending" && id != "pending-again" {
			t.Fatalf("%s kept a lease", id)
		}
		out[id] = op.Receipt
	}
	return out
}

func TestCacheVersionBumpKeepsDurableTables(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	before := journal(t, d)
	if _, err := d.db.ExecContext(bg, `CREATE TABLE calendar_retired_cache (x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.ExecContext(bg, `UPDATE calendar_store_meta SET value='0' WHERE key='cache_version'`); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err := Open(bg, dir, store.Writer, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if !d.WasReset() {
		t.Fatal("a cache bump isn't reported")
	}
	// Durable: the journal, its alias, the setup and the connections, exactly as they were.
	after := journal(t, d)
	for id, receipt := range before {
		if after[id] != receipt {
			t.Fatalf("%s changed across a cache bump: %+v → %+v", id, receipt, after[id])
		}
	}
	if setup, err := d.CalendarSetup(bg, testAccount, "setup-1"); err != nil || setup.State != "in_flight" {
		t.Fatalf("setup = %+v %v", setup, err)
	}
	if conns, err := d.Connections(bg, testAccount); err != nil || len(conns) != 2 {
		t.Fatalf("connections = %+v %v", conns, err)
	}
	// Cache: empty, and a table only an older cache had is gone; the calendar resyncs from an empty checkpoint.
	if got, err := d.Resources(bg, testAccount, []calendar.CalendarID{calID}); err != nil || len(got) != 0 {
		t.Fatalf("resources kept: %+v %v", got, err)
	}
	if cols, _ := d.Collections(bg, testAccount, nil); len(cols) != 0 {
		t.Fatalf("collections kept: %+v", cols)
	}
	var stray int
	if err := d.db.QueryRowContext(bg, `SELECT count(*) FROM sqlite_schema WHERE name='calendar_retired_cache'`).Scan(&stray); err != nil || stray != 0 {
		t.Fatalf("old cache table kept: %d %v", stray, err)
	}
	m, _, _ := readMeta(bg, d.db)
	if m.cacheVersion != CalendarCacheSchemaVersion || m.opsVersion != CalendarOpsSchemaVersion || m.epoch != testEpoch {
		t.Fatalf("meta = %+v", m)
	}
}

func TestResetCarriesOverEveryUnsettledStep(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	if steps, err := d.UnsettledSteps(bg); err != nil || steps != 2 {
		t.Fatalf("unsettled steps = %d %v (an operation and a setup in flight)", steps, err)
	}
	before := journal(t, d)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err := OpenWriterReset(bg, dir, Options{Epoch: "epoch-2"})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if !d.WasReset() || d.Epoch() != "epoch-2" {
		t.Fatalf("reset = %v epoch %q", d.WasReset(), d.Epoch())
	}
	if pending, err := d.CarryOverPending(); pending || err != nil {
		t.Fatalf("carry-over pending = %v %v", pending, err)
	}
	after := journal(t, d)
	for id, receipt := range before {
		want := receipt
		if receipt.Calendar == "in_flight" {
			// Its worker stopped before the file moved: it comes over as an expired claim ends.
			want.Calendar, want.Code = "uncertain", "reconciliation_required"
		}
		if after[id] != want {
			t.Fatalf("%s: %+v, want %+v", id, after[id], want)
		}
	}
	if setup, err := d.CalendarSetup(bg, testAccount, "setup-1"); err != nil || setup.State != "uncertain" {
		t.Fatalf("setup in flight = %+v %v", setup, err)
	}
	if steps, _ := d.UnsettledSteps(bg); steps != 0 {
		t.Fatalf("steps in flight after reset = %d", steps)
	}
	// The cache starts over; the leases are gone, so the pending step is claimable at once.
	if got, _ := d.Resources(bg, testAccount, []calendar.CalendarID{calID}); len(got) != 0 {
		t.Fatalf("resources carried: %+v", got)
	}
	// Its connection's collections resync; the work index still sees the step.
	claimed, err := d.ClaimPending(bg, "worker-2", time.Now())
	if err != nil || len(claimed) != 1 || claimed[0].Receipt.OperationID != "pending" {
		t.Fatalf("claim after reset = %+v %v", claimed, err)
	}
	if asides, _ := AsideFiles(filepath.Join(dir, store.CalendarFileName)); len(asides) != 0 {
		t.Fatalf("aside files left: %v", asides)
	}
}

func TestAnotherEpochRecreatesTheFile(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	// The mail file was reset and the calendar didn't follow (a crash in between): the writer recreates it.
	d, err := Open(bg, dir, store.Writer, Options{Epoch: "epoch-2"})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if !d.WasReset() || d.Epoch() != "epoch-2" {
		t.Fatalf("reset = %v epoch %q", d.WasReset(), d.Epoch())
	}
	if _, err := d.Operation(bg, testAccount, "uncertain"); err != nil {
		t.Fatalf("durable row lost: %v", err)
	}
}

func TestReaderFollowsTheWritersFile(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedConnection(t, d, "email")
	if _, err := Open(bg, dir, store.Reader, Options{Epoch: "epoch-2"}); !errors.As(err, new(*EpochMismatchError)) {
		t.Fatalf("reader of another epoch: %v", err)
	}
	if _, err := Open(bg, t.TempDir(), store.Reader, Options{Epoch: testEpoch}); !errors.As(err, new(*store.SchemaMismatchError)) {
		t.Fatalf("reader without a file: %v", err)
	}
	r, err := Open(bg, dir, store.Reader, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Role() != store.Reader || r.WasReset() {
		t.Fatalf("reader role %v reset %v", r.Role(), r.WasReset())
	}
	if got, err := r.Resources(bg, testAccount, []calendar.CalendarID{calID}); err != nil || len(got) != 1 {
		t.Fatalf("reader resources = %+v %v", got, err)
	}
	c := calendar.Connection{ID: "10000000-0000-4000-8000-000000000002", Account: testAccount, Generation: 1, Kind: "caldav", Delivery: "email", Enabled: true}
	if err := r.PutConnection(bg, c, 0); !errors.Is(err, errReadOnly) {
		t.Fatalf("reader write: %v", err)
	}
	// A cache bump the writer hasn't made yet: the reader waits for it.
	if _, err := d.db.ExecContext(bg, `UPDATE calendar_store_meta SET value='0' WHERE key='cache_version'`); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(bg, dir, store.Reader, Options{Epoch: testEpoch}); !errors.As(err, new(*store.SchemaMismatchError)) {
		t.Fatalf("reader of another cache version: %v", err)
	}
}

func TestUnreadableFileIsKeptAside(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, store.CalendarFileName)
	if err := os.WriteFile(path, []byte(strings.Repeat("not a database ", 512)), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := Open(bg, dir, store.Writer, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	pending, carryErr := d.CarryOverPending()
	if !d.WasReset() || !pending || carryErr == nil {
		t.Fatalf("reset %v pending %v err %v", d.WasReset(), pending, carryErr)
	}
	seedConnection(t, d, "email") // the new file works
}

func TestCarryOverKeepsANewerBuildsDurableTable(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedConnection(t, d, "email")
	// A newer build's durable table, listed in the file's meta.
	if _, err := d.db.ExecContext(bg, `CREATE TABLE calendar_future_ledger (account_id TEXT NOT NULL, id TEXT PRIMARY KEY, note TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.ExecContext(bg, `INSERT INTO calendar_future_ledger(account_id,id,note) VALUES(?, 'a', 'kept')`, testAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.ExecContext(bg, `UPDATE calendar_store_meta SET value=? WHERE key='ops_tables'`, opsTableList([]string{"calendar_future_ledger"})); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.ExecContext(bg, `UPDATE calendar_store_meta SET value='0' WHERE key='cache_version'`); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	// A cache bump keeps it…
	d, err := Open(bg, dir, store.Writer, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	var note string
	if err := d.db.QueryRowContext(bg, `SELECT note FROM calendar_future_ledger`).Scan(&note); err != nil || note != "kept" {
		t.Fatalf("after cache bump: %q %v", note, err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	// …and so does a reset.
	d, err = OpenWriterReset(bg, dir, Options{Epoch: "epoch-2"})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.db.QueryRowContext(bg, `SELECT note FROM calendar_future_ledger`).Scan(&note); err != nil || note != "kept" {
		t.Fatalf("after reset: %q %v", note, err)
	}
	m, _, _ := readMeta(bg, d.db)
	if !strings.Contains(strings.Join(m.opsTables, ","), "calendar_future_ledger") {
		t.Fatalf("ops tables = %v", m.opsTables)
	}
}

func TestDurableMigrationsAreRegisteredAndRerunnable(t *testing.T) {
	versions := opsVersions()
	if len(versions) != CalendarOpsSchemaVersion || versions[0] != 1 || versions[len(versions)-1] != CalendarOpsSchemaVersion {
		t.Fatalf("durable versions %v, want 1…%d", versions, CalendarOpsSchemaVersion)
	}
	d, _ := openTestWriter(t, Options{})
	// Every table a migration creates is a durable one; every other table is cache.
	rows, err := d.db.QueryContext(bg, `SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		_ = rows.Scan(&name)
		tables = append(tables, name)
	}
	rows.Close()
	sort.Strings(tables)
	for _, table := range tables {
		inMigration := false
		for _, v := range versions {
			if strings.Contains(opsMigrations[v], "CREATE TABLE IF NOT EXISTS "+table+" ") {
				inMigration = true
			}
		}
		if inMigration != (isOpsTable(table) && table != metaTable) {
			t.Errorf("%s: created by a durable migration %v, listed durable %v", table, inMigration, isOpsTable(table))
		}
	}
	// A version that partly ran before a crash runs again whole.
	seedConnection(t, d, "email")
	for _, v := range versions {
		if _, err := d.db.ExecContext(bg, opsMigrations[v]); err != nil {
			t.Fatalf("version %d again: %v", v, err)
		}
	}
	if conns, _ := d.Connections(bg, testAccount); len(conns) != 1 {
		t.Fatalf("connections after rerun: %+v", conns)
	}
}

func TestOneWriterAndCloseReleases(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	if _, err := Open(bg, dir, store.Writer, Options{Epoch: testEpoch}); !errors.Is(err, ErrWriterLocked) {
		t.Fatalf("second writer: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	again, err := Open(bg, dir, store.Writer, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatalf("writer after close: %v", err)
	}
	if again.WasReset() {
		t.Fatal("a plain reopen reports a reset")
	}
	_ = again.Close()
	if _, err := Open(bg, dir, store.Writer, Options{}); err == nil {
		t.Fatal("open without an epoch")
	}
}

func TestRemoveAccountAndRetiredSecrets(t *testing.T) {
	var retired []string
	d, _ := openTestWriter(t, Options{SecretsRetired: func(a identity.AccountID, ids []calendar.ConnectionID) {
		for _, id := range ids {
			retired = append(retired, a.String()+"/"+string(id))
		}
	}})
	seedJournal(t, d)
	if err := d.Disconnect(bg, testAccount, connID, 1); err != nil {
		t.Fatal(err)
	}
	if len(retired) != 1 || !strings.HasSuffix(retired[0], string(connID)) {
		t.Fatalf("retired after disconnect = %v", retired)
	}
	retired = nil
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	if len(retired) != 2 {
		t.Fatalf("retired after RemoveAccount = %v", retired)
	}
	tables, err := accountTables(bg, d.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		var n int
		if err := d.db.QueryRowContext(bg, `SELECT count(*) FROM "`+table+`" WHERE account_id=?`, testAccount.String()).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s keeps %d rows (%v)", table, n, err)
		}
	}
}

// TestQueryPlansUseIndexes: the window, invitation, receipt and claim reads never scan a table (phase 7 plan, P7-s1
// gate). The claim walks its partial work index, which holds only claimable operations.
func TestQueryPlansUseIndexes(t *testing.T) {
	d, _ := openTestWriter(t, Options{})
	a := testAccount.String()
	queries := map[string]struct {
		query string
		args  []any
	}{
		"window refreshed at": {refreshedAtQuery, []any{a, "c1"}},
		"window resources":    {resourcesQuery(2), []any{a, "c1", "c2"}},
		"window span":         {windowResourcesQuery(2), []any{a, "c1", "c2", int64(0), int64(1)}},
		"resolve many":        {resolveManyQuery(2), []any{a, string(connID), "u1", "u2"}},
		"index pending":       {indexPendingQuery, []any{a, string(connID)}},
		"receipts":            {operationReceiptsQuery(2), []any{a, "op1", "op2"}},
		"window collections":  {`SELECT x.id FROM calendar_collections x JOIN calendar_connections c ON c.account_id=x.account_id AND c.id=x.connection_id WHERE x.account_id=? AND c.enabled AND x.id IN (?,?) ORDER BY x.id`, []any{a, "c1", "c2"}},
		"window checkpoint":   {checkpointQuery, []any{a, "c1"}},
		"event":               {eventQuery, []any{a, "e"}},
		"invitations":         {invitationsQuery(2), []any{a, "m1", "m2"}},
		"response invitation": {responseInvitationQuery, []any{a, "inv"}},
		"invitation resolve":  {resolveQuery, []any{a, string(connID), "uid"}},
		"pending jobs":        {pendingJobsQuery, []any{a}},
		"receipt":             {"SELECT " + operationColumns + " FROM calendar_operations WHERE account_id=? AND operation_id=?", []any{a, "op"}},
		"receipt alias":       {"SELECT canonical_id,request_digest FROM calendar_operation_aliases WHERE account_id=? AND operation_id=?", []any{a, "op"}},
		"intent":              {intentQuery, []any{a, []byte{1}}},
		"claim":               {claimQuery, []any{int64(0), 12}},
		"unsettled steps":     {unsettledStepsQuery, nil},
	}
	for name, q := range queries {
		plan := queryPlan(t, d.db, q.query, q.args...)
		for _, line := range plan {
			if strings.HasPrefix(line, "SCAN ") && !strings.HasPrefix(line, "SCAN o USING INDEX calendar_operations_claim") && !partialInFlight(line) {
				t.Errorf("%s scans: %q (plan %q)", name, line, plan)
			}
		}
		// Each read searches by its whole key, not by a prefix of a wider one.
		if want := wantIndex[name]; want != "" && !strings.Contains(strings.Join(plan, "\n"), want) {
			t.Errorf("%s doesn't search %q: %q", name, want, plan)
		}
	}
}

var wantIndex = map[string]string{
	"window resources":    "calendar_resources_calendar (account_id=? AND calendar_id=?)",
	"window span":         "calendar_resources_window (account_id=? AND calendar_id=? AND span_end>?)",
	"resolve many":        "calendar_uid_index_lookup (account_id=? AND connection_id=? AND uid=?)",
	"receipts":            "(account_id=? AND operation_id=?)",
	"window collections":  "(account_id=? AND id=?)",
	"window checkpoint":   "calendar_sync_generations_calendar (account_id=? AND calendar_id=?)",
	"window refreshed at": "calendar_sync_generations_calendar (account_id=? AND calendar_id=?)",
	"event":               "(account_id=? AND event_id=?)",
	"invitations":         "(account_id=? AND message_id=?)",
	"response invitation": "calendar_invitations_id (account_id=? AND invitation_id=?)",
	"invitation resolve":  "calendar_uid_index_lookup (account_id=? AND connection_id=? AND uid=?)",
	"pending jobs":        "calendar_invitation_jobs_state (account_id=? AND state=?)",
	"receipt":             "(account_id=? AND operation_id=?)",
	"receipt alias":       "(account_id=? AND operation_id=?)",
	"intent":              "calendar_operations_intent (account_id=? AND intent_digest=?)",
	"claim":               "calendar_operations_claim",
	"unsettled steps":     "calendar_setup_in_flight",
}

// partialInFlight: a count's walk of a partial index that holds only the steps in flight.
func partialInFlight(line string) bool {
	if line == "SCAN CONSTANT ROW" {
		return true
	}
	for _, index := range []string{"calendar_operations_calendar_in_flight", "calendar_operations_delivery_in_flight", "calendar_setup_in_flight"} {
		if strings.HasSuffix(line, "USING COVERING INDEX "+index) || strings.HasSuffix(line, "USING INDEX "+index) {
			return true
		}
	}
	return false
}

// The claim index's literal reconcile bound is calendar.MaxReconcileAttempts: a claim never walks an uncertain write
// with its attempts used up, and the index never leaves out one it may still claim.
func TestClaimIndexMatchesTheReconcileBound(t *testing.T) {
	d, _ := openTestWriter(t, Options{})
	var ddl string
	if err := d.db.QueryRowContext(bg, `SELECT sql FROM sqlite_schema WHERE name='calendar_operations_claim'`).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	bound := fmt.Sprintf("reconcile_attempts<%d)", calendar.MaxReconcileAttempts)
	if !strings.Contains(ddl, bound) || !strings.Contains(claimQuery, "o."+bound) {
		t.Fatalf("claim index or query doesn't bound reconcile attempts at %d: %s", calendar.MaxReconcileAttempts, ddl)
	}
	plan := strings.Join(queryPlan(t, d.db, unsettledStepsQuery), "\n")
	for _, index := range []string{"calendar_operations_calendar_in_flight", "calendar_operations_delivery_in_flight", "calendar_setup_in_flight"} {
		if !strings.Contains(plan, index) {
			t.Errorf("UnsettledSteps doesn't read %s: %s", index, plan)
		}
	}
	var old int
	_ = d.db.QueryRowContext(bg, `SELECT count(*) FROM sqlite_schema WHERE name='calendar_operations_work'`).Scan(&old)
	if old != 0 {
		t.Fatal("the old work index is kept")
	}
}

func queryPlan(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(bg, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain %s: %v", query, err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	return plan
}
