package device

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// faultRecorder is Events.Fault for a test: every contained panic, by site.
type faultRecorder struct {
	mu     sync.Mutex
	faults []*safego.PanicError
}

func (r *faultRecorder) fault(p *safego.PanicError) {
	r.mu.Lock()
	r.faults = append(r.faults, p)
	r.mu.Unlock()
}

func (r *faultRecorder) sites() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	sites := make([]string, len(r.faults))
	for i, p := range r.faults {
		sites[i] = p.Site
	}
	return sites
}

// poisonPartSession is a real session whose part download panics: a message whose attachment trips a decoder.
type poisonPartSession struct{ provider.ProviderSession }

func (poisonPartSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	panic("hostile attachment")
}

// guardedEngine is a second engine on f's store and accounts whose sessions go through wrap and whose faults go to
// the recorder it returns.
func guardedEngine(t *testing.T, f *fixture, open SessionOpener) (*Engine, *faultRecorder) {
	t.Helper()
	faults := &faultRecorder{}
	events := f.events.events()
	events.Fault = faults.fault
	engine := New(Config{Store: f.store, Accounts: f.accounts, Events: events, IdleRetry: 50 * time.Millisecond, OpenSession: open})
	t.Cleanup(engine.Close)
	return engine, faults
}

// TestSyncContainsAPoisonMessage (FFI-1, ENG-5): a message whose import panics fails its page (a fault, nothing
// committed, the cursor kept) instead of ending the process; after poisonAfter panics in a row the message is skipped,
// so the rest of the mailbox comes in and later passes run clean.
func TestSyncContainsAPoisonMessage(t *testing.T) {
	inbox := []providertest.Message{
		{Raw: rawMessage("<p1@example.test>", "Bob <bob@example.test>", "Fine", "First body")},
		{Raw: attachmentMessage()},
	}
	f := newFixture(t, defaultMailboxes(inbox, nil))
	engine, faults := guardedEngine(t, f, func(ctx context.Context, account accounts.Account, credential string, xoauth2 bool) (provider.ProviderSession, error) {
		session, err := openSession(ctx, account, credential, xoauth2)
		if err != nil {
			return nil, err
		}
		return poisonPartSession{session}, nil
	})
	ctx := context.Background()
	for pass := 1; pass < poisonAfter; pass++ {
		err := engine.SyncNow(ctx, Request{AccountID: testAccount})
		if _, contained := safego.As(err); !contained {
			t.Fatalf("pass %d: SyncNow = %v, want the contained panic", pass, err)
		}
		if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'`); n != 0 {
			t.Fatalf("pass %d: %d INBOX rows committed from a page that failed", pass, n)
		}
	}
	if err := engine.SyncNow(ctx, Request{AccountID: testAccount}); err != nil {
		t.Fatalf("pass %d: SyncNow = %v, want the poison message skipped", poisonAfter, err)
	}
	if n := f.count(`SELECT count(*) FROM messages WHERE id = ?`, identity.CanonicalMessageID(testAccount, "<p1@example.test>")); n != 1 {
		t.Fatalf("the healthy message: %d rows, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM messages WHERE id = ?`, identity.CanonicalMessageID(testAccount, "<attach@example.test>")); n != 0 {
		t.Fatalf("the poison message: %d rows, want it skipped", n)
	}
	sites := faults.sites()
	if len(sites) != poisonAfter {
		t.Fatalf("faults = %v, want %d", sites, poisonAfter)
	}
	for _, site := range sites {
		if site != "device sync: import message" {
			t.Fatalf("fault site %q, want the message import", site)
		}
	}
	if err := engine.SyncNow(ctx, Request{AccountID: testAccount}); err != nil {
		t.Fatalf("a pass after the skip: %v", err)
	}
	if got := len(faults.sites()); got != poisonAfter {
		t.Fatalf("faults after the skip = %d, want no more", got)
	}
}

// TestIdleWatchSurvivesAPanickingSession (FFI-1, ENG-5): an IDLE session that panics is reported as a fault and the
// watch opens a new one after its retry, so new mail still comes in.
func TestIdleWatchSurvivesAPanickingSession(t *testing.T) {
	f := newFixture(t, defaultMailboxes(nil, nil))
	var panicsLeft, opens atomic.Int32
	engine, faults := guardedEngine(t, f, func(ctx context.Context, account accounts.Account, credential string, xoauth2 bool) (provider.ProviderSession, error) {
		opens.Add(1)
		if panicsLeft.Add(-1) >= 0 {
			panic("hostile greeting")
		}
		return openSession(ctx, account, credential, xoauth2)
	})
	ctx := context.Background()
	if err := engine.SyncNow(ctx, Request{AccountID: testAccount}); err != nil {
		t.Fatal(err)
	}
	panicsLeft.Store(2)
	engine.SetIdle(true)
	defer engine.SetIdle(false)
	engine.WatchAccounts()

	f.server.Deliver("INBOX", rawMessage("<idle@example.test>", "r@example.test", "Pushed", "body"))
	id := identity.CanonicalMessageID(testAccount, "<idle@example.test>")
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && f.count(`SELECT count(*) FROM messages WHERE id = ?`, id) == 0 {
		time.Sleep(50 * time.Millisecond)
	}
	if f.count(`SELECT count(*) FROM messages WHERE id = ?`, id) != 1 {
		t.Fatalf("new mail never came in after the watch's panics (opens %d, faults %v)", opens.Load(), faults.sites())
	}
	sites := faults.sites()
	if len(sites) < 2 || sites[0] != "device: INBOX watch session" || sites[1] != "device: INBOX watch session" {
		t.Fatalf("faults = %v, want the two watch sessions that panicked", sites)
	}
}
