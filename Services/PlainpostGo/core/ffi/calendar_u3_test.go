package ffi

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/internal/caldavtest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// P7-u3 through the ABI.

// The Mac's reader core can only Peek: on old Direct mail (synced before the calendar-parts hook, or before the
// calendar file existed) its CalendarInvitations answers no invitation and names the message in ingestPending; the app
// submits CalendarIngest to the writer, whose loop discovers it and says calendarChanged{invitations}; the reader then
// answers the invitation and nothing pending. A repeat forward is Accepted and changes nothing. The writer's own read
// never carries ingestPending, and CalendarIngest is the writer's and submit only.
func TestCalendarIngestForwardsAReaderReadToTheWriter(t *testing.T) {
	w, c, id := syncedDirectInvitation(t)
	ctx := context.Background()
	// Old mail: the calendar keeps nothing of the message (no leaves, no marker, no invitation).
	engine, err := c.writerEngine(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.ForgetMessages(ctx, "acc_me", []string{id}); err != nil {
		t.Fatal(err)
	}

	readerEvents := newRecorder()
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": c.config.DataDir}, readerEvents.host())
	mustOK(t, calendarSubmitted(t, reader, readerEvents, 1, fixtureRegistration("acc_me", imapFixture(t, c))))
	request := fmt.Sprintf(`{"kind":"CalendarInvitations","accountID":"acc_me","messageIDs":[%q]}`, id)
	before := mustOK(t, calendarCall(t, reader, request)).CalendarInvitationsResult
	if len(before.Invitations) != 0 || !slices.Equal(before.IngestPending, []string{id}) {
		t.Fatalf("reader on old mail: %+v", before)
	}
	if writer := w.ok(w.call(request)).CalendarInvitationsResult; writer.IngestPending != nil {
		t.Fatalf("the writer's read carries ingestPending: %+v", writer)
	}

	// Refusals: a reader can't ingest, and it isn't a call.
	ingest := fmt.Sprintf(`{"kind":"CalendarIngest","accountID":"acc_me","messageIDs":[%q]}`, id)
	if response := calendarSubmitted(t, reader, readerEvents, 2, ingest); response.Ok || response.Error.Code != api.CoreErrorCodeForbidden {
		t.Fatalf("reader CalendarIngest %+v", response)
	}
	if response := w.call(ingest); response.Ok || response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
		t.Fatalf("CalendarIngest as a call %+v", response)
	}

	// The forward. An event says "read again", not which change it reports, and calendarChanges coalesces per account
	// and scope (a trailing event closes each 250ms window): the setup's ingest and the ForgetMessages above can still
	// have one on its way when the forward is submitted, and under load it lands after it, before the writer's loop
	// has read the message. So each invitations event after the forward is a cue to read the reader, until the
	// reader answers the invitation: the forward's own event follows its write, so the loop ends on it, and a reader
	// that stayed stale after that event, or no event at all, fails the test.
	seen := len(w.events.snapshot())
	if result := w.ok(w.submit(ingest)); result.Accepted == nil {
		t.Fatalf("CalendarIngest answered %+v", result)
	}
	var after *api.CalendarInvitationsResult
	for after == nil {
		changedAt := seen
		w.events.waitFor(t, "CalendarChanged{invitations} after the forward, with the reader's answer in it", func(api.EventEnvelope) bool {
			for i, event := range w.events.snapshot()[seen:] {
				if changed := event.Event.CalendarChanged; changed != nil && changed.AccountID == "acc_me" && changed.Scope == api.CalendarChangedScopeInvitations {
					changedAt = seen + i + 1
					return true
				}
			}
			return false
		})
		seen = changedAt
		if read := mustOK(t, calendarCall(t, reader, request)).CalendarInvitationsResult; len(read.Invitations) == 1 && read.Invitations[0].State == api.CalendarWireInvitationStateActionable {
			after = read
		}
	}
	if after.IngestPending != nil {
		t.Fatalf("reader after the forward: %+v", after)
	}

	// A repeat forward of a settled message is Accepted; the reader still has nothing pending.
	if result := w.ok(w.submit(ingest)); result.Accepted == nil {
		t.Fatalf("repeat CalendarIngest answered %+v", result)
	}
	if again := mustOK(t, calendarCall(t, reader, request)).CalendarInvitationsResult; len(again.Invitations) != 1 || again.IngestPending != nil {
		t.Fatalf("reader after a repeat: %+v", again)
	}
}

