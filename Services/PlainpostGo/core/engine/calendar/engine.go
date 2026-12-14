package calendar

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/assembly"
	"github.com/allhappy-labs/plainpost/services/core/calendar/caldav"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The device calendar engine (phase 7 plan, P7-e1; decisions 6, 8, 9, 15 and 16 for Direct accounts): the Node's
// calendar engine (core/calendar: Coordinator, Worker, the create, edit and response services, InvitationIngress and
// the InvitationReconciler, wired by core/calendar/assembly) over core-calendar.sqlite, with the device's ports:
//   - credentials: a CalDAV password in the account's calendar scope of the host's SecretStore (credentials.go); a
//     Google calendar on the account's own mail grant (google_token.go, decision 15);
//   - iMIP mail through the device outbox (core/engine/device SubmitPreparedMIME): the worker enqueues and records
//     the step queued; the outbox's outcome hook (SettleMail) and the worker's reconciliation (reconcileQueued)
//     settle it; the outbox asks Fence just before SMTP;
//   - authority: the account registered and its mail source still Direct (the trust epoch is a constant 1 on the
//     device, so a switch to the Node fails undispatched work as trust_changed);
//   - scheduling: the host's wake group runs Pass (the worker, the queued reconciliation, the invitation
//     reconciler, subscribed and wanted windows' refreshes); the clock is Config.Now.
//
// The store is the core's current core-calendar.sqlite writer (Attach): a ResetStore detaches it (after Quiesce's
// bounded wait) and attaches the new file's, so every owner is rebuilt over the file it runs on.

// DeviceTrustEpoch is the device's constant trust epoch: a single user, whose authority is the account's own
// (registered, Direct). Commands and journal rows carry it like the Node's.
const DeviceTrustEpoch = 1

// Store is what the engine needs of core-calendar.sqlite (*calendarsqlite.DB).
type Store interface {
	calendar.Store
	calendar.SetupStore
	calendar.InvitationReconciliationStore
	assembly.InvitationMessages
	UnsettledSteps(ctx context.Context) (int, error)
	QueuedDeliveries(ctx context.Context, limit int, after calendarsqlite.QueuedDelivery) ([]calendarsqlite.QueuedDelivery, error)
	WasReset() bool
	CarryOverPending() (bool, error)
	CarryOverFailed() (string, error)
	FailedFileErasures(ctx context.Context) (int, error)
	EraseAccount(ctx context.Context, account identity.AccountID, deviceAccount string) error
	RetiredSecretsAfter(ctx context.Context, limit int, after calendarsqlite.RetiredSecret) ([]calendarsqlite.RetiredSecret, error)
	ForgetRetiredSecret(ctx context.Context, deviceAccount string, connection calendar.ConnectionID) error
	ForgetMessages(ctx context.Context, account identity.AccountID, ids []string) error
	DescribeMessages(ctx context.Context, account identity.AccountID, messages []calendarsqlite.DescribedMessage) ([]string, error)
}

var _ Store = (*calendarsqlite.DB)(nil)

// Accounts is the device's registered accounts (*accounts.Engine).
type Accounts interface {
	GoogleTokens
	Account(accountID string) (accounts.Account, bool)
	State(accountID string) (accounts.State, bool)
	IDs() []string
}

var _ Accounts = (*accounts.Engine)(nil)

// Outbox is the device outbox (*device.Engine) for the calendar's iMIP messages.
type Outbox interface {
	SubmitPreparedMIME(ctx context.Context, m device.PreparedMIME) (device.PreparedMIMEOutcome, error)
	PreparedMIMEState(ctx context.Context, submissionID string) (device.PreparedMIMEOutcome, bool, error)
}

var _ Outbox = (*device.Engine)(nil)

// Scopes of Config.Changed (core-api-v1 calendarChanged).
const (
	ScopeConnections = "connections"
	ScopeWindow      = "window"
	ScopeInvitations = "invitations"
	ScopeReceipts    = "receipts"
	ScopeAccess      = "access"
)

