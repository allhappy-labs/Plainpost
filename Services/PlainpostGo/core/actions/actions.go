// Package actions executes the action contract (agent-actions design, docs/plans/2026-11-19-agent-actions-design.md,
// sections 2, 3.1 and 4; Protocol/mail-actions-v1; issues #27, #28): core-api-v1's ActionCatalog, ReadAction and
// PerformAction. Every caller, a person's tap or Ask Mail, goes through Perform, which validates the action, reads its
// targets, makes the one policy decision (core/policy/actionpolicy.Decide), checks a confirmation, records how to undo
// it from the targets' state before anything changes (actionpolicy.Inverse), and executes it: a placement, the star
// and read state through the mail intent router, which picks the Direct or the Node route per account
// (core/nodeclient/router), a label through the store. Nothing here reads the wall clock except through Config.Now.
package actions

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/agentgrants"
	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/policy/actionpolicy"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// The approval's denial reasons, beside actionpolicy's.
const (
	// ReasonConfirmationInvalid: the token isn't one this core issued for this action and actor.
	ReasonConfirmationInvalid = "confirmation_invalid"
	// ReasonConfirmationExpired: the token's 10 minutes are over.
	ReasonConfirmationExpired = "confirmation_expired"
	// ReasonSelectionNotSubset: the selection names a message the proposed action didn't.
	ReasonSelectionNotSubset = "selection_not_subset"
)

// Store is what the executor reads and writes in the core store (*sqlite.DB).
type Store interface {
	ActionTargetStates(ctx context.Context, ids []string) ([]sqlite.ActionTargetState, error)
	AccountMailSourceOf(ctx context.Context, accountID string) (sqlite.AccountMailSource, error)
	MailIntent(ctx context.Context, operationID string) (*sqlite.MailIntentRecord, error)
	SetUserLabelFenced(ctx context.Context, messageID, labelID string, add bool, fence *sqlite.SourceFence) (int64, error)
	// ClaimActionRequest binds a key to what it runs and spends an approval's token (sqlite.ErrActionKeyReused,
	// sqlite.ErrActionTokenSpent).
	ClaimActionRequest(ctx context.Context, claim sqlite.ActionRequestClaim) error
	UndoEntryByID(ctx context.Context, id string) (*sqlite.UndoEntry, error)
	// AgentGrant is the local agent grant with the ID, or nil (agent-actions slice 7).
	AgentGrant(ctx context.Context, id string) (*sqlite.AgentGrantRecord, error)
	// ClaimAgentGrantSequence records a signed request's sequence as its grant's last and answers the grant as of that
	// claim (sqlite.ErrAgentSequenceReplayed when it isn't above it).
	ClaimAgentGrantSequence(ctx context.Context, id string, sequence int64, now float64) (sqlite.AgentGrantRecord, error)
}

// Router journals and dispatches a message change (*router.Router).
type Router interface {
	PerformIntentWith(ctx context.Context, kind sqlite.MailIntentKind, messageID string, folder *string, options router.IntentOptions) (router.Dispatch, error)
	Undo(ctx context.Context, entryID string, actor *string) ([]router.UndoStep, error)
	// BulkEligible and PerformBulkIntent: a Node account's batch as one bulk job (#46, bulk_intent.go).
	BulkEligible(ctx context.Context, account string, kind sqlite.MailIntentKind, n int) bool
	PerformBulkIntent(ctx context.Context, in router.BulkIntent) (router.BulkDispatch, error)
}

// Folders resolves an account's role folders from its cached mailboxes (*device.Engine).
type Folders interface {
	Roles(ctx context.Context, accountID string) (device.AccountRoles, error)
	SpamDestination(ctx context.Context, accountID string, notSpam bool) (string, error)
	// IsTrash says whether path is the account's Trash as the device's delete reads it, and whether the account has
	// cached mailboxes at all (listed false: unknown).
	IsTrash(ctx context.Context, accountID, path string) (trash, listed bool, err error)
}

// Config is an executor's ports.
type Config struct {
	Store   Store
	Router  Router
	Folders Folders
	// Now is the clock (nil: time.Now).
	Now func() time.Time
	// Key is the confirmation tokens' MAC key (nil: 32 random bytes, so a token lives as long as the executor).
	Key []byte
	// FailureText is a failed target's text to show for err (nil: err.Error()).
	FailureText func(error) string
	// FailureCode is a failed target's core error code for err (nil: mail_refused), so the caller can tell a refusal
	// that left the message as it was from one that needs the list read again (#75).
	FailureCode func(error) api.CoreErrorCode
	// LabelChanged is told each label write's change-log seq (the host's MailboxChanged).
	LabelChanged func(messageID string, seq int64)
}