// Account deletion (the apps' PurgeAccountMail, then RemoveAccount without deleteSecrets) erases the account's whole
// calendar: every row of it in core-calendar.sqlite (connections, events, invitations, in both groups) and its CalDAV
// password (the host's secretDelete, after the commit). Another account's calendar stays; the purge answers as before.
func TestCalendarDirectAccountDeletionErasesTheCalendar(t *testing.T) {
	dav := caldavtest.New(t)
	calendarTestRoots = dav.Roots()
	t.Cleanup(func() { calendarTestRoots = nil })
	dav.Put("standup.ics", directSeeded)
	w, c, id := syncedDirectInvitation(t)
	w.vault.set("acc_other/imapPassword", "pw")
	w.vault.set("acc_other/smtpPassword", "pw")
	w.ok(w.call(fixtureRegistration("acc_other", imapFixture(t, c))))
	mine, other := connectDirect(w, dav, "acc_me"), connectDirect(w, dav, "acc_other")
	for _, account := range []string{"acc_me", "acc_other"} {
		if refreshed := w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["` + account + `"],` + directWindow + `}`)).CalendarRefreshResult; refreshed.Accounts[0].Problem != nil {
			t.Fatalf("refresh %s: %+v", account, refreshed.Accounts[0].Problem)
		}
	}
	if rows := calendarAccountRows(t, c, "acc_me"); rows["calendar_connections"] != 1 || rows["calendar_events"] == 0 || rows["calendar_invitations"] == 0 {
		t.Fatalf("acc_me before the deletion: %v", rows)
	}
	otherBefore := calendarAccountRows(t, c, "acc_other")

	purge := w.ok(w.submit(`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":"acc_me"}]}`)).JournalIntentResult
	if len(purge.Results) != 1 || purge.Results[0].PurgeAccountMailResult == nil || !slices.Contains(purge.Results[0].PurgeAccountMailResult.RemovedMessageIDs, id) {
		t.Fatalf("purge %+v", purge)
	}
	for table, n := range calendarAccountRows(t, c, "acc_me") {
		if n != 0 {
			t.Errorf("%s keeps %d rows of the deleted account", table, n)
		}
	}
	waitVault(t, w, "delete acc_me/calendarPassword/"+mine)
	w.ok(w.call(`{"kind":"RemoveAccount","accountID":"acc_me"}`))

	if after := calendarAccountRows(t, c, "acc_other"); fmt.Sprint(after) != fmt.Sprint(otherBefore) {
		t.Fatalf("another account's calendar changed: %v → %v", otherBefore, after)
	}
	if !strings.Contains(w.vault.value("acc_other/calendarPassword/"+other), "generations") {
		t.Fatal("another account's CalDAV password went")
	}
	if slices.Contains(w.vault.entries(), "delete acc_other/calendarPassword/"+other) || slices.Contains(w.vault.entries(), "delete acc_me/imapPassword") {
		t.Fatalf("the deletion deleted another secret: %v", w.vault.entries())
	}
	// A deletion recovery's repeat purge is a no-op for the calendar.
	w.ok(w.submit(`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":"acc_me"}]}`))
}

