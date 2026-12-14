package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/archivefolder"
	"github.com/allhappy-labs/plainpost/services/internal/node/bulkmail"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecyclework"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/retention"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduledmail"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/search"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/snooze"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// nodePlatform holds the process-wide registries Node features plug into and
// starts the platform workers once per runtime lifetime.
type nodePlatform struct {
	// stopJobs ends this lifetime's scheduler worker; jobsDone closes when it has
	// returned (its running jobs ended). Set by startWorkers, under mu.
	stopJobs context.CancelFunc
	// jobs is this lifetime's scheduler worker, and jobsPaused keeps it from
	// claiming (PauseJobs) without stopping it.
	jobs       *scheduler.Worker
	jobsPaused atomic.Bool
	jobsDone   <-chan struct{}
	// stopRebuild ends this lifetime's search rebuilder; rebuildDone closes
	// when it has returned (no batch of it in flight). rebuilder is the
	// worker itself. Set by startWorkers, under mu.
	stopRebuild context.CancelFunc
	rebuildDone <-chan struct{}
	rebuilder   *search.Rebuilder

	Scheduler *scheduler.Registry
	// sendingLimits are the per-tenant caps (zero: off) the scheduled-send handler and the
	// mutation service enforce.
	sendingLimits clientapi.SendingLimits
	Ingest        *ingest.Registry
	// Lane runs Node-originated provider work on a mailbox's session lane. It
	// exists from construction so feature assembly can take Actions as its
	// runner; it reports ingest.ErrMailboxUnavailable until startWorkers runs.
	Lane ingest.MailboxLane
	// BackgroundLane is Lane on the owners' background class (session.Owner.WithBackground):
	// a bulk mail job's moves run there, after every mutation, recovery and sync command.
	BackgroundLane ingest.MailboxLane
	Actions        ingest.ActionQueue
	// syncRuntime is the sync runtime as features see it (Reconfigure, RequestProviderSync).
	// It exists from construction and reads the current runtime lifetime at call time; until
	// startWorkers runs it is unavailable.
	syncRuntime platformRuntime
	// snoozeFolders creates an account's Snoozed folder on its first snooze and sweeps mail
	// that lands there after a snooze ended; startWorkers runs it.
	snoozeFolders *snooze.FolderWorker
	// archiveFolders gives an account without an archive mailbox an Archive folder when
	// Done or a rule's Skip Inbox needs one.
	archiveFolders *archivefolder.Ensurer
	// recordRetention is how long finished records are kept (config
	// PLAINPOST_NODE_FINISHED_RECORD_RETENTION_DAYS); zero is the 7-day default.
	recordRetention time.Duration
	// nodeIdentity reads this Node's own device ID for an account. Set once, before the runtime
	// starts; nil on a platform with no installation.
	nodeIdentity func(context.Context, identity.AccountID) identity.DeviceID

	mu      sync.Mutex
	running context.Context
	account identity.AccountID
	owners  func() []*nodesync.SessionOwner
	ready   func(context.Context) error
	cleanup mutation.DraftCleanup
	// reconfigure and providerSync are the current lifetime's runtime calls (syncRuntime).
	reconfigure  func(context.Context, identity.AccountID) error
	providerSync func(context.Context, identity.AccountID) error
	// mailboxSync is the fence for one logical mailbox's folders (NS-P2); nil: the whole account's is used.
	mailboxSync func(context.Context, identity.AccountID, identity.LogicalMailboxID, []string) error
	// junkRoles runs the generic IMAP Junk-role pass once per process.
	junkRoles sync.Once
	// recordCleanup is the current lifetime's finished-record cleanup (under mu).
	recordCleanup *retention.Worker
}

// newNodePlatform builds a platform and installs its ingest hooks on
// repository: single mode, and the multi-mode process's one registry.
func newNodePlatform(repository *nodepostgres.Repository) *nodePlatform {
	return newNodePlatformFor(repository, true, clientapi.SendingLimits{})
}

// newNodePlatformFor builds a platform; installIngest installs its hook
// registry on repository. A tenant platform (multi mode) passes false: the
// process installed one registry on the shared repository before any tenant
// started, and its hooks serve every tenant.
func newNodePlatformFor(repository *nodepostgres.Repository, installIngest bool, limits clientapi.SendingLimits) *nodePlatform {
	return buildNodePlatform(repository, installIngest, limits, nil)
}

// newSharedIngestPlatform is the multi-mode process's platform: the one that installs the
// ingest registry every tenant's commits run, whose rules stop for a paused tenant.
func newSharedIngestPlatform(repository *nodepostgres.Repository, directory tenant.Directory) *nodePlatform {
	return buildNodePlatform(repository, true, clientapi.SendingLimits{}, tenantRulesActive(directory))
}

func buildNodePlatform(repository *nodepostgres.Repository, installIngest bool, limits clientapi.SendingLimits, rulesActive func(context.Context) (bool, error)) *nodePlatform {
	platform := &nodePlatform{Scheduler: scheduler.NewRegistry(), Ingest: ingest.NewRegistry(), sendingLimits: limits}
	platform.Lane = platform.lane
	platform.BackgroundLane = platform.backgroundLane
	platform.Actions = ingest.ActionQueue{Lane: platform.Lane}
	platform.syncRuntime = platformRuntime{platform: platform}
	if installIngest {
		repository.SetIngestRegistry(platform.Ingest)
	}
	registerNodeFeatureHandlers(platform, repository, limits, rulesActive)
	return platform
}