// Executor runs ReadAction and PerformAction. It holds no state but its token key; it is safe for concurrent use.
type Executor struct {
	cfg Config
	key []byte
	// answering holds one answer per approval at a time (approvals.go).
	answering *approvalLocks
}

// New makes an executor.
func New(cfg Config) *Executor {
	key := cfg.Key
	if len(key) == 0 {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.FailureText == nil {
		cfg.FailureText = func(err error) string { return err.Error() }
	}
	if cfg.FailureCode == nil {
		cfg.FailureCode = func(error) api.CoreErrorCode { return api.CoreErrorCodeMailRefused }
	}
	return &Executor{cfg: cfg, key: key, answering: &approvalLocks{}}
}

// InvalidError is a request the executor refuses before anything is read (invalid_request).
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &InvalidError{Message: fmt.Sprintf(format, args...)}
}

// ErrNoTargets: no target of the action is a stored message (not_found).
var ErrNoTargets = errors.New("No message has these IDs.")

// StaleSourceError: a stored target's account is at another source generation than the request's expectedSources
// says the caller read it at (#75). It wraps sqlite.ErrSourceChanged (store_refused, generationConflict); nothing ran.
type StaleSourceError struct {
	AccountID         string
	Expected, Current int64
}

func (e *StaleSourceError) Error() string {
	return fmt.Sprintf("The account %s changed how it syncs since the list was read (source generation %d, now %d): read it again, then retry.",
		e.AccountID, e.Expected, e.Current)
}

func (e *StaleSourceError) Unwrap() error { return sqlite.ErrSourceChanged }

var canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// validated is the action as Validate reads it (bounds and all), with its catalogue entry.
func validated(action mailactionsv1.Action) (mailactionsv1.Action, mailactionsv1.ActionCatalogEntry, error) {
	raw, err := json.Marshal(action)
	if err != nil {
		return action, mailactionsv1.ActionCatalogEntry{}, invalid("mail action: %v", err)
	}
	checked, err := actionpolicy.Validate(raw)
	if err != nil {
		return action, mailactionsv1.ActionCatalogEntry{}, invalid("%s", err.Error())
	}
	entry, ok := actionpolicy.Entry(kindOf(checked))
	if !ok {
		return action, entry, invalid("mail action: %q is not in this build's catalogue", kindOf(checked))
	}
	return checked, entry, nil
}

func policyActor(actor api.ActionActor) actionpolicy.Actor {
	out := actionpolicy.Actor{Origin: actionpolicy.Origin(actor.Origin)}
	if actor.RunID != nil {
		out.RunID = *actor.RunID
	}
	if actor.Surface != nil {
		out.Surface = actionpolicy.Surface(*actor.Surface)
	}
	return out
}

