package ffi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Actor and activity (team-foundations design 2.7, TF-14, #24; Protocol/core-api-v1/README.md, "Actor and
// activity"). Every request kind that changes mail state is a mutation kind (mutationKinds): before it runs the core
// resolves who it is for (mutationActor), puts that actor on the request's context so the router journals every row
// it writes with it (router.WithActor: a Node change is signed as it), and after it answers appends one
// core_activity entry per target to the core's log (sqlite.AppendActivity), Direct and Node alike. ActivityLog reads
// the log back as activity.v1 entries (protocol/activity, the Sync Node's shape). Every other submit kind is listed
// in notMutationKinds with the reason it isn't one; TestEveryRequestKindIsClassifiedForTheActor fails until a new
// kind is in one of the two.

// actorSource is where a mutation kind's actor comes from.
type actorSource int

const (
	// actorEnvelope: requestEnvelope.actor, else the core's Config.channelActor, else invalid_request.
	actorEnvelope actorSource = iota + 1
	// actorPayload: the request names its own (PerformAction, Undo); the envelope's is ignored.
	actorPayload
	// actorRule: a rule's (the rule engine's and the Smart Inbox's writes); the envelope's is ignored.
	actorRule
)

// mutationSpec is one mutation kind: where its actor comes from, and how its activity entries are read. record runs
// before the request, on the writer's store (it reads what the targets are while they still exist), and returns
// how to read the entries from the response; nil: the kind is attributed but writes no entry (its reason is in
// unloggedMutations).
type mutationSpec struct {
	actor  actorSource
	record func(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish
}

// activityFinish reads a mutation's entries from its response.
type activityFinish func(response api.ResponseEnvelope) []activityItem

// activityItem is one entry before the actor and time are added.
type activityItem struct {
	action, targetKind, targetID string
	accountID, threadID, logical string
	result                       activity.Result
	operationID, undoOf          string
	collapse                     time.Duration
	// actor, when set, is the entry's actor in place of the request's (an approved held change's run is its
	// proposer's, while the answer is the person's).
	actor *api.ActionActor
}

// draftCollapse: a draft's saves within this long by the same actor are one entry.
const draftCollapse = 10 * time.Minute

// ruleActor is the actor of the rule kinds.
var ruleActor = func() api.ActionActor {
	surface := api.ActionActorSurface("rule")
	return api.ActionActor{Origin: api.ActionActorOrigin("rule"), Surface: &surface}
}()

// mutationKinds are the request kinds that change mail state (TestMutationKindsRecordTheirActor lists each one).
var mutationKinds = map[string]mutationSpec{
	// The action contract: the request names its actor.
	api.PerformActionKind: {actor: actorPayload, record: recordPerformAction},
	api.UndoKind:          {actor: actorPayload, record: recordUndo},
	// The approval queue: the person's answer (answeredBy); an approved change's run is logged as its proposer's.
	api.AnswerActionApprovalKind: {actor: actorPayload, record: recordAnswerActionApproval},
	// A person's (or Ask Mail's, the CLI's, a rule's) change through the envelope.
	api.MailboxActionKind:               {actor: actorEnvelope, record: recordMailboxAction},
	api.PerformMailIntentKind:           {actor: actorEnvelope, record: recordPerformMailIntent},
	api.JournalArchiveBatchKind:         {actor: actorEnvelope, record: recordJournalArchiveBatch},
	api.CancelMailIntentKind:            {actor: actorEnvelope, record: recordCancelMailIntent},
	api.SetMessageLabelKind:             {actor: actorEnvelope, record: recordSetMessageLabel},
	api.MailLabelWriteKind:              {actor: actorEnvelope, record: recordMailLabelWrite},
	api.SaveDraftKind:                   {actor: actorEnvelope, record: recordSaveDraft},
	api.DeleteDraftKind:                 {actor: actorEnvelope, record: recordDraft("draft.delete", 0)},
	api.SyncDraftToServerKind:           {actor: actorEnvelope, record: recordDraft("draft.sync", draftCollapse)},
	api.SendDraftKind:                   {actor: actorEnvelope, record: recordDraft("draft.send", 0)},
	api.SaveNodeDraftKind:               {actor: actorEnvelope, record: recordNodeDraft("draft.save", draftCollapse)},
	api.SendMailIntentKind:              {actor: actorEnvelope, record: recordNodeDraft("draft.send", 0)},
	api.RequestSendKind:                 {actor: actorEnvelope, record: recordRequestSend},
	api.DeliverApprovedSendKind:         {actor: actorEnvelope, record: recordSendRequest("send.deliver")},
	api.DenySendKind:                    {actor: actorEnvelope, record: recordSendRequest("send.deny")},
	api.CancelSendRequestKind:           {actor: actorEnvelope, record: recordSendRequest("send.cancel")},
	api.ScheduleJobKind:                 {actor: actorEnvelope, record: recordScheduleJob},
	api.CancelJobKind:                   {actor: actorEnvelope, record: recordCancelJob},
	api.SubmitScheduledJobOperationKind: {actor: actorEnvelope, record: recordScheduledJobOperation},
	// Routed scheduling (CR-7): a device job or the account's Node, logged alike (activity_schedule_mail.go).
	api.ScheduleMailKind:        {actor: actorEnvelope, record: recordScheduleMail},
	api.UpdateScheduledMailKind: {actor: actorEnvelope, record: recordUpdateScheduledMail},
	api.CancelScheduledMailKind: {actor: actorEnvelope, record: recordCancelScheduledMail},
	// The rule engine's writes: a rule's.
	api.RecordRuleActionsKind:   {actor: actorRule, record: recordRuleActions},
	api.MailRuleRunWriteKind:    {actor: actorRule},
	api.ApplyRuleToExistingKind: {actor: actorRule, record: recordApplyRuleToExisting},
	api.CancelRuleRunKind:       {actor: actorRule},
	api.MarkAutoDoneKind:        {actor: actorRule},
	// The Smart Inbox's writes: a rule's (the person's Smart Inbox settings).
	api.SetClassificationKind:  {actor: actorRule},
	api.SetClassificationsKind: {actor: actorRule},
	api.SetAILabelsKind:        {actor: actorRule},
}

// unloggedMutations are the mutation kinds that write no entry, and why.
var unloggedMutations = map[string]string{
	api.MailRuleRunWriteKind:   "an existing-mail run's bookkeeping: the run's changes are RecordRuleActions' and MailboxAction's entries",
	api.CancelRuleRunKind:      "Undo of an existing-mail run: its held jobs are cancelled before they ran, so nothing it logged happened",
	api.MarkAutoDoneKind:       "Auto Done's bookkeeping after the archive, which is its MailboxAction's entry",
	api.SetClassificationKind:  "the Smart Inbox's category, a derived view recomputed from the message",
	api.SetClassificationsKind: "the Smart Inbox's categories, a derived view recomputed from the messages",
	api.SetAILabelsKind:        "the Smart Inbox's labels, a derived view recomputed from the message",
}

// notMutationKinds are the submit kinds that aren't mutations of mail state, and why (the reads never are).
var notMutationKinds = map[string]string{
	api.PingKind: "a probe", api.CancelSubmitKind: "cancels a request, changes nothing itself",
	api.EvaluateRulesKind:   "pure: evaluates rules over the given messages",
	api.RegisterAccountKind: "the account registry (setup), not mail state", api.RemoveAccountKind: "the account registry",
	api.AddAccountKind: "the account registry", api.UpdateAccountKind: "the account registry", api.DeleteAccountKind: "the account registry (its purge erases the account's log too)",
	api.VerifyIMAPKind: "a provider check", api.DetectProviderKind: "a provider lookup", api.OAuthExchangeKind: "sign-in",
	api.OAuthRefreshKind: "sign-in", api.GoogleProfileKind: "sign-in", api.MicrosoftVerifyKind: "sign-in",
	api.SendSMTPKind: "a provider transport the outbox drives (SendDraft is the send)", api.SendGraphKind: "a provider transport the outbox drives (SendDraft is the send)",
	api.RenderDraftKind:      "renders, writes nothing",
	api.ApplyMirrorBatchKind: "DEBUG seeding of provider state", api.JournalIntentKind: "DEBUG seeding of the journal", api.QueuedChangeKind: "DEBUG seeding of a queued change",
	api.AccountStoreWriteKind: "the host's setup cache, sync preferences and deletion purge: no message's state",
	api.HostMirrorWriteKind:   "the Node mirror's projection of the Node's state (and the hiding of a Node bulk job the Node logs)",
	api.HostQueuedWriteKind:   "the host's queued-change bookkeeping",
	api.SyncNowKind:           "a sync: provider state, not a decision", api.HistoricalSyncKind: "a sync", api.RunForKind: "a background window",
	api.DefinitionWriteKind:   "definitions (configuration)",
	api.ImportUserRecordsKind: "definitions (configuration)", api.ImportMailRuleRunsKind: "the app DB's run bookkeeping, handed over once", api.PutUserRecordKind: "user records (configuration)",
	api.DeleteUserRecordKind: "user records (configuration)", api.SetUserRecordKindsKind: "user-record sync bookkeeping",
	api.SetAutoDoneHostKind:           "the host's Auto Done switch and holds, not mail state (the loop's archives are its MailboxActions' entries)",
	api.AutoDoneStatusKind:            "a read of Auto Done's state",
	api.ArmSendAndDoneKind:            "an obligation kept for later, not mail state (its Done is the person's PerformAction, with that entry)",
	api.ImportUserRecordSyncStateKind: "user-record sync bookkeeping", api.UserRecordSyncKind: "user-record sync", api.AckUserRecordsKind: "user-record sync bookkeeping",
	api.DispatchArchiveBatchKind: "dispatches rows JournalArchiveBatch journaled, each with its own actor",
	api.ClaimRoutedSendKind:      "the send route's bookkeeping", api.SettleRoutedSendKind: "the send route's bookkeeping",
	api.ApprovedSendRouteKind: "the send route's bookkeeping",
	api.ResetStoreKind:        "the store itself", api.CarryOverHeldKind: "the store itself", api.CheckpointKind: "the store itself",
	api.NodeClientStartKind: "the Node client's lifecycle", api.NodeClientStopKind: "the Node client's lifecycle",
	api.NodeClientInvalidateKind: "the Node client's lifecycle", api.NodeClientSetVaultOpenKind: "the Node client's lifecycle",
	api.NodeMirrorWakeKind: "the Node mirror's passes", api.NodeMirrorPassBeforeKind: "the Node mirror's passes", api.NodeMirrorPassesKind: "the Node mirror's passes",
	api.NodeProxyRequestKind: "the app's own Node routes, signed and logged by the Node", api.NodeAttachmentFetchKind: "a download", api.DownloadAttachmentsKind: "a download (attachment bytes into the store; no mail state changes)",
	api.ScheduledMailKind: "a read of an account's scheduled jobs (device or Node)",
	api.LoadOlderMailKind: "old mail the user scrolled to, loaded into the store (no mail state changes)",
	api.NodeSearchKind:    "a search", api.NodeSwitchDiagnosisKind: "a diagnosis", api.ImportNodePendingSwitchesKind: "the switcher's bookkeeping",
	api.NodeOverviewKind:      "a read of one Node (the Sync Node page)",
	api.AttachNodeAccountKind: "the Node account registry", api.ReleaseNodeAccountsKind: "the Node account registry",
	api.CalendarCapabilitiesKind: "calendar, not mail", api.CalendarCommandKind: "calendar, not mail", api.CalendarConfigureKind: "calendar, not mail",
	api.CalendarDisconnectKind: "calendar, not mail", api.CalendarFollowOperationKind: "calendar, not mail", api.CalendarIngestKind: "calendar, not mail",
	api.CalendarRefreshKind: "calendar, not mail",
	api.DebugPanicKind:      "DEBUG", api.DebugFatalErrorKind: "DEBUG", api.DebugHostEchoKind: "DEBUG", api.DebugNodeHostKind: "DEBUG",
	api.DebugStartSMTPFixtureKind: "DEBUG", api.DebugSMTPFixtureReportKind: "DEBUG", api.DebugDetectProviderScriptedKind: "DEBUG",
	api.DebugStartHTTPFixtureKind: "DEBUG", api.DebugHTTPFixtureReportKind: "DEBUG", api.DebugStartIMAPFixtureKind: "DEBUG",
	api.DebugTrustCertificateKind: "DEBUG", api.DebugRouteNodeToHostKind: "DEBUG", api.DebugSeedCalendarKind: "DEBUG",
	api.DebugSeedChangesKind: "DEBUG", api.DebugSeedMailboxKind: "DEBUG", api.DebugSeedConversationKind: "DEBUG",
	api.DebugCalendarWireCheckKind: "DEBUG", api.DebugMailActionVectorKind: "DEBUG",
	api.DebugActionClockKind: "DEBUG", api.DebugSeedAgentGrantSequenceKind: "DEBUG",
	api.DebugFeatureAvailabilityVectorKind: "DEBUG", api.DebugSeedNodeFeaturesKind: "DEBUG",
	api.IssueAgentGrantKind:  "agent grants (configuration; the grant keeps who issued it)",
	api.RevokeAgentGrantKind: "agent grants (configuration; the grant keeps who revoked it)",
}

// recordableActor checks an actor against activity.v1's rules: a known origin (human, agent, rule), an agent with
// its runID (or the grant it acts under), a person without one, a well-formed surface.
func recordableActor(actor api.ActionActor) error {
	if err := operationActor(actor).Validate(); err != nil {
		switch {
		case actor.Origin != "human" && actor.Origin != "agent" && actor.Origin != "rule":
			return fmt.Errorf("the actor's origin %q isn't one this core records", actor.Origin)
		case actor.Origin == "agent" && deref(actor.RunID) == "" && deref(actor.GrantID) == "":
			return errors.New("an agent actor names its runID")
		case actor.Origin == "human" && actor.RunID != nil:
			return errors.New("a person's actor names no runID")
		}
		return errors.New("the actor's runID or surface isn't well formed")
	}
	return nil
}

// operationActor is actor as activity.v1 records it. An outside agent's signed change (agent-actions slice 7) runs
// under the grant the core verified: the grant stands as its run until TF-15 names agent runs.
func operationActor(actor api.ActionActor) activity.OperationActor {
	op := activity.OperationActor{Origin: activity.Origin(actor.Origin), RunID: deref(actor.RunID)}
	if op.RunID == "" && op.Origin == activity.OriginAgent {
		op.RunID = deref(actor.GrantID)
	}
	if actor.Surface != nil {
		op.Surface = string(*actor.Surface)
	}
	return op
}

// mutationActor is who a mutation of kind is for (requestEnvelope.actor's order).
func (c *core) mutationActor(source actorSource, envelope api.RequestEnvelope) (api.ActionActor, error) {
	switch source {
	case actorRule:
		return ruleActor, nil
	case actorPayload:
		var actor api.ActionActor
		switch r := envelope.Request; {
		case r.PerformAction != nil:
			actor = r.PerformAction.Actor
			// An outside agent's signed request (an MCP client's on mcp, the browser extension's on local_api) is the
			// agent's under the grant it names, which the core checks
			// before anything runs (core/actions); the request's own actor never names one (invalid_request).
			if p := r.PerformAction; actor.Origin == "agent" && actor.GrantID == nil && p.GrantID != nil && p.Signature != nil {
				actor.GrantID = p.GrantID
			}
		case r.Undo != nil:
			actor = r.Undo.Actor
		case r.AnswerActionApproval != nil:
			actor = r.AnswerActionApproval.AnsweredBy
		}
		// An outside agent with neither a run nor a grant is the policy's to refuse (grant_required): it changes
		// nothing, and the log has no run to record it under.
		if actor.Origin == "agent" && actor.RunID == nil && actor.GrantID == nil && actor.Surface != nil && *actor.Surface != "agent_chat" {
			return actor, nil
		}
		// An origin this core doesn't know is the policy's (unknown_origin, denied, nothing changes); a known one
		// must be one the log can record.
		if actor.Origin == "human" || actor.Origin == "agent" || actor.Origin == "rule" {
			if err := recordableActor(actor); err != nil {
				return api.ActionActor{}, err
			}
		}
		return actor, nil
	}
	actor := envelope.Actor
	if actor == nil {
		actor = c.config.ChannelActor
	}
	if actor == nil {
		return api.ActionActor{}, errors.New("a mutation names its actor (requestEnvelope.actor), and this core has no channelActor")
	}
	if err := recordableActor(*actor); err != nil {
		return api.ActionActor{}, err
	}
	return *actor, nil
}

// runMutation answers a mutation: its actor resolved (or the request refused, changing nothing), the request run
// with the actor on its context, and its entries appended to the log. answer runs the kind's spec.
func (c *core) runMutation(ctx context.Context, envelope api.RequestEnvelope, spec mutationSpec, answer func(context.Context) api.ResponseEnvelope) api.ResponseEnvelope {
	actor, err := c.mutationActor(spec.actor, envelope)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	base := ctx
	if base == nil {
		base = c.ctx
	}
	actorJSON, err := json.Marshal(actor)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInternal, err.Error())
	}
	stored := string(actorJSON)
	var finish activityFinish
	var db *sqlite.DB
	if spec.record != nil && c.config.Role == api.CoreRoleWriter && recordableActor(actor) == nil {
		release := c.useStore()
		if db = c.sync.store; db != nil {
			finish = spec.record(base, db, envelope.Request)
		}
		release()
	}
	response := answer(router.WithActor(base, &stored))
	if finish != nil {
		// The entries are read (some read the store again) and written while db is still the core's store: a
		// ResetStore that swapped it meanwhile leaves them out with the file they described.
		release := c.useStore()
		if c.sync.store == db {
			if items := finish(response); len(items) > 0 {
				c.appendActivity(db, actor, items, envelope.TraceID)
			}
		}
		release()
	}
	return response
}

