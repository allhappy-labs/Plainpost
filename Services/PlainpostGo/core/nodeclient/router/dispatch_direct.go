package router

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The Direct route (decision 5): in fallback the router writes to the provider through the device engine, in
// process, on both apps: message changes (flag, unflag and move included) and draft saves appended to the
// provider's drafts mailbox over IMAP (owner decision 8), and sends through the device outbox (P6-r2).

// Direct is the provider writes of the Direct route. An implementation returns *DirectRefusal only for a failure
// that provably happened before the provider could act, *DirectDeferral for a provably pre-effect reason not to
// write now; any other error is ambiguous and the row is never recorded failed for it.
type Direct interface {
	// Perform is one message change; folder is a move's folder or an archive's destination. generation is the
	// account's source generation the router read before routing the row Direct (P6-e, decision 7): the write is
	// refused (a passing deferral) unless the account's source is still at it, so a flip to the Node and back
	// between the router's read and the write never lands a write decided under the old source.
	Perform(ctx context.Context, account string, kind sqlite.MailIntentKind, messageID string, folder *string, generation int64) error
	// SaveDraft appends the stored draft to mailbox ("" is the account's drafts folder), fenced as Perform.
	SaveDraft(ctx context.Context, draft sqlite.DraftRecord, mailbox string, generation int64) error
	// Send delivers the stored draft only while its content still has approvedHash (a changed draft is refused
	// before any provider effect), fenced as Perform. It sends at most once (the device outbox's DirectSendIntent).
	Send(ctx context.Context, draft sqlite.DraftRecord, approvedHash string, generation int64) error
}

// DirectEffect is what a confirmed Direct write did at the provider, as the device engine reported it, so the caller's
// reply can say it (the Swift route's LocalDraftDeliveryResult and delete outcome).
type DirectEffect struct {
	// MailboxPath is where the message is now (an archive, a move, a delete moved to Trash); "" when not reported.
	MailboxPath string
	// DeleteOutcome is a delete's device.Delete* raw value ("" for other kinds).
	DeleteOutcome string
	// SentMessageID is a send's local Sent copy; RemoteSentCopyAppended whether its copy reached the provider's Sent
	// folder (nil for other kinds).
	SentMessageID          string
	RemoteSentCopyAppended *bool
	// Destination is a Direct account placement's new provider copy (COPYUID), nil when the provider named none.
	Destination *sqlite.StableMessageKey
}

// DirectReporting is a Direct route that also reports what the provider did (EngineDirect). A Direct without it
// reports nothing: the dispatch's Direct stays nil.
type DirectReporting interface {
	PerformReporting(ctx context.Context, account string, kind sqlite.MailIntentKind, messageID string, folder *string, generation int64) (DirectEffect, error)
	SendReporting(ctx context.Context, draft sqlite.DraftRecord, approvedHash string, generation int64) (DirectEffect, error)
}

// DirectRefusal is a Direct write refused before any provider effect (DirectMailDispatchRefusal).
type DirectRefusal struct {
	Message string
	// DraftConflict is a draft save refused by its revision (a newer copy in the provider's Drafts, or its copy
	// gone): the dispatch carries it.
	DraftConflict *sqlite.DraftRevisionConflict
}

func (e *DirectRefusal) Error() string { return "router: direct refusal: " + e.Message }

// DirectDeferral is a Direct write that provably never reached the provider (DirectMailDispatchDeferral): the row
// returns to pending. A transient one (Code set: the server unreachable, sign-in refused for now) is retried
// with back-off and fails after DirectDeferralLimit attempts or DirectDeferralWindow; a passing one (the vault
// locked, the account back on its Node) does none of that.
type DirectDeferral struct {
	Reason string
	Code   *sqlite.DirectDeferralReason
}

func (e *DirectDeferral) Error() string { return "router: direct deferral: " + e.Reason }

