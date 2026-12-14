// Package sync owns the durable, provider-authoritative mailbox worker.
package sync

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/classify"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	defaultPageSize      uint16        = 100
	defaultPollDeadline  time.Duration = time.Minute
	minimumPollDeadline  time.Duration = 30 * time.Second
	maximumPollDeadline  time.Duration = 15 * time.Minute
	backoffBase          time.Duration = time.Second
	backoffCap           time.Duration = 5 * time.Minute
	defaultShutdownBound time.Duration = 10 * time.Second
	// defaultProcessLeaseCheckBound bounds the lease check Run makes before it
	// returns a failure. It is short because Run is already stopping; a check
	// that cannot finish in time counts as a loss.
	defaultProcessLeaseCheckBound time.Duration = 5 * time.Second
)

var (
	ErrAlreadyRunning  = errors.New("sync runtime is already running")
	ErrRuntimeStopping = errors.New("sync runtime is stopping")
	// ErrProcessLockLost wraps the lease's loss report when Run stops because
	// its PostgreSQL advisory lock is gone. When Run fails for another reason
	// and then finds the lock gone, the loss is joined with that failure. A
	// Runtime runs once per process, so only a new process can re-acquire the
	// lock: callers treat this as a reason to exit and let the supervisor
	// restart the process.
	ErrProcessLockLost = errors.New("sync runtime process lock was lost")
	// ErrProcessLockUnavailable wraps the last acquisition error when Run
	// could not acquire the process lock within its bounded wait (for example
	// ErrAlreadyRunning while another process still holds it, or an
	// unreachable database). Like ErrProcessLockLost it requires a new process.
	ErrProcessLockUnavailable = errors.New("sync runtime process lock is unavailable")
	// ErrRuntimeQuiesced is the stable maintenance refusal returned before any
	// provider work is admitted while an exclusive backup owns the runtime.
	ErrRuntimeQuiesced     = errors.New("sync runtime is quiesced for maintenance")
	ErrShutdownTimedOut    = errors.New("sync runtime shutdown timed out")
	ErrRuntimeUnconfigured = errors.New("sync runtime account configuration is unavailable")
	errWorkerTriggered     = errors.New("sync worker received a coalesced trigger")
	// errWaitPreempted is a folder's provider wait that a command ended: the
	// folder waits for its turn again (awaitWaitTurn), as a fresh wait does.
	errWaitPreempted = errors.New("sync worker's provider wait was preempted")
	errWorkerBlocked = errors.New("sync worker is durably blocked")
	errWorkerRetired = errors.New("sync worker was retired")
	// errWorkerUnpublished is a page for a worker no longer in the runtime's
	// set: ReconcileWorkers unpublishes retired workers before it retires,
	// cancels and joins them, so a running worker seeing it is being retired.
	errWorkerUnpublished             = errors.New("sync worker was not found")
	runtimeAdmissionDiagnosticStates stdsync.Map
	runtimeReadinessDiagnosticStates stdsync.Map
)

type runtimeReadinessDiagnosticSnapshot struct {
	baselineComplete, blocked, cursorPresent        bool
	inMemoryRunning, inMemoryRetired, inMemoryDirty bool
	failureCount                                    uint32
}

// processLockWait is the bounded, capped exponential retry Run applies to
// process-lock acquisition. Its zero value (the Runtime default) makes one
// attempt; NewRuntime installs defaultProcessLockWait. A restarted process can briefly overlap the
// previous holder (its session is still closing) or start while PostgreSQL is
// still coming back, and both clear on their own within seconds.
type processLockWait struct {
	initial, max, budget time.Duration
	now                  func() time.Time
	sleep                func(context.Context, time.Duration) error
}

// defaultProcessLockWait retries after 1 s, 2 s, 4 s, 8 s and then every 10 s,
// for at most two minutes after the first attempt. That covers a PostgreSQL
// container restart and a restart overlap on Unraid-class hardware; past it
// Run gives up and the process exits so its restart policy tries again.
var defaultProcessLockWait = processLockWait{initial: time.Second, max: 10 * time.Second, budget: 2 * time.Minute}

// acquireProcessLease acquires lock, retrying any failure other than caller
// cancellation and ErrProcessLockNotHeld until the wait budget would be
// exceeded. It returns the caller's context error when canceled and otherwise
// the last Acquire error.
func acquireProcessLease(ctx context.Context, lock processLock, wait processLockWait) (processLease, error) {
	now, sleep := wait.now, wait.sleep
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepContext
	}
	deadline := now().Add(wait.budget)
	delay := wait.initial
	for {
		lease, err := lock.Acquire(ctx)
		if err == nil {
			return lease, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(err, ErrProcessLockNotHeld) || delay <= 0 || now().Add(delay).After(deadline) {
			return nil, err
		}
		logRuntimeProcessLockRetry(err, delay)
		if err := sleep(ctx, delay); err != nil {
			return nil, err
		}
		if delay *= 2; wait.max > 0 && delay > wait.max {
			delay = wait.max
		}
	}
}

func logRuntimeProcessLockRetry(err error, delay time.Duration) {
	reason := "acquire_failed"
	if errors.Is(err, ErrAlreadyRunning) {
		reason = "held_by_another_process"
	}
	slog.Warn("sync runtime process lock is not available yet; retrying", "reason", reason, "retry_in", delay.String())
}

// processLockFailure records a one-way loss without passing an error through
// cancellation values. The same failure is inspected before worker startup
// and is retained for Ready/Run once the runtime is active.
type processLockFailure struct {
	mu  stdsync.Mutex
	err error
}

func (failure *processLockFailure) Record(err error) {
	if failure == nil || err == nil {
		return
	}
	failure.mu.Lock()
	if failure.err == nil {
		failure.err = err
	}
	failure.mu.Unlock()
}

func (failure *processLockFailure) Err() error {
	if failure == nil {
		return nil
	}
	failure.mu.Lock()
	defer failure.mu.Unlock()
	return failure.err
}

// SessionOwner remains a compatibility name for the lower-level shared
// command-lane module. Keeping this alias lets existing internal callers share
// one pointer while allowing the sync supervisor to depend on mutation
// recovery without an import cycle.
type SessionOwner = session.Owner

// NewSessionOwner constructs the shared logical-mailbox command owner.
func NewSessionOwner(logical identity.LogicalMailboxID, providerSession provider.ProviderSession) (*SessionOwner, error) {
	return session.New(logical, providerSession)
}

// Worker is one enabled Gmail mailbox. Owner is the required shared command
// owner; constructing it is the only place a raw Task 4 session enters this
// package, so sync and mutation can share the same owner pointer.
type Worker struct {
	Account identity.AccountID
	Mailbox provider.MailboxRef
	Owner   *SessionOwner
}

type workerKey struct {
	account identity.AccountID
	logical identity.LogicalMailboxID
	mailbox string
	epoch   uint64
}

func (worker Worker) Key() workerKey {
	return workerKey{account: worker.Account, logical: worker.Mailbox.Logical, mailbox: worker.Mailbox.Provider.ID, epoch: worker.Mailbox.Provider.Epoch}
}

func (worker Worker) validate() error {
	if worker.Account.IsZero() || worker.Owner == nil || worker.Mailbox.Validate() != nil || worker.Owner.LogicalMailbox() != worker.Mailbox.Logical {
		return errors.New("sync worker is invalid")
	}
	return nil
}

// Options holds only worker-owned bounds. Provider protocol limits remain in
// the Task 4 module; the runtime cannot widen them.
type Options struct {
	PageSize     uint16
	PollDeadline time.Duration
	// DailyDownloadBudget caps, per mail account and rolling 24 hours, the
	// IMAP bytes after which a first sync pauses. Zero keeps each provider's
	// default: GmailDailyDownloadBudget for Gmail, no cap for the others.
	DailyDownloadBudget uint64
	// TenantDailyDownloadBudget caps, over all of the tenant's mail accounts
	// and rolling 24 hours, the IMAP bytes after which a first sync pauses.
	// Zero is no cap.
	TenantDailyDownloadBudget uint64
	// TenantDailyDownloadBudgetFor, when set, is read at each check in place
	// of TenantDailyDownloadBudget: a hosted tenant's own limit changes it
	// without a restart.
	TenantDailyDownloadBudgetFor func(context.Context) uint64
}

// tenantDailyDownloadBudget is the tenant-wide budget in force now.
func (options Options) tenantDailyDownloadBudget(ctx context.Context) uint64 {
	if options.TenantDailyDownloadBudgetFor != nil {
		return options.TenantDailyDownloadBudgetFor(ctx)
	}
	return options.TenantDailyDownloadBudget
}

func (options Options) pageSize() uint16 {
	if options.PageSize == 0 {
		return defaultPageSize
	}
	return options.PageSize
}

func (options Options) pollDeadline() time.Duration {
	if options.PollDeadline == 0 {
		return defaultPollDeadline
	}
	return options.PollDeadline
}

func (options Options) validate() error {
	if options.pageSize() == 0 || options.pageSize() > 500 {
		return errors.New("sync page size is outside the provider bound")
	}
	if options.pollDeadline() < minimumPollDeadline || options.pollDeadline() > maximumPollDeadline {
		return errors.New("sync poll deadline is outside the provider bound")
	}
	return nil
}

// Delta is published only after the matching durable checkpoint transaction
// returns. It intentionally contains no credentials, raw provider transcript,
// or message body; later transport work can derive client deltas from it.
type Delta struct {
	Account     identity.AccountID
	Mailbox     provider.MailboxRef
	Cursor      string
	Revision    uint64
	Publication mail.CommittedProjection
	Committed   bool
}

// Publisher is the client-delta seam. A nil publisher is valid for a node that
// has no enrolled client transport yet.
type Publisher interface {
	Publish(context.Context, Delta) error
}

// Recovery is the supervisor-owned gate for durable mutation, draft, and Sent
// heads. Its implementation owns authoritative observation and never exposes
// a provider-changing retry to the runtime; Run invokes it before workers can
// reach their first Gmail command.
type Recovery interface {
	Recover(context.Context) error
	RecoverDraft(context.Context, mail.DraftID) error
}

// RecoveryFactory binds the account discovered under the runtime lifetime lock
// to its mutation/draft/Sent supervisor. It receives no provider session,
// secret, or caller operation, so construction cannot bypass runtime ordering.
type RecoveryFactory interface {
	NewRecovery(identity.AccountID) (Recovery, error)
}

type RecoveryFactoryFunc func(identity.AccountID) (Recovery, error)

func (factory RecoveryFactoryFunc) NewRecovery(account identity.AccountID) (Recovery, error) {
	if factory == nil {
		return nil, errors.New("sync recovery factory is unavailable")
	}
	return factory(account)
}