// appendActivity writes items as actor's on db, the core's store (the caller holds useStore). A write that fails is
// logged, never the request's failure: the change itself happened.
func (c *core) appendActivity(db *sqlite.DB, actor api.ActionActor, items []activityItem, traceID *string) {
	now := time.Now().UTC().Truncate(time.Second)
	records := make([]sqlite.ActivityRecord, 0, len(items))
	for _, item := range items {
		op := operationActor(actor)
		if item.actor != nil {
			op = operationActor(*item.actor)
		}
		records = append(records, sqlite.ActivityRecord{AccountID: item.accountID, ThreadID: item.threadID, At: now,
			Origin: string(op.Origin), RunID: op.RunID, Surface: op.Surface, Action: item.action, TargetKind: item.targetKind,
			TargetID: item.targetID, LogicalMailboxID: item.logical, Result: string(item.result), OperationID: item.operationID,
			UndoOf: item.undoOf, CollapseWithin: item.collapse})
	}
	if _, err := db.AppendActivity(c.ctx, records, now); err != nil {
		c.log(api.LogEventLevelError, "activity: "+err.Error(), deref(traceID))
	}
}

// resultOfError is how a refused request reads in the log: a provider's or the mail's refusal is rejected, a send
// whose delivery isn't known uncertain, a send that went but wasn't recorded applied; any other error (a malformed
// request, a missing target, a store problem) changed nothing and writes no entry.
func resultOfError(response api.ResponseEnvelope) (activity.Result, bool) {
	if response.Ok || response.Error == nil {
		return activity.ResultApplied, true
	}
	switch response.Error.Code {
	case api.CoreErrorCodeProviderFailure, api.CoreErrorCodeMailRefused:
		return activity.ResultRejected, true
	case api.CoreErrorCodeSendUncertain:
		return activity.ResultUncertain, true
	case api.CoreErrorCodeSentNotRecorded:
		return activity.ResultApplied, true
	}
	return "", false
}

