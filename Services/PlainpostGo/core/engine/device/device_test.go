package device

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

const (
	testAccount  = "acc_test"
	testEmail    = "me@example.test"
	testPassword = "fixture-pass"
)

type memorySecrets struct {
	mu     sync.Mutex
	values map[host.SecretRef][]byte
}

func (m *memorySecrets) Put(_ context.Context, ref host.SecretRef, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[ref] = append([]byte(nil), value...)
	return nil
}

func (m *memorySecrets) Get(_ context.Context, ref host.SecretRef) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[ref]
	if !ok {
		return nil, host.ErrSecretNotFound
	}
	return append([]byte(nil), value...), nil
}

func (m *memorySecrets) Delete(_ context.Context, ref host.SecretRef) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, ref)
	return nil
}

type recorder struct {
	mu       sync.Mutex
	newMail  [][]string
	suppress [][]string
	changed  int
	states   []SyncState
}

func (r *recorder) events() Events {
	return Events{
		SyncState: func(s SyncState) { r.mu.Lock(); r.states = append(r.states, s); r.mu.Unlock() },
		MailboxChanged: func(string, string, int64) {
			r.mu.Lock()
			r.changed++
			r.mu.Unlock()
		},
		NewMail: func(_ string, ids, suppressed []string) {
			r.mu.Lock()
			r.newMail = append(r.newMail, ids)
			r.suppress = append(r.suppress, suppressed)
			r.mu.Unlock()
		},
	}
}

type fixture struct {
	t        *testing.T
	server   *providertest.Server
	store    *sqlite.DB
	accounts *accounts.Engine
	engine   *Engine
	events   *recorder
	vault    *memorySecrets
}

func (f *fixture) secrets() *memorySecrets { return f.vault }

func newFixture(t *testing.T, mailboxes []providertest.Mailbox) *fixture {
	t.Helper()
	return newFixtureWith(t, providertest.Options{Mailboxes: mailboxes, Condstore: true}, nil)
}