// TransientDeferral is a transient deferral worded as its code.
func TransientDeferral(code sqlite.DirectDeferralReason) *DirectDeferral {
	return &DirectDeferral{Reason: DeferralMessage(code), Code: &code}
}

// dispatchDirect is Swift's dispatchDirect.
func (r *Router) dispatchDirect(ctx context.Context, record sqlite.MailIntentRecord, draft *sqlite.DraftRecord, source sqlite.AccountMailSource) (dispatchResult, error) {
	if !(record.State == sqlite.MailIntentPending && record.Route == nil && record.Kind != sqlite.MailIntentCredentialPush) {
		return result(r.describe(record)), nil
	}
	var payload *sqlite.DraftRecord
	switch record.Kind {
	case sqlite.MailIntentSaveDraft:
		loaded, err := r.draftFor(ctx, record, draft)
		if err != nil {
			return dispatchResult{}, err
		}
		payload = &loaded
	case sqlite.MailIntentSend:
		loaded, err := r.approvedDraft(ctx, record)
		if err != nil {
			return dispatchResult{}, err
		}
		payload = &loaded
	}
	// The vault gate and mayFallBack, read right before the route is fixed: a lock during a drain leaves the
	// remaining rows pending, and an account without a mail-scoped grant on this device never writes Direct.
	r.mu.Lock()
	vault := r.vault
	r.mu.Unlock()
	if !vault || ctx.Err() != nil {
		return result(r.describe(record)), nil
	}
	if r.cfg.Grants != nil {
		may, err := r.cfg.Grants.MayFallBack(ctx, record.AccountID)
		if err != nil || !may {
			return result(r.describe(record)), nil
		}
	}
	if waiting, err := r.waitsForEarlierChange(ctx, record, sqlite.MailIntentRouteDirect, source); err != nil || waiting != nil {
		if err != nil {
			return dispatchResult{}, err
		}
		return *waiting, nil
	}
	begun, ok, err := r.begin(ctx, record, sqlite.MailIntentRouteDirect, nil, nil, nil)
	if err != nil {
		return dispatchResult{}, err
	}
	if !ok {
		return result(r.describeCurrent(ctx, record)), nil
	}
	// Shown early while it waited for the Node: the provider acts on the real copies. A deferral shows it again.
	wasShown := r.restoreQueuedForDirect(ctx, begun.OperationID)
	var before []sqlite.StableMessageKey
	if begun.MessageID != nil {
		before, _ = r.cfg.Store.MessageMailboxKeys(ctx, *begun.MessageID)
	}
	var writeErr error
	var effect *DirectEffect
	reporting, reports := r.cfg.Direct.(DirectReporting)
	switch begun.Kind {
	case sqlite.MailIntentSaveDraft:
		writeErr = r.cfg.Direct.SaveDraft(ctx, *payload, r.draftsMailbox(ctx, begun.AccountID), source.Generation)
	case sqlite.MailIntentSend:
		switch {
		case begun.ContentHash == nil:
			writeErr = &DirectRefusal{Message: cantBeSentMessage}
		case reports:
			var reported DirectEffect
			reported, writeErr = reporting.SendReporting(ctx, *payload, *begun.ContentHash, source.Generation)
			effect = &reported
		default:
			writeErr = r.cfg.Direct.Send(ctx, *payload, *begun.ContentHash, source.Generation)
		}
	default:
		switch {
		case begun.MessageID == nil:
			writeErr = &DirectRefusal{Message: cantBeSentMessage}
		case reports:
			var reported DirectEffect
			reported, writeErr = reporting.PerformReporting(ctx, begun.AccountID, begun.Kind, *begun.MessageID, begun.ArchiveMailbox, source.Generation)
			effect = &reported
		default:
			writeErr = r.cfg.Direct.Perform(ctx, begun.AccountID, begun.Kind, *begun.MessageID, begun.ArchiveMailbox, source.Generation)
		}
	}
	var deferral *DirectDeferral
	var refusal *DirectRefusal
	switch {
	case writeErr == nil:
		confirmed := r.recordOutcome(ctx, begun, sqlite.MailIntentConfirmed, OutcomeConfirmed, "", before)
		if confirmed.Outcome == OutcomeConfirmed {
			confirmed.Direct = effect
		}
		return result(confirmed), nil
	case errors.As(writeErr, &deferral):
		return r.deferDirect(ctx, begun, deferral, wasShown), nil
	case errors.As(writeErr, &refusal):
		failed := r.recordOutcome(ctx, begun, sqlite.MailIntentFailed, OutcomeFailed, refusal.Message, nil)
		if failed.Outcome == OutcomeFailed {
			failed.DraftConflict = refusal.DraftConflict
		}
		return result(failed), nil
	}
	// The provider may have acted: `dispatching(direct)` stays, never resent.
	route := sqlite.MailIntentRouteDirect
	return result(Dispatch{OperationID: begun.OperationID, Route: &route, State: sqlite.MailIntentDispatching, Outcome: OutcomeUncertain}), nil
}

