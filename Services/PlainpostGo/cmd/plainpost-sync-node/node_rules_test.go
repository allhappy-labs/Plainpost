package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/archivefolder"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Node evaluates mail rules in the ingest commit, after the follow-up reply hook and before
// the snooze wake hook, and advertises rules.v1.
func TestNodeRegistersTheRulesHookAfterTheReplyHook(t *testing.T) {
	platform := newNodePlatform(nil)
	var names []string
	var hook ingest.Hook
	for _, registered := range platform.Ingest.Hooks() {
		names = append(names, registered.Name())
		if registered.Name() == rules.HookName {
			hook = registered
		}
	}
	if !slices.Equal(names, []string{"follow_up_replies", "rules", "snooze_wake"}) {
		t.Fatalf("ingest hooks = %v", names)
	}
	if _, ok := hook.(rules.Hook); !ok {
		t.Fatalf("rules hook is %T", hook)
	}
	// Rules leave mail that snooze brings back alone: the hook asks the repository.
	repository := &nodepostgres.Repository{}
	for _, registered := range newNodePlatform(repository).Ingest.Hooks() {
		if found, ok := registered.(rules.Hook); ok {
			if snoozed, isRepository := found.Snoozed.(*nodepostgres.Repository); !isRepository || snoozed != repository {
				t.Fatalf("the rules hook asks %T about snooze returns, want the repository", found.Snoozed)
			}
		}
	}
	if !slices.Contains(nodeFeatures(tenant.Single), "rules.v1") {
		t.Fatal("rules.v1 is not advertised")
	}
}

// The rules worker runs on the platform's action queue, so its moves go through the
// mailbox lane and wait (ErrMailboxUnavailable) until the runtime's owners exist.
func TestNodeRulesWorkerRunsOnThePlatformActionQueue(t *testing.T) {
	platform := newNodePlatform(nil)
	account, box := laneTestIDs(t)
	worker := newRulesWorker(platform, nodePlatformWorkerDependencies{Account: account})
	queue, ok := worker.Runner.(ingest.ActionQueue)
	if !ok || queue.Lane == nil || worker.Account != account || !strings.HasPrefix(worker.Owner, "rules-") || worker.Now == nil {
		t.Fatalf("rules worker = %#v", worker)
	}
	if _, err := worker.Runner.Run(context.Background(), account, box, provider.Operation{ID: "rule-1", Kind: provider.OperationMove}); !errors.Is(err, ingest.ErrMailboxUnavailable) {
		t.Fatalf("runner before the workers start = %v, want ErrMailboxUnavailable", err)
	}
}

// Skip Inbox and the client archive mutation share the platform's Archive folder ensurer,
// so a missing Archive is created once for both.
func TestNodeArchiveFolderEnsurerServesRulesAndTheArchiveMutation(t *testing.T) {
	platform := newNodePlatform(nil)
	account, _ := laneTestIDs(t)
	if platform.archiveFolders == nil || platform.archiveFolders.Lane == nil || platform.archiveFolders.Runtime == nil {
		t.Fatalf("archive folder ensurer = %#v", platform.archiveFolders)
	}
	if worker := newRulesWorker(platform, nodePlatformWorkerDependencies{Account: account}); worker.CreateArchive == nil {
		t.Fatal("Skip Inbox never creates a missing Archive")
	}
	if starter, ok := platformArchiveFolders(platform).(*archivefolder.Ensurer); !ok || starter != platform.archiveFolders {
		t.Fatalf("archive mutation ensurer = %#v", platformArchiveFolders(platform))
	}
	if platformArchiveFolders(nil) != nil {
		t.Fatal("no platform still names an ensurer")
	}
}