// A purge that meets a ResetStore's swap (the calendar handle detached) is kept and applied at the next attach.
func TestCalendarAccountErasureWaitsForTheNextAttach(t *testing.T) {
	w, c, id := syncedDirectInvitation(t)
	ctx := context.Background()
	f := c.calendarFile()
	f.mu.Lock()
	writer := f.writer
	f.writer, f.resetting = nil, true // ResetStore's swap: between Reset and finish
	f.mu.Unlock()
	w.ok(w.submit(`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":"acc_me"}]}`))
	d := c.directCalendar()
	d.mu.Lock()
	pending := d.accountErasures["acc_me"]
	d.mu.Unlock()
	if !pending {
		t.Fatal("the swap's erasure wasn't kept")
	}
	f.mu.Lock()
	f.writer, f.resetting = writer, false
	f.mu.Unlock()
	account, _ := device.AccountIdentity("acc_me")
	if counts, err := writer.MessageRows(ctx, account, id); err != nil || counts["calendar_invitations"] == 0 {
		t.Fatalf("erased before the attach: %v %v", counts, err)
	}
	if _, err := c.writerEngine(ctx); err != nil { // the next attach
		t.Fatal(err)
	}
	for table, n := range calendarAccountRows(t, c, "acc_me") {
		if n != 0 {
			t.Errorf("%s keeps %d rows after the attach", table, n)
		}
	}
	d.mu.Lock()
	left := len(d.accountErasures)
	d.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d account erasures left", left)
	}
}

// connectDirect configures a CalDAV connection for accountID and answers its ID.
func connectDirect(w *accountWorld, dav *caldavtest.Server, accountID string) string {
	w.t.Helper()
	result := w.ok(w.submit(fmt.Sprintf(`{"kind":"CalendarConfigure","accountID":%q,"command":{"kind":"caldav","operationID":"setup-%s","expectedGeneration":0,`+
		`"caldav":{"endpoint":%q,"username":%q,"password":%q,"approvedRedirectOrigins":[]}}}`, accountID, accountID, dav.Endpoint(), caldavtest.Username, caldavtest.Password))).CalendarConnectionResult
	if result == nil || result.State != api.CalendarWireStepStateConfirmed {
		w.t.Fatalf("configure %s: %+v", accountID, result)
	}
	return result.Connection.ID
}