// deferDirect returns a provably pre-effect Direct write to pending; a transient one counts toward its run and
// fails the row past the bounds.
func (r *Router) deferDirect(ctx context.Context, begun sqlite.MailIntentRecord, deferral *DirectDeferral, wasShown bool) dispatchResult {
	var run *sqlite.TransientDirectDeferral
	if deferral.Code != nil {
		at := r.now()
		atSeconds := sqlite.TimeSeconds(at)
		// A long gap between when the row was due and this attempt (sleep, a locked vault, node mode) starts a new
		// run.
		continuing := begun.DeferralDueAt != nil && atSeconds-*begun.DeferralDueAt <= DirectDeferralRestart.Seconds()
		attempts := int64(1)
		started := atSeconds
		if continuing {
			attempts = begun.DeferralCount + 1
			if begun.FirstDeferredAt != nil {
				started = *begun.FirstDeferredAt
			}
		}
		if attempts >= DirectDeferralLimit || atSeconds-started >= DirectDeferralWindow.Seconds() ||
			atSeconds-begun.CreatedAt >= DirectDeferralMaxAge.Seconds() {
			return result(r.failAfterDeferrals(ctx, begun, *deferral.Code, attempts, started, atSeconds))
		}
		run = &sqlite.TransientDirectDeferral{Reason: *deferral.Code, Attempts: attempts, StartedAt: started,
			NextAttemptAt: atSeconds + r.backoff(int(attempts)).Seconds()}
	}
	deferred, err := r.applyRecord(ctx, "DeferDirectMailIntent", sqlite.DeferDirectMailIntentOp{OperationID: begun.OperationID, Now: r.seconds(), Transient: run})
	if err != nil {
		route := sqlite.MailIntentRouteDirect
		return result(Dispatch{OperationID: begun.OperationID, Route: &route, State: sqlite.MailIntentDispatching, Outcome: OutcomeUncertain})
	}
	r.changed()
	if wasShown && deferred.MessageID != nil {
		r.showQueued(ctx, deferred)
	}
	detail := deferral.Reason
	if deferral.Code != nil {
		detail += " It will retry."
	}
	d := r.describe(deferred)
	d.Detail = detail
	return result(d)
}

