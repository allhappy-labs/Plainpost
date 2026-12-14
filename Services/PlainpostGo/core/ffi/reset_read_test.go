//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// P5-r0a (phase 5 plan, decision 3): a writer's ResetStore cancels its running read submits before it takes the swap
// lock, so a long search holds neither the reset nor the reads queued behind it.

// seedLongSearch writes 100k Inbox messages whose senders, subjects and previews (about 6 KB a message) a list search
// for a missing word reads in full.
func seedLongSearch(t *testing.T, handle int64) {
	t.Helper()
	seed := `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 100000)
INSERT INTO messages (id, thread_id, from_email, from_display_name, subject, preview, smart_category, mailbox_path,
                      sent_at, account_id)
SELECT 'msg_' || i, 'thr_' || i, 'sender' || (i % 500) || '@example.com', 'Sender ' || (i % 500),
       'Subject ' || i || ' ' || replace(hex(zeroblob(100)), '0', 's'), replace(hex(zeroblob(3000)), '0', 'p') || i,
       'primary', 'INBOX', 1700000000 + i, 'acc_me'
FROM n;`
	if err := lookup(handle).sync.store.ExecScript(context.Background(), seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// longSearch is the Inbox list search for a word no message has: it reads all 100k messages.
const longSearch = `{"request":{"kind":"MailboxCount","query":{"list":"mailbox","path":"INBOX",` +
	`"accounts":{"all":true,"ids":[]},"limit":50,"query":"needle"}}}`

// mattnInterruptRace: a context that ends within about 100 µs of a statement's first step is lost. mattn/go-sqlite3
// (v1.14.32, SQLiteRows.Next) calls sqlite3_interrupt before the step goroutine has started the statement, and
// SQLite clears the interrupt when a statement starts on an idle connection, so the query runs to its end (seen:
// 1.26 s for a 100 µs cancel). The tests cancel 20 ms in, past that window. The cancel itself is still delivered;
// only the interrupt is lost (phase 5 plan, P5-r0a as built, for P5-S1's 50 ms cancel gate).

// waitUntil polls condition every millisecond for up to five seconds.
func waitUntil(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestResetStoreCancelsALongSearch(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 100k messages")
	}
	events := newRecorder()
	writer, _ := openCore(t, nil, events.host())
	c := lookup(writer)
	seedLongSearch(t, writer)

	// The search on its own, for scale: the bounds below mean nothing unless it runs well past them.
	started := time.Now()
	if response := decodeResponse(t, Call(writer, []byte(longSearch))); !response.Ok {
		t.Fatalf("the search = %+v", response.Error)
	}
	alone := time.Since(started)
	if alone < 100*time.Millisecond { // an idle M-series Mac runs it in ~215–245 ms, ~600 ms under -race
		t.Fatalf("the search took %v on its own: too fast to be still running when the reset comes 20 ms in", alone)
	}

	runningSubmits := func() int {
		c.sync.mu.Lock()
		defer c.sync.mu.Unlock()
		return len(c.sync.readSubmits)
	}
	Submit(writer, 7, []byte(longSearch))
	waitUntil(t, "the search to start", func() bool { return runningSubmits() == 1 })
	time.Sleep(20 * time.Millisecond) // into the query: see mattnInterruptRace

	type answer struct {
		response api.ResponseEnvelope
		took     time.Duration
	}
	resetStarted := time.Now()
	reset := make(chan answer, 1)
	go func() {
		response := callSubmitted(writer, []byte(`{"request":{"kind":"ResetStore"}}`))
		took := time.Since(resetStarted)
		var envelope api.ResponseEnvelope
		_ = json.Unmarshal(response, &envelope)
		reset <- answer{envelope, took}
	}()
	// Reads queued behind the reset, once it's under way: a submit, and a call (the iPhone's synchronous reads).
	waitUntil(t, "the reset to begin", func() bool {
		c.sync.mu.Lock()
		defer c.sync.mu.Unlock()
		return c.sync.resetGate != nil
	})
	Submit(writer, 8, []byte(`{"request":{"kind":"MailSources"}}`))
	called := make(chan answer, 1)
	go func() {
		response := Call(writer, []byte(`{"request":{"kind":"MailboxCount","query":{"list":"mailbox","path":"INBOX",`+
			`"accounts":{"all":true,"ids":[]},"limit":50}}}`))
		took := time.Since(resetStarted)
		var envelope api.ResponseEnvelope
		_ = json.Unmarshal(response, &envelope)
		called <- answer{envelope, took}
	}()
	queued := events.callResult(t, 8)
	queuedTook := time.Since(resetStarted)

	resetAnswer := <-reset
	if !resetAnswer.response.Ok {
		t.Fatalf("ResetStore = %+v", resetAnswer.response.Error)
	}
	if !queued.Ok || queued.Result == nil || queued.Result.MailSourcesResult == nil {
		t.Fatalf("the queued MailSources = %+v", queued.Error)
	}
	callAnswer := <-called
	if !callAnswer.response.Ok || callAnswer.response.Result.MailboxCountResult.Count != 0 {
		t.Fatalf("the queued MailboxCount = %+v, want 0 on the new file", callAnswer.response)
	}
	// The proof that the reset didn't wait for the search is the search's answer, not a clock (TOOL-1): a search
	// that ran to its end answers ok (a count of 0), whenever its context was cancelled; store_unavailable comes only
	// from SQLite's interrupt cutting the statement short, with the reset's cause (readFailure). The reset takes
	// swap only after the search let go of it, so the reset and the reads queued behind it didn't wait for the rest
	// of the search either.
	search := events.callResult(t, 7)
	if search.Ok || search.Error.Code != api.CoreErrorCodeStoreUnavailable {
		t.Fatalf("the cancelled search = %+v, want store_unavailable (cut short by the reset)", search)
	}
	// A clock check only where it means something: the race detector slows the reset's own work (a new file, its
	// schema) as much as the search, so its ratios are noise there. Elsewhere the reset and the queued reads end
	// well before a search that had run on would have (it was only 20 ms in).
	if !raceEnabled {
		for name, took := range map[string]time.Duration{"ResetStore": resetAnswer.took, "the queued MailSources submit": queuedTook,
			"the queued MailboxCount call": callAnswer.took} {
			if took >= alone {
				t.Errorf("%s answered %v after the reset began; the search alone takes %v", name, took, alone)
			}
		}
	}
	if n := runningSubmits(); n != 0 {
		t.Fatalf("%d read submits still registered", n)
	}
	t.Logf("search alone %v; reset %v; queued submit %v, call %v", alone, resetAnswer.took, queuedTook, callAnswer.took)
}

// A read submit the host cancels answers closed, and one that runs after a reset isn't cancelled by it.
func TestReadSubmitCancelAndResetGate(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 100k messages")
	}
	events := newRecorder()
	writer, _ := openCore(t, nil, events.host())
	c := lookup(writer)
	seedLongSearch(t, writer)
	Submit(writer, 11, []byte(longSearch))
	waitUntil(t, "the search to start", func() bool {
		c.sync.mu.Lock()
		defer c.sync.mu.Unlock()
		return len(c.sync.readSubmits) == 1
	})
	time.Sleep(20 * time.Millisecond) // into the query: see mattnInterruptRace
	started := time.Now()
	if response := decodeResponse(t, Call(writer, []byte(`{"request":{"kind":"CancelSubmit","callID":11}}`))); !response.Ok {
		t.Fatalf("CancelSubmit = %+v", response.Error)
	}
	cancelled := events.callResult(t, 11)
	if cancelled.Ok || cancelled.Error.Code != api.CoreErrorCodeClosed {
		t.Fatalf("the cancelled search = %+v, want closed", cancelled)
	}
	if took := time.Since(started); took > 100*time.Millisecond {
		t.Errorf("the cancelled search answered after %v", took)
	}
	// After a reset, the gate is shut and a new read submit runs to its end.
	if response := decodeResponse(t, callSubmitted(writer, []byte(`{"request":{"kind":"ResetStore"}}`))); !response.Ok {
		t.Fatalf("ResetStore = %+v", response.Error)
	}
	c.sync.mu.Lock()
	gate := c.sync.resetGate
	c.sync.mu.Unlock()
	if gate != nil {
		t.Fatal("the reset gate stayed open after ResetStore")
	}
	Submit(writer, 12, []byte(`{"request":{"kind":"MailSources"}}`))
	if after := events.callResult(t, 12); !after.Ok {
		t.Fatalf("MailSources after the reset = %+v", after.Error)
	}
}
