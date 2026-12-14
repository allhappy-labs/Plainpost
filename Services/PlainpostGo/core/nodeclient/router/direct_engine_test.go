package router_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// A pure Direct account's change through the production Direct route (EngineDirect over the device engine) against
// the IMAP fixture (client-runtime slice A2): journaled and shown before the provider call, acting on the copy it
// took out, settled with the server's COPYUID in the store's one write, no device journal row of its own, and undone
// by its inverse. router-v1's direct cases pin the router's side over a scripted route.

const engineAccount = "acc_engine"

type engineSecrets struct {
	mu     sync.Mutex
	values map[host.SecretRef][]byte
	// locked answers every Get with the host's error, as a locked vault does.
	locked bool
}

func (m *engineSecrets) Put(_ context.Context, ref host.SecretRef, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[ref] = append([]byte(nil), value...)
	return nil
}

func (m *engineSecrets) Get(_ context.Context, ref host.SecretRef) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locked {
		return nil, errors.New("locked")
	}
	value, ok := m.values[ref]
	if !ok {
		return nil, host.ErrSecretNotFound
	}
	return append([]byte(nil), value...), nil
}

func (m *engineSecrets) Delete(_ context.Context, ref host.SecretRef) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, ref)
	return nil
}

type engineWorld struct {
	t       *testing.T
	ctx     context.Context
	server  *providertest.Server
	db      *sqlite.DB
	engine  *device.Engine
	router  *router.Router
	secrets *engineSecrets
}

func newEngineWorld(t *testing.T, raw []byte) *engineWorld {
	t.Helper()
	return newEngineWorldWith(t, raw, providertest.Options{})
}

func newEngineWorldWith(t *testing.T, raw []byte, options providertest.Options) *engineWorld {
	t.Helper()
	ctx := context.Background()
	boxes := providertest.DefaultMailboxes(false)
	boxes[0].Messages = []providertest.Message{{Raw: raw}}
	options.Mailboxes, options.Condstore, options.Password = boxes, true, "fixture-pass"
	server := providertest.Start(t, options)
	imap, smtp := server.Endpoints()
	db, err := sqlite.Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	secrets := &engineSecrets{values: map[host.SecretRef][]byte{}}
	imapRef, _ := host.NewDeviceSecretRef(engineAccount, host.SecretKindIMAPPassword)
	smtpRef, _ := host.NewDeviceSecretRef(engineAccount, host.SecretKindSMTPPassword)
	_ = secrets.Put(ctx, imapRef, []byte("fixture-pass"))
	_ = secrets.Put(ctx, smtpRef, []byte("fixture-pass"))
	registry := accounts.New(accounts.Deps{Secrets: secrets})
	if err := registry.Register(accounts.Account{ID: engineAccount, Email: "me@example.test", Username: "me@example.test",
		IMAP: accounts.Endpoint{Host: imap.Host, Port: imap.Port, Security: accounts.IMAPSecuritySSL},
		SMTP: accounts.Endpoint{Host: smtp.Host, Port: smtp.Port, Security: accounts.IMAPSecuritySTARTTLS},
		Auth: accounts.AuthPassword, IMAPPassword: imapRef, SMTPPassword: smtpRef}); err != nil {
		t.Fatal(err)
	}
	engine := device.New(device.Config{Store: db, Accounts: registry})
	t.Cleanup(engine.Close)
	w := &engineWorld{t: t, ctx: ctx, server: server, db: db, engine: engine, secrets: secrets}
	w.sync()
	w.router = router.New(router.Config{Store: db, Direct: router.EngineDirect{Engine: engine, Store: db},
		Clock: nodetest.NewClock(time.Now()), OpenedAt: time.Now()})
	return w
}

func (w *engineWorld) sync() {
	w.t.Helper()
	if err := w.engine.SyncNow(w.ctx, device.Request{AccountID: engineAccount}); err != nil {
		w.t.Fatalf("SyncNow: %v", err)
	}
}

func (w *engineWorld) count(query string, args ...any) int64 {
	w.t.Helper()
	rows, err := w.db.DumpRows(w.ctx, query, args...)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, value := range rows[0] {
		return value.(int64)
	}
	return -1
}

func (w *engineWorld) serverHas(mailbox, messageID string) int {
	n := 0
	for _, m := range w.server.Messages(mailbox) {
		if bytes.Contains(m.Raw, []byte("Message-ID: "+messageID)) {
			n++
		}
	}
	return n
}