// With a repository, each rules pass also runs devices' existing-mail requests, and with
// a way to read the Node's own device ID it publishes rule status.
func TestNodeRulesWorkerAppliesExistingMailRequestsAndPublishesStatus(t *testing.T) {
	platform := newNodePlatform(nil)
	account, _ := laneTestIDs(t)
	if worker := newRulesWorker(platform, nodePlatformWorkerDependencies{Account: account}); worker.Apply != nil || worker.AfterPass != nil {
		t.Fatal("a worker without a repository has an apply or status step")
	}
	worker := newRulesWorker(platform, nodePlatformWorkerDependencies{Account: account, Repository: &nodepostgres.Repository{}})
	if worker.Apply == nil {
		t.Fatal("the rules worker never runs existing-mail requests")
	}
	if worker.AfterPass != nil {
		t.Fatal("rule status is written without a way to read the Node's device ID")
	}
	worker = newRulesWorker(platform, nodePlatformWorkerDependencies{Account: account, Repository: &nodepostgres.Repository{},
		NodeIdentity: func(context.Context) identity.DeviceID { return identity.DeviceID{} }})
	if worker.AfterPass == nil {
		t.Fatal("the rules worker never publishes rule status")
	}
}

// The rules worker asks the sync runtime to reconcile each mailbox its moves left, so a
// generic IMAP Inbox drops the moved mail within seconds, not at its periodic sweep.
func TestNodeRulesWorkerReconcilesTheMailboxesItsMovesLeft(t *testing.T) {
	platform := newNodePlatform(nil)
	account, box := laneTestIDs(t)
	if worker := newRulesWorker(platform, nodePlatformWorkerDependencies{Account: account}); worker.AfterMoves != nil {
		t.Fatal("a worker without the runtime's reconcile reports its moves")
	}
	var requested []provider.MailboxRef
	worker := newRulesWorker(platform, nodePlatformWorkerDependencies{Account: account,
		MailboxReconcile: func(got identity.AccountID, mailbox provider.MailboxRef) bool {
			if got != account {
				t.Errorf("reconcile account = %v, want %v", got, account)
			}
			requested = append(requested, mailbox)
			return true
		}})
	if worker.AfterMoves == nil {
		t.Fatal("the rules worker never asks for its source mailboxes' reconcile")
	}
	inbox := provider.MailboxRef{Logical: box, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	worker.AfterMoves(context.Background(), []provider.MailboxRef{inbox})
	if len(requested) != 1 || requested[0] != inbox {
		t.Fatalf("reconciles requested = %v, want INBOX once", requested)
	}
}

// The Node's device ID is read when status is first needed, and again while it can't be
// (at most every 30 s); the rules waiting for it are kept, not dropped.
func TestRuleStatusWaitsForTheNodeIdentityAndKeepsItsRules(t *testing.T) {
	account, _ := laneTestIDs(t)
	clock := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	lookups := 0
	publisher := &ruleStatusPublisher{account: account, repository: &nodepostgres.Repository{}, now: func() time.Time { return clock }, unpublished: map[string]bool{},
		nodeIdentity: func(context.Context) identity.DeviceID { lookups++; return identity.DeviceID{} }}
	publisher.publish(context.Background(), nil)
	if lookups != 0 {
		t.Fatal("the identity was read with nothing to publish")
	}
	publisher.publish(context.Background(), []string{"block"})
	publisher.publish(context.Background(), []string{"news"})
	if lookups != 1 {
		t.Fatalf("lookups = %d; want one within the retry wait", lookups)
	}
	clock = clock.Add(nodeIdentityRetryWait)
	publisher.publish(context.Background(), nil)
	if lookups != 2 {
		t.Fatalf("lookups = %d; want a retry after the wait", lookups)
	}
	if !publisher.unpublished["block"] || !publisher.unpublished["news"] {
		t.Fatalf("unpublished = %v; want both rules kept for when the identity is readable", publisher.unpublished)
	}
}

type recordingJunkRoles struct {
	calls []identity.LogicalMailboxID
	fail  map[identity.LogicalMailboxID]bool
}

func (r *recordingJunkRoles) EnsureIMAPJunkRole(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID) (bool, error) {
	r.calls = append(r.calls, logical)
	if r.fail[logical] {
		return false, errors.New("discovery failed")
	}
	return true, nil
}

// The once-per-start Junk-role pass waits for the runtime to admit mutations, then
// tries every generic account once; a failure is logged and the others still run.
func TestNodeJunkRolePassWaitsForTheRuntimeAndTriesEachAccountOnce(t *testing.T) {
	account, first := laneTestIDs(t)
	second := identity.LogicalMailboxID{7}
	upgrader := &recordingJunkRoles{fail: map[identity.LogicalMailboxID]bool{first: true}}
	notReady := 2
	ready := func(context.Context) error {
		if notReady > 0 {
			notReady--
			return errors.New("runtime starting")
		}
		return nil
	}
	list := func(context.Context, identity.AccountID) ([]identity.LogicalMailboxID, error) {
		return []identity.LogicalMailboxID{first, second}, nil
	}
	ensureIMAPJunkRoles(context.Background(), account, ready, list, upgrader, time.Millisecond)
	if notReady != 0 || !slices.Equal(upgrader.calls, []identity.LogicalMailboxID{first, second}) {
		t.Fatalf("not ready left %d, calls %v", notReady, upgrader.calls)
	}

	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	never := &recordingJunkRoles{}
	ensureIMAPJunkRoles(stopped, account, func(context.Context) error { return errors.New("stopping") }, list, never, time.Millisecond)
	if len(never.calls) != 0 {
		t.Fatalf("a stopped runtime ran the pass: %v", never.calls)
	}
	if imapJunkRoles(nil) != nil {
		t.Fatal("no provider import must mean no pass")
	}
}

func TestRulesWorkerHoldsApplyRequestsWhilePaused(t *testing.T) {
	platform := newNodePlatform(nil)
	account, _ := laneTestIDs(t)
	worker := newRulesWorker(platform, nodePlatformWorkerDependencies{Account: account, Repository: &nodepostgres.Repository{},
		LifecycleActive: func(context.Context) (bool, error) { return false, nil }})
	if worker.Apply == nil {
		t.Fatal("no apply step")
	}
	// A nil repository pool would fail any read: paused, the step reads nothing.
	if err := worker.Apply(context.Background()); err != nil {
		t.Fatalf("paused Apply = %v", err)
	}
	worker = newRulesWorker(platform, nodePlatformWorkerDependencies{Account: account, Repository: &nodepostgres.Repository{},
		LifecycleActive: func(context.Context) (bool, error) { return false, errors.New("directory down") }})
	if err := worker.Apply(context.Background()); err == nil {
		t.Fatal("an unreadable lifecycle must hold the requests and report it")
	}
}

// The registry every tenant shares asks the directory about the tenant in ctx.
func TestTenantRulesActiveReadsTheTenantInContext(t *testing.T) {
	paused := tenant.Record{ID: tenant.NewID(), Origin: "https://a.eu.sync.plainpost.dev:443", Lifecycle: tenant.Paused}
	active := tenant.Record{ID: tenant.NewID(), Origin: "https://b.eu.sync.plainpost.dev:443", Lifecycle: tenant.Active}
	check := tenantRulesActive(registryTestDirectory{paused.Origin: paused, active.Origin: active})
	if got, err := check(tenant.WithID(context.Background(), paused.ID)); err != nil || got {
		t.Fatalf("paused = %t, %v", got, err)
	}
	if got, err := check(tenant.WithID(context.Background(), active.ID)); err != nil || !got {
		t.Fatalf("active = %t, %v", got, err)
	}
	if _, err := check(context.Background()); err == nil {
		t.Fatal("no tenant in ctx must fail the batch")
	}
}

func TestSingleModeIsUnchanged(t *testing.T) {
	for _, registered := range newNodePlatform(&nodepostgres.Repository{}).Ingest.Hooks() {
		if found, ok := registered.(rules.Hook); ok && found.Active != nil {
			t.Fatal("the single-mode rules hook has a lifecycle gate")
		}
	}
	if lifecycleWorkActive(nil) != nil || schedulerActive(nil) != nil {
		t.Fatal("single mode has a lifecycle gate")
	}
	worker := newRulesWorker(newNodePlatform(nil), nodePlatformWorkerDependencies{Repository: nil})
	if worker.Apply != nil {
		t.Fatal("a worker without a repository has an apply step")
	}
}
