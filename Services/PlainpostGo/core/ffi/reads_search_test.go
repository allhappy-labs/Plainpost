//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// P5-S1: the search requests through the ABI, beyond calls-search.json's empty-store cases: a search's hits and
// pages, a submitted search the host cancels (stops within 50 ms wherever the cancel lands, decision 3), a search a
// ResetStore cancels, and the repair pass (decision 9) by RepairSearch and at a writer's open.

// seedSearchDocuments writes n search documents over two accounts, in five-message threads, whose subjects and
// bodies all say "project": a conversations search for it reads every one. A conversation is an account's thread.
func seedSearchDocuments(t *testing.T, handle int64, n int) {
	t.Helper()
	seed := fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
INSERT INTO mail_search_documents (message_id, thread_id, account_id, sent_at, sort_date, sender, sender_email,
    sender_display_name, to_value, subject, preview, body_text, labels, mailbox_ids, mailbox_names, is_seen,
    is_flagged, is_delegated, is_deleted, is_trash, is_inbox, is_sent, has_attachments, has_documents)
SELECT 'msg_' || i, 'thr_' || (i / 5), 'acc_' || (i %% 2), 1700000000 + i, 1700000000 + i,
    'Sender ' || (i %% 500) || ' sender' || (i %% 500) || '@example.com', 'sender' || (i %% 500) || '@example.com',
    'Sender ' || (i %% 500), 'me@example.com', 'Project update ' || i, 'Preview ' || i,
    'Common project notes and a deterministic body ' || i, '', 'mb-inbox', 'Inbox', i %% 2, 0, 0, 0, 0, 1, 0, 0, 0
FROM n;`, n)
	if err := lookup(handle).sync.store.ExecScript(context.Background(), seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func searchRequest(query, mode string, limit int, cursor *string) []byte {
	request := map[string]any{"kind": "Search", "query": query, "scope": map[string]any{"accountIDs": []string{},
		"mailboxIDs": []string{}}, "mode": mode, "limit": limit, "now": 1_794_304_800.0, "timeZone": "Europe/Berlin"}
	if cursor != nil {
		request["cursor"] = *cursor
	}
	raw, _ := json.Marshal(map[string]any{"request": request})
	return raw
}

func TestSearchPagesThroughTheABI(t *testing.T) {
	writer, _ := openCore(t, nil, newRecorder().host())
	seedSearchDocuments(t, writer, 30)
	first := decodeResponse(t, Call(writer, searchRequest("project", "messages", 20, nil)))
	if !first.Ok || first.Result.SearchResult == nil {
		t.Fatalf("first page = %+v", first.Error)
	}
	page := first.Result.SearchResult
	if len(page.Hits) != 20 || page.NextCursor == nil || page.Hits[0].MessageSearchHit == nil {
		t.Fatalf("first page: %d hits, cursor %v", len(page.Hits), page.NextCursor)
	}
	second := decodeResponse(t, Call(writer, searchRequest("project", "messages", 20, page.NextCursor)))
	if !second.Ok || len(second.Result.SearchResult.Hits) != 10 || second.Result.SearchResult.NextCursor != nil {
		t.Fatalf("second page = %+v", second)
	}
	seen := map[string]bool{}
	for _, response := range []api.ResponseEnvelope{first, second} {
		for _, hit := range response.Result.SearchResult.Hits {
			if seen[hit.MessageSearchHit.MessageID] {
				t.Fatalf("%s on both pages", hit.MessageSearchHit.MessageID)
			}
			seen[hit.MessageSearchHit.MessageID] = true
		}
	}
	// A cursor from another query is stale: search_failed with the searchError.
	stale := decodeResponse(t, Call(writer, searchRequest("update", "messages", 20, page.NextCursor)))
	if stale.Ok || stale.Error.Code != api.CoreErrorCodeSearchFailed || stale.Error.SearchError == nil ||
		stale.Error.SearchError.Code != api.SearchErrorCodeSTALECURSOR {
		t.Fatalf("a cursor from another query = %+v", stale.Error)
	}
	conversations := decodeResponse(t, Call(writer, searchRequest("project", "conversations", 50, nil)))
	if !conversations.Ok || len(conversations.Result.SearchResult.Hits) != 13 ||
		conversations.Result.SearchResult.Hits[0].ConversationSearchHit == nil {
		t.Fatalf("conversations = %+v", conversations)
	}
}

// cancelBound is the promise: a cancel stops a search within 50 ms (P5-S1, decision 3).
const cancelBound = 50 * time.Millisecond

// TestCancelledSearchSubmitStopsWithin50ms: CancelSubmit at the search's start (the window mattn loses) and spread
// over its run; each answers closed within 50 ms of the cancel.
//
// What the bound measures. A stop's wall time is the product's work (the interrupt, unwinding the statement,
// answering) plus time spent waiting for a CPU, and only the first is the product's. On a machine running far more
// threads than it has cores (the contract gate beside another build, `go test -race`) the wait alone passed 50 ms
// for a stop that did ~10 ms of work, and every retry of the same point waited as long (#69). So each stop is
// charged for the CPU time the process used from the cancel to the answer reaching the host (getrusage, every
// thread): it equals the wall time on a quiet machine and doesn't grow when the process is starved. A lost
// interrupt, or a SQLite step the interrupt can't cut, still shows: the search runs on, burning CPU for seconds.
// What CPU time can't see is a stop that waits on a timer instead of working, so the stops of the cancels that
// land in the first 400 µs (the search just started, the load of the machine the only variable) must also answer
// within the bound in wall time at their median, which one descheduled thread doesn't move. The store's own gate
// (core/store/sqlite, search_cancel_test.go) keeps its wall-time bound without this layer.
func TestCancelledSearchSubmitStopsWithin50ms(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 100k search documents")
	}
	events := newRecorder()
	writer, _ := openCore(t, nil, events.host())
	c := lookup(writer)
	seedSearchDocuments(t, writer, 100_000)
	request := searchRequest("project", "conversations", 50, nil)
	started := time.Now()
	if response := decodeResponse(t, Call(writer, request)); !response.Ok {
		t.Fatalf("the search = %+v", response.Error)
	}
	alone := time.Since(started)
	if alone < 100*time.Millisecond {
		t.Fatalf("the search took %v alone: too fast to show a cancel", alone)
	}
	callID := uint64(100)
	// cancelAt cancels a fresh search after delay and returns what its stop cost: wall and CPU time from the cancel to
	// the answer reaching the host (not to this goroutine seeing it, which is the machine's scheduling). stopped is
	// false when the search finished first.
	type stop struct{ wall, cpu time.Duration }
	cancelAt := func(delay time.Duration) (stop, bool) {
		callID++
		Submit(writer, callID, request)
		end := time.Now().Add(delay)
		for time.Now().Before(end) {
		}
		cancelled := now()
		cancel, _ := json.Marshal(map[string]any{"request": map[string]any{"kind": "CancelSubmit", "callID": callID}})
		if response := decodeResponse(t, Call(writer, cancel)); !response.Ok {
			t.Fatalf("CancelSubmit = %+v", response.Error)
		}
		result := events.callResult(t, callID)
		if result.Ok {
			return stop{}, false // finished before the cancel
		}
		if result.Error.Code != api.CoreErrorCodeClosed {
			t.Fatalf("a cancel %v in = %+v, want closed", delay, result.Error)
		}
		answered := events.callResultAt(callID)
		return stop{wall: answered.wall.Sub(cancelled.wall), cpu: answered.cpu - cancelled.cpu}, true
	}
	var slowestCPU, slowestWall time.Duration
	var earlyWalls []time.Duration
	for i := range 40 {
		delay := time.Duration(i%20) * 20 * time.Microsecond
		early := i < 20
		if !early {
			delay = alone * time.Duration(i-20) / 20
		}
		first, stopped := cancelAt(delay)
		if !stopped {
			continue
		}
		slowestCPU, slowestWall = max(slowestCPU, first.cpu), max(slowestWall, first.wall)
		if early {
			earlyWalls = append(earlyWalls, first.wall)
		}
		if first.cpu <= cancelBound {
			continue
		}
		// A burst of CPU that isn't the stop's (a collection, another thread of the test binary) doesn't repeat; a stop
		// that really works this long does, every time.
		best := first.cpu
		for range 3 {
			if again, stopped := cancelAt(delay); stopped {
				best = min(best, again.cpu)
			}
		}
		if best > cancelBound {
			t.Errorf("a cancel %v in stops after %v of CPU time every time (%v wall at first), want ≤ %v", delay, best, first.wall, cancelBound)
		}
	}
	slices.Sort(earlyWalls)
	if len(earlyWalls) < 10 {
		t.Fatalf("only %d of the 20 early cancels met a running search", len(earlyWalls))
	}
	if median := earlyWalls[len(earlyWalls)/2]; median > cancelBound {
		t.Errorf("the median early cancel answers %v later, want ≤ %v", median, cancelBound)
	}
	t.Logf("search alone %v; slowest stop %v of CPU time, %v of wall time (first tries); median early cancel %v",
		alone, slowestCPU, slowestWall, earlyWalls[len(earlyWalls)/2])

	// A ResetStore during a search cancels it first (P5-r0a): the search answers store_unavailable.
	Submit(writer, 900, request)
	waitForReadSubmit(t, c)
	resetStarted := time.Now()
	if response := decodeResponse(t, callSubmitted(writer, []byte(`{"request":{"kind":"ResetStore"}}`))); !response.Ok {
		t.Fatalf("ResetStore = %+v", response.Error)
	}
	resetTook := time.Since(resetStarted)
	if search := events.callResult(t, 900); search.Ok || search.Error.Code != api.CoreErrorCodeStoreUnavailable {
		t.Fatalf("the search across a reset = %+v, want store_unavailable", search)
	}
	t.Logf("ResetStore during the search: %v", resetTook)
}

// waitForReadSubmit waits until a read submit is registered with the writer (holdStoreForRead), so a ResetStore
// cancels it rather than letting it wait for the new file.
func waitForReadSubmit(t *testing.T, c *core) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.sync.mu.Lock()
		n := len(c.sync.readSubmits)
		c.sync.mu.Unlock()
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the search submit never started")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestRepairSearchThroughTheABI: an ImportPending-shaped file (Swift's documents with a stale label, the marker
// deleted) is repaired by RepairSearch, which rewrites that row only, and again at a writer's open after a crash.
func TestRepairSearchThroughTheABI(t *testing.T) {
	events := newRecorder()
	writer, dir := openCore(t, nil, events.host())
	importPending := `
INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES ('mb-inbox', 'acc', 'Inbox', 'INBOX', '\Inbox');
INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, body_text, smart_category, labels_json,
    mailbox_path, sent_at) VALUES
    ('m1', 'acc', 't1', 'a@example.com', 'One', '', 'one', 'personal', '["Receipts"]', 'INBOX', 1700000000),
    ('m2', 'acc', 't2', 'b@example.com', 'Two', '', 'two', 'personal', '[]', 'INBOX', 1700000001);
INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
    ('acc', 'INBOX', 1, 1, 'm1'), ('acc', 'INBOX', 1, 2, 'm2');
INSERT INTO mail_search_documents (message_id, thread_id, account_id, sent_at, sort_date, sender, sender_email,
    subject, body_text, labels, mailbox_ids, mailbox_names, is_seen, is_flagged, is_delegated, is_deleted, is_trash,
    is_inbox, is_sent, has_attachments, has_documents) VALUES
    ('m1', 't1', 'acc', 1700000000, 1700000000, 'a@example.com', 'a@example.com', 'One', 'one', 'receipts',
     'mb-inbox', 'Inbox', 0, 0, 0, 0, 0, 1, 0, 0, 0),
    ('m2', 't2', 'acc', 1700000001, 1700000001, 'b@example.com', 'b@example.com', 'Two', 'two', '',
     'mb-inbox', 'Inbox', 0, 0, 0, 0, 0, 1, 0, 0, 0);
DELETE FROM core_store_meta WHERE key = 'search_repair';`
	if err := lookup(writer).sync.store.ExecScript(context.Background(), importPending); err != nil {
		t.Fatal(err)
	}
	if response := decodeResponse(t, Call(writer, []byte(`{"request":{"kind":"RepairSearch"}}`))); response.Ok ||
		response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
		t.Fatalf("RepairSearch called = %+v, want unsupported_request", response)
	}
	Submit(writer, 7, []byte(`{"request":{"kind":"RepairSearch"}}`))
	repaired := events.callResult(t, 7)
	if !repaired.Ok || repaired.Result.RepairSearchResult == nil {
		t.Fatalf("RepairSearch = %+v", repaired.Error)
	}
	if got := *repaired.Result.RepairSearchResult; !got.Done || got.Checked != 2 || got.Rewritten != 1 {
		t.Fatalf("RepairSearch = %+v, want done, 2 checked, 1 rewritten", got)
	}
	state := decodeResponse(t, Call(writer, []byte(`{"request":{"kind":"SearchIndexState"}}`)))
	if !state.Ok || state.Result.SearchIndexStateResult.State != api.SearchIndexStateResultStateReady {
		t.Fatalf("index state after the pass = %+v", state)
	}
	Submit(writer, 8, []byte(`{"request":{"kind":"RepairSearch"}}`))
	if again := events.callResult(t, 8); !again.Ok || !again.Result.RepairSearchResult.Done ||
		again.Result.RepairSearchResult.Checked != 0 {
		t.Fatalf("a second RepairSearch = %+v, want done at once", again)
	}

	// A crash between the split and RepairSearch: the next writer open runs the pass.
	if err := lookup(writer).sync.store.ExecScript(context.Background(),
		`UPDATE messages SET labels_json = '["Travel"]' WHERE id = 'm2';
         DELETE FROM core_store_meta WHERE key = 'search_repair';`); err != nil {
		t.Fatal(err)
	}
	Close(writer)
	raw, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": dir})
	reopened := Open(raw, newRecorder().host())
	if reopened <= 0 {
		t.Fatalf("reopen = %d", reopened)
	}
	defer Close(reopened)
	deadline := time.Now().Add(5 * time.Second)
	for {
		pending, err := lookup(reopened).sync.store.SearchRepairPending(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !pending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the open's pass didn't finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
	found := decodeResponse(t, Call(reopened, searchRequest("travel", "messages", 10, nil)))
	if !found.Ok || len(found.Result.SearchResult.Hits) != 1 || found.Result.SearchResult.Hits[0].MessageSearchHit.MessageID != "m2" {
		t.Fatalf("the repaired label isn't searchable: %+v", found)
	}
}

// TestWriterOpenBackfillsSearchForNodeMail: a file an older build left with Sync Node mail mirrored but not indexed
// (before 9b45c2f1a; no catch-up marker yet) is caught up by the next writer open: the repair pass writes the
// missing documents and search finds the mail.
func TestWriterOpenBackfillsSearchForNodeMail(t *testing.T) {
	writer, dir := openCore(t, nil, newRecorder().host())
	olderBuild := `
INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES ('mb-inbox', 'acc', 'Inbox', 'INBOX', '\Inbox');
INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, body_text, smart_category, labels_json,
    mailbox_path, sent_at) VALUES
    ('n1', 'acc', 't1', 'a@example.com', 'Harbour pass', '', 'harbour body', 'personal', '[]', 'INBOX', 1700000000);
INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('acc', 'INBOX', 1, 1, 'n1');
INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state) VALUES
    ('acc', 'node-1', 'n1', 'complete');
DELETE FROM core_store_meta WHERE key = 'search_backfill_node';`
	if err := lookup(writer).sync.store.ExecScript(context.Background(), olderBuild); err != nil {
		t.Fatal(err)
	}
	if before := decodeResponse(t, Call(writer, searchRequest("harbour", "messages", 10, nil))); !before.Ok ||
		len(before.Result.SearchResult.Hits) != 0 {
		t.Fatalf("before the catch-up = %+v, want no hit", before)
	}
	Close(writer)
	raw, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": dir})
	events := newRecorder()
	reopened := Open(raw, events.host())
	if reopened <= 0 {
		t.Fatalf("reopen = %d", reopened)
	}
	defer Close(reopened)
	// RepairSearch answers once the open's pass has ended.
	Submit(reopened, 9, []byte(`{"request":{"kind":"RepairSearch"}}`))
	if repaired := events.callResult(t, 9); !repaired.Ok || !repaired.Result.RepairSearchResult.Done {
		t.Fatalf("RepairSearch after the open = %+v", repaired)
	}
	found := decodeResponse(t, Call(reopened, searchRequest("harbour", "messages", 10, nil)))
	if !found.Ok || len(found.Result.SearchResult.Hits) != 1 || found.Result.SearchResult.Hits[0].MessageSearchHit.MessageID != "n1" {
		t.Fatalf("Node mail after the catch-up = %+v", found)
	}
}

// TestSearchOnAReaderCore: the Mac app's reader core answers search over the service's file (decision 4), and its
// cursor pages on the writer too (one key per file, shared by every core that opens it).
func TestSearchOnAReaderCore(t *testing.T) {
	writer, dir := openCore(t, nil, newRecorder().host())
	seedSearchDocuments(t, writer, 12)
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, newRecorder().host())
	first := decodeResponse(t, Call(reader, searchRequest("project", "messages", 5, nil)))
	if !first.Ok || len(first.Result.SearchResult.Hits) != 5 || first.Result.SearchResult.NextCursor == nil {
		t.Fatalf("the reader's search = %+v", first)
	}
	second := decodeResponse(t, Call(writer, searchRequest("project", "messages", 5, first.Result.SearchResult.NextCursor)))
	if !second.Ok || len(second.Result.SearchResult.Hits) != 5 {
		t.Fatalf("the reader's cursor on the writer = %+v", second)
	}
	suggestions := decodeResponse(t, Call(reader, []byte(`{"request":{"kind":"SearchSuggestions","query":"send",`+
		`"scope":{"accountIDs":[],"mailboxIDs":[]},"recentQueries":[]}}`)))
	if !suggestions.Ok || len(suggestions.Result.SearchSuggestionsResult.Sections) == 0 {
		t.Fatalf("the reader's suggestions = %+v", suggestions)
	}
	if response := decodeResponse(t, Call(reader, []byte(`{"request":{"kind":"RepairSearch"}}`))); response.Ok ||
		response.Error.Code != api.CoreErrorCodeForbidden {
		t.Fatalf("RepairSearch on a reader = %+v, want forbidden", response)
	}
}

// TestASearchCallIsntInterruptedByClose: a search answered by call runs on a context Close doesn't cancel (P5-S2c;
// readSpec.Uncancelled), so mattn steps its rows on the calling thread; Close waits for it, and it answers its
// page whole. A submitted search stays cancellable (TestCancelledSearchSubmitStopsWithin50ms).
func TestASearchCallIsntInterruptedByClose(t *testing.T) {
	writer, _ := openCore(t, nil, newRecorder().host())
	seedSearchDocuments(t, writer, 20_000)
	request := searchRequest("project", "conversations", 50, nil)
	started := time.Now()
	if response := decodeResponse(t, Call(writer, request)); !response.Ok {
		t.Fatalf("the search = %+v", response.Error)
	}
	alone := time.Since(started)
	answered := make(chan api.ResponseEnvelope, 1)
	go func() { answered <- decodeResponse(t, Call(writer, request)) }()
	time.Sleep(alone / 4)
	Close(writer)
	response := <-answered
	if response.Ok {
		if len(response.Result.SearchResult.Hits) != 50 {
			t.Fatalf("a page of %d hits", len(response.Result.SearchResult.Hits))
		}
		return
	}
	// The call reached the core after Close began: refused as closed, never cut short.
	if response.Error.Code != api.CoreErrorCodeClosed || response.Error.Message != "no open core has this handle" {
		t.Fatalf("the call during Close = %+v", response.Error)
	}
}
