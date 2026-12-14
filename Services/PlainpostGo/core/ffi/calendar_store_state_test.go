package ffi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// R7: a calendar carry-over that waits, then is given up on, is a diagnosable state on a Direct account's
// CalendarAccess (store), never a failed call; nothing is said when the file is fine.
func TestCalendarAccessCarriesTheCarryOverState(t *testing.T) {
	w := newDirectWorld(t)
	access := func() *api.CalendarAccessResult {
		t.Helper()
		return w.ok(w.call(`{"kind":"CalendarAccess","accountID":"acc_me"}`)).CalendarAccessResult
	}
	if got := access(); got.Store != nil {
		t.Fatalf("a healthy file says %+v", got.Store)
	}
	// An aside file nobody can copy (not a database): every writer open tries it, three times at most.
	dir := lookup(w.handle).config.DataDir
	aside := filepath.Join(dir, store.CalendarFileName+".reset-1")
	if err := os.WriteFile(aside, []byte(strings.Repeat("not a database ", 512)), 0o600); err != nil {
		t.Fatal(err)
	}
	w.ok(w.submit(`{"kind":"ResetStore","force":true}`))
	w.ok(w.submit(`{"kind":"CarryOverHeld"}`))
	got := access()
	if got.State == "" || got.Store == nil || !got.Store.CarryOverPending || got.Store.CarryOverFailedFile != nil {
		t.Fatalf("pending: %+v %+v", got, got.Store)
	}
	for range 2 {
		w.ok(w.submit(`{"kind":"ResetStore","force":true}`))
		w.ok(w.submit(`{"kind":"CarryOverHeld"}`))
	}
	got = access()
	if got.Store == nil || got.Store.CarryOverPending || got.Store.CarryOverFailedFile == nil ||
		!strings.HasPrefix(*got.Store.CarryOverFailedFile, store.CalendarFileName+".failed-") || strings.Contains(*got.Store.CarryOverFailedFile, "/") {
		t.Fatalf("given up: %+v", got.Store)
	}
}

// R7 round 3: the file is the device's, so an account on another route (here one with no Direct source: the Node
// route, whose engine this core can't reach) carries its state too, a device whose last Direct account went still
// hears it; and the writer announces calendarChanged{access} for every account when the state changes (a ResetStore's
// reattach runs the carry-over), never when it doesn't.
func TestCalendarStoreStateIsTheDevicesAndIsAnnounced(t *testing.T) {
	w := newDirectWorld(t)
	accessAnnounced := func() int {
		n := 0
		for _, e := range w.events.snapshot() {
			if c := e.Event.CalendarChanged; c != nil && c.AccountID == "acc_me" && c.Scope == api.CalendarChangedScopeAccess {
				n++
			}
		}
		return n
	}
	other := func() *api.CalendarAccessResult {
		t.Helper()
		// Node-backed (a ResetStore starts the mail store afresh: seeded again each time).
		seed := fmt.Sprintf(`INSERT OR REPLACE INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
 VALUES ('acc_elsewhere', 'node_backed', 'node', '%s', '%s', 'google:1', 1, 0);`, nodetest.VectorNode, strings.Repeat("A", 43))
		if err := lookup(w.handle).sync.store.ExecScript(context.Background(), seed); err != nil {
			t.Fatalf("seed: %v", err)
		}
		got := w.ok(w.call(`{"kind":"CalendarAccess","accountID":"acc_elsewhere"}`)).CalendarAccessResult
		if got.Route != api.CalendarRouteNode {
			t.Fatalf("not the Node route: %+v", got)
		}
		return got
	}
	if got := other(); got.Store != nil {
		t.Fatalf("a healthy file, another route: %+v %+v", got, got.Store)
	}
	// Nothing changed: a reset with nothing aside says nothing.
	before := accessAnnounced()
	w.ok(w.submit(`{"kind":"ResetStore","force":true}`))
	w.ok(w.submit(`{"kind":"CarryOverHeld"}`))
	time.Sleep(2 * calendarChangeInterval)
	if n := accessAnnounced(); n != before {
		t.Fatalf("an unchanged state announced %d times", n-before)
	}

	dir := lookup(w.handle).config.DataDir
	aside := filepath.Join(dir, store.CalendarFileName+".reset-1")
	if err := os.WriteFile(aside, []byte(strings.Repeat("not a database ", 512)), 0o600); err != nil {
		t.Fatal(err)
	}
	w.ok(w.submit(`{"kind":"ResetStore","force":true}`))
	w.ok(w.submit(`{"kind":"CarryOverHeld"}`))
	w.events.waitFor(t, "calendarChanged{access} as the carry-over waits", func(api.EventEnvelope) bool { return accessAnnounced() > before })
	if got := other(); got.Store == nil || !got.Store.CarryOverPending {
		t.Fatalf("pending, another route: %+v", got.Store)
	}
	pending := accessAnnounced()
	for range 2 {
		w.ok(w.submit(`{"kind":"ResetStore","force":true}`))
		w.ok(w.submit(`{"kind":"CarryOverHeld"}`))
	}
	w.events.waitFor(t, "calendarChanged{access} as it is given up on", func(api.EventEnvelope) bool { return accessAnnounced() > pending })
	if got := other(); got.Store == nil || got.Store.CarryOverPending || got.Store.CarryOverFailedFile == nil {
		t.Fatalf("given up, another route: %+v", got.Store)
	}
}