func seconds(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

// errGrantObject refuses the retired grant object (actionGrant): an outside agent names grantID and signs the request,
// and the core loads the grant it issued.
func errGrantObject() error {
	return invalid("grant: a grant object is never read: an outside agent names grantID and signs the request (agentRequestSignature)")
}

// errActorGrant refuses an actor that names its grant: the core sets actor.grantID from a verified signed request.
func errActorGrant() error {
	return invalid("actor.grantID: the grant is the core's to name, from a signed request's grantID")
}

// authenticate is the grant a signed request acts under (agent-actions slice 7; README, "Agent grants"), nil for a
// request that names none (an outside agent without one is the policy's grant_required). A signed request is an
// outside agent's (origin agent on a surface other than agent_chat) with no approval; its grant must be stored, its
// signature the grant key's over the Plainpost.CoreAgentRequest.v1 transcript with issuedAt within
// agentgrants.IssuedAtSkew of now, and its sequence above the grant's last, which it becomes before anything is read
// (so a signed request runs once). Then request's actor names the grant, its context is tainted (the core can't
// see what else an outside agent read) and its undo title is the grant's label's (GrantUndoTitle, for actionID), except the browser extension's read state on open, which makes no undo entry (readOnOpen). Whether the grant is in force, covers the targets' mailboxes and holds the
// action's class is the policy's (Decide). Errors: *InvalidError, *agentgrants.RefusedError (forbidden).
func (e *Executor) authenticate(ctx context.Context, request *api.PerformAction, actionID string, now time.Time) (*actionpolicy.Grant, error) {
	switch {
	case request.GrantID == nil && request.Signature == nil:
		return nil, nil
	case request.GrantID == nil:
		return nil, invalid("signature: a signed request names its grantID")
	case request.Signature == nil:
		return nil, invalid("grantID: a request under a grant carries its signature")
	}
	if actor := policyActor(request.Actor); actor.Origin != actionpolicy.OriginAgent || !actor.External() {
		return nil, invalid("actor: a signed request is an outside agent's (origin agent, surface mcp, cli or local_api)")
	}
	if request.Approval != nil {
		return nil, invalid("approval: an outside agent never gets a card, so its request carries no approval")
	}
	if _, ok := agentgrants.ParseUUID(*request.GrantID); !ok {
		return nil, invalid("grantID is not a canonical lowercase UUID")
	}
	grant, err := e.cfg.Store.AgentGrant(ctx, *request.GrantID)
	if err != nil {
		return nil, err
	}
	if grant == nil {
		return nil, &agentgrants.RefusedError{Message: "No agent grant has this grantID.", Reason: api.AgentRefusalUnknownGrant}
	}
	if err := agentgrants.VerifyRequest(*request, grant.AgentKey, now); err != nil {
		var malformed *agentgrants.InvalidError
		if errors.As(err, &malformed) {
			return nil, invalid("%s", malformed.Message)
		}
		return nil, err
	}
	// The claim is where the request is accepted: the policy reads the grant as of it, so a revoke that committed
	// after the grant was loaded above still shows.
	claimed, err := e.cfg.Store.ClaimAgentGrantSequence(ctx, grant.GrantID, request.Signature.Sequence, seconds(now))
	switch {
	case errors.Is(err, sqlite.ErrAgentSequenceReplayed):
		return nil, &agentgrants.RefusedError{Message: fmt.Sprintf("The request's sequence %d is not above the grant's last accepted one: sign it again with a new sequence.", request.Signature.Sequence),
			Reason: api.AgentRefusalSequenceReplayed}
	case errors.Is(err, sqlite.ErrAgentGrantNotFound):
		return nil, &agentgrants.RefusedError{Message: "No agent grant has this grantID.", Reason: api.AgentRefusalUnknownGrant}
	case err != nil:
		return nil, err
	}
	grantID := claimed.GrantID
	request.Actor.GrantID = &grantID
	request.Context.Tainted = true
	if readOnOpen(*request, actionID) {
		// The browser extension's read state on open is the person's open, which makes no undo entry either: Cmd-Z
		// keeps undoing the person's last change (Local API review S2). Every other signed change keeps its entry.
		request.UndoTitle = nil
		return agentgrants.Policy(claimed), nil
	}
	// The undo stack names the change by the grant's label, the person's name for the client (security review S4).
	title := GrantUndoTitle(claimed.Label, request.UndoTitle, actionID)
	request.UndoTitle = &title
	return agentgrants.Policy(claimed), nil
}

// readOnOpen is whether request is the browser extension's read state on open: a mail.mark_read on local_api (the
// native host sends nothing else; agent-actions design, section 16).
func readOnOpen(request api.PerformAction, actionID string) bool {
	return actionID == mailactionsv1.MarkReadKind && request.Actor.Surface != nil &&
		*request.Actor.Surface == api.ActionActorSurfaceLocalAPI
}

// GrantUndoTitle is the undo title of an outside agent's change under the grant labelled label: the label, then the
// client's title (control characters as spaces) or, without one, the action's ID, at most
// PerformActionUndoTitleMaxLength characters. The agent chooses words after the label, never the label: a change it
// made never reads as the person's own.
func GrantUndoTitle(label string, client *string, actionID string) string {
	words := ""
	if client != nil {
		words = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, *client)), " ")
	}
	if words == "" {
		words = actionID
	}
	title := []rune(label + ": " + words)
	if len(title) > api.PerformActionUndoTitleMaxLength {
		title = title[:api.PerformActionUndoTitleMaxLength]
	}
	return string(title)
}

func policyContext(context api.ActionContext) actionpolicy.Context {
	return actionpolicy.Context{Attended: context.Attended, Tainted: context.Tainted, ScopeMessageIDs: context.ScopeMessageIDs}
}

