package ffi

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// LoadOlderMail end to end through the bridge (scroll past the window, phase 2): the host's custody, the running Node
// client's lane to nodetest's Node, the mirror's PageOlder into the writer's store, and MailboxRows' older and cut.

// seedWindowedNodeAccount puts acc-node in node mode on the lane's Node with count Inbox messages there, i0 the
// newest, a minute apart; the client keeps a window of 100 (no sync preferences row).
func seedWindowedNodeAccount(t *testing.T, w *laneWorld, count int) {
	t.Helper()
	seedClientNodeAccount(t, w) // m1, the oldest of all
	account := nodetest.AccountLogical(0)
	for index := range count {
		id := fmt.Sprintf("i%03d", index)
		rfc := "<" + id + "@example.test>"
		w.node.AddMessage(nodetest.MessageSpec{ID: id, RFCMessageID: &rfc, Logical: &account, Subject: "Report " + id,
			ReceivedAt:  nodetest.Epoch.Add(-time.Duration(index) * time.Minute),
			Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: uint32(count - index + 1)}}})
	}
}

func inboxQuery() map[string]any {
	return map[string]any{"list": "mailbox", "path": "INBOX", "accounts": map[string]any{"all": false, "ids": []string{"acc-node"}}, "limit": 1000}
}

func (w *laneWorld) inboxRows(t *testing.T) *api.MailboxRowsResult {
	t.Helper()
	response := w.submit(map[string]any{"kind": "MailboxRows", "query": inboxQuery()})
	if !response.Ok || response.Result.MailboxRowsResult == nil {
		t.Fatalf("rows = %+v", response.Error)
	}
	return response.Result.MailboxRowsResult
}

func (w *laneWorld) loadOlder(t *testing.T, force bool) *api.LoadOlderMailResult {
	t.Helper()
	request := map[string]any{"kind": "LoadOlderMail", "query": inboxQuery()}
	if force {
		request["force"] = true
	}
	response := w.submit(request)
	if !response.Ok || response.Result.LoadOlderMailResult == nil {
		t.Fatalf("load older = %+v", response.Error)
	}
	return response.Result.LoadOlderMailResult
}

func olderState(older *api.OlderMail) string {
	if older == nil {
		return "absent"
	}
	return string(older.State)
}

