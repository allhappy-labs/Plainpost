package actions

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/agentgrants"
	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/policy/actionpolicy"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// The approval queue (agent-actions #71; README, "The approval queue"). A PerformAction whose decision is queue (an
// unattended run, an outside agent over its limits) is held, not run: Hold journals it with its card facts and its
// actor, and answers waitingForApproval with the approval's ID. A person answers it in either app
// (AnswerActionApproval): deny drops it; approve decides it again now, as the same policy would for its proposer on
// the targets as they are now, the person's answer standing for a confirm or a queue verdict, and runs it through
// the same executor (execute) or, when the decision is now deny, refuses it. An answer can narrow the targets, never
// widen them. A held change past its lifetime expires: nothing runs. The rows are durable (schema 26), so a held
// change and its answer outlive a restart and a store bump.
//
// The state machine (state, its transitions and who makes them):
//
//	waiting  --person: deny-->              denied
//	waiting  --person: approve, re-decided allow/confirm/queue--> approved (result kept once the run answers)
//	waiting  --person: approve, re-decided deny-->               refused (the reason; nothing ran)
//	waiting  --clock: past expiresAt-->     expired
//
// Every other answer to an answered or expired approval is refused; the same answer again answers it as it stands
// (an approved one whose result wasn't kept runs again under its run key, journaling nothing twice). The run key is an
// HMAC of the approval under the executor's secret key, written with the approval: no caller can predict it and claim
// it first, and a retry after a restart (another executor key) runs under the key the approval took. One answer to an
// approval is handled at a time (approvalLocks): two approvals at once run it once. A retry of the held request
// answers the record's answer (heldAnswer), and an identical proposal from the same owner while one waits is that
// one (the store keeps its key).

// ApprovalLifetime is how long a held change waits for an answer: a send request's (sendrequest.ApprovalLifetime).
const ApprovalLifetime = 24 * time.Hour

// The approval queue's bounds: waiting changes per owner (a grant, or the app's own runner) and in all.
const (
	MaxWaitingPerOwner = 25
	MaxWaiting         = 200
)

// The approval queue's denial reasons, beside actionpolicy's.
const (
	// ReasonApprovalQueueFull: as many changes as allowed wait for an answer already.
	ReasonApprovalQueueFull = "approval_queue_full"
	// ReasonApprovalDenied: a retry of a held request a person declined.
	ReasonApprovalDenied = "approval_denied"
	// ReasonApprovalExpired: a retry of a held request no one answered within its lifetime.
	ReasonApprovalExpired = "approval_expired"
	// ReasonNoTargets: none of the held change's targets is stored any more (an approved one refused).
	ReasonNoTargets = "no_targets"
	// ReasonSourceChanged: a target's account moved past an expectedSources generation since it was held.
	ReasonSourceChanged = "source_changed"
)

// ErrApprovalNotFound: no approval has the ID (not_found).
var ErrApprovalNotFound = errors.New("No held change has this approval ID.")

// ErrGrantUnreadable: the approved run couldn't read its proposer's grant (a store error, store_unavailable). Nothing
// ran and the record stays approved without a result: the same answer again runs it.
var ErrGrantUnreadable = errors.New("Couldn't check the client's approval: try again.")

// approvalLocks holds one answer per approval at a time.
type approvalLocks struct {
	mu   sync.Mutex
	held map[string]*approvalLock
}

type approvalLock struct {
	sync.Mutex
	users int
}

// lock waits for id's answer in progress, if any, and answers the unlock.
func (l *approvalLocks) lock(id string) func() {
	l.mu.Lock()
	if l.held == nil {
		l.held = map[string]*approvalLock{}
	}
	entry := l.held[id]
	if entry == nil {
		entry = &approvalLock{}
		l.held[id] = entry
	}
	entry.users++
	l.mu.Unlock()
	entry.Lock()
	return func() {
		entry.Unlock()
		l.mu.Lock()
		if entry.users--; entry.users == 0 {
			delete(l.held, id)
		}
		l.mu.Unlock()
	}
}

// ForbiddenError is an answer the core takes from no one but a person (forbidden).
type ForbiddenError struct{ Message string }

func (e *ForbiddenError) Error() string { return e.Message }