// Config is the engine's wiring.
type Config struct {
	Accounts Accounts
	// Secrets is the host's SecretStore: the CalDAV passwords' calendar scope.
	Secrets host.SecretStore
	// Outbox is the current device outbox (it changes with a ResetStore); nil while there is none.
	Outbox func() Outbox
	// OutboxHeld reports that the mail store's carry-over still holds the old file's rows (a ResetStore's held
	// file not yet carried over): a queued delivery whose outbox row isn't found then waits instead of becoming
	// uncertain. Nil: never.
	OutboxHeld func() bool
	// Direct reports whether an account's mail source is still Direct (a direct row, or none): the authority of
	// every calendar step. Required.
	Direct func(ctx context.Context, accountID string) (bool, error)
	// Network is the provider network policy; the zero value is DeviceNetwork().
	Network assembly.Network
	// Parts is the on-demand discovery source (P7-i1, decision 10): the account's IMAP session discovers the calendar
	// leaves of mail synced before the hook stored them, and fetches a leaf the sync couldn't. Only the loop's
	// invitation pass uses it (calls never reach the network). Nil: none.
	Parts calendar.InvitationPartSource
	// Now is the clock every decision reads. Required.
	Now func() time.Time
	// Changed reports a change (calendarChanged): account, scope, and the operations it settled.
	Changed func(accountID, scope string, operationIDs []string)
	// Nudge wakes the engine's loop (its wake.Signal's Notify): new work.
	Nudge func()
	Log   func(string)
	// Fault hears a panic the engine contained on a goroutine of its own (SecretsRetired's). Nil: a log line.
	Fault safego.Fault
}

// DeviceNetwork is the device's provider network (decision 8, owner decision 7): CalDAV may reach private,
// loopback and link-local addresses (a home server, a LAN NAS), above the floor every policy keeps (no
// unspecified, multicast or zoned address); the default Google client.
func DeviceNetwork() assembly.Network {
	return DeviceNetworkWithRoots(nil, nil)
}

// DeviceNetworkWithRoots is DeviceNetwork trusting roots for CalDAV (tests' TLS servers) and using google for
// Google (nil: the default client).
func DeviceNetworkWithRoots(roots *x509.CertPool, google *http.Client) assembly.Network {
	return assembly.Network{
		CalDAV: func(endpoint *url.URL) (*http.Client, error) {
			return caldav.NewHTTPClientWithPolicy(endpoint, deviceAddressPolicy, roots)
		},
		Google: google,
	}
}

func deviceAddressPolicy(netip.Addr) bool { return true }

// Engine is one core's device calendar.
type Engine struct {
	cfg Config

	mu   sync.Mutex
	inst *instance
	// ids maps the store's account IDs to the device's (device.AccountIdentity), both ways.
	ids map[identity.AccountID]string
	// setupMu serializes connection setups and disconnects (the Node's setupMu).
	setupMu sync.Mutex
	// subscriptions and wanted windows (refresh.go).
	subs   map[string]*subscription
	wanted map[string]map[string]*wantedWindow
	// accessNotes: the last Google access problem per account (refresh.go).
	accessNotes map[string]GoogleAccess
	// ingest: per account, the messages whose invitations the loop reads in full (ingest.go).
	ingest map[string]map[string]struct{}
	// lookups caches the window projector's connection and collection reads, projections its answers (lookup.go).
	lookups     resourceLookups
	projections projectionMemo
	// policies keeps the projector's edit policies across windows (assembly.EditPolicyMemo).
	policies assembly.EditPolicyMemo
	closed   bool
	// bg is the host deletions that run after a commit without the caller waiting (background); Join waits for them
	// and refuses more, so none outlives the core's close.
	bg       sync.WaitGroup
	bgJoined bool
}

// instance is the engine's owners over one store.
type instance struct {
	queuedMu    sync.Mutex
	queuedAfter calendarsqlite.QueuedDelivery
	// retiredAfter is retryRetiredCredentials' cursor (under setupMu): a secret the host keeps refusing to delete
	// doesn't starve the ones after it.
	retiredAfter calendarsqlite.RetiredSecret
	store        Store
	coordinator  *calendar.Coordinator
	responses    *calendar.ResponseService
	worker       *calendar.Worker
	reconciler   *calendar.InvitationReconciler
	commands     assembly.Commands
	invitations  *calendar.InvitationIngress
	// resyncing: the store was started over (WasReset) and the worker waits until every connection's collections
	// synced again (P7-s1's F1: its fence would read collections and invitations that are gone).
	resyncing bool
	// quiesced: a ResetStore's bounded wait paused the worker and the reconciler.
	quiesced bool
	// sourcesChecked: every connected account was checked against its mail source since this store was attached
	// or a switch's disconnect last failed (reconcileSources).
	sourcesChecked bool
	// listedAt: when repairConnections last listed a connection generation's calendars again (under e.mu).
	listedAt map[listingKey]time.Time
}

