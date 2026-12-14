package router

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail/compose"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Node route (MailIntentRouter.swift "Node", "Draft save stage", "Node plumbing"): sign first, then fix the
// route and store the exact signed bytes in one write (beginMailIntentDispatch), then send them. A 409 is
// answered by replaying the exact bytes once; only a `conflicted` receipt of a never-admitted change whose
// authority epoch has since moved is signed again, once, under a new key.

// pendingReason says why a dispatch left its row pending (scheduling metadata for the drain).
type pendingReason int

const (
	pendingUnavailable pendingReason = iota
	pendingTargetBlocked
	pendingAwaitingLink
	pendingTransient
)

type dispatchResult struct {
	dispatch Dispatch
	pending  pendingReason
}

func result(d Dispatch) dispatchResult { return dispatchResult{dispatch: d} }

func pendingResult(d Dispatch, reason pendingReason) dispatchResult {
	if d.State != sqlite.MailIntentPending {
		reason = pendingUnavailable
	}
	return dispatchResult{dispatch: d, pending: reason}
}

// rowRefusal is a problem of this row that no retry fixes; nil message: transient.
type rowRefusal struct{ message string }

func (e *rowRefusal) Error() string { return "router: " + e.message }

// classifyRowError is Swift's rowRefusal(_:): a row refusal's message, or "" for a transient error.
func classifyRowError(err error) string {
	var refusal *rowRefusal
	switch {
	case errors.As(err, &refusal):
		return refusal.message
	case errors.Is(err, ErrInvalidIntent), isRefusal(err, sqlite.RefusalInvalidMailIntent):
		return cantBeSentMessage
	case isRefusal(err, sqlite.RefusalMessageIdentityMismatch):
		return identityChangedMessage
	case errors.Is(err, sqlite.ErrDraftNotFound):
		return "Draft not found."
	case errors.Is(err, sqlite.ErrDraftConflict):
		return draftChangedMessage
	}
	return ""
}

// dispatchGuarded is Swift's dispatchGuarded: a row refusal fails the row; any other error leaves it pending for a
// later pass.
func (r *Router) dispatchGuarded(ctx context.Context, record sqlite.MailIntentRecord, draft *sqlite.DraftRecord) dispatchResult {
	outcome, err := r.dispatch(ctx, record, draft)
	if err == nil {
		return outcome
	}
	if message := classifyRowError(err); message != "" {
		return result(r.refuse(ctx, record, message))
	}
	return pendingResult(r.describeCurrent(ctx, record), pendingTransient)
}

func (r *Router) dispatch(ctx context.Context, record sqlite.MailIntentRecord, draft *sqlite.DraftRecord) (dispatchResult, error) {
	if record.Kind == sqlite.MailIntentCredentialPush || record.State != sqlite.MailIntentPending || record.Route != nil {
		return result(r.describe(record)), nil
	}
	if !r.claimRow(record.OperationID) {
		return result(r.describeCurrent(ctx, record)), nil
	}
	defer func() {
		r.releaseTargets(record.OperationID)
		r.releaseRow(record.OperationID)
	}()
	if !r.ensureRecovered(ctx) {
		return result(r.describe(record)), nil
	}
	source, err := r.cfg.Store.AccountMailSourceOf(ctx, record.AccountID)
	if err != nil {
		return dispatchResult{}, err
	}
	if !source.IsNodeBacked() {
		return r.dispatchDirectAccount(ctx, record, source)
	}
	if r.notYetDue(record) {
		r.wake(record.AccountID, *record.NotBefore)
		return pendingResult(r.describe(record), pendingTargetBlocked), nil
	}
	if source.IsNodeMode() {
		return r.dispatchNode(ctx, record, source, draft)
	}
	return r.dispatchDirect(ctx, record, draft, source)
}

