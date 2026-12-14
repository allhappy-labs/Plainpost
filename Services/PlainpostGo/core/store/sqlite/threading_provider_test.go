//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Gmail's threads in the store (Spec A phase 5, decision 10; P5-h1b) against the pure function: random stored sets
// (reply chains, In-Reply-To-only replies, unstored roots that several replies share, cycles, messages without IDs,
// equal dates, X-GM-THRIDs that agree with the headers, join what they don't link or split what they join, rows without
// one), written in random orders and pages, some first without their X-GM-THRID and given it later by backfill batches,
// some written again: after every transaction the stored thread and header IDs are threading.Assign's over the stored
// set, the thread rows are the messages' threads and the search documents follow them; at the end the backfill's
// regroup over the whole account finds nothing to move.

// randomMessage is one message of a random history.
type randomMessage struct {
	index      int
	rfc        string
	inReplyTo  string
	references []string
	subject    string
	sender     string
	sent       *float64
	thread     string
	// legacy: written first without its X-GM-THRID, which a backfill batch gives it later.
	legacy, written, backfilled bool
}

func (m *randomMessage) id(account string) string { return fmt.Sprintf("msg_%s_%d", account, m.index) }

// provider is the X-GM-THRID a page carries for it now.
func (m *randomMessage) provider() string {
	if m.legacy && !m.backfilled {
		return ""
	}
	return m.thread
}

func (m *randomMessage) incoming(account string) store.IncomingMessage {
	message := store.IncomingMessage{UID: uint32(m.index + 1), ID: m.id(account), FromEmail: m.sender, Subject: m.subject,
		Preview: "p", BodyText: fmt.Sprintf("body %d", m.index), SmartCategory: "personal", SentAt: m.sent,
		References: m.references, To: []string{"me@example.com"}, ThreadSubject: threading.NormalizedSubject(m.subject),
		Participants: []string{m.sender, "me@example.com"}, ProviderThreadID: m.provider()}
	if m.rfc != "" {
		message.RFCMessageID = &m.rfc
	}
	if m.inReplyTo != "" {
		message.InReplyTo = &m.inReplyTo
	}
	return message
}

func randomMessages(r *rand.Rand) []*randomMessage {
	n := 2 + r.IntN(6)
	ids := make([]string, n)
	for i := range ids {
		if r.IntN(8) > 0 {
			ids[i] = fmt.Sprintf("<m%d@x>", i)
		}
	}
	other := func(i int) string {
		var candidates []string
		for j, id := range ids {
			if j != i && id != "" {
				candidates = append(candidates, id)
			}
		}
		if len(candidates) == 0 {
			return ""
		}
		return candidates[r.IntN(len(candidates))]
	}
	gone := func() string { return fmt.Sprintf("<gone%d@x>", r.IntN(2)) }
	messages := make([]*randomMessage, n)
	for i := range messages {
		m := &randomMessage{index: i, rfc: ids[i], subject: []string{"Plans", "Re: Plans", "Invoice"}[r.IntN(3)],
			sender: []string{"ann@x", "bob@x"}[r.IntN(2)]}
		var parent string
		switch roll := r.IntN(20); {
		case roll < 11:
			parent = other(i)
		case roll < 15:
			parent = gone()
		}
		if parent != "" {
			root := parent
			if r.IntN(2) == 0 {
				if r.IntN(2) == 0 {
					root = other(i)
				} else {
					root = gone()
				}
			}
			switch r.IntN(4) {
			case 0:
				m.inReplyTo = parent
			case 1:
				m.references = uniqueStrings(root, parent)
			default:
				m.inReplyTo = parent
				m.references = uniqueStrings(root, parent)
			}
		}
		if roll := r.IntN(4); roll > 0 {
			sent := float64(roll * 60)
			m.sent = &sent
		}
		if r.IntN(7) > 0 {
			m.thread = strconv.Itoa(11 + r.IntN(3))
			m.legacy = r.IntN(3) == 0
		}
		messages[i] = m
	}
	return messages
}

