package sync

import (
	"context"
	"errors"
	"strconv"
	stdsync "sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// laneSession is one account's session whose shared waits hold until their
// context ends (a sibling's minute-long IDLE), and whose change watchers
// report new mail when the test delivers it.
type laneSession struct {
	scriptedSession

	mu         stdsync.Mutex
	syncs      map[string]int
	sharedWait map[string]int
	preempted  map[string]int
	openErr    error
	// idleAfterSync refuses watchers until the session's first sync, as a
	// session learns that its server has IDLE only once it has logged in.
	idleAfterSync bool
	opened        int
	watching      int
	waitErr       error
	arrive        chan struct{}
}

func newLaneSession() *laneSession {
	return &laneSession{syncs: map[string]int{}, sharedWait: map[string]int{}, preempted: map[string]int{}, arrive: make(chan struct{}, 1)}
}

func (session *laneSession) count(values map[string]int, id string) int {
	session.mu.Lock()
	defer session.mu.Unlock()
	return values[id]
}

func (session *laneSession) Synchronize(_ context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	id := request.Mailbox.Provider.ID
	for deadline := time.Now().Add(2 * time.Second); session.idleAfterSync && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		// The first page waits for the lane's first, refused, open.
		session.mu.Lock()
		opened := session.opened
		session.mu.Unlock()
		if opened > 0 {
			break
		}
	}
	session.mu.Lock()
	session.syncs[id]++
	page := session.syncs[id]
	session.mu.Unlock()
	return provider.SyncPage{
		Mailbox: request.Mailbox, ObservedUIDValidity: 17,
		NextCursor: provider.ProviderCursor(id + "-" + strconv.Itoa(page)),
		Changes:    []provider.ProviderMessageChange{upsert(request.Mailbox, strconv.Itoa(page), id+strconv.Itoa(page), id+strconv.Itoa(page), id)},
	}, nil
}

func (session *laneSession) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	id := request.Mailbox.Provider.ID
	session.mu.Lock()
	session.sharedWait[id]++
	session.mu.Unlock()
	if request.Check {
		return provider.ChangeSignal{Mailbox: request.Mailbox, Kind: provider.SignalPollDue}, nil
	}
	<-ctx.Done()
	session.mu.Lock()
	session.preempted[id]++
	session.mu.Unlock()
	return provider.ChangeSignal{}, ctx.Err()
}

func (session *laneSession) OpenChangeWatcher() (provider.ChangeWatcher, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.opened++
	if session.idleAfterSync && len(session.syncs) == 0 {
		return nil, provider.NewError(provider.TagUnsupported, provider.RetryNever, 0, nil)
	}
	if session.openErr != nil {
		return nil, session.openErr
	}
	return &laneWatcher{session: session}, nil
}

type laneWatcher struct{ session *laneSession }

func (watcher *laneWatcher) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	session := watcher.session
	session.mu.Lock()
	session.watching++
	err := session.waitErr
	session.mu.Unlock()
	defer func() {
		session.mu.Lock()
		session.watching--
		session.mu.Unlock()
	}()
	if err != nil {
		return provider.ChangeSignal{}, err
	}
	select {
	case <-ctx.Done():
		return provider.ChangeSignal{}, provider.NewError(provider.TagUnavailable, provider.RetryNever, 0, ctx.Err())
	case <-session.arrive:
		return provider.ChangeSignal{Mailbox: request.Mailbox, Kind: provider.SignalProviderChange}, nil
	}
}

func (*laneWatcher) Close() error { return nil }

func (session *laneSession) isWatching() bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.watching > 0
}

// startCaughtUp runs caught-up views of one account over session.
func startCaughtUp(t *testing.T, session *laneSession, hooks runtimeHooks, ids ...string) {
	t.Helper()
	account := testAccount(t, "10000000-0000-4000-8000-000000000501")
	logical := testLogical(t, 151)
	views := make([]provider.MailboxRef, 0, len(ids))
	for _, id := range ids {
		views = append(views, provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: id, Epoch: 1}})
	}
	store := newMultiCheckpointStore(views...)
	for _, id := range ids {
		state := store.states[id]
		state.Cursor, state.Revision, state.BaselineComplete = "caught-up", 1, true
		store.states[id] = state
	}
	owner := testSessionOwner(t, logical, session)
	workers := make([]Worker, 0, len(views))
	for _, view := range views {
		workers = append(workers, Worker{Account: account, Mailbox: view, Owner: owner})
	}
	startFirstSync(t, workers, store, hooks)
}