func engineMessage(messageID string) []byte {
	return []byte("Message-ID: " + messageID + "\r\nFrom: a@example.test\r\nTo: me@example.test\r\nSubject: Archive me\r\n" +
		"Date: Mon, 2 Nov 2026 10:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nx\r\n")
}

func TestDirectAccountArchiveGoesStoreFirstThroughTheDeviceEngine(t *testing.T) {
	w := newEngineWorld(t, engineMessage("<e1@example.test>"))
	id := identity.CanonicalMessageID(engineAccount, "<e1@example.test>")
	agent := `{"origin":"agent","surface":"agent_chat","runID":"run-1"}`
	dispatch, err := w.router.PerformIntentWith(w.ctx, sqlite.MailIntentArchive, id, nil, router.IntentOptions{Undo: true, Actor: &agent})
	if err != nil {
		t.Fatal(err)
	}
	if dispatch.Outcome != router.OutcomeConfirmed || dispatch.UndoEntryID == "" {
		t.Fatalf("dispatch %+v", dispatch)
	}
	if w.serverHas("INBOX", "<e1@example.test>") != 0 || w.serverHas("Archive", "<e1@example.test>") != 1 {
		t.Fatal("the server didn't archive it")
	}
	// The server's COPYUID replaced the local placeholder in the settle's write; the INBOX copy is held.
	archived := w.server.Messages("Archive")
	if n := w.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'Archive' AND uid_validity = ? AND uid = ?`,
		id, int64(w.server.UIDValidity("Archive")), int64(archived[0].UID)); n != 1 {
		t.Fatal("the Archive copy isn't the server's")
	}
	if n := w.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND (mailbox_path = 'INBOX' OR uid_validity = 0)`, id); n != 0 {
		t.Fatal("an INBOX copy or a placeholder is left")
	}
	if n := w.count(`SELECT count(*) FROM mail_queued_changes`); n != 0 {
		t.Fatal("the queued presentation outlived the settle")
	}
	if n := w.count(`SELECT count(*) FROM mail_confirmed_changes WHERE message_id = ? AND removed_keys IS NOT NULL`, id); n != 1 {
		t.Fatal("no hold against a stale INBOX read")
	}
	// The router's journal is the durable record: the device engine journaled no action row of its own.
	if n := w.count(`SELECT count(*) FROM core_mutations WHERE kind = 'action'`); n != 0 {
		t.Fatalf("device journal rows = %d", n)
	}
	// Undo after it left journals the inverse, which goes the same way, as whoever pressed Undo (agent-actions 3.1):
	// a person undoing Ask Mail's archive, not Ask Mail.
	person := `{"origin":"human","surface":"ui"}`
	steps, err := w.router.Undo(w.ctx, dispatch.UndoEntryID, &person)
	if err != nil || len(steps) != 1 || steps[0].Inverse == "" {
		t.Fatalf("undo %+v %v", steps, err)
	}
	inverse, err := w.db.MailIntent(w.ctx, steps[0].Inverse)
	if err != nil || inverse == nil || inverse.State != sqlite.MailIntentConfirmed {
		t.Fatalf("inverse %+v %v", inverse, err)
	}
	if inverse.Actor == nil || *inverse.Actor != person {
		t.Fatalf("the inverse ran as %v, not the person who pressed Undo", inverse.Actor)
	}
	if w.serverHas("INBOX", "<e1@example.test>") != 1 || w.serverHas("Archive", "<e1@example.test>") != 0 {
		t.Fatal("the inverse didn't move it back on the server")
	}
	w.sync()
	if n := w.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX' AND uid_validity > 0`, id); n != 1 {
		t.Fatal("the message isn't back in INBOX after a sync")
	}
}