// registerNodeFeatureHandlers is where feature plans register their scheduler
// handlers (platform.Scheduler.Register) and ingest hooks
// (platform.Ingest.Register). It runs once, before the runtime starts.
//
// The ingest hooks are tenant-stateless: each holds only the shared repository
// and a clock, and acts only through the projection commit's transaction, which
// already carries the committing tenant. That is why one registry, installed by
// the multi-mode process, serves every tenant.
//
// Registering changes nothing for an account with no scheduled jobs: the scheduler
// worker already polls every lifetime, the reply hook runs only on pages after a
// mailbox's baseline and asks one query there while no reminder waits, and the
// features are not advertised to devices until Send Later works end to end.
func registerNodeFeatureHandlers(platform *nodePlatform, repository *nodepostgres.Repository, limits clientapi.SendingLimits, rulesActive func(context.Context) (bool, error)) {
	// Send Later and follow-up reminders. The action queue's lane and the draft cleanup
	// both read the current runtime lifetime at call time: neither exists yet.
	scheduledmail.Register(platform.Scheduler, platform.Ingest, scheduledMailDependencies(scheduledmail.Dependencies{
		Repository: repository, Runner: platform.Actions, Cleanup: platform,
		Events: notification.EventPublisher{Sealer: repository.ContentSealer()}, Now: time.Now,
		RecipientLimit: limits.RecipientsPerMessage,
	}))
	// Mail rules: evaluated for new Inbox mail inside the projection commit. The hook
	// reads the account's synced mail_rule.v1 records, so it does nothing until a
	// device has pushed a rule (devices sync rules once the Node lists rules.v1).
	platform.Ingest.Register(rules.Hook{Store: repository, Snoozed: repository, Active: rulesActive})
	// Snooze: the snooze_return handler, the early-wake hook (after the rules hook, so a
	// blocked sender's reply is junked and wakes nothing) and the folder worker. Nothing runs
	// for an account until it snoozes: the worker's passes are two indexed reads, and the
	// hook asks one per new Inbox message. Not advertised until Task 11.
	platform.snoozeFolders = snooze.Register(platform.Scheduler, platform.Ingest, snooze.Dependencies{
		Repository: repository, Actions: platform.Actions, Lane: platform.Lane, Runtime: platform.syncRuntime,
		Events: notification.EventPublisher{Sealer: repository.ContentSealer()}, Now: time.Now,
		NodeDevice: platform.nodeDevice,
	})
	// Archive: Done and Skip Inbox create a missing Archive folder (never on Gmail).
	platform.archiveFolders = &archivefolder.Ensurer{Store: repository, Lane: platform.Lane, Runtime: platform.syncRuntime, Now: time.Now}
	// Bulk mail: a device's Get Me To Zero or large multi-select, run here in the background
	// as Node actions so the device doesn't wait on the provider.
	bulkmail.Register(platform.Scheduler, bulkmail.Dependencies{Repository: repository, Actions: platform.Actions, Sync: platform.syncRuntime, Archive: platform.archiveFolders})
}

// nodeDevice is this Node's own device ID for account, zero while it can't be read. The handlers
// that write records as the Node ask it when they do, after the installation set nodeIdentity.
func (platform *nodePlatform) nodeDevice(ctx context.Context, account identity.AccountID) identity.DeviceID {
	if platform.nodeIdentity == nil {
		return identity.DeviceID{}
	}
	return platform.nodeIdentity(ctx, account)
}

// platformArchiveFolders is the platform's Archive folder ensurer for the client archive
// mutation; nil (no platform) leaves an archive without a folder not found.
func platformArchiveFolders(platform *nodePlatform) clientapi.ArchiveFolderStarter {
	if platform == nil || platform.archiveFolders == nil {
		return nil
	}
	return platform.archiveFolders
}

// scheduledMailDependencies is the scheduled mail handlers' dependencies as
// registered. Tests replace it to put a fake SMTP in place of the provider
// runner (a tenant node's platform is built inside newTenantNode, out of a
// test's reach); production registers them unchanged.
var scheduledMailDependencies = func(dependencies scheduledmail.Dependencies) scheduledmail.Dependencies { return dependencies }

var errPlatformRuntimeUnavailable = errors.New("node sync runtime is unavailable until the runtime starts")

// platformRuntime is the sync runtime of the current lifetime, for features registered
// before it exists (snooze's folder ensurer and return).
type platformRuntime struct{ platform *nodePlatform }

// Reconfigure reloads the runtime's provider views after a feature registered a new provider
// mailbox. It goes through the client API's reconfiguration, as provider import and Google
// setup do, so the mutation service is rebound to the reloaded owners.
func (handle platformRuntime) Reconfigure(ctx context.Context, account identity.AccountID) error {
	handle.platform.mu.Lock()
	reconfigure := handle.platform.reconfigure
	handle.platform.mu.Unlock()
	if reconfigure == nil {
		return errPlatformRuntimeUnavailable
	}
	return reconfigure(ctx, account)
}

// RequestProviderSync wakes every provider view of the account and waits for a pass begun
// after the call.
func (handle platformRuntime) RequestProviderSync(ctx context.Context, account identity.AccountID) error {
	handle.platform.mu.Lock()
	fence := handle.platform.providerSync
	handle.platform.mu.Unlock()
	if fence == nil {
		return errPlatformRuntimeUnavailable
	}
	return fence(ctx, account)
}