// failAfterDeferrals fails a row deferred too often or too long (nothing was sent), keeping its reason. If that
// write fails, the row goes back to pending at its limit; if that fails too, the next drain fails it.
func (r *Router) failAfterDeferrals(ctx context.Context, record sqlite.MailIntentRecord, reason sqlite.DirectDeferralReason,
	attempts int64, started, at float64) Dispatch {
	failed, err := r.applyRecord(ctx, "FailDeferredDirectMailIntent", sqlite.FailDeferredDirectMailIntentOp{OperationID: record.OperationID, Reason: reason, Now: r.seconds()})
	if err == nil {
		r.changed()
		r.withdrawSeenChange(ctx, failed)
		return Dispatch{OperationID: failed.OperationID, Route: failed.Route, State: failed.State, Outcome: OutcomeFailed,
			Failure: DeferralMessage(reason) + " Nothing was sent."}
	}
	run := &sqlite.TransientDirectDeferral{Reason: reason, Attempts: attempts, StartedAt: started, NextAttemptAt: at + r.backoff(int(attempts)).Seconds()}
	if deferred, err := r.applyRecord(ctx, "DeferDirectMailIntent", sqlite.DeferDirectMailIntentOp{OperationID: record.OperationID, Now: r.seconds(), Transient: run}); err == nil {
		r.changed()
		return r.waiting(deferred, DeferralMessage(reason)+" It will retry.")
	}
	r.mu.Lock()
	r.strandedFailures[record.OperationID] = stranded{account: record.AccountID, reason: reason}
	r.mu.Unlock()
	return r.describeCurrent(ctx, record)
}

// retryStrandedFailures fails the account's stranded rows now that the database may take the write.
func (r *Router) retryStrandedFailures(ctx context.Context, account string) {
	r.mu.Lock()
	pending := map[string]stranded{}
	for id, s := range r.strandedFailures {
		if s.account == account {
			pending[id] = s
		}
	}
	r.mu.Unlock()
	for id, s := range pending {
		failed, err := r.applyRecord(ctx, "FailDeferredDirectMailIntent", sqlite.FailDeferredDirectMailIntentOp{OperationID: id, Reason: s.reason, Now: r.seconds()})
		if err != nil && !isRefusal(err, sqlite.RefusalGenerationConflict) && !isRefusal(err, sqlite.RefusalMailIntentNotFound) {
			continue
		}
		r.mu.Lock()
		delete(r.strandedFailures, id)
		r.mu.Unlock()
		if err == nil {
			r.changed()
			r.withdrawSeenChange(ctx, failed)
		}
	}
}

// isBackingOff: a row whose next Direct attempt isn't due, while its account would dispatch it Direct.
func (r *Router) isBackingOff(ctx context.Context, record sqlite.MailIntentRecord) bool {
	if record.NextAttemptAt == nil || *record.NextAttemptAt <= r.seconds() {
		return false
	}
	source, err := r.cfg.Store.AccountMailSourceOf(ctx, record.AccountID)
	if err != nil {
		return true
	}
	return !source.IsNodeMode()
}

func (r *Router) draftsMailbox(ctx context.Context, account string) string {
	if r.cfg.Facts == nil {
		return ""
	}
	facts, err := r.cfg.Facts.NodeHostFacts(ctx, account)
	if err != nil {
		return ""
	}
	return facts.DraftsMailboxPath
}

// EngineDirect is the production Direct route: the device engine's actions and its draft append, with the
// engine's errors classified by core error code (decision 5) as DirectMailDispatchErrors does: a refusal the
// provider gave, or one before any provider effect, fails the row; a pre-effect network or temporary sign-in
// failure defers it; anything else is ambiguous.
type EngineDirect struct {
	Engine *device.Engine
	// Store is the writer core's store (the source generation a send re-checks).
	Store   *sqlite.DB
	Wording Wording
	// Facts is the host's app-DB facts: a send's Sent folder (nil: the cached \Sent folder).
	Facts nodeclient.HostFacts
}

var (
	_ Direct          = EngineDirect{}
	_ DirectReporting = EngineDirect{}
	_ DirectAccount   = EngineDirect{}
)

func deviceAction(kind sqlite.MailIntentKind) (device.Action, bool) {
	switch kind {
	case sqlite.MailIntentMarkRead:
		return device.ActionMarkRead, true
	case sqlite.MailIntentMarkUnread:
		return device.ActionMarkUnread, true
	case sqlite.MailIntentFlag:
		return device.ActionFlag, true
	case sqlite.MailIntentUnflag:
		return device.ActionUnflag, true
	case sqlite.MailIntentArchive:
		return device.ActionArchive, true
	case sqlite.MailIntentDelete:
		return device.ActionDelete, true
	case sqlite.MailIntentMove:
		return device.ActionMove, true
	}
	return "", false
}

