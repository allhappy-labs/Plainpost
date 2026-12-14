package ffi

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/wake"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The Reminders lists refresh from the core (docs/plans/2026-11-29-parity-core-design.md, section 3): the writer's
// reminders member of the wake group emits RemindersChanged when the lists (snoozed and Remind Me mail, Send Later,
// follow-ups) may have changed, so both apps read them again without a timer of their own. It was the Mac's Swift
// ReminderListsRefresher, whose burst policy it keeps (each read may go to the Node):
//   - a cause is followed by the event remindersDebounce after the last one, at most remindersLongestWait into a
//     burst that doesn't end (a long sync);
//   - store-driven causes (a Node mirror commit, a finished Direct pass, a schedule write) emit at least
//     remindersMinimumGap after the last event; a reminder coming due (JobDue) emits after the debounce whatever the
//     gap, as the Swift refresher read at once when a listed time passed.
//
// A device-held reminder's time passing reaches here as the runner's JobDue, and its job ending (a Send Later sent,
// a follow-up answered or failed) as JobDone or JobFailed. A Node-held one's time is known from the Node's listing,
// which every ScheduledMail read routed to the Node passes through: the member emits remindersNodeDueMargin after the
// next due time a listing showed, as for a device's JobDue (the Node runs it then; its return also comes as a mirror
// commit). Waits on the Node's times don't hold a RunFor window (Loop.Holds); a pending burst does.

const (
	remindersDebounce    = 2 * time.Second
	remindersLongestWait = 10 * time.Second
	remindersMinimumGap  = 30 * time.Second
	// remindersSafetyGap is the member's pass without a nudge or a wish: a backstop. A Loop's Gap is its pass interval,
	// so a zero one would pass without end.
	remindersSafetyGap = 30 * time.Minute
	// remindersNodeDueMargin is how long after a Node-held reminder's due time the lists read it (the Node's tick).
	remindersNodeDueMargin = 5 * time.Second
)

// remindersNow is the member's clock (a test moves it).
var remindersNow = time.Now

// remindersState is the coalescer's state on one core.
type remindersState struct {
	nudge wake.Signal

	mu    sync.Mutex
	added bool
	// first and last are the pending causes' first and latest times (first zero: none pending).
	first, last time.Time
	// due: a pending cause is a reminder coming due, which ignores the gap.
	due bool
	// accounts are the pending causes' accounts; any is a cause that names none (every account).
	accounts map[string]bool
	any      bool
	// lastEmit is when the last event went (zero: none yet).
	lastEmit time.Time
	// nodeDue is the next due time of a Node-held reminder, by account and schedule kind, as the latest listing of
	// that kind showed it.
	nodeDue map[remindersNodeKey]time.Time
	// holds: causes are pending (the burst's wait holds a RunFor window; a wait for a Node's due time doesn't).
	holds atomic.Bool
}

type remindersNodeKey struct{ account, kind string }

// remindersEmitAt is when pending causes emit: debounce after the last, at most longestWait after the first, and for
// store-driven ones not before minimumGap after the last event.
func remindersEmitAt(first, last, lastEmit time.Time, due bool) time.Time {
	at := last.Add(remindersDebounce)
	if longest := first.Add(remindersLongestWait); longest.Before(at) {
		at = longest
	}
	if !due && !lastEmit.IsZero() {
		if gap := lastEmit.Add(remindersMinimumGap); gap.After(at) {
			at = gap
		}
	}
	return at
}

// addRemindersMember adds the reminders member to the core's wake group, once (the writer's first startJobs).
func (c *core) addRemindersMember() {
	r := &c.reminders
	r.mu.Lock()
	added := r.added
	r.added = true
	r.mu.Unlock()
	if !added {
		c.jobs.loops.Add("reminders", wake.Loop{Nudge: &r.nudge, Gap: remindersSafetyGap, Holds: r.holds.Load}, c.remindersPass)
	}
}