// newFixtureWith starts a fixture server with options (its password is testPassword) and registers the test
// account against it; account, when set, adjusts the account before it is registered.
func newFixtureWith(t *testing.T, options providertest.Options, account func(*accounts.Account)) *fixture {
	t.Helper()
	options.Password = testPassword
	server := providertest.Start(t, options)
	imap, smtp := server.Endpoints()
	db, err := sqlite.Open(context.Background(), t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	secrets := &memorySecrets{values: map[host.SecretRef][]byte{}}
	imapRef, _ := host.NewDeviceSecretRef(testAccount, host.SecretKindIMAPPassword)
	smtpRef, _ := host.NewDeviceSecretRef(testAccount, host.SecretKindSMTPPassword)
	_ = secrets.Put(context.Background(), imapRef, []byte(testPassword))
	_ = secrets.Put(context.Background(), smtpRef, []byte(testPassword))
	engine := accounts.New(accounts.Deps{Secrets: secrets})
	registered := accounts.Account{ID: testAccount, Email: testEmail, Username: testEmail,
		IMAP: accounts.Endpoint{Host: imap.Host, Port: imap.Port, Security: accounts.IMAPSecuritySSL},
		SMTP: accounts.Endpoint{Host: smtp.Host, Port: smtp.Port, Security: accounts.IMAPSecuritySTARTTLS},
		Auth: accounts.AuthPassword, IMAPPassword: imapRef, SMTPPassword: smtpRef}
	if account != nil {
		account(&registered)
	}
	if err := engine.Register(registered); err != nil {
		t.Fatal(err)
	}
	events := &recorder{}
	device := New(Config{Store: db, Accounts: engine, Events: events.events(), IdleRetry: 50 * time.Millisecond})
	t.Cleanup(device.Close)
	return &fixture{t: t, server: server, store: db, accounts: engine, engine: device, events: events, vault: secrets}
}

func (f *fixture) sync(request Request) {
	f.t.Helper()
	request.AccountID = testAccount
	if err := f.engine.SyncNow(context.Background(), request); err != nil {
		f.t.Fatalf("SyncNow: %v", err)
	}
}

func (f *fixture) rows(query string, args ...any) []map[string]any {
	f.t.Helper()
	rows, err := f.store.DumpRows(context.Background(), query, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	return rows
}

func (f *fixture) count(query string, args ...any) int64 {
	f.t.Helper()
	rows := f.rows(query, args...)
	for _, value := range rows[0] {
		return value.(int64)
	}
	return -1
}

func rawMessage(messageID, from, subject, body string, extra ...string) []byte {
	var b strings.Builder
	if messageID != "" {
		b.WriteString("Message-ID: " + messageID + "\r\n")
	}
	b.WriteString("From: " + from + "\r\nTo: " + testEmail + "\r\nSubject: " + subject + "\r\n")
	b.WriteString("Date: Mon, 2 Nov 2026 10:00:00 +0000\r\n")
	for _, header := range extra {
		b.WriteString(header + "\r\n")
	}
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + body + "\r\n")
	return []byte(b.String())
}

func attachmentMessage() []byte {
	return []byte("Message-ID: <attach@example.test>\r\nFrom: Ann <ann@example.test>\r\nTo: " + testEmail +
		"\r\nSubject: Report\r\nDate: Mon, 2 Nov 2026 11:00:00 +0000\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=b1\r\n\r\n--b1\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nSee attached.\r\n" +
		"--b1\r\nContent-Type: application/pdf; name=report.pdf\r\nContent-Disposition: attachment; filename=report.pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQKJcOkw7zDtsOfCg==\r\n--b1--\r\n")
}

func defaultMailboxes(inbox, sent []providertest.Message) []providertest.Mailbox {
	boxes := providertest.DefaultMailboxes(false)
	for i := range boxes {
		switch boxes[i].Name {
		case "INBOX":
			boxes[i].Messages = inbox
		case "Sent":
			boxes[i].Messages = sent
		}
	}
	return boxes
}

func TestFirstSyncStoresMessagesLikeSwift(t *testing.T) {
	inbox := []providertest.Message{
		{Raw: rawMessage("<a1@example.test>", "Bob <bob@example.test>", "Hello", "First body"), Flags: []string{`\Seen`}},
		{Raw: attachmentMessage()},
		{Raw: rawMessage("<dup@example.test>", "dup@example.test", "Twice", "Same message")},
		{Raw: rawMessage("<dup@example.test>", "dup@example.test", "Twice", "Same message")},
		{Raw: rawMessage("", "nomsgid@example.test", "No ID", "No message id")},
	}
	sent := []providertest.Message{{Raw: rawMessage("<s1@example.test>", testEmail, "Re: Hello", "Reply", "In-Reply-To: <a1@example.test>", "References: <a1@example.test>")}}
	f := newFixture(t, defaultMailboxes(inbox, sent))
	f.sync(Request{})

	if n := f.count(`SELECT count(*) FROM messages`); n != 5 {
		t.Fatalf("messages = %d, want 5 (dup collapses, verification none)", n)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'`); n != 5 {
		t.Fatalf("INBOX memberships = %d, want 5 (both duplicate UIDs kept)", n)
	}
	dup := identity.CanonicalMessageID(testAccount, "<dup@example.test>")
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ?`, dup); n != 2 {
		t.Fatalf("duplicate memberships = %d, want 2", n)
	}
	first := f.rows(`SELECT * FROM `+sqlite.MessagesWithBodies+` WHERE id = ?`, identity.CanonicalMessageID(testAccount, "<a1@example.test>"))[0]
	if first["from_email"] != "bob@example.test" || first["from_display_name"] != "Bob" || first["subject"] != "Hello" ||
		first["body_text"] != "First body" || first["is_seen"] != int64(1) || first["account_id"] != testAccount {
		t.Fatalf("first message row: %v", first)
	}
	reply := f.rows(`SELECT thread_id FROM messages WHERE id = ?`, identity.CanonicalMessageID(testAccount, "<s1@example.test>"))[0]
	if reply["thread_id"] != first["thread_id"] {
		t.Fatalf("reply thread %v, root thread %v", reply["thread_id"], first["thread_id"])
	}
	attachments := f.rows(`SELECT part_path, filename, mime_type, byte_count FROM incoming_message_attachments`)
	if len(attachments) != 1 || attachments[0]["filename"] != "report.pdf" || attachments[0]["mime_type"] != "application/pdf" {
		t.Fatalf("attachments: %v", attachments)
	}
	if n := f.count(`SELECT count(*) FROM mail_search_documents`); n != 5 {
		t.Fatalf("search documents = %d, want 5", n)
	}
	if n := f.count(`SELECT count(*) FROM mail_search_fts WHERE mail_search_fts MATCH 'report'`); n != 1 {
		t.Fatalf("FTS match for 'report' = %d, want 1", n)
	}
	local := identity.LocalMessageID(testAccount, "INBOX", int64(f.server.UIDValidity("INBOX")), 5)
	if n := f.count(`SELECT count(*) FROM messages WHERE id = ?`, local); n != 1 {
		t.Fatalf("no local id %s", local)
	}
	state := f.rows(`SELECT uid_validity, baseline_complete, complete, downloaded_count FROM mailbox_sync_state WHERE mailbox_path = 'INBOX'`)[0]
	if state["baseline_complete"] != int64(1) || state["complete"] != int64(1) || state["downloaded_count"] != int64(5) {
		t.Fatalf("sync state: %v", state)
	}
	if n := f.count(`SELECT count(*) FROM core_changes WHERE kind = 'threadsGainedMessage'`); n == 0 {
		t.Fatal("no threadsGainedMessage change")
	}
	if len(f.events.newMail) != 0 {
		t.Fatalf("a first sync raised NewMail: %v", f.events.newMail)
	}
}

func TestIncrementalNewMailFlagsAndExpunge(t *testing.T) {
	inbox := []providertest.Message{
		{Raw: rawMessage("<m1@example.test>", "a@example.test", "One", "1")},
		{Raw: rawMessage("<m2@example.test>", "b@example.test", "Two", "2")},
	}
	f := newFixture(t, defaultMailboxes(inbox, nil))
	f.sync(Request{})
	f.server.Deliver("INBOX", rawMessage("<m3@example.test>", "c@example.test", "Three", "3"))
	f.sync(Request{Trigger: TriggerChange})
	m3 := identity.CanonicalMessageID(testAccount, "<m3@example.test>")
	if len(f.events.newMail) != 1 || len(f.events.newMail[0]) != 1 || f.events.newMail[0][0] != m3 {
		t.Fatalf("NewMail = %v, want [[%s]]", f.events.newMail, m3)
	}
	if n := f.count(`SELECT count(*) FROM core_changes WHERE kind = 'newMail'`); n != 1 {
		t.Fatalf("newMail changes = %d", n)
	}
	// Expunge m1 on the server, flag m2: a refresh reconciles.
	expungeAndFlag(t, f)
	f.sync(Request{})
	m1 := identity.CanonicalMessageID(testAccount, "<m1@example.test>")
	if got := f.rows(`SELECT is_deleted FROM messages WHERE id = ?`, m1)[0]["is_deleted"]; got != int64(1) {
		t.Fatalf("expunged message is_deleted = %v", got)
	}
	m2 := identity.CanonicalMessageID(testAccount, "<m2@example.test>")
	if got := f.rows(`SELECT is_flagged, is_seen FROM messages WHERE id = ?`, m2)[0]; got["is_flagged"] != int64(1) || got["is_seen"] != int64(1) {
		t.Fatalf("flagged message: %v", got)
	}
	if n := f.count(`SELECT count(*) FROM core_changes WHERE kind = 'softDeleted'`); n != 1 {
		t.Fatalf("softDeleted changes = %d", n)
	}
}

// expungeAndFlag moves UID 1 to Trash and flags UID 2 (\Flagged \Seen) through a second provider session, as another
// client would.
func expungeAndFlag(t *testing.T, f *fixture) {
	t.Helper()
	account, _ := f.accounts.Account(testAccount)
	session, err := openSession(context.Background(), account, testPassword, false)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	ref := provider.MailboxRef{Logical: logicalMailbox(testAccount), Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1},
		ExpectedUIDValidity: f.server.UIDValidity("INBOX")}
	if _, err := session.Apply(context.Background(), provider.Operation{ID: "flag", Kind: provider.OperationSetFlags,
		SetFlags: &provider.SetFlagsOperation{Ref: provider.ProviderMessageRef{Mailbox: ref, RawID: "2"},
			Add: []provider.MessageFlag{provider.FlagFlagged, provider.FlagSeen}}}); err != nil {
		t.Fatalf("flag: %v", err)
	}
	trash := provider.MailboxRef{Logical: ref.Logical, Provider: mail.ProviderMailbox{ID: "Trash", Epoch: 1}, ExpectedUIDValidity: f.server.UIDValidity("Trash")}
	if _, err := session.Apply(context.Background(), provider.Operation{ID: "move", Kind: provider.OperationMove,
		Move: &provider.MoveOperation{Ref: provider.ProviderMessageRef{Mailbox: ref, RawID: "1"}, Destination: trash}}); err != nil {
		t.Fatalf("move: %v", err)
	}
}

func TestRecentWindowThenHistoricalSync(t *testing.T) {
	var inbox []providertest.Message
	for i := range 130 {
		inbox = append(inbox, providertest.Message{Raw: rawMessage(fmt.Sprintf("<h%d@example.test>", i), "h@example.test", fmt.Sprintf("History %d", i), "x")})
	}
	f := newFixture(t, defaultMailboxes(inbox, nil))
	f.sync(Request{})
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'`); n != 100 {
		t.Fatalf("first sync kept %d, want the newest 100", n)
	}
	if n := f.count(`SELECT min(uid) FROM mailbox_messages WHERE mailbox_path = 'INBOX'`); n != 31 {
		t.Fatalf("oldest UID = %d, want 31", n)
	}
	f.sync(Request{}) // a refresh does not read below the floor
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'`); n != 100 {
		t.Fatalf("refresh read history: %d", n)
	}
	f.sync(Request{Historical: true, Mailbox: "INBOX"})
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'`); n != 130 {
		t.Fatalf("historical sync kept %d, want 130", n)
	}
	cursor, _, _ := f.store.SyncCursor(context.Background(), testAccount, "INBOX")
	if cursor.Floor != 0 || !cursor.HistoryComplete {
		t.Fatalf("cursor after history: %+v", cursor)
	}
}

