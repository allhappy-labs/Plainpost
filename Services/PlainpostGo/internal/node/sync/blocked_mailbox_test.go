package sync

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// blockingViewSession fails every Synchronize of one provider view with a
// non-retryable provider error and serves one baseline page to every other
// view. WaitForChange reports that a caught-up view reached steady state.
type blockingViewSession struct {
	scriptedSession
	blockedView string
	blockedTag  provider.ErrorTag
	retry       provider.RetryDisposition
	mu          sync.Mutex
	blockedSync int
	waitStarted chan struct{}
}

func (session *blockingViewSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	if request.Mailbox.Provider.ID == session.blockedView {
		session.mu.Lock()
		session.blockedSync++
		session.mu.Unlock()
		retry := session.retry
		if retry == "" {
			retry = provider.RetryNever
		}
		return provider.SyncPage{}, provider.NewError(session.blockedTag, retry, 0, errors.New("deterministic failure"))
	}
	if err := ctx.Err(); err != nil {
		return provider.SyncPage{}, err
	}
	return provider.SyncPage{
		Mailbox:             request.Mailbox,
		ObservedUIDValidity: 17,
		NextCursor:          provider.ProviderCursor("baseline-" + request.Mailbox.Provider.ID),
		Changes:             []provider.ProviderMessageChange{upsert(request.Mailbox, "1", "1001", "2001", request.Mailbox.Provider.ID)},
	}, nil
}

