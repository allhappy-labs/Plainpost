package ffi

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/jobs"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// remindersCore is a writer whose loops are stopped, its reminders clock moved by the test.
type remindersCore struct {
	c      *core
	events *recorder
	mu     sync.Mutex
	now    time.Time
}

func newRemindersCore(t *testing.T) *remindersCore {
	t.Helper()
	events := newRecorder()
	handle, _ := openIntentCore(t, "", events)
	r := &remindersCore{c: lookup(handle), events: events, now: time.Now()}
	<-r.c.stopLoops()
	previous := remindersNow
	remindersNow = func() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.now }
	t.Cleanup(func() { remindersNow = previous })
	return r
}

func (r *remindersCore) advance(d time.Duration) { r.mu.Lock(); r.now = r.now.Add(d); r.mu.Unlock() }

func (r *remindersCore) pass() time.Duration { return r.c.remindersPass(context.Background()) }

func (r *remindersCore) emitted() [][]string {
	var out [][]string
	for _, e := range r.events.snapshot() {
		if e.Event.RemindersChanged != nil {
			out = append(out, e.Event.RemindersChanged.AccountIDs)
		}
	}
	return out
}

// The Reminders lists' refresh (reminders_changed.go): the burst policy the Mac's ReminderListsRefresher had, now the
// core's, and the event it emits.

func TestRemindersEmitAtKeepsTheRefreshersBurstPolicy(t *testing.T) {
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	at := func(s float64) time.Time { return base.Add(time.Duration(s * float64(time.Second))) }
	for _, tc := range []struct {
		name                  string
		first, last, lastEmit time.Time
		due                   bool
		want                  time.Time
	}{
		{"the debounce after the last cause", at(0), at(1), time.Time{}, false, at(3)},
		{"at most ten seconds into a burst", at(0), at(9.5), time.Time{}, false, at(10)},
		{"store-driven: thirty seconds after the last event", at(0), at(0), at(-5), false, at(25)},
		{"a reminder coming due ignores the gap", at(0), at(0), at(-5), true, at(2)},
		{"a gap long past changes nothing", at(0), at(0), at(-60), false, at(2)},
	} {
		if got := remindersEmitAt(tc.first, tc.last, tc.lastEmit, tc.due); !got.Equal(tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got.Sub(base), tc.want.Sub(base))
		}
	}
}

func TestRemindersChangedCoalescesItsCausesIntoOneEvent(t *testing.T) {
	events := newRecorder()
	handle, _ := openIntentCore(t, "", events)
	c := lookup(handle)
	<-c.stopLoops()
	var mu sync.Mutex
	now := time.Now()
	previous := remindersNow
	remindersNow = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	t.Cleanup(func() { remindersNow = previous })
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	emitted := func() [][]string {
		var out [][]string
		for _, e := range events.snapshot() {
			if e.Event.RemindersChanged != nil {
				out = append(out, e.Event.RemindersChanged.AccountIDs)
			}
		}
		return out
	}

	if wait := c.remindersPass(context.Background()); wait != 0 {
		t.Fatalf("nothing pending, pass wants %v", wait)
	}
	c.remindersChanged(false, "b")
	c.remindersChanged(false, "a", "b")
	if wait := c.remindersPass(context.Background()); wait != remindersDebounce {
		t.Fatalf("pass wants %v, want the debounce", wait)
	}
	advance(remindersDebounce)
	c.remindersPass(context.Background())
	if got := emitted(); len(got) != 1 || !slices.Equal(got[0], []string{"a", "b"}) {
		t.Fatalf("emitted %v", got)
	}

	// A store-driven cause soon after waits for the gap; a reminder coming due doesn't.
	c.remindersChanged(false, "a")
	advance(remindersDebounce)
	if wait := c.remindersPass(context.Background()); wait != remindersMinimumGap-remindersDebounce {
		t.Fatalf("pass wants %v, want the rest of the gap", wait)
	}
	c.remindersChanged(true)
	advance(remindersDebounce)
	c.remindersPass(context.Background())
	if got := emitted(); len(got) != 2 || len(got[1]) != 0 {
		t.Fatalf("emitted %v; a cause without an account is every account ([])", got)
	}
	var kinds []string
	for _, e := range events.snapshot() {
		if e.Event.RemindersChanged != nil {
			kinds = append(kinds, api.RemindersChangedKind)
		}
	}
	if len(kinds) != 2 {
		t.Fatalf("events %v", kinds)
	}
}

// Finding 5: a reminder kind's job ending, done (a Send Later sent) or failed, changes the lists; another kind's
// doesn't.
func TestRemindersChangedOnAReminderJobsEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(c *core)
		want bool
	}{
		{"a Send Later sent", func(c *core) {
			c.emitJobDone(jobs.Done{JobID: "j1", Kind: sqlite.JobKindDirectSendLater, AccountID: "a", FinishedAt: time.Now()})
		}, true},
		{"a follow-up failed", func(c *core) {
			c.emitJobFailed(jobs.Failed{JobID: "j1", Kind: sqlite.JobKindDirectFollowUp, AccountID: "a", Reason: sqlite.JobFailedRefused})
		}, true},
		{"an Undo Send sent", func(c *core) {
			c.emitJobDone(jobs.Done{JobID: "j1", Kind: sqlite.JobKindUndoSend, AccountID: "a", FinishedAt: time.Now()})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRemindersCore(t)
			tc.end(r.c)
			r.advance(remindersDebounce)
			r.pass()
			got := r.emitted()
			if tc.want && (len(got) != 1 || !slices.Equal(got[0], []string{"a"})) || !tc.want && len(got) != 0 {
				t.Fatalf("emitted %v", got)
			}
		})
	}
}

// Finding 5: a Node-held reminder (a follow-up the Node holds) reaching its due time changes the lists: the core
// emits once that time a listing showed passed, without holding a RunFor window while it waits.
func TestRemindersChangedAtANodeHeldReminderDueTime(t *testing.T) {
	r := newRemindersCore(t)
	r.c.remindersNodeListed("a", "followUp", []time.Time{r.now.Add(-time.Minute), r.now.Add(2 * time.Hour), r.now.Add(time.Hour)})
	wait := r.pass()
	if want := time.Hour + remindersNodeDueMargin; wait != want {
		t.Fatalf("pass wants %v, want the next due time and its margin, %v", wait, want)
	}
	if r.c.reminders.holds.Load() {
		t.Fatal("a wait for a Node's due time holds a RunFor window")
	}
	if len(r.emitted()) != 0 {
		t.Fatal("emitted before the due time")
	}
	r.advance(wait)
	r.pass() // the due time is a cause now (a reminder coming due: the debounce, not the gap)
	r.advance(remindersDebounce)
	r.pass()
	if got := r.emitted(); len(got) != 1 || !slices.Equal(got[0], []string{"a"}) {
		t.Fatalf("emitted %v", got)
	}
	// A later listing with nothing scheduled forgets it.
	r.c.remindersNodeListed("a", "followUp", nil)
	if wait := r.pass(); wait != 0 {
		t.Fatalf("pass wants %v with nothing due", wait)
	}
}
