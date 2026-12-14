package device

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Gmail's threads on a Direct Gmail account (Spec A phase 5, decision 10; P5-h1b), through the IMAP fixture standing
// in for Gmail's servers (providertest.Server.StandInFor, the server side of DebugStartIMAPFixture's serveAs gmail):
// the first sync threads by X-GM-THRID; rows cached before the core read it get it from the backfill job, which a
// checkpoint interrupts and the next pass resumes; replies that arrive before it finishes stay in their
// conversations; Node-backed Gmail uses the same raw thread IDs in fallback (phase 6, decision 12).

// gmailRaw is a message with the headers the thread rule reads and its own Date (minute of 2 Nov 2026, 10:00 UTC).
func gmailRaw(messageID, from, subject string, minute int, headers ...string) []byte {
	var b strings.Builder
	b.WriteString("Message-ID: " + messageID + "\r\nFrom: " + from + "\r\nTo: " + testEmail + "\r\nSubject: " + subject + "\r\n")
	fmt.Fprintf(&b, "Date: Mon, 2 Nov 2026 10:%02d:00 +0000\r\n", minute)
	for _, header := range headers {
		b.WriteString(header + "\r\n")
	}
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nBody of " + messageID + "\r\n")
	return []byte(b.String())
}

// gmailCorpus is INBOX of a Gmail transcript, by UID: a conversation (a, b) Gmail keeps as one thread; d, a reply to
// a that Gmail split into a thread of its own; e and f, which no header links and Gmail joined; and x1, x2, a
// conversation the backfill reaches last.
func gmailCorpus() []providertest.Message {
	return []providertest.Message{
		{Raw: gmailRaw("<a@example.test>", "Ann <ann@example.test>", "Plans", 0), GmailThreadID: 100},
		{Raw: gmailRaw("<b@example.test>", "Bob <bob@example.test>", "Re: Plans", 1, "In-Reply-To: <a@example.test>",
			"References: <a@example.test>"), GmailThreadID: 100},
		{Raw: gmailRaw("<d@example.test>", "Dan <dan@example.test>", "New topic", 2, "In-Reply-To: <a@example.test>",
			"References: <a@example.test>"), GmailThreadID: 200},
		{Raw: gmailRaw("<e@example.test>", "Bill <bill@example.test>", "Invoice", 3), GmailThreadID: 300},
		{Raw: gmailRaw("<f@example.test>", "Bill <bill@example.test>", "Invoice", 4), GmailThreadID: 300},
		{Raw: gmailRaw("<x1@example.test>", "Xena <xena@example.test>", "Lunch", 5), GmailThreadID: 400},
		{Raw: gmailRaw("<x2@example.test>", "Ann <ann@example.test>", "Re: Lunch", 6, "In-Reply-To: <x1@example.test>",
			"References: <x1@example.test>"), GmailThreadID: 400},
	}
}

