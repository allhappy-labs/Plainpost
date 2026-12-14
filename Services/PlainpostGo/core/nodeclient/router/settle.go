package router

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Settling (MailIntentRouter.swift settleAdmittedIntents, resolve, attachReceipt, the journal helpers): an
// `admitted` or `uncertain` Node row settles by replaying its exact stored bytes, also after a restart; a draft
// save stage (whose bytes are never stored) is replayed from this process's memory or redone under a fresh key.
// An `uncertain` row becomes `failed` only when its exact replay answers `rejected`, and `unconfirmed` when it
// answers `conflicted` (or 409 again).

// SettleAdmitted settles the account's `admitted` and `uncertain` Node rows through its Node, if reachable.
func (r *Router) SettleAdmitted(ctx context.Context, account string) {
	if !r.ensureRecovered(ctx) {
		return
	}
	source, err := r.cfg.Store.AccountMailSourceOf(ctx, account)
	if err != nil || !source.IsNodeBacked() {
		return
	}
	nodeID, logical, ok := sourceBinding(source)
	if !ok {
		return
	}
	client, ok := r.client(ctx, account, nodeID)
	if !ok || !r.settleRetainedReceipt(ctx, client) {
		return
	}
	// A bulk job's outcomes settle its rows (bulk_intent.go).
	r.drainBulkJobs(ctx, account)
	records, err := r.cfg.Store.MailIntents(ctx, account, sqlite.MailIntentAdmitted, sqlite.MailIntentUncertain)
	if err != nil {
		return
	}
	// The rows of one archive batch share their bytes and key: one replay answers for all.
	answers := map[string]nodeAnswer{}
	for _, listed := range records {
		if listed.Route == nil || *listed.Route != sqlite.MailIntentRouteNode {
			continue
		}
		r.settleOne(ctx, listed, client, nodeID, logical, answers)
	}
}

func (r *Router) settleOne(ctx context.Context, listed sqlite.MailIntentRecord, client NodeClient, nodeID string, logical identity.LogicalMailboxID, answers map[string]nodeAnswer) {
	// An earlier receipt in this pass may already have settled it.
	if !r.claimRow(listed.OperationID) {
		return
	}
	defer r.releaseRow(listed.OperationID)
	record, err := r.cfg.Store.MailIntent(ctx, listed.OperationID)
	if err != nil || record == nil || (record.State != sqlite.MailIntentAdmitted && record.State != sqlite.MailIntentUncertain) {
		return
	}
	stored, _, err := r.cfg.Store.MailIntentCanonicalOperation(ctx, record.OperationID)
	if err != nil {
		return
	}
	if stored != nil {
		// Only to the Node and logical mailbox it was signed for.
		if !signedFor(stored, nodeID, logical) {
			return
		}
		answer, known := answers[record.IdempotencyKey]
		if !known {
			answer = r.post(ctx, stored, record.IdempotencyKey, client)
			answers[record.IdempotencyKey] = answer
		}
		r.resolve(ctx, *record, answer)
		return
	}
	if record.Kind == sqlite.MailIntentSaveDraft || record.Kind == sqlite.MailIntentSend {
		r.resumeSave(ctx, *record, client, logical)
	}
}

