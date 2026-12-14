package session

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// laneOrder records the order in which queued commands reach the session.
type laneOrder struct {
	t       *testing.T
	owner   *Owner
	mu      sync.Mutex
	order   []string
	running sync.WaitGroup
}

func (l *laneOrder) queue(name string, run func(context.Context, func(provider.ProviderSession) error) error) {
	l.t.Helper()
	l.owner.mu.Lock()
	before := len(l.owner.commands)
	l.owner.mu.Unlock()
	l.running.Add(1)
	go func() {
		defer l.running.Done()
		if err := run(context.Background(), func(provider.ProviderSession) error {
			l.mu.Lock()
			l.order = append(l.order, name)
			l.mu.Unlock()
			return nil
		}); err != nil {
			l.t.Errorf("%s = %v", name, err)
		}
	}()
	awaitOwner(l.t, l.owner, func() bool { return len(l.owner.commands) == before+1 })
}

func (l *laneOrder) want(want ...string) {
	l.t.Helper()
	l.running.Wait()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.order) != len(want) {
		l.t.Fatalf("commands ran %v, want %v", l.order, want)
	}
	for index := range want {
		if l.order[index] != want[index] {
			l.t.Fatalf("commands ran %v, want %v", l.order, want)
		}
	}
}

func newBackgroundOwner(t *testing.T, seed byte) (*Owner, *arbiterSession, identity.LogicalMailboxID) {
	t.Helper()
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{seed}, 32))
	if err != nil {
		t.Fatal(err)
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	return owner, session, logical
}

// Background work (a bulk sweep's batches) runs only once no mutation,
// recovery or sync command waits, whatever order they queued in.
func TestOwnerRunsBackgroundAfterMutationRecoveryAndSync(t *testing.T) {
	owner, _, logical := newBackgroundOwner(t, 21)
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}}
	release := holdLane(t, owner)
	lane := &laneOrder{t: t, owner: owner}
	lane.queue("background-1", owner.WithBackground)
	lane.queue("sync-archive", func(ctx context.Context, use func(provider.ProviderSession) error) error {
		return owner.WithMailboxSync(ctx, archive, nil, use)
	})
	lane.queue("background-2", owner.WithBackground)
	lane.queue("recovery", owner.WithRecoverySync)
	lane.queue("sync-inbox", func(ctx context.Context, use func(provider.ProviderSession) error) error {
		return owner.WithMailboxSync(ctx, inbox, nil, use)
	})
	lane.queue("mutation", owner.WithMutation)
	release()
	lane.want("mutation", "recovery", "sync-inbox", "sync-archive", "background-1", "background-2")
}

// A background command does not take the lane from a completed wait's
// follow-up: the handoff barrier holds it like any sync command.
func TestOwnerBackgroundWaitsForACompletedWaitHandoff(t *testing.T) {
	owner, session, logical := newBackgroundOwner(t, 22)
	view := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{view}); err != nil {
		t.Fatal(err)
	}
	type waitResult struct {
		handoff *SyncHandoff
		err     error
	}
	waited := make(chan waitResult, 1)
	go func() {
		_, handoff, err := owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
		waited <- waitResult{handoff, err}
	}()
	session.nextWait(t)
	session.completeWait()
	result := <-waited
	if result.err != nil || result.handoff == nil {
		t.Fatalf("WaitForChange() = %v, %v", result.handoff, result.err)
	}
	background := make(chan struct{}, 1)
	go func() {
		_ = owner.WithBackground(context.Background(), func(provider.ProviderSession) error { background <- struct{}{}; return nil })
	}()
	select {
	case <-background:
		t.Fatal("background command ran ahead of a completed wait's follow-up")
	case <-time.After(50 * time.Millisecond):
	}
	if err := owner.WithMailboxSync(context.Background(), view, result.handoff, func(provider.ProviderSession) error {
		select {
		case <-background:
			t.Error("background command ran during the follow-up")
		default:
		}
		return nil
	}); err != nil {
		t.Fatalf("follow-up = %v", err)
	}
	select {
	case <-background:
	case <-time.After(time.Second):
		t.Fatal("background command did not run after the follow-up")
	}
}

// A background command ends a provider wait, as a mutation does, rather than
// waiting for a minute-long IDLE before each batch.
func TestOwnerBackgroundPreemptsAProviderWait(t *testing.T) {
	owner, session, logical := newBackgroundOwner(t, 23)
	view := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{view}); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() {
		_, _, err := owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
		waited <- err
	}()
	session.nextWait(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := owner.WithBackground(ctx, func(provider.ProviderSession) error { return nil }); err != nil {
		t.Fatalf("WithBackground() = %v", err)
	}
	if err := <-waited; !errors.Is(err, context.Canceled) {
		t.Fatalf("preempted wait = %v, want context.Canceled", err)
	}
}

// A background command that has waited backgroundAging gets one turn ahead
// of queued sync pages (never ahead of a mutation or recovery), so a
// continuous sync stream, such as a big account's first sync, cannot hold a
// sweep off for good.
func TestOwnerGivesALongWaitingBackgroundCommandATurnAheadOfSync(t *testing.T) {
	previous := backgroundAging
	backgroundAging = 20 * time.Millisecond
	t.Cleanup(func() { backgroundAging = previous })
	owner, _, logical := newBackgroundOwner(t, 24)
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}}
	release := holdLane(t, owner)
	lane := &laneOrder{t: t, owner: owner}
	lane.queue("background", owner.WithBackground)
	lane.queue("sync-1", func(ctx context.Context, use func(provider.ProviderSession) error) error {
		return owner.WithMailboxSync(ctx, archive, nil, use)
	})
	lane.queue("sync-2", func(ctx context.Context, use func(provider.ProviderSession) error) error {
		return owner.WithMailboxSync(ctx, archive, nil, use)
	})
	lane.queue("mutation", owner.WithMutation)
	time.Sleep(3 * backgroundAging)
	release()
	lane.want("mutation", "background", "sync-1", "sync-2")
}