func (session *blockingViewSession) WaitForChange(ctx context.Context, _ provider.ChangeRequest) (provider.ChangeSignal, error) {
	select {
	case session.waitStarted <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return provider.ChangeSignal{}, ctx.Err()
}

func (session *blockingViewSession) blockedSyncCount() int {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.blockedSync
}

// runWithBlockedView starts a runtime over INBOX and "ALL" and returns once
// INBOX reached steady state, which needs the runtime up and every sibling
// baseline either complete or durably blocked.
func runWithBlockedView(t *testing.T, preblocked bool, tag provider.ErrorTag) (*Runtime, *multiCheckpointStore, *blockingViewSession, context.CancelFunc, <-chan error) {
	t.Helper()
	account := testAccount(t, "10000000-0000-4000-8000-000000000091")
	logical := testLogical(t, 91)
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	all := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ALL", Epoch: 1}}
	store := newMultiCheckpointStore(inbox, all)
	if preblocked {
		state := store.states["ALL"]
		state.FailureCount = 1
		state.BlockedErrorTag = tag
		store.states["ALL"] = state
	}
	session := &blockingViewSession{blockedView: "ALL", blockedTag: tag, waitStarted: make(chan struct{}, 1)}
	runtime, cancel, runDone := runViewsWithSession(t, account, inbox, all, store, session, session.waitStarted)
	return runtime, store, session, cancel, runDone
}

// runViewsWithSession starts a runtime over inbox and all on session and
// returns once waitStarted fires (a view reached steady state).
func runViewsWithSession(t *testing.T, account identity.AccountID, inbox, all provider.MailboxRef, store *multiCheckpointStore, session provider.ProviderSession, waitStarted <-chan struct{}) (*Runtime, context.CancelFunc, <-chan error) {
	t.Helper()
	owner := testSessionOwner(t, inbox.Logical, session)
	ctx, cancel := context.WithCancel(context.Background())
	// The clock moves on by each short backoff the runtime sleeps, so a retry
	// it records is due when it wakes.
	var clockMu sync.Mutex
	clock := time.Now().UTC()
	runtime, err := newRuntimeWithHooks(store, []Worker{
		{Account: account, Mailbox: inbox, Owner: owner},
		{Account: account, Mailbox: all, Owner: owner},
	}, nil, Options{}, runtimeHooks{
		now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return clock
		},
		// Short backoffs pass at once; a slow retry waits out the test.
		sleep: func(ctx context.Context, delay time.Duration) error {
			if delay > time.Minute {
				<-ctx.Done()
				return ctx.Err()
			}
			clockMu.Lock()
			clock = clock.Add(delay)
			clockMu.Unlock()
			return sleepContext(ctx, time.Millisecond)
		},
		jitter: func(_, _ time.Duration) time.Duration { return time.Millisecond },
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	select {
	case <-waitStarted:
	case err := <-runDone:
		cancel()
		t.Fatalf("Runtime.Run() = %v, want the runtime to keep running beside a durably blocked mailbox", err)
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("the unblocked mailbox did not reach steady state beside a durably blocked sibling")
	}
	return runtime, cancel, runDone
}

func stopRuntime(t *testing.T, cancel context.CancelFunc, runDone <-chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Runtime.Run() = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Runtime.Run() did not stop after cancellation")
	}
}

// A Node restarted with a mailbox already durably blocked must still start:
// the blocked mailbox stays blocked and every other mailbox syncs and serves
// clients. Before, the blocked worker failed Run and the whole Node refused
// every client request.
func TestRuntimeStartsBesideAMailboxAlreadyDurablyBlocked(t *testing.T) {
	runtime, store, session, cancel, runDone := runWithBlockedView(t, true, provider.TagAuthentication)
	if err := runtime.ClientAPIReady(context.Background()); err != nil {
		t.Fatalf("ClientAPIReady() = %v, want clients admitted beside a blocked mailbox", err)
	}
	// The Node stays ready: one blocked mailbox is reported per account, not
	// as a Node outage. Ready, provider coherence, still says it is blocked.
	if err := runtime.ServingReady(context.Background()); err != nil {
		t.Fatalf("ServingReady() = %v, want the Node ready beside a blocked mailbox", err)
	}
	if err := runtime.Ready(context.Background()); err == nil {
		t.Fatal("Ready() = nil, want provider coherence to report the blocked mailbox")
	}
	if got := session.blockedSyncCount(); got != 0 {
		t.Fatalf("blocked mailbox Synchronize calls = %d, want none while it stays blocked", got)
	}
	if state, _ := store.Load(context.Background(), runtime.account, testLogical(t, 91), "ALL"); state.BlockedErrorTag != provider.TagAuthentication {
		t.Fatalf("blocked mailbox state = %#v, want it to stay blocked", state)
	}
	stopRuntime(t, cancel, runDone)
}

// Every non-retryable provider failure stops only its own mailbox, and never
// the runtime. Authentication blocks until the credential is replaced; any
// other tag records itself, retries a few times on the ordinary backoff, then
// retries slowly. Neither spins, and the sibling mailbox reaches steady state
// either way.
func TestRuntimeKeepsRunningWhenAMailboxFailsWithoutRetry(t *testing.T) {
	for _, tag := range []provider.ErrorTag{provider.TagAuthentication, provider.TagProtocol, provider.TagTLS, provider.TagPermission, provider.TagResourceLimit} {
		t.Run(string(tag), func(t *testing.T) {
			before := time.Now().UTC()
			runtime, store, session, cancel, runDone := runWithBlockedView(t, false, tag)
			if err := runtime.ClientAPIReady(context.Background()); err != nil {
				t.Fatalf("ClientAPIReady() = %v, want clients admitted beside a failed mailbox", err)
			}
			attempts := uint32(1)
			if tag != provider.TagAuthentication {
				attempts += quickRetriesBeforeSlow
			}
			state, _ := store.Load(context.Background(), runtime.account, testLogical(t, 91), "ALL")
			if state.FailureCount != attempts || store.lastErrorTag("ALL") != tag {
				t.Fatalf("failed mailbox state = %#v, want %d failures tagged %s", state, attempts, tag)
			}
			if tag == provider.TagAuthentication {
				if state.BlockedErrorTag != tag || state.NextAttemptAt != nil {
					t.Fatalf("authentication failure state = %#v, want a durable block", state)
				}
			} else if state.BlockedErrorTag != "" || state.NextAttemptAt == nil || state.NextAttemptAt.Before(before.Add(slowRetryDelay)) {
				t.Fatalf("%s failure state = %#v, want a slow retry about %s out", tag, state, slowRetryDelay)
			}
			time.Sleep(50 * time.Millisecond)
			if got := session.blockedSyncCount(); got != int(attempts) {
				t.Fatalf("failed mailbox Synchronize calls = %d, want exactly %d (no retry loop)", got, attempts)
			}
			stopRuntime(t, cancel, runDone)
		})
	}
}

// A provider message that is valid on its own can still be past a projection
// bound: To, Cc and Bcc are each bounded, but together they can exceed the
// recipient bound, and a display name can exceed the projected address
// bound. Such a message failed projection, and with it the page and the
// runtime. It must project instead, keeping what fits: lists are bounded and
// a long display name is clamped.
func TestProjectionKeepsAMessagePastAProjectionBound(t *testing.T) {
	logical := testLogical(t, 92)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	many := func(prefix string, count int) []provider.Address {
		result := make([]provider.Address, 0, count)
		for index := range count {
			result = append(result, provider.Address{Mailbox: prefix + strconv.Itoa(index) + "@example.test"})
		}
		return result
	}
	wide := upsert(mailbox, "1", "1001", "2001", "many recipients").Message
	wide.To, wide.CC = many("to", 200), many("cc", 200)
	message, err := projectionMessage(wide, logical, rawProviderIdentities)
	if err != nil {
		t.Fatalf("projectionMessage(400 recipients) = %v, want the message kept", err)
	}
	if len(message.To) != 200 || len(message.CC) != 200 || len(message.Recipients) != 256 {
		t.Fatalf("projected recipients To=%d CC=%d Recipients=%d, want lists kept and the derived recipients bounded", len(message.To), len(message.CC), len(message.Recipients))
	}

	named := upsert(mailbox, "2", "1002", "2002", "long name").Message
	named.From = []provider.Address{{DisplayName: strings.Repeat("n", 5000), Mailbox: "sender@example.test"}}
	message, err = projectionMessage(named, logical, rawProviderIdentities)
	if err != nil {
		t.Fatalf("projectionMessage(5000-byte display name) = %v, want the message kept", err)
	}
	if string(message.ID) != "1002" || message.TextBody.State != mail.BodyComplete || len(message.From) != 1 || len(message.From[0].DisplayName) != mail.MaxAddressPartBytes || len(message.Sender) > mail.MaxAddressPartBytes {
		t.Fatalf("long display name projected as From=%d bytes Sender=%d bytes body=%q, want the name clamped and the message kept whole", len(message.From[0].DisplayName), len(message.Sender), message.TextBody.State)
	}
}

// knownLoaderStore serves a mailbox's whole committed membership.
type knownLoaderStore struct {
	*multiCheckpointStore
	known []string
}

func (store *knownLoaderStore) KnownRawIDs(context.Context, identity.AccountID, mail.MailboxCheckpoint) ([]string, error) {
	return append([]string(nil), store.known...), nil
}

// A reconcile compared UID SEARCH with only the first 500 stored members, so
// a removal past them was never noticed. Its loader now reads all of them.
func TestReconcileComparesTheWholeKnownMembership(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000093")
	logical := testLogical(t, 93)
	view := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ALL", Epoch: 1}}
	base := newMultiCheckpointStore(view)
	state := base.states["ALL"]
	state.Cursor, state.Revision, state.BaselineComplete = "settled", 1, true
	base.states["ALL"] = state
	known := make([]string, 0, 600)
	for uid := 1; uid <= 600; uid++ {
		known = append(known, strconv.Itoa(uid))
	}
	store := &knownLoaderStore{multiCheckpointStore: base, known: known}
	session := &scriptedSession{pages: []provider.SyncPage{{
		Mailbox: view, ObservedUIDValidity: 17, NextCursor: "reconciled",
		Changes: []provider.ProviderMessageChange{{Kind: provider.ChangeMembershipRemoved, Ref: provider.ProviderMessageRef{Mailbox: view, RawID: "600"}}},
	}}}
	worker := Worker{Account: account, Mailbox: view, Owner: testSessionOwner(t, logical, session)}
	runtime, err := newRuntimeWithHooks(store, []Worker{worker}, nil, Options{}, runtimeHooks{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.syncOne(context.Background(), worker.Key(), true, nil, false); err != nil {
		t.Fatalf("syncOne(reconcile) = %v", err)
	}
	requests := session.requests()
	if len(requests) != 1 || requests[0].Mode != provider.SyncReconcile || requests[0].Membership == nil {
		t.Fatalf("reconcile requests = %#v, want one reconcile with a membership loader", requests)
	}
	loaded, err := requests[0].Membership(context.Background())
	if err != nil || len(loaded) != 600 {
		t.Fatalf("reconcile membership = %d members, %v; want all 600", len(loaded), err)
	}
}

// vanishingViewSession answers not_found for one view, as SELECT does for a
// mailbox deleted at the provider, and lists the catalog it is given.
type vanishingViewSession struct {
	blockingViewSession
	catalog provider.MailboxCatalog
}

func (session *vanishingViewSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return session.catalog, nil
}

type deactivatingStore struct {
	*multiCheckpointStore
	deactivated []string
}

func (store *deactivatingStore) DeactivateMailbox(_ context.Context, _ identity.AccountID, state mail.MailboxCheckpoint) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.deactivated = append(store.deactivated, state.Provider.ID)
	delete(store.states, state.Provider.ID)
	return nil
}

func (store *deactivatingStore) deactivatedViews() []string {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]string(nil), store.deactivated...)
}