// Read answers ReadAction. This build's catalogue has no read action, so every action is refused (ReadRefusal).
func (e *Executor) Read(_ context.Context, request api.ReadAction) (api.ActionResult, error) {
	return api.ActionResult{}, ReadRefusal(request)
}

// ReadRefusal is why ReadAction refuses request before any store is read: a grant object or an actor naming its
// grant, an invalid action, one that isn't read-class, or (this build has none) any read action.
func ReadRefusal(request api.ReadAction) error {
	if request.Grant != nil {
		return errGrantObject()
	}
	if request.Actor.GrantID != nil {
		return errActorGrant()
	}
	_, entry, err := validated(request.Action)
	if err != nil {
		return err
	}
	if entry.Capability != mailactionsv1.ActionCapabilityRead {
		return invalid("%s is not a read action: PerformAction performs it", entry.ID)
	}
	return invalid("%s: this build reads nothing through ReadAction yet", entry.ID)
}

// accountFacts are what the executor learns of one target account before it decides.
type accountFacts struct {
	source sqlite.AccountMailSource
	roles  device.AccountRoles
}

// prepared is an action read and decided: its targets as stored, their accounts' facts, and the one decision.
type prepared struct {
	ids          []string
	byID         map[string]sqlite.ActionTargetState
	accounts     map[string]*accountFacts
	accountOrder []string
	decision     actionpolicy.Decision
}

// annotate puts the decision's verdict, reason and card on result.
func (p *prepared) annotate(result *api.ActionResult) {
	decision := p.decision
	result.Verdict = api.ActionResultVerdict(decision.Verdict)
	if decision.Reason != "" {
		reason := string(decision.Reason)
		result.Reason = &reason
	}
	if decision.Card != nil {
		result.Card = &api.ActionCard{TargetCount: int64(decision.Card.TargetCount), NewRecipients: decision.Card.NewRecipients}
		if decision.Card.Destination != "" {
			result.Card.Destination = &decision.Card.Destination
		}
		if decision.Card.Trash {
			result.Card.Trash = &decision.Card.Trash
		}
		if decision.Card.ShowBody {
			result.Card.ShowBody = &decision.Card.ShowBody
		}
	}
}

// prepare reads proposed's targets and their accounts, checks expected (the generations the caller read, #75) and
// makes the one decision, as actor under grant in context at now. Errors: ErrNoTargets, *StaleSourceError, the store's.
func (e *Executor) prepare(ctx context.Context, proposed mailactionsv1.Action, entry mailactionsv1.ActionCatalogEntry,
	actor api.ActionActor, grant *actionpolicy.Grant, actionContext api.ActionContext, expected []api.ExpectedMailSource,
	now time.Time) (*prepared, error) {
	p := &prepared{ids: messageIDs(proposed), byID: map[string]sqlite.ActionTargetState{}, accounts: map[string]*accountFacts{}}
	states, err := e.cfg.Store.ActionTargetStates(ctx, p.ids)
	if err != nil {
		return nil, err
	}
	if len(states) == 0 {
		return nil, ErrNoTargets
	}
	for _, state := range states {
		p.byID[state.ID] = state
		if p.accounts[state.AccountID] == nil {
			source, err := e.cfg.Store.AccountMailSourceOf(ctx, state.AccountID)
			if err != nil {
				return nil, err
			}
			roles, err := e.cfg.Folders.Roles(ctx, state.AccountID)
			if err != nil {
				return nil, err
			}
			p.accounts[state.AccountID] = &accountFacts{source: source, roles: roles}
			p.accountOrder = append(p.accountOrder, state.AccountID)
		}
	}
	// The generations the caller read under (#75): a stale one refuses the whole request before the decision, so
	// nothing runs under a source the caller didn't see. An account no stored target is on is not checked.
	for _, want := range expected {
		if facts := p.accounts[want.AccountID]; facts != nil && facts.source.Generation != want.Generation {
			return nil, &StaleSourceError{AccountID: want.AccountID, Expected: want.Generation, Current: facts.source.Generation}
		}
	}

	// One decision, on the action as proposed.
	facts := actionpolicy.Facts{}
	for _, id := range p.ids {
		if _, ok := p.byID[id]; ok {
			facts.TargetIDs = append(facts.TargetIDs, id)
		}
	}
	for _, account := range p.accountOrder {
		mailbox := account
		if logical := p.accounts[account].source.LogicalMailboxID; logical != nil && *logical != "" {
			mailbox = *logical
		}
		if !slices.Contains(facts.LogicalMailboxIDs, mailbox) {
			facts.LogicalMailboxIDs = append(facts.LogicalMailboxIDs, mailbox)
		}
		if proposed.Move != nil && !facts.DestinationIsTrash {
			// The device's own Trash reading (special-use, then name rank, over the cached list), not equality with
			// the one Trash it picks: "Deleted Items" beside "Trash" is a Trash too. An account with no cached
			// mailboxes can't say, so its move counts as one (an agent asks).
			trash, listed, err := e.cfg.Folders.IsTrash(ctx, account, proposed.Move.Destination)
			if err != nil {
				return nil, err
			}
			facts.DestinationIsTrash = trash || !listed
		}
	}
	if proposed.Move != nil {
		facts.Destination = proposed.Move.Destination
	}
	p.decision = actionpolicy.Decide(actionpolicy.Input{Entry: entry, Actor: policyActor(actor), Grant: grant,
		Context: policyContext(actionContext), Facts: facts, Now: now})
	return p, nil
}