func calendarAccountRows(t *testing.T, c *core, accountID string) map[string]int {
	t.Helper()
	ctx := context.Background()
	db, release, err := c.calendarStore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	account, _ := device.AccountIdentity(accountID)
	rows, err := db.AccountRows(ctx, account)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// waitVault waits for the host vault to log entry (a secretGet/Put/Delete the core asked).
func waitVault(t *testing.T, w *accountWorld, entry string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(w.vault.entries(), entry) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q in the vault's log %v", entry, w.vault.entries())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A Node-backed account's deletion: PurgeAccountMail erases its calendar rows too, but its operations still pending on
// the Node move to the account that stays on that Node (NodeIntentHeir, at purge time: the purge has already dropped
// the account's mail source, so the heir is found by the ledger's recorded Node). CalendarIngest of a Node-backed
// account is a no-op Accepted.
func TestCalendarNodeAccountDeletionHandsItsOperationsOver(t *testing.T) {
	w := newCalendarNodeWorld(t)
	const sibling = "22222222-2222-4222-8222-222222222222"
	seed := fmt.Sprintf(`INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
 VALUES ('%s', 'node_backed', 'node', '%s', '%s', 'google:2', 1, 0);`, sibling, nodetest.VectorNode, strings.Repeat("B", 43))
	c := lookup(w.handle)
	if err := c.sync.store.ExecScript(context.Background(), seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if result := mustOK(t, w.submitJSON(`{"kind":"CalendarIngest","accountID":"`+laneAccount+`","messageIDs":["message-1"]}`)); result.Accepted == nil {
		t.Fatalf("Node CalendarIngest %+v", result)
	}
	w.script(200, []byte(`{"kind":"node-calendar.command-result.v1","receipt":{"calendar":"pending","code":"","delivery":"not_needed","eventID":"event-9","operationID":"op-create-1","owner":"google","revision":""}}`))
	mustOK(t, w.submitJSON(`{"kind":"CalendarCommand","accountID":"`+laneAccount+`","command":`+calendarNodeCreate+`}`))

	mustOK(t, w.submitJSON(`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":"`+laneAccount+`"}]}`))
	for table, n := range calendarAccountRows(t, c, laneAccount) {
		if n != 0 {
			t.Errorf("%s keeps %d rows of the deleted account", table, n)
		}
	}
	mustOK(t, w.call(`{"kind":"RemoveAccount","accountID":"`+laneAccount+`"}`))
	receipts := mustOK(t, w.call(`{"kind":"CalendarReceipts","accountID":"`+sibling+`","operationIDs":["op-create-1"]}`)).CalendarReceiptsResult
	if len(receipts.Receipts) != 1 || receipts.Receipts[0].OperationID != "op-create-1" || len(receipts.UnknownOperationIDs) != 0 {
		t.Fatalf("through the account that stays: %+v", receipts)
	}
}

// P7-u3 review: the purge commits in core-mail.sqlite and the calendar erases in core-calendar.sqlite. A purge whose
// calendar erase can't run (here a ResetStore's swap) and a process exit before the next attach used to lose the
// erasure (it was kept only in memory): the deleted account's invitations, leaves and markers stayed for good. The
// purge now records the obligation in its own transaction; the next writer start erases and forgets it.
func TestCalendarDeletedAccountIsErasedAfterACoreRestart(t *testing.T) {
	w, c, _ := syncedDirectInvitation(t)
	dir := c.config.DataDir
	f := c.calendarFile()
	f.mu.Lock()
	writer := f.writer
	f.writer, f.resetting = nil, true
	f.mu.Unlock()
	w.ok(w.submit(`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":"acc_me"}]}`))
	w.ok(w.call(`{"kind":"RemoveAccount","accountID":"acc_me"}`))
	if pending := pendingCalendarErasures(t, c); len(pending) != 1 || pending[0].AccountID != "acc_me" || pending[0].Live {
		t.Fatalf("the purge recorded %+v", pending)
	}
	// The process exits while the calendar can't erase (the handle moved aside above is closed by hand).
	Close(w.handle)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"dataDir": dir}, events.host())
	reopened := lookup(handle)
	deadline := time.Now().Add(10 * time.Second)
	for {
		left := 0
		for _, n := range calendarAccountRows(t, reopened, "acc_me") {
			left += n
		}
		if left == 0 && len(pendingCalendarErasures(t, reopened)) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the restart: rows %v, records %+v", calendarAccountRows(t, reopened, "acc_me"), pendingCalendarErasures(t, reopened))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The deletion-only rule holds across restarts: an account that only stops being registered (RemoveAccount without
// deleteSecrets, as a Node↔Direct switch's re-registration does) keeps its calendar, and leaves no erase record.
func TestCalendarUnregisteredAccountKeepsItsCalendarAcrossARestart(t *testing.T) {
	w, c, _ := syncedDirectInvitation(t)
	dir := c.config.DataDir
	before := calendarAccountRows(t, c, "acc_me")
	if before["calendar_invitations"] == 0 {
		t.Fatalf("no invitation to keep: %v", before)
	}
	w.ok(w.call(`{"kind":"RemoveAccount","accountID":"acc_me"}`))
	if pending := pendingCalendarErasures(t, c); len(pending) != 0 {
		t.Fatalf("an unregistration recorded %+v", pending)
	}
	Close(w.handle)
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"dataDir": dir}, events.host())
	reopened := lookup(handle)
	time.Sleep(200 * time.Millisecond) // the start's sweep runs in the background
	if after := calendarAccountRows(t, reopened, "acc_me"); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("the calendar changed: %v → %v", before, after)
	}
}

// A successful erase forgets the purge's record at once.
func TestCalendarDeletionForgetsItsEraseRecord(t *testing.T) {
	w, c, _ := syncedDirectInvitation(t)
	w.ok(w.submit(`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":"acc_me"}]}`))
	if pending := pendingCalendarErasures(t, c); len(pending) != 0 {
		t.Fatalf("kept %+v after the erase committed", pending)
	}
}

func pendingCalendarErasures(t *testing.T, c *core) []sqlite.PendingCalendarErasure {
	t.Helper()
	defer c.useStore()()
	db, err := c.nodeStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	pending, err := db.PendingCalendarErasures(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return pending
}