// PerformAt is a pure Direct account's placement or star on its stored copy (the device engine's store-first
// action): the engine writes nothing; the router settles it with the copy the server named.
func (d EngineDirect) PerformAt(ctx context.Context, change DirectChange) (DirectEffect, error) {
	action, ok := deviceAction(change.Kind)
	if !ok {
		return DirectEffect{}, &DirectRefusal{Message: "This change can't be sent directly."}
	}
	at := sqlite.Membership{AccountID: change.Account, MailboxPath: change.At.MailboxPath, UIDValidity: change.At.UIDValidity, UID: change.At.UID,
		MessageID: change.MessageID}
	request := device.ActionRequest{AccountID: change.Account, MessageID: change.MessageID, Action: action,
		ExpectedSourceGeneration: change.Generation, At: &at, AtDuplicates: change.Duplicates}
	if change.Folder != nil {
		request.Destination = *change.Folder
	}
	performed, err := d.Engine.PerformAction(ctx, request)
	if err != nil {
		return DirectEffect{}, d.classifyStoreFirst(err)
	}
	effect := DirectEffect{MailboxPath: performed.MailboxPath, DeleteOutcome: performed.DeleteOutcome}
	if key := performed.DestinationKey; key != nil && performed.MailboxPath != "" {
		effect.Destination = &sqlite.StableMessageKey{AccountID: change.Account, MailboxPath: performed.MailboxPath, UIDValidity: key[0], UID: key[1]}
	}
	return effect, nil
}

// Locate is the verification read of a pure Direct account's change (the device engine's LocateMessage).
func (d EngineDirect) Locate(ctx context.Context, change DirectChange) (Placement, error) {
	action, _ := deviceAction(change.Kind)
	request := device.LocateRequest{AccountID: change.Account, MessageID: change.MessageID, Action: action, Source: change.At.MailboxPath}
	if change.Folder != nil {
		request.Destination = *change.Folder
	}
	if action == device.ActionFlag || action == device.ActionUnflag {
		// A star stays where it is: found in its folder it is still to be made; anywhere else it moved meanwhile.
		request.Destination = ""
	}
	where, key, err := d.Engine.LocateMessage(ctx, request)
	if err != nil {
		return Placement{}, d.classify(err)
	}
	placement := Placement{Where: where}
	if where == device.LocatedSource {
		at := change.At
		if key != nil {
			at.UIDValidity, at.UID = key[0], key[1]
		}
		placement.At = &at
	}
	return placement, nil
}

// classifyStoreFirst is classify for a store-first action: the copy gone, its folder's UIDVALIDITY changed and a
// missing destination folder are their own answers.
func (d EngineDirect) classifyStoreFirst(err error) error {
	var missing *device.FolderMissingError
	switch {
	case errors.Is(err, device.ErrMessageGone):
		return &DirectGone{}
	case errors.Is(err, sqlite.ErrMembershipChanged):
		return &DirectMembershipChanged{}
	case errors.As(err, &missing):
		return &DirectFolderMissing{Folder: missing.Folder}
	}
	return d.classify(err)
}

func (d EngineDirect) Perform(ctx context.Context, account string, kind sqlite.MailIntentKind, messageID string, folder *string, generation int64) error {
	_, err := d.PerformReporting(ctx, account, kind, messageID, folder, generation)
	return err
}