// Perform answers PerformAction (the schema's performAction says what each member does).
func (e *Executor) Perform(ctx context.Context, request api.PerformAction) (api.ActionResult, error) {
	proposed, entry, err := validated(request.Action)
	if err != nil {
		return api.ActionResult{}, err
	}
	if entry.Capability == mailactionsv1.ActionCapabilityRead {
		return api.ActionResult{}, invalid("%s is a read action: ReadAction performs it", entry.ID)
	}
	if !canonicalUUID.MatchString(request.IdempotencyKey) {
		return api.ActionResult{}, invalid("idempotencyKey is not a canonical lowercase UUID")
	}
	if request.Grant != nil {
		return api.ActionResult{}, errGrantObject()
	}
	if request.Actor.GrantID != nil {
		return api.ActionResult{}, errActorGrant()
	}
	now := e.cfg.Now()
	// A signed request's grant, before any target is read; its actor names the grant from here on.
	grant, err := e.authenticate(ctx, &request, entry.ID, now)
	if err != nil {
		return api.ActionResult{}, err
	}
	// A key that holds an approval answers its answer: a retry never holds it again nor runs it here.
	if held, err := e.heldRetry(ctx, request, proposed, now); err != nil || held != nil {
		if err != nil {
			return api.ActionResult{}, err
		}
		return *held, nil
	}
	result := api.ActionResult{ActionID: entry.ID, Targets: []api.ActionTargetResult{}}
	p, err := e.prepare(ctx, proposed, entry, request.Actor, grant, request.Context, request.ExpectedSources, now)
	if err != nil {
		return api.ActionResult{}, err
	}
	ids, byID, accounts, decision := p.ids, p.byID, p.accounts, p.decision
	p.annotate(&result)
	denied := func(reason string) (api.ActionResult, error) {
		result.Status = api.ActionResultStatusDenied
		if reason != "" {
			result.Reason = &reason
		}
		return result, nil
	}

	// Deny and queue stand whatever the approval says: a card is only ever issued for confirm.
	if decision.Verdict == actionpolicy.Deny || (decision.Verdict == actionpolicy.Queue && request.Approval != nil) {
		return denied("")
	}
	// Queue: held in the approval queue until a person answers it (#71); nothing changes now.
	if decision.Verdict == actionpolicy.Queue {
		return e.hold(ctx, request, entry, proposed, p, now, result)
	}
	// The approval: a person's answer to this action's card, from this actor.
	executed := proposed
	var tokenExpires time.Time
	if approval := request.Approval; approval != nil {
		reason, expires := e.checkToken(approval.ConfirmationToken, proposed, request.Actor, now)
		if reason != "" {
			return denied(reason)
		}
		tokenExpires = expires
		if approval.Selection != nil {
			for _, id := range approval.Selection {
				if !slices.Contains(ids, id) {
					return denied(ReasonSelectionNotSubset)
				}
			}
			var kept []string
			for _, id := range ids {
				if slices.Contains(approval.Selection, id) {
					kept = append(kept, id)
				}
			}
			executed = withMessageIDs(proposed, kept)
		}
	} else if decision.Verdict == actionpolicy.Confirm {
		token, expires, err := e.issueToken(proposed, request.Actor, now)
		if err != nil {
			return api.ActionResult{}, err
		}
		at := seconds(expires)
		result.Status, result.ConfirmationToken, result.ConfirmationExpiresAt = api.ActionResultStatusNeedsConfirmation, &token, &at
		return result, nil
	}

	// The key is bound to what it runs, and an approval's token is spent by it, before anything changes: a retry of
	// the same request passes; the key with another action, selection or actor, or the token under another key, is
	// refused (a person approved one selection, once).
	requestPrint, err := fingerprint(executed, request.Actor)
	if err != nil {
		return api.ActionResult{}, err
	}
	claim := sqlite.ActionRequestClaim{IdempotencyKey: request.IdempotencyKey, Fingerprint: requestPrint, Now: seconds(now)}
	if request.Approval != nil {
		claim.TokenHash, claim.TokenExpiresAt = tokenHash(request.Approval.ConfirmationToken), seconds(tokenExpires)
	}
	switch err := e.cfg.Store.ClaimActionRequest(ctx, claim); {
	case errors.Is(err, sqlite.ErrActionTokenSpent):
		return denied(ReasonConfirmationInvalid)
	case errors.Is(err, sqlite.ErrActionKeyReused) && request.Approval != nil:
		return denied(ReasonConfirmationInvalid)
	case errors.Is(err, sqlite.ErrActionKeyReused):
		return api.ActionResult{}, invalid("idempotencyKey already ran another action (another kind, targets or actor): use a new key")
	case err != nil:
		return api.ActionResult{}, err
	}

	e.execute(ctx, request, entry, executed, byID, accounts, now, &result)
	result.Untrusted = actionpolicy.ResultUntrusted(entry, actionpolicy.ResultStatus(result.Status))
	return result, nil
}