// A first sync that reads a mailbox to its bottom (fewer messages than the window: no floor) records its history as
// complete, so the carried-orphan sweep can count the mailbox covered; one that stops at the window doesn't.
func TestABaselineToTheBottomHasItsHistory(t *testing.T) {
	var small, large []providertest.Message
	for i := range 5 {
		small = append(small, providertest.Message{Raw: rawMessage(fmt.Sprintf("<s%d@example.test>", i), "s@example.test", fmt.Sprintf("Small %d", i), "x")})
	}
	for i := range 130 {
		large = append(large, providertest.Message{Raw: rawMessage(fmt.Sprintf("<l%d@example.test>", i), "l@example.test", fmt.Sprintf("Large %d", i), "x")})
	}
	for name, inbox := range map[string][]providertest.Message{"small": small, "large": large} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, defaultMailboxes(inbox, nil))
			f.sync(Request{})
			cursor, _, _ := f.store.SyncCursor(context.Background(), testAccount, "INBOX")
			if want := name == "small"; cursor.HistoryComplete != want || (cursor.Floor == 0) != want {
				t.Fatalf("cursor after the first sync: %+v (history complete %v wanted)", cursor, want)
			}
		})
	}
}

func TestRulesAndVerificationMail(t *testing.T) {
	verification := []byte("Message-ID: <plainpost-account-verification-123e4567-e89b-12d3-a456-426614174000@local.plainpost>\r\n" +
		"From: " + testEmail + "\r\nTo: " + testEmail + "\r\nSubject: Plainpost account verification\r\nX-Plainpost-Account-Verification: v1\r\n" +
		"Date: Mon, 2 Nov 2026 10:00:00 +0000\r\n\r\nTesting local SMTP credentials.\r\n")
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<base@example.test>", "x@example.test", "Base", "b")}}, nil))
	f.sync(Request{})
	setRules(t, f.store, []rules.Rule{{Kind: rules.RecordKind, ID: "rule-1", Name: "Quiet", IsEnabled: true,
		Scope:      rules.Scope{Type: "allAccounts"},
		Conditions: []rules.Condition{{ID: "c1", Field: "from", Operator: "emailIs", Value: "news@example.test"}},
		Actions:    []rules.Action{rules.ActionMarkAsRead, rules.ActionSuppressNotification}}})
	f.server.Deliver("INBOX", rawMessage("<news@example.test>", "news@example.test", "Weekly", "n"))
	f.server.Deliver("INBOX", verification)
	f.sync(Request{Trigger: TriggerChange})
	news := identity.CanonicalMessageID(testAccount, "<news@example.test>")
	actions := f.rows(`SELECT action FROM mail_rule_message_actions WHERE message_id = ? ORDER BY action`, news)
	if len(actions) != 2 || actions[0]["action"] != "markAsRead" || actions[1]["action"] != "suppressNotification" {
		t.Fatalf("rule actions: %v", actions)
	}
	if got := f.rows(`SELECT is_seen FROM messages WHERE id = ?`, news)[0]["is_seen"]; got != int64(1) {
		t.Fatalf("Mark as Read left is_seen = %v", got)
	}
	if len(f.events.suppress) != 1 || len(f.events.suppress[0]) != 1 || f.events.suppress[0][0] != news {
		t.Fatalf("suppressed = %v", f.events.suppress)
	}
	if n := f.count(`SELECT count(*) FROM messages WHERE subject = 'Plainpost account verification'`); n != 0 {
		t.Fatal("the verification mail was stored")
	}
}

