package router

import (
	"context"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Node draft save stage (MailIntentRouter.swift "Draft save stage"): a save is signed, its key journaled with
// the route, and sent; its bytes carry the message body, so they are never stored, only kept in this process's
// memory. After a restart a save stage is redone under a fresh key derived from the journaled one (a save of the
// same content is idempotent). A send's save stage is this one under SaveKey; its send stage is send.go's.

func sendLaterOf(record sqlite.MailIntentRecord) *SendLaterSave {
	if record.Kind != sqlite.MailIntentSaveDraft || (record.SendLaterBaseRevision == nil && !record.SendLaterCarriesMarkdown) {
		return nil
	}
	return &SendLaterSave{BaseRevision: record.SendLaterBaseRevision, CarriesMarkdown: record.SendLaterCarriesMarkdown}
}

// dispatchSave signs the draft save (a send's under SaveKey, with the revision it produces), journals its key with
// the route, and sends it.
func (r *Router) dispatchSave(ctx context.Context, record sqlite.MailIntentRecord, draft sqlite.DraftRecord, client NodeClient,
	logical identity.LogicalMailboxID, source sqlite.AccountMailSource) (dispatchResult, error) {
	isSend := record.Kind == sqlite.MailIntentSend
	key := record.OperationID
	if isSend {
		key = SaveKey(record.OperationID)
	}
	target := signTarget{save: &draft, sendLater: sendLaterOf(record), isSend: isSend, base: r.saveBase(ctx, draft.ID)}
	encoded := r.encode(ctx, target, key, client, logical)
	switch {
	case encoded.unreachable:
		return result(r.describe(record)), nil
	case encoded.refused != "":
		return result(r.refuse(ctx, record, encoded.refused)), nil
	case encoded.conflict != nil:
		refused := r.refuse(ctx, record, r.conflictMessage(record))
		if refused.Outcome == OutcomeFailed {
			refused.DraftConflict = encoded.conflict
		}
		return result(refused), nil
	}
	revision, ok := revisionFor(record, encoded.bytes)
	if !ok {
		return result(r.refuse(ctx, record, r.cfg.Wording.refused())), nil
	}
	if err := r.replayOlderNodeChanges(ctx, record, source, client); err != nil {
		return dispatchResult{}, err
	}
	if waiting, err := r.waitsForEarlierChange(ctx, record, sqlite.MailIntentRouteNode, source); err != nil || waiting != nil {
		if err != nil {
			return dispatchResult{}, err
		}
		return *waiting, nil
	}
	begun, ok, err := r.begin(ctx, record, sqlite.MailIntentRouteNode, nil, &key, revision)
	if err != nil {
		return dispatchResult{}, err
	}
	if !ok {
		return result(r.describeCurrent(ctx, record)), nil
	}
	r.mu.Lock()
	r.inflightSaves[begun.OperationID] = encoded.bytes
	r.mu.Unlock()
	return result(r.saveStage(ctx, begun, encoded.bytes, key, draft, client, logical)), nil
}

func (r *Router) saveStage(ctx context.Context, record sqlite.MailIntentRecord, signed []byte, key string, draft sqlite.DraftRecord,
	client NodeClient, logical identity.LogicalMailboxID) Dispatch {
	target := signTarget{save: &draft, sendLater: sendLaterOf(record), isSend: record.Kind == sqlite.MailIntentSend, base: r.saveBase(ctx, draft.ID)}
	current, answer, sent := r.sendSigned(ctx, record, signed, key, target, client, logical)
	for replays := 0; answer.state == "pending" && replays < r.replays; replays++ {
		if err := r.sleep(ctx, pendingSaveReplayPause); err != nil {
			break
		}
		answer = r.post(ctx, sent, current.IdempotencyKey, client)
	}
	r.recordSaveBase(ctx, draft.ID, sent, answer)
	if refreshed, err := r.cfg.Store.MailIntent(ctx, current.OperationID); err == nil && refreshed != nil {
		current = *refreshed
	}
	dispatch := r.afterSave(ctx, current, answer, draft, client, logical)
	// A save the Node took names the revision it leaves the draft at.
	if current.Kind == sqlite.MailIntentSaveDraft && dispatch.Outcome == OutcomeConfirmed && dispatch.Route != nil &&
		*dispatch.Route == sqlite.MailIntentRouteNode {
		if pin, ok := wire.PinAfterSave(sent); ok {
			dispatch.SavedRevision, dispatch.SavedDigest = pin.Revision, pin.Digest
		} else if revision, ok := wire.RevisionAfterSave(sent); ok {
			dispatch.SavedRevision = revision
		}
	}
	return dispatch
}

// afterSave records a draft save's answer. A save that didn't apply had no effect, and a send whose own operation
// was never stored provably never left, so both may fail (and unlock the draft) from any state. A send's applied
// save goes on to its send stage.
func (r *Router) afterSave(ctx context.Context, record sqlite.MailIntentRecord, answer nodeAnswer, draft sqlite.DraftRecord,
	client NodeClient, logical identity.LogicalMailboxID) Dispatch {
	isSend := record.Kind == sqlite.MailIntentSend
	dispatching := record.State == sqlite.MailIntentDispatching
	refusedSave := r.cfg.Wording.refused()
	if isSend {
		refusedSave = r.cfg.Wording.sendNeverLeft()
	}
	switch {
	case answer.state == "applied":
		r.forgetSave(record.OperationID)
		if !isSend {
			return r.recordOutcome(ctx, record, sqlite.MailIntentConfirmed, OutcomeConfirmed, "", nil)
		}
		if record.SendRevision == nil {
			return r.unsentYet(ctx, record)
		}
		return r.sendStage(ctx, record, draft, *record.SendRevision, client, logical)
	case answer.state == "conflicted":
		// The draft isn't at the revision the save expected: another device saved it since, or sent or discarded it.
		r.forgetSave(record.OperationID)
		failed := r.failSaveStage(ctx, record, r.conflictMessage(record))
		if failed.Outcome == OutcomeFailed {
			failed.DraftConflict = r.nodeDraftConflict(ctx, client, draft.ID)
		}
		return failed
	case answer.state == "rejected" || answer.conflict:
		r.forgetSave(record.OperationID)
		return r.failSaveStage(ctx, record, refusedSave)
	case answer.refused != "":
		r.forgetSave(record.OperationID)
		if isSend {
			return r.failSaveStage(ctx, record, refusedSave)
		}
		return r.failSaveStage(ctx, record, answer.refused)
	case answer.state == "recorded" && !isSend && dispatching:
		// The Node recorded this very save and finishes it itself. A Send Later save is taken: scheduling goes on.
		admitted := r.recordOutcome(ctx, record, sqlite.MailIntentAdmitted, OutcomeWaitingForNode, "", nil)
		if sendLaterOf(record) != nil {
			admitted.Outcome = OutcomeConfirmed
		}
		return admitted
	case answer.state == "pending" && !isSend && dispatching:
		// Nothing recorded yet: still saving, replayed later.
		return r.recordOutcome(ctx, record, sqlite.MailIntentAdmitted, OutcomeWaitingForNode, "", nil)
	case answer.state == "pending" || answer.state == "recorded":
		// A send whose save is still on its way: its send step was never signed, so it is queued, not "may have
		// been sent". The row settles like any uncertain one (the save is replayed, then the send follows).
		if dispatching {
			return r.recordOutcome(ctx, record, sqlite.MailIntentUncertain, OutcomeWaitingForNode, "", nil)
		}
		return r.describe(record)
	}
	// The save may still land; a send was never dispatched.
	if dispatching {
		return r.recordOutcome(ctx, record, sqlite.MailIntentUncertain, OutcomeUncertain, "", nil)
	}
	return r.describe(record)
}

// resumeSave settles a save stage with no stored bytes: a gone, changed or unrenderable draft fails it (a send never
// left); a send whose save applied is sent at its revision; a save this process posted is replayed exactly;
// otherwise the save is redone under a fresh key, then a send follows at the new save's revision.
func (r *Router) resumeSave(ctx context.Context, record sqlite.MailIntentRecord, client NodeClient, logical identity.LogicalMailboxID) {
	draft, err := r.stageDraft(ctx, record, nil)
	if err != nil {
		if message := classifyRowError(err); message != "" {
			r.forgetSave(record.OperationID)
			r.forgetAppliedSave(record.OperationID)
			r.failSaveStage(ctx, record, r.stageFailure(record, message))
		}
		return
	}
	if record.Kind == sqlite.MailIntentSend {
		if revision, ok := r.appliedSave(record.OperationID); ok {
			r.sendStage(ctx, record, draft, revision, client, logical)
			return
		}
	}
	r.mu.Lock()
	posted := r.inflightSaves[record.OperationID]
	r.mu.Unlock()
	if posted != nil {
		answer := r.post(ctx, posted, record.IdempotencyKey, client)
		r.recordSaveBase(ctx, draft.ID, posted, answer)
		r.afterSave(ctx, record, answer, draft, client, logical)
		return
	}
	newKey := rekey(record.IdempotencyKey)
	target := signTarget{save: &draft, sendLater: sendLaterOf(record), isSend: record.Kind == sqlite.MailIntentSend, base: r.saveBase(ctx, draft.ID),
		redo: true}
	encoded := r.encode(ctx, target, newKey, client, logical)
	switch {
	case encoded.refused != "":
		// The redone save was refused before it left: a send never left.
		r.failSaveStage(ctx, record, r.stageFailure(record, encoded.refused))
	case encoded.conflict != nil:
		// No base, and the Node holds the draft past what this save's lost create left: never saved over.
		r.failSaveStage(ctx, record, r.conflictMessage(record))
	case encoded.bytes != nil:
		if updated, ok := r.journalSigned(ctx, record, target, newKey, encoded.bytes); ok {
			r.saveStage(ctx, updated, encoded.bytes, newKey, draft, client, logical)
		}
	}
}

func (r *Router) forgetSave(operationID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.inflightSaves, operationID)
}

