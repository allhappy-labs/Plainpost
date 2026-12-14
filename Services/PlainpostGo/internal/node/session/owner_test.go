package session

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// This is the starvation proof required for a shared Gmail command stream:
// all configured views wait through one owner, a repeatedly-renewing view
// cannot take a second grant before every other caught-up view, and a mutation
// gets the command boundary immediately after cancelling the active IDLE wait.
func TestOwnerRoundRobinsViewsAndPreemptsIDLEForMutation(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "ARCHIVE", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "SENT", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "TRASH", Epoch: 1}},
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.ConfigureProviderViews(views); err != nil {
		t.Fatalf("ConfigureProviderViews() = %v", err)
	}
	expected := sortedViewKeys(views)
	noisy := viewByKey(t, views, expected[1])

	commandEntered := make(chan struct{}, 1)
	commandRelease := make(chan struct{})
	commandDone := make(chan error, 1)
	go func() {
		commandDone <- owner.WithSession(context.Background(), func(provider.ProviderSession) error {
			commandEntered <- struct{}{}
			<-commandRelease
			return nil
		})
	}()
	<-commandEntered

	type waited struct {
		view    providerViewKey
		handoff *SyncHandoff
		err     error
	}
	results := make(chan waited, 8)
	startWait := func(view provider.MailboxRef) context.CancelFunc {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
			results <- waited{view: providerViewKeyFor(view), handoff: handoff, err: err}
		}()
		return cancel
	}
	cancels := make([]context.CancelFunc, 0, len(views)+1)
	for _, view := range views {
		cancels = append(cancels, startWait(view))
	}
	t.Cleanup(func() {
		for _, cancel := range cancels {
			cancel()
		}
		_ = owner.Close()
	})
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == len(views) })
	close(commandRelease)
	if err := <-commandDone; err != nil {
		t.Fatalf("WithSession() = %v", err)
	}

	if request := session.nextWait(t); providerViewKeyFor(request.Mailbox) != expected[0] {
		t.Fatalf("first round-robin wait = %#v, want %#v", providerViewKeyFor(request.Mailbox), expected[0])
	}
	session.completeWait()
	got := <-results
	if got.view != expected[0] || got.err != nil || got.handoff == nil {
		t.Fatalf("first wait = %#v, want successful %#v grant", got, expected[0])
	}
	if err := owner.WithSync(context.Background(), got.handoff, func(provider.ProviderSession) error { return nil }); err != nil {
		t.Fatalf("first follow-up sync = %v", err)
	}

	if request := session.nextWait(t); providerViewKeyFor(request.Mailbox) != expected[1] {
		t.Fatalf("second round-robin wait = %#v, want %#v", providerViewKeyFor(request.Mailbox), expected[1])
	}
	mutationEntered := make(chan struct{}, 1)
	mutationRelease := make(chan struct{})
	mutationDone := make(chan error, 1)
	go func() {
		mutationDone <- owner.WithMutation(context.Background(), func(provider.ProviderSession) error {
			mutationEntered <- struct{}{}
			<-mutationRelease
			return nil
		})
	}()
	if got := <-results; got.view != expected[1] || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("preempted noisy wait = %#v, want %#v/context.Canceled", got, expected[1])
	}
	select {
	case <-mutationEntered:
	case <-time.After(time.Second):
		t.Fatal("queued mutation did not reach the next safe command boundary")
	}

	// A noisy view immediately re-registers while the mutation owns the stream.
	// It must wait behind the remaining views, rather than reclaiming the next
	// lease merely because its previous wait was preempted.
	cancels = append(cancels, startWait(noisy))
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == 3 })
	close(mutationRelease)
	if err := <-mutationDone; err != nil {
		t.Fatalf("WithMutation() = %v", err)
	}
	for _, want := range []providerViewKey{expected[2], expected[3], expected[1]} {
		if request := session.nextWait(t); providerViewKeyFor(request.Mailbox) != want {
			t.Fatalf("round-robin wait = %#v, want %#v", providerViewKeyFor(request.Mailbox), want)
		}
		session.completeWait()
		got := <-results
		if got.view != want || got.err != nil || got.handoff == nil {
			t.Fatalf("view %#v wait = %#v, want successful grant", want, got)
		}
		if err := owner.WithSync(context.Background(), got.handoff, func(provider.ProviderSession) error { return nil }); err != nil {
			t.Fatalf("follow-up sync for %#v = %v", want, err)
		}
	}
}