func TestCheckpointStopsAPassQuickly(t *testing.T) {
	var inbox []providertest.Message
	for i := range 400 {
		inbox = append(inbox, providertest.Message{Raw: rawMessage(fmt.Sprintf("<c%d@example.test>", i), "c@example.test", "C", strings.Repeat("body ", 2000))})
	}
	f := newFixture(t, defaultMailboxes(inbox, nil))
	done := make(chan error, 1)
	go func() {
		done <- f.engine.SyncNow(context.Background(), Request{AccountID: testAccount, Trigger: TriggerRefresh, Historical: true, Mailbox: "INBOX"})
	}()
	time.Sleep(30 * time.Millisecond)
	start := time.Now()
	if !f.engine.Checkpoint(time.Second) {
		t.Fatal("Checkpoint didn't finish within a second")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Checkpoint took %v", elapsed)
	}
	if err := <-done; err != nil && !errors.Is(err, ErrCheckpointed) && !errors.Is(err, context.Canceled) {
		t.Fatalf("SyncNow after checkpoint: %v", err)
	}
	// The next pass continues where the committed pages left off.
	f.sync(Request{Historical: true, Mailbox: "INBOX"})
	if n := f.count(`SELECT count(*) FROM mailbox_messages`); n != 400 {
		t.Fatalf("after resuming: %d memberships", n)
	}
}