// resultOfDispatch is how a journaled change's answer reads: failed or withdrawn rejected, uncertain uncertain, the
// rest (confirmed, waiting, queued in its window, cancelled) applied.
func resultOfDispatch(d *api.MailIntentDispatch) activity.Result {
	switch d.Outcome {
	case api.MailIntentDispatchOutcomeFailed, api.MailIntentDispatchOutcomeWithdrawn:
		return activity.ResultRejected
	case api.MailIntentDispatchOutcomeUncertain:
		return activity.ResultUncertain
	}
	return activity.ResultApplied
}

func activityMessageOwners(ctx context.Context, db *sqlite.DB, ids ...string) map[string]sqlite.ActivityOwner {
	owners, _ := db.ActivityMessageOwners(ctx, ids)
	return owners
}

// mailboxActionNames is MailboxAction's action as the action contract names it.
var mailboxActionNames = map[api.MailboxActionAction]string{
	"markRead": "mail.mark_read", "markUnread": "mail.mark_unread", "flag": "mail.flag", "unflag": "mail.unflag",
	"move": "mail.move", "archive": "mail.archive", "delete": "mail.trash", "deletePermanently": "mail.erase",
	"markAsJunk": "mail.spam", "markNotJunk": "mail.not_spam",
}

// intentNames is a journaled message change's kind (PerformMailIntent's intent, a journal row's kind) as the action
// contract names it.
var intentNames = map[string]string{
	"mark_read": "mail.mark_read", "mark_unread": "mail.mark_unread", "archive": "mail.archive", "delete": "mail.trash",
	"flag": "mail.flag", "unflag": "mail.unflag", "move": "mail.move", "save_draft": "draft.save", "send": "draft.send",
}