// PerformReporting is Perform with what the provider did (the device engine's ActionResult).
func (d EngineDirect) PerformReporting(ctx context.Context, account string, kind sqlite.MailIntentKind, messageID string, folder *string, generation int64) (DirectEffect, error) {
	request := device.ActionRequest{AccountID: account, MessageID: messageID, ExpectedSourceGeneration: &generation}
	switch kind {
	case sqlite.MailIntentMarkRead:
		request.Action = device.ActionMarkRead
	case sqlite.MailIntentMarkUnread:
		request.Action = device.ActionMarkUnread
	case sqlite.MailIntentFlag:
		request.Action = device.ActionFlag
	case sqlite.MailIntentUnflag:
		request.Action = device.ActionUnflag
	case sqlite.MailIntentArchive:
		request.Action = device.ActionArchive
	case sqlite.MailIntentDelete:
		request.Action = device.ActionDelete
	case sqlite.MailIntentMove:
		request.Action = device.ActionMove
	default:
		return DirectEffect{}, &DirectRefusal{Message: "This change can't be sent directly."}
	}
	if folder != nil {
		request.Destination = *folder
	}
	performed, err := d.Engine.PerformAction(ctx, request)
	if err != nil {
		return DirectEffect{}, d.classify(err)
	}
	return DirectEffect{MailboxPath: performed.MailboxPath, DeleteOutcome: performed.DeleteOutcome}, nil
}

func (d EngineDirect) SaveDraft(ctx context.Context, draft sqlite.DraftRecord, mailbox string, generation int64) error {
	_, err := d.Engine.SyncDraftToServer(ctx, device.DraftSync{DraftID: draft.ID, Mailbox: mailbox, ExpectedSourceGeneration: &generation})
	return d.classify(err)
}

// Send is the device outbox's SendDraft of the approved content. The source generation the router routed under is
// checked right before the send (a moved account defers it: nothing was sent).
//
// For P6-j: SendDraft gains expectedSourceGeneration; pass generation there so the check moves into the
// reservation's transaction (decision 13) and this read goes.
func (d EngineDirect) Send(ctx context.Context, draft sqlite.DraftRecord, approvedHash string, generation int64) error {
	_, err := d.SendReporting(ctx, draft, approvedHash, generation)
	return err
}

// SendReporting is Send with the Sent copy the device outbox recorded and whether its provider append ran.
func (d EngineDirect) SendReporting(ctx context.Context, draft sqlite.DraftRecord, approvedHash string, generation int64) (DirectEffect, error) {
	source, err := d.Store.AccountMailSourceOf(ctx, draft.AccountID)
	if err != nil {
		return DirectEffect{}, err
	}
	if source.Generation != generation {
		return DirectEffect{}, d.classify(sqlite.ErrSourceChanged)
	}
	sent, err := d.Engine.SendDraft(ctx, device.SendRequest{DraftID: draft.ID, ExpectedHash: approvedHash, AccountID: draft.AccountID,
		SentMailbox: d.sentMailbox(ctx, draft.AccountID)})
	if err != nil {
		return DirectEffect{}, d.classifySend(err)
	}
	appended := sent.RemoteSentCopyAppended
	return DirectEffect{SentMessageID: sent.MessageID, RemoteSentCopyAppended: &appended}, nil
}

func (d EngineDirect) sentMailbox(ctx context.Context, account string) string {
	if d.Facts == nil {
		return ""
	}
	facts, err := d.Facts.NodeHostFacts(ctx, account)
	if err != nil {
		return ""
	}
	return facts.SentMailbox
}

