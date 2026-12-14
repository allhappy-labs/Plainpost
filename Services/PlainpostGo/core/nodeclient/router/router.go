// Package router is the core's MailIntentRouter (Spec A phase 6, plan decisions 4 and 5; P6-r1): it routes a
// Node-backed account's mail changes to its Sync Node or, in fallback, Direct to the provider through the device
// engine. Every change is journaled before any network call (mail_intent_journal, core/store/sqlite's journal ops),
// and the journal is the admitted-work guard: once a change may have left toward the Node it is never dispatched
// Direct or re-encoded; it settles by replaying its exact signed bytes.
//
// A pure Direct account is a router account whose route is always Direct (client-runtime design §2.2, slice A2;
// direct_account.go): its change is journaled and shown before any provider call, leaves after its undo window, and is
// cancelled or inverted from one undo stack (undo_entries).
//
// It ports Sources/PlainpostNodeMailMode/MailIntentRouter.swift (router-v1 pins it, Protocol/node-client-v1). One
// router runs per writer core; both apps run the same code (decision 4) and differ only by Config. P6-r2 adds the
// send paths (send, the archive batch, approved delivery, scheduled jobs) on top of this core.
//
// The router's ports:
//   - Sessions: the reachable Node client for an account (the supervisor's, P6-fb/P6-h0), with the session's Send
//     and ReconcilePending kept apart (router-v1's description);
//   - Direct: the provider writes of the Direct route (EngineDirect over core/engine/device in production);
//   - Grants: mayFallBack, "the account has a mail-scoped provider grant" (decision 5);
//   - the store (*sqlite.DB) and the injected clock.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Outcome is what the caller learns about one change (Swift's MailIntentDispatchOutcome).
type Outcome string

const (
	// OutcomeConfirmed: the Node applied it, or the Direct provider write succeeded.
	OutcomeConfirmed Outcome = "confirmed"
	// OutcomeWaitingForNode: the Node admitted it and hasn't finished, or it is still unrouted (`pending`).
	OutcomeWaitingForNode Outcome = "waitingForNode"
	// OutcomeUncertain: it may have taken effect; never resent automatically.
	OutcomeUncertain Outcome = "uncertain"
	// OutcomeFailed: an authoritative refusal before any provider effect (Failure says why).
	OutcomeFailed Outcome = "failed"
	// OutcomeCancelled: undone before it left (its undo window); nothing reached the provider.
	OutcomeCancelled Outcome = "cancelled"
	// OutcomeWithdrawn: ended without effect and without an error to show (the message is gone everywhere).
	OutcomeWithdrawn Outcome = "withdrawn"
)

// Dispatch is one routed intent after dispatch (Swift's MailIntentDispatch).
type Dispatch struct {
	OperationID string
	Route       *sqlite.MailIntentRoute
	State       sqlite.MailIntentState
	Outcome     Outcome
	// Failure is a failed outcome's message (the copy the user reads).
	Failure string
	// Detail says why a row waits, when it does ("Plainpost couldn't reach your mail server. It will retry.").
	Detail string
	// SavedRevision is a Node draft save's revision once filed (its expected revision + 2), for a scheduled send.
	SavedRevision string
	// SavedDigest is the content digest the save put on the Node (NodeMailMutationEncoder.pinAfterSave's), with
	// SavedRevision the pin a scheduled send names; "" when unknown.
	SavedDigest string
	// Direct is what the provider did for a Direct write this dispatch made and the provider confirmed (a delete's
	// outcome and Trash folder, a send's Sent copy); nil for every other dispatch, and when the Direct route doesn't
	// report (DirectReporting).
	Direct *DirectEffect
	// UndoEntryID is the undo entry the change made (IntentOptions.Undo), "" for none.
	UndoEntryID string
	// DraftConflict is a failed draft save's revision conflict (the Node's draft moved on since the revision the save
	// expected; Current is the Node's revision, 0 when unknown): RebaseDraft at Current is "keep mine". nil otherwise.
	DraftConflict *sqlite.DraftRevisionConflict
}

// The router's errors (Swift's MailIntentRouterError, router-v1's error names).
var (
	// ErrNotNodeBacked: a Direct account never reaches the router or the journal.
	ErrNotNodeBacked = errors.New("notNodeBacked")
	// ErrInvalidIntent: a malformed change (a move without a folder, a folder on a flag).
	ErrInvalidIntent = errors.New("invalidIntent")
	// ErrSendInProgress: a send of this draft is already queued, in flight or done.
	ErrSendInProgress = errors.New("sendInProgress")
	// ErrMessageNotFound: no message has the ID.
	ErrMessageNotFound = errors.New("notFound")
)