func messageItem(action, messageID string, owner sqlite.ActivityOwner, result activity.Result, operationID string) activityItem {
	return activityItem{action: action, targetKind: "message", targetID: messageID, accountID: owner.AccountID,
		threadID: owner.ThreadID, result: result, operationID: operationID}
}

func recordMailboxAction(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	a := request.MailboxAction
	owner := activityMessageOwners(ctx, db, a.MessageID)[a.MessageID]
	if owner.AccountID == "" {
		owner.AccountID = a.AccountID
	}
	return func(response api.ResponseEnvelope) []activityItem {
		result, ok := resultOfError(response)
		if !ok {
			return nil
		}
		operationID := deref(a.OperationID)
		if response.Ok && response.Result != nil && response.Result.MailIntentDispatch != nil {
			result, operationID = resultOfDispatch(response.Result.MailIntentDispatch), response.Result.MailIntentDispatch.OperationID
		}
		return []activityItem{messageItem(mailboxActionNames[a.Action], a.MessageID, owner, result, operationID)}
	}
}

func recordPerformMailIntent(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	p := request.PerformMailIntent
	owner := activityMessageOwners(ctx, db, p.MessageID)[p.MessageID]
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok || response.Result == nil || response.Result.MailIntentDispatch == nil {
			return nil
		}
		d := response.Result.MailIntentDispatch
		return []activityItem{messageItem(intentNames[string(p.Intent)], p.MessageID, owner, resultOfDispatch(d), d.OperationID)}
	}
}

