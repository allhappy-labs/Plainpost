package session

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func turnOwner(t *testing.T) (*Owner, *arbiterSession, []provider.MailboxRef) {
	t.Helper()
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{11}, 32))
	if err != nil {
		t.Fatal(err)
	}
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "ARCHIVE", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "SENT", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "TRASH", Epoch: 1}},
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.ConfigureProviderViews(views); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	return owner, session, views
}

// A view waiting for its turn holds its place in the rotation like a waiting
// WaitForChange: it is let through when the current wait ends and its wait is
// then granted at once, in the same order as before.
func TestAwaitWaitTurnHoldsThePlaceAndHandsItToTheWait(t *testing.T) {
	owner, session, views := turnOwner(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	archive, sent := views[0], views[1]
	first := make(chan error, 1)
	go func() {
		_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: archive, Cursor: "c", MaximumWait: time.Minute})
		owner.AbandonSync(handoff)
		first <- err
	}()
	if got := session.nextWait(t); got.Mailbox != archive {
		t.Fatalf("first wait = %v, want ARCHIVE", got.Mailbox.Provider.ID)
	}
	turn := make(chan func(), 1)
	go func() {
		release, err := owner.AwaitWaitTurn(ctx, sent)
		if err != nil {
			t.Errorf("AwaitWaitTurn() = %v", err)
		}
		turn <- release
	}()
	awaitOwner(t, owner, func() bool { _, held := owner.turns[providerViewKeyFor(sent)]; return held })
	select {
	case <-turn:
		t.Fatal("the turn was given while another view's wait was active")
	case <-time.After(20 * time.Millisecond):
	}
	session.completeWait()
	if err := <-first; err != nil {
		t.Fatalf("first wait = %v", err)
	}
	release := <-turn
	waited := make(chan error, 1)
	go func() {
		_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: sent, Cursor: "c", MaximumWait: time.Minute})
		owner.AbandonSync(handoff)
		waited <- err
	}()
	if got := session.nextWait(t); got.Mailbox != sent {
		t.Fatalf("wait after the turn = %v, want SENT", got.Mailbox.Provider.ID)
	}
	release() // after WaitForChange took the place over, release is a no-op
	owner.mu.Lock()
	_, registered := owner.waiters[providerViewKeyFor(sent)]
	owner.mu.Unlock()
	if !registered {
		t.Fatal("release dropped the place of the wait that took it over")
	}
	session.completeWait()
	if err := <-waited; err != nil {
		t.Fatalf("wait after the turn = %v", err)
	}
}

// A turn released without a wait gives the rotation to the next view, and a
// canceled turn leaves nothing registered.
func TestAwaitWaitTurnReleaseAndCancelFreeTheRotation(t *testing.T) {
	owner, session, views := turnOwner(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release, err := owner.AwaitWaitTurn(ctx, views[0])
	if err != nil {
		t.Fatalf("AwaitWaitTurn() = %v", err)
	}
	blocked := make(chan error, 1)
	turnCtx, cancelTurn := context.WithCancel(ctx)
	go func() {
		_, err := owner.AwaitWaitTurn(turnCtx, views[2])
		blocked <- err
	}()
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == 2 })
	cancelTurn()
	if err := <-blocked; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled AwaitWaitTurn() = %v, want context.Canceled", err)
	}
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == 1 && len(owner.turns) == 1 })
	release()
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == 0 && len(owner.turns) == 0 })
	waited := make(chan error, 1)
	go func() {
		_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: views[1], Cursor: "c", MaximumWait: time.Minute})
		owner.AbandonSync(handoff)
		waited <- err
	}()
	if got := session.nextWait(t); got.Mailbox != views[1] {
		t.Fatalf("wait after the release = %v, want SENT", got.Mailbox.Provider.ID)
	}
	session.completeWait()
	if err := <-waited; err != nil {
		t.Fatalf("wait = %v", err)
	}
}

// A queued command keeps the turn back, as it keeps a wait back; a closed
// owner refuses the turn.
func TestAwaitWaitTurnWaitsForQueuedCommandsAndClose(t *testing.T) {
	owner, _, views := turnOwner(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	releaseLane := holdLane(t, owner)
	turn := make(chan error, 1)
	go func() {
		release, err := owner.AwaitWaitTurn(ctx, views[0])
		if release != nil {
			release()
		}
		turn <- err
	}()
	select {
	case err := <-turn:
		t.Fatalf("the turn was given while a command held the lane: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	releaseLane()
	if err := <-turn; err != nil {
		t.Fatalf("AwaitWaitTurn() = %v", err)
	}
	_ = owner.Close()
	if _, err := owner.AwaitWaitTurn(ctx, views[1]); !errors.Is(err, provider.ErrClosed) {
		t.Fatalf("AwaitWaitTurn() on a closed owner = %v, want ErrClosed", err)
	}
}

// A view that registers after another was let through its turn does not take
// the turn from it, even when it would come first in the rotation.
func TestAwaitWaitTurnKeepsTheTurnItGave(t *testing.T) {
	owner, session, views := turnOwner(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	archive, trash := views[0], views[2]
	release, err := owner.AwaitWaitTurn(ctx, trash)
	if err != nil {
		t.Fatalf("AwaitWaitTurn() = %v", err)
	}
	defer release()
	other := make(chan error, 1)
	go func() {
		_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: archive, Cursor: "c", MaximumWait: time.Minute})
		owner.AbandonSync(handoff)
		other <- err
	}()
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == 2 })
	waited := make(chan error, 1)
	go func() {
		_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: trash, Cursor: "c", MaximumWait: time.Minute})
		owner.AbandonSync(handoff)
		waited <- err
	}()
	if got := session.nextWait(t); got.Mailbox != trash {
		t.Fatalf("wait = %s, want TRASH, whose turn it was", got.Mailbox.Provider.ID)
	}
	session.completeWait()
	if err := <-waited; err != nil {
		t.Fatalf("wait = %v", err)
	}
	if got := session.nextWait(t); got.Mailbox != archive {
		t.Fatalf("next wait = %s, want ARCHIVE", got.Mailbox.Provider.ID)
	}
	session.completeWait()
	if err := <-other; err != nil {
		t.Fatalf("ARCHIVE wait = %v", err)
	}
}