// RequestMailboxSync is the fence for one logical mailbox's named folders (the runtime's RequestMailboxSync);
// a lifetime without it fences the whole account.
func (handle platformRuntime) RequestMailboxSync(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, folders []string) error {
	handle.platform.mu.Lock()
	scoped, whole := handle.platform.mailboxSync, handle.platform.providerSync
	handle.platform.mu.Unlock()
	switch {
	case scoped != nil:
		return scoped(ctx, account, logical, folders)
	case whole != nil:
		return whole(ctx, account)
	}
	return errPlatformRuntimeUnavailable
}

var errDraftCleanupUnavailable = errors.New("node draft cleanup is unavailable until the runtime starts")

// EnsureDraftCleanup is the current runtime lifetime's draft cleanup (a scheduled send's
// Drafts copy after it was sent). Before the workers start it is unavailable; the
// runtime's startup recovery then finishes the cleanup.
func (platform *nodePlatform) EnsureDraftCleanup(ctx context.Context, account identity.AccountID, draft mail.DraftID, expectation mutation.DraftCleanupExpectation) error {
	platform.mu.Lock()
	cleanup := platform.cleanup
	platform.mu.Unlock()
	if cleanup == nil {
		return errDraftCleanupUnavailable
	}
	return cleanup.EnsureDraftCleanup(ctx, account, draft, expectation)
}

func (platform *nodePlatform) setDraftCleanup(cleanup mutation.DraftCleanup) {
	platform.mu.Lock()
	platform.cleanup = cleanup
	platform.mu.Unlock()
}

const (
	// eventDrainEvery is how often typed notification events are relayed.
	eventDrainEvery = 2 * time.Second
	// eventDrainLogEvery rate-limits the drain's failure warning: a failure that goes on
	// (Central unreachable) is logged once, then at most every 5 min, with the count.
	eventDrainLogEvery = 5 * time.Minute
)

// startNotificationEventDrain relays the account's typed events on loop's passes (every
// eventDrainEvery in single mode; on the dispatcher's wakes in multi mode, which repeat
// while an event waits) until ctx ends; the channel is closed once it stopped.
func startNotificationEventDrain(ctx context.Context, drainer nodeNotificationEventDrainer, account identity.AccountID, loop duework.Loop) <-chan struct{} {
	failures := eventDrainLog{every: eventDrainLogEvery}
	return loop.Start(ctx, safego.Pass(safego.EventDrain, func(ctx context.Context) time.Duration {
		err := drainer.PublishEvents(ctx, account)
		switch {
		case ctx.Err() != nil:
		case err != nil:
			if log, failed := failures.failed(time.Now()); log {
				slog.Warn("node notification events", "error_class", "publish_failed", "failed_passes", failed)
			}
		case failures.recovered():
			slog.Info("node notification events", "status", "publishing_again")
		}
		return 0
	}))
}

// eventDrainLog rate-limits the event drain's failure warning.
type eventDrainLog struct {
	every      time.Duration
	failing    bool
	unlogged   int // failed passes since the last warning
	lastLogged time.Time
}

// failed records a failed pass and reports whether to log it, with how many passes failed
// since the last warning (this one included).
func (l *eventDrainLog) failed(now time.Time) (bool, int) {
	l.unlogged++
	if l.failing && now.Sub(l.lastLogged) < l.every {
		return false, 0
	}
	failed := l.unlogged
	l.failing, l.unlogged, l.lastLogged = true, 0, now
	return true, failed
}

// recovered records a pass that worked and reports whether it ended a run of failures.
func (l *eventDrainLog) recovered() bool {
	was := l.failing
	l.failing, l.unlogged = false, 0
	return was
}

// nodeNotificationEventDrainer relays recorded typed notification events.
type nodeNotificationEventDrainer interface {
	PublishEvents(context.Context, identity.AccountID) error
}

func eventDrainer(publisher nodesync.Publisher) nodeNotificationEventDrainer {
	drainer, _ := publisher.(nodeNotificationEventDrainer)
	return drainer
}

type nodePlatformWorkerDependencies struct {
	Account    identity.AccountID
	Repository *nodepostgres.Repository
	Owners     func() []*nodesync.SessionOwner
	Ready      func(context.Context) error
	Events     nodeNotificationEventDrainer
	// Cleanup is the runtime's draft cleanup, used by scheduled sends.
	Cleanup mutation.DraftCleanup
	// JunkRoles gives generic IMAP accounts imported without a Junk role the
	// provider's Junk mailbox (nil when provider import is not configured).
	JunkRoles imapJunkRoleUpgrader
	// NodeIdentity reads this Node's own device ID, the author of the records it
	// writes for devices (rule status); zero while it can't be read. Nil leaves rule
	// status unpublished.
	NodeIdentity func(context.Context) identity.DeviceID
	// Reconfigure reloads the runtime's provider views (the client API's reconfiguration),
	// and ProviderSync is the runtime's provider sync fence; both nil leave snooze unable to
	// add its folder or to look for its mail, so it retries.
	Reconfigure  func(context.Context, identity.AccountID) error
	ProviderSync func(context.Context, identity.AccountID) error
	// MailboxSync is the runtime's fence for one logical mailbox's folders; nil where the runtime has none.
	MailboxSync func(context.Context, identity.AccountID, identity.LogicalMailboxID, []string) error
	// MailboxReconcile is the runtime's RequestMailboxReconcile: the rules worker asks it to
	// reconcile each mailbox its moves took mail out of, so a generic IMAP Inbox drops
	// the moved mail at once instead of at its periodic reconcile. Nil leaves that to
	// the periodic reconcile.
	MailboxReconcile func(identity.AccountID, provider.MailboxRef) bool
	// LifecycleActive, in multi mode, says the tenant is not paused or suspended
	// (lifecycleWorkActive): its lifecycle worker's gate. Nil (single mode) starts none.
	LifecycleActive func(context.Context) (bool, error)
	// Wakes, in multi mode, are the tenant's wake channels from the process's due-work
	// dispatcher: each worker passes at start and on each wake of its kind (plus a slow
	// safety pass) instead of on its own ticker. Nil (single mode) keeps the tickers.
	Wakes *duework.Wakes
	// Active gates every claim of the scheduler worker (a paused or
	// suspended tenant claims nothing); nil (single mode) is always active.
	Active func(context.Context) (bool, error)
}