// execute performs executed on its stored targets and fills result's targets, status, undo and leavesAt.
func (e *Executor) execute(ctx context.Context, request api.PerformAction, entry mailactionsv1.ActionCatalogEntry,
	executed mailactionsv1.Action, byID map[string]sqlite.ActionTargetState, accounts map[string]*accountFacts, now time.Time,
	result *api.ActionResult) {
	actorJSON, _ := json.Marshal(request.Actor)
	actor := string(actorJSON)
	undoEntryID := router.OperationIDDerivedFrom("plainpost.action.undo\x00" + request.IdempotencyKey)
	options := func(id string) router.IntentOptions {
		o := router.IntentOptions{OperationID: router.OperationIDDerivedFrom("plainpost.action.target\x00" + request.IdempotencyKey + "\x00" + id),
			Actor: &actor}
		if request.UndoWindowMs != nil {
			o.UndoWindow = time.Duration(*request.UndoWindowMs) * time.Millisecond
		}
		if request.UndoTitle != nil {
			o.Undo, o.UndoTitle, o.UndoEntryID = true, *request.UndoTitle, undoEntryID
		}
		return o
	}
	// Each account's folder for a move whose destination is a role (resolved once per account).
	spamFolders := map[string]string{}
	spamErrors := map[string]error{}
	folderFor := func(account string) (*string, error) {
		switch {
		case executed.Move != nil:
			return &executed.Move.Destination, nil
		case executed.Unarchive != nil:
			inbox := accounts[account].roles.Inbox
			return &inbox, nil
		case executed.Spam != nil, executed.NotSpam != nil:
			if err, failed := spamErrors[account]; failed {
				return nil, err
			}
			if folder, ok := spamFolders[account]; ok {
				return &folder, nil
			}
			folder, err := e.cfg.Folders.SpamDestination(ctx, account, executed.NotSpam != nil)
			if err != nil {
				spamErrors[account] = err
				return nil, err
			}
			spamFolders[account] = folder
			return &folder, nil
		}
		return nil, nil
	}

	kind, routed := intentKind(executed)
	bulk := e.performBulk(ctx, request, executed, kind, routed, byID, folderFor, options)
	changed := map[string][]string{} // account → the targets changed or queued, for the inverse
	var accountOrder []string
	var undoEntry string
	var leavesAt float64
	counts := map[api.ActionTargetResultOutcome]int{}
	for _, id := range messageIDs(executed) {
		target := api.ActionTargetResult{ID: id}
		state, stored := byID[id]
		if !stored {
			target.Outcome = api.ActionTargetResultOutcomeNotFound
			result.Targets = append(result.Targets, target)
			counts[target.Outcome]++
			continue
		}
		account := state.AccountID
		target.AccountID = &account
		var failure error
		switch {
		case routed:
			folder, err := folderFor(account)
			if err != nil {
				failure = err
				break
			}
			o := options(id)
			// A target of a Node account's bulk intent was journaled with the batch (performBulk).
			dispatch, inBulk := bulk[id]
			if !inBulk {
				dispatch, err = e.cfg.Router.PerformIntentWith(ctx, kind, id, folder, o)
			}
			if errors.Is(err, router.ErrMessageNotFound) {
				target.Outcome = api.ActionTargetResultOutcomeNotFound
				break
			}
			if err != nil {
				failure = err
				break
			}
			operationID := dispatch.OperationID
			target.OperationID = &operationID
			if dispatch.UndoEntryID != "" || (o.Undo && dispatch.OperationID == o.OperationID) {
				// The entry is the key's: a re-submit's journal writes nothing new, so it names the entry the first made.
				undoEntry = o.UndoEntryID
			}
			if dispatch.Direct != nil && dispatch.Direct.MailboxPath != "" {
				path := dispatch.Direct.MailboxPath
				target.MailboxPath = &path
			}
			switch dispatch.Outcome {
			case router.OutcomeConfirmed:
				target.Outcome = api.ActionTargetResultOutcomeDone
			case router.OutcomeWaitingForNode, router.OutcomeUncertain:
				target.Outcome = api.ActionTargetResultOutcomeQueued
				if record, err := e.cfg.Store.MailIntent(ctx, operationID); err == nil && record != nil && record.NotBefore != nil &&
					record.State == sqlite.MailIntentPending && record.Route == nil && *record.NotBefore > seconds(now) {
					leavesAt = max(leavesAt, *record.NotBefore)
				}
			default:
				target.Outcome = api.ActionTargetResultOutcomeFailed
				text := dispatch.Failure
				if text == "" {
					text = string(dispatch.Outcome)
				}
				// Refused before any provider effect: the message is as it was.
				code := api.CoreErrorCodeMailRefused
				target.Failure, target.FailureCode = &text, &code
			}
		case executed.LabelAdd != nil || executed.LabelRemove != nil:
			add, label := executed.LabelAdd != nil, ""
			if add {
				label = executed.LabelAdd.LabelID
			} else {
				label = executed.LabelRemove.LabelID
			}
			// Fenced on the source read before the decision, as the typed SetMessageLabel is: a flip since refuses.
			// An account with no source row (implicitly Direct, generation 0) has nothing to fence on.
			var fence *sqlite.SourceFence
			if generation := accounts[account].source.Generation; generation > 0 {
				fence = &sqlite.SourceFence{AccountID: account, Generation: generation}
			}
			seq, err := e.cfg.Store.SetUserLabelFenced(ctx, id, label, add, fence)
			if err != nil {
				failure = err
				break
			}
			target.Outcome = api.ActionTargetResultOutcomeDone
			if e.cfg.LabelChanged != nil {
				e.cfg.LabelChanged(id, seq)
			}
		}
		if failure != nil {
			target.Outcome = api.ActionTargetResultOutcomeFailed
			text, code := e.cfg.FailureText(failure), e.cfg.FailureCode(failure)
			target.Failure, target.FailureCode = &text, &code
		}
		if target.Outcome == api.ActionTargetResultOutcomeDone || target.Outcome == api.ActionTargetResultOutcomeQueued {
			if _, seen := changed[account]; !seen {
				accountOrder = append(accountOrder, account)
			}
			changed[account] = append(changed[account], id)
		}
		counts[target.Outcome]++
		result.Targets = append(result.Targets, target)
	}

	succeeded := counts[api.ActionTargetResultOutcomeDone] + counts[api.ActionTargetResultOutcomeQueued]
	switch {
	case succeeded == 0:
		result.Status = api.ActionResultStatusFailed
	case counts[api.ActionTargetResultOutcomeFailed]+counts[api.ActionTargetResultOutcomeNotFound] > 0:
		result.Status = api.ActionResultStatusPartial
	case counts[api.ActionTargetResultOutcomeQueued] > 0:
		result.Status = api.ActionResultStatusQueued
	default:
		result.Status = api.ActionResultStatusDone
	}
	if leavesAt > 0 {
		result.LeavesAt = &leavesAt
	}
	if succeeded > 0 {
		result.Undo = e.undoPlan(executed, byID, accounts, changed, accountOrder, spamFolders, undoEntry, now)
	}
}