// resolve records the Node's answer for a stored Node operation in `dispatching`, `admitted` or `uncertain`.
func (r *Router) resolve(ctx context.Context, record sqlite.MailIntentRecord, answer nodeAnswer) Dispatch {
	// A definite answer proves the bytes reached the Node.
	r.mu.Lock()
	switch {
	case answer.state != "":
		r.nodeAnswers[record.OperationID] = answer.state == "pending" || answer.state == "recorded"
	case answer.refused != "":
		r.nodeAnswers[record.OperationID] = false
	}
	r.mu.Unlock()
	inFlight := record.State == sqlite.MailIntentDispatching || record.State == sqlite.MailIntentAdmitted
	refused := r.cfg.Wording.refused()
	switch {
	case answer.state == "applied":
		return r.recordOutcome(ctx, record, sqlite.MailIntentConfirmed, OutcomeConfirmed, "", nil)
	case answer.state == "pending" || answer.state == "recorded":
		if record.State == sqlite.MailIntentDispatching {
			return r.recordOutcome(ctx, record, sqlite.MailIntentAdmitted, OutcomeWaitingForNode, "", nil)
		}
		return r.describe(record)
	case answer.state == "rejected":
		return r.recordOutcome(ctx, record, sqlite.MailIntentFailed, OutcomeFailed, refused, nil)
	case answer.state == "conflicted":
		if inFlight {
			return r.recordOutcome(ctx, record, sqlite.MailIntentFailed, OutcomeFailed, refused, nil)
		}
		return r.recordOutcome(ctx, record, sqlite.MailIntentUnconfirmed, OutcomeUncertain, "", nil)
	case answer.conflict:
		if inFlight {
			return r.recordOutcome(ctx, record, sqlite.MailIntentUncertain, OutcomeUncertain, "", nil)
		}
		return r.recordOutcome(ctx, record, sqlite.MailIntentUnconfirmed, OutcomeUncertain, "", nil)
	case answer.refused != "":
		if inFlight {
			return r.recordOutcome(ctx, record, sqlite.MailIntentFailed, OutcomeFailed, answer.refused, nil)
		}
		return r.describe(record)
	}
	// delivery_uncertain, a state a newer Node added, or a lost answer: may have taken effect, never failed.
	if inFlight {
		return r.recordOutcome(ctx, record, sqlite.MailIntentUncertain, OutcomeUncertain, "", nil)
	}
	return r.describe(record)
}

// attachReceipt settles a retained receipt's own rows (an archive batch's rows all carry its key).
func (r *Router) attachReceipt(ctx context.Context, receipt wire.MutationResult) {
	if !isOperationID(receipt.IdempotencyKey) {
		return
	}
	// A bulk job's receipt answers the job (bulk_intent.go): its rows carry no key.
	if r.attachBulkReceipt(ctx, receipt) {
		return
	}
	rows, err := r.cfg.Store.MailIntentsByIdempotencyKey(ctx, receipt.IdempotencyKey)
	if err != nil {
		return
	}
	for _, row := range rows {
		r.attachReceiptTo(ctx, receipt, row)
	}
}

func (r *Router) attachReceiptTo(ctx context.Context, receipt wire.MutationResult, record sqlite.MailIntentRecord) {
	// A row another caller is working on owns its own answer.
	if r.holding(record.OperationID) || record.Route == nil || *record.Route != sqlite.MailIntentRouteNode {
		return
	}
	switch record.State {
	case sqlite.MailIntentDispatching, sqlite.MailIntentAdmitted, sqlite.MailIntentUncertain:
	default:
		return
	}
	stored, _, err := r.cfg.Store.MailIntentCanonicalOperation(ctx, record.OperationID)
	if err != nil {
		return
	}
	if stored != nil || (record.Kind != sqlite.MailIntentSend && record.Kind != sqlite.MailIntentSaveDraft) {
		r.resolve(ctx, record, nodeAnswer{state: receipt.State})
		return
	}
	// A draft-save stage; a live dispatch in this process owns its own answer.
	if record.State == sqlite.MailIntentDispatching {
		return
	}
	switch receipt.State {
	case "applied":
		r.forgetSave(record.OperationID)
		if record.Kind == sqlite.MailIntentSaveDraft {
			r.recordOutcome(ctx, record, sqlite.MailIntentConfirmed, OutcomeConfirmed, "", nil)
		} else if record.SendRevision != nil {
			// The next settle sends it.
			r.rememberAppliedSave(record.OperationID, *record.SendRevision)
		}
	case "rejected", "conflicted":
		r.forgetSave(record.OperationID)
		message := r.cfg.Wording.refused()
		if record.Kind == sqlite.MailIntentSend {
			message = r.cfg.Wording.sendNeverLeft()
		}
		r.failSaveStage(ctx, record, message)
	}
}

// begin is `pending → dispatching(route)`: ok false when another dispatcher won. A Node dispatch journals the key
// it signs under and, for a message change, the exact bytes it is about to send, in the same write.
func (r *Router) begin(ctx context.Context, record sqlite.MailIntentRecord, route sqlite.MailIntentRoute, canonical []byte,
	key, revision *string) (sqlite.MailIntentRecord, bool, error) {
	begun, err := r.applyRecord(ctx, "BeginMailIntentDispatch", sqlite.BeginMailIntentDispatchOp{OperationID: record.OperationID, Route: route,
		CanonicalOperation: canonical, IdempotencyKey: key, SendRevision: revision, Now: r.seconds()})
	if isRefusal(err, sqlite.RefusalGenerationConflict) {
		return sqlite.MailIntentRecord{}, false, nil
	}
	if err != nil {
		return sqlite.MailIntentRecord{}, false, err
	}
	r.changed()
	return begun, true, nil
}