// The timing and limits router-v1's constants case pins (MailIntentRouter.swift:142–179).
const (
	QueuedSendLifetime     = time.Hour
	HeadStallPassLimit     = 5
	HeadStallWindow        = 600 * time.Second
	DefaultPendingSaves    = 3
	DirectDeferralLimit    = 10
	DirectDeferralWindow   = 1800 * time.Second
	DirectDeferralRestart  = 600 * time.Second
	DirectDeferralMaxAge   = 86400 * time.Second
	pendingSaveReplayPause = time.Second
)

// DirectDeferralBackoff is the back-off before attempt+1 of a transiently deferred row: 30 s doubling to 300 s.
func DirectDeferralBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	backoff := 30 * time.Second
	for i := 1; i < attempt && backoff < 300*time.Second; i++ {
		backoff *= 2
	}
	return min(backoff, 300*time.Second)
}

// Policy is the shell's reachability policy (NodeClientConfig.policy). The router behaves the same under both
// (decision 4: the iPhone's fallback drafts, flag, unflag and move go to the provider as the Mac's do); it is kept
// for the hosts' config and the vectors.
type Policy string

const (
	PolicyProduction Policy = "production"
	PolicyDevice     Policy = "device"
)

// NodeClient is the router's Node port for one account: the encoder's session (catalog read, signing, Send) plus
// the session's retained answer. Send puts a request on the wire. ReconcilePending returns, once, the answer to
// the last request whose answer was lost after dispatch (as of dispatch, whatever the Node's health or later
// state); it is not a request. nil, nil: nothing retained. An error: the retained request couldn't be settled now.
type NodeClient interface {
	wire.Session
	ReconcilePending(ctx context.Context) (*nodeclient.Response, error)
}

// Sessions hands out the reachable client of an account's Node (the supervisor's reachable client). ok is false
// while the Node is unreachable or the client isn't running: Node-mode changes then stay pending.
type Sessions interface {
	Client(ctx context.Context, account, nodeID string) (client NodeClient, ok bool)
}

// Grants answers mayFallBack (decision 5): whether the account holds a mail-scoped provider grant on this device.
// A missing calendar scope never matters.
type Grants interface {
	MayFallBack(ctx context.Context, account string) (bool, error)
}

// Wording names the Node in the router's copy (PlainpostNodeWording.process).
type Wording struct{ Hosted bool }

func (w Wording) theName() string {
	if w.Hosted {
		return "Plainpost Sync"
	}
	return "your server"
}

func (w Wording) theNameCapitalized() string {
	if w.Hosted {
		return "Plainpost Sync"
	}
	return "Your server"
}

func (w Wording) refused() string {
	if w.Hosted {
		return "Plainpost Sync didn’t make this change. Try again later."
	}
	return "Your server didn’t make this change. Try again; if it keeps happening, update your server."
}

func (w Wording) unsynced() string { return "Message isn't synced with " + w.theName() + " yet." }
func (w Wording) waitingForMirror() string {
	return "Waiting for this message to sync with " + w.theName() + "."
}

const (
	waitingForEarlierChange = "Waiting for an earlier change to this message."
	draftChangedMessage     = "The draft changed after it was sent. Review it and send it again."
	cantBeSentMessage       = "This change can't be sent."
	identityChangedMessage  = "This message changed on the server. Try again after the next sync."
)

// DeferralMessage is DirectDeferralReason.message.
func DeferralMessage(reason sqlite.DirectDeferralReason) string {
	switch reason {
	case sqlite.DeferralSignInRefusedForNow:
		return "Your mail server refused sign-in for now."
	case sqlite.DeferralGoogleUnreachable:
		return "Plainpost couldn't reach Google to sign in."
	}
	return "Plainpost couldn't reach your mail server."
}

