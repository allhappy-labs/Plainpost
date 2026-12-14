package ffi

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Device views page too, end to end through the bridge: Starred, Muted and a list's Unread only load their own older
// mail from the Node's view pages.

// seedWindowedViewAccount is seedWindowedNodeAccount (159 Inbox messages and m1, a window of 100: m1 and i000…i098)
// with i010, i120, i130, i140 and i150 flagged and every message but i005, i105, i155 (and m1) seen.
func seedWindowedViewAccount(t *testing.T, w *laneWorld) {
	t.Helper()
	seedClientNodeAccount(t, w)
	account := nodetest.AccountLogical(0)
	for index := range 159 {
		id := fmt.Sprintf("i%03d", index)
		rfc := "<" + id + "@example.test>"
		var flags []string
		if !slices.Contains([]int{5, 105, 155}, index) {
			flags = append(flags, "seen")
		}
		if slices.Contains([]int{10, 120, 130, 140, 150}, index) {
			flags = append(flags, "flagged")
		}
		w.node.AddMessage(nodetest.MessageSpec{ID: id, RFCMessageID: &rfc, Logical: &account, Subject: "Report " + id,
			ReceivedAt:  nodetest.Epoch.Add(-time.Duration(index) * time.Minute),
			Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: uint32(159 - index + 1), Flags: flags}}})
	}
}

func (w *laneWorld) rowsOf(t *testing.T, query map[string]any) *api.MailboxRowsResult {
	t.Helper()
	response := w.submit(map[string]any{"kind": "MailboxRows", "query": query, "grouping": "message"})
	if !response.Ok || response.Result.MailboxRowsResult == nil {
		t.Fatalf("rows = %+v", response.Error)
	}
	return response.Result.MailboxRowsResult
}

func (w *laneWorld) loadOlderOf(t *testing.T, query map[string]any) *api.LoadOlderMailResult {
	t.Helper()
	response := w.submit(map[string]any{"kind": "LoadOlderMail", "query": query})
	if !response.Ok || response.Result.LoadOlderMailResult == nil {
		t.Fatalf("load older = %+v", response.Error)
	}
	return response.Result.LoadOlderMailResult
}