// recordOutcome records an outcome after dispatch. It never fails the call: if the write fails the row keeps its
// guarded state and the caller learns the change may have taken effect. A confirmed message change is the
// device's state from now on (recordConfirmedMailChange; before is the copies before a Direct write).
func (r *Router) recordOutcome(ctx context.Context, record sqlite.MailIntentRecord, state sqlite.MailIntentState, outcome Outcome,
	failure string, before []sqlite.StableMessageKey) Dispatch {
	if state == sqlite.MailIntentConfirmed {
		r.showConfirmedChange(ctx, record, before)
	}
	updated, err := r.applyRecord(ctx, "RecordMailIntentOutcome", sqlite.RecordMailIntentOutcomeOp{OperationID: record.OperationID, State: state, Now: r.seconds()})
	if err != nil {
		if current, err := r.cfg.Store.MailIntent(ctx, record.OperationID); err == nil && current != nil {
			return r.describe(*current)
		}
		return Dispatch{OperationID: record.OperationID, Route: record.Route, State: record.State, Outcome: OutcomeUncertain}
	}
	if state != sqlite.MailIntentAdmitted && state != sqlite.MailIntentUncertain {
		r.mu.Lock()
		delete(r.nodeAnswers, record.OperationID)
		r.mu.Unlock()
	}
	r.changed()
	r.withdrawSeenChange(ctx, updated)
	r.recordNodeSentCopy(ctx, updated)
	return Dispatch{OperationID: updated.OperationID, Route: updated.Route, State: updated.State, Outcome: outcome, Failure: failure}
}

// refuse is a row-specific refusal before any dispatch: `pending → failed` with no route. A lost race reports the
// row as it is.
func (r *Router) refuse(ctx context.Context, record sqlite.MailIntentRecord, message string) Dispatch {
	refused, err := r.applyRecord(ctx, "RefuseUnroutedMailIntent", sqlite.MailIntentOperationOp{OperationID: record.OperationID, Now: r.seconds()})
	if err != nil {
		return r.describeCurrent(ctx, record)
	}
	r.changed()
	r.withdrawSeenChange(ctx, refused)
	return Dispatch{OperationID: refused.OperationID, State: sqlite.MailIntentFailed, Outcome: OutcomeFailed, Failure: message}
}

// failSaveStage fails a draft-save stage while no send bytes are stored (the store checks that in the same write).
func (r *Router) failSaveStage(ctx context.Context, record sqlite.MailIntentRecord, message string) Dispatch {
	failed, err := r.applyRecord(ctx, "FailMailIntentSaveStage", sqlite.MailIntentOperationOp{OperationID: record.OperationID, Now: r.seconds()})
	if err != nil {
		return r.describeCurrent(ctx, record)
	}
	r.changed()
	return Dispatch{OperationID: failed.OperationID, Route: failed.Route, State: sqlite.MailIntentFailed, Outcome: OutcomeFailed, Failure: message}
}

// The local presentation of a change (queued and confirmed changes, seen intents). Each write is best effort: a
// failed one never fails the change (the provider or the Node has it, and the mirror brings it).

var queuedShownKinds = map[sqlite.MailIntentKind]bool{sqlite.MailIntentArchive: true, sqlite.MailIntentDelete: true, sqlite.MailIntentMove: true,
	sqlite.MailIntentFlag: true, sqlite.MailIntentUnflag: true}

// showQueuedChange shows a Done, Trash, Move or star at once, before it is sent, for an account following its Node.
func (r *Router) showQueuedChange(ctx context.Context, record sqlite.MailIntentRecord) {
	if record.State != sqlite.MailIntentPending || record.Route != nil || record.MessageID == nil || !queuedShownKinds[record.Kind] {
		return
	}
	source, err := r.cfg.Store.AccountMailSourceOf(ctx, record.AccountID)
	if err != nil || !source.IsNodeMode() {
		return
	}
	r.showQueued(ctx, record)
}

