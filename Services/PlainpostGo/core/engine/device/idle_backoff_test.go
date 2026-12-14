package device

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// droppingSession is an IMAP session whose waits succeed okWaits times, then fail: a connection the server drops.
type droppingSession struct {
	provider.ProviderSession
	okWaits int
	waits   int
}

func (s *droppingSession) WaitForChange(ctx context.Context, _ provider.ChangeRequest) (provider.ChangeSignal, error) {
	s.waits++
	if s.waits > s.okWaits {
		return provider.ChangeSignal{}, errors.New("connection reset by peer")
	}
	return provider.ChangeSignal{Kind: provider.SignalPollDue}, nil
}

func (s *droppingSession) Close() error { return nil }

// idleOpens runs an INBOX watch whose sessions each get okWaits good waits before they drop, and answers the gaps
// between the first opens sessions it opened.
func idleOpens(t *testing.T, okWaits, opens int, retry time.Duration) []time.Duration {
	t.Helper()
	f := newFixtureWith(t, providertest.Options{Mailboxes: defaultMailboxes(nil, nil), Condstore: true}, nil)
	f.sync(Request{}) // the INBOX cursor a wait needs
	var (
		mu    sync.Mutex
		times []time.Time
		full  = make(chan struct{})
	)
	device := New(Config{Store: f.store, Accounts: f.accounts, Events: (&recorder{}).events(), IdleRetry: retry,
		OpenSession: func(context.Context, accounts.Account, string, bool) (provider.ProviderSession, error) {
			mu.Lock()
			defer mu.Unlock()
			times = append(times, time.Now())
			if len(times) == opens {
				close(full)
			}
			return &droppingSession{okWaits: okWaits}, nil
		}})
	t.Cleanup(device.Close)
	device.SetIdle(true)
	select {
	case <-full:
	case <-time.After(30 * time.Second):
		t.Fatal("the watch stopped opening sessions")
	}
	device.SetIdle(false)
	mu.Lock()
	defer mu.Unlock()
	gaps := make([]time.Duration, 0, opens-1)
	for i := 1; i < opens; i++ {
		gaps = append(gaps, times[i].Sub(times[i-1]))
	}
	return gaps
}

// ENG-3: a session that got past its first wait and then dropped starts the back-off over, so a long-lived watch
// whose connections the server keeps recycling reopens after IdleRetry every time, not after 5 minutes.
func TestIdleWatchBackoffStartsOverAfterASessionThatWorked(t *testing.T) {
	const retry = 50 * time.Millisecond
	// Without the reset the sixth reopen would wait 50·2^5 ms = 1.6 s.
	for i, gap := range idleOpens(t, 1, 7, retry) {
		if gap >= 8*retry {
			t.Fatalf("reopen %d waited %v after a session that worked: the back-off never started over", i+1, gap)
		}
	}
}

// Sessions that fail before their first wait ends still back off, doubling.
func TestIdleWatchBacksOffOverConsecutiveFailedSessions(t *testing.T) {
	const retry = 50 * time.Millisecond
	gaps := idleOpens(t, 0, 5, retry)
	// 50, 100, 200, 400 ms.
	if last := gaps[len(gaps)-1]; last < 8*retry {
		t.Fatalf("the fourth reopen waited %v: consecutive failures don't back off (%v)", last, gaps)
	}
}