// Config builds a Router.
type Config struct {
	Store  *sqlite.DB
	Direct Direct
	Clock  nodeclient.Clock
	// OpenedAt is the writer core's open time: the restart recovery's cutoff (router-v1: once per process, at
	// core open, never per NodeClientStart).
	OpenedAt time.Time
	// Grants answers mayFallBack; nil: every account may.
	Grants Grants
	// Facts is the host's app-DB facts (nodeHostFacts), read right before each Direct draft append for the
	// account's drafts mailbox; nil: the account's own \Drafts folder.
	Facts   nodeclient.HostFacts
	Wording Wording
	Policy  Policy
	// Backoff overrides DirectDeferralBackoff (tests: zero).
	Backoff func(attempt int) time.Duration
	// PendingSaveReplays is how often a Node draft save answered pending is posted again (DefaultPendingSaves
	// when negative is not given: 0 means none).
	PendingSaveReplays *int
	// Sleep waits between a pending draft save's replays (nil: Clock's timer).
	Sleep func(ctx context.Context, d time.Duration) error
	// Changed is told after every journal write the UI shows (Swift's MailStoreChangeSignal .mailbox); the store's
	// change log already records it, so it may be nil.
	Changed func()
	// Wake asks the host for a DispatchPending of account at (a change's undo window ends, a back-off is over); nil:
	// the host drives the passes itself (the vectors, the Node supervisor).
	Wake func(account string, at time.Time)
	// Ended is told when a pass (DispatchPending: an undo window or a back-off ended, a restart's verification read)
	// ends a change outside the request that made it, with what that request would have answered (client-runtime
	// A4, core-api-v1's MailIntentEnded); nil: nobody listens. It runs on the pass's goroutine and must not block.
	Ended func(account string, d Dispatch)
	// Scheduler is this device's job runner, for the device route of routed scheduling (schedule_route.go); nil:
	// a device job answers ErrNoDeviceScheduler.
	Scheduler DeviceScheduler
	// DeviceJobs are the device job kinds the platform declared at core open (Config.deviceJobs): the routing table
	// sends a Direct account's Send Later and follow-ups to the device only for a kind listed here.
	DeviceJobs []string
	// BulkMinimum overrides BulkIntentMinimum (the vectors' small batches); 0: BulkIntentMinimum.
	BulkMinimum int
}

// Router is one writer core's MailIntentRouter. Its methods are safe for concurrent use; like the Swift actor,
// a second caller for a row someone is working on only reports it.
type Router struct {
	cfg     Config
	backoff func(int) time.Duration
	replays int

	mu       sync.Mutex
	sessions Sessions
	vault    bool
	// recovered: restart recovery ran (once per process; a failed write runs it again next time).
	recovered bool
	// rowsInFlight are the operation IDs being dispatched or settled right now.
	rowsInFlight map[string]bool
	// targetHolders are targets ("message:…", "draft:…") whose change began here with no recorded outcome.
	targetHolders map[string]string
	// nodeAnswers: Node rows the Node definitely answered in this process (true while it holds them pending).
	nodeAnswers map[string]bool
	// inflightSaves are the exact draft-save bytes this process posted, by operation ID (process memory only).
	inflightSaves map[string][]byte
	// appliedSaves are sends whose save applied but whose own operation isn't stored yet: the revision to sign
	// the send at (also journaled; process memory only).
	appliedSaves map[string]string
	headStalls   map[string]headStall
	// sendJournal serialises a send's in-flight check with its journal write (journalAndDispatch).
	sendJournal sync.Mutex
	// strandedFailures are Direct rows whose failure after their deferrals couldn't be written.
	strandedFailures map[string]stranded
	// schedule is the routed scheduling's memory (schedule_route.go), under mu.
	schedule scheduleState
}

type headStall struct {
	passes int
	since  time.Time
}

type stranded struct {
	account string
	reason  sqlite.DirectDeferralReason
}

// New is a router over cfg. Nothing runs until a change, a drain or a settle; Attach hands it the Node clients.
func New(cfg Config) *Router {
	r := &Router{cfg: cfg, vault: true, rowsInFlight: map[string]bool{}, targetHolders: map[string]string{},
		nodeAnswers: map[string]bool{}, inflightSaves: map[string][]byte{}, appliedSaves: map[string]string{}, headStalls: map[string]headStall{},
		strandedFailures: map[string]stranded{}, schedule: newScheduleState()}
	r.backoff = cfg.Backoff
	if r.backoff == nil {
		r.backoff = DirectDeferralBackoff
	}
	r.replays = DefaultPendingSaves
	if cfg.PendingSaveReplays != nil {
		r.replays = max(0, *cfg.PendingSaveReplays)
	}
	if cfg.Policy == "" {
		r.cfg.Policy = PolicyProduction
	}
	return r
}

// Attach hands the router its Node clients (the supervisor's); until then every Node-mode change waits. A client
// stopped and started again in this process attaches again; recovery doesn't run again (router-v1).
func (r *Router) Attach(sessions Sessions) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions = sessions
}

// Detach drops the Node clients (NodeClientStop): Node-mode changes wait until the next Attach.
func (r *Router) Detach() { r.Attach(nil) }

// SetVaultOpen is NodeClientSetVaultOpen's mayDispatch for the Direct route: while false (the vault locked or a
// lockdown in progress) a Direct change stays pending. Opening it wakes a pure Direct account's held changes: no Node
// client's pass would pick them up, so they waited for the next launch, a read showing unread until then.
func (r *Router) SetVaultOpen(open bool) {
	r.mu.Lock()
	opened := open && !r.vault
	r.vault = open
	r.mu.Unlock()
	if opened {
		r.ResumeDirect(context.Background())
	}
}

