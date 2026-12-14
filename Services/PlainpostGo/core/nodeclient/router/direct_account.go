package router

import (
	"context"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Pure Direct accounts on the router (client-runtime design §2.2-§2.5, slice A2; router-v1's direct cases): a Direct
// account is a router account whose route is always Direct. Its message change is journaled and shown in one write
// (JournalDirectMailIntent) before any provider call, leaves once its undo window (notBefore, O2) is over, acts on the
// provider copy it took out (mail_queued_changes, so the row never comes back for the round trip), and settles with
// the provider's answer in one more write (SettleDirectMailIntent). Transient errors back off up to DirectRetryCap
// and give up DirectGiveUp after the change was made, putting the message back (O3). A refusal after the fact is
// read back from the provider (Locate) and resolved by the design's conflict table (§2.3). Read and unread leave at
// once: the device engine already writes them locally first. Permanent delete never comes here (D8).

// The undo stack and the Direct retry horizon (O1 b, O3 b).
const (
	UndoStackDepth    = sqlite.UndoStackDepth
	UndoEntryLifetime = 10 * time.Minute
	DirectRetryCap    = 300 * time.Second
	DirectGiveUp      = 24 * time.Hour
	// placeholderRetry is how soon a change whose message has only a local placeholder (no provider copy yet) is
	// tried again: the next sync gives it the provider's.
	placeholderRetry = 60 * time.Second
)

// The Direct account route's errors (router-v1's error names).
var (
	// ErrNotCancellable: the change has begun leaving or ended; undo journals its inverse instead.
	ErrNotCancellable = errors.New("notCancellable")
	// ErrNoTrashFolder: the account's folders have no Trash, so a delete is refused before it is journaled.
	ErrNoTrashFolder = errors.New("noTrashFolder")
	// ErrUndoExpired, ErrAlreadyUndone, ErrNoUndoEntry: Undo of an entry past its lifetime, already undone, unknown.
	ErrUndoExpired   = errors.New("undoExpired")
	ErrAlreadyUndone = errors.New("alreadyUndone")
	ErrNoUndoEntry   = errors.New("noUndoEntry")
)

const (
	waitingForSyncMessage = "Waiting for this message to sync."
	// unverifiedMessage: the read-back of a change that may have run kept failing until the give-up.
	unverifiedMessage = "Plainpost couldn't check this change with the mail server. The message is shown where the server has it."
)

// IntentOptions are a caller's choices for one message change.
type IntentOptions struct {
	// OperationID "" is a fresh one; a caller that may retry the same change passes a stable one.
	OperationID string
	// UndoWindow: the change leaves only after it (O2 b; notBefore). Read and unread on a Direct account leave at
	// once whatever it says.
	UndoWindow time.Duration
	// Undo makes an undo entry for the change (Dispatch.UndoEntryID), titled UndoTitle.
	Undo      bool
	UndoTitle string
	// UndoEntryID names the undo entry ("": a fresh one). Changes given the same ID share one entry (PerformAction's
	// targets, agent-actions slice 5): each joins it once.
	UndoEntryID string
	// Actor is who made the change (#24); nil until #24 fills it.
	Actor *string
}

// DirectChange is one Direct account change as the provider is asked to make it: on At, the stored copy the change
// took out (or, for a star, the message's copy), never a copy read again for the round trip.
type DirectChange struct {
	Account   string
	Kind      sqlite.MailIntentKind
	MessageID string
	// Folder is a move's folder or an archive's requested destination.
	Folder *string
	// Generation is the account's source generation (nil: an account with no source row).
	Generation *int64
	At         sqlite.StableMessageKey
	// Duplicates are At's duplicate UIDs in its folder (the other copies the change took out there).
	Duplicates []int64
}

// Where a verification read found the message (Placement.Where).
const (
	PlacementDestination = "destination"
	PlacementSource      = "source"
	PlacementNone        = "none"
)

// Placement is what a verification read found: the message where the change wanted it, still in its source folder
// (At names the copy, possibly under a new UIDVALIDITY), or nowhere.
type Placement struct {
	Where string
	At    *sqlite.StableMessageKey
}

// DirectAccount is the Direct route of a pure Direct account: PerformAt acts on the stored copy and reports the
// provider's new copy (DirectEffect.Destination, from COPYUID) without writing the store (the router settles it);
// Locate reads where the message is now. PerformAt returns *DirectGone when the copy isn't there,
// *DirectMembershipChanged when its UIDVALIDITY changed, *DirectFolderMissing when the destination folder doesn't
// exist, and Direct's refusal, deferral and ambiguous errors otherwise.
type DirectAccount interface {
	PerformAt(ctx context.Context, change DirectChange) (DirectEffect, error)
	Locate(ctx context.Context, change DirectChange) (Placement, error)
}

// DirectGone: the provider has no such UID in the copy's folder.
type DirectGone struct{}

func (*DirectGone) Error() string { return "router: the message's copy is gone" }

// DirectMembershipChanged: the copy's folder has another UIDVALIDITY now.
type DirectMembershipChanged struct{}

func (*DirectMembershipChanged) Error() string {
	return "router: the copy's folder changed (UIDVALIDITY)"
}

// DirectFolderMissing: the destination folder doesn't exist.
type DirectFolderMissing struct{ Folder string }

func (e *DirectFolderMissing) Error() string { return "router: no folder " + e.Folder }

func folderMissingMessage(folder string) string {
	return "Couldn't move to " + folder + ": the folder no longer exists."
}

// PerformIntentWith journals and dispatches a message change with the caller's options.
func (r *Router) PerformIntentWith(ctx context.Context, kind sqlite.MailIntentKind, messageID string, folder *string, options IntentOptions) (Dispatch, error) {
	if !targetsMessage(kind) || !validFolder(kind, folder) {
		return Dispatch{}, ErrInvalidIntent
	}
	account, err := r.cfg.Store.AccountOfMessage(ctx, messageID)
	if err != nil {
		return Dispatch{}, err
	}
	if account == "" {
		return Dispatch{}, ErrMessageNotFound
	}
	return r.journalAndDispatch(ctx, journalEntry{account: account, kind: kind, messageID: &messageID, folder: folder,
		operationID: options.OperationID, options: options})
}

func leavesAtOnce(kind sqlite.MailIntentKind) bool {
	return kind == sqlite.MailIntentMarkRead || kind == sqlite.MailIntentMarkUnread
}

func (r *Router) undoRequest(options IntentOptions, now time.Time) *sqlite.DirectUndoRequest {
	if !options.Undo {
		return nil
	}
	entryID := options.UndoEntryID
	if entryID == "" {
		entryID = NewOperationID()
	}
	return &sqlite.DirectUndoRequest{EntryID: entryID, Title: options.UndoTitle,
		ExpiresAt: sqlite.TimeSeconds(now.Add(UndoEntryLifetime))}
}

// journalDirectAccount is journalAndDispatch for a pure Direct account.
func (r *Router) journalDirectAccount(ctx context.Context, entry journalEntry) (Dispatch, error) {
	if entry.messageID == nil {
		return Dispatch{}, ErrNotNodeBacked
	}
	if entry.kind == sqlite.MailIntentDelete {
		has, err := r.cfg.Store.HasSpecialUseFolder(ctx, entry.account, `\Trash`)
		if err != nil {
			return Dispatch{}, err
		}
		if !has {
			return Dispatch{}, ErrNoTrashFolder
		}
	}
	operationID := entry.operationID
	if operationID == "" {
		operationID = NewOperationID()
	}
	now := r.now()
	var notBefore *float64
	if entry.options.UndoWindow > 0 && !leavesAtOnce(entry.kind) {
		at := sqlite.TimeSeconds(now.Add(entry.options.UndoWindow))
		notBefore = &at
	}
	var journaled sqlite.JournalDirectMailIntentResult
	err := r.apply(ctx, sqlite.FamilyDirect, journalOp("JournalDirectMailIntent", sqlite.JournalDirectMailIntentOp{
		OperationID: operationID, AccountID: entry.account, Kind: entry.kind, MessageID: *entry.messageID, Folder: entry.folder,
		NotBefore: notBefore, Actor: entry.options.Actor, Undo: r.undoRequest(entry.options, now), Now: sqlite.TimeSeconds(now)}), &journaled)
	if err != nil {
		if isRefusal(err, sqlite.RefusalInvalidMailIntent) {
			return Dispatch{}, ErrInvalidIntent
		}
		return Dispatch{}, err
	}
	r.changed()
	record := journaled.Record
	var result Dispatch
	switch {
	case record.State == sqlite.MailIntentPending && record.Route == nil && r.notYetDue(record):
		r.wake(record.AccountID, *record.NotBefore)
		result = r.describe(record)
	case record.State == sqlite.MailIntentPending && record.Route == nil && r.isBackingOff(ctx, record):
		detail := ""
		if record.DeferralReason != nil {
			detail = DeferralMessage(*record.DeferralReason) + " It will retry."
		}
		result = r.waiting(record, detail)
	default:
		result = r.dispatchGuarded(ctx, record, nil).dispatch
		if terminal(result.State) {
			r.markReported(ctx, record.OperationID)
		}
	}
	result.UndoEntryID = journaled.UndoEntryID
	return result, nil
}

// applyDirectRecord is applyRecord for the Direct account ops (sqlite.FamilyDirect).
func (r *Router) applyDirectRecord(ctx context.Context, kind string, op any) (sqlite.MailIntentRecord, error) {
	var result sqlite.MailIntentResult
	if err := r.apply(ctx, sqlite.FamilyDirect, journalOp(kind, op), &result); err != nil {
		return sqlite.MailIntentRecord{}, err
	}
	return result.Record, nil
}

// notYetDue: the row's undo window isn't over.
func (r *Router) notYetDue(record sqlite.MailIntentRecord) bool {
	return record.NotBefore != nil && *record.NotBefore > r.seconds()
}

// wake asks the host for a pass over account's changes at seconds (Config.Wake).
func (r *Router) wake(account string, seconds float64) {
	if r.cfg.Wake != nil {
		r.cfg.Wake(account, secondsTime(seconds))
	}
}

func secondsTime(seconds float64) time.Time {
	return time.Unix(0, int64(seconds*1e9)).UTC()
}

func (r *Router) directAccount() (DirectAccount, bool) {
	route, ok := r.cfg.Direct.(DirectAccount)
	return route, ok
}

// directCoordinates are the copies a Direct account's change acts on: the provider copies a placement took out, or a
// star's message's provider copies (INBOX first). none: the message has no provider copy yet.
func (r *Router) directCoordinates(ctx context.Context, record sqlite.MailIntentRecord) ([]sqlite.StableMessageKey, error) {
	var keys []sqlite.StableMessageKey
	if queuedShownKinds[record.Kind] && record.Kind != sqlite.MailIntentFlag && record.Kind != sqlite.MailIntentUnflag {
		copies, ok, err := r.cfg.Store.QueuedCopies(ctx, record.OperationID)
		if err != nil {
			return nil, err
		}
		if ok {
			keys = copies
		}
	}
	if keys == nil && record.MessageID != nil {
		current, err := r.cfg.Store.MessageMailboxKeys(ctx, *record.MessageID)
		if err != nil {
			return nil, err
		}
		keys = current
	}
	var provider []sqlite.StableMessageKey
	for _, key := range keys {
		if key.UIDValidity > 0 && key.UID > 0 {
			provider = append(provider, key)
		}
	}
	// INBOX first, then by path.
	for index, key := range provider {
		if equalFoldASCII(key.MailboxPath, "INBOX") && index > 0 {
			provider[0], provider[index] = provider[index], provider[0]
			break
		}
	}
	return provider, nil
}

// dispatchDirectAccount is dispatch for a pure Direct account's pending row.
func (r *Router) dispatchDirectAccount(ctx context.Context, record sqlite.MailIntentRecord, source sqlite.AccountMailSource) (dispatchResult, error) {
	if !(record.State == sqlite.MailIntentPending && record.Route == nil) || record.MessageID == nil {
		return result(r.describe(record)), nil
	}
	if r.notYetDue(record) {
		r.wake(record.AccountID, *record.NotBefore)
		return pendingResult(r.describe(record), pendingTargetBlocked), nil
	}
	r.mu.Lock()
	vault := r.vault
	r.mu.Unlock()
	if !vault || ctx.Err() != nil {
		return result(r.describe(record)), nil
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
	return r.actDirect(ctx, begun), nil
}

// directGeneration is the account's source generation the write is fenced on (nil: an account with no source row,
// which any Direct source may serve).
func (r *Router) directGeneration(ctx context.Context, account string) *int64 {
	source, err := r.cfg.Store.AccountDirectSource(ctx, account)
	if err != nil || !source.Present {
		return nil
	}
	generation := source.Generation
	return &generation
}

// locatePlaceholderCopy finds, by the message's Message-ID, the server's copy behind its local placeholder (a move the
// server named no copy for) and records it in the placeholder's place (#151). A folder the device doesn't sync (Gmail's
// All Mail or Trash on an iPhone) never names that copy, so a change to such a message waited for good. nil when none
// is found.
func (r *Router) locatePlaceholderCopy(ctx context.Context, route DirectAccount, begun sqlite.MailIntentRecord, generation *int64) []sqlite.StableMessageKey {
	placeholders, err := r.cfg.Store.PlaceholderMemberships(ctx, *begun.MessageID)
	if err != nil {
		return nil
	}
	for _, p := range placeholders {
		change := DirectChange{Account: begun.AccountID, Kind: begun.Kind, MessageID: *begun.MessageID, Generation: generation,
			At: sqlite.StableMessageKey{AccountID: p.AccountID, MailboxPath: p.MailboxPath}}
		placement, err := route.Locate(ctx, change)
		if err != nil || placement.Where != PlacementSource || placement.At == nil || placement.At.UIDValidity <= 0 || placement.At.UID <= 0 {
			continue
		}
		at := *placement.At
		if _, err := r.cfg.Store.ResolvePlaceholderCopy(ctx, p.AccountID, *begun.MessageID, p.MailboxPath, at.UIDValidity, at.UID); err != nil {
			return nil
		}
		r.changed()
		return []sqlite.StableMessageKey{at}
	}
	return nil
}

// actDirect makes a begun (`dispatching(direct)`) Direct account change at the provider and records the outcome.
func (r *Router) actDirect(ctx context.Context, begun sqlite.MailIntentRecord) dispatchResult {
	generation := r.directGeneration(ctx, begun.AccountID)
	if leavesAtOnce(begun.Kind) {
		var gen int64
		if generation != nil {
			gen = *generation
		}
		err := r.cfg.Direct.Perform(ctx, begun.AccountID, begun.Kind, *begun.MessageID, nil, gen)
		return r.directOutcome(ctx, begun, nil, err)
	}
	route, ok := r.directAccount()
	if !ok {
		return result(r.recordOutcome(ctx, begun, sqlite.MailIntentFailed, OutcomeFailed, "This change can't be sent directly.", nil))
	}
	coordinates, err := r.directCoordinates(ctx, begun)
	if err != nil {
		return pendingResult(r.describeCurrent(ctx, begun), pendingTransient)
	}
	if len(coordinates) == 0 {
		coordinates = r.locatePlaceholderCopy(ctx, route, begun, generation)
	}
	if len(coordinates) == 0 {
		// Only a local placeholder (a copy a change put there before the provider named it) the server doesn't have
		// yet: the next sync gives it the provider's coordinate.
		deferred := r.deferDirectAccount(ctx, begun, &DirectDeferral{Reason: waitingForSyncMessage})
		r.wake(begun.AccountID, sqlite.TimeSeconds(r.now().Add(placeholderRetry)))
		return deferred
	}
	change := DirectChange{Account: begun.AccountID, Kind: begun.Kind, MessageID: *begun.MessageID, Folder: begun.ArchiveMailbox,
		Generation: generation, At: coordinates[0]}
	for _, key := range coordinates[1:] {
		if key.MailboxPath == change.At.MailboxPath && key.UIDValidity == change.At.UIDValidity {
			change.Duplicates = append(change.Duplicates, key.UID)
		}
	}
	effect, err := route.PerformAt(ctx, change)
	return r.resolveDirect(ctx, begun, route, change, &effect, err, false)
}

// resolveDirect records a Direct account change's provider answer (the design's conflict table, §2.3). retried: the
// change already acted once more on a copy a read found again (an identity change is re-resolved once).
func (r *Router) resolveDirect(ctx context.Context, begun sqlite.MailIntentRecord, route DirectAccount, change DirectChange,
	effect *DirectEffect, err error, retried bool) dispatchResult {
	var gone *DirectGone
	var changed *DirectMembershipChanged
	var missing *DirectFolderMissing
	var refusal *DirectRefusal
	var deferral *DirectDeferral
	switch {
	case err == nil:
		return result(r.settleDirect(ctx, begun, effect))
	case errors.As(err, &missing):
		folder := missing.Folder
		if folder == "" && begun.ArchiveMailbox != nil {
			folder = *begun.ArchiveMailbox
		}
		return result(r.recordOutcome(ctx, begun, sqlite.MailIntentFailed, OutcomeFailed, folderMissingMessage(folder), nil))
	case errors.As(err, &refusal):
		return result(r.recordOutcome(ctx, begun, sqlite.MailIntentFailed, OutcomeFailed, refusal.Message, nil))
	case errors.As(err, &deferral):
		return r.deferDirectAccount(ctx, begun, deferral)
	case errors.As(err, &gone), errors.As(err, &changed):
		placement, locateErr := route.Locate(ctx, change)
		if locateErr != nil {
			return r.locateFailed(ctx, begun, locateErr)
		}
		switch placement.Where {
		case PlacementDestination:
			return result(r.settleDirect(ctx, begun, nil))
		case PlacementSource:
			if !retried && placement.At != nil {
				again := change
				again.At = *placement.At
				effect, err := route.PerformAt(ctx, again)
				return r.resolveDirect(ctx, begun, route, again, &effect, err, true)
			}
		case PlacementNone:
			if gone != nil {
				return result(r.withdrawGone(ctx, begun))
			}
		}
		return result(r.recordOutcome(ctx, begun, sqlite.MailIntentFailed, OutcomeFailed, identityChangedMessage, nil))
	}
	// The connection was lost after the command may have run: read where the message is, never resend blind.
	placement, locateErr := route.Locate(ctx, change)
	if locateErr != nil {
		return r.locateFailed(ctx, begun, locateErr)
	}
	return r.resolveVerified(ctx, begun, placement)
}

// resolveVerified settles, retries or withdraws a begun change by what a verification read found.
func (r *Router) resolveVerified(ctx context.Context, begun sqlite.MailIntentRecord, placement Placement) dispatchResult {
	switch placement.Where {
	case PlacementDestination:
		return result(r.settleDirect(ctx, begun, nil))
	case PlacementNone:
		return result(r.withdrawGone(ctx, begun))
	}
	// Still where it was: the command didn't run. Back off and send it again.
	return r.deferDirectAccount(ctx, begun, TransientDeferral(sqlite.DeferralMailServerUnreachable))
}

// locateFailed: the verification read failed too. The row stays `dispatching(direct)` (it may have taken effect;
// never resent blind) and the next pass reads again (verifyDirect).
func (r *Router) locateFailed(ctx context.Context, begun sqlite.MailIntentRecord, _ error) dispatchResult {
	// It gives up when a deferred change does, DirectGiveUp after the change was made: the message is put back
	// and the next sync shows what the server has. Without the bound a read that keeps failing left the row
	// dispatching, and its message out of its folder, for good (DS-2).
	if r.seconds()-begun.CreatedAt >= DirectGiveUp.Seconds() {
		return result(r.recordOutcome(ctx, begun, sqlite.MailIntentFailed, OutcomeFailed, unverifiedMessage, nil))
	}
	r.wake(begun.AccountID, sqlite.TimeSeconds(r.now().Add(r.backoff(1))))
	route := sqlite.MailIntentRouteDirect
	return result(Dispatch{OperationID: begun.OperationID, Route: &route, State: sqlite.MailIntentDispatching, Outcome: OutcomeUncertain})
}

// directOutcome records a read or unread's Direct answer (the device engine wrote it locally first).
func (r *Router) directOutcome(ctx context.Context, begun sqlite.MailIntentRecord, effect *DirectEffect, err error) dispatchResult {
	var refusal *DirectRefusal
	var deferral *DirectDeferral
	switch {
	case err == nil:
		return result(r.settleDirect(ctx, begun, effect))
	case errors.As(err, &deferral):
		return r.deferDirectAccount(ctx, begun, deferral)
	case errors.As(err, &refusal):
		return result(r.recordOutcome(ctx, begun, sqlite.MailIntentFailed, OutcomeFailed, refusal.Message, nil))
	}
	route := sqlite.MailIntentRouteDirect
	return result(Dispatch{OperationID: begun.OperationID, Route: &route, State: sqlite.MailIntentDispatching, Outcome: OutcomeUncertain})
}

// settleDirect is the confirmed outcome: the row, its presentation and the provider's new copy in one write.
func (r *Router) settleDirect(ctx context.Context, begun sqlite.MailIntentRecord, effect *DirectEffect) Dispatch {
	var destination *sqlite.StableMessageKey
	if effect != nil {
		destination = effect.Destination
	}
	settled, err := r.applyDirectRecord(ctx, "SettleDirectMailIntent", sqlite.SettleDirectMailIntentOp{OperationID: begun.OperationID,
		Destination: destination, Now: r.seconds()})
	if err != nil {
		return r.describeCurrent(ctx, begun)
	}
	r.changed()
	d := r.describe(settled)
	if effect != nil && (effect.MailboxPath != "" || effect.DeleteOutcome != "") {
		d.Direct = effect
	}
	return d
}

// withdrawGone ends a change whose message is gone everywhere, putting nothing back and with no error.
func (r *Router) withdrawGone(ctx context.Context, begun sqlite.MailIntentRecord) Dispatch {
	withdrawn, err := r.applyDirectRecord(ctx, "WithdrawGoneMailIntent", sqlite.WithdrawGoneMailIntentOp{OperationID: begun.OperationID, Now: r.seconds()})
	if err != nil {
		return r.describeCurrent(ctx, begun)
	}
	r.changed()
	return r.describe(withdrawn)
}

// deferDirectAccount returns a provably pre-effect attempt to pending, still shown. A transient one backs off up to
// DirectRetryCap and fails DirectGiveUp after the change was made, putting the message back (O3 b).
func (r *Router) deferDirectAccount(ctx context.Context, begun sqlite.MailIntentRecord, deferral *DirectDeferral) dispatchResult {
	var run *sqlite.TransientDirectDeferral
	if deferral.Code != nil {
		at := r.seconds()
		attempts := begun.DeferralCount + 1
		started := at
		if begun.FirstDeferredAt != nil {
			started = *begun.FirstDeferredAt
		}
		if at-begun.CreatedAt >= DirectGiveUp.Seconds() {
			return result(r.failAfterDeferrals(ctx, begun, *deferral.Code, attempts, started, at))
		}
		run = &sqlite.TransientDirectDeferral{Reason: *deferral.Code, Attempts: attempts, StartedAt: started,
			NextAttemptAt: at + min(r.backoff(int(attempts)), DirectRetryCap).Seconds()}
	}
	deferred, err := r.applyRecord(ctx, "DeferDirectMailIntent", sqlite.DeferDirectMailIntentOp{OperationID: begun.OperationID, Now: r.seconds(), Transient: run})
	if err != nil {
		route := sqlite.MailIntentRouteDirect
		return result(Dispatch{OperationID: begun.OperationID, Route: &route, State: sqlite.MailIntentDispatching, Outcome: OutcomeUncertain})
	}
	r.changed()
	detail := deferral.Reason
	reason := pendingTargetBlocked
	if run != nil {
		detail += " It will retry."
		reason = pendingTransient
		r.wake(begun.AccountID, run.NextAttemptAt)
	}
	return pendingResult(r.waiting(deferred, detail), reason)
}

// verifyDirect reads back each of a Direct account's `dispatching(direct)` placements and stars no router holds (a
// crash mid-dispatch, an answer lost whose read failed too) and settles, retries or withdraws it (§2.3, §2.4).
func (r *Router) verifyDirect(ctx context.Context, account string) {
	route, ok := r.directAccount()
	if !ok {
		return
	}
	rows, err := r.cfg.Store.MailIntents(ctx, account, sqlite.MailIntentDispatching)
	if err != nil {
		return
	}
	for _, row := range rows {
		if row.Route == nil || *row.Route != sqlite.MailIntentRouteDirect || row.MessageID == nil || leavesAtOnce(row.Kind) ||
			!queuedShownKinds[row.Kind] || !r.claimRow(row.OperationID) {
			continue
		}
		func() {
			defer r.releaseRow(row.OperationID)
			current, err := r.cfg.Store.MailIntent(ctx, row.OperationID)
			if err != nil || current == nil || current.State != sqlite.MailIntentDispatching {
				return
			}
			coordinates, err := r.directCoordinates(ctx, *current)
			if err != nil {
				return
			}
			change := DirectChange{Account: account, Kind: current.Kind, MessageID: *current.MessageID, Folder: current.ArchiveMailbox,
				Generation: r.directGeneration(ctx, account)}
			if len(coordinates) > 0 {
				change.At = coordinates[0]
			}
			placement, err := route.Locate(ctx, change)
			if err != nil {
				r.locateFailed(ctx, *current, err)
				return
			}
			r.ended(account, r.resolveVerified(ctx, *current, placement).dispatch)
		}()
	}
}

// CancelIntent cancels a change that hasn't begun leaving (inside its undo window, or waiting): its presentation is
// put back exactly and it never reaches the provider. ErrNotCancellable once it has begun or ended.
func (r *Router) CancelIntent(ctx context.Context, operationID string) (Dispatch, error) {
	if !r.claimRow(operationID) {
		return Dispatch{}, ErrNotCancellable
	}
	defer r.releaseRow(operationID)
	cancelled, err := r.applyDirectRecord(ctx, "CancelMailIntent", sqlite.CancelMailIntentOp{OperationID: operationID, Now: r.seconds()})
	if err != nil {
		if isRefusal(err, sqlite.RefusalNotCancellable) || isRefusal(err, sqlite.RefusalMailIntentNotFound) {
			return Dispatch{}, ErrNotCancellable
		}
		return Dispatch{}, err
	}
	r.changed()
	// A read or unread shown before it left (showQueuedSeen) shows the provider's state again.
	r.withdrawSeenChange(ctx, cancelled)
	return r.describe(cancelled), nil
}

// UndoStep is what Undo did for one operation of the entry: cancelled it, or journaled its inverse (Inverse names it).
type UndoStep struct {
	OperationID string
	Cancelled   bool
	Inverse     string
}

// Undo undoes an open entry: each operation that hasn't begun leaving is cancelled, each that has is undone by its
// inverse, journaled as its own change (queued and retried the same way, and not stacked) with actor, whoever pressed
// Undo (agent-actions design 3.1), never the entry's: the caller has decided the inverse under that actor.
func (r *Router) Undo(ctx context.Context, entryID string, actor *string) ([]UndoStep, error) {
	entry, err := r.cfg.Store.UndoEntryByID(ctx, entryID)
	if err != nil {
		return nil, err
	}
	switch {
	case entry == nil:
		return nil, ErrNoUndoEntry
	case entry.Undone:
		return nil, ErrAlreadyUndone
	case entry.Expired(r.seconds()):
		return nil, ErrUndoExpired
	}
	steps := []UndoStep{}
	var inverses []pendingInverse
	for _, operationID := range entry.Operations {
		record, err := r.cfg.Store.MailIntent(ctx, operationID)
		if err != nil {
			return nil, err
		}
		if record == nil || record.State == sqlite.MailIntentFailed {
			continue
		}
		if record.State == sqlite.MailIntentPending && record.Route == nil {
			if _, err := r.CancelIntent(ctx, operationID); err == nil {
				steps = append(steps, UndoStep{OperationID: operationID, Cancelled: true})
				continue
			}
		}
		for _, inverse := range entry.Inverse {
			if inverse.OperationID == operationID {
				inverses = append(inverses, pendingInverse{account: record.AccountID, inverse: inverse})
			}
		}
	}
	inverted, err := r.journalInverses(ctx, inverses, actor)
	steps = append(steps, inverted...)
	if err != nil {
		return nil, err
	}
	if err := r.apply(ctx, sqlite.FamilyDirect, journalOp("MarkUndoEntryUndone", sqlite.MarkUndoEntryUndoneOp{EntryID: entryID, Now: r.seconds()}), nil); err != nil {
		return steps, err
	}
	r.changed()
	return steps, nil
}

// pendingInverse is an inverse Undo journals, with its change's account.
type pendingInverse struct {
	account string
	inverse sqlite.UndoInverse
}

// journalInverses journals the inverses, in order: a run of one account, kind and folder that goes as a bulk job
// (BulkEligible: a large Done, Trash or read-state batch on a Node account) is one bulk intent (#46), every other
// inverse its own change.
func (r *Router) journalInverses(ctx context.Context, inverses []pendingInverse, actor *string) ([]UndoStep, error) {
	type groupKey struct {
		account string
		kind    sqlite.MailIntentKind
		folder  string
	}
	groups := map[groupKey][]pendingInverse{}
	var order []groupKey
	for _, item := range inverses {
		key := groupKey{account: item.account, kind: item.inverse.Kind}
		if item.inverse.Folder != nil {
			key.folder = "\x00" + *item.inverse.Folder
		}
		if _, known := groups[key]; !known {
			order = append(order, key)
		}
		groups[key] = append(groups[key], item)
	}
	steps := []UndoStep{}
	for _, key := range order {
		group := groups[key]
		if r.BulkEligible(ctx, key.account, key.kind, len(group)) {
			ids := make([]string, len(group))
			for index, item := range group {
				ids[index] = item.inverse.MessageID
			}
			bulk, err := r.PerformBulkIntent(ctx, BulkIntent{Account: key.account, Kind: key.kind, MessageIDs: ids, Folder: group[0].inverse.Folder,
				Options: IntentOptions{Actor: actor}})
			if err == nil {
				for _, item := range group {
					if d, ok := bulk.Dispatches[item.inverse.MessageID]; ok {
						steps = append(steps, UndoStep{OperationID: item.inverse.OperationID, Inverse: d.OperationID})
					}
				}
				continue
			}
			if !errors.Is(err, ErrNotBulk) {
				return steps, err
			}
		}
		for _, item := range group {
			dispatch, err := r.journalAndDispatch(ctx, journalEntry{account: item.account, kind: item.inverse.Kind, messageID: &item.inverse.MessageID,
				folder: item.inverse.Folder, options: IntentOptions{Actor: actor}})
			if err != nil {
				return steps, err
			}
			steps = append(steps, UndoStep{OperationID: item.inverse.OperationID, Inverse: dispatch.OperationID})
		}
	}
	return steps, nil
}

// UndoEntryState is an entry's state as of now.
type UndoEntryState string

const (
	UndoOpen    UndoEntryState = "open"
	UndoUndone  UndoEntryState = "undone"
	UndoExpired UndoEntryState = "expired"
)

// UndoEntryView is one entry of the stack as of now.
type UndoEntryView struct {
	ID         string
	Title      string
	Actor      *string
	State      UndoEntryState
	Operations []string
}

// UndoStack is scope's undo stack ("": the device user's), newest first.
func (r *Router) UndoStack(ctx context.Context, scope string) ([]UndoEntryView, error) {
	entries, err := r.cfg.Store.UndoEntries(ctx, scope)
	if err != nil {
		return nil, err
	}
	now := r.seconds()
	out := make([]UndoEntryView, 0, len(entries))
	for _, e := range entries {
		state := UndoOpen
		switch {
		case e.Undone:
			state = UndoUndone
		case e.Expired(now):
			state = UndoExpired
		}
		out = append(out, UndoEntryView{ID: e.ID, Title: e.Title, Actor: e.Actor, State: state, Operations: e.Operations})
	}
	return out, nil
}

// ResumeDirect asks for a pass over every Direct account with work left (a restart: changes inside their window,
// backing off, or begun with no recorded outcome), at the earliest time one is due.
func (r *Router) ResumeDirect(ctx context.Context) {
	if r.cfg.Wake == nil {
		return
	}
	// And every account with a live bulk job (bulk_intent.go): its window's end or its next outcome read.
	r.ResumeBulk(ctx)
	accounts, err := r.cfg.Store.AccountsWithDirectWork(ctx)
	if err != nil {
		return
	}
	for account, due := range accounts {
		source, err := r.cfg.Store.AccountMailSourceOf(ctx, account)
		if err != nil || source.IsNodeBacked() {
			continue
		}
		r.wake(account, max(due, r.seconds()))
	}
}
