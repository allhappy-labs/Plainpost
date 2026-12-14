package router

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Sends (MailIntentRouter.swift sendIntent, the send half of "Draft save stage", sendStage; P6-r2). A send is the
// draft save then the send, under one journal row:
//   - the approved content hash is journaled with the row; every dispatch re-reads the stored draft and refuses it
//     (draftChanged) unless its content still has that hash;
//   - Node route: the save is signed under a key derived from the row's (SaveKey) and the revision the save
//     produces is journaled with the route in one write (begin); once the save applied, the send is signed at that
//     revision under the row's own operation ID, its bytes (IDs and a revision, no body) stored before they
//     leave, so a restart settles it by exact replay. The row becomes `admitted` only when the Node admits the send
//     itself; a save that never applied provably never sent, so it fails with the draft kept in Drafts;
//   - a send never started waits QueuedSendLifetime for an unreachable Node, then fails ("waited for over an
//     hour"), rather than going out long after "Queued for Sync Node";
//   - Direct route (fallback): the device outbox sends the approved content (EngineDirect.Send → SendDraft), its
//     DirectSendIntent states making it at most once; an ambiguous outcome stays `dispatching(direct)`.
// A draft with a send queued, in flight or done is locked (ErrSendInProgress).

// SendIntent journals and dispatches a send of the stored draft draftID. approvedContentHash is the content the
// user (or an approval) approved; nil is the draft's current content. operationID "" is a fresh one; a caller that
// may retry (an approved-send job) passes a stable one and gets its stored row again.
func (r *Router) SendIntent(ctx context.Context, draftID string, approvedContentHash *string, operationID string) (Dispatch, error) {
	draft, found, err := r.cfg.Store.LoadDraft(ctx, draftID)
	if err != nil {
		return Dispatch{}, err
	}
	if !found {
		return Dispatch{}, sqlite.ErrDraftNotFound
	}
	hash := draft.ContentHash()
	if approvedContentHash != nil {
		hash = *approvedContentHash
	}
	return r.journalAndDispatch(ctx, journalEntry{account: draft.AccountID, kind: sqlite.MailIntentSend, draftID: &draft.ID,
		contentHash: &hash, operationID: operationID})
}

// SaveKey is MailIntentRouter.saveKey(for:): the key a send's draft save is signed under.
func SaveKey(operationID string) string {
	return OperationIDDerivedFrom("plainpost.mail-intent.save-before-send\x00" + operationID)
}

func (w Wording) yourName() string {
	if w.Hosted {
		return "Plainpost Sync"
	}
	return "your own server"
}

// sendNeverLeft is sendNeverLeftMessage: a send whose draft the Node couldn't save never left.
func (w Wording) sendNeverLeft() string {
	return "This message wasn't sent: " + w.theName() + " couldn't save its draft. It's still in Drafts."
}

// queuedSendExpired is queuedSendExpiredMessage.
func (w Wording) queuedSendExpired() string {
	return "This message wasn't sent: it waited for " + w.yourName() + " for over an hour. It's still in Drafts."
}

const sendNotSentPrefix = "This message wasn't sent: "

// approvedDraft is the draft a send delivers: re-read from the store and refused unless its content still has the
// journaled, approved hash (draftChanged), and renderable.
func (r *Router) approvedDraft(ctx context.Context, record sqlite.MailIntentRecord) (sqlite.DraftRecord, error) {
	if record.ContentHash == nil {
		return sqlite.DraftRecord{}, ErrInvalidIntent
	}
	current, err := r.draftFor(ctx, record, nil)
	if err != nil {
		return sqlite.DraftRecord{}, err
	}
	if current.ContentHash() != *record.ContentHash {
		return sqlite.DraftRecord{}, sqlite.ErrDraftConflict
	}
	if err := renderable(current, r.now()); err != nil {
		return sqlite.DraftRecord{}, err
	}
	return current, nil
}