// PauseJobs keeps the scheduler worker from claiming more jobs, or lets it again.
// The jobs running go on. A due job stays pending, like a paused tenant's.
func (platform *nodePlatform) PauseJobs(paused bool) {
	if platform != nil {
		platform.jobsPaused.Store(paused)
	}
}

// JobsInFlight counts the jobs running, and a claim that may start some.
func (platform *nodePlatform) JobsInFlight() int64 {
	if platform == nil {
		return 0
	}
	platform.mu.Lock()
	jobs := platform.jobs
	platform.mu.Unlock()
	return jobs.InFlight()
}

// StopJobs stops the scheduler worker from claiming more jobs and waits, until ctx ends,
// for the jobs running to end (scheduler.Worker gives each its shutdown grace). It also
// stops the search rebuilder and waits for its batch in flight, so neither writes the
// tenant's rows once the runtime stops. Nil when no worker runs.
func (platform *nodePlatform) StopJobs(ctx context.Context) error {
	if platform == nil {
		return nil
	}
	platform.mu.Lock()
	stop, done := platform.stopJobs, platform.jobsDone
	stopRebuild, rebuildDone := platform.stopRebuild, platform.rebuildDone
	platform.mu.Unlock()
	// Both stop at once; the rebuilder's batch is one short transaction.
	if stopRebuild != nil {
		stopRebuild()
	}
	var err error
	if stop != nil {
		stop()
		select {
		case <-done:
		case <-ctx.Done():
			err = errors.New("scheduled jobs did not finish before shutdown")
		}
	}
	// Waited for whatever the scheduler did: a tenant's stop also waits for it
	// (tenantNodeStopParts.rebuildStopped).
	if stopRebuild != nil {
		select {
		case <-rebuildDone:
		case <-ctx.Done():
			err = errors.Join(err, errors.New("search rebuild did not finish before shutdown"))
		}
	}
	return err
}

// searchRebuildStopped is the latest lifetime's search rebuilder's done
// channel, nil before any.
func (platform *nodePlatform) searchRebuildStopped() <-chan struct{} {
	if platform == nil {
		return nil
	}
	_, done := platform.currentSearchRebuilder()
	return done
}

// claimRun reports whether ctx is a new lifetime that should start workers.
func (platform *nodePlatform) claimRun(ctx context.Context) bool {
	platform.mu.Lock()
	defer platform.mu.Unlock()
	if platform.running != nil && platform.running.Err() == nil {
		return false
	}
	platform.running = ctx
	return true
}