// INBOX IDLEs on its own connection while a sibling folder holds the
// account's connection, and new mail is synced at once: the sibling's IDLE
// is ended for INBOX's page instead of INBOX waiting it out.
func TestRuntimeInboxIdlesOnItsOwnConnectionBesideASibling(t *testing.T) {
	session := newLaneSession()
	startCaughtUp(t, session, runtimeHooks{}, "INBOX", "ARCHIVE")
	waitFor(t, func() bool {
		return session.isWatching() && session.count(session.sharedWait, "ARCHIVE") > 0
	}, "INBOX watching on its own connection while ARCHIVE holds the shared IDLE")
	sharedInboxWaits := session.count(session.sharedWait, "INBOX")
	before := session.count(session.syncs, "INBOX")

	start := time.Now()
	session.arrive <- struct{}{}
	waitFor(t, func() bool { return session.count(session.syncs, "INBOX") > before }, "INBOX's page after new mail")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("new mail took %v to sync, want about at once", elapsed)
	}
	if session.count(session.preempted, "ARCHIVE") == 0 {
		t.Fatal("INBOX's page did not end the sibling's IDLE")
	}
	waitFor(t, func() bool { return session.isWatching() }, "INBOX to watch again after its page")
	time.Sleep(50 * time.Millisecond)
	if got := session.count(session.sharedWait, "INBOX"); got != sharedInboxWaits {
		t.Fatalf("INBOX waited %d more times on the shared connection while its own watched", got-sharedInboxWaits)
	}
}

// A provider that refuses a second connection leaves INBOX on the shared
// connection, as before the lane.
func TestRuntimeInboxSharesTheConnectionWithoutALane(t *testing.T) {
	session := newLaneSession()
	session.openErr = provider.NewError(provider.TagRateLimited, provider.RetrySafe, 0, errors.New("too many connections"))
	startCaughtUp(t, session, runtimeHooks{inboxLaneRetry: time.Hour}, "INBOX")
	waitFor(t, func() bool { return session.count(session.sharedWait, "INBOX") > 0 }, "INBOX's wait on the shared connection")
	if session.isWatching() {
		t.Fatal("INBOX watched without a lane")
	}
}

// A lane whose connection fails returns INBOX to the shared connection and
// is reopened after its retry delay.
func TestRuntimeInboxLaneReopensAfterAFailure(t *testing.T) {
	session := newLaneSession()
	session.waitErr = provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, errors.New("connection reset"))
	startCaughtUp(t, session, runtimeHooks{inboxLaneRetry: 20 * time.Millisecond}, "INBOX")
	waitFor(t, func() bool { return session.count(session.sharedWait, "INBOX") > 0 }, "INBOX back on the shared connection after a lane failure")
	session.mu.Lock()
	session.waitErr = nil
	session.mu.Unlock()
	waitFor(t, func() bool { return session.isWatching() }, "the lane to reopen")
	session.mu.Lock()
	opened := session.opened
	session.mu.Unlock()
	if opened < 2 {
		t.Fatalf("watchers opened = %d, want a reopen after the failure", opened)
	}
}

// After a restart the session has not logged in yet, so it cannot tell
// whether its server has IDLE. INBOX's first page logs in; the lane opens
// right after it instead of minutes later.
func TestRuntimeInboxLaneOpensOnceTheSessionKnowsItsServer(t *testing.T) {
	session := newLaneSession()
	session.idleAfterSync = true
	startCaughtUp(t, session, runtimeHooks{}, "INBOX")
	waitFor(t, func() bool { return session.isWatching() }, "the lane to open after INBOX's first page")
}