func recordJournalArchiveBatch(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	owners := activityMessageOwners(ctx, db, request.JournalArchiveBatch.MessageIDs...)
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok || response.Result == nil || response.Result.JournalArchiveBatchResult == nil {
			return nil
		}
		var items []activityItem
		for _, intent := range response.Result.JournalArchiveBatchResult.Intents {
			items = append(items, messageItem("mail.archive", intent.MessageID, owners[intent.MessageID], activity.ResultApplied, intent.OperationID))
		}
		return items
	}
}

// journalTarget is the message a journaled change was made to, and its owner.
func journalTarget(ctx context.Context, db *sqlite.DB, operationID string) (string, sqlite.ActivityOwner, bool) {
	record, err := db.MailIntent(ctx, operationID)
	if err != nil || record == nil {
		return "", sqlite.ActivityOwner{}, false
	}
	if record.MessageID == nil {
		return "", sqlite.ActivityOwner{}, false
	}
	owner := activityMessageOwners(ctx, db, *record.MessageID)[*record.MessageID]
	if owner.AccountID == "" {
		owner.AccountID = record.AccountID
	}
	return *record.MessageID, owner, true
}

func recordCancelMailIntent(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	operationID := request.CancelMailIntent.OperationID
	messageID, owner, found := journalTarget(ctx, db, operationID)
	return func(response api.ResponseEnvelope) []activityItem {
		if !found || !response.Ok {
			return nil
		}
		item := messageItem("mail.undo", messageID, owner, activity.ResultApplied, operationID)
		item.undoOf = operationID
		return []activityItem{item}
	}
}

func recordUndo(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok || response.Result == nil || response.Result.UndoResult == nil {
			return nil
		}
		var items []activityItem
		for _, step := range response.Result.UndoResult.Steps {
			messageID, owner, found := journalTarget(ctx, db, step.OperationID)
			if !found {
				continue
			}
			operationID := step.OperationID
			if step.InverseOperationID != nil {
				operationID = *step.InverseOperationID
			}
			item := messageItem("mail.undo", messageID, owner, activity.ResultApplied, operationID)
			item.undoOf = step.OperationID
			items = append(items, item)
		}
		return items
	}
}

// performActionMessageIDs are the messages an action names (every mail-actions-v1 change names messageIDs).
func performActionMessageIDs(request *api.PerformAction) []string {
	raw, err := json.Marshal(request.Action)
	if err != nil {
		return nil
	}
	var targets struct {
		MessageIDs []string `json:"messageIDs"`
	}
	_ = json.Unmarshal(raw, &targets)
	return targets.MessageIDs
}

func recordPerformAction(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	perform := request.PerformAction
	ids := performActionMessageIDs(perform)
	owners := activityMessageOwners(ctx, db, ids...)
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok || response.Result == nil || response.Result.ActionResult == nil {
			return nil
		}
		// Refused before anything changed (denied): who tried what is the log's to keep.
		result := response.Result.ActionResult
		return actionResultItems(result, ids, owners)
	}
}

// actionResultItems are an ActionResult's entries: one per target it reached (a denied result: one per stored target
// of ids, rejected).
func actionResultItems(result *api.ActionResult, ids []string, owners map[string]sqlite.ActivityOwner) []activityItem {
	var items []activityItem
	if result.Status == api.ActionResultStatusDenied {
		for _, id := range ids {
			if owner, stored := owners[id]; stored {
				items = append(items, messageItem(result.ActionID, id, owner, activity.ResultRejected, ""))
			}
		}
		return items
	}
	for _, target := range result.Targets {
		outcome := activity.ResultApplied
		switch target.Outcome {
		case api.ActionTargetResultOutcomeNotFound:
			continue
		case api.ActionTargetResultOutcomeFailed:
			outcome = activity.ResultRejected
		}
		owner := owners[target.ID]
		if target.AccountID != nil {
			owner.AccountID = *target.AccountID
		}
		items = append(items, messageItem(result.ActionID, target.ID, owner, outcome, deref(target.OperationID)))
	}
	return items
}