// A provider change must not let one worker monopolize the shared session
// command lane. Each caught-up view gets one wait and its follow-up sync before
// any view is granted a second wait. This exercises the owner boundary with
// the same wait -> synchronize cycle used by the runtime, rather than testing
// only isolated wait grants.
func TestOwnerRoundRobinsSteadyStateWaitAndSynchronizeCycles(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "ARCHIVE", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "SENT", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}},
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
	expected := sortedViewKeys(views)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	commandEntered := make(chan struct{}, 1)
	commandRelease := make(chan struct{})
	commandDone := make(chan error, 1)
	go func() {
		commandDone <- owner.WithSession(ctx, func(provider.ProviderSession) error {
			commandEntered <- struct{}{}
			<-commandRelease
			return nil
		})
	}()
	<-commandEntered

	type synchronized struct{ key providerViewKey }
	synchronizedViews := make(chan synchronized, len(views)*2)
	done := make(chan struct{})
	var workers sync.WaitGroup
	for _, view := range views {
		view := view
		workers.Add(1)
		go func() {
			defer workers.Done()
			for round := 0; round < 2; round++ {
				signal, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
				if err != nil || signal.Kind != provider.SignalProviderChange {
					return
				}
				_ = owner.WithSync(ctx, handoff, func(provider.ProviderSession) error {
					synchronizedViews <- synchronized{key: providerViewKeyFor(view)}
					return nil
				})
			}
		}()
	}
	go func() {
		workers.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		_ = owner.Close()
		<-done
	})
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == len(views) })
	close(commandRelease)
	if err := <-commandDone; err != nil {
		t.Fatalf("setup command = %v", err)
	}

	for round := 0; round < 2; round++ {
		for _, want := range expected {
			request := session.nextWait(t)
			if got := providerViewKeyFor(request.Mailbox); got != want {
				t.Fatalf("round %d wait = %#v, want %#v", round+1, got, want)
			}
			session.completeWait()
			select {
			case got := <-synchronizedViews:
				if got.key != want {
					t.Fatalf("round %d synchronize = %#v, want %#v", round+1, got.key, want)
				}
			case <-time.After(time.Second):
				t.Fatalf("round %d synchronize for %#v did not complete", round+1, want)
			}
		}
		if round == 0 {
			awaitOwner(t, owner, func() bool { return len(owner.waiters) == len(views) })
		}
	}
	cancel()
	_ = owner.Close()
	<-done
}

// New mail arrives in INBOX, so INBOX takes every other wait while the other
// views rotate behind it: with one IDLE per account and six folders, a plain
// rotation left INBOX unwatched for minutes. No other view starves.
func TestOwnerGivesInboxEveryOtherWait(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "SENT", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}},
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
	key := func(id string) providerViewKey { return providerViewKey{id: id, epoch: 1} }
	// Every worker waits twice; INBOX's two rounds come first and third.
	order := []providerViewKey{key("INBOX"), key("DRAFTS"), key("INBOX"), key("SENT"), key("TRASH"), key("DRAFTS"), key("SENT"), key("TRASH")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	commandEntered := make(chan struct{}, 1)
	commandRelease := make(chan struct{})
	commandDone := make(chan error, 1)
	go func() {
		commandDone <- owner.WithSession(ctx, func(provider.ProviderSession) error {
			commandEntered <- struct{}{}
			<-commandRelease
			return nil
		})
	}()
	<-commandEntered

	type synchronized struct{ key providerViewKey }
	synchronizedViews := make(chan synchronized, len(views)*2)
	done := make(chan struct{})
	var workers sync.WaitGroup
	for _, view := range views {
		view := view
		workers.Add(1)
		go func() {
			defer workers.Done()
			for round := 0; round < 2; round++ {
				signal, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
				if err != nil || signal.Kind != provider.SignalProviderChange {
					return
				}
				_ = owner.WithSync(ctx, handoff, func(provider.ProviderSession) error {
					synchronizedViews <- synchronized{key: providerViewKeyFor(view)}
					return nil
				})
			}
		}()
	}
	go func() {
		workers.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		_ = owner.Close()
		<-done
	})
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == len(views) })
	close(commandRelease)
	if err := <-commandDone; err != nil {
		t.Fatalf("setup command = %v", err)
	}

	for index, want := range order {
		request := session.nextWait(t)
		if got := providerViewKeyFor(request.Mailbox); got != want {
			t.Fatalf("wait %d = %#v, want %#v", index+1, got, want)
		}
		session.completeWait()
		select {
		case got := <-synchronizedViews:
			if got.key != want {
				t.Fatalf("synchronize %d = %#v, want %#v", index+1, got.key, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("synchronize %d for %#v did not complete", index+1, want)
		}
	}
	cancel()
	_ = owner.Close()
	<-done
}

// A normal sync command follows a completed poll; it must not cancel a
// sibling's in-flight wait and thereby consume that view's poll opportunity.
// Mutations retain the explicit preemption path below.
func TestOwnerSyncCommandDoesNotPreemptActiveWait(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	view := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{view}); err != nil {
		t.Fatal(err)
	}

	type waitResult struct {
		handoff *SyncHandoff
		err     error
	}
	waitDone := make(chan waitResult, 1)
	go func() {
		_, handoff, err := owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
		waitDone <- waitResult{handoff: handoff, err: err}
	}()
	_ = session.nextWait(t)

	commandEntered := make(chan struct{}, 1)
	commandDone := make(chan error, 1)
	go func() {
		commandDone <- owner.WithSync(context.Background(), nil, func(provider.ProviderSession) error {
			commandEntered <- struct{}{}
			return nil
		})
	}()
	select {
	case <-commandEntered:
		t.Fatal("normal sync command preempted an active provider wait")
	case <-time.After(20 * time.Millisecond):
	}

	session.completeWait()
	result := <-waitDone
	if result.err != nil || result.handoff == nil {
		t.Fatalf("WaitForChange() = handoff %v, %v", result.handoff, result.err)
	}
	select {
	case <-commandEntered:
		t.Fatal("unrelated sync command consumed the completed wait handoff")
	case <-time.After(20 * time.Millisecond):
	}
	owner.AbandonSync(result.handoff)
	select {
	case <-commandEntered:
	case <-time.After(time.Second):
		t.Fatal("normal sync command did not run after active wait completed")
	}
	if err := <-commandDone; err != nil {
		t.Fatalf("WithSync() = %v", err)
	}
}