// sleep waits d on the injected clock (Config.Sleep overrides it).
func (r *Router) sleep(ctx context.Context, d timeDuration) error {
	if r.cfg.Sleep != nil {
		return r.cfg.Sleep(ctx, d)
	}
	timer := r.cfg.Clock.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// draftChangedElsewhereMessage is a plain draft save the Node refused by its revision.
const draftChangedElsewhereMessage = "This draft changed on another device. Keep your version, or keep both."

// conflictMessage is a save refused by its revision: a plain save's, or a send's that never left.
func (r *Router) conflictMessage(record sqlite.MailIntentRecord) string {
	if record.Kind == sqlite.MailIntentSend {
		return r.cfg.Wording.sendNeverLeft()
	}
	return draftChangedElsewhereMessage
}

// saveBase is the Node draft revision a save of draftID expects: its stored base, when known (nil otherwise, and on
// a read error: the encoder then decides from what the Node holds, wire.Encoder.SetStrictDraftBase).
func (r *Router) saveBase(ctx context.Context, draftID string) *string {
	state, found, err := r.cfg.Store.DraftRevisionOf(ctx, draftID)
	if err != nil || !found || state.BaseRevision <= 0 {
		return nil
	}
	base := strconv.FormatInt(state.BaseRevision, 10)
	return &base
}

// recordSaveBase records the revision a save the Node applied, or recorded to finish itself, leaves the draft at
// (its expected revision + 2): the base of the draft's next save. Best effort: a failed write leaves the old base,
// and the next save conflicts rather than overwrites.
func (r *Router) recordSaveBase(ctx context.Context, draftID string, signed []byte, answer nodeAnswer) {
	if answer.state != "applied" && answer.state != "recorded" {
		return
	}
	revision, ok := wire.RevisionAfterSave(signed)
	if !ok {
		return
	}
	if n, err := strconv.ParseInt(revision, 10, 64); err == nil {
		_ = r.cfg.Store.RecordNodeDraftBase(context.WithoutCancel(ctx), draftID, n)
	}
}

// nodeDraftConflict is a conflicted save's conflict: the Node's current revision of the draft (0 when it has none
// any more, or when it can't be read now).
func (r *Router) nodeDraftConflict(ctx context.Context, client NodeClient, draftID string) *sqlite.DraftRevisionConflict {
	conflict := &sqlite.DraftRevisionConflict{Where: sqlite.DraftConflictNode}
	if state, err := wire.ReadDraftState(ctx, client, draftID); err == nil {
		if n, err := strconv.ParseInt(state.Revision, 10, 64); err == nil && n > 0 {
			conflict.Current = n
		}
	}
	return conflict
}