func recordSetMessageLabel(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	s := request.SetMessageLabel
	owner := activityMessageOwners(ctx, db, s.MessageID)[s.MessageID]
	action := "mail.label_remove"
	if s.Add {
		action = "mail.label_add"
	}
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok {
			return nil
		}
		return []activityItem{messageItem(action, s.MessageID, owner, activity.ResultApplied, "")}
	}
}

func recordMailLabelWrite(_ context.Context, _ *sqlite.DB, request api.Request) activityFinish {
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok {
			return nil
		}
		var items []activityItem
		for _, op := range request.MailLabelWrite.Ops {
			switch {
			case op.UpsertMailLabel != nil:
				items = append(items, activityItem{action: "label.save", targetKind: "label", targetID: op.UpsertMailLabel.Label.ID, result: activity.ResultApplied})
			case op.DeleteMailLabel != nil:
				items = append(items, activityItem{action: "label.delete", targetKind: "label", targetID: op.DeleteMailLabel.LabelID, result: activity.ResultApplied})
			case op.MergeMailLabel != nil:
				item := activityItem{action: "label.merge", targetKind: "label", targetID: op.MergeMailLabel.FromLabelID, result: activity.ResultApplied}
				items = append(items, item)
			}
			// A rule's labels (DropRuleLabels, ReplaceRuleLabels) are the rule's definition: configuration.
		}
		return items
	}
}

func draftItem(action, draftID string, owner sqlite.ActivityOwner, result activity.Result, operationID string, collapse time.Duration) activityItem {
	return activityItem{action: action, targetKind: "draft", targetID: draftID, accountID: owner.AccountID, threadID: owner.ThreadID,
		result: result, operationID: operationID, collapse: collapse}
}

func draftOwner(ctx context.Context, db *sqlite.DB, draftID string) (sqlite.ActivityOwner, bool) {
	owners, _ := db.ActivityDraftOwners(ctx, []string{draftID})
	owner, stored := owners[draftID]
	return owner, stored
}

// recordSaveDraft: a draft not stored before is created, one stored is updated; saves by the same actor within
// draftCollapse are one entry.
func recordSaveDraft(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	draft := request.SaveDraft.Draft
	_, stored := draftOwner(ctx, db, draft.ID)
	action := "draft.update"
	if !stored {
		action = "draft.create"
	}
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok {
			return nil
		}
		owner, _ := draftOwner(ctx, db, draft.ID)
		return []activityItem{draftItem(action, draft.ID, owner, activity.ResultApplied, "", draftCollapse)}
	}
}

// recordDraft is a stored draft's change (delete, sync to the server, a direct send): read before it may go.
func recordDraft(action string, collapse time.Duration) func(context.Context, *sqlite.DB, api.Request) activityFinish {
	return func(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
		var draftID string
		switch {
		case request.DeleteDraft != nil:
			draftID = request.DeleteDraft.DraftID
		case request.SyncDraftToServer != nil:
			draftID = request.SyncDraftToServer.DraftID
		case request.SendDraft != nil:
			draftID = request.SendDraft.DraftID
		}
		owner, stored := draftOwner(ctx, db, draftID)
		return func(response api.ResponseEnvelope) []activityItem {
			result, ok := resultOfError(response)
			if !ok || !stored {
				return nil
			}
			return []activityItem{draftItem(action, draftID, owner, result, "", collapse)}
		}
	}
}

// recordNodeDraft is a journaled draft change (a Node save or send).
func recordNodeDraft(action string, collapse time.Duration) func(context.Context, *sqlite.DB, api.Request) activityFinish {
	return func(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
		draftID := ""
		if request.SaveNodeDraft != nil {
			draftID = request.SaveNodeDraft.DraftID
		} else if request.SendMailIntent != nil {
			draftID = request.SendMailIntent.DraftID
		}
		owner, _ := draftOwner(ctx, db, draftID)
		return func(response api.ResponseEnvelope) []activityItem {
			if !response.Ok || response.Result == nil || response.Result.MailIntentDispatch == nil {
				return nil
			}
			d := response.Result.MailIntentDispatch
			return []activityItem{draftItem(action, draftID, owner, resultOfDispatch(d), d.OperationID, collapse)}
		}
	}
}

func sendRequestItem(action, requestID string, owner sqlite.ActivityOwner, result activity.Result) activityItem {
	return activityItem{action: action, targetKind: "send_request", targetID: requestID, accountID: owner.AccountID,
		threadID: owner.ThreadID, result: result}
}

func recordRequestSend(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	owner, _ := draftOwner(ctx, db, request.RequestSend.DraftID)
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok || response.Result == nil || response.Result.SendRequested == nil {
			return nil
		}
		return []activityItem{sendRequestItem("send.request", response.Result.SendRequested.Request.ID, owner, activity.ResultApplied)}
	}
}