// Recovery first preempts discovery with WithSession, then must be able to
// enter its synchronization command before the worker reacquires IDLE. A
// normal WithSync intentionally does not preempt an active wait, so using it
// for this two-step recovery sequence leaves recovery behind the full wait.
func TestOwnerRecoverySyncPreemptsReacquiredIDLE(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{6}, 32))
	if err != nil {
		t.Fatal(err)
	}
	view := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{view}); err != nil {
		t.Fatal(err)
	}

	firstWaitDone := make(chan error, 1)
	go func() {
		_, _, waitErr := owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
		firstWaitDone <- waitErr
	}()
	_ = session.nextWait(t)
	if err := owner.WithSession(context.Background(), func(provider.ProviderSession) error { return nil }); err != nil {
		t.Fatalf("discovery preemption = %v", err)
	}
	if err := <-firstWaitDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("preempted discovery wait = %v, want context.Canceled", err)
	}

	secondWaitDone := make(chan error, 1)
	go func() {
		_, _, waitErr := owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
		secondWaitDone <- waitErr
	}()
	_ = session.nextWait(t) // The worker has already reacquired IDLE.

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	entered := make(chan struct{}, 1)
	err = owner.WithRecoverySync(ctx, func(provider.ProviderSession) error {
		entered <- struct{}{}
		return nil
	})
	if err != nil {
		t.Fatalf("recovery synchronization = %v; recovery command remained behind reacquired IDLE", err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("recovery synchronization did not reach the command lane")
	}
	select {
	case err := <-secondWaitDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("reacquired IDLE wait = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("reacquired IDLE wait was not preempted")
	}
}

func TestOwnerRequiresFollowUpSyncBeforeNextPoll(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "Sent", Epoch: 1}},
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.ConfigureProviderViews(views); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type waitResult struct {
		handoff *SyncHandoff
		err     error
	}
	results := make(chan waitResult, len(views))
	startWait := func(view provider.MailboxRef) {
		go func() {
			_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
			results <- waitResult{handoff: handoff, err: err}
		}()
	}
	startWait(views[0])
	if got := providerViewKeyFor(session.nextWait(t).Mailbox); got != providerViewKeyFor(views[0]) {
		t.Fatalf("first poll = %#v, want %#v", got, providerViewKeyFor(views[0]))
	}
	startWait(views[1])
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == 2 })
	session.completeWait()
	result := <-results
	if result.err != nil || result.handoff == nil {
		t.Fatalf("first WaitForChange() = handoff %v, %v", result.handoff, result.err)
	}
	select {
	case request := <-session.waits:
		t.Fatalf("next poll granted before follow-up sync: %#v", request)
	case <-time.After(20 * time.Millisecond):
	}

	commandEntered := make(chan struct{}, 1)
	commandRelease := make(chan struct{})
	commandDone := make(chan error, 1)
	go func() {
		commandDone <- owner.WithSync(ctx, result.handoff, func(provider.ProviderSession) error {
			commandEntered <- struct{}{}
			<-commandRelease
			return nil
		})
	}()
	select {
	case <-commandEntered:
	case <-time.After(time.Second):
		t.Fatal("follow-up sync did not acquire command lane")
	}
	select {
	case request := <-session.waits:
		t.Fatalf("next poll entered during follow-up sync: %#v", request)
	case <-time.After(20 * time.Millisecond):
	}
	close(commandRelease)
	if err := <-commandDone; err != nil {
		t.Fatalf("WithSync() = %v", err)
	}
	if got := providerViewKeyFor(session.nextWait(t).Mailbox); got != providerViewKeyFor(views[1]) {
		t.Fatalf("second poll = %#v, want %#v", got, providerViewKeyFor(views[1]))
	}
	cancel()
	if result := <-results; !errors.Is(result.err, context.Canceled) {
		t.Fatalf("second WaitForChange() = %v, want context.Canceled", result.err)
	}
}