func TestLoadOlderMailPagesTheListsFolderFromTheNode(t *testing.T) {
	w := newLaneWorld(t)
	seedWindowedNodeAccount(t, w, 159) // 160 with m1: a window of 100, then 50 and 10 older
	w.node.SetMailboxPages(true)
	if response := w.submit(clientStart(false)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	db := lookup(w.handle).sync.store
	clientWaitUntil(t, "the windowed bootstrap", func() bool {
		paging, err := db.NodeOlderMailWindow(context.Background(), "acc-node")
		return err == nil && paging != nil
	})
	rows := w.inboxRows(t)
	if len(rows.Rows) != 100 || olderState(rows.Older) != "available" {
		t.Fatalf("the window's Inbox: %d rows, older %s", len(rows.Rows), olderState(rows.Older))
	}

	if result := w.loadOlder(t, false); result.Loaded != 50 || olderState(result.Older) != "available" {
		t.Fatalf("first step: loaded %d, older %s", result.Loaded, olderState(result.Older))
	}
	if rows := w.inboxRows(t); len(rows.Rows) != 150 || olderState(rows.Older) != "available" {
		t.Fatalf("after a page: %d rows, older %s", len(rows.Rows), olderState(rows.Older))
	}

	// The Node fails the next page: recorded, and a scroll doesn't ask again within 30 s; a tap does.
	w.node.FailRoute("/v1/mail/mailbox-page", nodetest.ProblemAnswer(nodetest.ProblemUnavailable, ""), 2) // a read is retried once
	failed := w.loadOlder(t, false)
	if failed.Loaded != 0 || olderState(failed.Older) != "failed" || failed.Older.RetryAfter == nil {
		t.Fatalf("a failed step: loaded %d, older %+v", failed.Loaded, failed.Older)
	}
	if rows := w.inboxRows(t); olderState(rows.Older) != "failed" || *rows.Older.RetryAfter != *failed.Older.RetryAfter {
		t.Fatalf("rows after a failure: older %+v", rows.Older)
	}
	asked := w.node.Count("/v1/mail/mailbox-page")
	if again := w.loadOlder(t, false); olderState(again.Older) != "failed" || w.node.Count("/v1/mail/mailbox-page") != asked {
		t.Fatalf("a scroll within the retry delay: older %s, %d more pages asked", olderState(again.Older), w.node.Count("/v1/mail/mailbox-page")-asked)
	}
	if result := w.loadOlder(t, true); result.Loaded != 10 || olderState(result.Older) != "absent" {
		t.Fatalf("a tap: loaded %d, older %s", result.Loaded, olderState(result.Older))
	}
	if rows := w.inboxRows(t); len(rows.Rows) != 160 || rows.Older != nil {
		t.Fatalf("a whole Inbox: %d rows, older %s", len(rows.Rows), olderState(rows.Older))
	}
	if result := w.loadOlder(t, false); result.Loaded != 0 || result.Older != nil {
		t.Fatalf("a whole Inbox's step: %+v", result)
	}
}

// Without a running Node client for the account's Node the step fails (recorded), as an unreachable Node does.
func TestLoadOlderMailWithoutAClientFails(t *testing.T) {
	w := newLaneWorld(t)
	db := lookup(w.handle).sync.store
	if err := db.SeedOlderMail(context.Background(), []sqlite.OlderMailSeed{{AccountID: "acc-seeded", Cut: 1_795_000_000}}); err != nil {
		t.Fatal(err)
	}
	query := map[string]any{"list": "folder", "accountID": "acc-seeded", "path": "INBOX", "accounts": map[string]any{"all": true, "ids": []string{}}, "limit": 50}
	response := w.submit(map[string]any{"kind": "LoadOlderMail", "query": query})
	if !response.Ok || olderState(response.Result.LoadOlderMailResult.Older) != "failed" {
		t.Fatalf("no client = %+v %+v", response.Error, response.Result)
	}
}

// A split tab reads up to 3 pages in one call while a page brings no row to the tab (here a tab nothing lands in),
// then answers; a tab a page brings rows to stops after that page.
func TestLoadOlderMailOfASplitTabReadsUpToThreePages(t *testing.T) {
	w := newLaneWorld(t)
	seedWindowedNodeAccount(t, w, 299) // 300: a window of 100, then 4 pages of 50
	w.node.SetMailboxPages(true)
	if response := w.submit(clientStart(false)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	db := lookup(w.handle).sync.store
	clientWaitUntil(t, "the windowed bootstrap", func() bool {
		paging, err := db.NodeOlderMailWindow(context.Background(), "acc-node")
		return err == nil && paging != nil
	})
	tab := func(split string) map[string]any {
		return map[string]any{"list": "split", "splitID": split, "accounts": map[string]any{"all": false, "ids": []string{"acc-node"}},
			"limit": 200, "triage": map[string]any{"smartInboxEnabled": false, "accounts": []any{}, "now": 1_800_000_000, "timeZone": "UTC"}}
	}
	response := w.submit(map[string]any{"kind": "LoadOlderMail", "query": tab("a-tab-nothing-lands-in")})
	if !response.Ok || response.Result.LoadOlderMailResult.Loaded != 150 || olderState(response.Result.LoadOlderMailResult.Older) != "available" {
		t.Fatalf("an empty tab = %+v %+v", response.Error, response.Result)
	}
	response = w.submit(map[string]any{"kind": "LoadOlderMail", "query": tab("important")})
	if !response.Ok || response.Result.LoadOlderMailResult.Loaded != 50 || olderState(response.Result.LoadOlderMailResult.Older) != "absent" {
		t.Fatalf("the Important tab = %+v %+v", response.Error, response.Result)
	}
}

// A second call for an account-folder whose step runs waits for it and answers its outcome.
func TestASecondOlderMailCallJoinsTheRunningStep(t *testing.T) {
	flights := &olderMailFlights{flights: map[sqlite.AccountFolder]*olderMailFlight{}}
	folder := sqlite.AccountFolder{AccountID: "a", Path: "INBOX"}
	started, release := make(chan struct{}), make(chan struct{})
	steps := 0
	first := make(chan olderMailStepResult)
	go func() {
		result, _ := flights.stepOnce(context.Background(), folder, func(context.Context) (olderMailStepResult, error) {
			steps++
			close(started)
			<-release
			return olderMailStepResult{Loaded: 7}, nil
		})
		first <- result
	}()
	<-started
	second := make(chan olderMailStepResult)
	go func() {
		result, _ := flights.stepOnce(context.Background(), folder, func(context.Context) (olderMailStepResult, error) {
			steps++
			return olderMailStepResult{Loaded: 99}, nil
		})
		second <- result
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	if a, b := <-first, <-second; a.Loaded != 7 || b.Loaded != 7 || steps != 1 {
		t.Fatalf("first %+v, second %+v, %d steps", a, b, steps)
	}
}