// showQueuedSeen shows a Sync Node account's read or unread at once, before it leaves, in either mode: the read state
// and the seen intent the mirror keeps until it observes the provider's flag (RecordDesiredSeen, what the shells' Node
// handler wrote before the change went to the core). A change that ends without effect, or is cancelled in its undo
// window, puts the provider's state back (withdrawSeenChange). So a read the journal still has to deliver (the Node
// away, or no session for it on this device) shows as read, as a Direct account's does, and isn't a failure.
func (r *Router) showQueuedSeen(ctx context.Context, record sqlite.MailIntentRecord) {
	if record.State != sqlite.MailIntentPending || record.Route != nil || record.MessageID == nil ||
		(record.Kind != sqlite.MailIntentMarkRead && record.Kind != sqlite.MailIntentMarkUnread) {
		return
	}
	_ = r.apply(ctx, sqlite.FamilyMirror, journalOp("RecordDesiredSeen", sqlite.RecordDesiredSeenOp{MessageID: *record.MessageID,
		DesiredSeen: record.Kind == sqlite.MailIntentMarkRead}), nil)
}

func (r *Router) showQueued(ctx context.Context, record sqlite.MailIntentRecord) {
	if record.MessageID == nil {
		return
	}
	_ = r.apply(ctx, sqlite.FamilyQueued, journalOp("ShowQueuedMailChange", sqlite.ShowQueuedMailChangeOp{OperationID: record.OperationID,
		Kind: string(record.Kind), MessageID: *record.MessageID, Folder: record.ArchiveMailbox, Now: r.seconds()}), nil)
}

// restoreQueuedForDirect puts back a change shown early, before the provider acts on the real copies; true when it
// was shown.
func (r *Router) restoreQueuedForDirect(ctx context.Context, operationID string) bool {
	var out sqlite.RestoreQueuedMailChangeForDirectResult
	if err := r.apply(ctx, sqlite.FamilyQueued, journalOp("RestoreQueuedMailChangeForDirect", sqlite.RestoreQueuedMailChangeForDirectOp{OperationID: operationID}), &out); err != nil {
		return false
	}
	return out.Restored
}

func (r *Router) showConfirmedChange(ctx context.Context, record sqlite.MailIntentRecord, before []sqlite.StableMessageKey) {
	if record.MessageID == nil || record.Route == nil {
		return
	}
	if before == nil {
		before, _ = r.cfg.Store.MessageMailboxKeys(ctx, *record.MessageID)
	}
	if before == nil {
		before = []sqlite.StableMessageKey{}
	}
	_ = r.apply(ctx, sqlite.FamilyQueued, journalOp("RecordConfirmedMailChange", sqlite.RecordConfirmedMailChangeOp{OperationID: record.OperationID,
		Kind: string(record.Kind), MessageID: *record.MessageID, Folder: record.ArchiveMailbox, Route: string(*record.Route), Before: before,
		Now: r.seconds()}), nil)
}

// withdrawSeenChange: a read or unread change that ended without effect shows the provider state again; a change
// shown early is kept when confirmed and put back when it ended without effect.
func (r *Router) withdrawSeenChange(ctx context.Context, record sqlite.MailIntentRecord) {
	switch record.State {
	case sqlite.MailIntentConfirmed:
		_ = r.apply(ctx, sqlite.FamilyQueued, journalOp("SettleQueuedMailChange", sqlite.SettleQueuedMailChangeOp{OperationID: record.OperationID}), nil)
		return
	case sqlite.MailIntentFailed, sqlite.MailIntentUnconfirmed, sqlite.MailIntentUnconfirmedAfterRemoval:
		_ = r.apply(ctx, sqlite.FamilyQueued, journalOp("WithdrawQueuedMailChange", sqlite.WithdrawQueuedMailChangeOp{OperationID: record.OperationID, Now: r.seconds()}), nil)
	default:
		return
	}
	if record.MessageID == nil || (record.Kind != sqlite.MailIntentMarkRead && record.Kind != sqlite.MailIntentMarkUnread) {
		return
	}
	_ = r.apply(ctx, sqlite.FamilyMirror, journalOp("WithdrawSeenIntent", sqlite.WithdrawSeenIntentOp{MessageID: *record.MessageID,
		DesiredSeen: record.Kind == sqlite.MailIntentMarkRead}), nil)
}

func isOperationID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for i, c := range value {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
				return false
			}
		}
	}
	return true
}