func TestOwnerDoesNotLetUnrelatedCommandConsumeCompletedWaitHandoff(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "Sent", Epoch: 1}},
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.ConfigureProviderViews(views); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type waitResult struct {
		handoff *SyncHandoff
		err     error
	}
	waitDone := make(chan waitResult, len(views))
	startWait := func(view provider.MailboxRef) {
		go func() {
			_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
			waitDone <- waitResult{handoff: handoff, err: err}
		}()
	}
	startWait(views[0])
	if got := providerViewKeyFor(session.nextWait(t).Mailbox); got != providerViewKeyFor(views[0]) {
		t.Fatalf("first poll = %#v, want %#v", got, providerViewKeyFor(views[0]))
	}
	startWait(views[1])
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == len(views) })
	session.completeWait()
	result := <-waitDone
	if result.err != nil || result.handoff == nil {
		t.Fatalf("first WaitForChange() = handoff %v, %v", result.handoff, result.err)
	}

	wrongEntered := make(chan struct{}, 1)
	wrongDone := make(chan error, 1)
	go func() {
		wrongDone <- owner.WithSession(ctx, func(provider.ProviderSession) error {
			wrongEntered <- struct{}{}
			return nil
		})
	}()
	select {
	case <-wrongEntered:
		t.Fatal("unrelated command consumed the completed wait handoff")
	case <-time.After(20 * time.Millisecond):
	}
	correctEntered := make(chan struct{}, 1)
	correctDone := make(chan error, 1)
	go func() {
		correctDone <- owner.WithSync(ctx, result.handoff, func(provider.ProviderSession) error {
			correctEntered <- struct{}{}
			return nil
		})
	}()
	select {
	case <-correctEntered:
	case <-time.After(time.Second):
		t.Fatal("exact follow-up sync did not consume its completed wait handoff")
	}
	if err := <-correctDone; err != nil {
		t.Fatalf("exact follow-up sync = %v", err)
	}
	select {
	case <-wrongEntered:
	case <-time.After(time.Second):
		t.Fatal("unrelated command did not resume after exact follow-up sync")
	}
	if err := <-wrongDone; err != nil {
		t.Fatalf("unrelated command after exact follow-up = %v", err)
	}
}

func TestOwnerAbandonsCompletedWaitWhenProviderViewIsRetired(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "Sent", Epoch: 1}},
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.ConfigureProviderViews(views); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waitDone := make(chan error, len(views))
	startWait := func(view provider.MailboxRef) {
		go func() {
			_, _, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
			waitDone <- err
		}()
	}
	startWait(views[0])
	if got := providerViewKeyFor(session.nextWait(t).Mailbox); got != providerViewKeyFor(views[0]) {
		t.Fatalf("first poll = %#v, want %#v", got, providerViewKeyFor(views[0]))
	}
	startWait(views[1])
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == len(views) })
	session.completeWait()
	if err := <-waitDone; err != nil {
		t.Fatalf("first WaitForChange() = %v", err)
	}
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{views[1]}); err != nil {
		t.Fatalf("retire completed provider view = %v", err)
	}
	if got := providerViewKeyFor(session.nextWait(t).Mailbox); got != providerViewKeyFor(views[1]) {
		t.Fatalf("poll after retiring completed view = %#v, want %#v", got, providerViewKeyFor(views[1]))
	}
	cancel()
}

func TestOwnerAbandonsCompletedWaitWhenExactFollowUpIsCanceled(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "Sent", Epoch: 1}},
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.ConfigureProviderViews(views); err != nil {
		t.Fatal(err)
	}

	waitCtx, cancelWaits := context.WithCancel(context.Background())
	defer cancelWaits()
	type waitResult struct {
		handoff *SyncHandoff
		err     error
	}
	waitDone := make(chan waitResult, len(views))
	startWait := func(view provider.MailboxRef) {
		go func() {
			_, handoff, err := owner.WaitForChange(waitCtx, provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
			waitDone <- waitResult{handoff: handoff, err: err}
		}()
	}
	startWait(views[0])
	if got := providerViewKeyFor(session.nextWait(t).Mailbox); got != providerViewKeyFor(views[0]) {
		t.Fatalf("first poll = %#v, want %#v", got, providerViewKeyFor(views[0]))
	}
	startWait(views[1])
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == len(views) })
	session.completeWait()
	result := <-waitDone
	if result.err != nil || result.handoff == nil {
		t.Fatalf("first WaitForChange() = handoff %v, %v", result.handoff, result.err)
	}

	mutationEntered := make(chan struct{}, 1)
	mutationRelease := make(chan struct{})
	mutationDone := make(chan error, 1)
	go func() {
		mutationDone <- owner.WithMutation(context.Background(), func(provider.ProviderSession) error {
			mutationEntered <- struct{}{}
			<-mutationRelease
			return nil
		})
	}()
	<-mutationEntered
	followUpCtx, cancelFollowUp := context.WithCancel(context.Background())
	followUpDone := make(chan error, 1)
	followUpEntered := make(chan struct{}, 1)
	go func() {
		followUpDone <- owner.WithSync(followUpCtx, result.handoff, func(provider.ProviderSession) error {
			followUpEntered <- struct{}{}
			return nil
		})
	}()
	awaitOwner(t, owner, func() bool { return len(owner.commands) == 1 })
	cancelFollowUp()
	if err := <-followUpDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled exact follow-up = %v, want context.Canceled", err)
	}
	select {
	case <-followUpEntered:
		t.Fatal("canceled exact follow-up entered provider session")
	default:
	}
	close(mutationRelease)
	if err := <-mutationDone; err != nil {
		t.Fatalf("blocking mutation = %v", err)
	}
	if got := providerViewKeyFor(session.nextWait(t).Mailbox); got != providerViewKeyFor(views[1]) {
		t.Fatalf("poll after canceled exact follow-up = %#v, want %#v", got, providerViewKeyFor(views[1]))
	}
	cancelWaits()
}