// performBulk journals, for each account whose stored targets go as one Node bulk job (Router.BulkEligible: a large
// batch of a Node account in Node mode whose Node takes bulk intents, #46), its targets as one bulk intent, under the
// row IDs and the undo entry the per-target path would give them, and a job ID derived from the key, so a retried
// request journals nothing twice. It returns each such target's dispatch; every other target (a Direct account's, a
// small batch's) goes per message, as before, and so does an account whose batch the router refuses.
func (e *Executor) performBulk(ctx context.Context, request api.PerformAction, executed mailactionsv1.Action, kind sqlite.MailIntentKind,
	routed bool, byID map[string]sqlite.ActionTargetState, folderFor func(string) (*string, error),
	options func(string) router.IntentOptions) map[string]router.Dispatch {
	out := map[string]router.Dispatch{}
	if !routed {
		return out
	}
	byAccount := map[string][]string{}
	var accounts []string
	for _, id := range messageIDs(executed) {
		state, stored := byID[id]
		if !stored {
			continue
		}
		if _, seen := byAccount[state.AccountID]; !seen {
			accounts = append(accounts, state.AccountID)
		}
		byAccount[state.AccountID] = append(byAccount[state.AccountID], id)
	}
	for _, account := range accounts {
		ids := byAccount[account]
		if !e.cfg.Router.BulkEligible(ctx, account, kind, len(ids)) {
			continue
		}
		folder, err := folderFor(account)
		if err != nil {
			continue
		}
		bulk, err := e.cfg.Router.PerformBulkIntent(ctx, router.BulkIntent{Account: account, Kind: kind, MessageIDs: ids, Folder: folder,
			JobID:       "bk-" + router.OperationIDDerivedFrom("plainpost.action.bulk\x00"+request.IdempotencyKey+"\x00"+account),
			OperationID: func(id string) string { return options(id).OperationID }, Options: options(ids[0])})
		if err != nil {
			continue
		}
		for id, dispatch := range bulk.Dispatches {
			out[id] = dispatch
		}
	}
	return out
}

