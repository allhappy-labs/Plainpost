package sync

import (
	"context"
	"errors"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// modeRecordingSession is a laneSession that records the mode of every page.
type modeRecordingSession struct {
	*laneSession
	modesMu stdsync.Mutex
	modes   map[string][]provider.SyncMode
}

func (session *modeRecordingSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	session.modesMu.Lock()
	session.modes[request.Mailbox.Provider.ID] = append(session.modes[request.Mailbox.Provider.ID], request.Mode)
	session.modesMu.Unlock()
	return session.laneSession.Synchronize(ctx, request)
}

func (session *modeRecordingSession) reconciles(id string) int {
	session.modesMu.Lock()
	defer session.modesMu.Unlock()
	count := 0
	for _, mode := range session.modes[id] {
		if mode == provider.SyncReconcile {
			count++
		}
	}
	return count
}

// A generic IMAP server tells a caught-up mailbox of an expunge only through a
// reconcile: an incremental page reads new UIDs and changed flags, never what left.
// When the Node itself moved mail out of INBOX (a rule's move to Junk), INBOX used
// to wait for its periodic reconcile (a quiet poll deadline, then its turn behind a
// sibling's IDLE: minutes) before devices saw the message leave. RequestMailboxReconcile
// runs INBOX's reconcile now, ending the sibling's IDLE like a mutation does, whether
// INBOX watches on its own connection or shares the account's.
func TestRuntimeRequestMailboxReconcileRunsTheSourceReconcileAtOnce(t *testing.T) {
	for _, test := range []struct {
		name string
		lane bool
	}{{name: "INBOX on its own IDLE connection", lane: true}, {name: "INBOX sharing the account's connection", lane: false}} {
		t.Run(test.name, func(t *testing.T) {
			account := testAccount(t, "10000000-0000-4000-8000-000000000502")
			logical := testLogical(t, 152)
			inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
			archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ARCHIVE", Epoch: 1}}
			session := &modeRecordingSession{laneSession: newLaneSession(), modes: map[string][]provider.SyncMode{}}
			if !test.lane {
				session.openErr = provider.NewError(provider.TagRateLimited, provider.RetrySafe, 0, errors.New("too many connections"))
			}
			store := newMultiCheckpointStore(inbox, archive)
			for _, id := range []string{"INBOX", "ARCHIVE"} {
				state := store.states[id]
				state.Cursor, state.Revision, state.BaselineComplete = "caught-up", 1, true
				store.states[id] = state
			}
			owner := testSessionOwner(t, logical, session)
			runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: inbox, Owner: owner}, {Account: account, Mailbox: archive, Owner: owner}}, nil, Options{}, runtimeHooks{inboxLaneRetry: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- runtime.Run(ctx) }()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("Runtime.Run() did not stop")
				}
			})
			if test.lane {
				waitFor(t, func() bool {
					return session.isWatching() && session.count(session.sharedWait, "ARCHIVE") > 0
				}, "INBOX watching on its own connection while ARCHIVE holds the shared IDLE")
			} else {
				// One view's IDLE (whichever was granted first; here it never
				// ends by itself) holds the account's one connection, and INBOX's
				// wait or page queues behind it.
				waitFor(t, func() bool {
					return session.count(session.sharedWait, "ARCHIVE")+session.count(session.sharedWait, "INBOX") > 0
				}, "a shared IDLE")
			}
			if got := session.reconciles("INBOX"); got != 0 {
				t.Fatalf("INBOX reconciled %d times before the request", got)
			}

			wrongAccount := testAccount(t, "10000000-0000-4000-8000-000000000503")
			if runtime.RequestMailboxReconcile(wrongAccount, inbox) {
				t.Fatal("another account's request was accepted")
			}
			start := time.Now()
			if !runtime.RequestMailboxReconcile(account, inbox) {
				t.Fatal("RequestMailboxReconcile(INBOX) found no view")
			}
			waitFor(t, func() bool { return session.reconciles("INBOX") > 0 }, "INBOX's reconcile after the Node's own move")
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("INBOX's reconcile took %v, want about at once", elapsed)
			}
			if got := session.reconciles("ARCHIVE"); got != 0 {
				t.Fatalf("ARCHIVE reconciled %d times; only the source mailbox should", got)
			}
		})
	}
}