func TestOwnerAcceptsValidatedGenericProviderCapabilities(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	session := newArbiterSession()
	session.capabilities = provider.ProviderCapabilities{
		Provider:       provider.ProviderGeneric,
		Authentication: provider.AuthenticationPassword,
		IMAPTransport:  provider.TransportImplicitTLS,
		SMTPTransport:  provider.TransportSTARTTLS,
		ChangeMode:     provider.ChangePoll,
		MoveMode:       provider.MoveUnsupported,
		DeleteMode:     provider.DeleteUnsupported,
		LabelMode:      provider.LabelFolderMembership,
		AppendMode:     provider.AppendUnsupported,
		SentPolicy:     provider.SentAppendRequired,
	}
	owner, err := New(logical, session)
	if err != nil {
		t.Fatalf("New(generic) = %v", err)
	}
	if owner.LogicalMailbox() != logical {
		t.Fatalf("LogicalMailbox() = %v, want %v", owner.LogicalMailbox(), logical)
	}
}

func sortedViewKeys(views []provider.MailboxRef) []providerViewKey {
	keys := make([]providerViewKey, 0, len(views))
	for _, view := range views {
		keys = append(keys, providerViewKeyFor(view))
	}
	sort.Slice(keys, func(left, right int) bool { return keys[left].before(keys[right]) })
	return keys
}

func viewByKey(t *testing.T, views []provider.MailboxRef, want providerViewKey) provider.MailboxRef {
	t.Helper()
	for _, view := range views {
		if providerViewKeyFor(view) == want {
			return view
		}
	}
	t.Fatalf("configured view %#v was not found", want)
	return provider.MailboxRef{}
}

func TestOwnerCancellationRemovesQueuedWaitTicket(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	view := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	owner, err := New(logical, newArbiterSession())
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{view}); err != nil {
		t.Fatal(err)
	}
	defer owner.Close()

	hold := make(chan struct{})
	entered := make(chan struct{}, 1)
	commandDone := make(chan error, 1)
	go func() {
		commandDone <- owner.WithSession(context.Background(), func(provider.ProviderSession) error {
			entered <- struct{}{}
			<-hold
			return nil
		})
	}()
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waitDone := make(chan error, 1)
	go func() {
		_, _, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
		waitDone <- err
	}()
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == 1 })
	cancel()
	if err := <-waitDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForChange() after queued cancellation = %v, want context.Canceled", err)
	}
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == 0 })
	close(hold)
	if err := <-commandDone; err != nil {
		t.Fatalf("WithSession() = %v", err)
	}
}

func TestOwnerMutationPreemptsQueuedSyncCommand(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{6}, 32))
	if err != nil {
		t.Fatal(err)
	}
	owner, err := New(logical, newArbiterSession())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()

	firstEntered := make(chan struct{}, 1)
	firstRelease := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- owner.WithSession(context.Background(), func(provider.ProviderSession) error {
			firstEntered <- struct{}{}
			<-firstRelease
			return nil
		})
	}()
	<-firstEntered

	syncEntered := make(chan struct{}, 1)
	syncDone := make(chan error, 1)
	go func() {
		syncDone <- owner.WithSession(context.Background(), func(provider.ProviderSession) error {
			syncEntered <- struct{}{}
			return nil
		})
	}()
	awaitOwner(t, owner, func() bool { return len(owner.commands) == 1 })

	mutationEntered := make(chan struct{}, 1)
	mutationRelease := make(chan struct{})
	mutationDone := make(chan error, 1)
	go func() {
		mutationDone <- owner.WithMutation(context.Background(), func(provider.ProviderSession) error {
			mutationEntered <- struct{}{}
			<-mutationRelease
			return nil
		})
	}()
	awaitOwner(t, owner, func() bool { return len(owner.commands) == 2 })
	close(firstRelease)
	if err := <-firstDone; err != nil {
		t.Fatalf("active WithSession() = %v", err)
	}
	select {
	case <-mutationEntered:
	case <-time.After(time.Second):
		t.Fatal("mutation did not preempt queued sync command")
	}
	select {
	case <-syncEntered:
		t.Fatal("queued sync reached session before queued mutation")
	default:
	}
	close(mutationRelease)
	if err := <-mutationDone; err != nil {
		t.Fatalf("WithMutation() = %v", err)
	}
	select {
	case <-syncEntered:
	case <-time.After(time.Second):
		t.Fatal("queued sync did not run after mutation completed")
	}
	if err := <-syncDone; err != nil {
		t.Fatalf("queued WithSession() = %v", err)
	}
}