// An undo entry is one actor's: another actor's change under the same entry ID is refused, and journals nothing
// (core/actions binds each idempotency key to one action; this is the store's own guard).
func TestAnUndoEntryTakesNoOtherActorsChange(t *testing.T) {
	w := newEngineWorld(t, engineMessage("<e3@example.test>"))
	id := identity.CanonicalMessageID(engineAccount, "<e3@example.test>")
	person, agent := `{"origin":"human","surface":"ui"}`, `{"origin":"agent","surface":"agent_chat","runID":"run-1"}`
	const entry = "7d1e2f3a-4b5c-4d6e-8f70-81a2b3c4d5e6"
	first, err := w.router.PerformIntentWith(w.ctx, sqlite.MailIntentFlag, id, nil, router.IntentOptions{Undo: true, UndoEntryID: entry,
		UndoWindow: 4 * time.Second, Actor: &person})
	if err != nil || first.UndoEntryID != entry {
		t.Fatalf("first %+v %v", first, err)
	}
	if _, err := w.router.PerformIntentWith(w.ctx, sqlite.MailIntentMarkRead, id, nil, router.IntentOptions{Undo: true, UndoEntryID: entry,
		UndoWindow: 4 * time.Second, Actor: &agent}); err == nil {
		t.Fatal("another actor's change joined the entry")
	}
	stack, err := w.router.UndoStack(w.ctx, "")
	if err != nil || len(stack) != 1 || len(stack[0].Operations) != 1 {
		t.Fatalf("stack %+v %v", stack, err)
	}
}

func TestDirectAccountChangeInItsWindowNeverReachesTheServerWhenCancelled(t *testing.T) {
	w := newEngineWorld(t, engineMessage("<e2@example.test>"))
	id := identity.CanonicalMessageID(engineAccount, "<e2@example.test>")
	dispatch, err := w.router.PerformIntentWith(w.ctx, sqlite.MailIntentArchive, id, nil, router.IntentOptions{UndoWindow: 4 * time.Second})
	if err != nil || dispatch.State != sqlite.MailIntentPending {
		t.Fatalf("dispatch %+v %v", dispatch, err)
	}
	if n := w.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX'`, id); n != 0 {
		t.Fatal("not shown")
	}
	w.router.DispatchPending(w.ctx, engineAccount)
	if w.serverHas("INBOX", "<e2@example.test>") != 1 {
		t.Fatal("it left inside its undo window")
	}
	if _, err := w.router.CancelIntent(w.ctx, dispatch.OperationID); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX' AND uid_validity > 0`, id); n != 1 {
		t.Fatal("the cancel didn't put the INBOX copy back")
	}
	w.sync()
	if w.serverHas("Archive", "<e2@example.test>") != 0 {
		t.Fatal("a cancelled change reached the server")
	}
}

func TestDirectAccountVerificationReadFindsTheMessage(t *testing.T) {
	w := newEngineWorld(t, engineMessage("<e3@example.test>"))
	id := identity.CanonicalMessageID(engineAccount, "<e3@example.test>")
	source := sqlite.StableMessageKey{AccountID: engineAccount, MailboxPath: "INBOX", UIDValidity: int64(w.server.UIDValidity("INBOX")), UID: 1}
	change := router.DirectChange{Account: engineAccount, Kind: sqlite.MailIntentArchive, MessageID: id, At: source}
	placement, err := router.EngineDirect{Engine: w.engine, Store: w.db}.Locate(w.ctx, change)
	if err != nil || placement.Where != router.PlacementSource || placement.At == nil || placement.At.UID != 1 {
		t.Fatalf("placement %+v %v", placement, err)
	}
}