// undoPlan is the inverse of what changed, account by account (each with its own role folders), from the targets'
// state read before the change. An account that lacks a role folder its inverse needs (the action itself ran: the
// provider or the Node resolved the folder) is left out and named in skippedAccountIDs; nil when no account has an
// inverse.
func (e *Executor) undoPlan(executed mailactionsv1.Action, byID map[string]sqlite.ActionTargetState,
	accounts map[string]*accountFacts, changed map[string][]string, accountOrder []string, spamFolders map[string]string,
	undoEntry string, now time.Time) *api.ActionUndoPlan {
	plan := &api.ActionUndoPlan{Kind: api.ActionUndoPlanKindInverse, Actions: []mailactionsv1.Action{}}
	inverted := 0
	for _, account := range accountOrder {
		ids := changed[account]
		roles := accounts[account].roles
		policyRoles := actionpolicy.Roles{Inbox: roles.Inbox, Archive: roles.Archive, Trash: roles.Trash, Junk: roles.Junk}
		if policyRoles.Archive == "" {
			policyRoles.Archive = "Archive" // the folder the Direct archive creates on an account without one
		}
		if folder, ok := spamFolders[account]; ok {
			if executed.NotSpam != nil {
				policyRoles.Inbox = folder
			} else {
				policyRoles.Junk = folder
			}
		}
		before := actionpolicy.Before{Roles: policyRoles}
		for _, id := range ids {
			state := byID[id]
			before.Messages = append(before.Messages, actionpolicy.MessageState{ID: id, Mailbox: state.Mailbox, Seen: state.Seen,
				Flagged: state.Flagged, LabelIDs: state.LabelIDs})
		}
		undo, err := actionpolicy.Inverse(withMessageIDs(executed, ids), before, now)
		if err != nil {
			plan.SkippedAccountIDs = append(plan.SkippedAccountIDs, account)
			continue
		}
		inverted++
		plan.Actions = append(plan.Actions, undo.Inverse...)
		plan.ExpiresAt = seconds(undo.ExpiresAt)
	}
	if inverted == 0 {
		return nil
	}
	if undoEntry != "" {
		plan.UndoEntryID = &undoEntry
	}
	return plan
}
