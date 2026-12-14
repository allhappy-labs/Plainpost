package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/retention"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestNodePlatformStartsWorkersOncePerLifetime(t *testing.T) {
	platform := &nodePlatform{}
	first, cancel := context.WithCancel(context.Background())
	if !platform.claimRun(first) || platform.claimRun(first) {
		t.Fatal("a running lifetime must not start a second set of workers")
	}
	cancel()
	if !platform.claimRun(context.Background()) {
		t.Fatal("a new lifetime after the old one ended must start workers again")
	}
}

func laneTestIDs(t *testing.T) (identity.AccountID, identity.LogicalMailboxID) {
	t.Helper()
	account, err := identity.ParseAccountID("10000000-0000-4000-8000-000000000802")
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 32)
	raw[31] = 1
	box, err := identity.NewLogicalMailboxID(raw)
	if err != nil {
		t.Fatal(err)
	}
	return account, box
}

// laneProviderSession satisfies session.New; the lane tests never call it.
type laneProviderSession struct{ provider.ProviderSession }

func (laneProviderSession) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{Provider: provider.ProviderGmail, Authentication: provider.AuthenticationOAuthBearer, IMAPTransport: provider.TransportImplicitTLS, SMTPTransport: provider.TransportImplicitTLS, ChangeMode: provider.ChangeIdle, MoveMode: provider.MoveNative, DeleteMode: provider.DeleteGmailTrash, LabelMode: provider.LabelGmailLabels, AppendMode: provider.AppendWithUID, SentPolicy: provider.SentProviderManaged}
}