type runtimeStore interface {
	Load(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (mail.MailboxCheckpoint, error)
	// KnownRawIDs reads a mailbox's whole committed membership, for a
	// reconcile page that needs it.
	KnownRawIDs(ctx context.Context, account identity.AccountID, state mail.MailboxCheckpoint) ([]string, error)
	Commit(context.Context, identity.AccountID, mail.MailboxCheckpoint, mail.MailboxCheckpoint, []provider.ProviderMessageChange, providerIdentityScope) (mail.CommittedProjection, error)
	Reset(context.Context, identity.AccountID, mail.MailboxCheckpoint, uint32) (mail.MailboxCheckpoint, error)
	// RecordFailure persists a failure: a retry deadline, or a block tag, and
	// the failure's own tag for status and logs.
	RecordFailure(ctx context.Context, account identity.AccountID, state mail.MailboxCheckpoint, failureCount uint32, nextAttemptAt *time.Time, blockedErrorTag, lastErrorTag vocabulary.ErrorTag) error
	PendingPublications(context.Context, identity.AccountID, int) ([]mail.CommittedProjection, error)
	AcknowledgePublication(context.Context, identity.AccountID, uint64) error
	ReadDraft(context.Context, identity.AccountID, mail.DraftID) (mail.Draft, error)
}

// Runtime concentrates checkpoint ordering, initial silence, and restart
// determinism behind SyncOnce. Supervision and network wakeup policy build on
// this single transaction-shaped operation.
type Runtime struct {
	store           runtimeStore
	account         identity.AccountID
	workers         map[workerKey]*managedWorker
	publisher       Publisher
	options         Options
	hooks           runtimeHooks
	processLock     processLock
	processLockWait processLockWait
	bootstrap       runtimeBootstrap
	afterBootstrap  func(context.Context, identity.AccountID) error
	recovery        Recovery
	recoveryFactory RecoveryFactory
	repository      *postgres.Repository
	recoveryLane    chan struct{}
	recoveryWake    chan struct{}
	// baselineChanged wakes workers waiting for every sibling view to finish
	// its initial import. Without this gate, a caught-up view can enter a long
	// provider wait while another view's retry is still pending.
	baselineChanged chan struct{}
	// epochViewRefreshMu serializes owner-view refreshes when several mailbox
	// workers observe a provider UIDVALIDITY rollover concurrently. Each
	// refresh reloads all sibling checkpoints so a later refresh cannot restore
	// an already-advanced sibling to its retired epoch.
	epochViewRefreshMu stdsync.Mutex
	sessionFactory     ProviderSessionFactory
	secretStore        secrets.SecretStore
	viewLoader         runtimeProviderViewLoader

	reconfigureMu  stdsync.Mutex
	sessionConfigs map[identity.LogicalMailboxID]provider.SessionConfig

	// identityScopes records, per opened session owner, whether its Gmail
	// message/thread identifiers are namespaced. It is decided once when the
	// owner is opened (one session generation) from the durable primary flag,
	// so a page never mixes raw and namespaced identifiers.
	identityScopesMu stdsync.Mutex
	identityScopes   map[*SessionOwner]providerIdentityScope

	// downloads books each mail account's IMAP download for its daily budget.
	downloads downloadMeter

	mu              stdsync.Mutex
	lifecycleDone   chan struct{}
	runStarted      bool
	running         bool
	lifecycleLive   bool
	stopping        bool
	runCtx          context.Context
	runCancel       context.CancelFunc
	fatal           error
	unconfigured    bool
	recovered       bool
	clientAPIReady  bool
	mutationReady   bool
	recoveryBlocked bool
	// recoveryOutstanding is true from a recovery pass that left a head
	// unresolved until a later pass resolves every head. Workers and reads
	// run meanwhile; only the unresolved heads' mailbox queues wait.
	recoveryOutstanding bool
	// recoveryHoldsAdmission is true while a recovery retry has closed
	// mutation admission (waiting for in-flight mutations, then running its
	// pass). A Reconfigure must not reopen admission then.
	recoveryHoldsAdmission bool
	// recoveryLogged is the last outstanding-recovery cause logged, so a
	// retry every minute logs only a change.
	recoveryLogged string
	// background joins goroutines Run starts besides workers (the
	// publication worker) before Run returns.
	background stdsync.WaitGroup
	// settled is closed once nothing Run started still runs (see Settled).
	settledOnce stdsync.Once
	settled     chan struct{}
	// publicationWake asks the publication worker to publish what was just
	// committed; it holds at most one request, which covers every commit
	// before the worker takes it.
	publicationWake chan struct{}
	// publicationsLive is set (under mu) while Run lets requestPublication
	// start the publication worker, and publicationRunning while one runs.
	// The worker runs only while there is something to publish: an idle
	// account keeps no goroutine for it.
	publicationsLive   bool
	publicationRunning bool
	// publishMu keeps one publishPending at a time, so revisions are
	// published in order by whichever path drains the outbox.
	publishMu stdsync.Mutex
	// publicationPanicRevision and publicationPanics are the revision whose
	// publication last panicked and how many times in a row (publishMu).
	publicationPanicRevision uint64
	publicationPanics        int
	configCurrent            bool
	lastDelay                time.Duration
	maintenance              *maintenanceGate

	// mutationsInFlight counts mutations admitted by BeginMutation that have
	// not returned. mutationsDrained is non-nil while it is positive and is
	// closed when it returns to zero.
	mutationsInFlight int
	mutationsDrained  chan struct{}
}

type runtimeProviderViewLoader func(context.Context, identity.AccountID) ([]postgres.RuntimeProviderMailboxView, error)

// ProviderSessionFactory is the production/test seam that opens a Task 4
// session only after the runtime owns the dedicated PostgreSQL advisory lock.
// It deliberately exposes no raw credential bytes or provider command lane.
type ProviderSessionFactory interface {
	Open(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error)
}

type ProviderSessionOpener func(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error)

func (opener ProviderSessionOpener) Open(ctx context.Context, config provider.SessionConfig, store host.SecretStore) (provider.ProviderSession, error) {
	if opener == nil {
		return nil, errors.New("provider session factory is unavailable")
	}
	return opener(ctx, config, store)
}

// RuntimeDependencies is the narrow production construction seam. The
// runtime owns configuration loading, the lifetime lock, cursor-key first
// install, one session owner per logical mailbox, and worker construction.
// Callers provide neither workers nor provider secrets.
type RuntimeDependencies struct {
	Repository     *postgres.Repository
	SecretStore    secrets.SecretStore
	SessionFactory ProviderSessionFactory
	// GoogleOAuth is process-local validated OAuth configuration. It is
	// intentionally separate from durable provider SessionConfig and is used
	// only when Runtime constructs its default immutable provider.Opener. The
	// production bootstrap constructs one *provider.Opener and passes that same
	// instance here and to provider.NewGoogleSetup; this fallback exists only
	// for nodes whose caller has not supplied SessionFactory.
	GoogleOAuth provider.GoogleOAuthRuntimeConfig
	// GoogleDesktopOAuth is the Desktop-app client that issued imported Gmail
	// refresh tokens. It is used, like GoogleOAuth, only by the default opener.
	GoogleDesktopOAuth      provider.GoogleOAuthRuntimeConfig
	Publisher               Publisher
	RecoveryFactory         RecoveryFactory
	Options                 Options
	MaxLogicalMailboxes     int
	MaxProviderMailboxViews int
	// AfterBootstrap runs under the Runtime advisory lock after provider
	// session owners have been built, but before recovery, worker I/O, and
	// readiness. It is the internal construction point for dependencies such
	// as Task 6 attachment lifecycle that must share that ownership boundary.
	AfterBootstrap func(context.Context, identity.AccountID) error
	// ProcessLock is the runtime's ownership lock. Nil selects the
	// database-wide session advisory lock (single mode, unchanged). A
	// multi-mode process passes the tenant's runtime lease.
	ProcessLock ProcessLock
}

// runtimeBootstrapResult keeps the durable singleton account separate from
// the enabled worker snapshot. A configured account may have zero enabled
// views, but it still owns publication replay and mutation/draft recovery.
type runtimeBootstrapResult struct {
	Account        identity.AccountID
	Workers        []Worker
	SessionConfigs map[identity.LogicalMailboxID]provider.SessionConfig
	Unconfigured   bool
}

type runtimeBootstrap func(context.Context) (runtimeBootstrapResult, error)

const (
	defaultMaxLogicalMailboxes     = 4096
	defaultMaxProviderMailboxViews = 4096
)

// NewRuntime builds the production account runtime supervisor. Tests that
// need scripted workers use the package-private constructor below; production
// code cannot bypass the account/configuration/session construction order.
func NewRuntime(dependencies RuntimeDependencies) (*Runtime, error) {
	if dependencies.Repository == nil || dependencies.SecretStore == nil {
		return nil, errors.New("sync runtime dependencies are unavailable")
	}
	if dependencies.SessionFactory == nil {
		opener, err := provider.NewOpenerWithClients(dependencies.GoogleOAuth, dependencies.GoogleDesktopOAuth)
		if err != nil {
			return nil, err
		}
		// The Node's provider HTTP is http.DefaultClient (it honours the environment's proxy settings),
		// as before the core got its own environment-free client.
		opener.SetHTTPClient(http.DefaultClient)
		dependencies.SessionFactory = opener
	}
	if dependencies.MaxLogicalMailboxes == 0 {
		dependencies.MaxLogicalMailboxes = defaultMaxLogicalMailboxes
	}
	if dependencies.MaxProviderMailboxViews == 0 {
		dependencies.MaxProviderMailboxViews = defaultMaxProviderMailboxViews
	}
	if dependencies.MaxLogicalMailboxes < 1 || dependencies.MaxLogicalMailboxes > defaultMaxLogicalMailboxes || dependencies.MaxProviderMailboxViews < 1 || dependencies.MaxProviderMailboxViews > defaultMaxProviderMailboxViews {
		return nil, errors.New("sync runtime configuration bounds are invalid")
	}
	runtime, err := newRuntimeWithHooks(postgresStore{repository: dependencies.Repository}, nil, dependencies.Publisher, dependencies.Options, runtimeHooks{})
	if err != nil {
		return nil, err
	}
	runtime.processLock = dependencies.ProcessLock
	if runtime.processLock == nil {
		runtime.processLock = postgresRuntimeLock{repository: dependencies.Repository}
	}
	runtime.processLockWait = defaultProcessLockWait
	runtime.repository = dependencies.Repository
	runtime.sessionFactory = dependencies.SessionFactory
	runtime.secretStore = dependencies.SecretStore
	runtime.viewLoader = func(ctx context.Context, account identity.AccountID) ([]postgres.RuntimeProviderMailboxView, error) {
		return dependencies.Repository.LoadRuntimeProviderMailboxViewsForAccount(ctx, account, dependencies.MaxLogicalMailboxes, dependencies.MaxProviderMailboxViews)
	}
	if dependencies.RecoveryFactory != nil {
		runtime.recoveryFactory = dependencies.RecoveryFactory
	} else {
		// The production supervisor owns durable mutation/draft/Sent recovery.
		// It is constructed only after the lifetime lock and mailbox/session
		// bootstrap, through a read-only Gmail observer over those same owners.
		runtime.recoveryFactory = RecoveryFactoryFunc(func(account identity.AccountID) (Recovery, error) {
			return mutation.NewSupervisor(dependencies.Repository, account, newGmailRecoveryObserver(runtime, dependencies.Repository))
		})
	}
	runtime.bootstrap = productionBootstrap{loadAccount: dependencies.Repository.LoadRuntimeAccount, loadViews: runtime.viewLoader, secretStore: dependencies.SecretStore, runtime: runtime}.start
	runtime.afterBootstrap = dependencies.AfterBootstrap
	return runtime, nil
}

// newRuntimeFromWorkers remains package-private so deterministic sync tests
// can exercise the deep supervisor without creating a secret-backed session.
func newRuntimeFromWorkers(repository *postgres.Repository, workers []Worker, publisher Publisher, options Options) (*Runtime, error) {
	if repository == nil {
		return nil, errors.New("sync runtime repository is unavailable")
	}
	runtime, err := newRuntimeWithHooks(postgresStore{repository: repository}, workers, publisher, options, runtimeHooks{})
	if err != nil {
		return nil, err
	}
	runtime.processLock = postgresRuntimeLock{repository: repository}
	return runtime, nil
}

type productionBootstrap struct {
	loadAccount func(context.Context) (identity.AccountID, error)
	loadViews   runtimeProviderViewLoader
	secretStore secrets.SecretStore
	runtime     *Runtime
}

func (bootstrap productionBootstrap) start(ctx context.Context) (runtimeBootstrapResult, error) {
	if bootstrap.loadAccount == nil || bootstrap.loadViews == nil {
		return runtimeBootstrapResult{}, errors.New("sync runtime bootstrap is unavailable")
	}
	account, err := bootstrap.loadAccount(ctx)
	if errors.Is(err, mail.ErrNotFound) {
		// Enrollment/configuration remains owned by later tasks. Keep this
		// process alive but fail readiness closed without opening secrets.
		return runtimeBootstrapResult{Unconfigured: true}, nil
	}
	if err != nil {
		return runtimeBootstrapResult{}, err
	}
	configured, err := bootstrap.loadViews(ctx, account)
	if err != nil {
		return runtimeBootstrapResult{}, err
	}
	// This key is account-scoped rather than worker-scoped. It is required for
	// authenticated search cursors even while every provider view is disabled.
	if err := ensureSearchCursorAuthenticationKey(ctx, bootstrap.secretStore, account); err != nil {
		return runtimeBootstrapResult{}, err
	}
	if bootstrap.runtime == nil {
		return runtimeBootstrapResult{}, errors.New("sync runtime bootstrap is unavailable")
	}
	plan, err := planRuntimeProviderViews(account, configured, true)
	if err != nil {
		return runtimeBootstrapResult{}, err
	}
	workers, _, err := bootstrap.runtime.openRuntimeProviderPlan(ctx, plan, nil)
	if err != nil {
		return runtimeBootstrapResult{}, err
	}
	return runtimeBootstrapResult{Account: account, Workers: workers, SessionConfigs: copyRuntimeSessionConfigs(plan.configs)}, nil
}

// runtimeProviderViewPlan is the single durable-view policy shared by first
// bootstrap and later reconfiguration. Loaders return durable data only; they
// never select existing owners or decide which SessionConfig is equivalent.
type runtimeProviderViewPlan struct {
	views   []postgres.RuntimeProviderMailboxView
	configs map[identity.LogicalMailboxID]provider.SessionConfig
}

// planRuntimeProviderViews builds the worker plan from the durable views.
// At startup (leaveOutInconsistent) a view the durable catalog holds in an
// inconsistent shape leaves out its whole mail account (logical mailbox),
// logged, so one bad row cannot keep every other account from starting. A
// live Reconfigure stays strict: it refuses the catalog, keeping the current
// owners and fencing mutations until a consistent catalog arrives. A view that
// names no account at all cannot be attributed and always fails the plan.
func planRuntimeProviderViews(account identity.AccountID, views []postgres.RuntimeProviderMailboxView, leaveOutInconsistent bool) (runtimeProviderViewPlan, error) {
	if account.IsZero() {
		return runtimeProviderViewPlan{}, errors.New("sync runtime account is unavailable")
	}
	excluded := make(map[identity.LogicalMailboxID]string)
	configs := make(map[identity.LogicalMailboxID]provider.SessionConfig)
	seen := make(map[workerKey]struct{}, len(views))
	for _, view := range views {
		logical := view.ProviderMailbox.Logical
		if view.Account != account || logical == (identity.LogicalMailboxID{}) {
			return runtimeProviderViewPlan{}, mail.ErrConflict
		}
		if _, out := excluded[logical]; out {
			continue
		}
		if view.ProviderMailbox.Validate() != nil || view.Session.Account != account || view.Session.Logical != logical || view.Session.Provider == "" || view.Session.IMAPUsername == "" || view.Session.SMTPUsername == "" {
			excluded[logical] = "invalid_view"
			continue
		}
		key := workerKey{account: view.Account, logical: logical, mailbox: view.ProviderMailbox.Provider.ID, epoch: view.ProviderMailbox.Provider.Epoch}
		if _, found := seen[key]; found {
			excluded[logical] = "duplicate_view"
			continue
		}
		seen[key] = struct{}{}
		if existing, found := configs[logical]; found {
			if !sameSessionConfig(existing, view.Session) {
				excluded[logical] = "inconsistent_session"
			}
			continue
		}
		configs[logical] = copyRuntimeSessionConfig(view.Session)
	}
	plan := runtimeProviderViewPlan{configs: make(map[identity.LogicalMailboxID]provider.SessionConfig, len(configs))}
	for logical, config := range configs {
		if _, out := excluded[logical]; !out {
			plan.configs[logical] = config
		}
	}
	for _, view := range views {
		if _, out := excluded[view.ProviderMailbox.Logical]; !out {
			plan.views = append(plan.views, view)
		}
	}
	if len(excluded) != 0 && !leaveOutInconsistent {
		return runtimeProviderViewPlan{}, mail.ErrConflict
	}
	for _, reason := range excluded {
		slog.Warn("sync node left out a mail account whose stored provider views are inconsistent; the other accounts start", "reason", reason)
	}
	sort.Slice(plan.views, func(left, right int) bool {
		leftView, rightView := plan.views[left], plan.views[right]
		for index := range leftView.ProviderMailbox.Logical {
			if leftView.ProviderMailbox.Logical[index] != rightView.ProviderMailbox.Logical[index] {
				return leftView.ProviderMailbox.Logical[index] < rightView.ProviderMailbox.Logical[index]
			}
		}
		if leftView.ProviderMailbox.Provider.ID != rightView.ProviderMailbox.Provider.ID {
			return leftView.ProviderMailbox.Provider.ID < rightView.ProviderMailbox.Provider.ID
		}
		return leftView.ProviderMailbox.Provider.Epoch < rightView.ProviderMailbox.Provider.Epoch
	})
	return plan, nil
}

func sameSessionConfig(left, right provider.SessionConfig) bool {
	return reflect.DeepEqual(left, right)
}

func copyRuntimeSessionConfig(config provider.SessionConfig) provider.SessionConfig {
	copy := config
	if config.Generic != nil {
		generic := *config.Generic
		if config.Generic.SyncMailboxIDs != nil {
			generic.SyncMailboxIDs = append([]string(nil), config.Generic.SyncMailboxIDs...)
		}
		copy.Generic = &generic
	}
	return copy
}

func copyRuntimeSessionConfigs(configs map[identity.LogicalMailboxID]provider.SessionConfig) map[identity.LogicalMailboxID]provider.SessionConfig {
	if len(configs) == 0 {
		return nil
	}
	copy := make(map[identity.LogicalMailboxID]provider.SessionConfig, len(configs))
	for logical, config := range configs {
		copy[logical] = copyRuntimeSessionConfig(config)
	}
	return copy
}

func (runtime *Runtime) openRuntimeProviderPlan(ctx context.Context, plan runtimeProviderViewPlan, retained map[identity.LogicalMailboxID]*SessionOwner) ([]Worker, []*SessionOwner, error) {
	if runtime == nil || runtime.sessionFactory == nil {
		return nil, nil, errors.New("sync runtime session factory is unavailable")
	}
	owners := make(map[identity.LogicalMailboxID]*SessionOwner, len(plan.configs))
	for logical, owner := range retained {
		if owner != nil {
			owners[logical] = owner
		}
	}
	opened := make([]*SessionOwner, 0, len(plan.configs))
	closeOpened := func() {
		for _, owner := range opened {
			_ = owner.Close()
		}
	}
	workers := make([]Worker, 0, len(plan.views))
	for _, view := range plan.views {
		owner := owners[view.ProviderMailbox.Logical]
		if owner == nil {
			session, err := runtime.sessionFactory.Open(ctx, view.Session, secrets.CorePort(runtime.secretStore))
			var providerErr *provider.ProviderError
			if err != nil && ctx.Err() == nil && errors.As(err, &providerErr) {
				// One mail account whose session cannot open (a deleted or
				// malformed credential, an unreadable secret store, a missing
				// OAuth client) gets a worker over a deferred session: its sync
				// records the failure against that mailbox alone, parking it
				// for a credential or retrying a transient cause, while the
				// other accounts start.
				if session != nil {
					_ = session.Close()
				}
				slog.Warn("sync node could not open a mail account's provider session; that account waits and retries while the others start", "error_tag", providerErr.Tag, "retry", providerErr.Retry)
				session, err = newDeferredSession(runtime.sessionFactory, view.Session, runtime.secretStore), nil
			}
			if err != nil {
				if session != nil {
					_ = session.Close()
				}
				closeOpened()
				return nil, nil, err
			}
			owner, err = NewSessionOwner(view.ProviderMailbox.Logical, session)
			if err != nil {
				_ = session.Close()
				closeOpened()
				return nil, nil, err
			}
			runtime.recordProviderIdentityScope(owner, providerIdentityScopeFor(view))
			owners[view.ProviderMailbox.Logical] = owner
			opened = append(opened, owner)
		}
		workers = append(workers, Worker{Account: view.Account, Mailbox: view.ProviderMailbox, Owner: owner})
	}
	return workers, opened, nil
}

// CurrentSessionOwners returns a detached, deterministic snapshot for the
// main-owned API assembler. Callers share the same owner pointers but cannot
// mutate Runtime's worker collection or its result slice.
func (runtime *Runtime) CurrentSessionOwners() []*SessionOwner {
	if runtime == nil {
		return nil
	}
	runtime.mu.Lock()
	owners := make(map[identity.LogicalMailboxID]*SessionOwner)
	for _, worker := range runtime.workers {
		if worker != nil && worker.worker.Owner != nil {
			owners[worker.worker.Owner.LogicalMailbox()] = worker.worker.Owner
		}
	}
	runtime.mu.Unlock()
	logicals := make([]identity.LogicalMailboxID, 0, len(owners))
	for logical := range owners {
		logicals = append(logicals, logical)
	}
	sort.Slice(logicals, func(left, right int) bool {
		for index := range logicals[left] {
			if logicals[left][index] != logicals[right][index] {
				return logicals[left][index] < logicals[right][index]
			}
		}
		return false
	})
	result := make([]*SessionOwner, 0, len(logicals))
	for _, logical := range logicals {
		result = append(result, owners[logical])
	}
	return result
}

// Reconfigure reloads the durable provider-view snapshot under the Runtime
// ownership policy. It preserves cached client reads during recoverable
// provider configuration failure while fencing semantic mutations until a
// complete, exact owner set is again installed.
func (runtime *Runtime) Reconfigure(ctx context.Context, account identity.AccountID) error {
	if runtime == nil || ctx == nil || account.IsZero() {
		return errors.New("sync runtime reconfiguration is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.reconfigureMu.Lock()
	defer runtime.reconfigureMu.Unlock()
	runtime.mu.Lock()
	if !runtime.lifecycleLive || runtime.stopping || runtime.runCtx == nil || runtime.runCtx.Err() != nil || runtime.account != account || runtime.unconfigured || runtime.fatal != nil || runtime.viewLoader == nil {
		runtime.mu.Unlock()
		return errors.New("sync runtime reconfiguration is unavailable")
	}
	runtime.mutationReady = false
	runtime.configCurrent = false
	configs := copyRuntimeSessionConfigs(runtime.sessionConfigs)
	current := make(map[identity.LogicalMailboxID]*SessionOwner)
	for _, managed := range runtime.workers {
		if managed == nil || managed.worker.Owner == nil {
			continue
		}
		logical := managed.worker.Owner.LogicalMailbox()
		if owner, found := current[logical]; found && owner != managed.worker.Owner {
			runtime.mu.Unlock()
			return errors.New("sync runtime session owner configuration is inconsistent")
		}
		current[logical] = managed.worker.Owner
	}
	loader := runtime.viewLoader
	runtime.mu.Unlock()

	views, err := loader(ctx, account)
	if err != nil {
		return err
	}
	plan, err := planRuntimeProviderViews(account, views, false)
	if err != nil {
		return err
	}
	retained := make(map[identity.LogicalMailboxID]*SessionOwner)
	for logical, config := range plan.configs {
		if owner := current[logical]; owner != nil && sameSessionConfig(configs[logical], config) {
			retained[logical] = owner
		}
	}
	retainedWorkers := make([]Worker, 0, len(plan.views))
	for _, view := range plan.views {
		if owner := retained[view.ProviderMailbox.Logical]; owner != nil {
			retainedWorkers = append(retainedWorkers, Worker{Account: view.Account, Mailbox: view.ProviderMailbox, Owner: owner})
		}
	}
	// Retiring first is intentional: a changed credential/session cannot race
	// any old provider command while its replacement is being opened.
	if err := runtime.ReconcileWorkers(ctx, retainedWorkers); err != nil {
		return err
	}
	workers, opened, err := runtime.openRuntimeProviderPlan(ctx, plan, retained)
	if err != nil {
		return err
	}
	if err := runtime.ReconcileWorkers(ctx, workers); err != nil {
		for _, owner := range opened {
			_ = owner.Close()
		}
		return err
	}
	if beforePublish := runtime.hooks.beforeReconfigurePublish; beforePublish != nil {
		beforePublish()
	}
	runtime.mu.Lock()
	if !runtime.lifecycleLive || runtime.stopping || runtime.runCtx == nil || runtime.runCtx.Err() != nil || runtime.account != account || runtime.unconfigured || runtime.fatal != nil {
		runtime.mu.Unlock()
		return errors.New("sync runtime reconfiguration is unavailable")
	}
	runtime.sessionConfigs = copyRuntimeSessionConfigs(plan.configs)
	runtime.configCurrent = true
	// Reopen only the admission this reconfiguration closed. Before startup
	// recovery has succeeded, mutations are admitted only while a pass is
	// blocked and waiting for an exact retry; during a recovery pass, or while
	// a retry waits for in-flight mutations, recovery holds admission closed.
	runtime.mutationReady = (runtime.running && !runtime.recoveryHoldsAdmission) || runtime.recoveryBlocked
	live := make(map[*SessionOwner]struct{}, len(runtime.workers))
	for _, managed := range runtime.workers {
		if managed != nil && managed.worker.Owner != nil {
			live[managed.worker.Owner] = struct{}{}
		}
	}
	runtime.mu.Unlock()
	runtime.retainProviderIdentityScopes(live)
	return nil
}

func (runtime *Runtime) closePreLiveOwners() {
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	workers := make([]*managedWorker, 0, len(runtime.workers))
	for _, worker := range runtime.workers {
		workers = append(workers, worker)
	}
	runtime.workers = make(map[workerKey]*managedWorker)
	runtime.sessionConfigs = nil
	runtime.configCurrent = false
	runtime.mu.Unlock()
	runtime.retainProviderIdentityScopes(nil)
	for _, worker := range workers {
		worker.retire()
	}
	closeRetiredOwners(workers, nil)
}

func closeRuntimeWorkerOwners(workers []Worker) {
	owners := make(map[*SessionOwner]struct{}, len(workers))
	for _, worker := range workers {
		if worker.Owner != nil {
			owners[worker.Owner] = struct{}{}
		}
	}
	for owner := range owners {
		_ = owner.Close()
	}
}

func ensureSearchCursorAuthenticationKey(ctx context.Context, store secrets.SecretStore, account identity.AccountID) error {
	if store == nil || account.IsZero() {
		return mail.ErrConflict
	}
	ref, err := secrets.NewAccountSecretRef(account, secrets.SecretKindSearchCursorAuthenticationKey)
	if err != nil {
		return err
	}
	key, err := store.Get(ctx, ref)
	if err == nil {
		defer wipeRuntimeKey(key)
		if len(key) != 32 {
			return mail.ErrConflict
		}
		return nil
	}
	if !errors.Is(err, secrets.ErrNotFound) {
		return err
	}
	var generated [32]byte
	if _, err := cryptorand.Read(generated[:]); err != nil {
		return err
	}
	defer wipeRuntimeKey(generated[:])
	return store.Put(ctx, ref, generated[:])
}

func wipeRuntimeKey(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func newRuntime(store runtimeStore, workers []Worker, publisher Publisher, options Options) (*Runtime, error) {
	return newRuntimeWithHooks(store, workers, publisher, options, runtimeHooks{})
}

type postgresStore struct{ repository *postgres.Repository }

func (store postgresStore) Load(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerID string) (mail.MailboxCheckpoint, error) {
	return store.repository.LoadMailboxCheckpoint(ctx, account, logical, providerID)
}

func (store postgresStore) Commit(ctx context.Context, account identity.AccountID, expected, next mail.MailboxCheckpoint, changes []provider.ProviderMessageChange, identities providerIdentityScope) (mail.CommittedProjection, error) {
	delta, err := projectionDelta(expected, next.Cursor, next.ObservedUIDValidity, next.BaselineComplete, changes, identities)
	if err != nil {
		return mail.CommittedProjection{}, err
	}
	committed, err := store.repository.CommitProjectionDelta(ctx, account, delta)
	if err != nil || committed.Revision == 0 {
		return committed, err
	}
	return store.repository.LoadCommittedProjection(ctx, account, committed.Revision)
}

func (store postgresStore) Reset(ctx context.Context, account identity.AccountID, state mail.MailboxCheckpoint, observedUIDValidity uint32) (mail.MailboxCheckpoint, error) {
	return store.repository.ResetMailboxCheckpoint(ctx, account, state, observedUIDValidity)
}

// firstSyncPageGate is a store that bounds the first-sync pages in flight
// across the Node.
type firstSyncPageGate interface {
	AcquireFirstSyncPage(ctx context.Context) (func(), error)
}

func (store postgresStore) AcquireFirstSyncPage(ctx context.Context) (func(), error) {
	return store.repository.AcquireFirstSyncPage(ctx)
}

func (store postgresStore) KnownRawIDs(ctx context.Context, account identity.AccountID, state mail.MailboxCheckpoint) ([]string, error) {
	return store.repository.LoadKnownRawIDs(ctx, account, state.LogicalMailbox, state.Provider, provider.MaxKnownRawIDs)
}

func (store postgresStore) RecordFailure(ctx context.Context, account identity.AccountID, state mail.MailboxCheckpoint, failureCount uint32, nextAttemptAt *time.Time, blockedErrorTag, lastErrorTag vocabulary.ErrorTag) error {
	return store.repository.RecordMailboxFailure(ctx, account, state, failureCount, nextAttemptAt, blockedErrorTag, lastErrorTag)
}

func (store postgresStore) PendingPublications(ctx context.Context, account identity.AccountID, limit int) ([]mail.CommittedProjection, error) {
	return store.repository.LoadPendingProjectionPublications(ctx, account, limit)
}

func (store postgresStore) AcknowledgePublication(ctx context.Context, account identity.AccountID, revision uint64) error {
	return store.repository.AcknowledgeProjectionPublication(ctx, account, revision)
}

func (store postgresStore) ReadDraft(ctx context.Context, account identity.AccountID, id mail.DraftID) (mail.Draft, error) {
	return store.repository.ReadDraft(ctx, account, id)
}

func cloneTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copy := value.UTC()
	return &copy
}

// providerIdentityScope decides how a session's provider identifiers become
// projection message and thread IDs. The zero value is undecided and every
// durable commit refuses it: an owner whose decision is unknown must never
// fall back to raw identifiers that could collide with another Gmail account.
type providerIdentityScope struct {
	decided         bool
	namespacedGmail bool
}

// rawProviderIdentities keeps provider identifiers unchanged: generic
// identities already include the logical mailbox, and a mailbox with the
// sticky raw_provider_ids flag keeps its historical Gmail values.
var rawProviderIdentities = providerIdentityScope{decided: true}

// providerIdentityScopeFor namespaces the Gmail identifiers of every logical
// mailbox without the sticky raw_provider_ids flag, so two Gmail accounts of
// one Plainpost account cannot collide and promotion never switches IDs.
func providerIdentityScopeFor(view postgres.RuntimeProviderMailboxView) providerIdentityScope {
	return providerIdentityScope{decided: true, namespacedGmail: view.Session.Provider == provider.ProviderGmail && !view.RawProviderIDs}
}

func (scope providerIdentityScope) identity(logical identity.LogicalMailboxID, raw string) string {
	return mail.ScopedProviderIdentity(logical, !scope.namespacedGmail, raw)
}

func (runtime *Runtime) recordProviderIdentityScope(owner *SessionOwner, scope providerIdentityScope) {
	runtime.identityScopesMu.Lock()
	defer runtime.identityScopesMu.Unlock()
	if runtime.identityScopes == nil {
		runtime.identityScopes = make(map[*SessionOwner]providerIdentityScope)
	}
	runtime.identityScopes[owner] = scope
}

// providerIdentityScope returns the scope fixed when owner was opened. An
// owner that was never opened from a durable view has an undecided scope,
// which the durable projection store rejects.
func (runtime *Runtime) providerIdentityScope(owner *SessionOwner) providerIdentityScope {
	runtime.identityScopesMu.Lock()
	defer runtime.identityScopesMu.Unlock()
	return runtime.identityScopes[owner]
}

func (runtime *Runtime) retainProviderIdentityScopes(live map[*SessionOwner]struct{}) {
	runtime.identityScopesMu.Lock()
	defer runtime.identityScopesMu.Unlock()
	for owner := range runtime.identityScopes {
		if _, found := live[owner]; !found {
			delete(runtime.identityScopes, owner)
		}
	}
}

func projectionDelta(state mail.MailboxCheckpoint, nextCursor string, observedUIDValidity uint32, baselineComplete bool, changes []provider.ProviderMessageChange, identities providerIdentityScope) (mail.ProviderDelta, error) {
	if state.LogicalMailbox == (identity.LogicalMailboxID{}) || state.Provider.Validate() != nil || nextCursor == "" || observedUIDValidity == 0 || state.Revision >= mail.MaxCounter {
		return mail.ProviderDelta{}, errors.New("provider page checkpoint is invalid")
	}
	if !identities.decided {
		return mail.ProviderDelta{}, errors.New("provider identity scope is undecided")
	}
	delta := mail.ProviderDelta{
		LogicalMailbox:      state.LogicalMailbox,
		Provider:            state.Provider,
		ExpectedCursor:      state.Cursor,
		ExpectedRevision:    state.Revision,
		Cursor:              nextCursor,
		Revision:            state.Revision + 1,
		ObservedUIDValidity: observedUIDValidity,
		BaselineComplete:    baselineComplete,
	}
	mailbox := provider.MailboxRef{Logical: state.LogicalMailbox, Provider: state.Provider}
	for _, change := range changes {
		if change.Ref.Mailbox != mailbox {
			return mail.ProviderDelta{}, errors.New("provider page crossed mailbox boundary")
		}
		switch change.Kind {
		case provider.ChangeUpsert:
			message, err := projectionMessage(change.Message, state.LogicalMailbox, identities)
			if err == nil {
				var membership mail.Membership
				membership, err = projectionMembership(state.LogicalMailbox, state.Provider, change.Ref.RawID, message, change.Message)
				if err == nil {
					delta.Messages = append(delta.Messages, message)
					delta.Memberships = append(delta.Memberships, membership)
					continue
				}
			}
			if change.Message == nil {
				return mail.ProviderDelta{}, err
			}
			// Even its minimal projection is invalid: quarantine this one
			// message rather than fail the page, the mailbox and the runtime.
			slog.Warn("sync skipped a message whose projection is invalid", "error_tag", provider.TagInvalid)
			delta.Skipped = append(delta.Skipped, mail.SkippedMessage{LogicalMailbox: state.LogicalMailbox, Provider: state.Provider, RawID: change.Ref.RawID, ErrorTag: string(provider.TagInvalid)})
		case provider.ChangeSkipped:
			if change.Message != nil || change.SkipTag == "" {
				return mail.ProviderDelta{}, errors.New("provider skip is malformed")
			}
			slog.Warn("sync skipped a message the provider could not read", "error_tag", change.SkipTag)
			delta.Skipped = append(delta.Skipped, mail.SkippedMessage{LogicalMailbox: state.LogicalMailbox, Provider: state.Provider, RawID: change.Ref.RawID, ErrorTag: string(change.SkipTag)})
		case provider.ChangeMetadata:
			if change.Message != nil {
				return mail.ProviderDelta{}, errors.New("provider flag update contains message content")
			}
			delta.MembershipUpdates = append(delta.MembershipUpdates, mail.MembershipUpdate{
				LogicalMailbox: state.LogicalMailbox,
				Provider:       state.Provider,
				RawID:          change.Ref.RawID,
				Flags:          projectionFlags(change.Flags),
				Labels:         boundedLabels(change.Labels),
			})
		case provider.ChangeMembershipRemoved:
			if change.Message != nil {
				return mail.ProviderDelta{}, errors.New("provider membership removal contains message content")
			}
			delta.MembershipRemovals = append(delta.MembershipRemovals, mail.MembershipRemoval{
				LogicalMailbox: state.LogicalMailbox,
				Provider:       state.Provider,
				RawID:          change.Ref.RawID,
			})
		default:
			return mail.ProviderDelta{}, errors.New("provider page contains an unknown change")
		}
	}
	if err := delta.Validate(); err != nil {
		return mail.ProviderDelta{}, err
	}
	return delta, nil
}

func projectionMessage(normalized *provider.NormalizedMessage, logical identity.LogicalMailboxID, identities providerIdentityScope) (mail.Message, error) {
	if normalized == nil {
		return mail.Message{}, errors.New("provider upsert omitted its normalized message")
	}
	textBody, err := projectionBody(normalized.TextBody)
	if err != nil {
		return mail.Message{}, err
	}
	htmlBody, err := projectionBody(normalized.HTMLBody)
	if err != nil {
		return mail.Message{}, err
	}
	message := mail.Message{
		ID:           mail.MessageID(identities.identity(logical, normalized.ProviderStableID)),
		ThreadID:     mail.ThreadID(identities.identity(logical, normalized.ProviderThreadID)),
		RFCMessageID: boundedRFCMessageID(normalized.RFCMessageID),
		InReplyTo:    boundedMessageIDs(normalized.InReplyTo),
		References:   boundedMessageIDs(normalized.References),
		From:         boundedAddresses(normalized.From),
		ReplyTo:      boundedAddresses(normalized.ReplyTo),
		To:           boundedAddresses(normalized.To),
		CC:           boundedAddresses(normalized.CC),
		BCC:          boundedAddresses(normalized.BCC),
		Subject:      truncateUTF8(normalized.Subject, mail.MaxTextBytes),
		ReceivedAt:   normalized.ReceivedAt,
		TextBody:     textBody,
		HTMLBody:     htmlBody,

		ListUnsubscribe:     normalized.ListUnsubscribe,
		ListUnsubscribePost: normalized.ListUnsubscribePost,
		AutoSubmitted:       classify.AutoSubmitted(normalized.RawHeader),
	}
	if normalized.Sender != nil {
		if sender, ok := boundedAddress(*normalized.Sender); ok {
			message.SenderAddress = &sender
		}
	}
	if normalized.SentAt != nil {
		sent := normalized.SentAt.UTC()
		message.SentAt = &sent
	}
	message.Sender = truncateUTF8(projectionAddress(firstAddress(normalized.From)), mail.MaxAddressPartBytes)
	if message.Sender == "" && message.SenderAddress != nil {
		message.Sender = truncateUTF8(projectionAddress(provider.Address{DisplayName: message.SenderAddress.DisplayName, Mailbox: message.SenderAddress.Mailbox}), mail.MaxAddressPartBytes)
	}
	// Recipients is a derived, bounded list; To, Cc and Bcc are each within
	// their own bound but together may not be, so it keeps the first ones.
	for _, addresses := range [][]provider.Address{normalized.To, normalized.CC, normalized.BCC} {
		for _, address := range addresses {
			if len(message.Recipients) == maxProjectedRecipients {
				break
			}
			message.Recipients = append(message.Recipients, truncateUTF8(projectionAddress(address), mail.MaxAddressPartBytes))
		}
	}
	switch {
	case textBody.State == mail.BodyComplete:
		message.Body = textBody.Value
	case htmlBody.State == mail.BodyComplete:
		message.Body = htmlBody.Value
	}
	for _, part := range normalized.CalendarParts {
		message.CalendarParts = append(message.CalendarParts, mail.CalendarPart{Path: part.Path, Method: part.Method, ContentType: part.ContentType, Bytes: append([]byte(nil), part.Bytes...)})
	}
	for _, part := range normalized.Parts {
		if part.Disposition == provider.DispositionNone {
			continue
		}
		if part.Path == "" || part.Filename == "" || part.MIMEType == "" {
			return mail.Message{}, errors.New("provider attachment descriptor is incomplete")
		}
		message.Attachments = append(message.Attachments, mail.Attachment{
			PartID: part.Path, Filename: truncateUTF8(part.Filename, 512), MIME: truncateUTF8(part.MIMEType, 255), Size: part.DeclaredSize,
			Disposition: projectionDisposition(part.Disposition), ContentID: truncateUTF8(part.ContentID, mail.MaxRFCMessageIDBytes),
		})
	}
	if err := message.Validate(); err != nil {
		// One message past a projection bound (an address or subject longer
		// than the projection keeps, say) must not fail its page: that would
		// stop the mailbox at this message for good. It is kept as a minimal
		// message instead; only a message whose identity is invalid fails.
		minimal := minimalProjectionMessage(message)
		if minimal.Validate() != nil {
			return mail.Message{}, err
		}
		return minimal, nil
	}
	return message, nil
}

// maxProjectedRecipients is mail.Message's bound on its derived Recipients.
const maxProjectedRecipients = mail.MaxListEntries

// maxProjectedSubjectBytes is mail.Message's bound on Subject.
const maxProjectedSubjectBytes = mail.MaxTextBytes

// minimalProjectionMessage keeps a message's identity, thread, dates and the
// subject when it fits, with no addresses, references or attachments, and a
// body marked omitted_oversized.
func minimalProjectionMessage(full mail.Message) mail.Message {
	minimal := mail.Message{
		ID:         full.ID,
		ThreadID:   full.ThreadID,
		From:       []mail.Address{},
		ReplyTo:    []mail.Address{},
		To:         []mail.Address{},
		CC:         []mail.Address{},
		BCC:        []mail.Address{},
		ReceivedAt: full.ReceivedAt,
		SentAt:     full.SentAt,
		TextBody:   mail.BodyValue{State: mail.BodyOmittedOversized},
		HTMLBody:   mail.BodyValue{State: mail.BodyAbsent},
	}
	if len(full.Subject) <= maxProjectedSubjectBytes {
		minimal.Subject = full.Subject
	}
	minimal.RFCMessageID = boundedRFCMessageID(full.RFCMessageID)
	return minimal
}

func projectionMembership(logical identity.LogicalMailboxID, mailbox mail.ProviderMailbox, rawID string, message mail.Message, normalized *provider.NormalizedMessage) (mail.Membership, error) {
	if normalized == nil {
		return mail.Membership{}, errors.New("provider upsert omitted its normalized message")
	}
	membership := mail.Membership{
		LogicalMailbox: logical, Provider: mailbox, RawID: rawID, MessageID: message.ID,
		ProviderStableID: normalized.ProviderStableID, ProviderThreadID: normalized.ProviderThreadID,
		Flags: projectionFlags(normalized.Flags), Labels: boundedLabels(normalized.Labels),
	}
	if err := membership.Validate(); err != nil {
		return mail.Membership{}, err
	}
	return membership, nil
}

func projectionBody(body provider.BodyValue) (mail.BodyValue, error) {
	result := mail.BodyValue{State: mail.BodyState(body.State), Value: body.Value}
	if err := result.Validate(); err != nil {
		return mail.BodyValue{}, err
	}
	return result, nil
}

func projectionFlags(flags []provider.MessageFlag) []mail.MessageFlag {
	result := make([]mail.MessageFlag, 0, len(flags))
	for _, flag := range flags {
		result = append(result, mail.MessageFlag(flag))
	}
	return result
}

func projectionDisposition(disposition provider.PartDisposition) mail.AttachmentDisposition {
	return mail.AttachmentDisposition(disposition)
}

func firstAddress(addresses []provider.Address) provider.Address {
	if len(addresses) == 0 {
		return provider.Address{}
	}
	return addresses[0]
}

func projectionAddress(address provider.Address) string {
	if address.DisplayName == "" {
		return address.Mailbox
	}
	if address.Mailbox == "" {
		return address.DisplayName
	}
	return address.DisplayName + " <" + address.Mailbox + ">"
}

var _ runtimeStore = postgresStore{}

// runtimeHooks exists only to make retry and shutdown sequencing deterministic
// in package tests. Production callers cannot inject time or randomness.
type runtimeHooks struct {
	sleep                    func(context.Context, time.Duration) error
	jitter                   func(time.Duration, time.Duration) time.Duration
	now                      func() time.Time
	recovery                 Recovery
	loadProviderMailboxViews runtimeProviderViewLoader
	sessionFactory           ProviderSessionFactory
	beforeReconfigurePublish func()
	// The lock-order hooks are test-only barriers. They are nil in production
	// and let package tests hold the exact mutex boundary without timing sleeps.
	beforeReconcileInitialUnlock func()
	// When set, this callback must acquire runtime.mu and return owning it.
	// It exists only so tests can prove an epoch refresh is blocked behind a
	// reconciliation-held runtime.mu without using a wall-clock race.
	acquireEpochRefreshRuntimeLock func()
	beforeRetiredWorkersWait       func()
	// recoveryRetry overrides blockedRecoveryRetryInterval in tests.
	recoveryRetry time.Duration
	// mutationDrainBound overrides inFlightMutationDrainBound in tests.
	mutationDrainBound time.Duration
	// newTimer starts the blocked-recovery retry timer and the in-flight
	// mutation drain bound. Tests replace it with a fake clock.
	newTimer func(time.Duration) runtimeTimer
	// shutdownBound overrides defaultShutdownBound in tests.
	shutdownBound time.Duration
	// parkedRecheck overrides parkedMailboxRecheckInterval in tests.
	parkedRecheck time.Duration
	// baselineCheckInterval overrides baselineCheckInterval in tests.
	baselineCheckInterval time.Duration
	// processLeaseCheckBound overrides defaultProcessLeaseCheckBound in tests.
	processLeaseCheckBound time.Duration
	// inboxLaneRetry overrides inboxLaneRetry in tests.
	inboxLaneRetry time.Duration
}

// runtimeTimer is the part of *time.Timer the recovery loop uses.
type runtimeTimer interface {
	C() <-chan time.Time
	Stop() bool
}

type systemRuntimeTimer struct{ timer *time.Timer }

func newSystemRuntimeTimer(duration time.Duration) runtimeTimer {
	return systemRuntimeTimer{timer: time.NewTimer(duration)}
}

func (timer systemRuntimeTimer) C() <-chan time.Time { return timer.timer.C }
func (timer systemRuntimeTimer) Stop() bool          { return timer.timer.Stop() }

// blockedRecoveryRetryInterval re-runs a blocked durable-recovery pass without
// waiting for a client mutation. An unobserved reconciling head resolves only
// once its mail.OperationReconciliationWindow elapses, and an abandoned
// never-started head only after recovery passes of this process have observed
// it for mail.UnstartedHeadWindow; nothing else would wake a Node that no
// client is talking to. One minute matches the default sync poll deadline, so
// the retry costs no more provider reads than normal sync.
const blockedRecoveryRetryInterval = time.Minute

// inFlightMutationDrainBound bounds how long a blocked-recovery retry waits
// for mutations admitted before it closed admission. A mutation that has
// already claimed its mailbox head when the wait begins holds its execution
// lease for at most mail.OperationClaimLease until it stamps provider start
// (the stamp is refused once that lease has expired), then for
// mail.ProviderCallLeaseFor from the stamp, at most mail.MaxProviderCallLease
// (a submission of the largest draft). The extra minute covers the detached
// write that records the provider outcome. The bound does not cover a
// mutation that is still waiting for its mailbox lane or claim when the wait
// begins, nor a provider call that overruns its lease: recovery may then run
// beside it. Recovery still leaves every live lease owned by this process
// untouched, so such a mutation is pre-empted only once its own lease has
// expired. The wait ends as soon as the admitted mutations finish, so the
// bound is reached only by a large message's provider call.
var inFlightMutationDrainBound = mail.OperationClaimLease + mail.MaxProviderCallLease + time.Minute

func newRuntimeWithHooks(store runtimeStore, workers []Worker, publisher Publisher, options Options, hooks runtimeHooks) (*Runtime, error) {
	if store == nil || options.validate() != nil {
		return nil, errors.New("sync runtime dependencies are invalid")
	}
	if hooks.sleep == nil {
		hooks.sleep = sleepContext
	}
	if hooks.jitter == nil {
		hooks.jitter = cryptoJitter
	}
	if hooks.now == nil {
		hooks.now = time.Now
	}
	if hooks.recoveryRetry <= 0 {
		hooks.recoveryRetry = blockedRecoveryRetryInterval
	}
	if hooks.mutationDrainBound <= 0 {
		hooks.mutationDrainBound = inFlightMutationDrainBound
	}
	if hooks.newTimer == nil {
		hooks.newTimer = newSystemRuntimeTimer
	}
	if hooks.parkedRecheck <= 0 {
		hooks.parkedRecheck = parkedMailboxRecheckInterval
	}
	if hooks.baselineCheckInterval <= 0 {
		hooks.baselineCheckInterval = baselineCheckInterval
	}
	desired, err := validatedWorkers(workers)
	if err != nil {
		return nil, err
	}
	account, err := workersAccount(desired)
	if err != nil {
		return nil, err
	}
	recoveryLane := make(chan struct{}, 1)
	recoveryLane <- struct{}{}
	runtime := &Runtime{
		store: store, account: account, workers: make(map[workerKey]*managedWorker, len(desired)),
		publisher: publisher, options: options, hooks: hooks, recovery: hooks.recovery,
		recoveryLane: recoveryLane, recoveryWake: make(chan struct{}, 1),
		baselineChanged: make(chan struct{}), publicationWake: make(chan struct{}, 1),
		sessionFactory: hooks.sessionFactory, viewLoader: hooks.loadProviderMailboxViews,
		sessionConfigs: make(map[identity.LogicalMailboxID]provider.SessionConfig),
		maintenance:    newMaintenanceGate(),
	}
	for key, worker := range desired {
		runtime.workers[key] = newManagedWorker(worker)
	}
	return runtime, nil
}

type ownerKey struct {
	account identity.AccountID
	logical identity.LogicalMailboxID
}

// validatedWorkers turns an enabled-account snapshot into one worker per
// enabled provider mailbox. A logical mailbox can expose INBOX, Sent, and
// other Gmail views at once, but all of those workers must share exactly one
// SessionOwner. The provider epoch is intentionally not a second ownership
// dimension: a changed epoch replaces the old worker rather than allowing
// both epochs to issue commands at once.
func validatedWorkers(workers []Worker) (map[workerKey]Worker, error) {
	result, ownerViews, err := collectValidatedWorkers(workers)
	if err != nil {
		return nil, err
	}
	for owner, views := range ownerViews {
		if err := owner.ConfigureProviderViews(views); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func collectValidatedWorkers(workers []Worker) (map[workerKey]Worker, map[*SessionOwner][]provider.MailboxRef, error) {
	result := make(map[workerKey]Worker, len(workers))
	logicalOwners := make(map[ownerKey]*SessionOwner, len(workers))
	ownerAssignments := make(map[*SessionOwner]ownerKey, len(workers))
	ownerViews := make(map[*SessionOwner][]provider.MailboxRef, len(workers))
	for _, worker := range workers {
		if err := worker.validate(); err != nil {
			return nil, nil, err
		}
		key := worker.Key()
		if _, found := result[key]; found {
			return nil, nil, errors.New("sync worker is duplicated")
		}
		identityKey := ownerKey{account: worker.Account, logical: worker.Mailbox.Logical}
		if assignedOwner, found := logicalOwners[identityKey]; found && assignedOwner != worker.Owner {
			return nil, nil, errors.New("sync logical mailbox has more than one session owner")
		}
		if assigned, found := ownerAssignments[worker.Owner]; found && assigned != identityKey {
			return nil, nil, errors.New("sync session owner crosses account or logical mailbox")
		}
		result[key] = worker
		logicalOwners[identityKey] = worker.Owner
		ownerAssignments[worker.Owner] = identityKey
		ownerViews[worker.Owner] = append(ownerViews[worker.Owner], worker.Mailbox)
	}
	return result, ownerViews, nil
}

// workersAccount rejects an accidental cross-account worker collection while
// deliberately allowing an empty snapshot. Bootstrap fills that empty case
// from the singleton account configuration instead of inferring no account.
func workersAccount(workers map[workerKey]Worker) (identity.AccountID, error) {
	var account identity.AccountID
	for _, worker := range workers {
		if account.IsZero() {
			account = worker.Account
			continue
		}
		if account != worker.Account {
			return identity.AccountID{}, errors.New("sync workers span multiple accounts")
		}
	}
	return account, nil
}

func (result runtimeBootstrapResult) validatedWorkers() (map[workerKey]Worker, error) {
	desired, err := validatedWorkers(result.Workers)
	if err != nil {
		return nil, err
	}
	if result.Unconfigured {
		if !result.Account.IsZero() || len(desired) != 0 {
			return nil, errors.New("unconfigured sync runtime returned account workers")
		}
		return desired, nil
	}
	if result.Account.IsZero() {
		return nil, errors.New("configured sync runtime account is unavailable")
	}
	for _, worker := range desired {
		if worker.Account != result.Account {
			return nil, errors.New("sync bootstrap worker crosses configured account")
		}
	}
	return desired, nil
}

func sameWorker(left, right Worker) bool {
	return left.Account == right.Account && left.Mailbox == right.Mailbox && left.Owner == right.Owner
}

// acquireLifecycle serializes changes to the desired worker set without
// holding a mutex while a retired worker joins or a provider session closes.
// Waiting callers block on the in-flight lifecycle completion channel, then
// re-plan against the newest complete worker set.
func (runtime *Runtime) acquireLifecycle(ctx context.Context, allowStopping bool) (func(), error) {
	for {
		runtime.mu.Lock()
		if runtime.stopping && !allowStopping {
			runtime.mu.Unlock()
			return nil, ErrRuntimeStopping
		}
		if done := runtime.lifecycleDone; done != nil {
			runtime.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-done:
				continue
			}
		}
		done := make(chan struct{})
		runtime.lifecycleDone = done
		runtime.mu.Unlock()
		var once stdsync.Once
		return func() {
			once.Do(func() {
				runtime.mu.Lock()
				if runtime.lifecycleDone == done {
					runtime.lifecycleDone = nil
					close(done)
				}
				runtime.mu.Unlock()
			})
		}, nil
	}
}

type managedWorker struct {
	worker   Worker
	triggers chan struct{}

	syncMu stdsync.Mutex

	mu             stdsync.Mutex
	dirty          bool
	reconcile      bool
	requestedSync  uint64
	completedSync  uint64
	completion     chan struct{}
	waitGeneration uint64
	waitCancel     context.CancelFunc
	syncHandoff    *session.SyncHandoff
	retired        bool
	runCancel      context.CancelFunc
	done           chan struct{}
	// parked is set while the mailbox is durably blocked, so its park is
	// logged once and its resumption once.
	parked bool
	// keyOutages counts the consecutive key provider outages this mailbox's
	// pages met: each one waits longer (capped at backoffCap), so after a long
	// outage the tenants do not all come back to the key provider at once. A
	// page that lands resets it.
	keyOutages uint32
	// panicStreaks counts, by worker stage (synchronize, wait-for-change),
	// the panics in a row of that stage. A stage's success clears it, and
	// another stage's does not: a provider wait that panics after every
	// page that works still reaches the slow retry, though each page's
	// commit clears the mailbox's failure_count.
	panicStreaks map[string]uint32
	// progress counts this process's first-sync pages of the mailbox for
	// the periodic progress log.
	progress baselineProgress
	// lastBaselineCheck is when this caught-up INBOX last checked for new
	// mail between its siblings' first-sync pages. Only its run loop uses it.
	lastBaselineCheck time.Time
	// lane is INBOX's own IDLE connection (inbox_lane.go); nil for other
	// views and for sessions that cannot open one.
	lane *inboxLane
	// syncNow is set (under mu) by RequestMailboxReconcile: the next page ends
	// a sibling's IDLE on the account's connection instead of queueing behind it.
	syncNow bool
	// caughtUp is set once a page of this worker saw (or committed) its
	// mailbox's first sync complete, and cleared by an epoch reset. A
	// sibling's wait checks it before it reads the checkpoint: a completed
	// first sync stays complete for its epoch, so a caught-up account's waits
	// read no sibling checkpoint at all.
	caughtUp atomic.Bool
}

func (worker *managedWorker) takeSyncNow() bool {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	now := worker.syncNow
	worker.syncNow = false
	return now
}

func newManagedWorker(worker Worker) *managedWorker {
	managed := &managedWorker{worker: worker, triggers: make(chan struct{}, 1), completion: make(chan struct{})}
	if isInboxView(worker.Mailbox) && worker.Owner.CanWatchChanges() {
		managed.lane = &inboxLane{}
	}
	return managed
}

func (worker *managedWorker) enqueue(reconcile bool) uint64 {
	if worker == nil {
		return 0
	}
	worker.mu.Lock()
	if worker.retired {
		worker.mu.Unlock()
		return 0
	}
	worker.dirty = true
	worker.reconcile = worker.reconcile || reconcile
	if reconcile {
		worker.requestedSync++
	}
	generation := worker.requestedSync
	cancel := worker.waitCancel
	worker.mu.Unlock()
	select {
	case worker.triggers <- struct{}{}:
	default:
	}
	if cancel != nil {
		cancel()
	}
	return generation
}

// continueSync queues the next page of a sync that has more, keeping its
// reconcile mode. Unlike enqueue it is no new request for a sync, so no
// waiter's generation moves.
func (worker *managedWorker) continueSync(reconcile bool) {
	if worker == nil {
		return
	}
	worker.mu.Lock()
	if worker.retired {
		worker.mu.Unlock()
		return
	}
	worker.dirty = true
	worker.reconcile = worker.reconcile || reconcile
	worker.mu.Unlock()
	select {
	case worker.triggers <- struct{}{}:
	default:
	}
}

func (worker *managedWorker) markSyncCompleted(reconcile bool) {
	if worker == nil || !reconcile {
		return
	}
	worker.mu.Lock()
	if worker.completedSync < worker.requestedSync {
		worker.completedSync = worker.requestedSync
		close(worker.completion)
		worker.completion = make(chan struct{})
	}
	worker.mu.Unlock()
}

func (worker *managedWorker) waitSync(ctx context.Context, generation uint64) error {
	if worker == nil || generation == 0 {
		return nil
	}
	for {
		worker.mu.Lock()
		if worker.completedSync >= generation {
			worker.mu.Unlock()
			return nil
		}
		done := worker.completion
		worker.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (worker *managedWorker) beginRun(parent context.Context) (context.Context, chan struct{}, bool) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.retired || worker.runCancel != nil {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	worker.runCancel = cancel
	worker.done = done
	return ctx, done, true
}

func (worker *managedWorker) finishRun(done chan struct{}) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.done != done {
		return
	}
	worker.runCancel = nil
	close(done)
}

func (worker *managedWorker) retire() {
	if worker == nil {
		return
	}
	worker.mu.Lock()
	if worker.retired {
		worker.mu.Unlock()
		return
	}
	worker.retired = true
	runCancel := worker.runCancel
	waitCancel := worker.waitCancel
	handoff := worker.syncHandoff
	worker.syncHandoff = nil
	worker.mu.Unlock()
	worker.worker.Owner.AbandonSync(handoff)
	if waitCancel != nil {
		waitCancel()
	}
	if runCancel != nil {
		runCancel()
	}
}

func (worker *managedWorker) installSyncHandoff(handoff *session.SyncHandoff) bool {
	if worker == nil || handoff == nil {
		return false
	}
	worker.mu.Lock()
	if worker.retired || worker.syncHandoff != nil {
		worker.mu.Unlock()
		worker.worker.Owner.AbandonSync(handoff)
		return false
	}
	worker.syncHandoff = handoff
	worker.mu.Unlock()
	return true
}

func (worker *managedWorker) takeSyncHandoff() *session.SyncHandoff {
	if worker == nil {
		return nil
	}
	worker.mu.Lock()
	handoff := worker.syncHandoff
	worker.syncHandoff = nil
	worker.mu.Unlock()
	return handoff
}

func (worker *managedWorker) abandonSyncHandoff() {
	if worker == nil {
		return
	}
	handoff := worker.takeSyncHandoff()
	worker.worker.Owner.AbandonSync(handoff)
}

func (worker *managedWorker) isRetired() bool {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	return worker.retired
}

func (worker *managedWorker) doneChannel() <-chan struct{} {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	return worker.done
}

func (worker *managedWorker) takeTrigger() bool {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	reconcile := worker.reconcile
	worker.dirty = false
	worker.reconcile = false
	return reconcile
}

func (worker *managedWorker) beginWait(ctx context.Context) (context.Context, func()) {
	waitCtx, cancel := context.WithCancel(ctx)
	worker.mu.Lock()
	worker.waitGeneration++
	generation := worker.waitGeneration
	worker.waitCancel = cancel
	worker.mu.Unlock()
	return waitCtx, func() {
		cancel()
		worker.mu.Lock()
		if worker.waitGeneration == generation {
			worker.waitCancel = nil
		}
		worker.mu.Unlock()
	}
}

// ReconcileWorkers applies one complete enabled-account snapshot. It removes
// disabled workers and joins their loops before starting replacements, so an
// epoch/session change cannot leave two provider command loops alive for one
// logical mailbox. Repeating an identical snapshot retains the existing loop.
func (runtime *Runtime) ReconcileWorkers(ctx context.Context, desired []Worker) error {
	if runtime == nil || ctx == nil {
		return errors.New("sync runtime is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	wanted, _, err := collectValidatedWorkers(desired)
	if err != nil {
		return err
	}
	wantedAccount, err := workersAccount(wanted)
	if err != nil {
		return err
	}

	release, err := runtime.acquireLifecycle(ctx, false)
	if err != nil {
		return err
	}

	// Check the lifecycle state before waiting for an epoch refresh, but do not
	// hold runtime.mu across that wait. Epoch refresh takes the epoch mutex
	// before briefly taking runtime.mu, so waiting here in the opposite order
	// would deadlock a concurrent reset/reconfigure pair.
	runtime.mu.Lock()
	if runtime.stopping {
		runtime.mu.Unlock()
		release()
		return ErrRuntimeStopping
	}
	if !wantedAccount.IsZero() && !runtime.account.IsZero() && runtime.account != wantedAccount {
		runtime.mu.Unlock()
		release()
		return errors.New("sync worker reconciliation crosses runtime account")
	}
	if runtime.running && runtime.runCtx != nil && runtime.runCtx.Err() != nil {
		runtime.mu.Unlock()
		release()
		return ErrRuntimeStopping
	}
	if hook := runtime.hooks.beforeReconcileInitialUnlock; hook != nil {
		hook()
	}
	runtime.mu.Unlock()

	runtime.epochViewRefreshMu.Lock()
	// Recheck every lifecycle/account invariant after the epoch wait. A reset
	// or stop may have completed while this reconciliation was queued.
	runtime.mu.Lock()
	if runtime.stopping {
		runtime.mu.Unlock()
		runtime.epochViewRefreshMu.Unlock()
		release()
		return ErrRuntimeStopping
	}
	if !wantedAccount.IsZero() && !runtime.account.IsZero() && runtime.account != wantedAccount {
		runtime.mu.Unlock()
		runtime.epochViewRefreshMu.Unlock()
		release()
		return errors.New("sync worker reconciliation crosses runtime account")
	}
	if runtime.account.IsZero() && !wantedAccount.IsZero() {
		runtime.account = wantedAccount
	}
	if runtime.running && runtime.runCtx != nil && runtime.runCtx.Err() != nil {
		runtime.mu.Unlock()
		runtime.epochViewRefreshMu.Unlock()
		release()
		return ErrRuntimeStopping
	}
	// Derive and install a durable, current owner snapshot before deciding
	// which managed workers to retain. The mutex is deliberately released
	// before retiring or joining workers.
	wanted, err = runtime.revalidateOwnerViewsLocked(ctx, wanted)
	if err != nil {
		runtime.mu.Unlock()
		runtime.epochViewRefreshMu.Unlock()
		release()
		return err
	}
	retained := make(map[workerKey]*managedWorker, len(wanted))
	retired := make([]*managedWorker, 0, len(runtime.workers))
	for key, current := range runtime.workers {
		wantedWorker, found := wanted[key]
		if found && sameWorker(current.worker, wantedWorker) {
			retained[key] = current
			continue
		}
		retired = append(retired, current)
	}
	runtime.workers = retained
	running := runtime.running
	runCtx := runtime.runCtx
	runtime.mu.Unlock()
	runtime.epochViewRefreshMu.Unlock()
	for _, worker := range retired {
		worker.retire()
	}
	// A sibling waiting for these workers' baselines re-checks without them.
	runtime.signalBaselineChanged()

	if hook := runtime.hooks.beforeRetiredWorkersWait; hook != nil {
		hook()
	}
	desiredOwners := workerOwners(wanted)
	if err := waitForWorkers(ctx, retired); err != nil {
		go func() {
			defer release()
			defer safego.Catch(safego.SyncWorker, nil) // see closeRetiredOwnersBounded
			_ = waitForWorkers(context.Background(), retired)
			closeRetiredOwners(retired, managedWorkerOwners(retained))
		}()
		return err
	}
	runtime.mu.Lock()
	if runtime.stopping {
		runtime.mu.Unlock()
		closeRetiredOwners(retired, managedWorkerOwners(retained))
		release()
		return ErrRuntimeStopping
	}
	if runtime.fatal != nil {
		err := runtime.fatal
		runtime.mu.Unlock()
		closeRetiredOwners(retired, managedWorkerOwners(retained))
		release()
		return err
	}
	if runtime.running && (runtime.runCtx == nil || runtime.runCtx.Err() != nil) {
		runtime.mu.Unlock()
		closeRetiredOwners(retired, managedWorkerOwners(retained))
		release()
		return ErrRuntimeStopping
	}
	added := make([]struct {
		key    workerKey
		worker *managedWorker
	}, 0, len(wanted))
	for key, worker := range wanted {
		if _, retained := runtime.workers[key]; retained {
			continue
		}
		managed := newManagedWorker(worker)
		runtime.workers[key] = managed
		added = append(added, struct {
			key    workerKey
			worker *managedWorker
		}{key: key, worker: managed})
	}
	runtime.mu.Unlock()
	closeRetiredOwners(retired, desiredOwners)
	if running && runCtx != nil {
		for _, worker := range added {
			runtime.startWorker(runCtx, worker.key, worker.worker)
		}
	}
	release()
	return nil
}

func workerOwners(workers map[workerKey]Worker) map[*SessionOwner]struct{} {
	owners := make(map[*SessionOwner]struct{}, len(workers))
	for _, worker := range workers {
		owners[worker.Owner] = struct{}{}
	}
	return owners
}

func managedWorkerOwners(workers map[workerKey]*managedWorker) map[*SessionOwner]struct{} {
	owners := make(map[*SessionOwner]struct{}, len(workers))
	for _, worker := range workers {
		owners[worker.worker.Owner] = struct{}{}
	}
	return owners
}

func waitForWorkers(ctx context.Context, workers []*managedWorker) error {
	for _, worker := range workers {
		done := worker.doneChannel()
		if done == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
	}
	return nil
}

func closeRetiredOwners(workers []*managedWorker, retainedOwners map[*SessionOwner]struct{}) {
	closed := make(map[*SessionOwner]struct{}, len(workers))
	for _, worker := range workers {
		owner := worker.worker.Owner
		if _, retained := retainedOwners[owner]; retained {
			continue
		}
		if _, alreadyClosed := closed[owner]; alreadyClosed {
			continue
		}
		closed[owner] = struct{}{}
		_ = owner.Close()
	}
}

// closeRetiredOwnersBounded prevents an uncooperative provider Close from
// pinning process shutdown forever. The owner remains closed to all callers
// before this starts; a tardy adapter cleanup cannot reacquire the runtime
// advisory lock after Run returns.
func closeRetiredOwnersBounded(ctx context.Context, workers []*managedWorker, retainedOwners map[*SessionOwner]struct{}) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Closing a provider session reads its server's reply (LOGOUT): a
		// panic there ends only the close.
		defer safego.Catch(safego.SyncWorker, nil)
		closeRetiredOwners(workers, retainedOwners)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (runtime *Runtime) startWorker(runCtx context.Context, key workerKey, worker *managedWorker) {
	if runCtx == nil {
		return
	}
	ctx, done, started := worker.beginRun(runCtx)
	if !started {
		return
	}
	go func() {
		defer worker.finishRun(done)
		// A panic outside a page or wait (they recover their own) restarts the
		// worker's loop after a backoff instead of ending the process.
		safego.Restart(ctx, safego.SyncWorker, func(ctx context.Context) { runtime.runWorker(ctx, key, worker) })
	}()
}

// SyncOnce applies exactly one bounded provider page. It deliberately reloads
// the durable state for every call, so a process restart or failed publication
// cannot cause it to consume a page from an in-memory checkpoint.
func (runtime *Runtime) SyncOnce(ctx context.Context, key workerKey) error {
	if runtime == nil {
		return errors.New("sync runtime is unavailable")
	}
	runtime.mu.Lock()
	recoveryPending := (runtime.recovery != nil || runtime.recoveryFactory != nil) && !runtime.recovered
	runtime.mu.Unlock()
	if recoveryPending {
		return errors.New("sync runtime recovery is not complete")
	}
	if _, err := runtime.syncOne(ctx, key, false, nil, false); err != nil {
		return err
	}
	// The one-page entry point also publishes what it committed; the
	// running runtime leaves that to its publication worker instead.
	account := key.account
	return runtime.publishAdmitted(ctx, account)
}

type syncOutcome struct {
	state      mail.MailboxCheckpoint
	hasMore    bool
	epochReset bool
	// reconcileNeeded: an incremental page saw that something left the mailbox (provider.SyncPage.ReconcileNeeded).
	reconcileNeeded bool
}

// checkpointFailure keeps a loaded durable checkpoint with the error that
// occurred after it was read. The supervisor uses it to persist retry state;
// callers only observe the wrapped provider/checkpoint error.
type checkpointFailure struct {
	state mail.MailboxCheckpoint
	err   error
}

func (failure *checkpointFailure) Error() string { return failure.err.Error() }
func (failure *checkpointFailure) Unwrap() error { return failure.err }

// classifyCheckpointError keeps transient database failures (dropped
// connections, restarts, timeouts) in the runtime's bounded
// retry lane. Each attempt reloads the durable checkpoint, so retrying is safe
// even when a lost acknowledgement hid a commit; treating the failure as a raw
// checkpoint failure would stop the whole runtime instead.
//
// A key provider outage stays a plain transient error rather than a provider
// failure: retryWorker retries it in the same lane without recording a
// failure, so the mailbox's failure count and retry schedule do not move.
func classifyCheckpointError(err error) error {
	// A serialization failure that outlasted the repository's own retries is
	// contention, not an outage: it is retried in the same lane too, a second or
	// two later, instead of growing the mailbox's failure backoff (which reached
	// minutes during busy first syncs while the next attempt would have landed).
	if errors.Is(err, tenantkeys.ErrUnavailable) || postgres.IsRetryableTransactionError(err) {
		return err
	}
	if postgres.IsTransientError(err) {
		return provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, err)
	}
	return err
}

// retryDeferred is not a fresh failure. It represents a restart observing the
// persisted deadline of an earlier failure, so waiting it must not increment
// failure_count or overwrite the original bounded schedule.
type retryDeferred struct{ until time.Time }

func (deferred *retryDeferred) Error() string { return "sync worker retry is not due" }

// pageFailure is a recovered panic of a page or wait on state, as the
// failure retryWorker records: a non-retryable protocol failure, which takes
// the ordinary backoff for its first quickRetriesBeforeSlow tries and then
// the slow retry, since a fixed Node release is what clears it. Before the
// checkpoint loaded there is no failure count to grow; the panic is returned
// alone and retried on the worker's own backoff.
func pageFailure(state mail.MailboxCheckpoint, panicked *safego.PanicError) error {
	if state.Provider.ID == "" || state.Provider.Epoch == 0 {
		return panicked
	}
	return &checkpointFailure{state: state, err: &panickedPage{
		providerErr: provider.NewError(provider.TagProtocol, provider.RetryNever, 0, nil),
		panicked:    panicked,
	}}
}

// panickedPage is a page's or wait's panic as the provider failure retryWorker
// records, keeping the panic for it to see (provider.NewError keeps no cause).
type panickedPage struct {
	providerErr *provider.ProviderError
	panicked    *safego.PanicError
}

func (page *panickedPage) Error() string   { return page.panicked.Error() }
func (page *panickedPage) Unwrap() []error { return []error{page.providerErr, page.panicked} }

// syncOne applies exactly one provider page. It deliberately reloads the
// durable state for every attempt, so a process restart cannot consume a page
// from an in-memory checkpoint. Publishing the committed page is not part of
// it: the commit wakes the publication worker, so a slow or failing publisher
// (the notification relay, Central) never holds or fails the mailbox's sync.
func (runtime *Runtime) syncOne(ctx context.Context, key workerKey, reconcile bool, handoff *session.SyncHandoff, recoveryPreempt bool) (outcome syncOutcome, result error) {
	defer handoff.Abandon()
	if runtime == nil {
		return syncOutcome{}, errors.New("sync runtime is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return syncOutcome{}, err
	}
	if runtime.maintenance == nil {
		return syncOutcome{}, errors.New("sync runtime maintenance gate is unavailable")
	}
	var finish func()
	var err error
	ctx, finish, err = runtime.maintenance.admit(ctx)
	if err != nil {
		return syncOutcome{}, err
	}
	defer finish()
	defer func() {
		if result != nil && ctx.Err() != nil && runtime.maintenance.quiescing() {
			outcome, result = syncOutcome{}, ErrRuntimeQuiesced
		}
	}()
	runtime.mu.Lock()
	managed, found := runtime.workers[key]
	runtime.mu.Unlock()
	if !found {
		return syncOutcome{}, errWorkerUnpublished
	}
	managed.syncMu.Lock()
	defer managed.syncMu.Unlock()
	if managed.isRetired() {
		return syncOutcome{}, errWorkerRetired
	}
	worker := managed.worker
	var state mail.MailboxCheckpoint
	// A panic while the page is fetched, parsed or projected (a crafted
	// email, an odd server reply) fails this page like a provider failure,
	// so it counts toward the mailbox's failure_count and the mailbox
	// retries on the backoff, then slowly: a poison page never loops (OPS-2).
	defer func() {
		if value := recover(); value != nil {
			outcome, result = syncOutcome{}, pageFailure(state, safego.Recovered(safego.Sync, value))
		}
	}()
	defer func() { runtime.recordDownload(ctx, worker, false) }()
	state, err = runtime.store.Load(ctx, worker.Account, worker.Mailbox.Logical, worker.Mailbox.Provider.ID)
	if err != nil {
		return syncOutcome{}, fmt.Errorf("load durable sync checkpoint: %w", err)
	}
	if state.Provider.ID == "" {
		state.Provider = worker.Mailbox.Provider
	}
	if state.LogicalMailbox != (identity.LogicalMailboxID{}) && state.LogicalMailbox != worker.Mailbox.Logical {
		return syncOutcome{}, errors.New("durable sync logical mailbox is invalid")
	}
	state.LogicalMailbox = worker.Mailbox.Logical
	if state.Provider.ID != worker.Mailbox.Provider.ID || state.Provider.Epoch == 0 {
		return syncOutcome{}, errors.New("durable sync mailbox is invalid")
	}
	managed.caughtUp.Store(state.BaselineComplete)
	if state.BlockedErrorTag != "" {
		return syncOutcome{}, &checkpointFailure{state: state, err: errWorkerBlocked}
	}
	if state.NextAttemptAt != nil && runtime.hooks.now().UTC().Before(*state.NextAttemptAt) {
		return syncOutcome{}, &checkpointFailure{state: state, err: &retryDeferred{until: *state.NextAttemptAt}}
	}
	mailbox := provider.MailboxRef{Logical: worker.Mailbox.Logical, Provider: state.Provider}
	initialImport := !state.BaselineComplete
	if initialImport {
		until, paused, err := runtime.baselineBudgetPause(ctx, worker)
		if err != nil {
			return syncOutcome{}, fmt.Errorf("read the daily download budget: %w", err)
		}
		if paused {
			// Not a failure: the first sync goes on once the account's
			// rolling 24-hour download is back under its budget.
			return syncOutcome{}, &retryDeferred{until: until}
		}
	}
	if gate, ok := runtime.store.(firstSyncPageGate); ok && initialImport {
		// The slot is taken before the page is fetched and held until it is
		// committed, so a first sync waiting its turn holds no page: the
		// Node's first-sync memory is bounded by its slots, not by how many
		// tenants sync at once. New mail never waits here.
		release, err := gate.AcquireFirstSyncPage(ctx)
		if err != nil {
			return syncOutcome{}, err
		}
		defer release()
	}
	request := provider.SyncRequest{Mailbox: mailbox, PageSize: runtime.options.pageSize()}
	if initialImport {
		// A first sync reads upward page by page; each later page carries
		// the cursor its previous page committed.
		request.Mode = provider.SyncBaseline
		request.Cursor = provider.ProviderCursor(state.Cursor)
	} else if reconcile {
		// The checkpoint carries no membership; the provider reads it, all
		// of it, only if the page needs it (removals past a sample would
		// never be noticed).
		request.Mode = provider.SyncReconcile
		request.Cursor = provider.ProviderCursor(state.Cursor)
		request.Membership = func(ctx context.Context) ([]string, error) {
			known, err := runtime.store.KnownRawIDs(ctx, worker.Account, state)
			if err != nil {
				return nil, fmt.Errorf("load known provider identifiers: %w", err)
			}
			return known, nil
		}
	} else {
		request.Mode = provider.SyncIncremental
		request.Cursor = provider.ProviderCursor(state.Cursor)
	}
	var page provider.SyncPage
	synchronize := func(providerSession provider.ProviderSession) error {
		var synchronizeErr error
		page, synchronizeErr = providerSession.Synchronize(ctx, request)
		if synchronizeErr == nil && (page.HasMore || page.ReconcileNeeded) && !page.EpochReset {
			// The next page follows as soon as this one is committed; no
			// other view's IDLE may take the lane in between. So does the
			// reconcile after a page that saw something leave the mailbox:
			// queued behind a sibling's IDLE it held this view's sync turn
			// for the poll deadline, and a draft cleanup or a recovery that
			// needed the view's checkpoint waited with it.
			worker.Owner.ContinueSync(mailbox)
		}
		return synchronizeErr
	}
	defer func() {
		if result != nil {
			worker.Owner.EndSync(mailbox)
		}
	}()
	var synchronizeErr error
	// Both flags are taken, so neither outlives this page.
	laneSyncNow, requestedSyncNow := managed.lane.takeSyncNow(), managed.takeSyncNow()
	syncNow := laneSyncNow || requestedSyncNow
	if request.Mode == provider.SyncReconcile && requestedSyncNow {
		// The Node's own move asked for this check: compare with the
		// membership even if the mailbox's counts look unchanged.
		request.CompareMembership = true
	}
	if recoveryPreempt {
		if handoff != nil {
			return syncOutcome{}, provider.ErrInvalid
		}
		synchronizeErr = worker.Owner.WithRecoverySync(ctx, synchronize)
	} else if syncNow && handoff == nil {
		// INBOX's own connection saw new mail, or the Node's own move asked
		// for this mailbox's reconcile: its page ends a sibling's IDLE on the
		// account's connection instead of waiting it out.
		synchronizeErr = worker.Owner.WithMailboxSyncNow(ctx, mailbox, synchronize)
	} else {
		synchronizeErr = worker.Owner.WithMailboxSync(ctx, mailbox, handoff, synchronize)
	}
	if synchronizeErr != nil {
		if errors.Is(synchronizeErr, context.Canceled) && runtime.maintenance.quiescing() {
			return syncOutcome{}, ErrRuntimeQuiesced
		}
		return syncOutcome{}, &checkpointFailure{state: state, err: synchronizeErr}
	}
	if page.EpochReset {
		if page.Mailbox != mailbox || page.ObservedUIDValidity == 0 || page.NextCursor != "" || len(page.Changes) != 0 || page.HasMore {
			return syncOutcome{}, errors.New("provider returned an invalid epoch reset")
		}
		managed.caughtUp.Store(false)
		next, err := runtime.store.Reset(ctx, worker.Account, state, page.ObservedUIDValidity)
		if err != nil {
			return syncOutcome{}, &checkpointFailure{state: state, err: fmt.Errorf("reset provider epoch: %w", err)}
		}
		if err := runtime.refreshOwnerViewsAfterEpochReset(ctx, worker.Owner, worker.Mailbox.Logical, next.Provider); err != nil {
			return syncOutcome{}, fmt.Errorf("refresh provider epoch views: %w", err)
		}
		runtime.requestPublication()
		runtime.signalBaselineChanged()
		return syncOutcome{state: next, epochReset: true}, nil
	}
	if page.Mailbox != mailbox || page.ObservedUIDValidity == 0 || page.NextCursor == "" || len(page.Changes) > provider.MaxPageChanges || fullyReadChanges(page.Changes) > int(runtime.options.pageSize()) {
		return syncOutcome{}, errors.New("provider returned an invalid sync page")
	}
	if runtime.unchangedPage(state, page) {
		// A caught-up mailbox with nothing new: its checkpoint stands.
		return syncOutcome{state: state, reconcileNeeded: page.ReconcileNeeded}, nil
	}
	next := mail.MailboxCheckpoint{
		Provider:            state.Provider,
		LogicalMailbox:      state.LogicalMailbox,
		Cursor:              string(page.NextCursor),
		Revision:            state.Revision + 1,
		ObservedUIDValidity: page.ObservedUIDValidity,
		BaselineComplete:    state.BaselineComplete || !page.HasMore,
	}
	_, err = runtime.commitPage(ctx, worker.Account, state, next, page.Changes, runtime.providerIdentityScope(worker.Owner))
	if err != nil {
		return syncOutcome{}, &checkpointFailure{state: state, err: classifyCheckpointError(fmt.Errorf("commit provider page: %w", err))}
	}
	managed.caughtUp.Store(next.BaselineComplete)
	runtime.requestPublication()
	runtime.signalBaselineChanged()
	if initialImport {
		runtime.recordDownload(ctx, worker, true)
		managed.recordBaselinePage(worker, next.Provider, len(page.Changes), page.Remaining, next.BaselineComplete, runtime.hooks.now(), func() (uint64, bool) {
			used, err := runtime.downloadedToday(ctx, worker)
			return used, err == nil
		})
	}
	return syncOutcome{state: next, hasMore: page.HasMore, reconcileNeeded: page.ReconcileNeeded}, nil
}

// lastSuccessRefresh is how long a caught-up mailbox whose pages change
// nothing goes without a commit: one then records its last_success_at for
// operations status.
const lastSuccessRefresh = time.Hour

// unchangedPage reports whether page leaves state exactly as it is: no
// change, the same cursor, a caught-up mailbox with no failure to clear.
// Such a page is not committed. Most polls of a quiet mailbox are such pages,
// and each commit is a transaction of a dozen statements.
func (runtime *Runtime) unchangedPage(state mail.MailboxCheckpoint, page provider.SyncPage) bool {
	return len(page.Changes) == 0 && !page.HasMore && string(page.NextCursor) == state.Cursor &&
		state.BaselineComplete && page.ObservedUIDValidity == state.ObservedUIDValidity &&
		state.FailureCount == 0 && state.NextAttemptAt == nil && state.BlockedErrorTag == "" &&
		state.LastSuccessAt != nil && runtime.hooks.now().Sub(*state.LastSuccessAt) < lastSuccessRefresh
}

// fullyReadChanges counts the messages a page read in full (or tried to):
// the page size bounds those, while flag updates and removals cost no body.
func fullyReadChanges(changes []provider.ProviderMessageChange) int {
	count := 0
	for _, change := range changes {
		if change.Kind == provider.ChangeUpsert || change.Kind == provider.ChangeSkipped {
			count++
		}
	}
	return count
}

// commitPage commits one provider page. A page the database refuses for its
// data (a CHECK or a value it cannot store), rather than for its checkpoint,
// is committed again with every kept message reduced to a minimal message,
// and failing that with every message recorded as skipped. One message the
// projection did not anticipate must not stop the mailbox, or the runtime.
func (runtime *Runtime) commitPage(ctx context.Context, account identity.AccountID, state, next mail.MailboxCheckpoint, changes []provider.ProviderMessageChange, scope providerIdentityScope) (mail.CommittedProjection, error) {
	committed, err := runtime.store.Commit(ctx, account, state, next, changes, scope)
	if err == nil || !postgres.IsDataError(err) {
		return committed, err
	}
	slog.Warn("sync page refused for its data; committing its messages minimal", "error_tag", provider.TagInvalid)
	committed, err = runtime.store.Commit(ctx, account, state, next, minimalPageChanges(changes), scope)
	if err == nil || !postgres.IsDataError(err) {
		return committed, err
	}
	slog.Warn("sync page refused for its data again; recording its messages as skipped", "error_tag", provider.TagInvalid)
	return runtime.store.Commit(ctx, account, state, next, skippedPageChanges(changes), scope)
}

// minimalPageChanges reduces every kept message to its identity, thread,
// dates, flags and subject, with its body marked omitted_oversized.
func minimalPageChanges(changes []provider.ProviderMessageChange) []provider.ProviderMessageChange {
	result := make([]provider.ProviderMessageChange, 0, len(changes))
	for _, change := range changes {
		if change.Kind == provider.ChangeUpsert && change.Message != nil {
			full := change.Message
			change.Message = &provider.NormalizedMessage{
				ProviderStableID: full.ProviderStableID,
				ProviderThreadID: full.ProviderThreadID,
				Subject:          truncateUTF8(full.Subject, mail.MaxRFCMessageIDBytes),
				ReceivedAt:       full.ReceivedAt,
				SentAt:           full.SentAt,
				Flags:            append([]provider.MessageFlag(nil), full.Flags...),
				TextBody:         provider.BodyValue{State: provider.BodyOmittedOversized},
				HTMLBody:         provider.BodyValue{State: provider.BodyAbsent},
			}
		}
		result = append(result, change)
	}
	return result
}

// skippedPageChanges records every kept message of a page as skipped.
func skippedPageChanges(changes []provider.ProviderMessageChange) []provider.ProviderMessageChange {
	result := make([]provider.ProviderMessageChange, 0, len(changes))
	for _, change := range changes {
		if change.Kind == provider.ChangeUpsert {
			change = provider.ProviderMessageChange{Kind: provider.ChangeSkipped, Ref: change.Ref, SkipTag: provider.TagInvalid}
		}
		result = append(result, change)
	}
	return result
}

// refreshOwnerViewsAfterEpochReset updates the complete owner registry after
// one durable mailbox reset. The runtime can reset several sibling views at
// once, so it serializes refreshes and reloads every sibling checkpoint before
// installing the new one-epoch-per-provider-ID snapshot.
func (runtime *Runtime) refreshOwnerViewsAfterEpochReset(ctx context.Context, owner *SessionOwner, logical identity.LogicalMailboxID, replacement mail.ProviderMailbox) error {
	if runtime == nil || ctx == nil || owner == nil || logical == (identity.LogicalMailboxID{}) || replacement.Validate() != nil {
		return provider.ErrInvalid
	}
	runtime.epochViewRefreshMu.Lock()
	defer runtime.epochViewRefreshMu.Unlock()
	if hook := runtime.hooks.acquireEpochRefreshRuntimeLock; hook != nil {
		hook()
	} else {
		runtime.mu.Lock()
	}
	workers := make([]Worker, 0)
	for _, managed := range runtime.workers {
		if managed == nil || managed.worker.Owner != owner || managed.worker.Mailbox.Logical != logical {
			continue
		}
		workers = append(workers, managed.worker)
	}
	runtime.mu.Unlock()
	if len(workers) == 0 {
		return provider.ErrInvalid
	}
	views := make([]provider.MailboxRef, 0, len(workers))
	for _, worker := range workers {
		view := worker.Mailbox
		state, err := runtime.store.Load(ctx, worker.Account, logical, view.Provider.ID)
		if err != nil {
			return err
		}
		if state.Provider.ID != "" {
			view.Provider = state.Provider
		}
		if view.Provider.ID == replacement.ID {
			view.Provider = replacement
		}
		views = append(views, view)
	}
	return owner.ConfigureProviderViews(views)
}

// revalidateOwnerViewsLocked reloads every durable checkpoint immediately
// before a reconfiguration installs its final owner snapshot. The caller
// serializes this with epoch-reset refreshes; it never holds the mutex while
// retiring or joining workers.
func (runtime *Runtime) revalidateOwnerViewsLocked(ctx context.Context, wanted map[workerKey]Worker) (map[workerKey]Worker, error) {
	if runtime == nil || ctx == nil {
		return nil, provider.ErrInvalid
	}
	currentWorkers := make(map[workerKey]Worker, len(wanted))
	ownerViews := make(map[*SessionOwner][]provider.MailboxRef, len(wanted))
	for _, worker := range wanted {
		view := worker.Mailbox
		state, err := runtime.store.Load(ctx, worker.Account, view.Logical, view.Provider.ID)
		if err != nil {
			return nil, err
		}
		// Some bootstrap-only stores do not persist a mailbox row yet. Keep
		// the validated plan for that case; a real durable row with the same
		// provider ID is authoritative for epoch replacement.
		if state.LogicalMailbox == view.Logical && state.Provider.ID == view.Provider.ID && state.Provider.Validate() == nil {
			view.Provider = state.Provider
		}
		currentWorker := Worker{Account: worker.Account, Mailbox: view, Owner: worker.Owner}
		currentWorkers[currentWorker.Key()] = currentWorker
		ownerViews[worker.Owner] = append(ownerViews[worker.Owner], view)
	}
	for owner, views := range ownerViews {
		if err := owner.ConfigureProviderViews(views); err != nil {
			return nil, err
		}
	}
	return currentWorkers, nil
}

// publishPending is the only publication path. It always starts at the oldest
// unacknowledged durable revision, including after a process crash or a prior
// publisher error; a later Gmail page cannot overtake it.
func (runtime *Runtime) publishPending(ctx context.Context, account identity.AccountID) error {
	if runtime == nil || runtime.publisher == nil {
		return nil
	}
	runtime.publishMu.Lock()
	defer runtime.publishMu.Unlock()
	for {
		publications, err := runtime.store.PendingPublications(ctx, account, 500)
		if err != nil {
			return err
		}
		if len(publications) == 0 {
			return nil
		}
		for _, publication := range publications {
			err := safego.Call(safego.Publication, func() error {
				delta, err := publicationDelta(publication)
				if err != nil {
					return err
				}
				return runtime.publisher.Publish(ctx, delta)
			})
			if runtime.poisonPublication(publication.Revision, err) {
				// It panicked maxPublicationPanics times in a row: it is
				// acknowledged unpublished, so the revisions after it go out.
				slog.Warn("sync node skipped a committed projection whose publication kept panicking", "revision", publication.Revision)
			} else if err != nil {
				return err
			}
			if err := runtime.store.AcknowledgePublication(ctx, account, publication.Revision); err != nil {
				return err
			}
		}
	}
}

// maxPublicationPanics is how many times in a row one revision's
// publication may panic before it is skipped: the outbox is ordered, so a
// poison revision would otherwise hold back every later one for good.
const maxPublicationPanics = 3

// poisonPublication records the outcome err of publishing revision and
// reports whether it is a panic that reached maxPublicationPanics in a row.
// publishMu is held.
func (runtime *Runtime) poisonPublication(revision uint64, err error) bool {
	if !safego.IsPanic(err) {
		runtime.publicationPanics = 0
		return false
	}
	if runtime.publicationPanicRevision != revision {
		runtime.publicationPanicRevision, runtime.publicationPanics = revision, 0
	}
	runtime.publicationPanics++
	if runtime.publicationPanics < maxPublicationPanics {
		return false
	}
	runtime.publicationPanics = 0
	return true
}

func (runtime *Runtime) replayPendingPublications(ctx context.Context) error {
	if runtime == nil || runtime.publisher == nil {
		return nil
	}
	runtime.mu.Lock()
	account := runtime.account
	runtime.mu.Unlock()
	if account.IsZero() {
		return nil
	}
	if err := runtime.publishPending(ctx, account); err != nil {
		return err
	}
	return nil
}

func (runtime *Runtime) recoverDurableHeads(ctx context.Context) error {
	if runtime == nil {
		return errors.New("sync runtime is unavailable")
	}
	release, err := runtime.acquireRecoveryLane(ctx)
	if err != nil {
		return err
	}
	defer release()
	return runtime.recoverDurableHeadsOwned(ctx)
}

func (runtime *Runtime) recoverDurableHeadsOwned(ctx context.Context) error {
	if runtime == nil {
		return errors.New("sync runtime is unavailable")
	}
	if runtime.recovery != nil {
		// A panic leaves the pass outstanding: it is logged and retried on the
		// recovery's own interval, like any failed pass.
		if err := safego.Call(safego.Recovery, func() error { return runtime.recovery.Recover(ctx) }); err != nil {
			return err
		}
	}
	runtime.mu.Lock()
	runtime.recovered = true
	runtime.mu.Unlock()
	return nil
}

// EnsureDraftCleanup is the only mutation-facing draft cleanup entry point.
// The signed child finalizer has already bound logical-mailbox/authority
// evidence; this method receives its account-scoped immutable draft ID and a
// private cleanup expectation. Only a provider-generation rebind may accept a
// recovered Local composition; ordinary applied cleanup still requires an
// Appended or Deleted provider-final state. Only for a still-pending generic
// draft lifecycle state does it serialize the existing bounded supervisor
// recovery pass. It never constructs provider I/O itself.
func (runtime *Runtime) EnsureDraftCleanup(ctx context.Context, account identity.AccountID, draftID mail.DraftID, expectation mutation.DraftCleanupExpectation) error {
	if runtime == nil || ctx == nil || account.IsZero() || draftID.Validate() != nil || !expectation.Valid() {
		return mutation.ErrConflict
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.mu.Lock()
	runtimeAccount := runtime.account
	recovery := runtime.recovery
	runtime.mu.Unlock()
	if runtime.store == nil || runtimeAccount.IsZero() || runtimeAccount != account {
		return mutation.ErrConflict
	}
	release, err := runtime.acquireRecoveryLane(ctx)
	if err != nil {
		return err
	}
	defer release()

	draft, err := runtime.store.ReadDraft(ctx, account, draftID)
	if err != nil {
		return cleanupDraftReadError(ctx, err)
	}
	if draft.ID != draftID {
		return mutation.ErrConflict
	}
	if draftCleanupComplete(draft, expectation) {
		return nil
	}
	if !draftCleanupPending(draft) || recovery == nil {
		return mutation.ErrReconciliationRequired
	}
	// The target has already been released by a terminal signed child. Advance
	// only its generic draft lifecycle; a startup-wide recovery pass could race
	// an unrelated live provider-started signed child in another mailbox.
	recoveryErr := recovery.RecoverDraft(ctx, draftID)
	updated, readErr := runtime.store.ReadDraft(ctx, account, draftID)
	if readErr == nil && updated.ID != draftID {
		return mutation.ErrConflict
	}
	if readErr == nil && draftCleanupComplete(updated, expectation) {
		return nil
	}
	if recoveryErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(recoveryErr, mutation.ErrRecoveryBlocked) {
			return mutation.ErrReconciliationRequired
		}
		return recoveryErr
	}
	if readErr != nil {
		return cleanupDraftReadError(ctx, readErr)
	}
	return mutation.ErrReconciliationRequired
}

func (runtime *Runtime) acquireRecoveryLane(ctx context.Context) (func(), error) {
	if runtime == nil || ctx == nil {
		return nil, mutation.ErrProviderUnavailable
	}
	runtime.mu.Lock()
	if runtime.recoveryLane == nil {
		runtime.recoveryLane = make(chan struct{}, 1)
		runtime.recoveryLane <- struct{}{}
	}
	lane := runtime.recoveryLane
	runtime.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-lane:
		return func() { lane <- struct{}{} }, nil
	}
}

func draftCleanupComplete(draft mail.Draft, expectation mutation.DraftCleanupExpectation) bool {
	return draft.SyncState == mail.DraftAppended || draft.SyncState == mail.DraftDeleted || (expectation == mutation.DraftCleanupProviderEpochRebind && draft.SyncState == mail.DraftLocal)
}

func draftCleanupPending(draft mail.Draft) bool {
	switch draft.SyncState {
	case mail.DraftAppendPending, mail.DraftDeletePending, mail.DraftReconciling:
		return true
	default:
		return false
	}
}

func cleanupDraftReadError(ctx context.Context, err error) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrConflict) || errors.Is(err, mail.ErrRevisionMismatch) {
		return mutation.ErrConflict
	}
	return err
}

func (runtime *Runtime) configureRecovery() error {
	if runtime == nil || runtime.recovery != nil || runtime.recoveryFactory == nil {
		return nil
	}
	runtime.mu.Lock()
	account := runtime.account
	unconfigured := runtime.unconfigured
	runtime.mu.Unlock()
	if unconfigured || account.IsZero() {
		return nil
	}
	recovery, err := runtime.recoveryFactory.NewRecovery(account)
	if err != nil || recovery == nil {
		if err != nil {
			return err
		}
		return errors.New("sync runtime recovery is unavailable")
	}
	runtime.mu.Lock()
	if runtime.recovery == nil {
		runtime.recovery = recovery
	}
	runtime.mu.Unlock()
	return nil
}

func publicationDelta(publication mail.CommittedProjection) (Delta, error) {
	if err := publication.Validate(); err != nil || len(publication.Changes) == 0 {
		return Delta{}, errors.New("durable projection publication is invalid")
	}
	first := publication.Changes[0]
	mailbox := provider.MailboxRef{Logical: first.LogicalMailbox, Provider: first.Provider}
	if err := mailbox.Validate(); err != nil {
		return Delta{}, errors.New("durable projection publication mailbox is invalid")
	}
	for _, change := range publication.Changes[1:] {
		if change.LogicalMailbox != mailbox.Logical || change.Provider != mailbox.Provider {
			return Delta{}, errors.New("durable projection publication crosses mailbox boundary")
		}
	}
	return Delta{Account: publication.Account, Mailbox: mailbox, Cursor: publication.Cursor, Revision: publication.Revision, Publication: publication, Committed: true}, nil
}

// Run starts exactly one bounded worker loop per configured provider mailbox.
// It is intentionally the only long-lived entry point; individual page work
// remains private so callers cannot bypass durable checkpoint ordering.
// Main calls it only after the aggregate enrollment/restore gate has
// succeeded, so no worker can open a Task 3 secret or Task 4 provider session
// while restored data is still subject to anti-resurrection checks.
func (runtime *Runtime) Run(ctx context.Context) (result error) {
	// A panic on Run's own goroutine (bootstrap, a recovery pass) ends Run
	// with an error, which the caller handles like any runtime failure (a
	// restart of the runtime), instead of ending the process (OPS-2).
	defer safego.Catch(safego.Runtime, &result)
	if runtime == nil {
		return errors.New("sync runtime is unavailable")
	}
	if ctx == nil {
		return errors.New("sync runtime context is unavailable")
	}
	// Run owns a process lifetime, not one generation of worker goroutines. Set
	// this before checking the caller context so even an aborted first launch
	// cannot turn the same Runtime into a second process owner.
	runtime.mu.Lock()
	if runtime.runStarted {
		runtime.mu.Unlock()
		return ErrAlreadyRunning
	}
	runtime.runStarted = true
	runtime.mu.Unlock()
	// Every return settles at once, except a shutdown, which settles once its
	// workers and background goroutines have returned (settleAfter).
	settleLater := false
	defer func() {
		if !settleLater {
			close(runtime.settledChannel())
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	lockFailure := &processLockFailure{}
	var lease processLease
	stopWatchingLease := func() {}
	if runtime.processLock != nil {
		var err error
		lease, err = acquireProcessLease(runCtx, runtime.processLock, runtime.processLockWait)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("%w: %w", ErrProcessLockUnavailable, err)
		}
		defer lease.Release()
		// Runs before Release, while the lease still owns its connection. A
		// caller that stopped Run is not asking whether the lock survived, so
		// only a loss already recorded is reported then.
		defer func() {
			result = confirmProcessLeaseOnFailure(lease, lockFailure, result, ctx.Err() == nil, runtime.processLeaseCheckBound())
		}()
		stopWatchingLease = watchProcessLease(runtime, lease, lockFailure, cancelRun)
		defer stopWatchingLease()
	}
	if runtime.bootstrap != nil {
		result, err := runtime.bootstrapRetryingTransient(runCtx)
		if err != nil {
			if lost := lockFailure.Err(); lost != nil {
				return lost
			}
			return err
		}
		desired, err := result.validatedWorkers()
		if err != nil {
			closeRuntimeWorkerOwners(result.Workers)
			return err
		}
		runtime.mu.Lock()
		if !result.Unconfigured && !runtime.account.IsZero() && runtime.account != result.Account {
			runtime.mu.Unlock()
			closeRuntimeWorkerOwners(result.Workers)
			return errors.New("sync bootstrap account changed during runtime construction")
		}
		runtime.workers = make(map[workerKey]*managedWorker, len(desired))
		for key, worker := range desired {
			runtime.workers[key] = newManagedWorker(worker)
		}
		runtime.account = result.Account
		runtime.unconfigured = result.Unconfigured
		runtime.sessionConfigs = copyRuntimeSessionConfigs(result.SessionConfigs)
		runtime.configCurrent = !result.Unconfigured
		runtime.mu.Unlock()
	}
	// From this point bootstrap may already have acquired provider SessionOwners
	// but the lifecycle is not live yet. Every early return below must retire
	// them before the deferred process-lock release runs.
	preLiveOwners := true
	defer func() {
		if preLiveOwners {
			runtime.closePreLiveOwners()
		}
	}()
	runtime.mu.Lock()
	if runtime.bootstrap == nil && !runtime.unconfigured {
		runtime.configCurrent = true
	}
	afterBootstrap := runtime.afterBootstrap
	account := runtime.account
	unconfigured := runtime.unconfigured
	runtime.mu.Unlock()
	if afterBootstrap != nil && !unconfigured {
		if account.IsZero() {
			return errors.New("sync bootstrap account is unavailable for runtime dependency")
		}
		if err := afterBootstrap(runCtx, account); err != nil {
			if lost := lockFailure.Err(); lost != nil {
				return lost
			}
			return fmt.Errorf("initialize runtime dependency: %w", err)
		}
	}
	if err := runtime.configureRecovery(); err != nil {
		return fmt.Errorf("construct durable recovery supervisor: %w", err)
	}
	replayPending := false
	if err := runtime.replayPendingPublications(runCtx); err != nil {
		if lost := lockFailure.Err(); lost != nil {
			return lost
		}
		if ctx.Err() != nil {
			// The caller stopped the runtime while startup was replaying
			// publications. Replay is resumable (the outbox is durable), so this
			// is a clean stop, not a failure.
			return nil
		}
		// Central or the notification relay may be unreachable at boot. The
		// outbox is durable and the publication worker retries the oldest
		// pending revision with backoff, so startup continues instead of
		// failing the Node.
		slog.Warn("sync node could not replay committed publications at startup; retrying in the background", "error", err)
		replayPending = true
	}

	// Publish a live lifecycle before recovery so an exact authenticated
	// mutation can clear a durable barrier without releasing the process lock
	// or session owners. running remains false during the first recovery
	// pass, so neither workers nor readiness begin before it has had its
	// chance; startWorkers publishes them whatever that pass leaves behind.
	releaseLive, err := runtime.acquireLifecycle(runCtx, false)
	if err != nil {
		if lost := lockFailure.Err(); lost != nil {
			return lost
		}
		return err
	}
	runtime.mu.Lock()
	if lost := lockFailure.Err(); lost != nil {
		runtime.mu.Unlock()
		releaseLive()
		return lost
	}
	runtime.lifecycleLive = true
	runtime.running = false
	runtime.stopping = false
	runtime.runCtx, runtime.runCancel = runCtx, cancelRun
	runtime.clientAPIReady = false
	runtime.mutationReady = false
	runtime.recoveryBlocked = false
	runtime.mu.Unlock()
	releaseLive()
	preLiveOwners = false

	// The first durable recovery pass runs before any worker I/O, so a head
	// that resolves at once does so before sync starts. A pass that leaves a
	// head unresolved (awaiting provider evidence, or held for its own
	// failure) no longer holds the whole Node: workers start, reads are
	// admitted, and the pass is retried in the background. Only the mailbox
	// queues behind an unresolved head wait, as the journal is FIFO per
	// mailbox.
	var recoveryErr error
	recoveryErr = runtime.recoverDurableHeads(runCtx)
	if lost := lockFailure.Err(); lost != nil {
		runtime.fail(lost)
		goto shutdown
	}
	if runCtx.Err() != nil {
		goto shutdown
	}
	if recoveryErr != nil {
		runtime.logOutstandingRecovery(recoveryErr)
	}
	if !runtime.startWorkers(runCtx, lockFailure, recoveryErr != nil) {
		goto shutdown
	}
	if runtime.publisher != nil {
		runtime.mu.Lock()
		runtime.publicationsLive = true
		runtime.mu.Unlock()
		// Commits before this point left their wake in the channel.
		runtime.startPublications(replayPending || len(runtime.publicationWake) > 0, replayPending)
	}
	if recoveryErr != nil {
		runtime.retryOutstandingRecovery(runCtx, lockFailure)
	}

shutdown:
	<-runCtx.Done()
	// No publication worker starts once this is unset, so none can join
	// runtime.background after the waits for it below begin.
	runtime.mu.Lock()
	runtime.publicationsLive = false
	runtime.mu.Unlock()
	shutdownBound := defaultShutdownBound
	if runtime.hooks.shutdownBound > 0 {
		shutdownBound = runtime.hooks.shutdownBound
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownBound)
	defer shutdownCancel()
	settleLater = true
	releaseStop, err := runtime.acquireLifecycle(shutdownCtx, true)
	if err != nil {
		// The workers end on the cancelled run context, unretired.
		runtime.mu.Lock()
		running := make([]*managedWorker, 0, len(runtime.workers))
		for _, worker := range runtime.workers {
			running = append(running, worker)
		}
		runtime.mu.Unlock()
		runtime.settleAfter(running)
		return ErrShutdownTimedOut
	}

	runtime.mu.Lock()
	runtime.stopping = true
	retired := make([]*managedWorker, 0, len(runtime.workers))
	for _, worker := range runtime.workers {
		retired = append(retired, worker)
	}
	runtime.workers = make(map[workerKey]*managedWorker)
	runtime.mu.Unlock()
	runtime.settleAfter(retired)
	for _, worker := range retired {
		worker.retire()
	}
	shutdownError := waitForWorkers(shutdownCtx, retired)
	if closeErr := closeRetiredOwnersBounded(shutdownCtx, retired, nil); closeErr != nil && shutdownError == nil {
		shutdownError = closeErr
	}

	if shutdownError == nil {
		background := make(chan struct{})
		go func() {
			runtime.background.Wait()
			close(background)
		}()
		select {
		case <-background:
		case <-shutdownCtx.Done():
			shutdownError = ErrShutdownTimedOut
		}
	}

	runtime.mu.Lock()
	fatal := runtime.fatal
	runtime.running = false
	runtime.recoveryOutstanding = false
	runtime.recoveryHoldsAdmission = false
	runtime.lifecycleLive = false
	runtime.stopping = false
	runtime.runCtx = nil
	runtime.runCancel = nil
	runtime.clientAPIReady = false
	runtime.mutationReady = false
	runtime.recoveryBlocked = false
	runtime.configCurrent = false
	runtime.mu.Unlock()
	releaseStop()
	if shutdownError != nil {
		return ErrShutdownTimedOut
	}
	if fatal != nil {
		return fatal
	}
	return nil
}

// Settled is closed once nothing the runtime's Run started still runs: every
// worker and background goroutine has returned. A shutdown that timed out
// (ErrShutdownTimedOut) returns from Run while some of them still run, and
// Settled closes only once they end, however late. Before Run has returned it
// is open; a runtime whose Run never started never settles.
func (runtime *Runtime) Settled() <-chan struct{} {
	if runtime == nil {
		return closedRuntimeSignal()
	}
	return runtime.settledChannel()
}

func (runtime *Runtime) settledChannel() chan struct{} {
	runtime.settledOnce.Do(func() { runtime.settled = make(chan struct{}) })
	return runtime.settled
}

func closedRuntimeSignal() <-chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

// settleAfter closes Settled once every one of workers and every background
// goroutine has returned.
func (runtime *Runtime) settleAfter(workers []*managedWorker) {
	settled := runtime.settledChannel()
	go func() {
		for _, worker := range workers {
			if done := worker.doneChannel(); done != nil {
				<-done
			}
		}
		runtime.background.Wait()
		close(settled)
	}()
}

// startWorkers publishes the running state and starts every worker. With
// recoveryOutstanding set, a recovery pass left a head unresolved: mutation
// admission stays open for the exact authenticated retry that can clear it,
// and retryOutstandingRecovery owns the next pass. It reports false when the
// runtime failed instead.
func (runtime *Runtime) startWorkers(runCtx context.Context, lockFailure *processLockFailure, recoveryOutstanding bool) bool {
	releaseStart, err := runtime.acquireLifecycle(runCtx, false)
	if err != nil {
		runtime.fail(err)
		return false
	}
	defer releaseStart()
	runtime.mu.Lock()
	if lost := lockFailure.Err(); lost != nil {
		runtime.mu.Unlock()
		runtime.fail(lost)
		return false
	}
	runtime.running = true
	runtime.clientAPIReady = !runtime.unconfigured
	// A Reconfigure replacing provider session owners closed admission and
	// reopens it once the new owners are published.
	runtime.mutationReady = !runtime.unconfigured && runtime.configCurrent
	runtime.recoveryBlocked = recoveryOutstanding
	runtime.recoveryOutstanding = recoveryOutstanding
	runtime.recoveryHoldsAdmission = false
	workers := make([]struct {
		key    workerKey
		worker *managedWorker
	}, 0, len(runtime.workers))
	for key, worker := range runtime.workers {
		workers = append(workers, struct {
			key    workerKey
			worker *managedWorker
		}{key: key, worker: worker})
	}
	runtime.mu.Unlock()
	// A loss can race between the pre-start check and publication of runCtx.
	// Once runCtx exists, fail() makes both Run and Ready fail closed.
	if lost := lockFailure.Err(); lost != nil {
		runtime.fail(lost)
	}
	for _, worker := range workers {
		runtime.startWorker(runCtx, worker.key, worker.worker)
	}
	return true
}

// retryOutstandingRecovery re-runs durable recovery while workers run, on a
// timer and on an exact mutation wake, until a pass resolves every head or
// the runtime stops. Each retry first closes mutation admission and waits for
// mutations admitted before it, so recovery never runs beside one; it reopens
// admission when the pass ends. No recovery failure stops the runtime: a head
// that cannot be resolved stays a barrier for its own mailbox only.
func (runtime *Runtime) retryOutstandingRecovery(runCtx context.Context, lockFailure *processLockFailure) {
	for {
		runtime.mu.Lock()
		if !runtime.lifecycleLive || runtime.fatal != nil || runtime.runCtx == nil || runtime.runCtx.Err() != nil {
			runtime.mu.Unlock()
			return
		}
		wake := runtime.recoveryWake
		runtime.mu.Unlock()
		retry := runtime.hooks.newTimer(runtime.hooks.recoveryRetry)
		select {
		case <-runCtx.Done():
			retry.Stop()
			return
		case <-wake:
			retry.Stop()
		case <-retry.C():
			// Close admission exactly as WakeRecovery does before the retry owns
			// the recovery lane. If a wake was accepted concurrently it already
			// closed admission; drain its signal so it is not replayed later.
			runtime.mu.Lock()
			if runtime.recoveryBlocked {
				runtime.recoveryBlocked = false
				runtime.mutationReady = false
				runtime.recoveryHoldsAdmission = true
				runtime.mu.Unlock()
			} else {
				runtime.mu.Unlock()
				select {
				case <-wake:
				default:
				}
			}
		}
		// Admission is closed now, but a mutation admitted before that may
		// still be inside its provider call. Recovery must not run beside it.
		if err := runtime.waitForInFlightMutations(runCtx); err != nil {
			return
		}
		err := runtime.recoverDurableHeads(runCtx)
		if lost := lockFailure.Err(); lost != nil {
			runtime.fail(lost)
			return
		}
		if runCtx.Err() != nil {
			return
		}
		runtime.mu.Lock()
		runtime.recoveryHoldsAdmission = false
		// A Reconfigure replacing provider session owners closed admission
		// and reopens it once the new owners are published; this pass must
		// not reopen it against owners being retired.
		runtime.mutationReady = !runtime.unconfigured && runtime.configCurrent
		if err == nil {
			runtime.recoveryOutstanding = false
			runtime.recoveryBlocked = false
			runtime.recoveryLogged = ""
			runtime.mu.Unlock()
			slog.Info("sync node durable recovery completed")
			return
		}
		runtime.recoveryBlocked = true
		runtime.mu.Unlock()
		runtime.logOutstandingRecovery(err)
	}
}

// logOutstandingRecovery logs a recovery pass that left a head unresolved,
// once per distinct cause.
func (runtime *Runtime) logOutstandingRecovery(err error) {
	cause := err.Error()
	runtime.mu.Lock()
	changed := runtime.recoveryLogged != cause
	runtime.recoveryLogged = cause
	runtime.mu.Unlock()
	if !changed {
		return
	}
	if errors.Is(err, mutation.ErrRecoveryBlocked) {
		slog.Warn("sync node durable recovery is waiting on a mailbox's interrupted change; sync and reads run, that mailbox's changes wait, and recovery retries", "error", err)
		return
	}
	slog.Warn("sync node durable recovery pass failed; sync and reads run and recovery retries", "error", err)
}

// bootstrapTransientBudget bounds how long bootstrap retries a transient
// database failure (a PostgreSQL restart) before it fails startup.
const bootstrapTransientBudget = 2 * time.Minute

// bootstrapRetryingTransient runs bootstrap, retrying a transient database
// failure with backoff for up to bootstrapTransientBudget.
func (runtime *Runtime) bootstrapRetryingTransient(ctx context.Context) (runtimeBootstrapResult, error) {
	deadline := runtime.hooks.now().Add(bootstrapTransientBudget)
	for attempt := uint32(1); ; attempt++ {
		result, err := runtime.bootstrap(ctx)
		if err == nil || ctx.Err() != nil || !postgres.IsTransientError(err) || runtime.hooks.now().After(deadline) {
			return result, err
		}
		closeRuntimeWorkerOwners(result.Workers)
		slog.Warn("sync node runtime bootstrap hit a transient database failure; retrying", "attempt", attempt)
		if err := runtime.hooks.sleep(ctx, runtime.backoff(attempt, 0)); err != nil {
			return runtimeBootstrapResult{}, err
		}
	}
}

func (runtime *Runtime) processLeaseCheckBound() time.Duration {
	if runtime.hooks.processLeaseCheckBound > 0 {
		return runtime.hooks.processLeaseCheckBound
	}
	return defaultProcessLeaseCheckBound
}

// confirmProcessLeaseOnFailure reports a process-lock loss behind a failure
// Run is about to return. A PostgreSQL restart ends the lock session and fails
// a worker's database call at about the same time; the worker usually fails
// the Runtime first, and the lease's own report (up to one check interval
// later) is then ignored. Without this, Run would return only the database
// error, which asks for no restart, and the Node would stay not ready.
//
// A loss the watcher already recorded is used as is; this also keeps it
// visible when shutdown after it timed out (ErrShutdownTimedOut). Otherwise,
// when check is set, the lease is checked once, on a fresh context bounded by
// bound so a canceled run context cannot stop it; a check that fails or cannot
// finish is a loss. A loss is joined with the original failure; a held lock
// leaves it unchanged.
func confirmProcessLeaseOnFailure(lease processLease, lockFailure *processLockFailure, failure error, check bool, bound time.Duration) error {
	if failure == nil || lease == nil || errors.Is(failure, ErrProcessLockLost) {
		return failure
	}
	lost := lockFailure.Err()
	if lost == nil {
		if !check {
			return failure
		}
		checkCtx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		checkErr := lease.Check(checkCtx)
		if checkErr == nil {
			return failure
		}
		lost = fmt.Errorf("%w: %w", ErrProcessLockLost, checkErr)
	}
	return errors.Join(lost, failure)
}

// watchProcessLease turns connection-scoped lock loss into a runtime fatality.
// It is started before the secret/session bootstrap so a dropped lock cancels
// that work too; once runCtx is published, fail also makes Ready false
// immediately rather than waiting for a worker to notice its canceled context.
func watchProcessLease(runtime *Runtime, lease processLease, failure *processLockFailure, cancel context.CancelFunc) func() {
	if lease == nil || lease.Lost() == nil || cancel == nil {
		return func() {}
	}
	onLoss := func(err error) {
		err = fmt.Errorf("%w: %w", ErrProcessLockLost, err)
		failure.Record(err)
		// Preserve the fatal before canceling: fail deliberately ignores a
		// context that is already stopping to avoid overwriting shutdown.
		runtime.fail(err)
		cancel()
	}
	if notifier, ok := lease.(LossNotifier); ok {
		stop := notifier.AfterLost(func(err error) {
			if err != nil {
				onLoss(err)
			}
		})
		return func() { stop() }
	}
	done := make(chan struct{})
	var once stdsync.Once
	go func(lost <-chan error) {
		select {
		case err, open := <-lost:
			if !open || err == nil {
				return
			}
			onLoss(err)
		case <-done:
		}
	}(lease.Lost())
	return func() { once.Do(func() { close(done) }) }
}

// Ready exposes only one coherence answer: every provider mailbox has a
// complete baseline and none is durably blocked. It deliberately does not
// leak a worker collection, connection, cursor, or retry counter to
// main/HTTP. A cached complete baseline remains ready during a retry
// schedule, while an incomplete or durably blocked worker fails closed. It is
// not the Node's readiness (see ServingReady): one blocked mailbox must not
// take the Node out of service.
func (runtime *Runtime) Ready(ctx context.Context) error {
	if runtime == nil || ctx == nil {
		return errors.New("sync runtime is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.mu.Lock()
	if !runtime.running {
		runtime.mu.Unlock()
		return errors.New("sync runtime is not running")
	}
	if runtime.unconfigured {
		runtime.mu.Unlock()
		return ErrRuntimeUnconfigured
	}
	if !runtime.configCurrent {
		runtime.mu.Unlock()
		return errors.New("sync runtime session configuration is unavailable")
	}
	if runtime.fatal != nil {
		err := runtime.fatal
		runtime.mu.Unlock()
		return fmt.Errorf("sync runtime worker is unavailable: %w", err)
	}
	workers := make([]*managedWorker, 0, len(runtime.workers))
	for _, managed := range runtime.workers {
		workers = append(workers, managed)
	}
	runtime.mu.Unlock()
	for index, managed := range workers {
		worker := managed.worker
		if managed.isRetired() {
			continue
		}
		state, err := runtime.store.Load(ctx, worker.Account, worker.Mailbox.Logical, worker.Mailbox.Provider.ID)
		if errors.Is(err, mail.ErrNotFound) && runtime.workerRemoved(managed) {
			continue
		}
		if err != nil {
			logRuntimeWorkerReadinessDiagnostic(index, managed, state, "durable-load-error")
			return fmt.Errorf("load sync readiness checkpoint: %w", err)
		}
		if state.BlockedErrorTag != "" {
			logRuntimeWorkerReadinessDiagnostic(index, managed, state, "durable-blocked")
			return errors.New("sync runtime worker is not coherent")
		}
		if !state.BaselineComplete {
			logRuntimeWorkerReadinessDiagnostic(index, managed, state, "baseline-incomplete")
			return errors.New("sync runtime worker is not coherent")
		}
	}
	return nil
}

// RuntimeHealth is a lock-free snapshot of the runtime lifecycle for
// liveness and operator diagnostics. It carries no mailbox or account names.
type RuntimeHealth struct {
	// Started means Run was called in this process.
	Started bool
	// Running means Run reached its running state: workers were started and
	// the lifecycle is live. A slow first sync is still Running.
	Running bool
	// Unconfigured means the runtime has no provider mailbox yet.
	Unconfigured bool
	// RecoveryBlocked means a durable mutation head is awaiting provider
	// observation; only its mailbox's mutations wait.
	RecoveryBlocked bool
	// Fatal is the error that stopped Run, if any.
	Fatal error
}

// Health reports the runtime lifecycle without touching storage.
func (runtime *Runtime) Health() RuntimeHealth {
	if runtime == nil {
		return RuntimeHealth{}
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return RuntimeHealth{
		Started:         runtime.runStarted,
		Running:         runtime.running && runtime.lifecycleLive && !runtime.stopping && runtime.fatal == nil,
		Unconfigured:    runtime.unconfigured,
		RecoveryBlocked: runtime.recoveryOutstanding,
		Fatal:           runtime.fatal,
	}
}

// ClientAPIReady admits normal authenticated client reads, search, provider
// setup, assignments, and status only after durable recovery has completed and
// the runtime lifecycle remains live. Unlike Ready, it deliberately does not
// require every provider worker to have a current complete baseline: cached
// projections remain safe during a transient provider degradation.
func (runtime *Runtime) ClientAPIReady(ctx context.Context) error {
	return runtime.clientAdmission(ctx, false)
}

// ServingReady is the Node's readiness: the runtime is running and admits
// client API requests. Unlike Ready it does not look at individual
// mailboxes: a blocked, retrying or still-baselining mailbox degrades only
// its own account (reported per account and in the admin readiness detail),
// never the Node.
func (runtime *Runtime) ServingReady(ctx context.Context) error {
	if runtime == nil || ctx == nil {
		return errors.New("sync runtime is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.mu.Lock()
	running, unconfigured := runtime.running, runtime.unconfigured
	runtime.mu.Unlock()
	if !running {
		return errors.New("sync runtime is not running")
	}
	if unconfigured {
		return ErrRuntimeUnconfigured
	}
	return runtime.clientAdmission(ctx, false)
}

// RequestProviderSync wakes every currently-owned provider worker and waits
// for each requested generation to complete. Worker admission, checkpoint
// ordering, provider credentials, publication, and notification outbox
// delivery remain runtime-owned; callers receive an error when the bounded
// completion fence cannot be reached.
func (runtime *Runtime) RequestProviderSync(ctx context.Context, account identity.AccountID) error {
	if runtime == nil || account.IsZero() {
		return errors.New("sync runtime is unavailable")
	}
	if err := runtime.ClientAPIReady(ctx); err != nil {
		return err
	}
	runtime.mu.Lock()
	if runtime.account != account {
		runtime.mu.Unlock()
		return errors.New("sync runtime account mismatch")
	}
	workers := make([]*managedWorker, 0, len(runtime.workers))
	for _, worker := range runtime.workers {
		workers = append(workers, worker)
	}
	runtime.mu.Unlock()
	return fenceWorkers(ctx, workers)
}

// RequestMailboxSync is RequestProviderSync for one logical mailbox: its views of the named provider
// folders, or all of its views when folders is empty or names none that is synced. A snooze's return
// asks what its Snoozed folder holds and a bulk move asks for its own mailbox's folders; fencing every
// folder of every mailbox of the account for that made each wait on views it had no question for, and
// ended their IDLEs (NS-P2).
func (runtime *Runtime) RequestMailboxSync(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, folders []string) error {
	if runtime == nil || account.IsZero() {
		return errors.New("sync runtime is unavailable")
	}
	if err := runtime.ClientAPIReady(ctx); err != nil {
		return err
	}
	runtime.mu.Lock()
	if runtime.account != account {
		runtime.mu.Unlock()
		return errors.New("sync runtime account mismatch")
	}
	workers := mailboxViews(runtime.workers, logical, folders)
	runtime.mu.Unlock()
	return fenceWorkers(ctx, workers)
}

// mailboxViews are logical's views of the named provider folders, or all of logical's views when folders is
// empty or names none of them: a fence that asked for a folder the Node does not sync still waits on the
// mailbox, never on nothing.
func mailboxViews[View any](views map[workerKey]View, logical identity.LogicalMailboxID, folders []string) []View {
	var named, all []View
	for key, view := range views {
		if key.logical != logical {
			continue
		}
		all = append(all, view)
		if slices.Contains(folders, key.mailbox) {
			named = append(named, view)
		}
	}
	if len(named) == 0 {
		return all
	}
	return named
}

// fenceWorkers wakes each worker and waits for the sync generation it was asked for.
func fenceWorkers(ctx context.Context, workers []*managedWorker) error {
	for _, worker := range workers {
		worker.enqueue(true)
	}
	for _, worker := range workers {
		worker.mu.Lock()
		generation := worker.requestedSync
		worker.mu.Unlock()
		if err := worker.waitSync(ctx, generation); err != nil {
			return err
		}
	}
	return nil
}

// RequestMailboxReconcile asks the account's view of mailbox (its logical mailbox
// and provider folder, any epoch) for a reconcile page now, and returns at once;
// it reports whether such a view is running. It is for the Node's own provider
// changes, such as a rule moving mail out of INBOX: a generic IMAP server reports
// what left a folder only to a reconcile (an incremental page after IDLE reads new
// UIDs and flags), and the periodic one comes only after a quiet poll deadline and
// a turn behind a sibling's IDLE. The page ends that IDLE, as a mutation does.
// Requests made before the page runs share it; the result goes through the usual
// provider-delta commit and publication.
func (runtime *Runtime) RequestMailboxReconcile(account identity.AccountID, mailbox provider.MailboxRef) bool {
	if runtime == nil || account.IsZero() || mailbox.Provider.ID == "" {
		return false
	}
	runtime.mu.Lock()
	if runtime.account != account {
		runtime.mu.Unlock()
		return false
	}
	var matched []*managedWorker
	for key, worker := range runtime.workers {
		if key.account == account && key.logical == mailbox.Logical && key.mailbox == mailbox.Provider.ID {
			matched = append(matched, worker)
		}
	}
	runtime.mu.Unlock()
	for _, worker := range matched {
		worker.mu.Lock()
		worker.syncNow = true
		worker.mu.Unlock()
		worker.enqueue(true)
		// A page of this view already queued behind a sibling's IDLE (it took
		// its flags before this request) goes now; the reconcile follows it.
		worker.worker.Owner.PreemptWaitForQueued()
	}
	return len(matched) != 0
}

// MutationReady is the narrow admission used by the exact authenticated
// mutation route. When durable recovery is blocked, it opens only after the
// supervisor has released recoveryLane, and closes again while a wake- or
// timer-triggered retry waits for in-flight mutations and owns that lane. It
// is an early check; BeginMutation is the counted admission. After a successful recovery it remains available for
// normal operation alongside ClientAPIReady.
func (runtime *Runtime) MutationReady(ctx context.Context) error {
	return runtime.clientAdmission(ctx, true)
}

// BeginMutation is the authoritative mutation admission: it applies the same
// gate as MutationReady and, atomically with it, counts the mutation as in
// flight until the returned release runs (release is idempotent). A
// blocked-recovery retry closes admission and then waits for that count to
// reach zero, so recovery never runs beside a mutation admitted before it.
func (runtime *Runtime) BeginMutation(ctx context.Context) (func(), error) {
	if runtime == nil || ctx == nil {
		return nil, errors.New("sync runtime is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if err := runtime.clientAdmissionLocked(true); err != nil {
		return nil, err
	}
	if runtime.mutationsInFlight == 0 {
		runtime.mutationsDrained = make(chan struct{})
	}
	runtime.mutationsInFlight++
	var once stdsync.Once
	return func() {
		once.Do(func() {
			runtime.mu.Lock()
			defer runtime.mu.Unlock()
			runtime.mutationsInFlight--
			if runtime.mutationsInFlight == 0 && runtime.mutationsDrained != nil {
				close(runtime.mutationsDrained)
				runtime.mutationsDrained = nil
			}
		})
	}, nil
}

// waitForInFlightMutations waits, after admission has been closed, until
// every mutation admitted by BeginMutation has returned, the context ends, or
// inFlightMutationDrainBound elapses. Only an ended context is an error.
func (runtime *Runtime) waitForInFlightMutations(ctx context.Context) error {
	var bound runtimeTimer
	for {
		runtime.mu.Lock()
		drained := runtime.mutationsDrained
		runtime.mu.Unlock()
		if drained == nil {
			return nil
		}
		if bound == nil {
			bound = runtime.hooks.newTimer(runtime.hooks.mutationDrainBound)
			defer bound.Stop()
		}
		select {
		case <-drained:
		case <-ctx.Done():
			return ctx.Err()
		case <-bound.C():
			return nil
		}
	}
}

func (runtime *Runtime) clientAdmission(ctx context.Context, mutation bool) error {
	if runtime == nil || ctx == nil {
		return errors.New("sync runtime is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return runtime.clientAdmissionLocked(mutation)
}

func (runtime *Runtime) clientAdmissionLocked(mutation bool) error {
	state := runtimeAdmissionState{mutation: mutation, lifecycleLive: runtime.lifecycleLive, stopping: runtime.stopping, unconfigured: runtime.unconfigured, clientAPIReady: runtime.clientAPIReady, mutationReady: runtime.mutationReady, recoveryBlocked: runtime.recoveryBlocked, fatal: runtime.fatal != nil}
	if runtime.runCtx == nil {
		state.runContext = "nil"
	} else if runtime.runCtx.Err() != nil {
		state.runContext = "done"
	} else {
		state.runContext = "active"
	}
	if !runtime.lifecycleLive || runtime.stopping || runtime.unconfigured || runtime.runCtx == nil || runtime.runCtx.Err() != nil {
		logRuntimeAdmissionDiagnostic(state, "lifecycle")
		return errors.New("sync runtime client API is unavailable")
	}
	if runtime.fatal != nil {
		logRuntimeAdmissionDiagnostic(state, "fatal")
		return fmt.Errorf("sync runtime client API is unavailable: %w", runtime.fatal)
	}
	if mutation {
		if runtime.mutationReady {
			return nil
		}
	} else if runtime.clientAPIReady {
		return nil
	}
	logRuntimeAdmissionDiagnostic(state, "admission")
	return errors.New("sync runtime client API is unavailable")
}

type runtimeAdmissionState struct {
	mutation, lifecycleLive, stopping, unconfigured       bool
	runContext                                            string
	fatal, clientAPIReady, mutationReady, recoveryBlocked bool
}

func logRuntimeAdmissionDiagnostic(state runtimeAdmissionState, reason string) {
	if os.Getenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS") != "enabled" {
		return
	}
	node := os.Getenv("PLAINPOST_TAILSCALE_HOSTNAME")
	if node == "" {
		node = "unknown"
	}
	key := fmt.Sprintf("%s/%t/%t/%t/%t/%s/%t/%t/%t/%t/%s", node, state.mutation, state.lifecycleLive, state.stopping, state.unconfigured, state.runContext, state.fatal, state.clientAPIReady, state.mutationReady, state.recoveryBlocked, reason)
	if _, loaded := runtimeAdmissionDiagnosticStates.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	slog.Info("[DEBUG-sync-node-runtime] client admission", "stage", "runtime-client-admission", "pid", os.Getpid(), "reason", reason, "mutation", state.mutation, "lifecycle_live", state.lifecycleLive, "stopping", state.stopping, "unconfigured", state.unconfigured, "run_ctx", state.runContext, "fatal", state.fatal, "client_api_ready", state.clientAPIReady, "mutation_ready", state.mutationReady, "recovery_blocked", state.recoveryBlocked)
}

func logRuntimeWorkerReadinessDiagnostic(index int, managed *managedWorker, state mail.MailboxCheckpoint, reason string) {
	if os.Getenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS") != "enabled" || managed == nil {
		return
	}
	managed.mu.Lock()
	inMemoryRunning := managed.runCancel != nil
	inMemoryRetired := managed.retired
	inMemoryDirty := managed.dirty
	managed.mu.Unlock()
	node := os.Getenv("PLAINPOST_TAILSCALE_HOSTNAME")
	if node == "" {
		node = "unknown"
	}
	key := fmt.Sprintf("%s/%d/%s", node, index, reason)
	snapshot := runtimeReadinessDiagnosticSnapshot{
		baselineComplete: state.BaselineComplete,
		blocked:          state.BlockedErrorTag != "",
		cursorPresent:    state.Cursor != "",
		inMemoryRunning:  inMemoryRunning,
		inMemoryRetired:  inMemoryRetired,
		inMemoryDirty:    inMemoryDirty,
		failureCount:     state.FailureCount,
	}
	if previous, loaded := runtimeReadinessDiagnosticStates.Load(key); loaded && previous == snapshot {
		return
	}
	runtimeReadinessDiagnosticStates.Store(key, snapshot)
	slog.Info("[DEBUG-sync-node-runtime] worker readiness", "stage", "runtime-readiness-worker", "pid", os.Getpid(), "worker", index, "reason", reason, "durable_baseline_complete", state.BaselineComplete, "durable_blocked", state.BlockedErrorTag != "", "durable_cursor_present", state.Cursor != "", "durable_failure_count", state.FailureCount, "in_memory_owner", managed.worker.Owner != nil, "in_memory_running", inMemoryRunning, "in_memory_retired", inMemoryRetired, "in_memory_dirty", inMemoryDirty)
}

// logRuntimeProviderFailureDiagnostic retains only the bounded recovery facts
// needed to distinguish a provider outage from its worker boundary. It never
// records the wrapped error, mailbox identity, account identity, or provider
// values; the acceptance shell keeps only this fixed-field record after the
// Compose log capture.
func logRuntimeProviderFailureDiagnostic(workerStage string, providerErr *provider.ProviderError, failureCount uint32) {
	if os.Getenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS") != "enabled" || providerErr == nil {
		return
	}
	if workerStage != "synchronize" && workerStage != "wait-for-change" {
		return
	}
	slog.Info("[DEBUG-sync-node-runtime] provider failure", "stage", "runtime-provider-failure", "worker_stage", workerStage, "mailbox_stage", "provider-recovery", "provider_tag", providerErr.Tag, "retry_disposition", providerErr.Retry, "failure_count", failureCount)
}

// WakeRecovery coalesces one completed authenticated mutation attempt into a
// retry of a blocked durable-recovery pass. It is intentionally a signal only:
// callers cannot run recovery themselves, bypass its lane, or start another
// runtime generation.
func (runtime *Runtime) WakeRecovery() {
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	if !runtime.lifecycleLive || !runtime.recoveryBlocked || !runtime.mutationReady || runtime.stopping || runtime.fatal != nil || runtime.runCtx == nil || runtime.runCtx.Err() != nil {
		runtime.mu.Unlock()
		return
	}
	wake := runtime.recoveryWake
	if wake == nil {
		runtime.mu.Unlock()
		return
	}
	// Consume this blocked generation before publishing the wake. A second
	// completed mutation cannot enqueue a retry across Run receiving the first
	// signal, and no mutation can enter while the next recovery owns its lane.
	runtime.recoveryBlocked = false
	runtime.mutationReady = false
	runtime.recoveryHoldsAdmission = true
	runtime.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (runtime *Runtime) runWorker(ctx context.Context, key workerKey, worker *managedWorker) {
	defer worker.abandonSyncHandoff()
	// The lane's connection closes before the worker reports done, so a
	// retired worker's owner never closes under it.
	if stop := runtime.startInboxLane(ctx, worker); stop != nil {
		defer stop()
	}
	worker.enqueue(false)
	for {
		select {
		case <-ctx.Done():
			return
		case <-worker.triggers:
		}
		reconcile := worker.takeTrigger()
		outcome, err := runtime.syncOne(ctx, key, reconcile, worker.takeSyncHandoff(), false)
		if err != nil {
			// A page that did not land is not followed at once.
			worker.worker.Owner.EndSync(worker.worker.Mailbox)
			// ReconcileWorkers deliberately cancels a retired worker before it
			// joins it. That local cancellation must not be promoted into a
			// process-fatal provider failure while its replacement starts. It
			// unpublishes the worker first, so a page started in between finds
			// no entry: that is the same retirement, not yet marked.
			if ctx.Err() != nil || worker.isRetired() || errors.Is(err, errWorkerUnpublished) {
				return
			}
			if (errors.Is(err, context.Canceled) || errors.Is(err, provider.ErrInvalid)) && runtime.workerErrorShowsCheckpointMovement(ctx, worker, err) {
				// Owner reconfiguration can revoke a pending wait handoff
				// before its follow-up command enters the lane. Reload the
				// durable checkpoint instead of backoff-retrying that stale
				// token. Unchanged checkpoints remain fatal/retryable provider
				// errors; they must not be spun indefinitely here.
				worker.enqueue(true)
				continue
			}
			switch runtime.retryWorker(ctx, worker, err, "synchronize") {
			case workerRetried:
			case workerParked:
				runtime.parkBlockedWorker(worker, reconcile)
			case workerVanished:
				worker.markSyncCompleted(reconcile)
				return
			default:
				runtime.fail(err)
				return
			}
			continue
		}
		if ctx.Err() != nil {
			return
		}
		worker.mu.Lock()
		resumed := worker.parked
		worker.parked = false
		worker.keyOutages = 0
		delete(worker.panicStreaks, "synchronize")
		worker.mu.Unlock()
		if resumed {
			slog.Info("sync worker block was cleared; its mailbox syncs again")
		}
		if !outcome.hasMore && !outcome.epochReset {
			worker.markSyncCompleted(reconcile)
		}
		if outcome.hasMore || outcome.epochReset {
			// A reconcile of several pages (a flag sweep, many removals)
			// goes on as a reconcile: its pages need the membership.
			worker.continueSync(reconcile && outcome.hasMore)
			continue
		}
		if outcome.reconcileNeeded && !reconcile {
			// The page an IDLE signal asked for reads new mail only, and it saw
			// that something left the mailbox (archived or deleted by another
			// client). The reconcile that reads the removal follows now; it
			// used to wait for a poll deadline without IDLE traffic, which a
			// busy Inbox kept putting off (NS-4).
			worker.continueSync(true)
			continue
		}
		signal, nextHandoff, err := runtime.waitForChange(ctx, worker, outcome.state)
		if errors.Is(err, errWorkerTriggered) {
			continue
		}
		if err == nil {
			worker.mu.Lock()
			delete(worker.panicStreaks, "wait-for-change")
			worker.mu.Unlock()
		}
		if err != nil {
			if ctx.Err() != nil || worker.isRetired() {
				return
			}
			switch runtime.retryWorker(ctx, worker, err, "wait-for-change") {
			case workerRetried:
			case workerParked:
				runtime.parkBlockedWorker(worker, false)
			case workerVanished:
				return
			default:
				runtime.fail(err)
				return
			}
			continue
		}
		switch signal.Kind {
		case provider.SignalProviderChange:
			if !worker.installSyncHandoff(nextHandoff) {
				if worker.isRetired() {
					return
				}
				worker.abandonSyncHandoff()
				worker.enqueue(true)
				continue
			}
			worker.enqueue(false)
		case provider.SignalPollDue, provider.SignalEpochMayHaveChanged:
			if !worker.installSyncHandoff(nextHandoff) {
				if worker.isRetired() {
					return
				}
				worker.abandonSyncHandoff()
				worker.enqueue(true)
				continue
			}
			worker.enqueue(true)
		default:
			worker.worker.Owner.AbandonSync(nextHandoff)
			invalidSignal := errors.New("provider returned an invalid change signal")
			if runtime.retryWorker(ctx, worker, invalidSignal, "invalid-signal") != workerRetried {
				runtime.fail(invalidSignal)
				return
			}
		}
	}
}

// parkBlockedWorker leaves one durably blocked mailbox idle without stopping
// the runtime. The worker returns to its trigger wait: a later trigger reloads
// the checkpoint and either finds the block cleared (a re-import, or the
// one-time migration retry) or parks again without a provider command, so a
// block can never spin. A pending RequestProviderSync for this mailbox is
// answered rather than left waiting for a sync that cannot run, and sibling
// workers waiting for every baseline are woken to re-check.
//
// The parked worker re-reads its checkpoint every parkedMailboxRecheckInterval
// (no provider command while the block stays), so clearing the block with
// `operations unblock-mailbox` resumes the mailbox without a restart.
func (runtime *Runtime) parkBlockedWorker(worker *managedWorker, reconcile bool) {
	worker.mu.Lock()
	firstPark := !worker.parked
	worker.parked = true
	worker.mu.Unlock()
	if firstPark {
		slog.Warn("sync worker is durably blocked; its mailbox is parked and the runtime keeps running")
	}
	worker.markSyncCompleted(reconcile)
	runtime.signalBaselineChanged()
	time.AfterFunc(runtime.hooks.parkedRecheck, func() {
		if !worker.isRetired() {
			worker.enqueue(false)
		}
	})
}

// parkedMailboxRecheckInterval is how often a parked mailbox re-reads its
// durable checkpoint to notice a cleared block.
const parkedMailboxRecheckInterval = 5 * time.Minute

func (runtime *Runtime) fail(err error) {
	if runtime == nil || err == nil {
		return
	}
	runtime.mu.Lock()
	if runtime.runCtx == nil || runtime.runCtx.Err() != nil {
		runtime.mu.Unlock()
		return
	}
	if runtime.fatal == nil {
		runtime.fatal = err
		cancel := runtime.runCancel
		runtime.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	runtime.mu.Unlock()
}

func (runtime *Runtime) waitForChange(ctx context.Context, worker *managedWorker, state mail.MailboxCheckpoint) (provider.ChangeSignal, *session.SyncHandoff, error) {
	if state.Cursor == "" || state.Provider.Validate() != nil {
		return provider.ChangeSignal{}, nil, errors.New("durable sync checkpoint cannot wait for changes")
	}
	for {
		if worker.lane.isLive() {
			// INBOX's own connection watches; the account's connection is
			// left to the other folders.
			return provider.ChangeSignal{}, nil, runtime.waitOnInboxLane(ctx, worker)
		}
		check, err := runtime.awaitSiblingBaselines(ctx, worker)
		if err != nil {
			return provider.ChangeSignal{}, nil, err
		}
		var releaseTurn func()
		if !check && !isInboxView(worker.worker.Mailbox) {
			releaseTurn = runtime.awaitWaitTurn(ctx, worker, state)
		}
		signal, handoff, err := runtime.waitOnce(ctx, worker, state, check)
		if releaseTurn != nil {
			releaseTurn()
		}
		if errors.Is(err, errWaitPreempted) {
			continue
		}
		if check && err == nil && signal.Kind != provider.SignalProviderChange {
			// Nothing new: the siblings' first sync goes on, and the next
			// check comes after baselineCheckInterval.
			worker.worker.Owner.AbandonSync(handoff)
			continue
		}
		return signal, handoff, err
	}
}

// awaitWaitTurn parks a caught-up folder until its provider wait would be
// granted at once (see session.Owner.AwaitWaitTurn): an account's folders
// take turns at one IDLE, so most of an idle account's workers wait here,
// near the top of their stacks, rather than inside waitOnce, and the runtime
// can shrink their stacks while they wait. A trigger ends the wait like it
// ends a provider wait. It returns the release to call after waitOnce, or nil
// when it did not hold a turn; waitOnce then decides everything as before.
func (runtime *Runtime) awaitWaitTurn(ctx context.Context, worker *managedWorker, state mail.MailboxCheckpoint) func() {
	turnCtx, finish := worker.beginWait(ctx)
	defer finish()
	mailbox := provider.MailboxRef{Logical: worker.worker.Mailbox.Logical, Provider: state.Provider}
	release, err := worker.worker.Owner.AwaitWaitTurn(turnCtx, mailbox)
	if err != nil {
		return nil
	}
	return release
}

// waitOnce is one provider wait for a caught-up mailbox: the steady-state
// IDLE or poll, or, while siblings are still on their first sync, a short
// check that takes its turn between their pages.
func (runtime *Runtime) waitOnce(ctx context.Context, worker *managedWorker, state mail.MailboxCheckpoint, check bool) (signal provider.ChangeSignal, handoff *session.SyncHandoff, result error) {
	if runtime.maintenance == nil {
		return provider.ChangeSignal{}, nil, errors.New("sync runtime maintenance gate is unavailable")
	}
	var finishMaintenance func()
	var err error
	ctx, finishMaintenance, err = runtime.maintenance.admit(ctx)
	if err != nil {
		return provider.ChangeSignal{}, nil, err
	}
	defer finishMaintenance()
	// A panic in the provider wait (an IDLE reply) fails the wait on its
	// checkpoint, as a dropped IDLE does, and counts like a page's (OPS-2).
	defer func() {
		if value := recover(); value != nil {
			signal, handoff, result = provider.ChangeSignal{}, nil, pageFailure(state, safego.Recovered(safego.Sync, value))
		}
	}()
	defer func() {
		if result != nil && ctx.Err() != nil && runtime.maintenance.quiescing() {
			worker.worker.Owner.AbandonSync(handoff)
			signal, handoff, result = provider.ChangeSignal{}, nil, ErrRuntimeQuiesced
		}
	}()
	defer func() { runtime.recordDownload(ctx, worker.worker, false) }()
	waitCtx, finish := worker.beginWait(ctx)
	defer finish()
	// A trigger racing with the transition from the committed page to IDLE must
	// preempt the wait rather than leave bounded work dormant until renewal.
	select {
	case <-worker.triggers:
		worker.enqueue(false)
		return provider.ChangeSignal{}, nil, errWorkerTriggered
	default:
	}
	mailbox := provider.MailboxRef{Logical: worker.worker.Mailbox.Logical, Provider: state.Provider}
	for {
		request := provider.ChangeRequest{Mailbox: mailbox, Cursor: provider.ProviderCursor(state.Cursor), MaximumWait: runtime.options.pollDeadline()}
		checkRequest := request
		checkRequest.MaximumWait = baselineCheckWait
		switch {
		case check:
			signal, handoff, err = worker.worker.Owner.CheckForChange(waitCtx, checkRequest)
		case strings.EqualFold(mailbox.Provider.ID, "INBOX"):
			// Other folders' syncs of many pages keep waits off the lane;
			// INBOX checks briefly between their pages instead of going
			// unwatched until they finish.
			signal, handoff, err = worker.worker.Owner.WaitForChangeWithin(waitCtx, request, runtime.hooks.baselineCheckInterval)
			if errors.Is(err, session.ErrWaitNotGranted) {
				signal, handoff, err = worker.worker.Owner.CheckForChange(waitCtx, checkRequest)
				if err == nil && signal.Kind != provider.SignalProviderChange {
					worker.worker.Owner.AbandonSync(handoff)
					continue
				}
			}
		default:
			signal, handoff, err = worker.worker.Owner.WaitForChange(waitCtx, request)
		}
		if err == nil {
			if signal.Mailbox != mailbox {
				worker.worker.Owner.AbandonSync(handoff)
				return provider.ChangeSignal{}, nil, errors.New("provider returned a cross-mailbox change signal")
			}
			return signal, handoff, nil
		}
		if errors.Is(err, context.Canceled) && runtime.maintenance.quiescing() {
			return provider.ChangeSignal{}, nil, ErrRuntimeQuiesced
		}
		if (errors.Is(err, context.Canceled) || errors.Is(err, provider.ErrInvalid)) && ctx.Err() == nil {
			// Reconfigure cancels an active wait while replacing the owner
			// registry. If the durable checkpoint moved in the meantime, do
			// not retry the captured epoch/cursor: ask the worker to reload
			// its checkpoint and reconcile against the successor view.
			moved, loadErr := runtime.workerCheckpointMoved(ctx, worker, state)
			if loadErr == nil && moved {
				worker.enqueue(true)
				return provider.ChangeSignal{}, nil, errWorkerTriggered
			}
		}
		if errors.Is(err, context.Canceled) && ctx.Err() == nil {
			// Owner commands cancel only the internal provider wait context. If
			// the worker itself was triggered, preserve that trigger for
			// runWorker; otherwise re-register the wait after the command lane
			// has moved on. Returning the latter as errWorkerTriggered would
			// leave this worker blocked on an empty trigger queue.
			select {
			case <-worker.triggers:
				worker.enqueue(false)
				return provider.ChangeSignal{}, nil, errWorkerTriggered
			default:
				if !check && !strings.EqualFold(mailbox.Provider.ID, "INBOX") {
					// Wait for the next turn where waitForChange waits.
					return provider.ChangeSignal{}, nil, errWaitPreempted
				}
				continue
			}
		}
		// A Task 4 change-stream failure is attached to the checkpoint that
		// installed the wait. The supervisor can therefore persist the same
		// bounded restart schedule as a Synchronize failure instead of silently
		// ending a caught-up worker after an IDLE disconnect.
		var panicked *safego.PanicError
		if errors.As(err, &panicked) {
			// The session owner recovered the provider wait's panic.
			return provider.ChangeSignal{}, nil, pageFailure(state, panicked)
		}
		return provider.ChangeSignal{}, nil, &checkpointFailure{state: state, err: err}
	}
}

// workerCheckpointMoved reports whether the durable identity or continuation
// changed while an owner wait was being preempted. The worker must not
// re-register a captured view after an epoch reset or checkpoint replacement.
func (runtime *Runtime) workerCheckpointMoved(ctx context.Context, worker *managedWorker, captured mail.MailboxCheckpoint) (bool, error) {
	if runtime == nil || runtime.store == nil || worker == nil || ctx == nil {
		return false, provider.ErrInvalid
	}
	current, err := runtime.store.Load(ctx, worker.worker.Account, captured.LogicalMailbox, captured.Provider.ID)
	if err != nil {
		return false, err
	}
	return current.Provider != captured.Provider ||
		current.Cursor != captured.Cursor ||
		current.Revision != captured.Revision, nil
}

func (runtime *Runtime) workerErrorShowsCheckpointMovement(ctx context.Context, worker *managedWorker, err error) bool {
	if runtime == nil || worker == nil || err == nil {
		return false
	}
	var checkpoint *checkpointFailure
	if !errors.As(err, &checkpoint) {
		return false
	}
	moved, loadErr := runtime.workerCheckpointMoved(ctx, worker, checkpoint.state)
	return loadErr == nil && moved
}

// baselineCheckInterval spaces a caught-up INBOX's checks for new mail while
// other folders of its account are still on their first sync, and
// baselineCheckWait bounds each check. A check holds the account's one
// connection between two pages; once a minute for a few seconds keeps new
// mail visible during a first sync of hours without slowing it noticeably.
const (
	baselineCheckInterval = time.Minute
	baselineCheckWait     = 3 * time.Second
)

// awaitSiblingBaselines keeps a caught-up mailbox off its account's shared
// provider session while another folder of the same account is still on its
// first sync: a baseline page is a command, a steady-state IDLE holds the
// session for up to a minute, and the pages must not queue behind it. Other
// accounts have their own sessions and do not wait for this one.
//
// A caught-up INBOX is the exception: every baselineCheckInterval it returns
// check=true for one short CheckForChange, which takes its turn between the
// siblings' pages, so new mail still arrives during a long first sync.
func (runtime *Runtime) awaitSiblingBaselines(ctx context.Context, worker *managedWorker) (bool, error) {
	inbox := strings.EqualFold(worker.worker.Mailbox.Provider.ID, "INBOX")
	for {
		runtime.mu.Lock()
		siblings := make([]*managedWorker, 0, len(runtime.workers))
		for _, managed := range runtime.workers {
			if managed != nil && managed != worker && managed.worker.Owner == worker.worker.Owner {
				siblings = append(siblings, managed)
			}
		}
		changed := runtime.baselineChanged
		if changed == nil {
			changed = make(chan struct{})
			runtime.baselineChanged = changed
		}
		runtime.mu.Unlock()

		baselining := false
		for _, managed := range siblings {
			if managed.isRetired() || managed.caughtUp.Load() {
				continue
			}
			state, err := runtime.store.Load(ctx, managed.worker.Account, managed.worker.Mailbox.Logical, managed.worker.Mailbox.Provider.ID)
			if errors.Is(err, mail.ErrNotFound) {
				// The view was deactivated (its mailbox vanished at the
				// provider). Its worker is retired next, which signals a
				// re-check; until then the runtime still counts it.
				if managed.isRetired() {
					continue
				}
				baselining = true
				break
			}
			if err != nil {
				return false, fmt.Errorf("load sibling baseline checkpoint: %w", err)
			}
			// A durably blocked mailbox cannot finish its baseline until its
			// block is cleared, one on a slow retry not for hours, and one
			// paused at its account's daily download budget not for hours
			// either; none may hold every sibling out of steady state (and
			// new mail).
			slowRetry := state.NextAttemptAt != nil && state.NextAttemptAt.After(runtime.hooks.now().UTC().Add(backoffCap))
			if !state.BaselineComplete && state.BlockedErrorTag == "" && !slowRetry && !runtime.baselinePaused(managed.worker) {
				baselining = true
				break
			}
		}
		if !baselining {
			worker.lastBaselineCheck = time.Time{}
			return false, nil
		}
		var due <-chan time.Time
		var timer runtimeTimer
		if inbox {
			now := runtime.hooks.now()
			if worker.lastBaselineCheck.IsZero() {
				// It has just synced; the first check comes an interval on.
				worker.lastBaselineCheck = now
			}
			delay := runtime.hooks.baselineCheckInterval - now.Sub(worker.lastBaselineCheck)
			if delay <= 0 {
				worker.lastBaselineCheck = now
				return true, nil
			}
			timer = runtime.hooks.newTimer(delay)
			due = timer.C()
		}
		var err error
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-worker.triggers:
			// A requested sync runs now instead of after every sibling.
			worker.enqueue(false)
			err = errWorkerTriggered
		case <-changed:
		case <-due:
		}
		if timer != nil {
			timer.Stop()
		}
		if err != nil {
			return false, err
		}
	}
}

func (runtime *Runtime) signalBaselineChanged() {
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	if runtime.baselineChanged == nil {
		runtime.baselineChanged = make(chan struct{})
	}
	close(runtime.baselineChanged)
	runtime.baselineChanged = make(chan struct{})
	runtime.mu.Unlock()
}

// workerDisposition is what a worker does after a failed sync or wait.
type workerDisposition int

const (
	// workerFatal stops the runtime: the failure is not attributable to one
	// mailbox (a store, publication, or invariant failure).
	workerFatal workerDisposition = iota
	// workerRetried means the failure's bounded retry was scheduled.
	workerRetried
	// workerParked means the mailbox is durably blocked (blocked_error_tag is
	// recorded). Only that mailbox stops; the runtime and its sibling
	// mailboxes keep running, and the parked worker idles until triggered.
	workerParked
	// workerVanished means the provider no longer lists the mailbox: its
	// view was deactivated and the worker ends without stopping the runtime.
	workerVanished
)

func (runtime *Runtime) retryWorker(ctx context.Context, worker *managedWorker, err error, workerStage string) workerDisposition {
	if ctx.Err() != nil {
		return workerFatal
	}
	if errors.Is(err, ErrRuntimeQuiesced) {
		if runtime.maintenance == nil || runtime.maintenance.wait(ctx) != nil {
			return workerFatal
		}
		worker.enqueue(false)
		return workerRetried
	}
	var deferred *retryDeferred
	if errors.As(err, &deferred) {
		delay := deferred.until.Sub(runtime.hooks.now().UTC())
		if delay < 0 {
			delay = 0
		}
		if err := runtime.hooks.sleep(ctx, delay); err != nil {
			return workerFatal
		}
		worker.enqueue(false)
		return workerRetried
	}
	if errors.Is(err, errWorkerBlocked) {
		return workerParked
	}
	var checkpoint *checkpointFailure
	var providerErr *provider.ProviderError
	isCheckpoint := errors.As(err, &checkpoint)
	isProvider := errors.As(err, &providerErr)
	if !isProvider && postgres.IsTransientError(err) {
		// The database is briefly unreachable (a restart, a dropped
		// connection, a timeout), or the tenant's key provider is (the page
		// could not be sealed). Nothing was committed; retry the same page
		// once it answers again instead of stopping every mailbox.
		attempt := uint32(1)
		if errors.Is(err, tenantkeys.ErrUnavailable) {
			worker.mu.Lock()
			if worker.keyOutages != ^uint32(0) {
				worker.keyOutages++
			}
			attempt = worker.keyOutages
			worker.mu.Unlock()
			slog.Warn("sync worker key provider unavailable; retrying", "worker_stage", workerStage, "consecutive", attempt)
		} else {
			slog.Warn("sync worker database failure; retrying", "worker_stage", workerStage)
		}
		if err := runtime.hooks.sleep(ctx, runtime.backoff(attempt, 0)); err != nil {
			return workerFatal
		}
		worker.enqueue(false)
		return workerRetried
	}
	var panicStreak uint32
	if safego.IsPanic(err) {
		panicStreak = worker.notePanic(workerStage)
	}
	if !isCheckpoint && panicStreak > 0 {
		// A page that panicked before its checkpoint loaded: retried on the
		// worker's backoff instead of stopping every mailbox (OPS-2).
		if err := runtime.hooks.sleep(ctx, runtime.backoff(panicStreak, 0)); err != nil {
			return workerFatal
		}
		worker.enqueue(false)
		return workerRetried
	}
	if !isCheckpoint || !isProvider {
		return workerFatal
	}
	failureCount := checkpoint.state.FailureCount
	if failureCount != ^uint32(0) {
		failureCount++
	}
	// A stage that keeps panicking counts at least its own streak, so a
	// panic the next page's commit would otherwise forget still reaches the
	// slow retry.
	failureCount = max(failureCount, panicStreak)
	logRuntimeProviderFailureDiagnostic(workerStage, providerErr, failureCount)
	if providerErr.Tag == provider.TagNotFound && runtime.retireVanishedMailbox(ctx, worker, checkpoint.state) {
		return workerVanished
	}
	if providerErr.Retry == provider.RetryNever {
		if blocksUntilCredentialReplaced(providerErr.Tag) {
			// Only a new credential can fix this; the import that replaces it
			// clears the block (provider_import.go). The mailbox parks.
			slog.Warn("sync mailbox blocked until its credential is replaced", "worker_stage", workerStage, "error_tag", providerErr.Tag, "failure_count", failureCount)
			if err := runtime.store.RecordFailure(ctx, worker.worker.Account, checkpoint.state, failureCount, nil, providerErr.Tag, providerErr.Tag); err != nil {
				return runtime.retryAfterRecordFailure(ctx, worker, err)
			}
			return workerParked
		}
		// Any other non-retryable failure (protocol, TLS, permission, a
		// resource limit, an unsupported server) is retried slowly: a server
		// fix, a certificate renewal or a fixed Node release can clear it,
		// and a durable block would need a manual reset. Its first few
		// retries take the ordinary backoff, so a one-off failure the
		// provider read as permanent (a handshake the server dropped) costs
		// minutes, not hours.
		delay := slowRetryDelay
		if failureCount <= quickRetriesBeforeSlow {
			delay = runtime.backoff(failureCount, providerErr.RetryAfter)
		}
		nextAttemptAt := runtime.hooks.now().UTC().Add(delay)
		slog.Warn("sync mailbox failed; retrying slowly", "worker_stage", workerStage, "error_tag", providerErr.Tag, "failure_count", failureCount, "retry_in", delay.String())
		if err := runtime.store.RecordFailure(ctx, worker.worker.Account, checkpoint.state, failureCount, &nextAttemptAt, "", providerErr.Tag); err != nil {
			return runtime.retryAfterRecordFailure(ctx, worker, err)
		}
		runtime.signalBaselineChanged()
		if err := runtime.hooks.sleep(ctx, delay); err != nil {
			return workerFatal
		}
		worker.enqueue(true)
		return workerRetried
	}
	delay := runtime.backoff(failureCount, providerErr.RetryAfter)
	nextAttemptAt := runtime.hooks.now().UTC().Add(delay)
	slog.Warn("sync mailbox failed; retrying", "worker_stage", workerStage, "error_tag", providerErr.Tag, "failure_count", failureCount, "retry_in", delay.String())
	if err := runtime.store.RecordFailure(ctx, worker.worker.Account, checkpoint.state, failureCount, &nextAttemptAt, "", providerErr.Tag); err != nil {
		return runtime.retryAfterRecordFailure(ctx, worker, err)
	}
	if err := runtime.hooks.sleep(ctx, delay); err != nil {
		return workerFatal
	}
	worker.enqueue(providerErr.Retry == provider.RetryReconcileFirst)
	return workerRetried
}

// workerRemoved reports whether managed is no longer one of the runtime's
// workers, as after its mailbox vanished at the provider.
func (runtime *Runtime) workerRemoved(managed *managedWorker) bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	for _, current := range runtime.workers {
		if current == managed {
			return false
		}
	}
	return true
}

// providerMailboxDeactivator is a store that can retire one provider view.
type providerMailboxDeactivator interface {
	DeactivateMailbox(ctx context.Context, account identity.AccountID, state mail.MailboxCheckpoint) error
}

func (store postgresStore) DeactivateMailbox(ctx context.Context, account identity.AccountID, state mail.MailboxCheckpoint) error {
	return store.repository.DeactivateProviderMailbox(ctx, account, state)
}

// retireVanishedMailbox handles a mailbox the provider answered not_found
// for. It asks the provider for its mailboxes again: when the mailbox is gone
// (deleted, or renamed to a name the next import picks up), its view is
// deactivated and its worker retired, instead of retrying forever at the
// backoff cap. A mailbox still listed, or a discovery that fails, keeps the
// ordinary retry.
func (runtime *Runtime) retireVanishedMailbox(ctx context.Context, worker *managedWorker, state mail.MailboxCheckpoint) bool {
	deactivator, ok := runtime.store.(providerMailboxDeactivator)
	owner := worker.worker.Owner
	if !ok || owner == nil {
		return false
	}
	var catalog provider.MailboxCatalog
	if err := owner.WithSession(ctx, func(providerSession provider.ProviderSession) error {
		var err error
		catalog, err = providerSession.DiscoverMailboxes(ctx)
		return err
	}); err != nil || catalog.Validate() != nil {
		return false
	}
	for _, descriptor := range catalog.Mailboxes {
		if descriptor.ID == state.Provider.ID && descriptor.Selectable {
			return false
		}
	}
	if err := deactivator.DeactivateMailbox(ctx, worker.worker.Account, state); err != nil {
		slog.Warn("sync could not deactivate a mailbox the provider no longer lists", "error_tag", provider.TagNotFound)
		return false
	}
	slog.Warn("sync deactivated a mailbox the provider no longer lists", "error_tag", provider.TagNotFound)
	runtime.mu.Lock()
	for key, managed := range runtime.workers {
		if managed == worker {
			delete(runtime.workers, key)
		}
	}
	runtime.mu.Unlock()
	worker.retire()
	runtime.signalBaselineChanged()
	return true
}

// retryAfterRecordFailure handles a failure that could not be recorded. A
// checkpoint that moved meanwhile (a commit whose acknowledgement was lost)
// or a briefly unreachable database is retried from a fresh checkpoint load;
// anything else still stops the runtime.
func (runtime *Runtime) retryAfterRecordFailure(ctx context.Context, worker *managedWorker, err error) workerDisposition {
	if !errors.Is(err, mail.ErrRevisionMismatch) && !postgres.IsTransientError(err) {
		return workerFatal
	}
	if err := runtime.hooks.sleep(ctx, runtime.backoff(1, 0)); err != nil {
		return workerFatal
	}
	worker.enqueue(false)
	return workerRetried
}

// notePanic counts a panic of stage in a row and returns the streak.
func (worker *managedWorker) notePanic(stage string) uint32 {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.panicStreaks == nil {
		worker.panicStreaks = map[string]uint32{}
	}
	if worker.panicStreaks[stage] != ^uint32(0) {
		worker.panicStreaks[stage]++
	}
	return worker.panicStreaks[stage]
}

// slowRetryDelay spaces the retries of a non-retryable provider failure that
// a credential replacement cannot fix.
const slowRetryDelay = 6 * time.Hour

// quickRetriesBeforeSlow is how many times in a row such a failure is first
// retried on the ordinary backoff before the slow retry.
const quickRetriesBeforeSlow uint32 = 3

// blocksUntilCredentialReplaced reports the failures only a new credential
// can fix. Every other non-retryable failure gets a slow retry instead.
func blocksUntilCredentialReplaced(tag provider.ErrorTag) bool {
	return tag == provider.TagAuthentication
}

func (runtime *Runtime) backoff(attempt uint32, retryAfter time.Duration) time.Duration {
	delay := runtime.backoffDelay(attempt, retryAfter)
	runtime.mu.Lock()
	runtime.lastDelay = delay
	runtime.mu.Unlock()
	return delay
}

// backoffDelay is the capped, jittered exponential delay before retry attempt.
func (runtime *Runtime) backoffDelay(attempt uint32, retryAfter time.Duration) time.Duration {
	shift := attempt
	if shift > 8 {
		shift = 8
	}
	cap := backoffBase
	for range shift {
		cap *= 2
	}
	if cap > backoffCap {
		cap = backoffCap
	}
	minimum := cap / 2
	delay := runtime.hooks.jitter(minimum, cap)
	if delay < minimum {
		delay = minimum
	}
	if delay > cap {
		delay = cap
	}
	if retryAfter > delay {
		delay = retryAfter
	}
	return delay
}

func (runtime *Runtime) lastBackoff() time.Duration {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return runtime.lastDelay
}

func (runtime *Runtime) worker(key workerKey) *managedWorker {
	if runtime == nil {
		return nil
	}
	return runtime.workers[key]
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func cryptoJitter(minimum, maximum time.Duration) time.Duration {
	if maximum <= minimum {
		return minimum
	}
	span := big.NewInt(int64(maximum - minimum))
	span.Add(span, big.NewInt(1))
	value, err := cryptorand.Int(cryptorand.Reader, span)
	if err != nil {
		return minimum
	}
	return minimum + time.Duration(value.Int64())
}