// The erasure paths announce too, to every account: with a kept file nobody can read, a deleted account's erasure
// is recorded against it (unerasedAccounts), at once on the purge (directCalendarEraseAccount) or later by the start's
// sweep (sweepCalendarErasures) when the purge's erase couldn't run.
func TestCalendarStoreStateErasuresAreAnnouncedToEveryAccount(t *testing.T) {
	w := newDirectWorld(t)
	c := lookup(w.handle)
	w.ok(w.call(`{"kind":"RegisterAccount","accountID":"acc_two","email":"two@example.com","username":"two@example.com",` +
		`"servers":{"imap":{"host":"127.0.0.1","port":993,"security":"ssl"},"smtp":{"host":"127.0.0.1","port":465,"security":"implicitTLS"}},` +
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_two","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_two","kind":"smtpPassword"}}}`))
	announced := func(account string) int {
		n := 0
		for _, e := range w.events.snapshot() {
			if ch := e.Event.CalendarChanged; ch != nil && ch.AccountID == account && ch.Scope == api.CalendarChangedScopeAccess {
				n++
			}
		}
		return n
	}
	unerased := func() int64 {
		t.Helper()
		got := w.ok(w.call(`{"kind":"CalendarAccess","accountID":"acc_me"}`)).CalendarAccessResult
		if got.Store == nil || got.Store.UnerasedAccounts == nil {
			return 0
		}
		return *got.Store.UnerasedAccounts
	}
	// A kept file nobody can read: three failed carry-overs of an aside file that isn't a database.
	aside := filepath.Join(c.config.DataDir, store.CalendarFileName+".reset-1")
	if err := os.WriteFile(aside, []byte(strings.Repeat("not a database ", 512)), 0o600); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; ; attempt++ {
		w.ok(w.submit(`{"kind":"ResetStore","force":true}`))
		w.ok(w.submit(`{"kind":"CarryOverHeld"}`))
		got := w.ok(w.call(`{"kind":"CalendarAccess","accountID":"acc_me"}`)).CalendarAccessResult
		if got.Store != nil && got.Store.CarryOverFailedFile != nil {
			break
		}
		if attempt == 5 {
			t.Fatalf("no kept file: %+v", got.Store)
		}
	}
	time.Sleep(2 * calendarChangeInterval)

	// The purge's own erase (directCalendarEraseAccount).
	me, two := announced("acc_me"), announced("acc_two")
	w.ok(w.submit(`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":"acc_two"}]}`))
	if n := unerased(); n != 1 {
		t.Fatalf("unerasedAccounts after the purge = %d", n)
	}
	w.events.waitFor(t, "calendarChanged{access} for both accounts after the purge", func(api.EventEnvelope) bool {
		return announced("acc_me") > me && announced("acc_two") > two
	})
	time.Sleep(2 * calendarChangeInterval)

	// A purge whose erase couldn't run (the file swapping), done by the sweep later.
	f := c.calendarFile()
	f.mu.Lock()
	writer := f.writer
	f.writer, f.resetting = nil, true
	f.mu.Unlock()
	w.ok(w.submit(`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":"acc_me"}]}`))
	d := c.directCalendar()
	d.mu.Lock()
	d.accountErasures = nil // as after a process exit: only the purge's durable record is left
	d.mu.Unlock()
	f.mu.Lock()
	f.writer, f.resetting = writer, false
	f.mu.Unlock()
	if n := unerased(); n != 1 {
		t.Fatalf("the purge's erase ran: unerasedAccounts = %d", n)
	}
	time.Sleep(2 * calendarChangeInterval)
	me, two = announced("acc_me"), announced("acc_two")
	c.sweepCalendarErasures(c.ctx)
	if n := unerased(); n != 2 {
		t.Fatalf("unerasedAccounts after the sweep = %d", n)
	}
	w.events.waitFor(t, "calendarChanged{access} for both accounts after the sweep", func(api.EventEnvelope) bool {
		return announced("acc_me") > me && announced("acc_two") > two
	})
}