// gmailFixture is a Direct Gmail account (an app password on Gmail's IMAP server) on a fixture that stands in for
// Gmail, with INBOX holding inbox; source, when set, writes the account's mail source first.
func gmailFixture(t *testing.T, inbox []providertest.Message, source string) *fixture {
	t.Helper()
	boxes := providertest.DefaultMailboxes(true)
	boxes[0].Messages = inbox
	f := newFixtureWith(t, providertest.Options{Gmail: true, GmailAllMail: true, Mailboxes: boxes, Condstore: true},
		func(a *accounts.Account) { a.IMAP.Host = "imap.gmail.com" })
	restore, err := f.server.StandInFor("gmail")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	if source != "" {
		if err := f.store.ExecForTest(context.Background(), source); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func gmailID(rfc string) string { return identity.CanonicalMessageID(testAccount, rfc) }

// settle waits for the backfill job a pass started.
func (f *fixture) settle() {
	f.t.Helper()
	if !f.engine.WaitPasses(10 * time.Second) {
		f.t.Fatal("the backfill job didn't end")
	}
}

func headerID(rfc string) string { return threading.ThreadID(testAccount, rfc, "", nil, "", "") }

// threadsOf is the stored thread of each of the corpus's messages, by key ("<key@example.test>").
func threadsOf(f *fixture, keys ...string) map[string]string {
	f.t.Helper()
	out := map[string]string{}
	for _, key := range keys {
		rows := f.rows(`SELECT thread_id FROM messages WHERE id = ?`, gmailID("<"+key+"@example.test>"))
		if len(rows) != 1 {
			f.t.Fatalf("%s: %d rows", key, len(rows))
		}
		thread, _ := rows[0]["thread_id"].(string)
		out[key] = thread
	}
	return out
}

// backfillFetches are the X-GM-THRID backfill's FETCH commands the server got from index on.
func backfillFetches(f *fixture, from int) []string {
	var out []string
	for _, command := range f.server.Commands()[from:] {
		if strings.HasSuffix(command, "(UID X-GM-THRID)") {
			out = append(out, command)
		}
	}
	return out
}

// assertThreadsArePure: the account's stored threads and header IDs are threading.Assign's over its stored set.
func assertThreadsArePure(f *fixture, provider bool) {
	f.t.Helper()
	rows := f.rows(`SELECT id, thread_id, header_thread_id, provider_thread_id, COALESCE(sent_at, 0) AS sent, rfc_message_id,
        in_reply_to, references_json, subject, from_email FROM messages WHERE account_id = ?`, testAccount)
	var set []threading.Message
	threads, headers := map[string]string{}, map[string]string{}
	text := func(v any) string { s, _ := v.(string); return s }
	for _, row := range rows {
		m := threading.Message{Key: text(row["id"]), MessageID: text(row["rfc_message_id"]), InReplyTo: text(row["in_reply_to"]),
			Subject: text(row["subject"]), Sender: text(row["from_email"])}
		switch sent := row["sent"].(type) {
		case float64:
			m.Sent = sent
		case int64:
			m.Sent = float64(sent)
		}
		if err := json.Unmarshal([]byte(text(row["references_json"])), &m.References); err != nil {
			f.t.Fatal(err)
		}
		if provider {
			m.ProviderThreadID = text(row["provider_thread_id"])
		}
		set = append(set, m)
		threads[m.Key], headers[m.Key] = text(row["thread_id"]), text(row["header_thread_id"])
	}
	wantThreads, wantHeaders := threading.Assign(testAccount, set)
	if !reflect.DeepEqual(threads, wantThreads) {
		f.t.Fatalf("stored threads %v, the rule gives %v", threads, wantThreads)
	}
	if !reflect.DeepEqual(headers, wantHeaders) {
		f.t.Fatalf("header IDs %v, the header rule gives %v", headers, wantHeaders)
	}
}

func TestAGmailFirstSyncThreadsByXGMTHRID(t *testing.T) {
	f := gmailFixture(t, gmailCorpus(), "")
	f.sync(Request{})
	f.settle()
	got := threadsOf(f, "a", "b", "d", "e", "f", "x1", "x2")
	want := map[string]string{
		"a": headerID("<a@example.test>"), "b": headerID("<a@example.test>"),
		"d": threading.SplitThreadID(testAccount, "200"),                     // Gmail split it from a's thread: a keeps the header ID
		"e": headerID("<e@example.test>"), "f": headerID("<e@example.test>"), // joined: e is the earliest
		"x1": headerID("<x1@example.test>"), "x2": headerID("<x1@example.test>"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("threads %v, want %v", got, want)
	}
	if n := f.count(`SELECT count(*) FROM messages WHERE provider_thread_id IS NULL`); n != 0 {
		t.Fatalf("%d messages without their X-GM-THRID", n)
	}
	assertThreadsArePure(f, true)
	// Nothing was left to backfill: the pass found every row threaded, read no X-GM-THRID again, and finished.
	if fetches := backfillFetches(f, 0); len(fetches) != 0 {
		t.Fatalf("backfill fetches %v", fetches)
	}
	if n := f.count(`SELECT count(*) FROM core_store_meta WHERE key = 'thread_backfill:` + testAccount + `'`); n != 1 {
		t.Fatal("no backfill marker")
	}
	// A second pass threads nothing again: the existing-rows pass, run now over rows the sync wrote, moves nothing.
	before := f.count(`SELECT COALESCE(MAX(seq), 0) FROM core_changes`)
	f.sync(Request{})
	f.settle()
	if n := f.count(`SELECT count(*) FROM core_changes WHERE kind = 'rethreaded' AND seq > ?`, before); n != 0 {
		t.Fatalf("a second pass moved %d messages", n)
	}
}

// TestARepliesBeforeTheBackfillFinishesStayInTheirConversations is the transcript: rows cached before the core read
// X-GM-THRID (here the first sync's, with it taken away again and threaded by the header rule, as h1a left them), a
// backfill a checkpoint stops after its first batch, replies that arrive meanwhile, then the backfill resumed to its
// end by the next pass.
func TestARepliesBeforeTheBackfillFinishesStayInTheirConversations(t *testing.T) {
	defer func(batch int) { threadBackfillBatch = batch }(threadBackfillBatch)
	threadBackfillBatch = 2
	f := gmailFixture(t, gmailCorpus(), "")
	ctx := context.Background()
	f.sync(Request{})
	f.settle()
	for _, statement := range []string{
		`UPDATE messages SET provider_thread_id = NULL`,
		`DELETE FROM core_store_meta WHERE key LIKE 'thread_%'`,
	} {
		if err := f.store.ExecForTest(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.store.ThreadStoredMail(ctx, testAccount); err != nil {
		t.Fatal(err)
	}
	legacy := map[string]string{
		"a": headerID("<a@example.test>"), "b": headerID("<a@example.test>"), "d": headerID("<a@example.test>"),
		"e": headerID("<e@example.test>"), "f": headerID("<f@example.test>"),
		"x1": headerID("<x1@example.test>"), "x2": headerID("<x1@example.test>"),
	}
	if got := threadsOf(f, "a", "b", "d", "e", "f", "x1", "x2"); !reflect.DeepEqual(got, legacy) {
		t.Fatalf("the rows as h1a left them: %v, want %v", got, legacy)
	}

	// The pass starts the backfill job, which reads the first batch (UIDs 1 and 2: a and b, Gmail's thread 100); then
	// the host suspends the core (Checkpoint), which stops it.
	commands := len(f.server.Commands())
	afterThreadBackfillBatch = f.engine.Suspend
	defer func() { afterThreadBackfillBatch = nil }()
	f.sync(Request{})
	f.settle()
	afterThreadBackfillBatch = nil
	f.engine.Resume()
	if fetches := backfillFetches(f, commands); !slices.Equal(fetches, []string{"UID FETCH 1:2 (UID X-GM-THRID)"}) {
		t.Fatalf("backfill fetches %v", fetches)
	}
	if got := f.rows(`SELECT id FROM messages WHERE provider_thread_id IS NOT NULL ORDER BY id`); len(got) != 2 {
		t.Fatalf("rows with X-GM-THRID after one batch: %v", got)
	}
	if n := f.count(`SELECT count(*) FROM core_store_meta WHERE key = 'thread_backfill:` + testAccount + `'`); n != 0 {
		t.Fatal("a cancelled backfill wrote its marker")
	}
	if got := threadsOf(f, "a", "b", "d", "e", "f", "x1", "x2"); !reflect.DeepEqual(got, legacy) {
		t.Fatalf("the first batch moved %v", got)
	}
	assertThreadsArePure(f, true)

	// Two replies arrive before the backfill finishes, and an IDLE pass (which never backfills) syncs them: c, in
	// Gmail's thread 100 with a and b; x3, in Gmail's thread 400, whose other members the backfill hasn't reached.
	f.server.DeliverMessage("INBOX", providertest.Message{Raw: gmailRaw("<c@example.test>", "Carol <carol@example.test>",
		"Re: Plans", 7, "In-Reply-To: <b@example.test>", "References: <a@example.test> <b@example.test>"), GmailThreadID: 100})
	f.server.DeliverMessage("INBOX", providertest.Message{Raw: gmailRaw("<x3@example.test>", "Xena <xena@example.test>",
		"Re: Lunch", 8, "In-Reply-To: <x2@example.test>", "References: <x1@example.test> <x2@example.test>"), GmailThreadID: 400})
	commands = len(f.server.Commands())
	f.sync(Request{Trigger: TriggerChange})
	if fetches := backfillFetches(f, commands); len(fetches) != 0 {
		t.Fatalf("an IDLE pass backfilled: %v", fetches)
	}
	got := threadsOf(f, "a", "b", "c", "x1", "x2", "x3")
	if got["c"] != legacy["a"] || got["x3"] != legacy["x1"] {
		t.Fatalf("the replies left their conversations: %v", got)
	}
	assertThreadsArePure(f, true)

	// The next pass starts the job again: it resumes where the checkpoint left it (UID 3 on), then regroups the
	// account by Gmail's threads.
	moved := f.count(`SELECT COALESCE(MAX(seq), 0) FROM core_changes`)
	commands = len(f.server.Commands())
	f.sync(Request{})
	f.settle()
	if fetches := backfillFetches(f, commands); !slices.Equal(fetches, []string{
		"UID FETCH 3:4 (UID X-GM-THRID)", "UID FETCH 5:6 (UID X-GM-THRID)", "UID FETCH 7 (UID X-GM-THRID)"}) {
		t.Fatalf("the resumed backfill fetches %v", fetches)
	}
	final := map[string]string{
		"a": legacy["a"], "b": legacy["a"], "c": legacy["a"],
		"d": threading.SplitThreadID(testAccount, "200"),
		"e": legacy["e"], "f": legacy["e"],
		"x1": legacy["x1"], "x2": legacy["x1"], "x3": legacy["x1"],
	}
	if got := threadsOf(f, "a", "b", "c", "d", "e", "f", "x1", "x2", "x3"); !reflect.DeepEqual(got, final) {
		t.Fatalf("after the backfill %v, want %v", got, final)
	}
	assertThreadsArePure(f, true)
	if n := f.count(`SELECT count(*) FROM messages WHERE provider_thread_id IS NULL`); n != 0 {
		t.Fatalf("%d messages still without X-GM-THRID", n)
	}
	// d and f moved, each logged with its from and to; nothing else did.
	moves := f.rows(`SELECT ids, detail FROM core_changes WHERE kind = 'rethreaded' AND seq > ? ORDER BY seq`, moved)
	var logged []string
	for _, move := range moves {
		var detail store.ChangeDetail
		if err := json.Unmarshal([]byte(move["detail"].(string)), &detail); err != nil {
			t.Fatal(err)
		}
		logged = append(logged, fmt.Sprintf("%s %s→%s", detail.Message, *detail.From, detail.To))
	}
	wantMoves := []string{
		fmt.Sprintf("%s %s→%s", gmailID("<d@example.test>"), legacy["d"], final["d"]),
		fmt.Sprintf("%s %s→%s", gmailID("<f@example.test>"), legacy["f"], final["f"]),
	}
	slices.Sort(logged)
	slices.Sort(wantMoves)
	if !slices.Equal(logged, wantMoves) {
		t.Fatalf("moves %v, want %v", logged, wantMoves)
	}
	if n := f.count(`SELECT count(*) FROM core_store_meta WHERE key = 'thread_backfill:` + testAccount + `' AND value = '0'`); n != 1 {
		t.Fatal("no backfill marker for the implicit Direct source (generation 0)")
	}
	// Done: a later pass reads no X-GM-THRID again.
	commands = len(f.server.Commands())
	f.sync(Request{})
	f.settle()
	if fetches := backfillFetches(f, commands); len(fetches) != 0 {
		t.Fatalf("a finished backfill ran again: %v", fetches)
	}
}

// A Node-backed Gmail account uses the raw Gmail rule in fallback (phase 6, decision 12),
// without a Direct backfill; Node mode still does not open a provider session.
func TestASyncNodeGmailAccountUsesRawGmailThreads(t *testing.T) {
	source := func(mode string) string {
		return `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity,
            generation, mode_changed_at) VALUES ('` + testAccount + `', 'node_backed', '` + mode + `', 'node-1', '` +
			strings.Repeat("a", 43) + `', 'p', 3, 0)`
	}
	f := gmailFixture(t, gmailCorpus(), source("fallback"))
	f.sync(Request{})
	f.settle()
	got := threadsOf(f, "a", "b", "d", "e", "f", "x1", "x2")
	want := map[string]string{
		"a": headerID("<a@example.test>"), "b": headerID("<a@example.test>"), "d": threading.SplitThreadID(testAccount, "200"),
		"e": headerID("<e@example.test>"), "f": headerID("<e@example.test>"),
		"x1": headerID("<x1@example.test>"), "x2": headerID("<x1@example.test>"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("threads %v, want the Gmail rule's %v", got, want)
	}
	assertThreadsArePure(f, true)
	if got := f.rows(`SELECT provider_thread_id FROM messages WHERE id = ?`, gmailID("<d@example.test>")); got[0]["provider_thread_id"] != "200" {
		t.Fatalf("d's stored provider thread %v, want Gmail's 200", got[0]["provider_thread_id"])
	}
	if fetches := backfillFetches(f, 0); len(fetches) != 0 {
		t.Fatalf("a Sync Node account backfilled: %v", fetches)
	}
	if n := f.count(`SELECT count(*) FROM core_store_meta WHERE key = 'thread_backfill:` + testAccount + `'`); n != 0 {
		t.Fatal("a Sync Node account got a backfill marker")
	}
	if pending, _, err := f.store.ThreadBackfillPending(context.Background(), testAccount); err != nil || pending {
		t.Fatalf("backfill pending %v, err %v", pending, err)
	}

	// In Node mode the device leaves the account alone: nothing is synced or rethreaded.
	if err := f.store.ExecForTest(context.Background(), `UPDATE account_mail_sources SET mode = 'node' WHERE account_id = ?`, testAccount); err != nil {
		t.Fatal(err)
	}
	f.server.DeliverMessage("INBOX", providertest.Message{Raw: gmailRaw("<c@example.test>", "Carol <carol@example.test>",
		"Re: Plans", 7, "In-Reply-To: <b@example.test>", "References: <a@example.test> <b@example.test>"), GmailThreadID: 100})
	before := f.count(`SELECT COALESCE(MAX(seq), 0) FROM core_changes`)
	if err := f.engine.SyncNow(context.Background(), Request{AccountID: testAccount}); err != nil {
		t.Fatalf("a Node-mode pass: %v", err)
	}
	f.settle()
	if n := f.count(`SELECT count(*) FROM core_changes WHERE seq > ?`, before); n != 0 {
		t.Fatalf("a Node-mode pass logged %d changes", n)
	}
	if n := f.count(`SELECT count(*) FROM messages WHERE id = ?`, gmailID("<c@example.test>")); n != 0 {
		t.Fatal("a Node-mode pass synced new mail")
	}
}
