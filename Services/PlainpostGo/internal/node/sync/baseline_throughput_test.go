package sync

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// firstSyncSession is one account's provider session during a first sync:
// small views finish in one page, and a big view (any ID listed in endless)
// keeps returning pages until finish is closed. Every wait is recorded.
type firstSyncSession struct {
	scriptedSession
	endless map[string]bool
	finish  chan struct{}

	mu        sync.Mutex
	pages     map[string]int
	requests  []provider.SyncRequest
	waits     chan provider.ChangeRequest
	changeFor map[string]int
}

func newFirstSyncSession(endless ...string) *firstSyncSession {
	session := &firstSyncSession{endless: map[string]bool{}, finish: make(chan struct{}), pages: map[string]int{}, waits: make(chan provider.ChangeRequest, 64), changeFor: map[string]int{}}
	for _, id := range endless {
		session.endless[id] = true
	}
	return session
}

func (session *firstSyncSession) pageCount(id string) int {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.pages[id]
}

func (session *firstSyncSession) syncRequests(id string) []provider.SyncRequest {
	session.mu.Lock()
	defer session.mu.Unlock()
	var result []provider.SyncRequest
	for _, request := range session.requests {
		if request.Mailbox.Provider.ID == id {
			result = append(result, request)
		}
	}
	return result
}

func (session *firstSyncSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	id := request.Mailbox.Provider.ID
	more := false
	if session.endless[id] {
		select {
		case <-session.finish:
		case <-ctx.Done():
			return provider.SyncPage{}, ctx.Err()
		case <-time.After(2 * time.Millisecond):
			more = true
		}
	}
	session.mu.Lock()
	session.pages[id]++
	page := session.pages[id]
	session.requests = append(session.requests, request)
	session.mu.Unlock()
	remaining := uint32(0)
	if more {
		remaining = 5000
	}
	return provider.SyncPage{
		Mailbox:             request.Mailbox,
		ObservedUIDValidity: 17,
		NextCursor:          provider.ProviderCursor(id + "-" + strconv.Itoa(page)),
		Changes:             []provider.ProviderMessageChange{upsert(request.Mailbox, strconv.Itoa(page), id+strconv.Itoa(page), id+strconv.Itoa(page), id)},
		HasMore:             more,
		Remaining:           remaining,
	}, nil
}

// WaitForChange answers a short check at once (a change for the first
// changeFor[id] checks, nothing after) and holds a steady-state wait.
func (session *firstSyncSession) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	session.waits <- request
	if request.Check {
		session.mu.Lock()
		changed := session.changeFor[request.Mailbox.Provider.ID] > 0
		if changed {
			session.changeFor[request.Mailbox.Provider.ID]--
		}
		session.mu.Unlock()
		if changed {
			return provider.ChangeSignal{Mailbox: request.Mailbox, Kind: provider.SignalProviderChange}, nil
		}
		return provider.ChangeSignal{Mailbox: request.Mailbox, Kind: provider.SignalPollDue}, nil
	}
	// A steady-state wait ends quickly with nothing new, so a test can see
	// what the lane does next.
	select {
	case <-ctx.Done():
		return provider.ChangeSignal{}, ctx.Err()
	case <-time.After(20 * time.Millisecond):
		return provider.ChangeSignal{Mailbox: request.Mailbox, Kind: provider.SignalPollDue}, nil
	}
}

func startFirstSync(t *testing.T, workers []Worker, store runtimeStore, hooks runtimeHooks) {
	t.Helper()
	runtime, err := newRuntimeWithHooks(store, workers, nil, Options{}, hooks)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Runtime.Run() = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Runtime.Run() did not stop")
		}
	})
}

// While a big folder is on its first sync, a caught-up INBOX does not IDLE
// on the account's one connection, but it still checks for new mail now and
// then, briefly and between two of the big folder's pages, and fetches what
// it found right away. The big folder's pages keep coming meanwhile.
func TestRuntimeChecksInboxBetweenSiblingFirstSyncPages(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000091")
	logical := testLogical(t, 91)
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ARCHIVE", Epoch: 1}}
	session := newFirstSyncSession("ARCHIVE")
	session.changeFor["INBOX"] = 1
	owner := testSessionOwner(t, logical, session)
	store := newMultiCheckpointStore(inbox, archive)
	startFirstSync(t, []Worker{{Account: account, Mailbox: inbox, Owner: owner}, {Account: account, Mailbox: archive, Owner: owner}}, store, runtimeHooks{baselineCheckInterval: 20 * time.Millisecond})

	deadline := time.After(5 * time.Second)
	checks := 0
	for checks < 3 {
		select {
		case request := <-session.waits:
			if request.Mailbox != inbox || !request.Check || request.MaximumWait != baselineCheckWait {
				t.Fatalf("wait during the first sync = %s for %v, want only INBOX checks of %v", request.Mailbox.Provider.ID, request.MaximumWait, baselineCheckWait)
			}
			checks++
		case <-deadline:
			t.Fatalf("INBOX made %d checks during its sibling's first sync, want 3", checks)
		}
	}
	if requests := session.syncRequests("INBOX"); len(requests) < 2 || requests[1].Mode != provider.SyncIncremental {
		t.Fatalf("INBOX syncs = %#v, want its baseline and then the change its check found", requests)
	}
	before := session.pageCount("ARCHIVE")
	waitFor(t, func() bool { return session.pageCount("ARCHIVE") > before+3 }, "the big folder's pages to continue between checks")

	close(session.finish)
	deadline = time.After(5 * time.Second)
	for {
		select {
		case request := <-session.waits:
			if request.MaximumWait == time.Minute {
				return
			}
		case <-deadline:
			t.Fatal("no steady-state wait after every first sync completed")
		}
	}
}