func TestLoadOlderMailPagesTheListsViewsFromTheNode(t *testing.T) {
	w := newLaneWorld(t)
	seedWindowedViewAccount(t, w)
	w.node.SetMailboxPages(true)
	w.node.SetViewPages(true)
	if response := w.submit(clientStart(false)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	db := lookup(w.handle).sync.store
	clientWaitUntil(t, "the windowed bootstrap", func() bool {
		paging, err := db.NodeOlderMailWindow(context.Background(), "acc-node")
		return err == nil && paging != nil
	})
	accounts := map[string]any{"all": false, "ids": []string{"acc-node"}}
	starred := map[string]any{"list": "flagged", "accounts": accounts, "limit": 1000}
	if rows := w.rowsOf(t, starred); len(rows.Rows) != 1 || olderState(rows.Older) != "available" {
		t.Fatalf("the window's starred: %d rows, older %s", len(rows.Rows), olderState(rows.Older))
	}
	// The Node's features come with the first step's capability read.
	if result := w.loadOlderOf(t, starred); result.Loaded != 4 || result.Older != nil {
		t.Fatalf("a starred step: loaded %d, older %s", result.Loaded, olderState(result.Older))
	}
	if rows := w.rowsOf(t, starred); len(rows.Rows) != 5 || rows.Older != nil {
		t.Fatalf("a whole starred: %d rows, older %s", len(rows.Rows), olderState(rows.Older))
	}

	muted := map[string]any{"list": "muted", "accounts": accounts, "limit": 1000,
		"accountRoots": []any{map[string]any{"accountID": "acc-node", "roots": []string{"<I125@example.test>"}}}}
	if result := w.loadOlderOf(t, muted); result.Loaded != 1 || result.Older != nil {
		t.Fatalf("a muted step: loaded %d, older %s", result.Loaded, olderState(result.Older))
	}

	unread := map[string]any{"list": "folder", "accountID": "acc-node", "path": "INBOX", "accounts": accounts, "limit": 1000, "unreadOnly": true}
	inbox := map[string]any{"list": "folder", "accountID": "acc-node", "path": "INBOX", "accounts": accounts, "limit": 1000}
	if rows := w.rowsOf(t, unread); olderState(rows.Older) != "available" {
		t.Fatalf("unread only before its step: older %s", olderState(rows.Older))
	}
	// i105 and i155, the Inbox's unread mail below the window (the starred and muted pages brought no unread mail).
	if result := w.loadOlderOf(t, unread); result.Loaded != 2 || result.Older != nil || result.Shown != nil {
		t.Fatalf("an unread-only step: loaded %d, older %s, shown %v; want no shown (a view page)", result.Loaded, olderState(result.Older), result.Shown)
	}
	if rows := w.rowsOf(t, inbox); olderState(rows.Older) != "available" || len(rows.Rows) != 100 {
		t.Fatalf("the Inbox beside its whole unread view: %d rows, older %s", len(rows.Rows), olderState(rows.Older))
	}
	split := map[string]any{"list": "split", "splitID": "important", "accounts": accounts, "limit": 1000, "unreadOnly": true,
		"triage": map[string]any{"smartInboxEnabled": false, "accounts": []any{}, "now": 1_800_000_000, "timeZone": "UTC"}}
	if result := w.loadOlderOf(t, split); result.Loaded != 0 || result.Older != nil {
		t.Fatalf("an unread-only tab over a whole unread Inbox: loaded %d, older %s", result.Loaded, olderState(result.Older))
	}
	if calls := w.node.ViewPageCalls(); calls != 3 {
		t.Fatalf("%d view pages read, want 3", calls)
	}
}

// Labels and Contact have nothing to page, even over a windowed account.
func TestLoadOlderMailOnLabelsAndContactLoadsNothing(t *testing.T) {
	w := newLaneWorld(t)
	db := lookup(w.handle).sync.store
	if err := db.SeedOlderMail(context.Background(), []sqlite.OlderMailSeed{{AccountID: "acc-seeded", Cut: 1_795_000_000}}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []map[string]any{
		{"list": "label", "labelID": "L", "accounts": map[string]any{"all": true, "ids": []string{}}, "limit": 50},
		{"list": "contact", "address": "pat@x.test", "ownAddresses": []string{"me@x.test"}, "accounts": map[string]any{"all": true, "ids": []string{}}, "limit": 50},
	} {
		if result := w.loadOlderOf(t, query); result.Loaded != 0 || result.Older != nil {
			t.Fatalf("%s: %+v", query["list"], result)
		}
	}
}

// Unread only under a Node without view pages pages its folder whole: a step may bring the list no unread row. Such a
// call reads one step, not the views' 8, so a scroll never downloads the folder unasked, and answers whether it
// brought a row the filter shows (shown), which holds the list's footer for a tap when it didn't.
func TestLoadOlderMailUnderUnreadOnlyWithoutViewPagesReadsOneStep(t *testing.T) {
	w := newLaneWorld(t)
	seedClientNodeAccount(t, w)
	account := nodetest.AccountLogical(0)
	for index := range 259 { // 260 with m1: a window of 100, then 50, 50, 50 and 10 older; only i250 (and m1) unread
		id := fmt.Sprintf("i%03d", index)
		rfc := "<" + id + "@example.test>"
		flags := []string{"seen"}
		if index == 250 {
			flags = nil
		}
		w.node.AddMessage(nodetest.MessageSpec{ID: id, RFCMessageID: &rfc, Logical: &account, Subject: "Report " + id,
			ReceivedAt:  nodetest.Epoch.Add(-time.Duration(index) * time.Minute),
			Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: uint32(259 - index + 1), Flags: flags}}})
	}
	w.node.SetMailboxPages(true)
	if response := w.submit(clientStart(false)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	db := lookup(w.handle).sync.store
	clientWaitUntil(t, "the windowed bootstrap", func() bool {
		paging, err := db.NodeOlderMailWindow(context.Background(), "acc-node")
		return err == nil && paging != nil
	})
	accounts := map[string]any{"all": false, "ids": []string{"acc-node"}}
	unread := map[string]any{"list": "folder", "accountID": "acc-node", "path": "INBOX", "accounts": accounts, "limit": 1000, "unreadOnly": true}
	for step, want := range []int64{50, 50, 50} {
		result := w.loadOlderOf(t, unread)
		if result.Loaded != want || olderState(result.Older) != "available" || result.Shown == nil || *result.Shown {
			t.Fatalf("step %d under Unread only: loaded %d, older %s, shown %v; want one page of %d and no unread row shown", step, result.Loaded, olderState(result.Older), result.Shown, want)
		}
	}
	if result := w.loadOlderOf(t, unread); result.Loaded != 10 || result.Older != nil || result.Shown == nil || !*result.Shown {
		t.Fatalf("the last step: loaded %d, older %s, shown %v; want i250 shown", result.Loaded, olderState(result.Older), result.Shown)
	}
	// The whole Inbox (no filter) never answers shown.
	inbox := map[string]any{"list": "folder", "accountID": "acc-node", "path": "INBOX", "accounts": accounts, "limit": 1000}
	if result := w.loadOlderOf(t, inbox); result.Shown != nil {
		t.Fatalf("a list without a filter answered shown %v", *result.Shown)
	}
	if calls := w.node.ViewPageCalls(); calls != 0 {
		t.Fatalf("%d view pages read from a Node without them", calls)
	}
}
