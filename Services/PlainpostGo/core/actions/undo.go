package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/policy/actionpolicy"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// DeniedError is an Undo the policy doesn't allow its actor (forbidden): the inverse of ActionID, for Reason.
type DeniedError struct {
	ActionID string
	Verdict  actionpolicy.Verdict
	Reason   string
}

func (e *DeniedError) Error() string {
	return fmt.Sprintf("Undo isn't allowed for this actor: %s is %s (%s)", e.ActionID, e.Verdict, e.Reason)
}

// inverseActionID is the catalogue action an inverse journal row performs.
var inverseActionID = map[sqlite.MailIntentKind]string{
	sqlite.MailIntentMove:       "mail.move",
	sqlite.MailIntentFlag:       "mail.flag",
	sqlite.MailIntentUnflag:     "mail.unflag",
	sqlite.MailIntentMarkRead:   "mail.mark_read",
	sqlite.MailIntentMarkUnread: "mail.mark_unread",
}

// Undo answers the Undo request (agent-actions design 3.1: undo runs as whoever pressed Undo). The entry's inverses
// are decided as actions of request.Actor, grouped by action and destination, before anything is cancelled or
// journaled: one that isn't allowed refuses the whole Undo (DeniedError). Then the router undoes the entry, journaling
// each inverse with request.Actor. An entry that doesn't exist, is undone or expired is left to the router's answer.
// Context absent: attended, and tainted unless the actor is a person.
func (e *Executor) Undo(ctx context.Context, request api.Undo) ([]router.UndoStep, error) {
	if request.Actor.GrantID != nil {
		return nil, errActorGrant()
	}
	actorJSON, err := json.Marshal(request.Actor)
	if err != nil {
		return nil, err
	}
	actor := string(actorJSON)
	now := e.cfg.Now()
	entry, err := e.cfg.Store.UndoEntryByID(ctx, request.EntryID)
	if err != nil {
		return nil, err
	}
	if entry != nil && !entry.Undone && !entry.Expired(seconds(now)) {
		if err := e.decideUndo(ctx, *entry, request, now); err != nil {
			return nil, err
		}
	}
	return e.cfg.Router.Undo(ctx, request.EntryID, &actor)
}

type inverseGroup struct {
	actionID, destination string
	messageIDs            []string
	accounts              []string
}

func (e *Executor) decideUndo(ctx context.Context, entry sqlite.UndoEntry, request api.Undo, now time.Time) error {
	run := api.ActionContext{Attended: true, Tainted: request.Actor.Origin != api.ActionActorOriginHuman}
	if request.Context != nil {
		run = *request.Context
	}
	var groups []*inverseGroup
	for _, inverse := range entry.Inverse {
		record, err := e.cfg.Store.MailIntent(ctx, inverse.OperationID)
		if err != nil {
			return err
		}
		if record == nil || record.State == sqlite.MailIntentFailed {
			continue // the router skips it too
		}
		id, ok := inverseActionID[inverse.Kind]
		if !ok {
			return &DeniedError{ActionID: string(inverse.Kind), Verdict: actionpolicy.Deny, Reason: string(actionpolicy.ReasonNotPermitted)}
		}
		destination := ""
		if inverse.Folder != nil {
			destination = *inverse.Folder
		}
		var group *inverseGroup
		for _, g := range groups {
			if g.actionID == id && g.destination == destination {
				group = g
			}
		}
		if group == nil {
			group = &inverseGroup{actionID: id, destination: destination}
			groups = append(groups, group)
		}
		if !slices.Contains(group.messageIDs, inverse.MessageID) {
			group.messageIDs = append(group.messageIDs, inverse.MessageID)
		}
		if !slices.Contains(group.accounts, record.AccountID) {
			group.accounts = append(group.accounts, record.AccountID)
		}
	}
	for _, group := range groups {
		catalogEntry, ok := actionpolicy.Entry(group.actionID)
		if !ok {
			return &DeniedError{ActionID: group.actionID, Verdict: actionpolicy.Deny, Reason: string(actionpolicy.ReasonNotPermitted)}
		}
		facts := actionpolicy.Facts{TargetIDs: group.messageIDs, Destination: group.destination}
		for _, account := range group.accounts {
			source, err := e.cfg.Store.AccountMailSourceOf(ctx, account)
			if err != nil {
				return err
			}
			mailbox := account
			if source.LogicalMailboxID != nil && *source.LogicalMailboxID != "" {
				mailbox = *source.LogicalMailboxID
			}
			if !slices.Contains(facts.LogicalMailboxIDs, mailbox) {
				facts.LogicalMailboxIDs = append(facts.LogicalMailboxIDs, mailbox)
			}
			if group.actionID == "mail.move" && !facts.DestinationIsTrash {
				trash, listed, err := e.cfg.Folders.IsTrash(ctx, account, group.destination)
				if err != nil {
					return err
				}
				facts.DestinationIsTrash = trash || !listed
			}
		}
		decision := actionpolicy.Decide(actionpolicy.Input{Entry: catalogEntry, Actor: policyActor(request.Actor), Context: policyContext(run),
			Facts: facts, Now: now})
		if decision.Verdict != actionpolicy.Allow {
			return &DeniedError{ActionID: group.actionID, Verdict: decision.Verdict, Reason: string(decision.Reason)}
		}
	}
	return nil
}
