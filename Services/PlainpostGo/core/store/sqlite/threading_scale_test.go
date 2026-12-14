//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The rethread step's cost on an In-Reply-To-only chain that arrives newest first (a historical sync's order): each
// row moves at most once per transaction and logs at most one change per transaction. Timing runs only with
// PLAINPOST_THREADING_TIMING=1 (lengths in PLAINPOST_THREADING_TIMING_LENGTHS, default "300,3000"); the change-count
// checks run always on a short chain.

// newestFirstChain is a chain m0 <- m1 <- ... <- m(n-1), each message naming only its parent (In-Reply-To), newest
// first.
func newestFirstChain(n int) []store.IncomingMessage {
	messages := make([]store.IncomingMessage, 0, n)
	for i := n - 1; i >= 0; i-- {
		rfc := fmt.Sprintf("<m%d@x>", i)
		irt := ""
		if i > 0 {
			irt = fmt.Sprintf("<m%d@x>", i-1)
		}
		m := threadMessage(uint32(i+1), rfc, irt, nil, "ann@example.com")
		messages = append(messages, m)
	}
	return messages
}

type chainRun struct {
	elapsed   time.Duration
	rethreads int
}

// runChain commits the chain in pages of page messages (newest first) and returns the time and the rethreaded
// changes logged; every message ends in m0's thread.
func runChain(t *testing.T, n, page int) chainRun {
	t.Helper()
	db := openStore(t, t.TempDir(), store.Writer)
	messages := newestFirstChain(n)
	start := time.Now()
	for i := 0; i < len(messages); i += page {
		commitThreadPage(t, db, messages[i:min(i+page, len(messages))]...)
	}
	run := chainRun{elapsed: time.Since(start)}
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM core_changes WHERE kind = ?`, store.ChangeRethreaded).Scan(&run.rethreads); err != nil {
		t.Fatal(err)
	}
	if got := queryStrings(t, db, `SELECT DISTINCT thread_id FROM messages WHERE account_id = ?`, threadAccount); len(got) != 1 || got[0] != thr("<m0@x>") {
		t.Fatalf("threads %v, want one: %s", got, thr("<m0@x>"))
	}
	assertStoredIDsArePure(t, db, threadAccount)
	return run
}

func TestANewestFirstChainInOnePageLogsNoMoves(t *testing.T) {
	run := runChain(t, 60, 60)
	// Every message is new in the page: its first thread isn't a move.
	if run.rethreads != 0 {
		t.Fatalf("%d rethreaded changes for one page of new messages", run.rethreads)
	}
}

func TestANewestFirstChainLogsEachMoveOncePerCommit(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	messages := newestFirstChain(40)
	// The first page holds the 30 newest; the second the 10 oldest, which moves each of the 30 once.
	commitThreadPage(t, db, messages[:30]...)
	after := lastSeq(t, db)
	commitThreadPage(t, db, messages[30:]...)
	changes := rethreads(t, db, after)
	seen := map[string]bool{}
	for _, c := range changes {
		if c.Detail == nil {
			t.Fatalf("change %d without detail", c.Seq)
		}
		if seen[c.Detail.Message] {
			t.Fatalf("%s logged twice in one commit", c.Detail.Message)
		}
		seen[c.Detail.Message] = true
		if c.Detail.To != thr("<m0@x>") {
			t.Errorf("%s to %s, want %s", c.Detail.Message, c.Detail.To, thr("<m0@x>"))
		}
		// Its committed thread before this page: the top of the 30 newest is m10, naming m9.
		if c.Detail.From == nil || *c.Detail.From != thr("<m9@x>") {
			t.Errorf("%s from %v, want %s", c.Detail.Message, c.Detail.From, thr("<m9@x>"))
		}
	}
	if len(changes) != 30 {
		t.Fatalf("%d rethreaded changes, want 30 (one per stored row)", len(changes))
	}
}

func TestThreadingNewestFirstChainTiming(t *testing.T) {
	if os.Getenv("PLAINPOST_THREADING_TIMING") != "1" {
		t.Skip("set PLAINPOST_THREADING_TIMING=1")
	}
	lengths := "300,3000"
	if value := os.Getenv("PLAINPOST_THREADING_TIMING_LENGTHS"); value != "" {
		lengths = value
	}
	for _, field := range strings.Split(lengths, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(field))
		if err != nil || n <= 0 {
			t.Fatalf("length %q", field)
		}
		for _, page := range []int{1, 50, n} {
			if page == 1 && n > 1000 {
				// A page per message moves every stored descendant in each commit, by the rule: n²/2 moves.
				continue
			}
			run := runChain(t, n, page)
			t.Logf("chain %d, pages of %d: %v, %d rethreaded changes", n, page, run.elapsed.Round(time.Millisecond), run.rethreads)
		}
		for _, list := range []int{1, 256, n} {
			if list == 1 && n > 1000 {
				continue
			}
			run := runMirrorChain(t, n, list)
			t.Logf("mirror chain %d, op lists of %d: %v, %d rethreaded changes", n, list, run.elapsed.Round(time.Millisecond), run.rethreads)
		}
	}
}

// mirrorChainOps are CommitMirroredMessage ops of the chain m0 <- ... <- m(n-1) (In-Reply-To only), newest first.
func mirrorChainOps(n int) []map[string]any {
	ops := make([]map[string]any, 0, n)
	for i := n - 1; i >= 0; i-- {
		message := mmMessage(fmt.Sprintf("msg_m%d", i))
		message["rfcMessageID"] = fmt.Sprintf("<m%d@x>", i)
		if i > 0 {
			message["inReplyTo"] = fmt.Sprintf("<m%d@x>", i-1)
		}
		ops = append(ops, mmCommit{message: message, nodeMessage: fmt.Sprintf("n%d", i),
			memberships: []map[string]any{mmMembership("INBOX", 7, int64(i+1))}}.op())
	}
	return ops
}

// runMirrorChain commits the chain through the Node mirror in op lists of list ops and returns the time and the
// rethreaded changes logged; every message ends in m0's thread.
func runMirrorChain(t *testing.T, n, list int) chainRun {
	t.Helper()
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	ops := mirrorChainOps(n)
	start := time.Now()
	for i := 0; i < len(ops); i += list {
		if _, err := mmTry(db, ops[i:min(i+list, len(ops))]...); err != nil {
			t.Fatal(err)
		}
	}
	run := chainRun{elapsed: time.Since(start)}
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM core_changes WHERE kind = ?`, store.ChangeRethreaded).Scan(&run.rethreads); err != nil {
		t.Fatal(err)
	}
	root := threading.ThreadID(mmAccount, "<m0@x>", "", nil, "", "")
	if got := queryStrings(t, db, `SELECT DISTINCT thread_id FROM messages WHERE account_id = ?`, mmAccount); len(got) != 1 || got[0] != root {
		t.Fatalf("threads %v, want one: %s", got, root)
	}
	if got := queryStrings(t, db, `SELECT id FROM threads WHERE account_id = ?`, mmAccount); len(got) != 1 || got[0] != root {
		t.Fatalf("thread rows %v", got)
	}
	if stale := queryStrings(t, db, `SELECT d.message_id FROM mail_search_documents d JOIN messages m ON m.id = d.message_id
        WHERE d.thread_id IS NOT m.thread_id`); len(stale) > 0 {
		t.Fatalf("search documents off their threads: %v", stale)
	}
	assertHeaderRuleIsPure(t, db, mmAccount)
	return run
}

