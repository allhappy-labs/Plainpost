package sync

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	sessionowner "github.com/allhappy-labs/plainpost/services/internal/node/session"
)

// turnSession blocks every provider wait until it is released or canceled.
type turnSession struct {
	scriptedSession
	waits   chan provider.ChangeRequest
	release chan struct{}
}

func (session *turnSession) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	session.waits <- request
	select {
	case <-ctx.Done():
		return provider.ChangeSignal{}, ctx.Err()
	case <-session.release:
		return provider.ChangeSignal{Mailbox: request.Mailbox, Kind: provider.SignalProviderChange}, nil
	}
}

func (session *turnSession) nextWait(t *testing.T) provider.ChangeRequest {
	t.Helper()
	select {
	case request := <-session.waits:
		return request
	case <-time.After(5 * time.Second):
		t.Fatal("provider wait was not granted")
		return provider.ChangeRequest{}
	}
}

// A caught-up folder waiting for its turn at the account's one IDLE parks in
// awaitWaitTurn, near the top of its stack, not inside the owner's wait; a
// command that ends the active folder's IDLE sends that folder back to wait
// for its turn, and the rotation goes on in order.
func TestCaughtUpFolderWaitsForItsTurnNearTheTopOfItsStack(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000311")
	logical := testLogical(t, 41)
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ARCHIVE", Epoch: 1}}
	sent := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "SENT", Epoch: 1}}
	store := newMultiCheckpointStore(archive, sent)
	states := map[string]mail.MailboxCheckpoint{}
	for _, id := range []string{"ARCHIVE", "SENT"} {
		state := store.states[id]
		state.Cursor, state.Revision, state.BaselineComplete = "caught-up", 1, true
		store.states[id] = state
		states[id] = state
	}
	session := &turnSession{waits: make(chan provider.ChangeRequest, 8), release: make(chan struct{}, 8)}
	owner := testSessionOwner(t, logical, session)
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{archive, sent}); err != nil {
		t.Fatal(err)
	}
	workers := []Worker{{Account: account, Mailbox: archive, Owner: owner}, {Account: account, Mailbox: sent, Owner: owner}}
	rt, err := newRuntime(store, workers, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer func() { _ = owner.Close() }()
	type waitResult struct {
		id      string
		signal  provider.ChangeSignal
		handoff *sessionowner.SyncHandoff
		err     error
	}
	results := make(chan waitResult, 2)
	for _, worker := range workers {
		managed := rt.worker(worker.Key())
		id := worker.Mailbox.Provider.ID
		go func() {
			signal, handoff, err := rt.waitForChange(ctx, managed, states[id])
			results <- waitResult{id: id, signal: signal, handoff: handoff, err: err}
		}()
	}
	first := session.nextWait(t)
	waitFor(t, func() bool {
		// Only this test's two waiters count: other tests leave goroutines.
		buffer := make([]byte, 1<<22)
		turn, deep := false, false
		for _, stack := range strings.Split(string(buffer[:runtime.Stack(buffer, true)]), "\n\n") {
			if !strings.Contains(stack, "TestCaughtUpFolderWaitsForItsTurnNearTheTopOfItsStack") {
				continue
			}
			turn = turn || strings.Contains(stack, "sync.(*Runtime).awaitWaitTurn")
			deep = deep || strings.Contains(stack, "session.(*Owner).acquireWait")
		}
		return turn && !deep
	}, "the other folder to wait for its turn in awaitWaitTurn")

	// A mutation ends the active IDLE: the other folder is next, and the
	// preempted one waits for its turn again.
	if err := owner.WithMutation(ctx, func(provider.ProviderSession) error { return nil }); err != nil {
		t.Fatalf("mutation = %v", err)
	}
	second := session.nextWait(t)
	if second.Mailbox == first.Mailbox {
		t.Fatalf("after the preemption %s waited again before its sibling", first.Mailbox.Provider.ID)
	}
	session.release <- struct{}{}
	got := <-results
	if got.err != nil || got.signal.Kind != provider.SignalProviderChange || got.id != second.Mailbox.Provider.ID {
		t.Fatalf("second wait = %s %#v %v, want a change for %s", got.id, got.signal, got.err, second.Mailbox.Provider.ID)
	}
	owner.AbandonSync(got.handoff)
	third := session.nextWait(t)
	if third.Mailbox != first.Mailbox {
		t.Fatalf("third wait = %s, want the preempted %s", third.Mailbox.Provider.ID, first.Mailbox.Provider.ID)
	}
	session.release <- struct{}{}
	got = <-results
	if got.err != nil || got.id != first.Mailbox.Provider.ID {
		t.Fatalf("third wait = %s %v", got.id, got.err)
	}
	owner.AbandonSync(got.handoff)
}