func uniqueStrings(values ...string) []string {
	var out []string
	for _, v := range values {
		if v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func TestGmailThreadsMatchThePureFunctionInRandomHistories(t *testing.T) {
	trials := 400
	if testing.Short() {
		trials = 60
	}
	if value, err := strconv.Atoi(os.Getenv("PLAINPOST_THREADING_TRIALS")); err == nil && value > 0 {
		trials = value
	}
	// PLAINPOST_THREADING_SEED starts the histories elsewhere (a longer run in several processes).
	first, _ := strconv.Atoi(os.Getenv("PLAINPOST_THREADING_SEED"))
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	var moved, split, joined, fallback int
	for trial := first; trial < first+trials; trial++ {
		r := rand.New(rand.NewPCG(uint64(trial), 7))
		account := fmt.Sprintf("acc-g%d", trial)
		start := lastSeq(t, db)
		messages := randomMessages(r)
		pending := slices.Clone(messages)
		r.Shuffle(len(pending), func(i, j int) { pending[i], pending[j] = pending[j], pending[i] })
		step := 0
		check := func(what string) {
			t.Helper()
			step++
			if err := providerRuleIsPure(db, account); err != nil {
				t.Fatalf("trial %d step %d (%s): %v\nmessages: %s", trial, step, what, err, describeRandom(messages))
			}
		}
		for {
			var waiting []*randomMessage
			for _, m := range messages {
				if m.written && m.legacy && !m.backfilled {
					waiting = append(waiting, m)
				}
			}
			var written []*randomMessage
			for _, m := range messages {
				if m.written {
					written = append(written, m)
				}
			}
			if len(pending) == 0 && len(waiting) == 0 {
				break
			}
			switch roll := r.IntN(10); {
			case len(pending) > 0 && (roll < 6 || len(waiting) == 0):
				size := min(1+r.IntN(3), len(pending))
				page := pending[:size]
				pending = pending[size:]
				var incoming []store.IncomingMessage
				for _, m := range page {
					incoming = append(incoming, m.incoming(account))
					m.written = true
				}
				commitRandomPage(t, db, account, incoming)
				check(fmt.Sprintf("page %s", describeRandom(page)))
			case len(waiting) > 0 && roll < 9:
				r.Shuffle(len(waiting), func(i, j int) { waiting[i], waiting[j] = waiting[j], waiting[i] })
				batch := waiting[:1+r.IntN(len(waiting))]
				ids := map[uint32]string{}
				for _, m := range batch {
					ids[uint32(m.index+1)] = m.thread
					m.backfilled = true
				}
				if _, err := db.SetProviderThreadIDs(ctx, account, ThreadBackfillMailbox{Path: "INBOX", UIDValidity: 1}, ids); err != nil {
					t.Fatal(err)
				}
				check(fmt.Sprintf("backfill %s", describeRandom(batch)))
			case len(written) > 0:
				m := written[r.IntN(len(written))]
				commitRandomPage(t, db, account, []store.IncomingMessage{m.incoming(account)})
				check(fmt.Sprintf("again %s", describeRandom([]*randomMessage{m})))
			}
		}
		before := lastSeq(t, db)
		if _, err := db.FinishThreadBackfill(ctx, account); err != nil {
			t.Fatal(err)
		}
		if moves := rethreads(t, db, before); len(moves) > 0 {
			t.Fatalf("trial %d: the regroup over the whole account moved %v: the writes left IDs the rule doesn't give\nmessages: %s",
				trial, moves, describeRandom(messages))
		}
		stats := randomStats(t, db, account)
		moved += len(rethreads(t, db, start))
		split += stats.split
		joined += stats.joined
		fallback += stats.fallback
	}
	t.Logf("%d histories: %d moves logged, %d messages on a gm: thread, %d joined across headers, %d without a provider thread",
		trials, moved, split, joined, fallback)
	if split == 0 || joined == 0 || fallback == 0 {
		t.Fatal("the histories no longer exercise splits, joins and rows without a provider thread")
	}
}

func commitRandomPage(t *testing.T, db *DB, account string, messages []store.IncomingMessage) {
	t.Helper()
	if _, err := db.CommitSyncPage(context.Background(), store.SyncPageCommit{AccountID: account, MailboxPath: "INBOX",
		UIDValidity: 1, Messages: messages, Cursor: store.MailboxSyncCursor{UIDValidity: 1}}, nil); err != nil {
		t.Fatal(err)
	}
}

func describeRandom(messages []*randomMessage) string {
	var out []string
	for _, m := range messages {
		sent := "-"
		if m.sent != nil {
			sent = strconv.Itoa(int(*m.sent))
		}
		out = append(out, fmt.Sprintf("#%d{%s irt=%s refs=%v %q %s sent=%s thrid=%s legacy=%v}", m.index, m.rfc, m.inReplyTo,
			m.references, m.subject, m.sender, sent, m.thread, m.legacy))
	}
	return fmt.Sprint(out)
}

// providerRuleIsPure: the account's stored thread and header IDs are threading.Assign's over its stored set (a
// Direct account: the provider thread IDs count), its thread rows are exactly its messages' threads, and its search
// documents are on their messages' threads.
func providerRuleIsPure(db *DB, account string) error {
	set, threads, headers, err := storedThreadingSet(db, account)
	if err != nil {
		return err
	}
	wantThreads, wantHeaders := threading.Assign(account, set)
	if !reflect.DeepEqual(threads, wantThreads) {
		return fmt.Errorf("stored threads %v, the rule gives %v", threads, wantThreads)
	}
	if !reflect.DeepEqual(headers, wantHeaders) {
		return fmt.Errorf("stored header IDs %v, the header rule gives %v", headers, wantHeaders)
	}
	rows, err := db.db.Query(`SELECT id FROM threads WHERE account_id = ? ORDER BY id`, account)
	if err != nil {
		return err
	}
	threadRows, err := scanStrings(rows)
	if err != nil {
		return err
	}
	var want []string
	for _, thread := range wantThreads {
		if !slices.Contains(want, thread) {
			want = append(want, thread)
		}
	}
	slices.Sort(want)
	if !slices.Equal(threadRows, want) {
		return fmt.Errorf("thread rows %v, want the messages' threads %v", threadRows, want)
	}
	rows, err = db.db.Query(`SELECT d.message_id FROM mail_search_documents d JOIN messages m ON m.id = d.message_id
        WHERE m.account_id = ? AND d.thread_id IS NOT m.thread_id`, account)
	if err != nil {
		return err
	}
	stale, err := scanStrings(rows)
	if err != nil {
		return err
	}
	if len(stale) > 0 {
		return fmt.Errorf("search documents off their messages' threads: %v", stale)
	}
	return nil
}

// storedThreadingSet is the account's messages as the rule reads them, with their stored thread and header IDs.
func storedThreadingSet(db *DB, account string) (set []threading.Message, threads, headers map[string]string, err error) {
	rows, err := db.db.Query(`SELECT id, thread_id, header_thread_id, provider_thread_id, COALESCE(sent_at, 0),
            rfc_message_id, in_reply_to, references_json, subject, from_email FROM messages WHERE account_id = ?`, account)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	threads, headers = map[string]string{}, map[string]string{}
	for rows.Next() {
		var (
			m                         threading.Message
			thread, header, provider  sql.NullString
			rfc, irt, subject, sender sql.NullString
			references                string
		)
		if err := rows.Scan(&m.Key, &thread, &header, &provider, &m.Sent, &rfc, &irt, &references, &subject, &sender); err != nil {
			return nil, nil, nil, err
		}
		m.MessageID, m.InReplyTo, m.Subject, m.Sender = rfc.String, irt.String, subject.String, sender.String
		m.References, m.ProviderThreadID = decodeReferences(references), provider.String
		set = append(set, m)
		threads[m.Key], headers[m.Key] = thread.String, header.String
	}
	return set, threads, headers, rows.Err()
}

type randomHistoryStats struct{ split, joined, fallback int }

// randomStats counts what the account ended with: messages on a gm: thread, messages whose thread isn't their header
// ID otherwise (Gmail joined them), and messages without a provider thread.
func randomStats(t *testing.T, db *DB, account string) randomHistoryStats {
	t.Helper()
	set, threads, headers, err := storedThreadingSet(db, account)
	if err != nil {
		t.Fatal(err)
	}
	var stats randomHistoryStats
	for _, m := range set {
		switch {
		case m.ProviderThreadID == "":
			stats.fallback++
		case threads[m.Key] == threading.SplitThreadID(account, m.ProviderThreadID):
			stats.split++
		case threads[m.Key] != headers[m.Key]:
			stats.joined++
		}
	}
	return stats
}

// The backfill's store side: which accounts it runs for (Direct ones, until their marker names the source generation
// they finished under), the UIDs it reads, and the rows it leaves alone.
func TestTheBackfillStoreSide(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	gmailMessage := func(uid uint32, rfc, irt, thread string, references ...string) store.IncomingMessage {
		m := threadMessage(uid, rfc, irt, references, "ann@example.com")
		m.ProviderThreadID = thread
		return m
	}
	commitThreadPage(t, db,
		gmailMessage(1, "<a@x>", "", ""),
		gmailMessage(2, "<b@x>", "<a@x>", "", "<a@x>"),
		gmailMessage(3, "<c@x>", "<b@x>", "77", "<a@x>", "<b@x>"),
		gmailMessage(5, "<e@x>", "", ""))
	if _, err := db.CommitSyncPage(ctx, store.SyncPageCommit{AccountID: threadAccount, MailboxPath: "Archive", UIDValidity: 4,
		Messages: []store.IncomingMessage{gmailMessage(9, "<z@x>", "", "")}, Cursor: store.MailboxSyncCursor{UIDValidity: 4}}, nil); err != nil {
		t.Fatal(err)
	}
	pending, mailboxes, err := db.ThreadBackfillPending(ctx, threadAccount)
	if err != nil || !pending || !reflect.DeepEqual(mailboxes, []ThreadBackfillMailbox{{"INBOX", 1}, {"Archive", 4}}) {
		t.Fatalf("pending %v, mailboxes %v, err %v", pending, mailboxes, err)
	}
	inbox := ThreadBackfillMailbox{Path: "INBOX", UIDValidity: 1}
	if uids, err := db.ThreadBackfillUIDs(ctx, threadAccount, inbox, 0, 10); err != nil || !slices.Equal(uids, []uint32{1, 2, 5}) {
		t.Fatalf("UIDs without a provider thread %v, %v", uids, err)
	}
	if uids, err := db.ThreadBackfillUIDs(ctx, threadAccount, inbox, 1, 1); err != nil || !slices.Equal(uids, []uint32{2}) {
		t.Fatalf("the next page %v, %v", uids, err)
	}
	// A batch gives a provider thread only to rows without one, and skips UIDs the store doesn't hold.
	if _, err := db.SetProviderThreadIDs(ctx, threadAccount, inbox, map[uint32]string{1: "77", 3: "88", 4: "99"}); err != nil {
		t.Fatal(err)
	}
	got := queryStrings(t, db, `SELECT rfc_message_id || '=' || COALESCE(provider_thread_id, '-') FROM messages WHERE account_id = ? ORDER BY rfc_message_id`, threadAccount)
	if want := []string{"<a@x>=77", "<b@x>=-", "<c@x>=77", "<e@x>=-", "<z@x>=-"}; !slices.Equal(got, want) {
		t.Fatalf("provider threads %v, want %v", got, want)
	}
	assertStoredIDsArePure(t, db, threadAccount)

	// Finished: the marker names the implicit source's generation (0); a source that comes back Direct at another
	// generation backfills again.
	if _, err := db.FinishThreadBackfill(ctx, threadAccount); err != nil {
		t.Fatal(err)
	}
	if pending, _, err := db.ThreadBackfillPending(ctx, threadAccount); err != nil || pending {
		t.Fatalf("after the finish: pending %v, err %v", pending, err)
	}
	mustExec(t, db.db, `INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('`+threadAccount+`', 'direct', 2, 0)`)
	if pending, _, err := db.ThreadBackfillPending(ctx, threadAccount); err != nil || !pending {
		t.Fatalf("a new Direct generation: pending %v, err %v", pending, err)
	}

	// A Sync Node account, in fallback too, never backfills.
	mustExec(t, db.db, `UPDATE account_mail_sources SET kind = 'node_backed', mode = 'fallback', node_id = 'node-1',
        logical_mailbox_id = '`+strings.Repeat("a", 43)+`', provider_identity = 'p', generation = 3 WHERE account_id = '`+threadAccount+`'`)
	if pending, _, err := db.ThreadBackfillPending(ctx, threadAccount); err != nil || pending {
		t.Fatalf("a Sync Node account: pending %v, err %v", pending, err)
	}
	if _, err := db.SetProviderThreadIDs(ctx, threadAccount, inbox, map[uint32]string{2: "77"}); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("a Sync Node account's batch: %v", err)
	}
	if _, err := db.FinishThreadBackfill(ctx, threadAccount); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("a Sync Node account's finish: %v", err)
	}
}