// A run of mirror commits sharing one rethread step stores what one step per commit stores: the same thread and
// header IDs, thread rows and search documents, over random op lists (chains in any order, shared and missing
// parents, cycles, messages written twice, a Message-ID changed, a non-commit op in between).
func TestDeferredMirrorThreadingMatchesThreadingEachCommit(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 11))
	for trial := 0; trial < 12; trial++ {
		var lists [][]map[string]any
		var list []map[string]any
		count := 6 + r.IntN(20)
		for step := 0; step < count*2; step++ {
			i := r.IntN(count)
			message := mmMessage(fmt.Sprintf("msg_%d", i))
			rfc := fmt.Sprintf("<m%d@x>", i)
			if r.IntN(10) == 0 {
				rfc = fmt.Sprintf("<m%d-renamed@x>", i)
			}
			message["rfcMessageID"] = rfc
			if parent := r.IntN(count + 3); parent != i && r.IntN(5) > 0 {
				message["inReplyTo"] = fmt.Sprintf("<m%d@x>", parent)
				if r.IntN(3) == 0 {
					message["references"] = []string{fmt.Sprintf("<m%d@x>", r.IntN(count+3)), fmt.Sprintf("<m%d@x>", parent)}
				}
			}
			message["from"] = fmt.Sprintf("p%d@example.test", r.IntN(4))
			list = append(list, mmCommit{message: message, nodeMessage: fmt.Sprintf("n%d", i),
				memberships: []map[string]any{mmMembership("INBOX", 7, int64(i+1))}}.op())
			if r.IntN(15) == 0 {
				list = append(list, map[string]any{"kind": "RecordDesiredSeen", "messageID": fmt.Sprintf("msg_%d", r.IntN(count)), "desiredSeen": true})
			}
			if r.IntN(12) == 0 {
				lists, list = append(lists, list), nil
			}
		}
		lists = append(lists, list)
		state := func(deferred bool) []string {
			defer func(previous bool) { deferMirrorThreads = previous }(deferMirrorThreads)
			deferMirrorThreads = deferred
			db := mmOpen(t)
			mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
			for _, ops := range lists {
				if len(ops) == 0 {
					continue
				}
				if _, err := mmTry(db, ops...); err != nil {
					t.Fatalf("trial %d (deferred %v): %v", trial, deferred, err)
				}
			}
			assertHeaderRuleIsPure(t, db, mmAccount)
			out := queryStrings(t, db, `SELECT id || ' ' || thread_id || ' ' || header_thread_id FROM messages ORDER BY id`)
			// The thread rows: one per thread in use, each naming every sender of its messages. (Their participant
			// lists only ever grow, so a row a message passed through on its way keeps that message's participants;
			// one step per run passes through fewer rows, so the lists themselves can differ.)
			out = append(out, queryStrings(t, db, `SELECT id FROM threads ORDER BY id`)...)
			if missing := queryStrings(t, db, `SELECT m.id FROM messages m JOIN threads th ON th.id = m.thread_id
                WHERE instr(char(10) || th.participant_emails || char(10), char(10) || m.from_email || char(10)) = 0`); len(missing) > 0 {
				t.Fatalf("trial %d (deferred %v): thread rows without their messages' senders: %v", trial, deferred, missing)
			}
			return append(out, queryStrings(t, db, `SELECT message_id || ' ' || thread_id FROM mail_search_documents ORDER BY message_id`)...)
		}
		if each, deferred := state(false), state(true); !slices.Equal(each, deferred) {
			t.Fatalf("trial %d: per commit\n%v\ndeferred\n%v", trial, each, deferred)
		}
	}
}

