//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The store's read calls through the ABI (P4-e1): every case of the Swift store's query fixture
// (core/store/sqlite/testdata/query-fixture-expected.json, what today's SQLiteMailStore answers) through Call,
// a reader opened before its writer's file exists, a writer that starts the file over, the change log and its
// trim, and the JSON cost of a 50-row page (Spec A2: ≤ 2 ms on the Mac).

func readCall(t *testing.T, handle int64, request string) api.ResponseEnvelope {
	t.Helper()
	return decodeResponse(t, Call(handle, []byte(`{"request":`+request+`}`)))
}

func readOK(t *testing.T, handle int64, request string) api.Result {
	t.Helper()
	response := readCall(t, handle, request)
	if !response.Ok || response.Result == nil {
		t.Fatalf("%s = %+v", request, response.Error)
	}
	return *response.Result
}

// seedFixture writes the query fixture's rows into a writer core's store.
func seedFixture(t *testing.T, handle int64) {
	t.Helper()
	seed, err := os.ReadFile("../store/sqlite/testdata/query-fixture-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := lookup(handle).sync.store.ExecAppScript(context.Background(), string(seed)); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

type fixtureFilter struct {
	All bool     `json:"all"`
	IDs []string `json:"ids"`
}

func (f fixtureFilter) api() api.AccountFilter {
	return api.AccountFilter{All: f.All, Ids: nonNil(f.IDs)}
}

// withoutNulls drops null members (the ABI omits an absent member; the fixture writes null) and turns a folder
// count list back into the fixture's map.
func withoutNulls(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for key, member := range v {
			if member != nil {
				out[key] = withoutNulls(member)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = withoutNulls(item)
		}
		return out
	}
	return value
}

func TestReadsMatchSwiftStoreThroughTheABI(t *testing.T) {
	text, err := os.ReadFile("../store/sqlite/testdata/query-fixture-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		SentMailboxes []api.SentMailbox `json:"sentMailboxes"`
		Cases         []struct {
			Name  string `json:"name"`
			Op    string `json:"op"`
			Query struct {
				Kind     int             `json:"kind"`
				Path     string          `json:"path"`
				Account  string          `json:"accountID"`
				Accounts fixtureFilter   `json:"accounts"`
				Query    string          `json:"query"`
				Done     []api.DonePaths `json:"done"`
				Limit    int64           `json:"limit"`
			} `json:"query"`
			AccountID string          `json:"accountID"`
			Accounts  fixtureFilter   `json:"accounts"`
			Limit     int64           `json:"limit"`
			MessageID string          `json:"messageID"`
			Scope     fixtureFilter   `json:"scope"`
			ThreadID  string          `json:"threadID"`
			Result    json.RawMessage `json:"result"`
			Error     string          `json:"error"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	handle, _ := openCore(t, nil, Host{})
	seedFixture(t, handle)
	lists := map[int]api.MailboxQueryList{1: api.MailboxQueryListMailbox, 2: api.MailboxQueryListFolder,
		3: api.MailboxQueryListFlagged, 4: api.MailboxQueryListSent, 5: api.MailboxQueryListDone}
	ran := map[string]int{}
	for _, c := range fixture.Cases {
		query := api.MailboxQuery{List: lists[c.Query.Kind], Accounts: c.Query.Accounts.api(), Limit: c.Query.Limit,
			SentMailboxes: fixture.SentMailboxes, Done: c.Query.Done}
		if c.Query.Path != "" {
			query.Path = &c.Query.Path
		}
		if c.Query.Account != "" {
			query.AccountID = &c.Query.Account
		}
		if c.Query.Query != "" {
			query.Query = &c.Query.Query
		}
		var request api.Request
		switch c.Op {
		case "mailboxPage":
			request.MailboxPage = &api.MailboxPage{Query: query}
		case "mailboxCount":
			request.MailboxCount = &api.MailboxCount{Query: query}
		case "unreadConversationCount":
			request.UnreadCounts = &api.UnreadCounts{Path: c.Query.Path, Accounts: query.Accounts, Query: query.Query}
		case "folderUnreadCounts":
			request.FolderUnreadCounts = &api.FolderUnreadCounts{AccountID: c.AccountID}
		case "mailboxes":
			request.Mailboxes = &api.Mailboxes{Accounts: c.Accounts.api(), Limit: c.Limit}
		case "threadDetail":
			request.ThreadDetail = &api.ThreadDetail{MessageID: c.MessageID, Scope: c.Scope.api()}
		case "messageAccountID":
			request.MessageAccount = &api.MessageAccount{MessageID: c.MessageID}
		case "thread":
			request.ReadThread = &api.ReadThread{ThreadID: c.ThreadID}
		case "attachments":
			request.MessageAttachments = &api.MessageAttachments{MessageID: c.MessageID}
		default:
			continue // store-level reads the ABI doesn't expose (messageSummary, threadMessages, …)
		}
		t.Run(c.Name, func(t *testing.T) {
			raw, err := json.Marshal(api.RequestEnvelope{Request: request})
			if err != nil {
				t.Fatal(err)
			}
			response := decodeResponse(t, Call(handle, raw))
			if c.Error != "" {
				if response.Ok {
					t.Fatalf("Swift failed (%s); the core answered %+v", c.Error, response.Result)
				}
				return
			}
			if !response.Ok {
				t.Fatalf("error %+v", response.Error)
			}
			r := response.Result
			var got any
			switch {
			case r.MailboxPageResult != nil:
				got = r.MailboxPageResult.Messages
			case r.MailboxCountResult != nil:
				got = r.MailboxCountResult.Count
			case r.UnreadCountsResult != nil:
				got = r.UnreadCountsResult.Conversations
			case r.FolderUnreadCountsResult != nil:
				counts := map[string]int64{}
				for _, folder := range r.FolderUnreadCountsResult.Folders {
					counts[folder.Path] = folder.Unread
				}
				got = counts
			case r.MailboxesResult != nil:
				got = r.MailboxesResult.Mailboxes
			case r.ThreadDetailResult != nil:
				got = r.ThreadDetailResult.Messages
			case r.MessageAccountResult != nil:
				got = r.MessageAccountResult.AccountID
			case r.ReadThreadResult != nil:
				got = r.ReadThreadResult.Thread
			case r.MessageAttachmentsResult != nil:
				got = r.MessageAttachmentsResult.Attachments
			}
			var want, have any
			_ = json.Unmarshal(c.Result, &want)
			gotJSON, _ := json.Marshal(got)
			_ = json.Unmarshal(gotJSON, &have)
			if !reflect.DeepEqual(withoutNulls(want), withoutNulls(have)) {
				t.Errorf("differs from Swift:\nswift: %s\ncore:  %s", c.Result, gotJSON)
			}
		})
		ran[c.Op]++
	}
	for _, op := range []string{"mailboxPage", "mailboxCount", "unreadConversationCount", "folderUnreadCounts",
		"mailboxes", "threadDetail", "messageAccountID", "thread", "attachments"} {
		if ran[op] == 0 {
			t.Errorf("no %s case ran", op)
		}
	}
}

func TestReaderOpensTheStoreOnceTheWriterMadeIt(t *testing.T) {
	dir := t.TempDir()
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	if response := readCall(t, reader, `{"kind":"MailSources"}`); response.Ok || response.Error.Code != api.CoreErrorCodeStoreUnavailable {
		t.Fatalf("a read before the file exists = %+v", response)
	}
	if response := readCall(t, reader, `{"kind":"TrimChanges","belowSeq":1}`); response.Ok || response.Error.Code != api.CoreErrorCodeForbidden {
		t.Fatalf("a reader's trim = %+v", response)
	}

	writer, _ := openCore(t, map[string]any{"dataDir": dir}, Host{})
	seedFixture(t, writer)
	// The writer still has the file open (and writes it): the reader opens it now, read-only.
	page := readOK(t, reader, `{"kind":"MailboxPage","query":{"list":"mailbox","path":"INBOX","accounts":{"all":true,"ids":[]},"limit":3}}`)
	if n := len(page.MailboxPageResult.Messages); n != 3 {
		t.Fatalf("reader page has %d rows", n)
	}
	sources := readOK(t, reader, `{"kind":"MailSources"}`).MailSourcesResult.Sources
	if len(sources) != 2 || sources[0].AccountID != "acc-a" || sources[1].Source != "node_backed" || sources[0].Generation != 3 {
		t.Fatalf("sources = %+v", sources)
	}
	if err := lookup(writer).sync.store.ExecScript(context.Background(), `UPDATE messages SET subject = 'changed by the writer' WHERE id = 'a1'`); err != nil {
		t.Fatal(err)
	}
	detail := readOK(t, reader, `{"kind":"ThreadDetail","messageID":"a1","scope":{"all":true,"ids":[]}}`)
	if !slices.ContainsFunc(detail.ThreadDetailResult.Messages, func(m api.MessageSummary) bool { return m.Subject == "changed by the writer" }) {
		t.Fatalf("the reader doesn't see the writer's commit: %+v", detail.ThreadDetailResult.Messages)
	}

	// The writer starts the file over (another schema version): the reader reopens and reads the new, empty file.
	Close(writer)
	path := filepath.Join(dir, store.FileName)
	db, err := sqlite.Open(context.Background(), dir, store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ExecScript(context.Background(), `PRAGMA user_version = 9999`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	events := newRecorder()
	writer2, _ := openCore(t, map[string]any{"dataDir": dir}, events.host())
	_ = writer2
	events.waitFor(t, "StoreReset", func(e api.EventEnvelope) bool { return e.Event.StoreReset != nil })
	time.Sleep(fileCheckInterval)
	// The new file has no mail (a cache, wiped); the accounts' sources are user content and came over
	// (core/store/sqlite/carryover.go).
	if n := len(readOK(t, reader, `{"kind":"MailboxPage","query":{"list":"mailbox","path":"INBOX","accounts":{"all":true,"ids":[]},"limit":3}}`).MailboxPageResult.Messages); n != 0 {
		t.Fatalf("the reader still reads the old file: %d messages", n)
	}
	if n := len(readOK(t, reader, `{"kind":"MailSources"}`).MailSourcesResult.Sources); n != 2 {
		t.Fatalf("sources after the carry-over: %d", n)
	}
}

func TestChangesSinceAndTrim(t *testing.T) {
	handle, _ := openCore(t, nil, Host{})
	db := lookup(handle).sync.store
	for i := range 5 {
		if err := db.ExecScript(context.Background(), fmt.Sprintf(
			`INSERT INTO core_changes (kind, ids, created) VALUES ('removed', '["m%d"]', %f)`, i, float64(time.Now().UnixNano())/1e9)); err != nil {
			t.Fatal(err)
		}
	}
	changes := readOK(t, handle, `{"kind":"ChangesSince","seq":0,"limit":3}`).ChangesSinceResult.Changes
	if len(changes) != 3 || changes[0].Seq != 1 || changes[0].Change != "removed" || !reflect.DeepEqual(changes[2].Ids, []string{"m2"}) || changes[0].Created <= 0 {
		t.Fatalf("changes = %+v", changes)
	}
	if deleted := readOK(t, handle, `{"kind":"TrimChanges","belowSeq":4}`).TrimChangesResult.Deleted; deleted != 3 {
		t.Fatalf("trimmed %d", deleted)
	}
	rest := readOK(t, handle, `{"kind":"ChangesSince","seq":0,"limit":100}`).ChangesSinceResult.Changes
	if len(rest) != 2 || rest[0].Seq != 4 {
		t.Fatalf("after the trim: %+v", rest)
	}
	for _, bad := range []string{`{"kind":"ChangesSince","seq":-1,"limit":1}`, `{"kind":"ChangesSince","seq":0,"limit":0}`,
		`{"kind":"MailboxPage","query":{"list":"mailbox","accounts":{"all":true,"ids":[]},"limit":100001}}`,
		`{"kind":"MailboxCount","query":{"list":"muted","accounts":{"all":true,"ids":[]},"limit":1}}`,
		`{"kind":"Mailboxes","accounts":{"all":true},"limit":1}`} {
		if response := readCall(t, handle, bad); response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest {
			t.Errorf("%s = %+v", bad, response)
		}
	}
}

// historicalSyncWait bounds TestReadPageJSONCost's sync of the corpus: about a
// second idle, but many under a loaded parallel test run.
const historicalSyncWait = 3 * time.Minute

// TestReadPageJSONCost: a 50-row page through the ABI, request encoding to response bytes, within Spec A2's
// 2 ms budget, over a synced store of the spike corpus.
func TestReadPageJSONCost(t *testing.T) {
	w := newAccountWorld(t, nil)
	count := 2000
	if raceEnabled {
		count = 300 // the race detector slows the sync past the event wait
	}
	started := w.ok(w.call(fmt.Sprintf(`{"kind":"DebugStartIMAPFixture","username":"me@example.com","password":"pw","messageCount":%d}`, count)))
	fixture := started.DebugIMAPFixtureStarted
	w.vault.set("acc_me/imapPassword", "pw")
	w.vault.set("acc_me/smtpPassword", "pw")
	w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",`+
		`"servers":{"imap":{"host":%q,"port":%d,"security":"ssl"},"smtp":{"host":%q,"port":%d,"security":"implicitTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`,
		fixture.Host, fixture.Port, fixture.Host, fixture.Port)))
	// The sync's length scales with the machine's load (a parallel package run took past
	// submit's 10 s); what the test measures is the read after it, so its wait is long.
	// A pass that hits a transient failure under load answers accepted with the store part synced (the engine
	// retries it later), so the wait is on the stored count, re-asking for the sync while it is short.
	for deadline := time.Now().Add(historicalSyncWait); ; {
		w.ok(w.submitWithin(`{"kind":"HistoricalSync","accountID":"acc_me","mailbox":"INBOX"}`, historicalSyncWait))
		stored := w.ok(w.call(`{"kind":"MailboxCount","query":{"list":"mailbox","path":"INBOX","accounts":{"all":true,"ids":[]},"limit":0}}`)).MailboxCountResult.Count
		if stored == int64(count) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sync stored %d of %d messages", stored, count)
		}
	}

	request := []byte(`{"request":{"kind":"MailboxPage","query":{"list":"mailbox","path":"INBOX","accounts":{"all":false,"ids":["acc_me"]},"limit":50}}}`)
	db, release, err := lookup(w.handle).readStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	query := store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc_me"), Limit: 50}
	median := func(samples []time.Duration) time.Duration {
		sorted := slices.Clone(samples)
		slices.Sort(sorted)
		return sorted[len(sorted)/2]
	}
	// measure is one round of 200 interleaved reads (the machine's load weighs on both alike): the ABI and JSON
	// cost is the median through Call less the median of the query alone.
	var page api.ResponseEnvelope
	measure := func() (cost, call, read time.Duration) {
		calls := make([]time.Duration, 0, 200)
		queries := make([]time.Duration, 0, 200)
		for range 200 {
			start := time.Now()
			if _, err := db.MailboxPage(context.Background(), query); err != nil {
				t.Fatal(err)
			}
			queries = append(queries, time.Since(start))
			start = time.Now()
			raw := Call(w.handle, request)
			calls = append(calls, time.Since(start))
			page = decodeResponse(t, raw)
			if !page.Ok || len(page.Result.MailboxPageResult.Messages) != 50 {
				t.Fatalf("page ok = %v, error = %+v, rows = %d", page.Ok, page.Error, len(page.Result.MailboxPageResult.Messages))
			}
		}
		call, read = median(calls), median(queries)
		return call - read, call, read
	}
	// A burst of load can lift one round's medians past the budget; a real regression lifts every round's, so
	// the budget holds when any of three rounds is within it.
	best := time.Duration(1<<63 - 1)
	for round := 0; round < 3 && best > 2*time.Millisecond; round++ {
		cost, call, read := measure()
		t.Logf("P4-E1-READ 50-row MailboxPage round %d: through Call median %v, the query alone %v, ABI and JSON cost %v (budget 2 ms)", round+1, call, read, cost)
		best = min(best, cost)
		if raceEnabled {
			break
		}
	}
	if best > 2*time.Millisecond && !raceEnabled {
		t.Errorf("a 50-row page's ABI and JSON cost is %v (best round's median), over the 2 ms budget", best)
	}
	// The other list reads answer too.
	detail := w.ok(w.call(fmt.Sprintf(`{"kind":"ThreadDetail","messageID":%q,"scope":{"all":true,"ids":[]}}`,
		page.Result.MailboxPageResult.Messages[0].ID))).ThreadDetailResult
	if len(detail.Messages) == 0 || detail.Messages[0].Body == "" {
		t.Fatalf("thread detail = %+v", detail)
	}
	if n := w.ok(w.call(`{"kind":"MailboxCount","query":{"list":"mailbox","path":"INBOX","accounts":{"all":true,"ids":[]},"limit":0}}`)).MailboxCountResult.Count; n != int64(count) {
		t.Fatalf("count = %d", n)
	}
	if changes := w.ok(w.call(`{"kind":"ChangesSince","seq":0,"limit":10000}`)).ChangesSinceResult.Changes; len(changes) == 0 {
		t.Fatal("the sync logged no changes")
	}
}
