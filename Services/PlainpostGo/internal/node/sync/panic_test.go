package sync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
)

// panickingPageSession panics in every Synchronize of the "ALL" view, as a
// crafted message or an odd server reply hitting a bug in the parser would.
type panickingPageSession struct{ *blockingViewSession }

func (session panickingPageSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	if request.Mailbox.Provider.ID == "ALL" {
		session.mu.Lock()
		session.blockedSync++
		session.mu.Unlock()
		var changes []provider.ProviderMessageChange
		_ = changes[5] // index out of range
	}
	return session.blockingViewSession.Synchronize(ctx, request)
}

// panickingWaitSession serves every page, and panics in every provider wait
// of the INBOX view.
type panickingWaitSession struct{ *blockingViewSession }

func (session panickingWaitSession) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	if request.Mailbox.Provider.ID == "INBOX" {
		session.mu.Lock()
		session.blockedSync++
		session.mu.Unlock()
		var signal *provider.ChangeSignal
		return *signal, nil // nil dereference
	}
	// The healthy view's wait ends soon, so the account's views take turns.
	select {
	case session.waitStarted <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return provider.ChangeSignal{}, ctx.Err()
	case <-time.After(5 * time.Millisecond):
		return provider.ChangeSignal{Kind: provider.SignalPollDue, Mailbox: request.Mailbox}, nil
	}
}

func runPanickingViews(t *testing.T, session provider.ProviderSession, waitStarted <-chan struct{}) (*Runtime, *multiCheckpointStore, context.CancelFunc, <-chan error) {
	t.Helper()
	account := testAccount(t, "10000000-0000-4000-8000-000000000093")
	logical := testLogical(t, 93)
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	all := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ALL", Epoch: 1}}
	store := newMultiCheckpointStore(inbox, all)
	runtime, cancel, runDone := runViewsWithSession(t, account, inbox, all, store, session, waitStarted)
	return runtime, store, cancel, runDone
}

// awaitSlowRetry waits until view's failure state shows the slow retry, and
// returns it.
func awaitSlowRetry(t *testing.T, runtime *Runtime, store *multiCheckpointStore, view string, before time.Time) mail.MailboxCheckpoint {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		state, err := store.Load(context.Background(), runtime.account, testLogical(t, 93), view)
		if err != nil {
			t.Fatal(err)
		}
		if state.NextAttemptAt != nil && !state.NextAttemptAt.Before(before.Add(slowRetryDelay)) {
			return state
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s state = %#v, want a slow retry about %s out", view, state, slowRetryDelay)
		}
		time.Sleep(time.Millisecond)
	}
}

// A sync page that panics fails only its own mailbox, as a non-retryable
// protocol failure: it counts toward the mailbox's failure_count, retries a
// few times on the ordinary backoff, then parks on the slow retry. The
// process and the runtime keep serving, and the sibling reaches steady state.
func TestRuntimeParksAMailboxWhosePagePanics(t *testing.T) {
	before, counted := time.Now().UTC(), safego.Count(safego.Sync)
	session := panickingPageSession{&blockingViewSession{waitStarted: make(chan struct{}, 1)}}
	runtime, store, cancel, runDone := runPanickingViews(t, session, session.waitStarted)
	state := awaitSlowRetry(t, runtime, store, "ALL", before)
	attempts := 1 + quickRetriesBeforeSlow
	if state.FailureCount != attempts || state.BlockedErrorTag != "" || store.lastErrorTag("ALL") != provider.TagProtocol {
		t.Fatalf("ALL state = %#v tag %s, want %d failures tagged protocol", state, store.lastErrorTag("ALL"), attempts)
	}
	if err := runtime.ClientAPIReady(context.Background()); err != nil {
		t.Fatalf("ClientAPIReady() = %v, want clients served beside the panicking mailbox", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := session.blockedSyncCount(); got != int(attempts) {
		t.Fatalf("panicking pages = %d, want exactly %d (no retry loop)", got, attempts)
	}
	if got := safego.Count(safego.Sync) - counted; got != uint64(attempts) {
		t.Fatalf("panics counted = %d, want %d", got, attempts)
	}
	stopRuntime(t, cancel, runDone)
}

// A provider wait that panics fails its mailbox's wait like a dropped IDLE.
// Though every page in between commits (and clears failure_count), the
// panics in a row still take the mailbox to the slow retry.
func TestRuntimeParksAMailboxWhoseWaitKeepsPanicking(t *testing.T) {
	before := time.Now().UTC()
	session := panickingWaitSession{&blockingViewSession{waitStarted: make(chan struct{}, 1)}}
	runtime, store, cancel, runDone := runPanickingViews(t, session, session.waitStarted)
	state := awaitSlowRetry(t, runtime, store, "INBOX", before)
	if state.FailureCount < 1+quickRetriesBeforeSlow || store.lastErrorTag("INBOX") != provider.TagProtocol {
		t.Fatalf("INBOX state = %#v tag %s", state, store.lastErrorTag("INBOX"))
	}
	if err := runtime.ClientAPIReady(context.Background()); err != nil {
		t.Fatalf("ClientAPIReady() = %v, want clients served beside the panicking wait", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := session.blockedSyncCount(); got != int(1+quickRetriesBeforeSlow) {
		t.Fatalf("panicking waits = %d, want exactly %d (no retry loop)", got, 1+quickRetriesBeforeSlow)
	}
	stopRuntime(t, cancel, runDone)
}

// A recovery pass that panics is a failed pass, retried later: Run is not
// ended by it.
func TestRecoverDurableHeadsTurnsAPanicIntoAFailedPass(t *testing.T) {
	runtime := &Runtime{recovery: panickingRecovery{}}
	err := runtime.recoverDurableHeadsOwned(context.Background())
	if !safego.IsPanic(err) {
		t.Fatalf("recoverDurableHeadsOwned = %v, want the panic as an error", err)
	}
	if runtime.recovered {
		t.Fatal("a panicked pass marked recovery complete")
	}
}

type panickingRecovery struct{ Recovery }

func (panickingRecovery) Recover(context.Context) error { panic("recovery bug") }

// panickingPublisher panics publishing the revisions in poison.
type panickingPublisher struct {
	poison    map[uint64]bool
	published []uint64
}

func (publisher *panickingPublisher) Publish(_ context.Context, delta Delta) error {
	if publisher.poison[delta.Publication.Revision] {
		panic("publish bug")
	}
	publisher.published = append(publisher.published, delta.Publication.Revision)
	return nil
}

func TestPoisonPublicationIsSkippedAfterItKeepsPanicking(t *testing.T) {
	runtime := &Runtime{}
	panicked := safego.Recovered(safego.Publication, errors.New("x"))
	for try := 1; try < maxPublicationPanics; try++ {
		if runtime.poisonPublication(7, panicked) {
			t.Fatalf("try %d skipped the revision too early", try)
		}
	}
	if !runtime.poisonPublication(7, panicked) {
		t.Fatalf("revision 7 not skipped after %d panics", maxPublicationPanics)
	}
	// Another revision, or a publication that did not panic, starts over.
	if runtime.poisonPublication(8, panicked) || runtime.poisonPublication(8, nil) || runtime.poisonPublication(8, panicked) {
		t.Fatal("the count did not start over")
	}
	if runtime.poisonPublication(9, errors.New("relay down")) {
		t.Fatal("an ordinary failure skipped a revision")
	}
}