func laneTestOwner(t *testing.T, box identity.LogicalMailboxID) *nodesync.SessionOwner {
	t.Helper()
	owner, err := nodesession.New(box, laneProviderSession{})
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

func TestNodePlatformLaneIsUnavailableUntilWorkersStart(t *testing.T) {
	platform := newNodePlatform(nil)
	account, box := laneTestIDs(t)
	if platform.Lane == nil || platform.Ingest == nil {
		t.Fatal("lane and ingest registry must exist from construction")
	}
	called := false
	err := platform.Lane(context.Background(), account, box, func(provider.ProviderSession) error { called = true; return nil })
	if !errors.Is(err, ingest.ErrMailboxUnavailable) || called {
		t.Fatalf("lane before workers = %v, called=%v", err, called)
	}
}

func TestNodeMailboxLaneNeedsReadinessAndAnOwnerForTheMailbox(t *testing.T) {
	account, box := laneTestIDs(t)
	noOwners := func() []*nodesync.SessionOwner { return nil }
	fn := func(provider.ProviderSession) error { t.Fatal("ran without an owner"); return nil }
	if err := nodeMailboxLane(account, noOwners, nil)(context.Background(), account, box, fn); !errors.Is(err, ingest.ErrMailboxUnavailable) {
		t.Fatalf("no owner = %v", err)
	}
	notReady := errors.New("not ready")
	// The runtime not ready (stopping, not admitting mutations yet, recovery owning the
	// lane) is a lane that never started: ErrMailboxUnavailable, with the cause kept.
	if err := nodeMailboxLane(account, noOwners, func(context.Context) error { return notReady })(context.Background(), account, box, fn); !errors.Is(err, notReady) || !errors.Is(err, ingest.ErrMailboxUnavailable) {
		t.Fatalf("not ready = %v", err)
	}
}

func TestNodeMailboxLaneRefusesAnotherAccount(t *testing.T) {
	account, box := laneTestIDs(t)
	other, err := identity.ParseAccountID("10000000-0000-4000-8000-000000000803")
	if err != nil {
		t.Fatal(err)
	}
	owner := laneTestOwner(t, box)
	lane := nodeMailboxLane(account, func() []*nodesync.SessionOwner { return []*nodesync.SessionOwner{owner} }, nil)
	fn := func(provider.ProviderSession) error { t.Fatal("ran for another account"); return nil }
	if err := lane(context.Background(), other, box, fn); !errors.Is(err, mail.ErrConflict) || !errors.Is(err, ingest.ErrMailboxUnavailable) {
		t.Fatalf("other account = %v", err)
	}
}

func TestNodeMailboxLaneRunsOnTheCurrentOwner(t *testing.T) {
	account, box := laneTestIDs(t)
	owner := laneTestOwner(t, box)
	lane := nodeMailboxLane(account, func() []*nodesync.SessionOwner { return []*nodesync.SessionOwner{nil, owner} }, func(context.Context) error { return nil })
	var got provider.ProviderSession
	if err := lane(context.Background(), account, box, func(session provider.ProviderSession) error { got = session; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.(laneProviderSession); !ok {
		t.Fatalf("lane ran on %T, want the owner's session", got)
	}
}

func TestNodeMailboxLaneRejectsAnOwnerReplacedWhileWaiting(t *testing.T) {
	account, box := laneTestIDs(t)
	first, second := laneTestOwner(t, box), laneTestOwner(t, box)
	var current atomic.Pointer[nodesync.SessionOwner]
	current.Store(first)
	looked := make(chan struct{})
	var once sync.Once
	lane := nodeMailboxLane(account, func() []*nodesync.SessionOwner {
		owners := []*nodesync.SessionOwner{current.Load()}
		once.Do(func() { close(looked) })
		return owners
	}, nil)
	// Hold the first owner's lane so the lane call has to wait for it.
	release, held := make(chan struct{}), make(chan struct{})
	go func() {
		_ = first.WithMutation(context.Background(), func(provider.ProviderSession) error { close(held); <-release; return nil })
	}()
	<-held
	result := make(chan error, 1)
	go func() {
		result <- lane(context.Background(), account, box, func(provider.ProviderSession) error {
			t.Error("ran on a replaced owner")
			return nil
		})
	}()
	<-looked
	current.Store(second)
	close(release)
	if err := <-result; !errors.Is(err, ingest.ErrMailboxUnavailable) {
		t.Fatalf("replaced owner = %v", err)
	}
}

func TestNodeMailboxLaneReportsAWaitThatEndedAsNotStarted(t *testing.T) {
	account, box := laneTestIDs(t)
	owner := laneTestOwner(t, box)
	lane := nodeMailboxLane(account, func() []*nodesync.SessionOwner { return []*nodesync.SessionOwner{owner} }, nil)
	release, held := make(chan struct{}), make(chan struct{})
	go func() {
		_ = owner.WithMutation(context.Background(), func(provider.ProviderSession) error { close(held); <-release; return nil })
	}()
	<-held
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := lane(ctx, account, box, func(provider.ProviderSession) error { t.Error("ran after the wait ended"); return nil })
	if !errors.Is(err, ingest.ErrMailboxUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a wait that ended = %v", err)
	}
}

func TestNodeMailboxLaneKeepsTheErrorOfWorkThatStarted(t *testing.T) {
	account, box := laneTestIDs(t)
	owner := laneTestOwner(t, box)
	lane := nodeMailboxLane(account, func() []*nodesync.SessionOwner { return []*nodesync.SessionOwner{owner} }, func(context.Context) error { return nil })
	applyErr := provider.NewError(provider.TagUnavailable, provider.RetryReconcileFirst, 0, nil)
	err := lane(context.Background(), account, box, func(provider.ProviderSession) error { return applyErr })
	if errors.Is(err, ingest.ErrMailboxUnavailable) || !errors.Is(err, applyErr) {
		t.Fatalf("an error after the work started = %v; it must not read as not started", err)
	}
}

func TestNodePlatformBackgroundLaneIsUnavailableUntilWorkersStart(t *testing.T) {
	platform := newNodePlatform(nil)
	account, box := laneTestIDs(t)
	if platform.BackgroundLane == nil {
		t.Fatal("the background lane must exist from construction")
	}
	called := false
	err := platform.BackgroundLane(context.Background(), account, box, func(provider.ProviderSession) error { called = true; return nil })
	if !errors.Is(err, ingest.ErrMailboxUnavailable) || called {
		t.Fatalf("background lane before workers = %v, called=%v", err, called)
	}
}

// The background lane keeps the mailbox lane's guards and runs on the owner's
// background class: a mutation queued after it still goes first.
func TestNodeBackgroundMailboxLaneYieldsToAMutation(t *testing.T) {
	account, box := laneTestIDs(t)
	owner := laneTestOwner(t, box)
	owners := func() []*nodesync.SessionOwner { return []*nodesync.SessionOwner{owner} }
	background := nodeBackgroundMailboxLane(account, owners, func(context.Context) error { return nil })
	other, err := identity.ParseAccountID("10000000-0000-4000-8000-000000000803")
	if err != nil {
		t.Fatal(err)
	}
	if err := background(context.Background(), other, box, func(provider.ProviderSession) error { t.Fatal("ran for another account"); return nil }); !errors.Is(err, ingest.ErrMailboxUnavailable) {
		t.Fatalf("other account = %v", err)
	}
	release, held := make(chan struct{}), make(chan struct{})
	go func() {
		_ = owner.WithSession(context.Background(), func(provider.ProviderSession) error { close(held); <-release; return nil })
	}()
	<-held
	var mu sync.Mutex
	var order []string
	ran := func(name string) func(provider.ProviderSession) error {
		return func(provider.ProviderSession) error { mu.Lock(); order = append(order, name); mu.Unlock(); return nil }
	}
	done := make(chan error, 2)
	go func() { done <- background(context.Background(), account, box, ran("background")) }()
	time.Sleep(20 * time.Millisecond)
	go func() {
		done <- nodeMailboxLane(account, owners, nil)(context.Background(), account, box, ran("mutation"))
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if len(order) != 2 || order[0] != "mutation" || order[1] != "background" {
		t.Fatalf("lane order = %v, want the mutation before the background work", order)
	}
}

func TestFinishedRecordCleanupKeepsSevenDaysUnlessConfigured(t *testing.T) {
	repository := &nodepostgres.Repository{}
	worker := newFinishedRecordCleanup(repository, 0)
	if worker.Store != repository || worker.Retention != retention.DefaultRetention || worker.Log == nil || worker.Now == nil {
		t.Fatalf("default cleanup = %#v, want the repository, 7 days and a log", worker)
	}
	if worker := newFinishedRecordCleanup(repository, 30*24*time.Hour); worker.Retention != 30*24*time.Hour {
		t.Fatalf("configured retention = %v, want 30 days", worker.Retention)
	}
}

// Each runtime lifetime starts its own finished-record cleanup over the lifetime's
// repository, with the operator's retention.
func TestNodePlatformStartsTheFinishedRecordCleanupWithItsWorkers(t *testing.T) {
	platform := newNodePlatform(nil)
	platform.recordRetention = 3 * 24 * time.Hour
	account, _ := laneTestIDs(t)
	if platform.currentRecordCleanup() != nil {
		t.Fatal("no cleanup may run before the workers start")
	}
	repository := &nodepostgres.Repository{}
	lifetime, cancel := context.WithCancel(context.Background())
	cancel() // the workers started here return at once
	platform.startWorkers(lifetime, nodePlatformWorkerDependencies{Account: account, Repository: repository})
	cleanup := platform.currentRecordCleanup()
	if cleanup == nil || cleanup.Store != repository || cleanup.Retention != 3*24*time.Hour {
		t.Fatalf("cleanup = %#v, want one over the lifetime's repository with the configured retention", cleanup)
	}
	next, cancelNext := context.WithCancel(context.Background())
	cancelNext()
	nextRepository := &nodepostgres.Repository{}
	platform.startWorkers(next, nodePlatformWorkerDependencies{Account: account, Repository: nextRepository})
	if again := platform.currentRecordCleanup(); again == cleanup || again.Store != nextRepository {
		t.Fatal("a new lifetime must start its own cleanup")
	}
}

// The search rebuilder runs with each lifetime's workers, over the lifetime's
// repository and account, and StopJobs stops it and waits for it (P0-6 F3), so
// it is part of what a runtime stop retires before an erase's workers_stopped.
func TestStartWorkersRunsTheSearchRebuilder(t *testing.T) {
	platform := newNodePlatform(nil)
	account, _ := laneTestIDs(t)
	if rebuilder, _ := platform.currentSearchRebuilder(); rebuilder != nil {
		t.Fatal("no rebuilder may run before the workers start")
	}
	repository := &nodepostgres.Repository{}
	lifetime, cancel := context.WithCancel(context.Background())
	defer cancel()
	platform.startWorkers(lifetime, nodePlatformWorkerDependencies{Account: account, Repository: repository})
	rebuilder, done := platform.currentSearchRebuilder()
	if rebuilder == nil || rebuilder.Repository != repository || rebuilder.Account != account {
		t.Fatalf("rebuilder = %#v, want one over the lifetime's repository and account", rebuilder)
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	if err := platform.StopJobs(stopCtx); err != nil {
		t.Fatalf("StopJobs = %v", err)
	}
	select {
	case <-done:
	default:
		t.Fatal("StopJobs returned before the rebuilder did")
	}
	if lifetime.Err() != nil {
		t.Fatal("StopJobs must stop the rebuilder without ending the lifetime")
	}
}

// laneSearchSession is a provider session that searches text.
type laneSearchSession struct {
	laneProviderSession
	requests chan provider.TextSearch
	result   provider.TextSearchResult
}

func (session laneSearchSession) SearchText(_ context.Context, request provider.TextSearch) (provider.TextSearchResult, error) {
	session.requests <- request
	return session.result, nil
}

func TestNodeProviderSearcherRunsOnTheOwnersSessionWithTheMailAccountsMailboxes(t *testing.T) {
	account, box := laneTestIDs(t)
	ref := provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: box, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 7}, RawID: "9"}
	session := laneSearchSession{requests: make(chan provider.TextSearch, 1), result: provider.TextSearchResult{Refs: []provider.ProviderMessageRef{ref}}}
	owner, err := nodesession.New(box, session)
	if err != nil {
		t.Fatal(err)
	}
	mailboxes := []provider.TextSearchMailbox{{Ref: ref.Mailbox, Role: provider.SpecialUseInbox}}
	var asked []identity.LogicalMailboxID
	searcher := nodeProviderSearcher(account, func() []*nodesync.SessionOwner { return []*nodesync.SessionOwner{nil, owner} }, func(_ context.Context, got identity.AccountID, logical identity.LogicalMailboxID) ([]provider.TextSearchMailbox, error) {
		if got != account {
			t.Errorf("mailboxes asked for %s", got)
		}
		asked = append(asked, logical)
		return mailboxes, nil
	})
	result, err := searcher(context.Background(), account, box, provider.TextSearch{Query: "zebra", Limit: 200})
	if err != nil || len(result.Refs) != 1 || result.Refs[0] != ref {
		t.Fatalf("search = %+v, %v", result, err)
	}
	request := <-session.requests
	if request.Query != "zebra" || request.Limit != 200 || len(request.Mailboxes) != 1 || request.Mailboxes[0] != mailboxes[0] || len(asked) != 1 || asked[0] != box {
		t.Fatalf("provider request = %+v (mailboxes asked for %v)", request, asked)
	}
}

// Every way the provider can't be asked is an error (the page reports
// bodySearched false): another account, no owner, a session that can't
// search text, an unreadable or empty mailbox list.
func TestNodeProviderSearcherRefusesWhatItCannotAsk(t *testing.T) {
	account, box := laneTestIDs(t)
	other, err := identity.ParseAccountID("10000000-0000-4000-8000-000000000803")
	if err != nil {
		t.Fatal(err)
	}
	searching := laneSearchSession{requests: make(chan provider.TextSearch, 8)}
	searchOwner, err := nodesession.New(box, searching)
	if err != nil {
		t.Fatal(err)
	}
	plainOwner := laneTestOwner(t, box)
	one := func(context.Context, identity.AccountID, identity.LogicalMailboxID) ([]provider.TextSearchMailbox, error) {
		return []provider.TextSearchMailbox{{Ref: provider.MailboxRef{Logical: box, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}, Role: provider.SpecialUseInbox}}, nil
	}
	owners := func(owner *nodesync.SessionOwner) func() []*nodesync.SessionOwner {
		return func() []*nodesync.SessionOwner { return []*nodesync.SessionOwner{owner} }
	}
	for name, fixture := range map[string]struct {
		searcher func(context.Context, identity.AccountID, identity.LogicalMailboxID, provider.TextSearch) (provider.TextSearchResult, error)
		account  identity.AccountID
		want     error
	}{
		"another account":  {nodeProviderSearcher(account, owners(searchOwner), one), other, mail.ErrConflict},
		"no owner":         {nodeProviderSearcher(account, owners(nil), one), account, provider.ErrSearchUnsupported},
		"no text searcher": {nodeProviderSearcher(account, owners(plainOwner), one), account, provider.ErrSearchUnsupported},
		"no mailboxes": {nodeProviderSearcher(account, owners(searchOwner), func(context.Context, identity.AccountID, identity.LogicalMailboxID) ([]provider.TextSearchMailbox, error) {
			return nil, nil
		}), account, provider.ErrSearchUnsupported},
		"mailboxes failing": {nodeProviderSearcher(account, owners(searchOwner), func(context.Context, identity.AccountID, identity.LogicalMailboxID) ([]provider.TextSearchMailbox, error) {
			return nil, provider.ErrResourceLimit
		}), account, provider.ErrResourceLimit},
		"zero account": {nodeProviderSearcher(identity.AccountID{}, owners(searchOwner), one), identity.AccountID{}, mail.ErrConflict},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := fixture.searcher(context.Background(), fixture.account, box, provider.TextSearch{Query: "zebra", Limit: 200}); !errors.Is(err, fixture.want) {
				t.Fatalf("search = %v; want %v", err, fixture.want)
			}
		})
	}
	if len(searching.requests) != 0 {
		t.Fatal("a refused search reached the provider")
	}
}