func (platform *nodePlatform) startWorkers(ctx context.Context, dependencies nodePlatformWorkerDependencies) {
	if platform == nil || ctx == nil || dependencies.Repository == nil || dependencies.Account.IsZero() || !platform.claimRun(ctx) {
		return
	}
	active := func(ctx context.Context) (bool, error) {
		if platform.jobsPaused.Load() {
			return false, nil
		}
		if dependencies.Active == nil {
			return true, nil
		}
		return dependencies.Active(ctx)
	}
	jobs := &scheduler.Worker{Store: dependencies.Repository, Registry: platform.Scheduler, Owner: "scheduler-" + uuid.NewString(),
		Wake: dependencies.Wakes.Signal(duework.Jobs), Active: active, Log: func(kind, code string) { slog.Warn("node scheduler", "kind", kind, "code", code) }}
	if dependencies.Cleanup != nil {
		platform.setDraftCleanup(dependencies.Cleanup)
	}
	// The runtime calls are in place before the scheduler's first tick, like the lane's owners:
	// a snooze due at startup may need the provider sync fence. They are this lifetime's, so
	// a lifetime without them never uses an earlier one's.
	platform.mu.Lock()
	platform.reconfigure, platform.providerSync, platform.mailboxSync = dependencies.Reconfigure, dependencies.ProviderSync, dependencies.MailboxSync
	platform.mu.Unlock()
	// The lane's owners are in place before the scheduler's first tick, so a scheduled send
	// due at startup finds the lane instead of retrying 30 s later.
	if dependencies.Owners != nil {
		platform.mu.Lock()
		platform.account, platform.owners, platform.ready = dependencies.Account, dependencies.Owners, dependencies.Ready
		platform.mu.Unlock()
	}
	// The worker has its own stop, so shutdown ends it, and waits for the jobs running
	// (a send under way), before the runtime's sessions go away.
	// Between claims the worker is a timer or a wake listener, not a goroutine.
	jobsCtx, stopJobs := context.WithCancel(ctx)
	jobsDone, err := jobs.Start(jobsCtx)
	if err != nil {
		jobsDone = closedSignal()
	}
	platform.mu.Lock()
	platform.stopJobs, platform.jobsDone, platform.jobs = stopJobs, jobsDone, jobs
	platform.mu.Unlock()
	// The search rebuilder rewrites search documents after a body index setting
	// changed. It needs no mailbox lane, and it has its own stop (StopJobs) so a
	// planned stop waits for its batch in flight.
	rebuilder := &search.Rebuilder{Repository: dependencies.Repository, Account: dependencies.Account, Wake: dependencies.Wakes.Signal(duework.SearchRebuild)}
	rebuildCtx, stopRebuild := context.WithCancel(ctx)
	rebuildDone, err := rebuilder.Start(rebuildCtx)
	if err != nil {
		rebuildDone = closedSignal()
	}
	platform.mu.Lock()
	platform.stopRebuild, platform.rebuildDone, platform.rebuilder = stopRebuild, rebuildDone, rebuilder
	platform.mu.Unlock()
	if dependencies.Owners != nil {
		actions := &ingest.ActionWorker{Store: dependencies.Repository, Resolver: dependencies.Repository, Lane: platform.Lane, Owner: "actions-" + uuid.NewString(),
			Class: ingest.ForegroundActions, Wake: dependencies.Wakes.Signal(duework.Actions), Log: func(source, code string) { slog.Warn("node action failed", "source", source, "code", code) }}
		if reconcile := dependencies.MailboxReconcile; reconcile != nil {
			// A snooze's or a follow-up's move: the folder the message left is reconciled now (NS-4).
			actions.AfterMoves = func(account identity.AccountID, sources []provider.MailboxRef) {
				for _, source := range sources {
					reconcile(account, source)
				}
			}
		}
		actions.Start(ctx)
		// A bulk mail job's moves (Get Me To Zero queues thousands) have their own worker, in
		// batches on the lane's background class: after every mutation, recovery and sync.
		bulk := &ingest.BulkActionWorker{Store: dependencies.Repository, Resolver: dependencies.Repository, Lane: platform.BackgroundLane, Owner: "bulk-actions-" + uuid.NewString(),
			Wake: dependencies.Wakes.Signal(duework.BulkActions), Log: func(source, code string) { slog.Warn("node action failed", "source", source, "code", code) }}
		bulk.Start(ctx)
		// Mail rules keep their own decisions table; the worker runs each move or
		// seen flag through the same lane, via the action queue.
		newRulesWorker(platform, dependencies).Start(ctx)
		// Ingest hooks that failed in a page's commit run again on their own loop.
		startIngestHookRetries(ctx, dependencies.Repository, dependencies.Account,
			duework.Loop{Wake: dependencies.Wakes.Signal(duework.IngestHookRetries), Gap: ingestHookRetryEvery}, dependencies.LifecycleActive, time.Now)
		// Snooze's folder worker creates folders on the lane, after the action and rules
		// workers so it never delays them.
		if platform.snoozeFolders != nil {
			platform.snoozeFolders.Start(ctx, dependencies.Wakes.Signal(duework.Snoozes))
		}
		if dependencies.JunkRoles != nil {
			platform.junkRoles.Do(func() {
				go func() {
					defer safego.Catch(safego.JunkRoles, nil) // a provider reply's panic ends only this one-shot setup
					ensureIMAPJunkRoles(ctx, dependencies.Account, dependencies.Ready, genericMailboxes(dependencies.Repository), dependencies.JunkRoles, junkRolesReadyWait)
				}()
			})
		}
	}
	if dependencies.Events != nil {
		startNotificationEventDrain(ctx, dependencies.Events, dependencies.Account, duework.Loop{Wake: dependencies.Wakes.Signal(duework.Events), Gap: eventDrainEvery})
	}
	if dependencies.LifecycleActive != nil {
		repository, jobsRegistry := dependencies.Repository, platform.Scheduler
		worker := &lifecyclework.Worker{Active: dependencies.LifecycleActive, Wake: dependencies.Wakes.Signal(duework.Lifecycle),
			Settle: func(ctx context.Context) error { return scheduler.SettleFailureNotices(ctx, repository, jobsRegistry) }}
		if dependencies.Owners != nil { // the action worker that makes the moves is running
			snoozes, account := snooze.Dependencies{Repository: repository, Actions: platform.Actions}, dependencies.Account
			worker.Return = func(ctx context.Context) (int, error) {
				return snooze.ReturnAllForPause(ctx, snoozes, account, time.Now())
			}
		}
		worker.Start(ctx)
	}
	// Finished jobs, ended snoozes and follow-ups, settled actions and relayed notifications
	// are deleted once older than the retention window, hourly and a batch at a time. It
	// needs no mailbox lane.
	cleanup := newFinishedRecordCleanup(dependencies.Repository, platform.recordRetention)
	platform.mu.Lock()
	platform.recordCleanup = cleanup
	platform.mu.Unlock()
	cleanup.Start(ctx)
}

// newFinishedRecordCleanup is the finished-record cleanup over store, keeping records for
// configured (the 7-day default when zero).
func newFinishedRecordCleanup(store retention.Store, configured time.Duration) *retention.Worker {
	if configured == 0 {
		configured = retention.DefaultRetention
	}
	return &retention.Worker{Store: store, Retention: configured, Now: time.Now, Log: logFinishedRecordCleanup}
}

func logFinishedRecordCleanup(result retention.Result, err error) {
	if total := result.Total(); total > 0 {
		attributes := []any{"deleted", total}
		for _, kind := range retention.Kinds {
			if count := result.Deleted[kind]; count > 0 {
				attributes = append(attributes, string(kind), count)
			}
		}
		slog.Info("node finished-record cleanup", attributes...)
	}
	if err != nil {
		slog.Warn("node finished-record cleanup", "error_class", "prune_failed")
	}
}