// New makes an engine; Attach gives it its store.
func New(cfg Config) *Engine {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Network.CalDAV == nil && cfg.Network.Google == nil {
		cfg.Network = DeviceNetwork()
	}
	return &Engine{cfg: cfg, ids: map[identity.AccountID]string{}, subs: map[string]*subscription{}, wanted: map[string]map[string]*wantedWindow{}}
}

// ErrUnavailable answers a request while the engine has no store (a ResetStore in progress, a closed core).
var ErrUnavailable = errors.New("device calendar: no store attached")

// Attach builds the engine's owners over store (the core's writer; after a ResetStore, the new file's).
func (e *Engine) Attach(store Store) {
	now := e.cfg.Now
	factory := e.providerFactory()
	inst := &instance{store: store}
	e.lookups.clear()
	e.projections.clear()
	e.policies.Clear()
	inst.coordinator = calendar.NewCoordinator(store, factory, e.projector(store), now)
	inst.responses = assembly.NewResponses(store, factory)
	inst.responses.Authority = e.authority
	inst.worker = &calendar.Worker{Service: inst.responses, Mail: mailQueue{e}, Reconcile: assembly.ReconcileResponse, Now: now,
		ErrorLog: func(phase, code string) { e.log("calendar " + phase + ": " + code) },
		GaveUp: func(o calendar.OperationRecord) {
			if accountID, ok := e.deviceAccount(o.Account); ok {
				e.changed(accountID, ScopeReceipts, o.Command.OperationID)
			}
		}}
	inst.reconciler = assembly.NewReconciler(store, factory, func(phase, code string) { e.log("calendar " + phase + ": " + code) })
	if inst.reconciler != nil {
		inst.reconciler.Authority = func(ctx context.Context, c calendar.Connection) error {
			return e.authority(ctx, c.Account, DeviceTrustEpoch, c, false)
		}
	}
	live := assembly.Live{
		Coordinator: func() assembly.WindowReader { return inst.coordinator },
		Responses:   func() *calendar.ResponseService { return inst.responses },
	}
	inst.commands = assembly.WireCommands(store, factory, inst.worker, inst.responses, live)
	inst.commands.Creator.Authority = e.authority
	inst.commands.Creator.Now = now
	if refresh := inst.worker.RefreshCreate; refresh != nil {
		// A confirmed create's refresh may join a sync flight that began before the write (the coordinator's single
		// flight: a setup's first sync, a window refresh from the app) and so miss the new event, and the app's next
		// refresh is throttled for 30 s. When the created event isn't in the store after it, one more (new) flight
		// reads it.
		inst.worker.RefreshCreate = func(ctx context.Context, o calendar.OperationRecord) error {
			err := refresh(ctx, o)
			if o.Receipt.Event != "" {
				if _, readErr := store.CalendarEvent(ctx, o.Account, o.Receipt.Event); errors.Is(readErr, calendar.ErrNotFound) {
					err = refresh(ctx, o)
				}
			}
			if id, ok := e.deviceAccount(o.Account); ok {
				e.changed(id, ScopeWindow)
			}
			return err
		}
	}
	inst.invitations = assembly.NewInvitationIngress(store, e.cfg.Parts, now)
	inst.resyncing = store.WasReset()
	if inst.resyncing {
		inst.worker.Pause(true)
		if inst.reconciler != nil {
			inst.reconciler.Pause(true)
		}
	}
	e.mu.Lock()
	e.inst = inst
	e.mu.Unlock()
	e.nudge()
}

// Detach drops the store (a ResetStore after Quiesce, or the core's close): the owners stop claiming, and the
// requests that come meanwhile answer ErrUnavailable. It waits for running worker passes, bounded by ctx.
func (e *Engine) Detach(ctx context.Context) {
	e.mu.Lock()
	inst := e.inst
	e.inst = nil
	e.mu.Unlock()
	if inst == nil {
		return
	}
	inst.worker.Pause(true)
	if inst.reconciler != nil {
		inst.reconciler.Pause(true)
	}
	for inst.worker.InFlight() > 0 || inst.reconciler != nil && inst.reconciler.InFlight() > 0 {
		if !sleep(ctx, 10*time.Millisecond) {
			return
		}
	}
}