func awaitOwner(t *testing.T, owner *Owner, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		owner.mu.Lock()
		ready := condition()
		owner.mu.Unlock()
		if ready {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("owner did not reach expected arbitration state")
}

type arbiterSession struct {
	waits        chan provider.ChangeRequest
	complete     chan struct{}
	capabilities provider.ProviderCapabilities
	mu           sync.Mutex
	closed       bool
}

func newArbiterSession() *arbiterSession {
	return &arbiterSession{waits: make(chan provider.ChangeRequest, 8), complete: make(chan struct{}, 8)}
}

func (session *arbiterSession) nextWait(t *testing.T) provider.ChangeRequest {
	t.Helper()
	select {
	case request := <-session.waits:
		return request
	case <-time.After(time.Second):
		t.Fatal("provider wait was not granted")
		return provider.ChangeRequest{}
	}
}

func (session *arbiterSession) completeWait() { session.complete <- struct{}{} }

func (session *arbiterSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (session *arbiterSession) Synchronize(context.Context, provider.SyncRequest) (provider.SyncPage, error) {
	return provider.SyncPage{}, errors.New("not used")
}
func (session *arbiterSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (session *arbiterSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	return provider.OperationOutcome{}, errors.New("not used")
}
func (session *arbiterSession) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	session.waits <- request
	select {
	case <-ctx.Done():
		return provider.ChangeSignal{}, ctx.Err()
	case <-session.complete:
		return provider.ChangeSignal{Mailbox: request.Mailbox, Kind: provider.SignalProviderChange}, nil
	}
}
func (session *arbiterSession) Capabilities() provider.ProviderCapabilities {
	if session.capabilities.Provider != "" {
		return session.capabilities
	}
	return provider.ProviderCapabilities{Provider: provider.ProviderGmail, Authentication: provider.AuthenticationOAuthBearer, IMAPTransport: provider.TransportImplicitTLS, SMTPTransport: provider.TransportImplicitTLS, ChangeMode: provider.ChangeIdle, MoveMode: provider.MoveNative, DeleteMode: provider.DeleteGmailTrash, LabelMode: provider.LabelGmailLabels, AppendMode: provider.AppendWithUID, SentPolicy: provider.SentProviderManaged}
}
func (session *arbiterSession) Close() error {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.closed = true
	return nil
}

var _ provider.ProviderSession = (*arbiterSession)(nil)

// holdLane runs one command that keeps the lane until the returned release is
// called, so a test can queue commands behind it in a known order.
func holdLane(t *testing.T, owner *Owner) func() {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- owner.WithSession(context.Background(), func(provider.ProviderSession) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	return func() {
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("lane-holding command = %v", err)
		}
	}
}

// Every view's queued page runs once per round in arrival order, except
// INBOX, which takes every other turn: during a first sync of a big account,
// INBOX does not wait a whole round of other folders' pages for each of its
// own.
func TestOwnerGivesInboxEveryOtherSyncTurn(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{11}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ref := func(id string) provider.MailboxRef {
		return provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: id, Epoch: 1}}
	}
	owner, err := New(logical, newArbiterSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	release := holdLane(t, owner)

	var mu sync.Mutex
	var order []string
	var pages sync.WaitGroup
	page := func(id string, then func()) {
		pages.Add(1)
		go func() {
			defer pages.Done()
			_ = owner.WithMailboxSync(context.Background(), ref(id), nil, func(provider.ProviderSession) error {
				mu.Lock()
				order = append(order, id)
				mu.Unlock()
				if then != nil {
					then()
				}
				return nil
			})
		}()
	}
	queued := func(count int) {
		awaitOwner(t, owner, func() bool { return len(owner.commands) == count })
	}
	page("ARCHIVE", nil)
	queued(1)
	page("SENT", nil)
	queued(2)
	// INBOX queues its next page while its first runs, as a worker does.
	page("INBOX", func() { page("INBOX", nil); queued(4) })
	queued(3)
	page("TRASH", nil)
	queued(4)
	release()
	pages.Wait()
	want := []string{"INBOX", "ARCHIVE", "INBOX", "SENT", "TRASH"}
	if len(order) != len(want) {
		t.Fatalf("pages ran %v, want %v", order, want)
	}
	for index := range want {
		if order[index] != want[index] {
			t.Fatalf("pages ran %v, want %v", order, want)
		}
	}
}

// While other views' first-sync pages keep the lane busy, a caught-up view
// still gets a short check between two pages, and a check that saw a change
// hands the lane straight to its own follow-up sync.
func TestOwnerCheckForChangeTakesATurnBetweenQueuedPages(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{12}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ref := func(id string) provider.MailboxRef {
		return provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: id, Epoch: 1}}
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{ref("INBOX"), ref("ARCHIVE")}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := owner.CheckForChange(context.Background(), provider.ChangeRequest{Mailbox: ref("INBOX"), Cursor: "caught-up", MaximumWait: time.Minute}); !errors.Is(err, provider.ErrInvalid) {
		t.Fatalf("CheckForChange(one minute) = %v, want ErrInvalid: a check must be short", err)
	}
	release := holdLane(t, owner)
	var mu sync.Mutex
	var order []string
	record := func(name string) {
		mu.Lock()
		order = append(order, name)
		mu.Unlock()
	}
	var running sync.WaitGroup
	archivePage := func() {
		running.Add(1)
		go func() {
			defer running.Done()
			_ = owner.WithMailboxSync(context.Background(), ref("ARCHIVE"), nil, func(provider.ProviderSession) error {
				record("ARCHIVE")
				return nil
			})
		}()
	}
	archivePage()
	awaitOwner(t, owner, func() bool { return len(owner.commands) == 1 })
	checked := make(chan error, 1)
	go func() {
		signal, handoff, err := owner.CheckForChange(context.Background(), provider.ChangeRequest{Mailbox: ref("INBOX"), Cursor: "caught-up", MaximumWait: 5 * time.Second})
		if err != nil || signal.Kind != provider.SignalProviderChange || handoff == nil {
			checked <- errors.Join(err, errors.New("check saw no change"))
			return
		}
		record("CHECK")
		// Another page queues before the follow-up does; the follow-up still
		// runs first.
		archivePage()
		awaitOwner(t, owner, func() bool { return len(owner.commands) == 2 })
		checked <- owner.WithMailboxSync(context.Background(), ref("INBOX"), handoff, func(provider.ProviderSession) error {
			record("INBOX")
			return nil
		})
	}()
	awaitOwner(t, owner, func() bool { return len(owner.commands) == 2 })
	release()
	if request := session.nextWait(t); request.MaximumWait != 5*time.Second || !request.Check {
		t.Fatalf("check wait = %v, want the 5 s check", request.MaximumWait)
	}
	session.completeWait()
	if err := <-checked; err != nil {
		t.Fatalf("check and follow-up = %v", err)
	}
	running.Wait()
	want := []string{"CHECK", "INBOX", "ARCHIVE", "ARCHIVE"}
	mu.Lock()
	defer mu.Unlock()
	if len(order) != len(want) {
		t.Fatalf("lane ran %v, want %v", order, want)
	}
	for index := range want {
		if order[index] != want[index] {
			t.Fatalf("lane ran %v, want %v", order, want)
		}
	}
}