// recordSendRequest is a send request's decision or delivery (DeliverApprovedSend, DenySend, CancelSendRequest).
func recordSendRequest(action string) func(context.Context, *sqlite.DB, api.Request) activityFinish {
	return func(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
		var requestID string
		switch {
		case request.DeliverApprovedSend != nil:
			requestID = request.DeliverApprovedSend.RequestID
		case request.DenySend != nil:
			requestID = request.DenySend.RequestID
		case request.CancelSendRequest != nil:
			requestID = request.CancelSendRequest.RequestID
		}
		owners, _ := db.ActivitySendRequestOwners(ctx, []string{requestID})
		owner, stored := owners[requestID]
		return func(response api.ResponseEnvelope) []activityItem {
			result, ok := resultOfError(response)
			if !ok || !stored {
				return nil
			}
			return []activityItem{sendRequestItem(action, requestID, owner, result)}
		}
	}
}

// recordScheduleJob: an Undo Send is the draft's send, a snooze or Remind Me the message's, an approval's job the
// send request's decision; the job's ID is the entry's operation.
func recordScheduleJob(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	s := request.ScheduleJob
	var item activityItem
	switch {
	case s.UndoSend != nil:
		owner, _ := draftOwner(ctx, db, s.UndoSend.DraftID)
		item = draftItem("draft.send", s.UndoSend.DraftID, owner, activity.ResultApplied, s.JobID, 0)
	case s.Snooze != nil:
		action := "mail.snooze"
		if s.JobKind == "directRemind" {
			action = "mail.remind"
		}
		item = messageItem(action, s.Snooze.MessageID, activityMessageOwners(ctx, db, s.Snooze.MessageID)[s.Snooze.MessageID], activity.ResultApplied, s.JobID)
	case s.ApprovedDelivery != nil:
		owners, _ := db.ActivitySendRequestOwners(ctx, []string{s.ApprovedDelivery.RequestID})
		item = sendRequestItem("send.approve", s.ApprovedDelivery.RequestID, owners[s.ApprovedDelivery.RequestID], activity.ResultApplied)
		item.operationID = s.JobID
	case s.DenySend != nil:
		owners, _ := db.ActivitySendRequestOwners(ctx, []string{s.DenySend.RequestID})
		item = sendRequestItem("send.deny", s.DenySend.RequestID, owners[s.DenySend.RequestID], activity.ResultApplied)
		item.operationID = s.JobID
	default:
		item = activityItem{action: "job.schedule", targetKind: "job", targetID: s.JobID, result: activity.ResultApplied, operationID: s.JobID}
	}
	if item.accountID == "" {
		item.accountID = s.AccountID
	}
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok || response.Result == nil || response.Result.ScheduleJobResult == nil || !response.Result.ScheduleJobResult.Created {
			return nil
		}
		return []activityItem{item}
	}
}

// recordCancelJob: the job's cancel undoes what scheduling it did (undoOf: the job's ID).
func recordCancelJob(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	jobID := request.CancelJob.JobID
	jobs, _ := db.ActivityJobs(ctx, []string{jobID})
	job, stored := jobs[jobID]
	return func(response api.ResponseEnvelope) []activityItem {
		if !stored || !response.Ok || response.Result == nil || response.Result.CancelJobResult == nil || !response.Result.CancelJobResult.Cancelled {
			return nil
		}
		return []activityItem{{action: "job.cancel", targetKind: "job", targetID: jobID, accountID: job.AccountID,
			result: activity.ResultApplied, operationID: jobID, undoOf: jobID}}
	}
}

// scheduledJobOperationNames is a Node scheduler operation as the log names it.
var scheduledJobOperationNames = map[string]string{
	wire.ScheduleJob: "job.schedule", wire.UpdateScheduledJob: "job.update", wire.CancelScheduledJob: "job.cancel",
}

// recordScheduledJobOperation is a Node scheduler operation (Send Later, a snooze or Remind Me on the Node), by its
// idempotency key; its job ID is the variant's.
func recordScheduledJobOperation(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	body, err := base64.StdEncoding.DecodeString(request.SubmitScheduledJobOperation.Body)
	if err != nil {
		return nil
	}
	operation, err := wire.DecodeAppScheduledJobOperation(body)
	if err != nil {
		return nil
	}
	var variant struct {
		JobID string `json:"jobID"`
	}
	_ = json.Unmarshal(operation.Variant, &variant)
	if variant.JobID == "" {
		return nil
	}
	accountID, _ := db.AccountOfLogicalMailbox(ctx, operation.Mailbox)
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok || response.Result == nil || response.Result.ScheduledJobOperationResult == nil {
			return nil
		}
		status := response.Result.ScheduledJobOperationResult.Status
		result := activity.ResultApplied
		switch {
		case status == 409:
			result = activity.ResultConflicted
		case status >= 400:
			result = activity.ResultRejected
		}
		return []activityItem{{action: scheduledJobOperationNames[operation.Operation], targetKind: "scheduled_job", targetID: variant.JobID,
			accountID: accountID, logical: operation.Mailbox, result: result, operationID: operation.IdempotencyKey}}
	}
}

// ruleActionNames is a rule's action as the action contract names its effect (suppressing a notification changes no
// mail).
var ruleActionNames = map[api.MailRuleAction]string{"markAsRead": "mail.mark_read", "moveToJunk": "mail.spam", "skipInbox": "mail.archive"}

func recordRuleActions(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	r := request.RecordRuleActions
	owner := activityMessageOwners(ctx, db, r.MessageID)[r.MessageID]
	if owner.AccountID == "" {
		owner.AccountID = r.AccountID
	}
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok || response.Result == nil || response.Result.RuleActionsRecorded == nil {
			return nil
		}
		var items []activityItem
		for _, recorded := range response.Result.RuleActionsRecorded.Records {
			action, known := ruleActionNames[recorded.Action]
			if !known {
				continue
			}
			operationID := ""
			if len(recorded.JobIDs) > 0 {
				operationID = recorded.JobIDs[0]
			}
			items = append(items, messageItem(action, r.MessageID, owner, activity.ResultApplied, operationID))
		}
		return items
	}
}