// currentSearchRebuilder is the search rebuilder the latest lifetime started, nil
// before any.
func (platform *nodePlatform) currentSearchRebuilder() (*search.Rebuilder, <-chan struct{}) {
	platform.mu.Lock()
	defer platform.mu.Unlock()
	return platform.rebuilder, platform.rebuildDone
}

// currentRecordCleanup is the cleanup the latest lifetime started, nil before any.
func (platform *nodePlatform) currentRecordCleanup() *retention.Worker {
	platform.mu.Lock()
	defer platform.mu.Unlock()
	return platform.recordCleanup
}

// lane is the platform's MailboxLane; it uses the owners of the current runtime
// lifetime and is unavailable until startWorkers has run.
func (platform *nodePlatform) lane(ctx context.Context, account identity.AccountID, box identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
	platform.mu.Lock()
	running, owners, ready := platform.account, platform.owners, platform.ready
	platform.mu.Unlock()
	if owners == nil {
		return ingest.ErrMailboxUnavailable
	}
	return nodeMailboxLane(running, owners, ready)(ctx, account, box, fn)
}

// backgroundLane is lane on the owners' background class.
func (platform *nodePlatform) backgroundLane(ctx context.Context, account identity.AccountID, box identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
	platform.mu.Lock()
	running, owners, ready := platform.account, platform.owners, platform.ready
	platform.mu.Unlock()
	if owners == nil {
		return ingest.ErrMailboxUnavailable
	}
	return nodeBackgroundMailboxLane(running, owners, ready)(ctx, account, box, fn)
}

// nodeMailboxLane runs Node-originated provider work on the mailbox's current
// session owner's mutation lane, with the guards of CalendarMailDelivery.WithSession:
// only the running account's mailboxes, and the owner must still be the
// mailbox's current owner once it holds the lane.
//
// Contract: the error is ingest.ErrMailboxUnavailable if and only if fn never ran,
// so no provider work started. A missing or replaced owner, the runtime not being
// ready (stopping, not yet admitting mutations, recovery owning the lane), a context
// that ended while waiting for the lane, and another account are all of that kind;
// the cause stays wrapped beside it. A scheduled send relies on this to hand its draft
// back and retry, instead of reporting a message that never left as possibly sent. The
// action worker retries all of them.
func nodeMailboxLane(running identity.AccountID, owners func() []*nodesync.SessionOwner, ready func(context.Context) error) ingest.MailboxLane {
	return nodeOwnerLane(running, owners, ready, (*nodesync.SessionOwner).WithMutation)
}

// nodeBackgroundMailboxLane is nodeMailboxLane on the owner's background class
// (WithBackground), with the same guards and the same not-started contract.
func nodeBackgroundMailboxLane(running identity.AccountID, owners func() []*nodesync.SessionOwner, ready func(context.Context) error) ingest.MailboxLane {
	return nodeOwnerLane(running, owners, ready, (*nodesync.SessionOwner).WithBackground)
}

func nodeOwnerLane(running identity.AccountID, owners func() []*nodesync.SessionOwner, ready func(context.Context) error, class func(*nodesync.SessionOwner, context.Context, func(provider.ProviderSession) error) error) ingest.MailboxLane {
	current := func(box identity.LogicalMailboxID) *nodesync.SessionOwner {
		for _, owner := range owners() {
			if owner != nil && owner.LogicalMailbox() == box {
				return owner
			}
		}
		return nil
	}
	return func(ctx context.Context, account identity.AccountID, box identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
		if running.IsZero() || account != running {
			// A job of another account is a bug, not provider trouble; nothing ran, so it
			// is reported like any other lane that never started.
			return notStarted(mail.ErrConflict)
		}
		if ready != nil {
			if err := ready(ctx); err != nil {
				return notStarted(err)
			}
		}
		owner := current(box)
		if owner == nil {
			return ingest.ErrMailboxUnavailable
		}
		started := false
		err := class(owner, ctx, func(session provider.ProviderSession) error {
			// The owner may have been replaced while waiting for its lane.
			if current(box) != owner {
				return ingest.ErrMailboxUnavailable
			}
			started = true
			return fn(session)
		})
		if err != nil && !started {
			return notStarted(err)
		}
		return err
	}
}

// nodeProviderSearcher is search v2's provider text search on the running
// account's session owners: it lists the mail account's active provider
// mailboxes (mailboxes) and runs one bounded command on the mail account's
// current owner (WithSession, which preempts a provider wait but never
// waits behind a mutation lane). It is read-only: EXAMINE, never SELECT.
// Every way the provider can't be asked is an error, so the page reports
// bodySearched false: another account, no owner, a session without
// provider.TextSearcher (ErrSearchUnsupported), no mailboxes, or an owner
// replaced while the command waited. It logs nothing (never the query).
func nodeProviderSearcher(running identity.AccountID, owners func() []*nodesync.SessionOwner, mailboxes func(context.Context, identity.AccountID, identity.LogicalMailboxID) ([]provider.TextSearchMailbox, error)) search.ProviderSearcher {
	current := func(box identity.LogicalMailboxID) *nodesync.SessionOwner {
		if owners == nil {
			return nil
		}
		for _, owner := range owners() {
			if owner != nil && owner.LogicalMailbox() == box {
				return owner
			}
		}
		return nil
	}
	return func(ctx context.Context, account identity.AccountID, box identity.LogicalMailboxID, request provider.TextSearch) (provider.TextSearchResult, error) {
		if running.IsZero() || account != running || mailboxes == nil {
			return provider.TextSearchResult{}, mail.ErrConflict
		}
		owner := current(box)
		if owner == nil {
			return provider.TextSearchResult{}, provider.ErrSearchUnsupported
		}
		listed, err := mailboxes(ctx, account, box)
		if err != nil {
			return provider.TextSearchResult{}, err
		}
		if len(listed) == 0 {
			return provider.TextSearchResult{}, provider.ErrSearchUnsupported
		}
		request.Mailboxes = listed
		var result provider.TextSearchResult
		err = owner.WithSession(ctx, func(session provider.ProviderSession) error {
			if current(box) != owner {
				return provider.ErrSearchUnsupported
			}
			searcher, ok := session.(provider.TextSearcher)
			if !ok {
				return provider.ErrSearchUnsupported
			}
			var searchErr error
			result, searchErr = searcher.SearchText(ctx, request)
			return searchErr
		})
		if err != nil {
			return provider.TextSearchResult{}, err
		}
		return result, nil
	}
}