// A mailbox deleted at the provider answers not_found on every SELECT. The
// worker rediscovers the account's mailboxes and, when the mailbox is no
// longer listed, deactivates its view and ends, instead of retrying at the
// backoff cap forever. A mailbox still listed keeps retrying.
func TestRuntimeDeactivatesAMailboxTheProviderNoLongerLists(t *testing.T) {
	for _, listed := range []bool{false, true} {
		t.Run(map[bool]string{false: "vanished", true: "still-listed"}[listed], func(t *testing.T) {
			account := testAccount(t, "10000000-0000-4000-8000-000000000094")
			logical := testLogical(t, 94)
			inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
			gone := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "GONE", Epoch: 1}}
			store := &deactivatingStore{multiCheckpointStore: newMultiCheckpointStore(inbox, gone)}
			catalog := provider.MailboxCatalog{Mailboxes: []provider.ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "INBOX", Selectable: true, SpecialUse: provider.SpecialUseInbox}}}
			if listed {
				catalog.Mailboxes = append(catalog.Mailboxes, provider.ProviderMailboxDescriptor{ID: "GONE", DisplayName: "GONE", Selectable: true})
			}
			session := &vanishingViewSession{
				blockingViewSession: blockingViewSession{blockedView: "GONE", blockedTag: provider.TagNotFound, retry: provider.RetrySafe, waitStarted: make(chan struct{}, 1)},
				catalog:             catalog,
			}
			owner := testSessionOwner(t, logical, session)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runtime, err := newRuntimeWithHooks(store, []Worker{
				{Account: account, Mailbox: inbox, Owner: owner},
				{Account: account, Mailbox: gone, Owner: owner},
			}, nil, Options{}, runtimeHooks{
				sleep: func(ctx context.Context, delay time.Duration) error {
					if delay > time.Minute {
						<-ctx.Done()
						return ctx.Err()
					}
					return sleepContext(ctx, 10*time.Millisecond)
				},
				jitter: func(_, _ time.Duration) time.Duration { return time.Millisecond },
			})
			if err != nil {
				t.Fatal(err)
			}
			runDone := make(chan error, 1)
			go func() { runDone <- runtime.Run(ctx) }()
			if !listed {
				select {
				case <-session.waitStarted:
				case err := <-runDone:
					t.Fatalf("Runtime.Run() = %v", err)
				case <-time.After(2 * time.Second):
					t.Fatal("INBOX did not reach steady state after its sibling vanished")
				}
				if got := store.deactivatedViews(); len(got) != 1 || got[0] != "GONE" {
					t.Fatalf("deactivated views = %v, want GONE", got)
				}
				if err := runtime.Ready(context.Background()); err != nil {
					t.Fatalf("Ready() = %v, want ready once the vanished view is gone", err)
				}
				calls := session.blockedSyncCount()
				time.Sleep(50 * time.Millisecond)
				if session.blockedSyncCount() != calls {
					t.Fatal("the vanished view kept synchronizing after it was deactivated")
				}
			} else {
				deadline := time.Now().Add(2 * time.Second)
				for session.blockedSyncCount() < 2 && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if session.blockedSyncCount() < 2 || len(store.deactivatedViews()) != 0 {
					t.Fatalf("still-listed view: %d syncs, deactivated %v; want ordinary retries and no deactivation", session.blockedSyncCount(), store.deactivatedViews())
				}
			}
			cancel()
			select {
			case err := <-runDone:
				if err != nil {
					t.Fatalf("Runtime.Run() = %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Runtime.Run() did not stop")
			}
		})
	}
}