// Config.Ended (client-runtime A4, core-api-v1's MailIntentEnded): a pass that sends a change once its undo window is
// over reports what the change's request would have answered; the request itself, and a pass inside the window,
// report nothing.
func TestDirectAccountPassReportsTheChangeItEnded(t *testing.T) {
	w := newEngineWorld(t, engineMessage("<e4@example.test>"))
	id := identity.CanonicalMessageID(engineAccount, "<e4@example.test>")
	clock := nodetest.NewClock(time.Now())
	var mu sync.Mutex
	var ended []router.Dispatch
	r := router.New(router.Config{Store: w.db, Direct: router.EngineDirect{Engine: w.engine, Store: w.db}, Clock: clock, OpenedAt: clock.Now(),
		Ended: func(account string, d router.Dispatch) {
			mu.Lock()
			defer mu.Unlock()
			if account != engineAccount {
				t.Errorf("ended for %q", account)
			}
			ended = append(ended, d)
		}})
	reported := func() []router.Dispatch {
		mu.Lock()
		defer mu.Unlock()
		return append([]router.Dispatch(nil), ended...)
	}
	dispatch, err := r.PerformIntentWith(w.ctx, sqlite.MailIntentArchive, id, nil, router.IntentOptions{UndoWindow: 4 * time.Second})
	if err != nil || dispatch.State != sqlite.MailIntentPending {
		t.Fatalf("dispatch %+v %v", dispatch, err)
	}
	r.DispatchPending(w.ctx, engineAccount)
	if got := reported(); len(got) != 0 {
		t.Fatalf("a pass inside the window reported %+v", got)
	}
	clock.Advance(4 * time.Second)
	r.DispatchPending(w.ctx, engineAccount)
	got := reported()
	if len(got) != 1 || got[0].OperationID != dispatch.OperationID || got[0].Outcome != router.OutcomeConfirmed ||
		got[0].State != sqlite.MailIntentConfirmed {
		t.Fatalf("reported %+v", got)
	}
	if w.serverHas("Archive", "<e4@example.test>") != 1 {
		t.Fatal("the pass didn't archive it on the server")
	}
	// A change its own request ends is answered there, not reported.
	if _, err := r.PerformIntentWith(w.ctx, sqlite.MailIntentFlag, id, nil, router.IntentOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := reported(); len(got) != 1 {
		t.Fatalf("the request's own change was reported: %+v", got)
	}
}

// DS-2: a move to a folder the cached list still has but the server no longer does fails at once and puts the
// message back. It used to stay dispatching for good with the message gone from the Inbox: the missing folder was
// not recognised, and the read-back failed on it on every pass.
func TestDirectMoveToAFolderTheServerNoLongerHasFailsAndPutsTheMessageBack(t *testing.T) {
	w := newEngineWorld(t, engineMessage("<e9@example.test>"))
	id := identity.CanonicalMessageID(engineAccount, "<e9@example.test>")
	if err := w.db.ExecForTest(w.ctx, `INSERT INTO mailboxes (id, account_id, name, path, special_use)
		VALUES ('mb-projects', ?, 'Projects', 'Projects', NULL)`, engineAccount); err != nil {
		t.Fatal(err)
	}
	folder := "Projects"
	dispatch, err := w.router.PerformIntentWith(w.ctx, sqlite.MailIntentMove, id, &folder, router.IntentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 3 && dispatch.State != sqlite.MailIntentFailed; pass++ {
		w.sync()
		w.router.DispatchPending(w.ctx, engineAccount)
		current, err := w.db.MailIntent(w.ctx, dispatch.OperationID)
		if err != nil || current == nil {
			t.Fatalf("intent: %v", err)
		}
		dispatch.State = current.State
	}
	if dispatch.State != sqlite.MailIntentFailed {
		t.Fatalf("the move ended %q, want failed", dispatch.State)
	}
	if n := w.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX' AND uid_validity > 0`, id); n != 1 {
		t.Fatal("the message was not put back in the Inbox")
	}
	if w.serverHas("INBOX", "<e9@example.test>") != 1 {
		t.Fatal("the server's Inbox lost the message")
	}
}

// lostDirect is a Direct route whose connection is lost on every command and every read-back.
type lostDirect struct{ router.EngineDirect }

func (lostDirect) PerformAt(context.Context, router.DirectChange) (router.DirectEffect, error) {
	return router.DirectEffect{}, errors.New("connection lost after the command may have run")
}

func (lostDirect) Locate(context.Context, router.DirectChange) (router.Placement, error) {
	return router.Placement{}, errors.New("connection lost")
}

// DS-2: a change whose read-back keeps failing is not resent blind, and not left dispatching for good either: it
// gives up DirectGiveUp after it was made and puts the message back.
func TestAReadBackThatKeepsFailingGivesUpAndPutsTheMessageBack(t *testing.T) {
	w := newEngineWorld(t, engineMessage("<e10@example.test>"))
	id := identity.CanonicalMessageID(engineAccount, "<e10@example.test>")
	clock := nodetest.NewClock(time.Now())
	r := router.New(router.Config{Store: w.db, Direct: lostDirect{router.EngineDirect{Engine: w.engine, Store: w.db}}, Clock: clock, OpenedAt: clock.Now()})
	dispatch, err := r.PerformIntentWith(w.ctx, sqlite.MailIntentArchive, id, nil, router.IntentOptions{})
	if err != nil || dispatch.State != sqlite.MailIntentDispatching {
		t.Fatalf("dispatch %+v %v", dispatch, err)
	}
	state := func() sqlite.MailIntentState {
		t.Helper()
		current, err := w.db.MailIntent(w.ctx, dispatch.OperationID)
		if err != nil || current == nil {
			t.Fatalf("intent: %v", err)
		}
		return current.State
	}
	clock.Advance(router.DirectGiveUp - time.Minute)
	r.DispatchPending(w.ctx, engineAccount)
	if got := state(); got != sqlite.MailIntentDispatching {
		t.Fatalf("before the give-up the change is %q", got)
	}
	if n := w.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX' AND uid_validity > 0`, id); n != 0 {
		t.Fatal("the change was withdrawn before the give-up")
	}
	clock.Advance(2 * time.Minute)
	r.DispatchPending(w.ctx, engineAccount)
	if got := state(); got != sqlite.MailIntentFailed {
		t.Fatalf("after the give-up the change is %q, want failed", got)
	}
	if n := w.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX' AND uid_validity > 0`, id); n != 1 {
		t.Fatal("the give-up did not put the Inbox copy back")
	}
}