// activityEntries is a page of the log on the wire: each row as activity.v1 (protocol/activity, the Node's shape),
// the device as its principal.
func activityEntries(rows []sqlite.ActivityRow, device string) ([]api.ActivityRecord, error) {
	out := make([]api.ActivityRecord, 0, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	principal, err := identity.ParseDeviceID(device)
	if err != nil {
		return nil, fmt.Errorf("activity: the log's device ID: %w", err)
	}
	for _, row := range rows {
		entry := activity.Entry{Seq: uint64(row.Seq), At: row.At, Action: row.Action, Result: activity.Result(row.Result),
			OperationID: row.OperationID, Target: activity.Target{Kind: row.TargetKind, ID: row.TargetID},
			Actor: activity.Actor{Principal: activity.PrincipalDevice, PrincipalID: principal, Origin: activity.Origin(row.Origin),
				RunID: row.RunID, Surface: row.Surface}}
		if row.LogicalMailboxID != "" {
			if entry.Target.LogicalMailboxID, err = identity.ParseLogicalMailboxID(row.LogicalMailboxID); err != nil {
				return nil, fmt.Errorf("activity: entry %d: %w", row.Seq, err)
			}
		}
		raw, err := activity.Encode(entry)
		if err != nil {
			return nil, fmt.Errorf("activity: entry %d: %w", row.Seq, err)
		}
		record := api.ActivityRecord{AccountID: row.AccountID}
		if err := json.Unmarshal(raw, &record.Entry); err != nil {
			return nil, fmt.Errorf("activity: entry %d: %w", row.Seq, err)
		}
		if row.ThreadID != "" {
			record.ThreadID = &row.ThreadID
		}
		if row.UndoOf != "" {
			record.UndoOf = &row.UndoOf
		}
		out = append(out, record)
	}
	return out, nil
}

func init() {
	registerRead(readSpec{
		Kind:        api.ActivityLogKind,
		Uncancelled: func(api.Request) bool { return true },
		Has:         func(r api.Request) bool { return r.ActivityLog != nil },
		Validate: func(r api.Request) error {
			if b := r.ActivityLog.Before; b != nil {
				if _, err := strconv.ParseInt(*b, 10, 64); err != nil {
					return errors.New("before is a seq the log gave")
				}
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			q := sqlite.ActivityQuery{AccountID: deref(r.ActivityLog.AccountID), ThreadID: deref(r.ActivityLog.ThreadID), Limit: 50}
			if r.ActivityLog.Limit != nil {
				q.Limit = int(*r.ActivityLog.Limit)
			}
			if b := r.ActivityLog.Before; b != nil {
				q.Before, _ = strconv.ParseInt(*b, 10, 64)
			}
			rows, more, err := db.ActivityPage(ctx, q)
			if err != nil {
				return api.Result{}, err
			}
			device, err := db.ActivityDeviceID(ctx)
			if err != nil {
				return api.Result{}, err
			}
			entries, err := activityEntries(rows, device)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{ActivityLogResult: &api.ActivityLogResult{Entries: entries, More: more}}, nil
		},
	})
}

func init() {
	registerBounds("activityLog", func(r api.Request, b *bounds) {
		if a := r.ActivityLog; a != nil {
			b.optionalText("accountID", a.AccountID, api.ActivityLogAccountIDMinLength, api.ActivityLogAccountIDMaxLength)
			b.optionalText("threadID", a.ThreadID, api.ActivityLogThreadIDMinLength, api.ActivityLogThreadIDMaxLength)
			b.optionalText("before", a.Before, api.ActivityLogBeforeMinLength, api.ActivityLogBeforeMaxLength)
			b.optionalNumber("limit", a.Limit, api.ActivityLogLimitMinimum, api.ActivityLogLimitMaximum)
		}
	})
}

// recordApplyRuleToExisting logs, for a new run, each action its device items recorded (as RecordRuleActions did for
// each item when Swift ran them): the rule's, on the message's account. A run answered again (existing) or refused
// logs nothing; items a crash left are run at the next open without entries.
func recordApplyRuleToExisting(ctx context.Context, db *sqlite.DB, _ api.Request) activityFinish {
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok || response.Result == nil || response.Result.MailRuleRunResult == nil {
			return nil
		}
		result := response.Result.MailRuleRunResult
		if result.Run == nil || result.Existing {
			return nil
		}
		items, _, err := db.RuleRunItems(ctx, result.Run.RunID, []string{"enqueued", "completed"})
		if err != nil {
			return nil
		}
		ids := make([]string, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.MessageID)
		}
		owners := activityMessageOwners(ctx, db, ids...)
		var out []activityItem
		for _, item := range items {
			owner := owners[item.MessageID]
			if owner.AccountID == "" {
				owner.AccountID = item.AccountID
			}
			for i, action := range item.Actions {
				name, known := ruleActionNames[api.MailRuleAction(action)]
				if !known {
					continue
				}
				operationID := ""
				if i < len(item.JobIDs) {
					operationID = item.JobIDs[i]
				}
				out = append(out, messageItem(name, item.MessageID, owner, activity.ResultApplied, operationID))
			}
		}
		return out
	}
}