// sourceBinding is the account's Node and logical mailbox.
func sourceBinding(source sqlite.AccountMailSource) (nodeID string, logical identity.LogicalMailboxID, ok bool) {
	if source.NodeID == nil || source.LogicalMailboxID == nil {
		return "", identity.LogicalMailboxID{}, false
	}
	parsed, err := identity.ParseLogicalMailboxID(*source.LogicalMailboxID)
	if err != nil {
		return "", identity.LogicalMailboxID{}, false
	}
	return *source.NodeID, parsed, true
}

func (r *Router) dispatchNode(ctx context.Context, record sqlite.MailIntentRecord, source sqlite.AccountMailSource, draft *sqlite.DraftRecord) (dispatchResult, error) {
	nodeID, logical, ok := sourceBinding(source)
	if !ok {
		return dispatchResult{}, ErrInvalidIntent
	}
	// A gone or unrenderable draft refuses even while the Node is away.
	var save *sqlite.DraftRecord
	switch record.Kind {
	case sqlite.MailIntentSaveDraft, sqlite.MailIntentSend:
		loaded, err := r.stageDraft(ctx, record, draft)
		if err != nil {
			return dispatchResult{}, err
		}
		save = &loaded
	case sqlite.MailIntentCredentialPush:
		// Credential pushes aren't the router's.
		return result(r.describe(record)), nil
	}
	// A message the mirror hasn't linked yet but may still link waits without asking the Node.
	if save == nil && record.MessageID != nil {
		linked, err := r.cfg.Store.NodeMessageIDOf(ctx, *record.MessageID)
		if err != nil {
			return dispatchResult{}, err
		}
		if linked == "" {
			may, err := r.mirrorMayStillLink(ctx, record, source)
			if err != nil {
				return dispatchResult{}, err
			}
			if may {
				return pendingResult(r.waiting(record, r.cfg.Wording.waitingForMirror()), pendingAwaitingLink), nil
			}
		}
	}
	// A send never started waits only so long for the Node; then it fails, visibly, rather than going out long
	// after "Queued for Sync Node" (or staying queued for ever).
	if r.queuedSendExpiredFor(record) {
		return result(r.refuse(ctx, record, r.cfg.Wording.queuedSendExpired())), nil
	}
	client, ok := r.client(ctx, record.AccountID, nodeID)
	if !ok || !r.settleRetainedReceipt(ctx, client) {
		return result(r.describe(record)), nil
	}
	if save != nil {
		return r.dispatchSave(ctx, record, *save, client, logical, source)
	}
	if record.MessageID == nil {
		return dispatchResult{}, ErrInvalidIntent
	}
	nodeMessageIDs, err := r.cfg.Store.NodeMessageIDsFor(ctx, *record.MessageID, record.OperationID, record.Kind)
	if err != nil {
		return dispatchResult{}, err
	}
	if len(nodeMessageIDs) == 0 {
		// Never Direct: the account is in Node mode.
		may, err := r.mirrorMayStillLink(ctx, record, source)
		if err != nil {
			return dispatchResult{}, err
		}
		if may {
			return pendingResult(r.waiting(record, r.cfg.Wording.waitingForMirror()), pendingAwaitingLink), nil
		}
		return result(r.refuse(ctx, record, r.cfg.Wording.unsynced())), nil
	}
	intent, err := mutationIntent(record.Kind, nodeMessageIDs, record.ArchiveMailbox)
	if err != nil {
		return dispatchResult{}, err
	}
	if intent.Actor, err = journaledActor(record.Actor); err != nil {
		return dispatchResult{}, err
	}
	target := signTarget{intent: &intent}
	encoded := r.encode(ctx, target, record.OperationID, client, logical)
	switch {
	case encoded.unreachable:
		return result(r.describe(record)), nil
	case encoded.refused != "":
		return result(r.refuse(ctx, record, encoded.refused)), nil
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
	begun, ok, err := r.begin(ctx, record, sqlite.MailIntentRouteNode, encoded.bytes, nil, nil)
	if err != nil {
		return dispatchResult{}, err
	}
	if !ok {
		return result(r.describeCurrent(ctx, record)), nil
	}
	// From here on nothing fails the call: the request is leaving.
	current, answer, _ := r.sendSigned(ctx, begun, encoded.bytes, begun.OperationID, target, client, logical)
	return result(r.resolve(ctx, current, answer)), nil
}

func (r *Router) mirrorMayStillLink(ctx context.Context, record sqlite.MailIntentRecord, source sqlite.AccountMailSource) (bool, error) {
	if source.NodeID == nil || source.LogicalMailboxID == nil {
		return false, nil
	}
	bootstrap, err := r.cfg.Store.NodeMirrorBootstrapOf(ctx, record.AccountID)
	if err != nil {
		return false, err
	}
	return sqlite.MirrorMayStillLink(bootstrap, sqlite.NodeMirrorScope{AccountID: record.AccountID, NodeID: *source.NodeID,
		LogicalMailboxID: *source.LogicalMailboxID}), nil
}

// mutationIntent maps a message kind to its own Node change; any other kind is refused, never sent as a delete.
// mutationIntent is the Node operation of a message change: ids are the message's Node copies the change acts on
// (sqlite.NodeMessageIDsFor), sorted and unique as the Node wants them.
func mutationIntent(kind sqlite.MailIntentKind, ids []string, folder *string) (wire.Intent, error) {
	switch kind {
	case sqlite.MailIntentMarkRead:
		return wire.Intent{Kind: wire.IntentSetRead, MessageIDs: ids, Read: true}, nil
	case sqlite.MailIntentMarkUnread:
		return wire.Intent{Kind: wire.IntentSetRead, MessageIDs: ids, Read: false}, nil
	case sqlite.MailIntentArchive:
		return wire.Intent{Kind: wire.IntentArchive, MessageIDs: ids}, nil
	case sqlite.MailIntentDelete:
		return wire.Intent{Kind: wire.IntentDelete, MessageIDs: ids}, nil
	case sqlite.MailIntentFlag:
		return wire.Intent{Kind: wire.IntentSetFlagged, MessageIDs: ids, Flagged: true}, nil
	case sqlite.MailIntentUnflag:
		return wire.Intent{Kind: wire.IntentSetFlagged, MessageIDs: ids, Flagged: false}, nil
	case sqlite.MailIntentMove:
		if folder == nil || *folder == "" {
			return wire.Intent{}, ErrInvalidIntent
		}
		return wire.Intent{Kind: wire.IntentMove, MessageIDs: ids, Path: *folder}, nil
	}
	return wire.Intent{}, ErrInvalidIntent
}

// signTarget is what a (re)sign encodes: a message change, or a draft save.
type signTarget struct {
	intent    *wire.Intent
	save      *sqlite.DraftRecord
	sendLater *SendLaterSave
	// isSend: the save is a send's own save stage (its key journals the send's target revision).
	isSend bool
	// base is the Node draft revision a plain save (or a send's save) expects: the draft's stored base revision
	// (draft_revisions.go), so a save from a stale base is conflicted even after a restart. nil: there is none, and
	// the encoder reads the Node (strict, draftsync.NodeSaveBase): a draft it doesn't have is created (0), one it
	// holds is a conflict (encodeResult.conflict), never saved over its current revision.
	base *string
	// redo: the save stage is redone after a restart, its earlier attempt's answer lost (resumeSave). With no base,
	// that attempt was a create from 0 (one of a draft the Node held was never signed), so the Node at the revision
	// a create leaves holds this save's own (draftsync.NodeSaveBase).
	redo bool
	// send is a send's send stage.
	send *sendSign
}

type encodeResult struct {
	bytes       []byte
	unreachable bool
	refused     string
	// conflict: a save with no base of a draft the Node holds (wire.DraftBaseConflict); nothing was signed.
	conflict *sqlite.DraftRevisionConflict
}

// encode signs target under key with a fresh encoder (never kept across dispatches).
func (r *Router) encode(ctx context.Context, target signTarget, key string, client NodeClient, logical identity.LogicalMailboxID) encodeResult {
	encoder := wire.NewEncoder(client)
	encoder.SetWording(wire.Wording{Hosted: r.cfg.Wording.Hosted})
	var signed []byte
	var err error
	switch {
	case target.send != nil:
		signed, err = encoder.SendOperation(ctx, target.send.draftID, target.send.revision, logical, key)
	case target.intent != nil:
		signed, err = encoder.Operation(ctx, *target.intent, logical, key)
	case target.save != nil:
		// A Send Later save expects its own base; any other save (and a Send Later one without a base) the stored
		// one, else what the Node holds decides.
		expected, markdown := target.base, false
		if target.sendLater != nil {
			markdown = target.sendLater.CarriesMarkdown
			if target.sendLater.BaseRevision != nil {
				expected = target.sendLater.BaseRevision
			}
		}
		// With none, the encoder reads the Node (strict: draftsync.NodeSaveBase).
		encoder.SetStrictDraftBase(true, target.redo)
		signed, err = encoder.SaveOperation(ctx, wireDraft(*target.save), expected, markdown, logical, key)
	default:
		return encodeResult{refused: r.cfg.Wording.refused()}
	}
	if err == nil {
		return encodeResult{bytes: signed}
	}
	return r.classifyEncodeFailure(err)
}

// classifyEncodeFailure is Swift's: nothing was dispatched, so only an authoritative answer about this account or
// draft refuses; anything else means "not reachable now".
func (r *Router) classifyEncodeFailure(err error) encodeResult {
	var refusal *wire.EncodeError
	var response *wire.ResponseError
	var noBase *wire.DraftBaseConflict
	switch {
	case errors.As(err, &noBase):
		// No base, and the Node holds the draft: a conflict, never a save over its current revision.
		return encodeResult{conflict: &sqlite.DraftRevisionConflict{Where: sqlite.DraftConflictNode, Current: noBase.Revision}}
	case errors.As(err, &refusal):
		switch refusal.Kind {
		case wire.ErrorDraftRefusal, wire.ErrorNotFound:
			return encodeResult{refused: refusal.Message}
		}
	case errors.As(err, &response):
		switch {
		case response.Kind == wire.KindNotFound:
			return encodeResult{refused: r.cfg.Wording.theNameCapitalized() + " doesn't have this draft yet."}
		case response.Kind == wire.KindProblem && response.Category == wire.ProblemInvalidRequest:
			return encodeResult{refused: r.cfg.Wording.refused()}
		}
	}
	return encodeResult{unreachable: true}
}

func wireDraft(d sqlite.DraftRecord) wire.Draft {
	return wire.Draft{ID: d.ID, From: d.From, To: d.To, Cc: d.Cc, Bcc: d.Bcc, Subject: d.Subject, BodyPlain: d.BodyPlain,
		BodyMarkdown: d.BodyMarkdown, InReplyTo: d.InReplyTo, References: d.References,
		Attachments: composeAttachments(d.Attachments), RecipientNames: d.RecipientNames}
}

func composeAttachments(attachments []sqlite.DraftAttachment) []compose.Attachment {
	var out []compose.Attachment
	for _, a := range attachments {
		out = append(out, compose.Attachment{ID: a.ID, Filename: a.Filename, MIMEType: a.MIMEType, Data: a.Data})
	}
	return out
}

// renderable refuses a draft the renderer can't render (no retry fixes it): a row refusal, never "the Node is
// unreachable".
func renderable(d sqlite.DraftRecord, now time.Time) error {
	_, err := compose.Render(compose.Draft{ID: d.ID, From: d.From, To: d.To, Cc: d.Cc, Bcc: d.Bcc, Subject: d.Subject,
		BodyPlain: d.BodyPlain, BodyMarkdown: d.BodyMarkdown, InReplyTo: d.InReplyTo, References: d.References,
		Attachments: composeAttachments(d.Attachments), RecipientNames: d.RecipientNames}, compose.DateHeader(now))
	var invalid *compose.ValidationError
	if errors.As(err, &invalid) {
		return &rowRefusal{message: invalid.Message}
	}
	return nil
}

// nodeAnswer is the Node's answer to one post.
type nodeAnswer struct {
	state    string // a mutation result's state
	conflict bool   // 409 conflict (the key bound to other bytes, or a deterministic conflict)
	refused  string // an authoritative refusal's message
}

func (a nodeAnswer) ambiguous() bool { return a.state == "" && !a.conflict && a.refused == "" }

// post sends exact signed bytes once. After an error that may have crossed dispatch, the session's retained
// answer is settled once.
func (r *Router) post(ctx context.Context, signed []byte, key string, client NodeClient) nodeAnswer {
	response, err := client.Send(ctx, nodeclient.Request{Method: http.MethodPost, Path: "/v1/mutations", Body: wire.MutationRequestBody(signed)})
	if err == nil {
		answer := wire.ClassifyMutationResponse(response)
		switch answer.Kind {
		case wire.AnswerResult:
			if answer.Result.IdempotencyKey == key {
				return nodeAnswer{state: answer.Result.State}
			}
			return nodeAnswer{}
		case wire.AnswerConflict:
			return nodeAnswer{conflict: true}
		case wire.AnswerNotFound:
			return nodeAnswer{refused: r.cfg.Wording.theNameCapitalized() + " couldn't find this message."}
		case wire.AnswerInvalidRequest:
			return nodeAnswer{refused: r.cfg.Wording.refused()}
		case wire.AnswerSendingLimit:
			return nodeAnswer{refused: sendingLimitMessage}
		}
	}
	// Ambiguous: settle the session's retained request if it can.
	retained, err := client.ReconcilePending(ctx)
	if err == nil && retained != nil {
		answer := wire.ClassifyMutationResponse(*retained)
		if answer.Kind == wire.AnswerResult {
			if answer.Result.IdempotencyKey == key {
				return nodeAnswer{state: answer.Result.State}
			}
			r.attachReceipt(ctx, answer.Result)
		}
	}
	return nodeAnswer{}
}

// sendingLimitMessage is SendingLimitRefusal.sendingMessage (a hosted Node's cap refuses before recording).
const sendingLimitMessage = "This message has more recipients than Plainpost Sync allows."

// settleRetainedReceipt settles a mutation the session retained from an earlier dispatch and attaches its receipt
// to its own intent. False when the Node can't be reached (an error, or a retained unavailable or unauthorized
// problem); a definite but foreign answer lets the change go on.
func (r *Router) settleRetainedReceipt(ctx context.Context, client NodeClient) bool {
	retained, err := client.ReconcilePending(ctx)
	if err != nil {
		return !unreachableError(err)
	}
	if retained != nil {
		if answer := wire.ClassifyMutationResponse(*retained); answer.Kind == wire.AnswerResult {
			r.attachReceipt(ctx, answer.Result)
		} else if unreachableProblem(*retained) {
			return false
		}
	}
	return true
}

// unreachableProblem: a retained non-result answer that says the Node can't take the change now (Swift's
// problem(.unavailable) and problem(.unauthorized), a 5xx without a problem body included), whether the session
// handed it back as an answer or as an error.
func unreachableProblem(response nodeclient.Response) bool {
	failure := wire.NewResponseError(response)
	return failure.Kind == wire.KindProblem && (failure.Category == wire.ProblemUnavailable || failure.Category == wire.ProblemUnauthorized)
}

// unreachableError: the request couldn't be settled for a passing reason (the Node or the lane).
func unreachableError(err error) bool {
	for _, target := range []error{nodeclient.ErrNodeUnreachable, nodeclient.ErrTransportFailure, nodeclient.ErrTransportFailureAfterDispatch,
		nodeclient.ErrAuthenticationRejected, nodeclient.ErrLaneSuspended, nodeclient.ErrLaneInvalidated, nodeclient.ErrApplicationResultUncertain,
		context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// sendSigned sends signed bytes: a 409 is replayed once with the exact bytes; a `conflicted` receipt of a row still
// dispatching whose authority epoch moved is signed again once under a new key, journaled before it leaves.
func (r *Router) sendSigned(ctx context.Context, record sqlite.MailIntentRecord, signed []byte, key string, target signTarget,
	client NodeClient, logical identity.LogicalMailboxID) (sqlite.MailIntentRecord, nodeAnswer, []byte) {
	answer := r.post(ctx, signed, key, client)
	if answer.conflict {
		answer = r.post(ctx, signed, key, client)
	}
	if answer.state != "conflicted" || record.State != sqlite.MailIntentDispatching || !r.authorityEpochMoved(ctx, signed, client, logical) {
		return record, answer, signed
	}
	newKey := rekey(key)
	fresh := r.encode(ctx, target, newKey, client, logical)
	if fresh.bytes == nil {
		return record, answer, signed
	}
	updated, ok := r.journalSigned(ctx, record, target, newKey, fresh.bytes)
	if !ok {
		return record, answer, signed
	}
	second := r.post(ctx, fresh.bytes, newKey, client)
	if second.conflict {
		second = r.post(ctx, fresh.bytes, newKey, client)
	}
	return updated, second, fresh.bytes
}

// journalSigned journals a (re)signed key and, for a message change or a send stage, its exact bytes; a send's save
// stage journals its key with the send's target revision.
func (r *Router) journalSigned(ctx context.Context, record sqlite.MailIntentRecord, target signTarget, key string, signed []byte) (sqlite.MailIntentRecord, bool) {
	var updated sqlite.MailIntentRecord
	var err error
	if target.save != nil {
		var revision *string
		if target.isSend {
			sendRevision, ok := wire.RevisionAfterSave(signed)
			if !ok {
				return record, false
			}
			revision = &sendRevision
		}
		updated, err = r.applyRecord(ctx, "StoreMailIntentSaveKey", sqlite.StoreMailIntentSaveKeyOp{OperationID: record.OperationID, IdempotencyKey: key,
			SendRevision: revision, Now: r.seconds()})
		if err == nil {
			r.mu.Lock()
			r.inflightSaves[record.OperationID] = signed
			r.mu.Unlock()
		}
	} else {
		updated, err = r.applyRecord(ctx, "StoreMailIntentOperation", sqlite.StoreMailIntentOperationOp{OperationID: record.OperationID, IdempotencyKey: key,
			CanonicalOperation: signed, Now: r.seconds()})
	}
	if err != nil {
		return record, false
	}
	r.changed()
	return updated, true
}

// authorityEpochMoved: the Node now lists a newer authority epoch for the mailbox, on any of the account's
// assignments, than the one the bytes were signed under, so a `conflicted` receipt came from the stale epoch, before
// any child ran.
func (r *Router) authorityEpochMoved(ctx context.Context, signed []byte, client NodeClient, logical identity.LogicalMailboxID) bool {
	operation, err := wire.DecodeOperation(signed)
	if err != nil {
		return false
	}
	accounts, err := wire.ReadMailAccounts(ctx, client)
	if err != nil {
		return false
	}
	for _, account := range accounts {
		if account.Logical != logical {
			continue
		}
		for _, assignment := range account.Assignments {
			if assignment.AuthorityEpoch > operation.AuthorityEpoch {
				return true
			}
		}
	}
	return false
}

// signedFor: the bytes were signed for this Node and logical mailbox.
func signedFor(signed []byte, nodeID string, logical identity.LogicalMailboxID) bool {
	operation, err := wire.DecodeOperation(signed)
	return err == nil && equalFoldASCII(operation.NodeID, nodeID) && operation.Logical == logical
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// draftFor is the draft a save delivers: the one given, else the stored one.
func (r *Router) draftFor(ctx context.Context, record sqlite.MailIntentRecord, draft *sqlite.DraftRecord) (sqlite.DraftRecord, error) {
	if draft != nil {
		return *draft, nil
	}
	if record.DraftID == nil {
		return sqlite.DraftRecord{}, ErrInvalidIntent
	}
	stored, found, err := r.cfg.Store.LoadDraft(ctx, *record.DraftID)
	if err != nil {
		return sqlite.DraftRecord{}, err
	}
	if !found {
		return sqlite.DraftRecord{}, sqlite.ErrDraftNotFound
	}
	return stored, nil
}
