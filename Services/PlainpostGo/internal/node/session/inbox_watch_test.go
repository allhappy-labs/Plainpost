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

func inboxAndArchive(t *testing.T) (*Owner, *arbiterSession, provider.MailboxRef, provider.MailboxRef) {
	t.Helper()
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{11}, 32))
	if err != nil {
		t.Fatal(err)
	}
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ARCHIVE", Epoch: 1}}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{inbox, archive}); err != nil {
		t.Fatal(err)
	}
	return owner, session, inbox, archive
}

// startSiblingWait grants ARCHIVE the account's one provider wait and
// returns the wait's result channel.
func startSiblingWait(t *testing.T, owner *Owner, session *arbiterSession, archive provider.MailboxRef) chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, handoff, err := owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: archive, Cursor: "caught-up", MaximumWait: time.Minute})
		owner.AbandonSync(handoff)
		done <- err
	}()
	if request := session.nextWait(t); request.Mailbox != archive {
		t.Fatalf("granted wait = %s, want ARCHIVE", request.Mailbox.Provider.ID)
	}
	return done
}

// New mail seen on INBOX's own connection must not wait out a sibling
// folder's IDLE on the account's connection: INBOX's page ends that wait at
// once, as a mutation does.
func TestOwnerInboxSyncNowEndsASiblingsWait(t *testing.T) {
	owner, session, inbox, archive := inboxAndArchive(t)
	waitDone := startSiblingWait(t, owner, session, archive)

	entered := make(chan struct{})
	commandDone := make(chan error, 1)
	go func() {
		commandDone <- owner.WithMailboxSyncNow(context.Background(), inbox, func(provider.ProviderSession) error {
			close(entered)
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("INBOX's page waited for the sibling's IDLE")
	}
	if err := <-commandDone; err != nil {
		t.Fatalf("WithMailboxSyncNow() = %v", err)
	}
	if err := <-waitDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("sibling wait = %v, want it ended for the page", err)
	}
}

// A page INBOX queued without preempting (a periodic reconcile) is let
// through as soon as its own connection sees new mail.
func TestOwnerPreemptWaitForQueuedLetsAQueuedPageThrough(t *testing.T) {
	owner, session, inbox, archive := inboxAndArchive(t)
	waitDone := startSiblingWait(t, owner, session, archive)

	entered := make(chan struct{})
	commandDone := make(chan error, 1)
	go func() {
		commandDone <- owner.WithMailboxSync(context.Background(), inbox, nil, func(provider.ProviderSession) error {
			close(entered)
			return nil
		})
	}()
	awaitOwner(t, owner, func() bool { return len(owner.commands) == 1 })
	select {
	case <-entered:
		t.Fatal("a plain sync page preempted the sibling's wait")
	case <-time.After(20 * time.Millisecond):
	}
	owner.PreemptWaitForQueued()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("the queued page still waited for the sibling's IDLE")
	}
	if err := <-commandDone; err != nil {
		t.Fatal(err)
	}
	if err := <-waitDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("sibling wait = %v, want it ended", err)
	}
}

// With no command queued, there is nothing to let through: the sibling's
// wait is left alone.
func TestOwnerPreemptWaitForQueuedLeavesAnIdleLaneAlone(t *testing.T) {
	owner, session, _, archive := inboxAndArchive(t)
	waitDone := startSiblingWait(t, owner, session, archive)
	owner.PreemptWaitForQueued()
	select {
	case err := <-waitDone:
		t.Fatalf("sibling wait ended without a queued command: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	session.completeWait()
	if err := <-waitDone; err != nil {
		t.Fatal(err)
	}
}

type watcherSession struct {
	*arbiterSession
	opened int
	err    error
}

type nopWatcher struct{}

func (nopWatcher) WaitForChange(context.Context, provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{}, errors.New("not used")
}
func (nopWatcher) Close() error { return nil }

func (session *watcherSession) OpenChangeWatcher() (provider.ChangeWatcher, error) {
	session.opened++
	return nopWatcher{}, session.err
}

func TestOwnerOpensChangeWatcherOnItsSession(t *testing.T) {
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{12}, 32))
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := &watcherSession{arbiterSession: newArbiterSession()}
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{inbox}); err != nil {
		t.Fatal(err)
	}
	if watcher, err := owner.OpenChangeWatcher(inbox); err != nil || watcher == nil || session.opened != 1 {
		t.Fatalf("OpenChangeWatcher() = %v, %v (opened %d)", watcher, err, session.opened)
	}
	other, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{13}, 32))
	if _, err := owner.OpenChangeWatcher(provider.MailboxRef{Logical: other, Provider: inbox.Provider}); err == nil {
		t.Fatal("opened a watcher for another logical mailbox")
	}
	_ = owner.Close()
	if _, err := owner.OpenChangeWatcher(inbox); err == nil {
		t.Fatal("a closed owner opened a watcher")
	}

	plain, err := New(logical, newArbiterSession())
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	var providerErr *provider.ProviderError
	if _, err := plain.OpenChangeWatcher(inbox); !errors.As(err, &providerErr) || providerErr.Tag != provider.TagUnsupported {
		t.Fatalf("OpenChangeWatcher() on a session without watchers = %v, want unsupported", err)
	}
}
