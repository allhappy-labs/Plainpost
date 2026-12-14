package device

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
)

// Sync priority (docs/plans/2026-11-20-sync-priority-and-health.md). One account's passes still run one at a time
// (they share the account's cursors and rows), but no longer first come, first served: the user's work goes first.
//
//   - A pass the user is waiting on (a refresh: launch, foreground, pull to refresh, Sync now) and an IDLE wake's
//     INBOX pass run at priorityUser; background passes (the periodic monitor, a BGTask, the engine's own retries),
//     a historical download and the continuation below run at priorityBackground, and so do the thread backfill's
//     store writes.
//   - A user pass that arrives while a background pass holds the account's lane makes it yield at its next page or
//     mailbox boundary (every page commits with its cursor, so nothing is lost): the user pass runs, then the
//     background pass takes the lane again and continues where its cursor is.
//   - A wait for the lane honours its context: a pull the user abandoned leaves the queue at once.
//   - A user pass does the account's quick work only: INBOX, and each other mailbox's check for new mail and changes.
//     A mailbox's long first download goes one page in, and the mail below the recent window (complete history) isn't
//     read; both are handed to a background continuation pass that starts as the user pass ends.

// priority is a pass's place in its account's lane.
type priority int

const (
	priorityBackground priority = iota
	priorityUser
)

// errYield ends a background pass's mailbox at a page boundary because a user pass is waiting for the lane.
var errYield = errors.New("device sync: yielding to the user's pass")

// lane is one account's pass lock with priorities: a waiting user pass is admitted before any background one, and a
// background holder is asked to yield (yieldWanted).
type lane struct {
	mu          sync.Mutex
	held        bool
	holder      priority
	userWaiting int
	changed     chan struct{} // closed (and replaced) whenever the lane frees or a waiter leaves
}

func newLane() *lane { return &lane{changed: make(chan struct{})} }

// acquire waits for the lane until ctx ends. The returned release must be called once.
func (l *lane) acquire(ctx context.Context, p priority) (func(), error) {
	l.mu.Lock()
	if p == priorityUser {
		l.userWaiting++
	}
	for {
		if !l.held && (p == priorityUser || l.userWaiting == 0) {
			l.held, l.holder = true, p
			if p == priorityUser {
				l.userWaiting--
			}
			l.mu.Unlock()
			var once sync.Once
			return func() { once.Do(l.release) }, nil
		}
		changed := l.changed
		l.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			l.mu.Lock()
			if p == priorityUser {
				l.userWaiting--
				l.broadcast() // a background waiter may go now
			}
			l.mu.Unlock()
			return nil, ctx.Err()
		}
		l.mu.Lock()
	}
}

func (l *lane) release() {
	l.mu.Lock()
	l.held = false
	l.broadcast()
	l.mu.Unlock()
}

func (l *lane) broadcast() {
	close(l.changed)
	l.changed = make(chan struct{})
}

// yieldWanted: the lane's background holder should let a waiting user pass go.
func (l *lane) yieldWanted() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held && l.holder == priorityBackground && l.userWaiting > 0
}

func (e *Engine) accountLane(accountID string) *lane {
	e.mu.Lock()
	defer e.mu.Unlock()
	l := e.locks[accountID]
	if l == nil {
		l = newLane()
		e.locks[accountID] = l
	}
	return l
}

// requestPriority is a request's place in the lane.
func requestPriority(request Request) priority {
	if request.background || request.Historical || request.Trigger == TriggerBackground {
		return priorityBackground
	}
	return priorityUser
}

// passLane is the lane a running pass holds, and what it handed to the continuation.
type passLane struct {
	lane     *lane
	priority priority
	release  func()
	lost     bool
	// deferred are the mailboxes a user pass left work in (a first download past its first page, history below the
	// recent window).
	deferred []string
}

// yield lets the waiting user pass go and takes the lane back after it (a background pass only). When the wait ends
// with ctx, the pass no longer holds the lane (held is false) and must write nothing more.
func (p *passLane) yield(ctx context.Context) error {
	p.release()
	release, err := p.lane.acquire(ctx, p.priority)
	if err != nil {
		p.release = func() {}
		p.lost = true
		return err
	}
	p.release = release
	return nil
}

// held: the pass still holds its lane.
func (p *passLane) held() bool { return !p.lost }

func (p *passLane) shouldYield() bool {
	return p.priority == priorityBackground && p.lane.yieldWanted()
}

func (p *passLane) deferMailbox(path string) {
	if !slices.Contains(p.deferred, path) {
		p.deferred = append(p.deferred, path)
	}
}

// continueInBackground runs a background pass of the mailboxes a user pass deferred, after it (one per account at a
// time: mailboxes deferred meanwhile join the running one's next round). A Checkpoint stops it like any pass; the
// next user pass defers the work again.
func (e *Engine) continueInBackground(accountID string, mailboxes []string) {
	if len(mailboxes) == 0 {
		return
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	pending, running := e.continuations[accountID]
	for _, m := range mailboxes {
		if !slices.Contains(pending, m) {
			pending = append(pending, m)
		}
	}
	e.continuations[accountID] = pending
	if running {
		e.mu.Unlock()
		return
	}
	e.continuing.add()
	e.mu.Unlock()
	safego.Go("device: background continuation", e.fault, func() {
		defer e.continuing.done()
		for {
			e.mu.Lock()
			next := e.continuations[accountID]
			if len(next) == 0 || e.closed || e.journalPaused {
				delete(e.continuations, accountID)
				e.mu.Unlock()
				return
			}
			e.continuations[accountID] = []string{}
			e.mu.Unlock()
			err := e.SyncNow(e.lifetime, Request{AccountID: accountID, Trigger: TriggerBackground, Mailboxes: next, background: true})
			if err != nil {
				var retrying *RetryingError
				if e.lifetime.Err() == nil && !errors.As(err, &retrying) && !errors.Is(err, ErrCheckpointed) {
					e.log("device sync: background continuation: " + err.Error())
				}
				if !errors.As(err, &retrying) {
					e.mu.Lock()
					delete(e.continuations, accountID)
					e.mu.Unlock()
					return
				}
			}
		}
	})
}

// WaitContinuations waits for the background continuations running now (tests, and a host that wants the deferred
// work done before it measures).
func (e *Engine) WaitContinuations() { e.continuing.wait() }
