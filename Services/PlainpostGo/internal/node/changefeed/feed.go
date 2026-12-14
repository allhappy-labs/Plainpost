// Package changefeed wakes in-process waiters when a Plainpost account's mail
// projection commits a new revision.
//
// The sync runtime and the client API run in the same Node process and the
// runtime holds the process-wide advisory lock, so every projection commit
// happens here: an in-process signal is enough and no PostgreSQL
// LISTEN/NOTIFY is needed. A signal carries no data; a woken waiter reads
// the committed rows itself.
package changefeed

import (
	"sync"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// closedSignal is returned wherever a waiter must not block.
var closedSignal = func() chan struct{} {
	channel := make(chan struct{})
	close(channel)
	return channel
}()

// Feed is a per-account broadcast of "a projection change committed". The
// zero value is not usable; a nil *Feed never holds a waiter.
type Feed struct {
	mu      sync.Mutex
	waiting map[identity.AccountID]chan struct{}
	done    chan struct{}
	closed  bool
}

func New() *Feed {
	return &Feed{waiting: map[identity.AccountID]chan struct{}{}, done: make(chan struct{})}
}

// Changed returns a channel closed by the account's next Notify. Take it
// before reading the projection, so a commit between the read and the wait
// is not missed.
func (feed *Feed) Changed(account identity.AccountID) <-chan struct{} {
	if feed == nil {
		return closedSignal
	}
	feed.mu.Lock()
	defer feed.mu.Unlock()
	if feed.closed {
		return closedSignal
	}
	channel, ok := feed.waiting[account]
	if !ok {
		channel = make(chan struct{})
		feed.waiting[account] = channel
	}
	return channel
}

// Notify wakes every waiter of the account. Call it only after the
// projection transaction committed.
func (feed *Feed) Notify(account identity.AccountID) {
	if feed == nil || account.IsZero() {
		return
	}
	feed.mu.Lock()
	channel, ok := feed.waiting[account]
	delete(feed.waiting, account)
	feed.mu.Unlock()
	if ok {
		close(channel)
	}
}

// Done is closed by Close: the Node is shutting down and waiters must answer.
func (feed *Feed) Done() <-chan struct{} {
	if feed == nil {
		return closedSignal
	}
	return feed.done
}

// Close releases every waiter through Done and makes later waits return at
// once. It is idempotent.
func (feed *Feed) Close() {
	if feed == nil {
		return
	}
	feed.mu.Lock()
	defer feed.mu.Unlock()
	if feed.closed {
		return
	}
	feed.closed = true
	close(feed.done)
}