// Close detaches the store for good.
func (e *Engine) Close() {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	e.Detach(ctx)
	e.Join(ctx)
}

// background runs fn on its own goroutine, one the engine can join: a host deletion that the caller must not wait for
// (SecretsRetired, EraseAccount's grant). After Join it runs nothing: the core is closing, and what it would have done
// is either recorded for the next open (retired CalDAV secrets) or lost with the account's registration.
func (e *Engine) background(site string, fn func()) {
	e.mu.Lock()
	if e.bgJoined {
		e.mu.Unlock()
		return
	}
	e.bg.Add(1)
	e.mu.Unlock()
	safego.Go(site, e.cfg.Fault, func() {
		defer e.bg.Done()
		fn()
	})
}

// Join refuses further background work and waits for what runs, at most until ctx ends: the core's close calls it
// after cancelling the host's waits, so a deletion held on the host ends at once instead of asking a closed core's
// host later.
func (e *Engine) Join(ctx context.Context) {
	e.mu.Lock()
	e.bgJoined = true
	e.mu.Unlock()
	done := make(chan struct{})
	go func() {
		e.bg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// BusyError is Quiesce's refusal: steps were still in flight at the bound.
type BusyError struct{ Steps int }

func (b *BusyError) Error() string { return "calendar steps are still in flight" }

// Quiesce is ResetStore's bounded wait (decision 6): the worker and the reconciler stop claiming, and Quiesce waits
// until no pass runs and no step is in flight (UnsettledSteps), at most bound. Past it, without force, the owners
// claim again and the answer is a *BusyError; with force the in-flight steps are left to the carry-over, which makes
// them uncertain (their derived identities make the retry safe). On success the caller detaches and resets.
func (e *Engine) Quiesce(ctx context.Context, bound time.Duration, force bool) error {
	inst := e.current()
	if inst == nil {
		return nil
	}
	inst.worker.Pause(true)
	if inst.reconciler != nil {
		inst.reconciler.Pause(true)
	}
	e.mu.Lock()
	inst.quiesced = true
	e.mu.Unlock()
	deadline := time.Now().Add(bound)
	steps := 0
	for {
		running := inst.worker.InFlight() > 0 || inst.reconciler != nil && inst.reconciler.InFlight() > 0
		var err error
		steps, err = inst.store.UnsettledSteps(context.WithoutCancel(ctx))
		if err == nil && !running && steps == 0 {
			return nil
		}
		if err == nil && running && steps == 0 {
			steps = 1 // a pass runs: its step may be about to go in flight
		}
		if !time.Now().Before(deadline) || ctx.Err() != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if force {
		return nil
	}
	e.Resume()
	return &BusyError{Steps: steps}
}

// Resume undoes a refused Quiesce: the owners claim again.
func (e *Engine) Resume() {
	inst := e.current()
	if inst == nil {
		return
	}
	e.mu.Lock()
	inst.quiesced = false
	resyncing := inst.resyncing
	e.mu.Unlock()
	if !resyncing {
		inst.worker.Pause(false)
		if inst.reconciler != nil {
			inst.reconciler.Pause(false)
		}
	}
	e.nudge()
}

func (e *Engine) current() *instance {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.inst
}

func (e *Engine) instance() (*instance, error) {
	if inst := e.current(); inst != nil {
		return inst, nil
	}
	return nil, ErrUnavailable
}

func (e *Engine) log(message string) {
	if e.cfg.Log != nil {
		e.cfg.Log(message)
	}
}

func (e *Engine) nudge() {
	if e.cfg.Nudge != nil {
		e.cfg.Nudge()
	}
}

func (e *Engine) changed(accountID, scope string, operations ...string) {
	if e.cfg.Changed != nil && accountID != "" {
		e.cfg.Changed(accountID, scope, operations)
	}
}

// accountID is the store's ID of a device account (and remembers the way back).
func (e *Engine) accountID(deviceID string) identity.AccountID {
	a, _ := device.AccountIdentity(deviceID)
	e.mu.Lock()
	e.ids[a] = deviceID
	e.mu.Unlock()
	return a
}

// deviceAccount is the device account of a store account ID: one seen before, or a registered one.
func (e *Engine) deviceAccount(a identity.AccountID) (string, bool) {
	e.mu.Lock()
	id, ok := e.ids[a]
	e.mu.Unlock()
	if ok {
		return id, true
	}
	if e.cfg.Accounts == nil {
		return "", false
	}
	for _, candidate := range e.cfg.Accounts.IDs() {
		if e.accountID(candidate) == a {
			return candidate, true
		}
	}
	return "", false
}

// authority is every calendar step's check (the Node's calendarAuthority and mapped-mailbox checks, for one device
// user): the account registered and its mail source still Direct, at the device's trust epoch; for mail, the
// connection's sending mailbox and attendee address are the account's own.
func (e *Engine) authority(ctx context.Context, a identity.AccountID, epoch uint64, c calendar.Connection, mail bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.IsZero() || c.Account != a {
		return calendar.ErrConflict
	}
	if epoch != DeviceTrustEpoch {
		return calendar.ErrTrustChanged
	}
	id, ok := e.deviceAccount(a)
	if !ok {
		return calendar.ErrTrustChanged
	}
	account, ok := e.cfg.Accounts.Account(id)
	if !ok {
		return calendar.ErrTrustChanged
	}
	direct, err := e.cfg.Direct(ctx, id)
	if err != nil {
		return err
	}
	if !direct {
		// Switched to the Node (decision 16): nothing undispatched runs on the device any more.
		return calendar.ErrTrustChanged
	}
	if mail {
		_, box := device.AccountIdentity(id)
		if c.SendingMailbox != box {
			return calendar.ErrRemapRequired
		}
		if !strings.EqualFold(c.AttendeeAddress, account.Email) {
			return calendar.ErrConflict
		}
	}
	return nil
}

// mailQueue is the worker's calendar.MailQueue: the device outbox.
type mailQueue struct{ e *Engine }

var _ calendar.MailQueue = mailQueue{}

// Submit is never used: the worker queues (calendar.MailQueue).
func (mailQueue) Submit(context.Context, identity.AccountID, identity.LogicalMailboxID, calendar.MailSubmission) (outcome provider.OperationOutcome, err error) {
	return outcome, calendar.ErrSchedulingUnavailable
}

func (q mailQueue) Enqueue(ctx context.Context, a identity.AccountID, box identity.LogicalMailboxID, m calendar.MailSubmission) (calendar.QueuedOutcome, error) {
	// A reset can temporarily hide the original outbox row, including an already
	// accepted handoff still pending in the calendar journal. Wait for carry-over
	// before looking up or creating its idempotency key. This is retryable, not a
	// NotDispatchedError: the old file may prove that the message was sent.
	if q.e.cfg.OutboxHeld != nil && q.e.cfg.OutboxHeld() {
		return calendar.QueuedOutcome{}, ErrUnavailable
	}
	id, ok := q.e.deviceAccount(a)
	if !ok {
		return calendar.QueuedOutcome{}, &calendar.NotDispatchedError{Err: calendar.ErrTrustChanged}
	}
	if _, own := device.AccountIdentity(id); own != box {
		return calendar.QueuedOutcome{}, &calendar.NotDispatchedError{Err: calendar.ErrRemapRequired}
	}
	var outbox Outbox
	if q.e.cfg.Outbox != nil {
		outbox = q.e.cfg.Outbox()
	}
	if outbox == nil {
		return calendar.QueuedOutcome{}, &calendar.NotDispatchedError{Err: calendar.ErrSchedulingUnavailable}
	}
	out, err := outbox.SubmitPreparedMIME(ctx, device.PreparedMIME{SubmissionID: m.ID, AccountID: id, MessageID: m.MessageID, From: m.From, To: m.To, MIME: m.MIME})
	if err != nil {
		return calendar.QueuedOutcome{}, err
	}
	return queuedOutcome(out), nil
}

// queuedOutcome is an outbox row's state as a delivery step.
func queuedOutcome(out device.PreparedMIMEOutcome) calendar.QueuedOutcome {
	switch out.State {
	case device.PreparedSent:
		return calendar.QueuedOutcome{State: "confirmed", Code: "submission_accepted", SentCopy: out.SentCopy}
	case device.PreparedFailed:
		return calendar.QueuedOutcome{State: "failed", Code: "delivery_rejected", SentCopy: "not_applicable"}
	case device.PreparedCancelled:
		return calendar.QueuedOutcome{State: "failed", Code: calendar.CodeSuperseded, SentCopy: "not_applicable"}
	case device.PreparedUncertain:
		return calendar.QueuedOutcome{State: "uncertain", Code: "acceptance_unknown", SentCopy: "unknown"}
	}
	return calendar.QueuedOutcome{State: calendar.StepQueued}
}

// StoreState is the calendar file's diagnosable state (R7, P7-e1's handoff): CalendarAccess carries it on any
// account's answer, whatever its route (api.CalendarStoreState), when there is something to say.
type StoreState struct {
	// CarryOverPending: a moved-aside file's durable rows haven't come over yet (the store runs on empty durable
	// tables until a later open copies them).
	CarryOverPending bool
	// CarryOverFailedFile: the kept file (a basename) most recently given up on; its rows are lost to the app.
	CarryOverFailedFile string
	// UnerasedAccounts: deleted accounts a kept file still holds because it couldn't be read.
	UnerasedAccounts int
}

// Zero: nothing to say.
func (s StoreState) Zero() bool { return s == StoreState{} }

// StoreState reads the attached store's carry-over state; without a store it is ErrUnavailable.
func (e *Engine) StoreState(ctx context.Context) (StoreState, error) {
	inst, err := e.instance()
	if err != nil {
		return StoreState{}, err
	}
	return ReadStoreState(ctx, inst.store)
}

// StoreStateSource is what ReadStoreState reads: the calendar file (calendarsqlite.DB, or the engine's Store).
type StoreStateSource interface {
	CarryOverPending() (bool, error)
	CarryOverFailed() (string, error)
	FailedFileErasures(ctx context.Context) (int, error)
}

// ReadStoreState reads a calendar file's carry-over state with no engine attached to it: the file is the device's,
// whichever route an account's calendar takes (R7), so the core reports it on any account's CalendarAccess.
func ReadStoreState(ctx context.Context, s StoreStateSource) (StoreState, error) {
	var out StoreState
	out.CarryOverPending, _ = s.CarryOverPending()
	if kept, _ := s.CarryOverFailed(); kept != "" {
		out.CarryOverFailedFile = filepath.Base(kept)
	}
	var err error
	if out.UnerasedAccounts, err = s.FailedFileErasures(ctx); err != nil {
		return StoreState{}, err
	}
	return out, nil
}

// SettleMail is the outbox's outcome hook (device.Events.CalendarMail): the message's queued step settles. A hook
// that finds no store (a reset in progress) is dropped: the worker's reconciliation settles the step later.
func (e *Engine) SettleMail(out device.PreparedMIMEOutcome) {
	inst := e.current()
	if inst == nil || out.SubmissionID == "" {
		e.nudge()
		return
	}
	a := e.accountID(out.AccountID)
	if err := inst.worker.SettleQueued(context.Background(), a, out.SubmissionID, queuedOutcome(out)); err != nil {
		e.log("calendar mail outcome: " + calendar.CalendarErrorCode(err))
		e.nudge()
		return
	}
	e.changed(out.AccountID, ScopeReceipts, out.SubmissionID)
}

// Fence is the outbox's pre-send check of one queued calendar message (device.Config.CalendarFence): its
// operation's delivery is still queued (or pending, between the enqueue and the queued record), its connection is
// enabled at the operation's generation, and the authority holds for mail. A message that fails it is superseded
// (device.ErrCalendarSuperseded): the outbox cancels it and the step fails. Without a store, or while a calendar
// carry-over is pending, the answer is a retry (device.ErrCalendarNotReady while a carry-over is pending: the
// outbox doesn't count it as a send attempt).
func (e *Engine) Fence(ctx context.Context, submissionID, accountID string) error {
	inst := e.current()
	if inst == nil {
		return ErrUnavailable
	}
	// While a moved-aside file waits for its carry-over the store runs on empty durable tables: the operation and
	// its connection may only not have come over yet. Retry; never cancel a message the journal may still hold.
	if pending, _ := inst.store.CarryOverPending(); pending {
		return fmt.Errorf("%w: a calendar carry-over is pending: %w", ErrUnavailable, device.ErrCalendarNotReady)
	}
	a := e.accountID(accountID)
	// A calendar message's submission ID is its operation's ID (storerules.FrozenValid).
	op, err := inst.store.Operation(ctx, a, submissionID)
	if errors.Is(err, calendar.ErrNotFound) {
		return device.ErrCalendarSuperseded
	}
	if err != nil {
		return err
	}
	if op.Receipt.Delivery != calendar.StepQueued && op.Receipt.Delivery != "pending" || op.Frozen == nil || op.Frozen.Mail.ID != submissionID {
		return device.ErrCalendarSuperseded
	}
	connections, err := inst.store.Connections(ctx, a)
	if err != nil {
		return err
	}
	for _, c := range connections {
		if c.ID != op.Command.Connection {
			continue
		}
		if !c.Enabled || c.Generation != op.Generation {
			return device.ErrCalendarSuperseded
		}
		switch err := e.authority(ctx, a, op.Frozen.TrustEpoch, c, true); {
		case err == nil:
			return nil
		case errors.Is(err, calendar.ErrConflict), errors.Is(err, calendar.ErrTrustChanged), errors.Is(err, calendar.ErrRemapRequired):
			return device.ErrCalendarSuperseded
		default:
			return err
		}
	}
	return device.ErrCalendarSuperseded
}

// reconcileQueued settles queued deliveries against the outbox (at start, and on every pass: a hook can be lost
// to a reset or a crash). A row that ended settles its step; a row that isn't there while the mail store holds no
// carry-over makes the step uncertain (whether it went out can't be known; it's never sent again).
func (e *Engine) reconcileQueued(ctx context.Context, inst *instance) (settled int) {
	var outbox Outbox
	if e.cfg.Outbox != nil {
		outbox = e.cfg.Outbox()
	}
	if outbox == nil {
		return 0
	}
	inst.queuedMu.Lock()
	defer inst.queuedMu.Unlock()
	queued, err := inst.store.QueuedDeliveries(ctx, 200, inst.queuedAfter)
	if err != nil {
		e.log("calendar queued deliveries: " + err.Error())
		return 0
	}
	if len(queued) == 0 {
		inst.queuedAfter = calendarsqlite.QueuedDelivery{}
	}
	for _, q := range queued {
		if ctx.Err() != nil {
			return settled
		}
		// Advance even when this row cannot settle yet: it must not starve later outcomes.
		inst.queuedAfter = q
		accountID, ok := e.deviceAccount(q.Account)
		if !ok || q.SubmissionID == "" {
			continue
		}
		out, found, err := outbox.PreparedMIMEState(ctx, q.SubmissionID)
		if err != nil {
			continue
		}
		outcome := queuedOutcome(out)
		if !found {
			if e.cfg.OutboxHeld != nil && e.cfg.OutboxHeld() {
				continue
			}
			outcome = calendar.QueuedOutcome{State: "uncertain", Code: "acceptance_unknown", SentCopy: "unknown"}
		}
		if outcome.State == calendar.StepQueued {
			continue
		}
		if err := inst.worker.SettleQueued(ctx, q.Account, q.OperationID, outcome); err == nil {
			settled++
			e.changed(accountID, ScopeReceipts, q.OperationID)
		}
	}
	return settled
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ReadOnly is a reader core's view of its read-only calendar handle: the window read's projection is published by
// the writer, never by a reader (a reader's write would fail), so PublishProjection is a no-op here.
func ReadOnly(store Store) Store { return readOnlyStore{store} }

type readOnlyStore struct{ Store }

func (readOnlyStore) PublishProjection(context.Context, identity.AccountID, calendar.ConnectionID, uint64, calendar.CalendarID, string, *calendar.Batch, time.Time, []calendar.Event) error {
	return nil
}

// WindowResources forwards the store's windowed selection (calendar.WindowResourceStore), so a reader's window read
// doesn't fall back to the calendar's every resource.
func (s readOnlyStore) WindowResources(ctx context.Context, a identity.AccountID, ids []calendar.CalendarID, w calendar.Window) ([]calendar.Resource, error) {
	if windowed, ok := s.Store.(calendar.WindowResourceStore); ok {
		return windowed.WindowResources(ctx, a, ids, w)
	}
	return s.Store.Resources(ctx, a, ids)
}

// OperationReceipts forwards the store's batch receipt read (calendar.ReceiptStore); without it, nothing is batched and
// Receipts reads each operation.
func (s readOnlyStore) OperationReceipts(ctx context.Context, a identity.AccountID, ids []string) (map[string]calendar.OperationRecord, error) {
	if batch, ok := s.Store.(calendar.ReceiptStore); ok {
		return batch.OperationReceipts(ctx, a, ids)
	}
	return nil, nil
}

// ResolveInvitations forwards the store's batch resolution (calendar.InvitationBatchIndexStore), or resolves one by one.
func (s readOnlyStore) ResolveInvitations(ctx context.Context, a identity.AccountID, connection calendar.ConnectionID, invitations []calendar.Invitation) ([]calendar.InvitationMatch, []error, error) {
	if batch, ok := s.Store.(calendar.InvitationBatchIndexStore); ok {
		return batch.ResolveInvitations(ctx, a, connection, invitations)
	}
	index, ok := s.Store.(calendar.InvitationIndexStore)
	if !ok {
		return nil, nil, calendar.ErrInvalid
	}
	matches, errs := make([]calendar.InvitationMatch, len(invitations)), make([]error, len(invitations))
	for i, v := range invitations {
		matches[i], errs[i] = index.ResolveInvitation(ctx, a, connection, v)
	}
	return matches, errs, nil
}

// ReadVersion forwards the store's (calendar.VersionedStore): a reader's follows its writer's commits.
func (s readOnlyStore) ReadVersion() (uint64, bool) {
	if versioned, ok := s.Store.(calendar.VersionedStore); ok {
		return versioned.ReadVersion()
	}
	return 0, false
}

// WasReset is false: a reader never starts the file over.
func (readOnlyStore) WasReset() bool { return false }

// The discovery markers (calendar.InvitationDiscoveryStore) are not part of Store, so the wrapper must name them, or a
// reader's Peek would never see a settled marker and would list every message without calendar leaves as work (P7-u3:
// that list is ingestPending, which the app forwards). A reader only reads them (Peek); the writes are the store's own,
// which refuse on a read-only handle.
var _ calendar.InvitationDiscoveryStore = readOnlyStore{}

func (s readOnlyStore) InvitationDiscovery(ctx context.Context, a identity.AccountID, id string) (calendar.InvitationDiscovery, error) {
	if markers, ok := s.Store.(calendar.InvitationDiscoveryStore); ok {
		return markers.InvitationDiscovery(ctx, a, id)
	}
	return calendar.InvitationDiscovery{}, nil
}

func (s readOnlyStore) RecordInvitationAttempt(ctx context.Context, a identity.AccountID, id string) error {
	if markers, ok := s.Store.(calendar.InvitationDiscoveryStore); ok {
		return markers.RecordInvitationAttempt(ctx, a, id)
	}
	return calendar.ErrInvalid
}

func (s readOnlyStore) RecordInvitationDiscovered(ctx context.Context, a identity.AccountID, id string, parts []mail.CalendarPart) error {
	if markers, ok := s.Store.(calendar.InvitationDiscoveryStore); ok {
		return markers.RecordInvitationDiscovered(ctx, a, id, parts)
	}
	return calendar.ErrInvalid
}

// The settlement reads (calendar.InvitationSettlementStore) are not part of Store either: without them a reader's Peek
// would take every stored invitation as settled, and never list one whose verified addresses changed or whose leaf is
// missing for the writer to ingest again (G5). A reader records nothing.
var _ calendar.InvitationSettlementStore = readOnlyStore{}

func (s readOnlyStore) InvitationIdentity(ctx context.Context, a identity.AccountID) (string, error) {
	if settlement, ok := s.Store.(calendar.InvitationSettlementStore); ok {
		return settlement.InvitationIdentity(ctx, a)
	}
	return "", nil
}

func (s readOnlyStore) UnsettledInvitationMessages(ctx context.Context, a identity.AccountID, ids []string, current string) (map[string]bool, error) {
	if settlement, ok := s.Store.(calendar.InvitationSettlementStore); ok {
		return settlement.UnsettledInvitationMessages(ctx, a, ids, current)
	}
	return nil, nil
}

func (readOnlyStore) RecordInvitationIngest(context.Context, identity.AccountID, string, string) error {
	return calendar.ErrInvalid
}