func TestIdleWatchSyncsNewInboxMail(t *testing.T) {
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<i1@example.test>", "i@example.test", "I", "i")}}, nil))
	f.sync(Request{})
	f.engine.SetIdle(true)
	time.Sleep(200 * time.Millisecond)
	f.server.Deliver("INBOX", rawMessage("<i2@example.test>", "i@example.test", "Idle", "i2"))
	id := identity.CanonicalMessageID(testAccount, "<i2@example.test>")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f.count(`SELECT count(*) FROM messages WHERE id = ?`, id) == 1 {
			f.engine.SetIdle(false)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("IDLE didn't sync the new message")
}

// IDLE only watches an account with real-time monitoring on (IMAPIdleSupervisor's rule): off, new mail waits for
// the next pass; turned back on (WatchAccounts after the preference is saved), the watch syncs it.
func TestIdleWatchFollowsRealTimeMonitoring(t *testing.T) {
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<r1@example.test>", "r@example.test", "R", "r")}}, nil))
	ctx := context.Background()
	f.sync(Request{})
	watched := func() bool {
		f.engine.mu.Lock()
		defer f.engine.mu.Unlock()
		_, running := f.engine.idle[testAccount]
		return running
	}
	setMonitoring := func(on int) {
		if err := f.store.ExecForTest(ctx, `INSERT INTO sync_preferences (account_id, download_complete_history, recent_message_limit, real_time_monitoring_enabled)
            VALUES (?, 0, 100, ?) ON CONFLICT(account_id) DO UPDATE SET real_time_monitoring_enabled = excluded.real_time_monitoring_enabled`, testAccount, on); err != nil {
			t.Fatal(err)
		}
		f.engine.WatchAccounts()
	}
	if on, err := f.store.RealTimeMonitoring(ctx, testAccount); err != nil || !on {
		t.Fatalf("no row is monitored: %v %v", on, err)
	}
	setMonitoring(0)
	f.engine.SetIdle(true)
	defer f.engine.SetIdle(false)
	if watched() {
		t.Fatal("an account with real-time monitoring off is watched")
	}
	f.server.Deliver("INBOX", rawMessage("<r2@example.test>", "r@example.test", "Later", "r2"))
	id := identity.CanonicalMessageID(testAccount, "<r2@example.test>")
	time.Sleep(time.Second)
	if f.count(`SELECT count(*) FROM messages WHERE id = ?`, id) != 0 {
		t.Fatal("an unwatched account's new mail came in without a pass")
	}
	setMonitoring(1)
	if !watched() {
		t.Fatal("monitoring turned on didn't start the watch")
	}
	f.server.Deliver("INBOX", rawMessage("<r3@example.test>", "r@example.test", "Now", "r3"))
	third := identity.CanonicalMessageID(testAccount, "<r3@example.test>")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && f.count(`SELECT count(*) FROM messages WHERE id = ?`, third) == 0 {
		time.Sleep(50 * time.Millisecond)
	}
	if f.count(`SELECT count(*) FROM messages WHERE id = ?`, third) != 1 {
		t.Fatal("the watch didn't sync new mail once monitoring was on")
	}
	setMonitoring(0)
	if watched() {
		t.Fatal("monitoring turned off didn't stop the watch")
	}
}

// A watch that starts before any INBOX pass (a new account, the first start after the store split) runs one
// itself instead of failing into its 30-second backoff, so mail that arrives right after still comes in by IDLE.
func TestIdleWatchBeforeTheFirstPassStillSyncsNewMail(t *testing.T) {
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<w1@example.test>", "w@example.test", "W", "w")}}, nil))
	f.engine.SetIdle(true)
	defer f.engine.SetIdle(false)
	first := identity.CanonicalMessageID(testAccount, "<w1@example.test>")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && f.count(`SELECT count(*) FROM messages WHERE id = ?`, first) == 0 {
		time.Sleep(50 * time.Millisecond)
	}
	if f.count(`SELECT count(*) FROM messages WHERE id = ?`, first) != 1 {
		t.Fatal("the watch didn't run the first pass")
	}
	time.Sleep(200 * time.Millisecond)
	f.server.Deliver("INBOX", rawMessage("<w2@example.test>", "w@example.test", "Idle", "w2"))
	id := identity.CanonicalMessageID(testAccount, "<w2@example.test>")
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f.count(`SELECT count(*) FROM messages WHERE id = ?`, id) == 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("IDLE didn't sync the new message")
}

// DS-P3: the pass after an INBOX change runs on the watch's own session and lists no folders. Each IDLE wake used
// to sign in a second time and list the account's folders to read one new message.
func TestTheIdleWakesPassUsesTheWatchSessionAndListsNoFolders(t *testing.T) {
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<w1@example.test>", "i@example.test", "I", "i")}}, nil))
	f.sync(Request{})
	f.engine.SetIdle(true)
	defer f.engine.SetIdle(false)
	// The watch is signed in and waiting.
	deadline := time.Now().Add(10 * time.Second)
	for !slices.ContainsFunc(f.server.Commands(), func(command string) bool { return strings.Contains(strings.ToUpper(command), "IDLE") }) {
		if time.Now().After(deadline) {
			t.Fatal("the watch never started its wait")
		}
		time.Sleep(20 * time.Millisecond)
	}
	logins, commands := f.server.Logins(), len(f.server.Commands())
	for index := range 3 {
		messageID := fmt.Sprintf("<w-new-%d@example.test>", index)
		f.server.Deliver("INBOX", rawMessage(messageID, "i@example.test", "Idle", "new"))
		id := identity.CanonicalMessageID(testAccount, messageID)
		for f.count(`SELECT count(*) FROM messages WHERE id = ?`, id) != 1 {
			if time.Now().After(deadline) {
				t.Fatalf("IDLE didn't sync message %d", index)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if got := f.server.Logins(); got != logins {
		t.Fatalf("three IDLE wakes signed in %d more times, want none", got-logins)
	}
	for _, command := range f.server.Commands()[commands:] {
		if upper := strings.ToUpper(command); strings.Contains(upper, " LIST ") || strings.HasSuffix(upper, " LIST") || strings.Contains(upper, "LOGIN") || strings.Contains(upper, "AUTHENTICATE") {
			t.Fatalf("an IDLE wake's pass sent %q", command)
		}
	}
}