// removalSeenSession is a modeRecordingSession whose next incremental page of one mailbox reports that
// something left it (provider.SyncPage.ReconcileNeeded), once.
type removalSeenSession struct {
	*modeRecordingSession
	removalMu stdsync.Mutex
	removalIn string
}

func (session *removalSeenSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	page, err := session.modeRecordingSession.Synchronize(ctx, request)
	session.removalMu.Lock()
	if err == nil && request.Mode != provider.SyncReconcile && session.removalIn == request.Mailbox.Provider.ID {
		session.removalIn = ""
		page.ReconcileNeeded = true
	}
	session.removalMu.Unlock()
	return page, err
}

// slowCommitStore is a multiCheckpointStore whose commits take a moment, as a real page's do: long enough
// for a sibling to take the account's connection for its IDLE, if the lane lets it.
type slowCommitStore struct {
	*multiCheckpointStore
	pause atomic.Int64
}

func (store *slowCommitStore) Commit(ctx context.Context, account identity.AccountID, expected, state mail.MailboxCheckpoint, changes []provider.ProviderMessageChange, scope providerIdentityScope) (mail.CommittedProjection, error) {
	time.Sleep(time.Duration(store.pause.Load()))
	return store.multiCheckpointStore.Commit(ctx, account, expected, state, changes, scope)
}

// The page after INBOX's IDLE signal reads new mail only. When it sees that something left INBOX (another
// client archived or deleted it), the reconcile that reads the removal follows at once: the lane grants no
// IDLE between the two. Without that a sibling took the connection for its IDLE while the page was
// committed, and the reconcile queued behind it for the poll deadline while it held the view's sync turn,
// so the removal stayed on devices for that long, and a draft cleanup or a recovery that needed the view's
// checkpoint waited with it (a scheduled send's job stayed open half a minute after its message was sent).
func TestRuntimeReconcileAfterASeenRemovalIsNotQueuedBehindASiblingsIDLE(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000504")
	logical := testLogical(t, 153)
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ARCHIVE", Epoch: 1}}
	lane := newLaneSession()
	session := &removalSeenSession{modeRecordingSession: &modeRecordingSession{laneSession: lane, modes: map[string][]provider.SyncMode{}}}
	store := &slowCommitStore{multiCheckpointStore: newMultiCheckpointStore(inbox, archive)}
	for _, id := range []string{"INBOX", "ARCHIVE"} {
		state := store.states[id]
		state.Cursor, state.Revision, state.BaselineComplete = "caught-up", 1, true
		store.states[id] = state
	}
	owner := testSessionOwner(t, logical, session)
	runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: inbox, Owner: owner}, {Account: account, Mailbox: archive, Owner: owner}}, nil, Options{}, runtimeHooks{inboxLaneRetry: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Runtime.Run() did not stop")
		}
	})
	waitFor(t, func() bool {
		return lane.isWatching() && lane.count(lane.sharedWait, "ARCHIVE") > 0
	}, "INBOX watching on its own connection while ARCHIVE holds the shared IDLE")
	if got := session.reconciles("INBOX"); got != 0 {
		t.Fatalf("INBOX reconciled %d times before the removal", got)
	}
	store.pause.Store(int64(100 * time.Millisecond))

	session.removalMu.Lock()
	session.removalIn = "INBOX"
	session.removalMu.Unlock()
	start := time.Now()
	lane.arrive <- struct{}{}
	waitFor(t, func() bool { return session.reconciles("INBOX") > 0 }, "INBOX's reconcile after its page saw a removal")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("INBOX's reconcile took %v, want about at once", elapsed)
	}
	if got := session.reconciles("ARCHIVE"); got != 0 {
		t.Fatalf("ARCHIVE reconciled %d times; only the mailbox that lost a message should", got)
	}
}