// classifySend is classify for SendDraft: a changed draft is refused before anything was sent; a failure proven
// before DATA (the outbox released the intent) is a refusal or, for a network or temporary sign-in failure, a
// transient deferral; an intent already sent or uncertain, a send lost after DATA began, or a failed local Sent
// copy is ambiguous (never resent).
func (d EngineDirect) classifySend(err error) error {
	if err == nil {
		return nil
	}
	var intent *sqlite.SendIntentError
	var providerErr *accounts.ProviderError
	switch {
	case errors.Is(err, sqlite.ErrDraftConflict), errors.Is(err, sqlite.ErrDraftMismatch):
		return &DirectRefusal{Message: draftChangedMessage}
	case errors.Is(err, device.ErrSendUncertain), errors.Is(err, device.ErrLocalPersistence), errors.As(err, &intent):
		return err
	case errors.As(err, &providerErr) && providerErr.Failure != nil:
		f := providerErr.Failure
		switch f.Kind {
		case failure.Unavailable, failure.Timeout, failure.TLS:
			if f.Phase == failure.PhaseConnect || f.Phase == failure.PhaseTLS || f.Phase == failure.PhaseEHLO || f.Phase == "" {
				return TransientDeferral(sqlite.DeferralMailServerUnreachable)
			}
		case failure.AuthFailed, failure.AuthDisabled, failure.MechanismUnavailable, failure.InvalidCredentialCharacters:
			return &DirectRefusal{Message: "Your mail server refused this account's sign-in. Nothing was sent."}
		case failure.Uncertain, failure.ResourceLimit, failure.Cancelled:
			return err
		}
		if f.Phase == failure.PhaseData || f.Phase == failure.PhaseFinal {
			return err
		}
		return &DirectRefusal{Message: "Your mail provider refused this message."}
	}
	return d.classify(err)
}

// classify maps the engine's errors onto the router's Direct outcomes.
func (d EngineDirect) classify(err error) error {
	if err == nil {
		return nil
	}
	var refusal *DirectRefusal
	var deferral *DirectDeferral
	var action *sqlite.ActionRefusal
	var providerErr *provider.ProviderError
	var credential *accounts.CredentialError
	var revision *sqlite.DraftRevisionConflict
	switch {
	case errors.As(err, &refusal), errors.As(err, &deferral):
		return err
	case errors.As(err, &revision):
		// Nothing was appended: the save's check found another version first.
		return &DirectRefusal{Message: draftChangedElsewhereMessage, DraftConflict: revision}
	case errors.As(err, &action):
		return &DirectRefusal{Message: action.Message}
	case errors.Is(err, sqlite.ErrSourceChanged):
		return &DirectDeferral{Reason: "This account's mail is handled by " + d.Wording.theName() + " again."}
	case errors.Is(err, sqlite.ErrDraftNotFound):
		return &DirectRefusal{Message: "Draft not found."}
	case errors.Is(err, device.ErrWrongAccount), errors.Is(err, accounts.ErrUnknownAccount):
		return &DirectRefusal{Message: "Account not found."}
	case errors.As(err, &credential) && errors.Is(err, host.ErrSecretNotFound):
		// The account has no stored sign-in. Nothing reached the provider.
		return &DirectRefusal{Message: "Plainpost couldn't reach your mail provider for this change."}
	case errors.As(err, &credential):
		// The vault couldn't give the sign-in yet (locked, or not installed as the core opens): nothing reached the
		// provider, so the change waits, and the vault opening wakes it (Router.SetVaultOpen). Failing it lost the
		// person's deletes and reads that the core resumed at a launch, before the unlock.
		return &DirectDeferral{Reason: "Plainpost will send this change once it's unlocked."}
	case errors.As(err, &providerErr):
		switch {
		case providerErr.Tag == provider.TagAuthentication && providerErr.Retry == provider.RetrySafe:
			return TransientDeferral(sqlite.DeferralSignInRefusedForNow)
		case providerErr.Tag == provider.TagAuthentication:
			return &DirectRefusal{Message: "Your mail server refused this account's sign-in. Nothing was sent."}
		case providerErr.Retry == provider.RetrySafe && preEffectNetwork(providerErr):
			return TransientDeferral(sqlite.DeferralMailServerUnreachable)
		}
	case errors.Is(err, nodeclient.ErrNodeUnreachable):
		return TransientDeferral(sqlite.DeferralMailServerUnreachable)
	}
	return err
}

// preEffectNetwork: a connection that never got far enough to send a command (DNS, refused, TLS).
func preEffectNetwork(err *provider.ProviderError) bool {
	switch err.Detail {
	case provider.DetailDNS, provider.DetailUnreachable, provider.DetailTLS:
		return true
	}
	return false
}
