package device

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The rule's upkeep in the store (Spec A phase 5, decision 10; P5-h1a, and P5-h1b's Gmail threads): for every
// threading-v1 case and every order its messages can arrive in, the IDs the store keeps equal the pure function over
// the full set (threading.ThreadIDs; a Gmail case's messages carry their X-GM-THRID as a Gmail session gives it), and
// so do the header IDs (threading.HeaderThreadIDs), whether each message comes in a page of its own or all in one
// page. The store also leaves no thread row that no message names, keeps the search documents on the messages'
// threads, and logs a move only for a message that was stored before (with its from and to). The vectors' groupings
// are checked where the core meets them; core/provider's reader checks the pure function itself against them.

type threadingCaseMessage struct {
	Key        string `json:"key"`
	MessageID  string `json:"messageID"`
	InReplyTo  string `json:"inReplyTo"`
	References string `json:"references"`
	Subject    string `json:"subject"`
	From       string `json:"from"`
	Date       string `json:"date"`
	// A Gmail case's messages carry X-GM-THRID (gmailThreadID), as a Gmail session's do.
	GmailMessageID string `json:"gmailMessageID"`
	GmailThreadID  string `json:"gmailThreadID"`
}

func TestThreadingVectorsInEveryArrivalOrder(t *testing.T) {
	vectors, err := contracttest.Load("threading-v1", "grouping-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	ran, logged, split := 0, 0, 0
	for _, c := range vectors.Cases {
		var in struct {
			Provider string                 `json:"provider"`
			Messages []threadingCaseMessage `json:"messages"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Threads [][]string `json:"threads"`
		}
		c.DecodeExpect(t, &expect)
		if len(in.Messages) > 4 {
			t.Fatalf("[%s] %d messages: every arrival order is only tried for up to 4", c.ID, len(in.Messages))
		}
		ran++
		t.Run(c.ID, func(t *testing.T) {
			db, err := sqlite.Open(context.Background(), t.TempDir(), store.Writer)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			orders := 0
			permutations(len(in.Messages), func(order []int) {
				for _, onePage := range []bool{false, true} {
					orders++
					account := fmt.Sprintf("acc-%d", orders)
					messages := make([]store.IncomingMessage, len(in.Messages))
					for index, message := range in.Messages {
						messages[index] = vectorIncoming(t, account, index, message, in.Provider == string(provider.ProviderGmail))
					}
					commitInOrder(t, db, account, messages, order, onePage)
					want, wantHeaders := pureThreadIDs(account, messages)
					got := storedThreadIDs(t, db, account)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("order %v (one page %v): stored %v, the rule over the set gives %v", order, onePage, got, want)
					}
					if headers := storedHeaderIDs(t, db, account); !reflect.DeepEqual(headers, wantHeaders) {
						t.Fatalf("order %v (one page %v): header IDs %v, the header rule over the set gives %v", order, onePage, headers, wantHeaders)
					}
					for index, m := range messages {
						if in.Messages[index].GmailThreadID != "" && got[m.ID] == threading.SplitThreadID(account, in.Messages[index].GmailThreadID) {
							split++
						}
					}
					checkThreadRowsAndDocuments(t, db, account, want)
					moves := movesLogged(t, db, messages)
					if onePage && moves > 0 {
						t.Fatalf("order %v: one page logged %d moves of messages it inserted", order, moves)
					}
					logged += moves
					if c.Pending.Go == "" {
						if groups := groupByThread(in.Messages, messages, got); !reflect.DeepEqual(groups, expect.Threads) {
							t.Fatalf("order %v: threads %v, want %v", order, groups, expect.Threads)
						}
					}
				}
			})
		})
	}
	if ran == 0 {
		t.Fatal("no threading-v1 case ran")
	}
	if logged == 0 {
		t.Fatal("no arrival order moved a stored message: the cases no longer exercise a joined chain")
	}
	if split == 0 {
		t.Fatal("no Gmail thread took its gm: ID: the cases no longer exercise a split")
	}
}

// movesLogged counts the rethreaded entries naming one of messages, checking each carries its move.
func movesLogged(t *testing.T, db *sqlite.DB, messages []store.IncomingMessage) int {
	t.Helper()
	changes, err := db.ChangesSince(context.Background(), 0, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, change := range changes {
		if change.Kind != store.ChangeRethreaded || !slices.ContainsFunc(messages, func(m store.IncomingMessage) bool {
			return slices.Contains(change.IDs, m.ID)
		}) {
			continue
		}
		if change.Detail == nil || change.Detail.From == nil || *change.Detail.From == change.Detail.To {
			t.Fatalf("rethreaded %+v without a move", change)
		}
		count++
	}
	return count
}

// vectorIncoming is a case's message as a sync page carries it: its headers through the provider's MIME normaliser
// and the engine's conversion, at UID index+1, with its X-GM-THRID when a Gmail session reads it.
func vectorIncoming(t *testing.T, account string, index int, message threadingCaseMessage, gmail bool) store.IncomingMessage {
	t.Helper()
	var raw strings.Builder
	for _, field := range [][2]string{
		{"Message-ID", message.MessageID}, {"In-Reply-To", message.InReplyTo}, {"References", message.References},
		{"From", message.From}, {"Subject", message.Subject}, {"Date", message.Date},
	} {
		if field[1] != "" {
			raw.WriteString(field[0] + ": " + field[1] + "\r\n")
		}
	}
	raw.WriteString("To: " + testEmail + "\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello " + message.Key + "\r\n")
	normalized, err := provider.NormalizeMIMEMessage(strings.NewReader(raw.String()))
	if err != nil {
		t.Fatalf("%s: %v", message.Key, err)
	}
	kind := provider.ProviderGeneric
	if gmail {
		kind = provider.ProviderGmail
		normalized.ProviderThreadID = message.GmailThreadID
	}
	incoming := incomingMessage(account, "INBOX", "inbox", 1, uint32(index+1), &normalized)
	incoming.ProviderThreadID = gmailThreadID(kind, &normalized)
	return incoming
}

// commitInOrder stores messages in order: a page each, or one page holding them all.
func commitInOrder(t *testing.T, db *sqlite.DB, account string, messages []store.IncomingMessage, order []int, onePage bool) {
	t.Helper()
	page := func(list []store.IncomingMessage) {
		commit := store.SyncPageCommit{AccountID: account, MailboxPath: "INBOX", UIDValidity: 1, Messages: list,
			Cursor: store.MailboxSyncCursor{UIDValidity: 1}}
		if _, err := db.CommitSyncPage(context.Background(), commit, nil); err != nil {
			t.Fatal(err)
		}
	}
	if onePage {
		list := make([]store.IncomingMessage, 0, len(order))
		for _, index := range order {
			list = append(list, messages[index])
		}
		page(list)
		return
	}
	for _, index := range order {
		page([]store.IncomingMessage{messages[index]})
	}
}

// pureThreadIDs is threading.Assign over the messages as the store keeps them, by message row ID: the thread IDs and
// the header IDs.
func pureThreadIDs(account string, messages []store.IncomingMessage) (threads, headers map[string]string) {
	set := make([]threading.Message, len(messages))
	for index, m := range messages {
		set[index] = threading.Message{Key: m.ID, References: m.References, Subject: m.Subject, Sender: m.FromEmail,
			ProviderThreadID: m.ProviderThreadID}
		if m.RFCMessageID != nil {
			set[index].MessageID = *m.RFCMessageID
		}
		if m.InReplyTo != nil {
			set[index].InReplyTo = *m.InReplyTo
		}
		if m.SentAt != nil {
			set[index].Sent = *m.SentAt
		}
	}
	return threading.Assign(account, set)
}

func storedHeaderIDs(t *testing.T, db *sqlite.DB, account string) map[string]string {
	t.Helper()
	rows, err := db.DumpRows(context.Background(), `SELECT id, header_thread_id FROM messages WHERE account_id = ?`, account)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, row := range rows {
		header, _ := row["header_thread_id"].(string)
		out[row["id"].(string)] = header
	}
	return out
}

func storedThreadIDs(t *testing.T, db *sqlite.DB, account string) map[string]string {
	t.Helper()
	rows, err := db.DumpRows(context.Background(), `SELECT id, thread_id FROM messages WHERE account_id = ?`, account)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, row := range rows {
		thread, _ := row["thread_id"].(string)
		out[row["id"].(string)] = thread
	}
	return out
}

// checkThreadRowsAndDocuments: the account's thread rows are exactly its messages' threads, and every search
// document is on its message's thread.
func checkThreadRowsAndDocuments(t *testing.T, db *sqlite.DB, account string, ids map[string]string) {
	t.Helper()
	rows, err := db.DumpRows(context.Background(), `SELECT id FROM threads WHERE account_id = ? ORDER BY id`, account)
	if err != nil {
		t.Fatal(err)
	}
	var got, want []string
	for _, row := range rows {
		got = append(got, row["id"].(string))
	}
	for _, id := range ids {
		if !slices.Contains(want, id) {
			want = append(want, id)
		}
	}
	slices.Sort(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("thread rows %v, want the messages' threads %v", got, want)
	}
	stale, err := db.DumpRows(context.Background(), `SELECT d.message_id FROM mail_search_documents d JOIN messages m ON m.id = d.message_id
        WHERE m.account_id = ? AND d.thread_id IS NOT m.thread_id`, account)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) > 0 {
		t.Fatalf("search documents off their messages' threads: %v", stale)
	}
}

// groupByThread groups the case's keys by stored thread, as threading-v1's expect lists them.
func groupByThread(caseMessages []threadingCaseMessage, messages []store.IncomingMessage, ids map[string]string) [][]string {
	position := map[string]int{}
	var groups [][]string
	for index, message := range caseMessages {
		thread := ids[messages[index].ID]
		at, ok := position[thread]
		if !ok {
			at = len(groups)
			position[thread] = at
			groups = append(groups, nil)
		}
		groups[at] = append(groups[at], message.Key)
	}
	return groups
}

// permutations calls visit with every order of 0..<n (Heap's algorithm).
func permutations(n int, visit func([]int)) {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	var generate func(k int)
	generate = func(k int) {
		if k <= 1 {
			visit(append([]int(nil), order...))
			return
		}
		for i := 0; i < k; i++ {
			generate(k - 1)
			if k%2 == 0 {
				order[i], order[k-1] = order[k-1], order[i]
			} else {
				order[0], order[k-1] = order[k-1], order[0]
			}
		}
	}
	generate(n)
}

// TestTheFirstPassThreadsStoredRowsAndAnnouncesTheMoves: rows the store holds from before the header rule (here a
// broken chain kept under the formula's IDs, as ImportPending copies Swift's) get the rule's IDs when the account
// first syncs, before its mail is read, and the host hears the moves.
func TestTheFirstPassThreadsStoredRowsAndAnnouncesTheMoves(t *testing.T) {
	root := rawMessage("<root@example.test>", "Ann <ann@example.test>", "Plans", "first")
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Source: func() []byte { return root }}}, nil))
	ctx := context.Background()
	// A reply and its own reply as Swift stored them: c names only b, so the formula put c in thr(<b>).
	for _, statement := range []string{
		`INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, rfc_message_id,
            in_reply_to, references_json) VALUES ('msg_b', '` + testAccount + `', '` + threading.ThreadID(testAccount, "<b@example.test>", "<root@example.test>", []string{"<root@example.test>"}, "Re: Plans", "bob@example.test") + `',
            'bob@example.test', 'Re: Plans', 'p', 'personal', '<b@example.test>', '<root@example.test>', '["<root@example.test>"]')`,
		`INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, rfc_message_id,
            in_reply_to) VALUES ('msg_c', '` + testAccount + `', '` + threading.ThreadID(testAccount, "<c@example.test>", "<b@example.test>", nil, "Re: Plans", "ann@example.test") + `',
            'ann@example.test', 'Re: Plans', 'p', 'personal', '<c@example.test>', '<b@example.test>')`,
	} {
		if err := f.store.ExecForTest(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	rootThread := threading.ThreadID(testAccount, "<root@example.test>", "", nil, "Plans", "ann@example.test")
	var mu sync.Mutex
	var announced []int64 // MailboxChanged seqs naming no mailbox
	engine := New(Config{Store: f.store, Accounts: f.accounts, IdleRetry: 50 * time.Millisecond, Events: Events{
		MailboxChanged: func(_, mailbox string, seq int64) {
			if mailbox == "" && seq > 0 {
				mu.Lock()
				announced = append(announced, seq)
				mu.Unlock()
			}
		},
	}})
	t.Cleanup(engine.Close)
	if err := engine.SyncNow(ctx, Request{AccountID: testAccount}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"msg_b", "msg_c"} {
		if got := f.rows(`SELECT thread_id FROM messages WHERE id = ?`, id)[0]["thread_id"]; got != rootThread {
			t.Errorf("%s: thread %v, want the root's %s", id, got, rootThread)
		}
	}
	moves := f.rows(`SELECT seq, ids, detail FROM core_changes WHERE kind = 'rethreaded' ORDER BY seq`)
	if len(moves) != 1 || moves[0]["ids"] != `["msg_c"]` || !strings.Contains(moves[0]["detail"].(string), `"to":"`+rootThread+`"`) {
		t.Fatalf("rethreaded entries %v, want msg_c's move to %s", moves, rootThread)
	}
	if f.count(`SELECT count(*) FROM core_store_meta WHERE key = 'thread_pass:`+testAccount+`'`) != 1 {
		t.Fatal("the pass left no marker")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(announced, moves[0]["seq"].(int64)) {
		t.Fatalf("MailboxChanged seqs %v: none names the pass's seq %v", announced, moves[0]["seq"])
	}
}