// queuedSendExpiredFor: a send never started that has waited past QueuedSendLifetime.
func (r *Router) queuedSendExpiredFor(record sqlite.MailIntentRecord) bool {
	if record.Kind != sqlite.MailIntentSend {
		return false
	}
	return r.seconds()-record.CreatedAt > QueuedSendLifetime.Seconds()
}

// sendStage encodes, stores and dispatches a send at the revision its approved save produced. record is
// `dispatching`, or `uncertain`/`admitted` when a settle resumes it.
func (r *Router) sendStage(ctx context.Context, record sqlite.MailIntentRecord, draft sqlite.DraftRecord, revision string, client NodeClient,
	logical identity.LogicalMailboxID) Dispatch {
	target := signTarget{send: &sendSign{draftID: draft.ID, revision: revision}}
	encoded := r.encode(ctx, target, record.OperationID, client, logical)
	switch {
	case encoded.bytes != nil:
		// The send's bytes are stored before they leave, so a restart can still settle it.
		stored, err := r.applyRecord(ctx, "StoreMailIntentOperation", sqlite.StoreMailIntentOperationOp{OperationID: record.OperationID,
			IdempotencyKey: record.OperationID, CanonicalOperation: encoded.bytes, Now: r.seconds()})
		if err != nil {
			r.rememberAppliedSave(record.OperationID, revision)
			return r.unsentYet(ctx, record)
		}
		r.forgetAppliedSave(record.OperationID)
		r.changed()
		current, answer, _ := r.sendSigned(ctx, stored, encoded.bytes, record.OperationID, target, client, logical)
		return r.resolve(ctx, current, answer)
	case encoded.unreachable:
		// Not sent yet; a later settle signs it at the same revision.
		r.rememberAppliedSave(record.OperationID, revision)
		return r.unsentYet(ctx, record)
	}
	// The send was never signed, so it never left.
	r.forgetAppliedSave(record.OperationID)
	return r.failSaveStage(ctx, record, sendNotSentPrefix+encoded.refused)
}

// unsentYet: a send whose own operation isn't stored or sent yet, from a dispatch in flight.
func (r *Router) unsentYet(ctx context.Context, record sqlite.MailIntentRecord) Dispatch {
	if record.State == sqlite.MailIntentDispatching {
		return r.recordOutcome(ctx, record, sqlite.MailIntentUncertain, OutcomeUncertain, "", nil)
	}
	return r.describe(record)
}

func (r *Router) rememberAppliedSave(operationID, revision string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.appliedSaves[operationID] = revision
}

func (r *Router) forgetAppliedSave(operationID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.appliedSaves, operationID)
}

func (r *Router) appliedSave(operationID string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	revision, ok := r.appliedSaves[operationID]
	return revision, ok
}

// stageDraft is the draft a save stage delivers: a send's approved content, a draft save's stored draft.
func (r *Router) stageDraft(ctx context.Context, record sqlite.MailIntentRecord, draft *sqlite.DraftRecord) (sqlite.DraftRecord, error) {
	if record.Kind == sqlite.MailIntentSend {
		return r.approvedDraft(ctx, record)
	}
	loaded, err := r.draftFor(ctx, record, draft)
	if err != nil {
		return sqlite.DraftRecord{}, err
	}
	if err := renderable(loaded, r.now()); err != nil {
		return sqlite.DraftRecord{}, err
	}
	return loaded, nil
}

// stageFailure is a save stage's refusal as the user reads it: a send never left.
func (r *Router) stageFailure(record sqlite.MailIntentRecord, message string) string {
	if record.Kind == sqlite.MailIntentSend {
		return sendNotSentPrefix + message
	}
	return message
}

// sendSign is a send's signing target: the draft at the revision its approved save produced.
type sendSign struct {
	draftID  string
	revision string
}

// revisionFor is a send's target revision from its save bytes (nil for a draft save); ok false: a send whose save
// names no revision can't be sent.
func revisionFor(record sqlite.MailIntentRecord, signed []byte) (*string, bool) {
	if record.Kind != sqlite.MailIntentSend {
		return nil, true
	}
	revision, ok := wire.RevisionAfterSave(signed)
	if !ok {
		return nil, false
	}
	return &revision, true
}