// A sync of many pages keeps the lane between its pages: another view's
// IDLE, up to a minute long, is not granted between two of them, while the
// last page lets the waits back in.
func TestOwnerHoldsWaitsBetweenPagesOfOneSync(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{13}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ref := func(id string) provider.MailboxRef {
		return provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: id, Epoch: 1}}
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{ref("ARCHIVE"), ref("SENT")}); err != nil {
		t.Fatal(err)
	}
	page := func(more bool) {
		t.Helper()
		if err := owner.WithMailboxSync(context.Background(), ref("ARCHIVE"), nil, func(provider.ProviderSession) error {
			if more {
				owner.ContinueSync(ref("ARCHIVE"))
			}
			return nil
		}); err != nil {
			t.Fatalf("page = %v", err)
		}
	}
	page(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waited := make(chan error, 1)
	go func() {
		_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: ref("SENT"), Cursor: "caught-up", MaximumWait: time.Minute})
		owner.AbandonSync(handoff)
		waited <- err
	}()
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == 1 })
	select {
	case request := <-session.waits:
		t.Fatalf("wait for %s granted between two pages of one sync", request.Mailbox.Provider.ID)
	case <-time.After(50 * time.Millisecond):
	}
	page(true)
	select {
	case request := <-session.waits:
		t.Fatalf("wait for %s granted between two pages of one sync", request.Mailbox.Provider.ID)
	case <-time.After(50 * time.Millisecond):
	}
	page(false)
	if request := session.nextWait(t); request.Mailbox != ref("SENT") {
		t.Fatalf("wait after the last page = %#v", request.Mailbox)
	}
	session.completeWait()
	if err := <-waited; err != nil {
		t.Fatalf("wait = %v", err)
	}

	// A page that failed ends its sync's hold as well.
	page(true)
	owner.EndSync(ref("ARCHIVE"))
	go func() {
		_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: ref("SENT"), Cursor: "caught-up", MaximumWait: time.Minute})
		owner.AbandonSync(handoff)
		waited <- err
	}()
	session.nextWait(t)
	session.completeWait()
	if err := <-waited; err != nil {
		t.Fatalf("wait after EndSync = %v", err)
	}
}