// A change that meets a locked vault waits for it instead of failing: the core resumes held changes as it opens, before
// the host has unlocked the vault, and a Mac's deletes and reads failed for good at that launch (credential
// unavailable: locked), nothing having reached the server.
func TestADirectChangeThatMeetsALockedVaultWaitsForItInsteadOfFailing(t *testing.T) {
	w := newEngineWorld(t, engineMessage("<locked@example.test>"))
	id := identity.CanonicalMessageID(engineAccount, "<locked@example.test>")
	w.secrets.mu.Lock()
	w.secrets.locked = true
	w.secrets.mu.Unlock()
	dispatch, err := w.router.PerformIntentWith(w.ctx, sqlite.MailIntentDelete, id, nil, router.IntentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if dispatch.State != sqlite.MailIntentPending {
		t.Fatalf("dispatch %+v, want pending", dispatch)
	}
	if w.serverHas("INBOX", "<locked@example.test>") != 1 {
		t.Fatal("the server changed while the vault was locked")
	}
	w.secrets.mu.Lock()
	w.secrets.locked = false
	w.secrets.mu.Unlock()
	w.router.DispatchPending(w.ctx, engineAccount)
	if n := w.count(`SELECT count(*) FROM mail_intent_journal WHERE operation_id = ? AND state = 'confirmed'`, dispatch.OperationID); n != 1 {
		t.Fatal("the delete didn't leave once the vault opened")
	}
	if w.serverHas("INBOX", "<locked@example.test>") != 0 {
		t.Fatal("the server still has it in INBOX")
	}
}

// A change to a message whose only copy is a placeholder (archived on a server that named no copy, into a folder this
// device doesn't sync) finds the copy by its Message-ID and goes, instead of waiting for a sync that never names it
// (#151): a star, a move or a delete on such a message waited for good.
func TestAChangeToAMessageWhoseOnlyCopyIsAPlaceholderFindsItOnTheServer(t *testing.T) {
	w := newEngineWorldWith(t, engineMessage("<ph@example.test>"), providertest.Options{NoCopyUID: true})
	id := identity.CanonicalMessageID(engineAccount, "<ph@example.test>")
	archived, err := w.router.PerformIntentWith(w.ctx, sqlite.MailIntentArchive, id, nil, router.IntentOptions{})
	if err != nil || archived.Outcome != router.OutcomeConfirmed {
		t.Fatalf("archive %+v %v", archived, err)
	}
	if n := w.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND uid_validity > 0 AND uid > 0`, id); n != 0 {
		t.Fatalf("server-keyed copies after the archive = %d, want only the placeholder", n)
	}
	flagged, err := w.router.PerformIntentWith(w.ctx, sqlite.MailIntentFlag, id, nil, router.IntentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if flagged.Outcome != router.OutcomeConfirmed {
		t.Fatalf("flag %+v, want confirmed", flagged)
	}
	for _, m := range w.server.Messages("Archive") {
		if !slices.Contains(m.Flags, `\Flagged`) {
			t.Fatalf("Archive copy flags %v", m.Flags)
		}
	}
	if n := w.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'Archive' AND uid_validity > 0 AND uid > 0`, id); n != 1 {
		t.Fatal("the copy found doesn't replace the placeholder")
	}
}