// One account's first sync keeps only its own connection busy: another
// mail account has its own connection and goes on to steady state (IDLE)
// at once instead of waiting hours for the first account's baseline.
func TestRuntimeLetsAnotherAccountIdleDuringAFirstSync(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000092")
	busyLogical := testLogical(t, 92)
	idleLogical := testLogical(t, 93)
	busy := provider.MailboxRef{Logical: busyLogical, Provider: mail.ProviderMailbox{ID: "ARCHIVE", Epoch: 1}}
	ready := provider.MailboxRef{Logical: idleLogical, Provider: mail.ProviderMailbox{ID: "SENT", Epoch: 1}}
	busySession := newFirstSyncSession("ARCHIVE")
	readySession := newFirstSyncSession()
	store := newMultiCheckpointStore(busy, ready)
	startFirstSync(t, []Worker{
		{Account: account, Mailbox: busy, Owner: testSessionOwner(t, busyLogical, busySession)},
		{Account: account, Mailbox: ready, Owner: testSessionOwner(t, idleLogical, readySession)},
	}, store, runtimeHooks{})
	select {
	case request := <-readySession.waits:
		if request.MaximumWait != time.Minute {
			t.Fatalf("other account's wait = %v, want the steady-state minute", request.MaximumWait)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("another account waited for this account's first sync before it would IDLE")
	}
	// The busy account's baseline never finished meanwhile: it only ends
	// when finish is closed.
	waitFor(t, func() bool { return busySession.pageCount("ARCHIVE") > 2 }, "the first sync to go on")
	close(busySession.finish)
}

// A mailbox whose earlier failure was recorded without a retry time (the
// one-time unblock migration leaves failure_count and last_error behind) is
// scheduled like any other: its first sync runs.
func TestRuntimeSchedulesAMailboxWithAFailureAndNoRetryTime(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000094")
	logical := testLogical(t, 94)
	all := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ALL", Epoch: 1}}
	store := newMultiCheckpointStore(all)
	state := store.states["ALL"]
	state.FailureCount = 1
	store.states["ALL"] = state
	session := newFirstSyncSession()
	startFirstSync(t, []Worker{{Account: account, Mailbox: all, Owner: testSessionOwner(t, logical, session)}}, store, runtimeHooks{})
	waitFor(t, func() bool {
		loaded, err := store.Load(context.Background(), account, logical, "ALL")
		return err == nil && loaded.BaselineComplete && loaded.FailureCount == 0
	}, "the mailbox with failure_count=1 and no next attempt to sync")
}

func waitFor(t *testing.T, condition func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// After the first sync, a folder's sync of many pages (a sweep of a big
// mailbox) runs its pages back to back: no other view's IDLE is granted in
// between. INBOX is not left unwatched meanwhile: when its wait is not
// granted within the check interval, it checks briefly between two pages.
func TestRuntimeChecksInboxWhileAnotherFolderSweeps(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000096")
	logical := testLogical(t, 96)
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ARCHIVE", Epoch: 1}}
	store := newMultiCheckpointStore(inbox, archive)
	for _, id := range []string{"INBOX", "ARCHIVE"} {
		state := store.states[id]
		state.Cursor, state.Revision, state.BaselineComplete = "caught-up", 1, true
		store.states[id] = state
	}
	session := newFirstSyncSession("ARCHIVE")
	owner := testSessionOwner(t, logical, session)
	startFirstSync(t, []Worker{{Account: account, Mailbox: inbox, Owner: owner}, {Account: account, Mailbox: archive, Owner: owner}}, store, runtimeHooks{baselineCheckInterval: 20 * time.Millisecond})

	deadline := time.After(5 * time.Second)
	for checks := 0; checks < 3; {
		select {
		case request := <-session.waits:
			// Before the sweep's first page holds the lane, INBOX may
			// still get an ordinary wait.
			if !request.Check && session.pageCount("ARCHIVE") > 0 {
				t.Fatalf("wait during the sweep = %s check=%t, want only INBOX checks", request.Mailbox.Provider.ID, request.Check)
			}
			if request.Check {
				checks++
			}
		case <-deadline:
			t.Fatal("INBOX did not check for new mail while another folder swept")
		}
	}
	before := session.pageCount("ARCHIVE")
	waitFor(t, func() bool { return session.pageCount("ARCHIVE") > before+3 }, "the sweep to go on between checks")
	close(session.finish)
	deadline = time.After(5 * time.Second)
	for {
		select {
		case request := <-session.waits:
			if !request.Check {
				return
			}
		case <-deadline:
			t.Fatal("no steady-state wait after the sweep finished")
		}
	}
}