// A mirror op list of new messages arriving newest first logs no move (each one's first thread isn't one), and a
// later list moves each stored row once, from its thread before the list to its last one.
func TestAMirrorOpListLogsEachMoveOnce(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	ops := mirrorChainOps(40)
	if _, err := mmTry(db, ops[:30]...); err != nil {
		t.Fatal(err)
	}
	if n := len(rethreads(t, db, 0)); n != 0 {
		t.Fatalf("%d rethreaded changes for one list of new messages", n)
	}
	after := lastSeq(t, db)
	if _, err := mmTry(db, ops[30:]...); err != nil {
		t.Fatal(err)
	}
	root := threading.ThreadID(mmAccount, "<m0@x>", "", nil, "", "")
	from := threading.ThreadID(mmAccount, "<m10@x>", "<m9@x>", nil, "", "")
	seen := map[string]bool{}
	for _, c := range rethreads(t, db, after) {
		if seen[c.Detail.Message] || c.Detail.To != root || c.Detail.From == nil || *c.Detail.From != from {
			t.Fatalf("move %+v (from %v)", c.Detail, c.Detail.From)
		}
		seen[c.Detail.Message] = true
	}
	if len(seen) != 30 {
		t.Fatalf("%d moves, want 30", len(seen))
	}
	assertHeaderRuleIsPure(t, db, mmAccount)
}