// notStarted marks an error raised before any provider work began.
func notStarted(err error) error {
	if errors.Is(err, ingest.ErrMailboxUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", ingest.ErrMailboxUnavailable, err)
}

// newRulesWorker drains the account's rule decisions (Junk, archive, mark read). Each
// pass first turns devices' "also move existing messages" requests into decisions (and,
// once a minute, requeues Junk moves that waited for a Junk folder the account now has),
// and after a pass that recorded results it publishes the touched rules' status. After a
// pass that moved mail it asks the runtime to reconcile each source mailbox now.
func newRulesWorker(platform *nodePlatform, dependencies nodePlatformWorkerDependencies) *rules.Worker {
	worker := &rules.Worker{Account: dependencies.Account, Store: dependencies.Repository, Runner: platform.Actions, Owner: "rules-" + uuid.NewString(), Now: time.Now,
		Wake: dependencies.Wakes.Signal(duework.Rules)}
	if platform.archiveFolders != nil {
		worker.CreateArchive = platform.archiveFolders.Ensure
	}
	if reconcile := dependencies.MailboxReconcile; reconcile != nil {
		account := dependencies.Account
		worker.AfterMoves = func(_ context.Context, sources []provider.MailboxRef) {
			for _, source := range sources {
				reconcile(account, source)
			}
		}
	}
	repository := dependencies.Repository
	if repository == nil {
		return worker
	}
	account := dependencies.Account
	var status *ruleStatusPublisher
	if dependencies.NodeIdentity != nil {
		status = &ruleStatusPublisher{account: account, repository: repository, nodeIdentity: dependencies.NodeIdentity, now: time.Now, unpublished: map[string]bool{}}
		worker.AfterPass = status.publish
	}
	// A status not written yet is taken up by a later pass, which a woken
	// worker would otherwise only run on its next wake.
	if status != nil {
		worker.Again = status.retryIn
	}
	lifecycleActive := dependencies.LifecycleActive
	worker.Apply = func(ctx context.Context) error {
		// A paused tenant's existing-mail requests wait, and run after a resume.
		if lifecycleActive != nil {
			if active, err := lifecycleActive(ctx); err != nil || !active {
				return err
			}
		}
		err := rules.ProcessApplyRequests(ctx, account, repository, time.Now())
		// Every pass: a skipped Junk move is requeued once its mailbox gained a Junk
		// folder. The dispatcher wakes the worker for exactly that, and the statement
		// reads a partial index of such moves only (0094).
		if _, requeueErr := repository.RequeueRuleMovesAwaitingJunk(ctx, account); requeueErr != nil && ctx.Err() == nil {
			slog.Warn("node rules worker", "error_class", "junk_requeue_failed")
		}
		if status != nil {
			status.publish(ctx, nil) // retries what an earlier pass could not publish
		}
		return err
	}
	return worker
}

const nodeIdentityRetryWait = 30 * time.Second

// ingestHookRetryEvery is the ingest hook retry worker's gap: its pass interval in
// single mode, the least time between two passes in multi mode, and its wait after a
// pass that failed or found the tenant paused while a retry waits.
const ingestHookRetryEvery = time.Minute

// ingestHookRetryRepository is what the ingest hook retry worker needs of the repository.
type ingestHookRetryRepository interface {
	RetryIngestHooks(ctx context.Context, account identity.AccountID, now time.Time) (time.Time, error)
}

// startIngestHookRetries runs the account's ingest hook retries (NS-6): a hook that failed
// inside a page's commit runs again on the page's messages once its retry is due. It used
// to ride the rules worker's passes, so in multi mode a retry recorded after a pass waited
// for the next rules wake or safety pass. It has a loop of its own now: woken (kind
// IngestHookRetries) by the commit that recorded a retry, a pass when the earliest retry
// is due, and none while none waits. A paused tenant's retries wait, as its rules do.
func startIngestHookRetries(ctx context.Context, repository ingestHookRetryRepository, account identity.AccountID, loop duework.Loop, lifecycleActive func(context.Context) (bool, error), now func() time.Time) <-chan struct{} {
	var waiting atomic.Bool
	return loop.Start(ctx, func(ctx context.Context) time.Duration {
		if lifecycleActive != nil {
			if active, err := lifecycleActive(ctx); err != nil || !active {
				if waiting.Load() {
					return ingestHookRetryEvery
				}
				return 0
			}
		}
		next, err := repository.RetryIngestHooks(ctx, account, now())
		if err != nil && ctx.Err() == nil {
			slog.Warn("node ingest hook retries", "error_class", "ingest_hook_retry_failed")
		}
		waiting.Store(!next.IsZero())
		return ingestHookRetryAgain(next, now(), err != nil)
	})
}

// ingestHookRetryAgain is how soon the next pass is due: when the earliest retry is
// (at least a second away, so a retry due now does not spin), and the gap after a
// pass that failed; zero when no retry waits.
func ingestHookRetryAgain(next, now time.Time, failed bool) time.Duration {
	if next.IsZero() {
		return 0
	}
	again := next.Sub(now)
	if failed && again < ingestHookRetryEvery {
		again = ingestHookRetryEvery
	}
	return max(again, time.Second)
}

// ruleStatusPublisher writes rule status records as the Node. The Node's device ID is
// read when first needed and again (at most every 30 s) while it can't be; rules whose
// status could not be written are kept and written on a later pass.
type ruleStatusPublisher struct {
	account      identity.AccountID
	repository   *nodepostgres.Repository
	nodeIdentity func(context.Context) identity.DeviceID
	now          func() time.Time

	mu          sync.Mutex
	node        identity.DeviceID
	lastLookup  time.Time
	unpublished map[string]bool
}

// retryIn is how soon the rules worker should pass again to retry the statuses not
// written yet: zero when every status was written.
func (publisher *ruleStatusPublisher) retryIn() time.Duration {
	publisher.mu.Lock()
	defer publisher.mu.Unlock()
	if len(publisher.unpublished) == 0 {
		return 0
	}
	return nodeIdentityRetryWait
}

func (publisher *ruleStatusPublisher) publish(ctx context.Context, ruleIDs []string) {
	publisher.mu.Lock()
	defer publisher.mu.Unlock()
	for _, id := range ruleIDs {
		publisher.unpublished[id] = true
	}
	if len(publisher.unpublished) == 0 {
		return
	}
	if publisher.node.IsZero() {
		if !publisher.lastLookup.IsZero() && publisher.now().Sub(publisher.lastLookup) < nodeIdentityRetryWait {
			return
		}
		publisher.lastLookup = publisher.now()
		if publisher.node = publisher.nodeIdentity(ctx); publisher.node.IsZero() {
			return
		}
	}
	pending := make([]string, 0, len(publisher.unpublished))
	for id := range publisher.unpublished {
		pending = append(pending, id)
	}
	slices.Sort(pending)
	// The repository directly, as the Node: devices may not write this kind.
	if err := rules.WriteStatus(ctx, publisher.account, publisher.repository, publisher.repository.RuleStatusWriter(publisher.node), pending, publisher.now()); err != nil {
		if ctx.Err() == nil {
			slog.Warn("node rules status", "error_class", "write_failed")
		}
		return
	}
	clear(publisher.unpublished)
}

// activeNodeID is the activated installation's Node device ID for account, zero when
// the installation state can't be read or belongs to another account.
func activeNodeID(ctx context.Context, store *secrets.PostgresSecretStore, account identity.AccountID) identity.DeviceID {
	installation, err := enrollment.NewPostgresInstallationStateStore(store)
	if err != nil {
		return identity.DeviceID{}
	}
	state, err := installation.Load(ctx)
	if err != nil || state.Active == nil || state.Active.AccountID != account {
		slog.Warn("node rules status", "error_class", "node_identity_unavailable")
		return identity.DeviceID{}
	}
	return state.Active.NodeID
}

// imapJunkRoleUpgrader is provider.ProviderImport's EnsureIMAPJunkRole.
type imapJunkRoleUpgrader interface {
	EnsureIMAPJunkRole(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (bool, error)
}

func imapJunkRoles(importer any) imapJunkRoleUpgrader {
	upgrader, _ := importer.(imapJunkRoleUpgrader)
	return upgrader
}

// genericMailboxes lists the account's generic IMAP logical mailboxes.
func genericMailboxes(repository *nodepostgres.Repository) func(context.Context, identity.AccountID) ([]identity.LogicalMailboxID, error) {
	return func(ctx context.Context, account identity.AccountID) ([]identity.LogicalMailboxID, error) {
		accounts, err := repository.LoadMailAccounts(ctx, account)
		if err != nil {
			return nil, err
		}
		var result []identity.LogicalMailboxID
		for _, row := range accounts {
			if row.ProviderKind == provider.ProviderGeneric {
				result = append(result, row.LogicalMailboxID)
			}
		}
		return result, nil
	}
}

const junkRolesReadyWait = 10 * time.Second

// ensureIMAPJunkRoles is the once-per-start pass that gives generic IMAP accounts
// imported without a Junk role the Junk mailbox their provider has, so Block and Move
// to Junk rules can move their mail. No device imports an account again, so without
// it such an account would never gain the role. It waits for the runtime to admit
// mutations (the commit reconfigures the runtime), then tries each account once;
// failures are logged and left for the next start. Until the new Junk mailbox has
// synced, a rule's move waits (rules.ErrTargetNotReady) instead of failing.
func ensureIMAPJunkRoles(ctx context.Context, account identity.AccountID, ready func(context.Context) error, list func(context.Context, identity.AccountID) ([]identity.LogicalMailboxID, error), upgrader imapJunkRoleUpgrader, wait time.Duration) {
	for ready != nil {
		if err := ready(ctx); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
	mailboxes, err := list(ctx, account)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("node junk roles", "error_class", "list_failed")
		}
		return
	}
	for _, logical := range mailboxes {
		if ctx.Err() != nil {
			return
		}
		added, err := upgrader.EnsureIMAPJunkRole(ctx, account, logical)
		switch {
		case err != nil:
			slog.Warn("node junk roles", "error_class", "upgrade_failed")
		case added:
			slog.Info("node junk roles", "result", "junk_role_added")
		}
	}
}