func (r *Router) now() time.Time   { return r.cfg.Clock.Now() }
func (r *Router) seconds() float64 { return sqlite.TimeSeconds(r.now()) }

func (r *Router) client(ctx context.Context, account, nodeID string) (NodeClient, bool) {
	r.mu.Lock()
	sessions := r.sessions
	r.mu.Unlock()
	if sessions == nil {
		return nil, false
	}
	return sessions.Client(ctx, account, nodeID)
}

func (r *Router) changed() {
	if r.cfg.Changed != nil {
		r.cfg.Changed()
	}
}

// claimRow is single flight per row; false: someone else is working on it.
func (r *Router) claimRow(operationID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rowsInFlight[operationID] {
		return false
	}
	r.rowsInFlight[operationID] = true
	return true
}

func (r *Router) releaseRow(operationID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rowsInFlight, operationID)
}

func (r *Router) holding(operationID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rowsInFlight[operationID]
}

// IsHolding is true while this router is dispatching or settling the row.
func (r *Router) IsHolding(operationID string) bool { return r.holding(operationID) }

// apply runs one journal-family op (or another family's) and decodes its result.
func (r *Router) apply(ctx context.Context, family sqlite.OpFamily, op any, out any) error {
	raw, err := json.Marshal(op)
	if err != nil {
		return err
	}
	results, err := r.cfg.Store.ApplyOps(ctx, family, []json.RawMessage{raw}, r.now)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(results[0], out)
}

// journalOp is a journal op with its kind tag.
func journalOp(kind string, op any) map[string]any {
	encoded, _ := json.Marshal(op)
	fields := map[string]any{}
	_ = json.Unmarshal(encoded, &fields)
	fields["kind"] = kind
	return fields
}

func (r *Router) applyRecord(ctx context.Context, kind string, op any) (sqlite.MailIntentRecord, error) {
	var result sqlite.MailIntentResult
	if err := r.apply(ctx, sqlite.FamilyJournal, journalOp(kind, op), &result); err != nil {
		return sqlite.MailIntentRecord{}, err
	}
	return result.Record, nil
}

func isRefusal(err error, refusal sqlite.Refusal) bool {
	got, ok := sqlite.AsRefusal(err)
	return ok && got == refusal
}

// describe is Swift's describe(_:): a row's dispatch as its state says.
func (r *Router) describe(record sqlite.MailIntentRecord) Dispatch {
	d := Dispatch{OperationID: record.OperationID, Route: record.Route, State: record.State}
	switch record.State {
	case sqlite.MailIntentPending, sqlite.MailIntentAdmitted:
		d.Outcome = OutcomeWaitingForNode
	case sqlite.MailIntentDispatching:
		d.Outcome = OutcomeUncertain
		if record.Route != nil && *record.Route == sqlite.MailIntentRouteNode {
			d.Outcome = OutcomeWaitingForNode
		}
	case sqlite.MailIntentConfirmed:
		d.Outcome = OutcomeConfirmed
	case sqlite.MailIntentFailed:
		d.Outcome = OutcomeFailed
		d.Failure = r.cfg.Wording.refused()
		if record.DeferralReason != nil {
			d.Failure = DeferralMessage(*record.DeferralReason) + " Nothing was sent."
		}
		if record.Withdrawal != nil {
			d.Failure = ""
			d.Outcome = OutcomeWithdrawn
			if *record.Withdrawal == sqlite.WithdrawalCancelled {
				d.Outcome = OutcomeCancelled
			}
		}
	default:
		d.Outcome = OutcomeUncertain
	}
	return d
}

func (r *Router) describeCurrent(ctx context.Context, record sqlite.MailIntentRecord) Dispatch {
	if current, err := r.cfg.Store.MailIntent(ctx, record.OperationID); err == nil && current != nil {
		return r.describe(*current)
	}
	return r.describe(record)
}

func (r *Router) waiting(record sqlite.MailIntentRecord, detail string) Dispatch {
	d := r.describe(record)
	d.Detail = detail
	return d
}

func (r *Router) markReported(ctx context.Context, operationID string) {
	_ = r.apply(ctx, sqlite.FamilyJournal, journalOp("MarkMailIntentReported", sqlite.MarkMailIntentReportedOp{OperationID: operationID}), nil)
}

func terminal(state sqlite.MailIntentState) bool {
	switch state {
	case sqlite.MailIntentConfirmed, sqlite.MailIntentFailed, sqlite.MailIntentUnconfirmed, sqlite.MailIntentUnconfirmedAfterRemoval:
		return true
	}
	return false
}

func errorf(format string, args ...any) error { return fmt.Errorf("router: "+format, args...) }