// refusingStore refuses, as a CHECK would, every page that still carries a
// message's full content, and records what it finally commits.
type refusingStore struct {
	*multiCheckpointStore
	refuseMinimal bool
	committed     []provider.ProviderMessageChange
}

func (store *refusingStore) Commit(ctx context.Context, account identity.AccountID, expected, state mail.MailboxCheckpoint, changes []provider.ProviderMessageChange, scope providerIdentityScope) (mail.CommittedProjection, error) {
	for _, change := range changes {
		if change.Message != nil && (change.Message.TextBody.State == provider.BodyComplete || store.refuseMinimal) {
			return mail.CommittedProjection{}, &pgconn.PgError{Code: "23514"}
		}
	}
	store.committed = changes
	return store.multiCheckpointStore.Commit(ctx, account, expected, state, changes, scope)
}

// A page the database refuses for its data is committed again with its
// messages minimal, then as skipped records, rather than failing the runtime.
func TestCommitPageDegradesAPageTheDatabaseRefusesForItsData(t *testing.T) {
	for _, refuseMinimal := range []bool{false, true} {
		logical := testLogical(t, 96)
		view := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
		store := &refusingStore{multiCheckpointStore: newMultiCheckpointStore(view), refuseMinimal: refuseMinimal}
		runtime, err := newRuntimeWithHooks(store, nil, nil, Options{}, runtimeHooks{})
		if err != nil {
			t.Fatal(err)
		}
		state := store.states["INBOX"]
		next := state
		next.Cursor, next.Revision = "next", state.Revision+1
		changes := []provider.ProviderMessageChange{upsert(view, "1", "1001", "2001", "poison")}
		if _, err := runtime.commitPage(context.Background(), testAccount(t, "10000000-0000-4000-8000-000000000096"), state, next, changes, rawProviderIdentities); err != nil {
			t.Fatalf("commitPage(refuseMinimal=%t) = %v", refuseMinimal, err)
		}
		got := store.committed
		if len(got) != 1 {
			t.Fatalf("committed = %#v", got)
		}
		if refuseMinimal {
			if got[0].Kind != provider.ChangeSkipped || got[0].SkipTag != provider.TagInvalid {
				t.Fatalf("committed = %#v, want the message recorded as skipped", got[0])
			}
		} else if got[0].Kind != provider.ChangeUpsert || got[0].Message.TextBody.State != provider.BodyOmittedOversized || got[0].Message.ProviderStableID != "1001" {
			t.Fatalf("committed = %#v, want the message minimal", got[0])
		}
	}
}