// While other views' syncs hold the lane, a wait with a grant window gives
// up with ErrWaitNotGranted and leaves no waiter behind, so INBOX can check
// briefly instead of going unwatched.
func TestOwnerWaitForChangeWithinGivesUpWhileTheLaneIsHeld(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{14}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ref := func(id string) provider.MailboxRef {
		return provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: id, Epoch: 1}}
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{ref("INBOX"), ref("ARCHIVE")}); err != nil {
		t.Fatal(err)
	}
	owner.ContinueSync(ref("ARCHIVE"))
	_, _, err = owner.WaitForChangeWithin(context.Background(), provider.ChangeRequest{Mailbox: ref("INBOX"), Cursor: "caught-up", MaximumWait: time.Minute}, 30*time.Millisecond)
	if !errors.Is(err, ErrWaitNotGranted) {
		t.Fatalf("WaitForChangeWithin() = %v, want ErrWaitNotGranted", err)
	}
	owner.mu.Lock()
	waiters := len(owner.waiters)
	owner.mu.Unlock()
	if waiters != 0 {
		t.Fatalf("waiters after giving up = %d, want 0", waiters)
	}
	owner.EndSync(ref("ARCHIVE"))
	done := make(chan error, 1)
	go func() {
		_, handoff, err := owner.WaitForChangeWithin(context.Background(), provider.ChangeRequest{Mailbox: ref("INBOX"), Cursor: "caught-up", MaximumWait: time.Minute}, time.Second)
		owner.AbandonSync(handoff)
		done <- err
	}()
	session.nextWait(t)
	session.completeWait()
	if err := <-done; err != nil {
		t.Fatalf("granted WaitForChangeWithin() = %v", err)
	}
}

// Authoritative recovery runs on behalf of a mutation while its caller holds
// the view's sync worker, so a completed wait's handoff (whose follow-up page
// that worker would run) must not make it wait: it goes ahead like a
// mutation. Behind the handoff it would wait for good (conformance suite:
// a send's draft cleanup recovery against a worker holding a handoff).
func TestOwnerRecoverySyncGoesAheadOfACompletedWaitHandoff(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "Drafts", Epoch: 1}},
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.ConfigureProviderViews(views); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type waitResult struct {
		handoff *SyncHandoff
		err     error
	}
	waitDone := make(chan waitResult, len(views))
	startWait := func(view provider.MailboxRef) {
		go func() {
			_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
			waitDone <- waitResult{handoff: handoff, err: err}
		}()
	}
	startWait(views[0])
	session.nextWait(t)
	startWait(views[1])
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == len(views) })
	session.completeWait()
	if result := <-waitDone; result.err != nil || result.handoff == nil {
		t.Fatalf("WaitForChange() = handoff %v, %v", result.handoff, result.err)
	}
	recovered := make(chan error, 1)
	go func() {
		recovered <- owner.WithRecoverySync(ctx, func(provider.ProviderSession) error { return nil })
	}()
	select {
	case err := <-recovered:
		if err != nil {
			t.Fatalf("WithRecoverySync() = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("recovery sync waited behind a completed wait's handoff")
	}
}

// Recovery going ahead of a pending handoff keeps the handoff's barrier: no
// sibling view's wait is granted meanwhile, the handoff stays pending, and
// its exact follow-up is served once (a second use is refused).
func TestOwnerRecoverySyncKeepsTheHandoffBarrier(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "Sent", Epoch: 1}},
	}
	session := newArbiterSession()
	owner, err := New(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.ConfigureProviderViews(views); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type waitResult struct {
		handoff *SyncHandoff
		err     error
	}
	waitDone := make(chan waitResult, len(views))
	startWait := func(view provider.MailboxRef) {
		go func() {
			_, handoff, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: view, Cursor: "caught-up", MaximumWait: time.Minute})
			waitDone <- waitResult{handoff: handoff, err: err}
		}()
	}
	startWait(views[0])
	session.nextWait(t)
	startWait(views[1])
	awaitOwner(t, owner, func() bool { return len(owner.waiters) == len(views) })
	session.completeWait()
	result := <-waitDone
	if result.err != nil || result.handoff == nil {
		t.Fatalf("WaitForChange() = handoff %v, %v", result.handoff, result.err)
	}
	for range 2 {
		if err := owner.WithRecoverySync(ctx, func(provider.ProviderSession) error { return nil }); err != nil {
			t.Fatalf("WithRecoverySync() = %v", err)
		}
	}
	select {
	case request := <-session.waits:
		t.Fatalf("a sibling wait (%s) was granted while the handoff was pending", request.Mailbox.Provider.ID)
	case <-time.After(50 * time.Millisecond):
	}
	owner.mu.Lock()
	pending := owner.pendingHandoff != nil && owner.pendingHandoff.id == result.handoff.id
	owner.mu.Unlock()
	if !pending {
		t.Fatal("recovery consumed the pending handoff")
	}
	served := 0
	if err := owner.WithMailboxSync(ctx, views[0], result.handoff, func(provider.ProviderSession) error { served++; return nil }); err != nil || served != 1 {
		t.Fatalf("handoff follow-up = %v, served %d", err, served)
	}
	if err := owner.WithMailboxSync(ctx, views[0], result.handoff, func(provider.ProviderSession) error { served++; return nil }); err == nil || served != 1 {
		t.Fatalf("second use of the handoff = %v, served %d; want refused", err, served)
	}
}