// ApprovalStore is the approval queue's half of the store (*sqlite.DB).
type ApprovalStore interface {
	HoldActionApproval(ctx context.Context, hold sqlite.ApprovalHold) (sqlite.ActionApprovalRecord, int64, error)
	ActionApproval(ctx context.Context, id string) (*sqlite.ActionApprovalRecord, error)
	// HeldActionApproval is the approval a request's approval ID holds (its own or the one its identical proposal
	// joined) and the fingerprint it held, nil when none.
	HeldActionApproval(ctx context.Context, id string) (*sqlite.ActionApprovalRecord, string, error)
	AnswerActionApproval(ctx context.Context, answer sqlite.ApprovalAnswer) (sqlite.ActionApprovalRecord, int64, error)
	RecordActionApprovalResult(ctx context.Context, id, result string) (int64, error)
	ExpireActionApprovals(ctx context.Context, now float64) (int64, error)
}

// ApprovalIDFor is the approval a PerformAction under idempotencyKey holds: derived from the key, so a retry of the
// request (an outside agent signs it again at a new sequence) holds it once.
func ApprovalIDFor(idempotencyKey string) string {
	return router.OperationIDDerivedFrom("plainpost.action.approval\x00" + idempotencyKey)
}

// runKeyFor is the idempotency key an approval's run takes: an HMAC of the approval under the executor's secret key
// (a UUID), so a caller can't predict it and claim it with another action first. It is written with the approval
// (sqlite.ApprovalAnswer.RunKey), so its journal rows and undo entry are the same however often, and after however
// many restarts, the answer is retried.
func (e *Executor) runKeyFor(approvalID string) string {
	mac := hmac.New(sha256.New, e.key)
	mac.Write([]byte("plainpost.action.approved.v2\x00" + approvalID))
	b := mac.Sum(nil)[:16]
	b[6] = b[6]&0x0f | 0x80
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// approvedTitle is an approved run's undo title: the held one after "Approved: ", so the undo stack says a person
// approved the client's change ("Approved: Claude Desktop: mail.archive"); nil without one.
func approvedTitle(held *string) *string {
	if held == nil {
		return nil
	}
	title := []rune("Approved: " + *held)
	if len(title) > api.PerformActionUndoTitleMaxLength {
		title = title[:api.PerformActionUndoTitleMaxLength]
	}
	text := string(title)
	return &text
}

// heldContext is what a held change keeps of its request beside the action and actor.
type heldContext struct {
	Context         api.ActionContext        `json:"context"`
	ExpectedSources []api.ExpectedMailSource `json:"expectedSources,omitempty"`
}

func (e *Executor) approvals() (ApprovalStore, error) {
	store, ok := e.cfg.Store.(ApprovalStore)
	if !ok {
		return nil, errors.New("the core's store keeps no approval queue")
	}
	return store, nil
}

// hold journals request's change for a person's answer and answers result as waitingForApproval.
func (e *Executor) hold(ctx context.Context, request api.PerformAction, entry mailactionsv1.ActionCatalogEntry,
	proposed mailactionsv1.Action, p *prepared, now time.Time, result api.ActionResult) (api.ActionResult, error) {
	store, err := e.approvals()
	if err != nil {
		return api.ActionResult{}, err
	}
	h, err := heldOf(request, proposed)
	if err != nil {
		return api.ActionResult{}, err
	}
	action, actor, held := h.action, h.actor, h.held
	card := api.ActionCard{TargetCount: int64(len(p.byID))}
	if result.Card != nil {
		card = *result.Card
	}
	cardJSON, err := json.Marshal(card)
	if err != nil {
		return api.ActionResult{}, err
	}
	record := sqlite.ActionApprovalRecord{ApprovalID: ApprovalIDFor(request.IdempotencyKey), Fingerprint: h.fingerprint,
		ActionID: entry.ID, Action: string(action), Actor: string(actor), Reason: result.Reason, Context: string(held), Card: string(cardJSON),
		AccountIDs: p.accountOrder, UndoTitle: request.UndoTitle, UndoWindowMs: request.UndoWindowMs,
		CreatedAt: seconds(now), ExpiresAt: seconds(now.Add(ApprovalLifetime))}
	if request.Actor.GrantID != nil {
		record.Owner = *request.Actor.GrantID
		if grant, err := e.cfg.Store.AgentGrant(ctx, *request.Actor.GrantID); err == nil && grant != nil {
			label := grant.Label
			record.GrantLabel = &label
		}
	}
	stored, _, err := store.HoldActionApproval(ctx, sqlite.ApprovalHold{Record: record, MaxPerOwner: MaxWaitingPerOwner,
		MaxWaiting: MaxWaiting, Now: seconds(now)})
	switch {
	case errors.Is(err, sqlite.ErrApprovalQueueFull):
		result.Status = api.ActionResultStatusDenied
		reason := ReasonApprovalQueueFull
		result.Reason = &reason
		return result, nil
	case errors.Is(err, sqlite.ErrApprovalKeyReused):
		return api.ActionResult{}, invalid("idempotencyKey already held another action (another kind, targets, actor or context): use a new key")
	case err != nil:
		return api.ActionResult{}, err
	}
	result.Status = api.ActionResultStatusWaitingForApproval
	id, expires := stored.ApprovalID, stored.ExpiresAt
	result.ApprovalID, result.ApprovalExpiresAt = &id, &expires
	return result, nil
}

// heldRequest is what a held request keeps: the action, actor and context as JSON, and the fingerprint over them.
type heldRequest struct {
	action, actor, held []byte
	fingerprint         string
}

// heldOf is what request holds of proposed: the key holds the action, the actor (its grant and run) and everything
// the run would take from the request.
func heldOf(request api.PerformAction, proposed mailactionsv1.Action) (heldRequest, error) {
	var h heldRequest
	var err error
	if h.action, err = json.Marshal(proposed); err != nil {
		return h, err
	}
	if h.actor, err = json.Marshal(request.Actor); err != nil {
		return h, err
	}
	if h.held, err = json.Marshal(heldContext{Context: request.Context, ExpectedSources: request.ExpectedSources}); err != nil {
		return h, err
	}
	print := sha256.Sum256(append(append(append([]byte("plainpost.action-approval.v1\x00"), h.action...), h.actor...), h.held...))
	if request.UndoTitle != nil {
		print = sha256.Sum256(append(print[:], []byte("\x00"+*request.UndoTitle)...))
	}
	if request.UndoWindowMs != nil {
		print = sha256.Sum256(append(print[:], []byte(fmt.Sprintf("\x00%d", *request.UndoWindowMs))...))
	}
	h.fingerprint = hex.EncodeToString(print[:])
	return h, nil
}

// heldRetry answers a PerformAction whose key holds an approval (nil when it holds none): a retry answers the
// record's answer (heldAnswer). The key with another action, actor or context goes on as any request (a queue verdict
// under it is invalid_request at the hold). A store without an approval queue holds none.
func (e *Executor) heldRetry(ctx context.Context, request api.PerformAction, proposed mailactionsv1.Action, now time.Time) (*api.ActionResult, error) {
	store, ok := e.cfg.Store.(ApprovalStore)
	if !ok {
		return nil, nil
	}
	record, print, err := store.HeldActionApproval(ctx, ApprovalIDFor(request.IdempotencyKey))
	if err != nil || record == nil {
		return nil, err
	}
	h, err := heldOf(request, proposed)
	if err != nil {
		return nil, err
	}
	if h.fingerprint != print {
		// Another request under the key: decided as any other (a hold under it is refused, a deny answers denied).
		return nil, nil
	}
	result, err := heldAnswer(*record, now)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// heldAnswer is what a held request answers at now: waitingForApproval while it waits (and while an approved run
// hasn't finished: the person approves it again), the approved run's result, or denied with approval_denied,
// approval_expired or the refusal. Each names the approval.
func heldAnswer(record sqlite.ActionApprovalRecord, now time.Time) (api.ActionResult, error) {
	id, expires := record.ApprovalID, record.ExpiresAt
	result := api.ActionResult{ActionID: record.ActionID, Targets: []api.ActionTargetResult{}, Verdict: api.ActionResultVerdictQueue,
		Reason: record.Reason, ApprovalID: &id, ApprovalExpiresAt: &expires}
	var card api.ActionCard
	if err := json.Unmarshal([]byte(record.Card), &card); err != nil {
		return result, fmt.Errorf("approval %s: card: %w", record.ApprovalID, err)
	}
	result.Card = &card
	deny := func(reason string) (api.ActionResult, error) {
		result.Status, result.Reason = api.ActionResultStatusDenied, &reason
		return result, nil
	}
	switch record.StateAt(seconds(now)) {
	case sqlite.ApprovalApproved:
		if record.Result == nil {
			break
		}
		var ran api.ActionResult
		if err := json.Unmarshal([]byte(*record.Result), &ran); err != nil {
			return result, fmt.Errorf("approval %s: result: %w", record.ApprovalID, err)
		}
		ran.ApprovalID, ran.ApprovalExpiresAt = &id, &expires
		return ran, nil
	case sqlite.ApprovalDenied:
		return deny(ReasonApprovalDenied)
	case sqlite.ApprovalExpired:
		return deny(ReasonApprovalExpired)
	case sqlite.ApprovalRefused:
		if record.Refusal != nil {
			return deny(*record.Refusal)
		}
		return deny(string(actionpolicy.ReasonNotPermitted))
	}
	result.Status = api.ActionResultStatusWaitingForApproval
	return result, nil
}

// ApprovalRecord is a stored approval as core-api's actionApprovalRecord, its state at now.
func ApprovalRecord(r sqlite.ActionApprovalRecord, now time.Time) (api.ActionApprovalRecord, error) {
	out := api.ActionApprovalRecord{ApprovalID: r.ApprovalID, ActionID: r.ActionID, GrantLabel: r.GrantLabel, Reason: r.Reason,
		AccountIDs: r.AccountIDs, UndoTitle: r.UndoTitle, CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt,
		State: api.ActionApprovalState(r.StateAt(seconds(now))), AnsweredAt: r.AnsweredAt, Selection: r.Selection, Refusal: r.Refusal}
	if out.AccountIDs == nil {
		out.AccountIDs = []string{}
	}
	if err := json.Unmarshal([]byte(r.Action), &out.Action); err != nil {
		return out, fmt.Errorf("approval %s: action: %w", r.ApprovalID, err)
	}
	if err := json.Unmarshal([]byte(r.Actor), &out.Actor); err != nil {
		return out, fmt.Errorf("approval %s: actor: %w", r.ApprovalID, err)
	}
	if err := json.Unmarshal([]byte(r.Card), &out.Card); err != nil {
		return out, fmt.Errorf("approval %s: card: %w", r.ApprovalID, err)
	}
	if r.AnsweredBy != nil {
		var by api.ActionActor
		if err := json.Unmarshal([]byte(*r.AnsweredBy), &by); err != nil {
			return out, fmt.Errorf("approval %s: answeredBy: %w", r.ApprovalID, err)
		}
		out.AnsweredBy = &by
	}
	if r.Result != nil {
		var result api.ActionResult
		if err := json.Unmarshal([]byte(*r.Result), &result); err != nil {
			return out, fmt.Errorf("approval %s: result: %w", r.ApprovalID, err)
		}
		out.Result = &result
	}
	return out, nil
}

// CardStore is what an approval card reads beside its record (*sqlite.DB): the targets' subjects and senders, a
// label's title, a folder's path components.
type CardStore interface {
	ApprovalTargets(ctx context.Context, ids []string) ([]sqlite.ApprovalTarget, error)
	LabelTitle(ctx context.Context, labelID string) (*string, error)
	MailboxPathComponents(ctx context.Context, accountIDs []string, path string) ([]string, error)
}

// ApprovalCard is ApprovalRecord with what the card shows read from cards now (security review of #71, S3): the
// stored targets in the action's order with their subjects and senders, a label action's label, a move's folder path.
func ApprovalCard(ctx context.Context, cards CardStore, r sqlite.ActionApprovalRecord, now time.Time) (api.ActionApprovalRecord, error) {
	out, err := ApprovalRecord(r, now)
	if err != nil {
		return out, err
	}
	targets, err := cards.ApprovalTargets(ctx, messageIDs(out.Action))
	if err != nil {
		return out, err
	}
	out.Targets = make([]api.ActionApprovalTarget, 0, len(targets))
	for _, t := range targets {
		out.Targets = append(out.Targets, api.ActionApprovalTarget{MessageID: t.MessageID, AccountID: t.AccountID, Subject: t.Subject,
			FromName: t.FromName, FromEmail: t.FromEmail})
	}
	switch {
	case out.Action.LabelAdd != nil:
		out.LabelTitle, err = cards.LabelTitle(ctx, out.Action.LabelAdd.LabelID)
	case out.Action.LabelRemove != nil:
		out.LabelTitle, err = cards.LabelTitle(ctx, out.Action.LabelRemove.LabelID)
	case out.Action.Move != nil:
		out.DestinationPath, err = cards.MailboxPathComponents(ctx, r.AccountIDs, out.Action.Move.Destination)
	}
	return out, err
}

// Answered is an answer's outcome: the record as it stands and the run's ActionResult, when it ran now.
type Answered struct {
	Record sqlite.ActionApprovalRecord
	// Ran is the approved run's result when this answer ran it (nil otherwise).
	Ran *api.ActionResult
}

// Answer answers AnswerActionApproval (the schema's answerActionApproval says what each member does). Errors:
// *InvalidError, *ForbiddenError, ErrApprovalNotFound, the store's.
func (e *Executor) Answer(ctx context.Context, request api.AnswerActionApproval) (Answered, error) {
	store, err := e.approvals()
	if err != nil {
		return Answered{}, err
	}
	if !canonicalUUID.MatchString(request.ApprovalID) {
		return Answered{}, invalid("approvalID is not a canonical lowercase UUID")
	}
	// Only a person answers: nothing held runs without a person's approval.
	by := request.AnsweredBy
	if by.Origin != api.ActionActorOriginHuman || by.Surface == nil ||
		(*by.Surface != api.ActionActorSurfaceUi && *by.Surface != api.ActionActorSurfaceShortcut) || by.GrantID != nil {
		return Answered{}, &ForbiddenError{Message: "Only a person answers a held change: answeredBy is origin human on ui or shortcut."}
	}
	if request.Answer == api.AnswerActionApprovalAnswerDeny && request.Selection != nil {
		return Answered{}, invalid("selection: a denial keeps no targets")
	}
	// One answer to an approval at a time: a second approve waits, then answers the first's record.
	defer e.answering.lock(request.ApprovalID)()
	now := e.cfg.Now()
	stored, err := store.ActionApproval(ctx, request.ApprovalID)
	if err != nil {
		return Answered{}, err
	}
	if stored == nil {
		return Answered{}, ErrApprovalNotFound
	}
	var proposed mailactionsv1.Action
	if err := json.Unmarshal([]byte(stored.Action), &proposed); err != nil {
		return Answered{}, fmt.Errorf("approval %s: action: %w", stored.ApprovalID, err)
	}
	proposed, entry, err := validated(proposed)
	if err != nil {
		return Answered{}, err
	}
	// A selection narrows, never widens: it names only proposed targets.
	ids := messageIDs(proposed)
	for _, id := range request.Selection {
		if !slices.Contains(ids, id) {
			return Answered{}, invalid("%s: the selection names a message the held change didn't", ReasonSelectionNotSubset)
		}
	}
	byJSON, err := json.Marshal(by)
	if err != nil {
		return Answered{}, err
	}

	// Answered before: the same answer answers the record (an approved run whose result wasn't kept runs again).
	if state := stored.StateAt(seconds(now)); state != sqlite.ApprovalWaiting {
		return e.answeredAgain(ctx, store, *stored, request, proposed, entry, now)
	}

	if request.Answer == api.AnswerActionApprovalAnswerDeny {
		at := e.cfg.Now()
		record, _, err := store.AnswerActionApproval(ctx, sqlite.ApprovalAnswer{ApprovalID: stored.ApprovalID,
			State: sqlite.ApprovalDenied, AnsweredBy: string(byJSON), Now: seconds(at)})
		if errors.Is(err, sqlite.ErrApprovalNotWaiting) {
			return e.answeredAgain(ctx, store, record, request, proposed, entry, at)
		}
		return Answered{Record: record}, err
	}

	// Approve: decided again now, as its proposer, on the targets as they are; a deny refuses it.
	refusal, err := e.redecide(ctx, *stored, proposed, entry, now)
	if err != nil {
		return Answered{}, err
	}
	// Written at the time of the write: a change that expired while it was decided again is expired, not approved.
	at := e.cfg.Now()
	answer := sqlite.ApprovalAnswer{ApprovalID: stored.ApprovalID, State: sqlite.ApprovalApproved, AnsweredBy: string(byJSON),
		Selection: request.Selection, RunKey: e.runKeyFor(stored.ApprovalID), Now: seconds(at)}
	if refusal != "" {
		answer.State, answer.Refusal, answer.RunKey = sqlite.ApprovalRefused, refusal, ""
	}
	record, _, err := store.AnswerActionApproval(ctx, answer)
	if errors.Is(err, sqlite.ErrApprovalNotWaiting) {
		return e.answeredAgain(ctx, store, record, request, proposed, entry, at)
	}
	now = at
	if err != nil || record.State != sqlite.ApprovalApproved {
		return Answered{Record: record}, err
	}
	return e.runApproved(ctx, store, record, proposed, entry, now)
}

// answeredAgain answers an answer to an approval no longer waiting: the same answer answers the record as it stands
// (an approved one whose result wasn't kept runs now); another is invalid_request.
func (e *Executor) answeredAgain(ctx context.Context, store ApprovalStore, record sqlite.ActionApprovalRecord,
	request api.AnswerActionApproval, proposed mailactionsv1.Action, entry mailactionsv1.ActionCatalogEntry, now time.Time) (Answered, error) {
	state := record.StateAt(seconds(now))
	same := (request.Answer == api.AnswerActionApprovalAnswerDeny && state == sqlite.ApprovalDenied) ||
		(request.Answer == api.AnswerActionApprovalAnswerApprove && (state == sqlite.ApprovalApproved || state == sqlite.ApprovalRefused))
	switch {
	case state == sqlite.ApprovalExpired:
		// Expired: nothing runs, whatever the answer. The store marks it (and logs it for the queues) if no write has.
		if record.State == sqlite.ApprovalWaiting {
			if _, err := store.ExpireActionApprovals(ctx, seconds(now)); err != nil {
				return Answered{}, err
			}
		}
		record.State = sqlite.ApprovalExpired
		return Answered{Record: record}, nil
	case !same:
		return Answered{}, invalid("approval %s was answered already (%s)", record.ApprovalID, state)
	case state == sqlite.ApprovalApproved && record.Result == nil:
		return e.runApproved(ctx, store, record, proposed, entry, now)
	}
	return Answered{Record: record}, nil
}

// redecide is why the approved change may not run now ("" when it may): its targets gone, an expected generation
// moved on, or the policy's deny for its proposer (the grant revoked, ended or narrowed among them). A confirm or
// queue verdict is the person's answer to give, and they gave it.
func (e *Executor) redecide(ctx context.Context, record sqlite.ActionApprovalRecord, proposed mailactionsv1.Action,
	entry mailactionsv1.ActionCatalogEntry, now time.Time) (string, error) {
	var actor api.ActionActor
	if err := json.Unmarshal([]byte(record.Actor), &actor); err != nil {
		return "", fmt.Errorf("approval %s: actor: %w", record.ApprovalID, err)
	}
	var held heldContext
	if err := json.Unmarshal([]byte(record.Context), &held); err != nil {
		return "", fmt.Errorf("approval %s: context: %w", record.ApprovalID, err)
	}
	var grant *actionpolicy.Grant
	if actor.GrantID != nil {
		stored, err := e.cfg.Store.AgentGrant(ctx, *actor.GrantID)
		if err != nil {
			return "", err
		}
		if stored == nil {
			return string(actionpolicy.ReasonGrantRevoked), nil
		}
		grant = agentgrants.Policy(*stored)
	}
	p, err := e.prepare(ctx, proposed, entry, actor, grant, held.Context, held.ExpectedSources, now)
	var stale *StaleSourceError
	switch {
	case errors.Is(err, ErrNoTargets):
		return ReasonNoTargets, nil
	case errors.As(err, &stale):
		return ReasonSourceChanged, nil
	case err != nil:
		return "", err
	}
	if p.decision.Verdict == actionpolicy.Deny {
		return string(p.decision.Reason), nil
	}
	return "", nil
}

// runApproved runs an approved record (its selection, as its proposer, under its undo title and window) through the
// executor, keeps its result on the record, and answers both.
func (e *Executor) runApproved(ctx context.Context, store ApprovalStore, record sqlite.ActionApprovalRecord,
	proposed mailactionsv1.Action, entry mailactionsv1.ActionCatalogEntry, now time.Time) (Answered, error) {
	var actor api.ActionActor
	if err := json.Unmarshal([]byte(record.Actor), &actor); err != nil {
		return Answered{}, fmt.Errorf("approval %s: actor: %w", record.ApprovalID, err)
	}
	var held heldContext
	if err := json.Unmarshal([]byte(record.Context), &held); err != nil {
		return Answered{}, fmt.Errorf("approval %s: context: %w", record.ApprovalID, err)
	}
	var grant *actionpolicy.Grant
	if actor.GrantID != nil {
		stored, err := e.cfg.Store.AgentGrant(ctx, *actor.GrantID)
		if err != nil {
			// Not a deny: nothing is known of the grant. The record stays approved without a result.
			return Answered{Record: record}, fmt.Errorf("%w (%v)", ErrGrantUnreadable, err)
		}
		if stored != nil {
			grant = agentgrants.Policy(*stored)
		}
	}
	p, err := e.prepare(ctx, proposed, entry, actor, grant, held.Context, held.ExpectedSources, now)
	if err != nil {
		return Answered{Record: record}, err
	}
	result := api.ActionResult{ActionID: entry.ID, Targets: []api.ActionTargetResult{}}
	p.annotate(&result)
	// A run resumed long after its answer (a restart in between) is decided again: a deny now runs nothing.
	if p.decision.Verdict == actionpolicy.Deny {
		result.Status = api.ActionResultStatusDenied
	} else if err := e.runHeld(ctx, record, actor, held, entry, proposed, p, now, &result); err != nil {
		return Answered{Record: record}, err
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return Answered{Record: record}, err
	}
	if _, err := store.RecordActionApprovalResult(ctx, record.ApprovalID, string(encoded)); errors.Is(err, sqlite.ErrApprovalResultKept) {
		// Another run of it kept its result first (the same run key: nothing journaled twice): that one stands.
		kept, err := store.ActionApproval(ctx, record.ApprovalID)
		if err != nil || kept == nil {
			return Answered{Record: record, Ran: &result}, err
		}
		return Answered{Record: *kept, Ran: &result}, nil
	} else if err != nil {
		return Answered{Record: record, Ran: &result}, err
	}
	text := string(encoded)
	record.Result = &text
	return Answered{Record: record, Ran: &result}, nil
}

// runHeld executes the approved record's selection under its derived key, as its proposer, into result.
func (e *Executor) runHeld(ctx context.Context, record sqlite.ActionApprovalRecord, actor api.ActionActor, held heldContext,
	entry mailactionsv1.ActionCatalogEntry, proposed mailactionsv1.Action, p *prepared, now time.Time, result *api.ActionResult) error {
	executed := proposed
	if record.Selection != nil {
		var kept []string
		for _, id := range p.ids {
			if slices.Contains(record.Selection, id) {
				kept = append(kept, id)
			}
		}
		executed = withMessageIDs(proposed, kept)
	}
	key := e.runKeyFor(record.ApprovalID)
	if record.RunKey != nil {
		key = *record.RunKey
	}
	requestPrint, err := fingerprint(executed, actor)
	if err != nil {
		return err
	}
	if err := e.cfg.Store.ClaimActionRequest(ctx, sqlite.ActionRequestClaim{IdempotencyKey: key, Fingerprint: requestPrint,
		Now: seconds(now)}); err != nil {
		return err
	}
	run := api.PerformAction{Action: executed, Actor: actor, Context: held.Context, IdempotencyKey: key,
		UndoWindowMs: record.UndoWindowMs, UndoTitle: approvedTitle(record.UndoTitle)}
	e.execute(ctx, run, entry, executed, p.byID, p.accounts, now, result)
	result.Untrusted = actionpolicy.ResultUntrusted(entry, actionpolicy.ResultStatus(result.Status))
	return nil
}