// remindsKind: a job kind the Reminders lists show (a snooze, a Remind Me, a Send Later, a follow-up).
func remindsKind(kind string) bool {
	switch kind {
	case sqlite.JobKindDirectSnooze, sqlite.JobKindDirectRemind, sqlite.JobKindDirectSendLater, sqlite.JobKindDirectFollowUp:
		return true
	}
	return false
}

// remindersChanged records a cause for accounts (none: any account): due for a reminder coming due.
func (c *core) remindersChanged(due bool, accounts ...string) {
	if c.config.Role != api.CoreRoleWriter {
		return
	}
	r := &c.reminders
	r.mu.Lock()
	r.causeLocked(remindersNow(), due, accounts...)
	r.mu.Unlock()
	r.nudge.Notify()
}

func (r *remindersState) causeLocked(now time.Time, due bool, accounts ...string) {
	if r.first.IsZero() {
		r.first = now
	}
	r.last = now
	r.due = r.due || due
	if len(accounts) == 0 {
		r.any = true
	}
	for _, account := range accounts {
		if account == "" {
			r.any = true
			continue
		}
		if r.accounts == nil {
			r.accounts = map[string]bool{}
		}
		r.accounts[account] = true
	}
}

// remindersNodeListed keeps the next due time of account's Node-held reminders of kind from a listing the Node
// answered (a ScheduledMail routed to it): the lists change when the Node runs one.
func (c *core) remindersNodeListed(account, kind string, dues []time.Time) {
	if c.config.Role != api.CoreRoleWriter {
		return
	}
	r := &c.reminders
	now := remindersNow()
	var next time.Time
	for _, due := range dues {
		if due.After(now) && (next.IsZero() || due.Before(next)) {
			next = due
		}
	}
	key := remindersNodeKey{account, kind}
	r.mu.Lock()
	previous, had := r.nodeDue[key]
	switch {
	case next.IsZero():
		delete(r.nodeDue, key)
	default:
		if r.nodeDue == nil {
			r.nodeDue = map[remindersNodeKey]time.Time{}
		}
		r.nodeDue[key] = next
	}
	r.mu.Unlock()
	if !next.IsZero() && (!had || !previous.Equal(next)) {
		r.nudge.Notify() // the pass wants its next look then
	}
}

// remindersPass emits the pending causes once their time came, else asks for a pass then; a Node-held reminder's due
// time is a cause once it passed.
func (c *core) remindersPass(_ context.Context) time.Duration {
	r := &c.reminders
	now := remindersNow()
	r.mu.Lock()
	var nodeNext time.Time
	for key, due := range r.nodeDue {
		at := due.Add(remindersNodeDueMargin)
		if !now.Before(at) {
			delete(r.nodeDue, key)
			r.causeLocked(now, true, key.account)
			continue
		}
		if nodeNext.IsZero() || at.Before(nodeNext) {
			nodeNext = at
		}
	}
	untilNode := time.Duration(0)
	if !nodeNext.IsZero() {
		untilNode = nodeNext.Sub(now)
	}
	if r.first.IsZero() {
		r.holds.Store(false)
		r.mu.Unlock()
		return untilNode
	}
	at := remindersEmitAt(r.first, r.last, r.lastEmit, r.due)
	if now.Before(at) {
		r.holds.Store(true)
		r.mu.Unlock()
		if wait := at.Sub(now); untilNode == 0 || wait < untilNode {
			return wait
		}
		return untilNode
	}
	accounts := []string{}
	if !r.any {
		for account := range r.accounts {
			accounts = append(accounts, account)
		}
		sort.Strings(accounts)
	}
	r.first, r.last, r.due, r.accounts, r.any, r.lastEmit = time.Time{}, time.Time{}, false, nil, false, now
	r.holds.Store(false)
	r.mu.Unlock()
	c.emit(api.CoreEvent{RemindersChanged: &api.RemindersChanged{AccountIDs: accounts}})
	return untilNode
}
