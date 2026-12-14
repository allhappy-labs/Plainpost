package ffi

import (
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// bounds collects a request's members outside their schema bounds (spec A2: out of range is invalid_request).
// Lengths are in code points, as JSON Schema counts them.
type bounds struct{ problems []error }

// unboundedNumber is the upper bound of a member the schema only bounds below.
const unboundedNumber = int64(1<<63 - 1)

func (b *bounds) text(name, value string, minimum, maximum int) {
	if n := utf8.RuneCountInString(value); n < minimum || n > maximum {
		b.problems = append(b.problems, fmt.Errorf("%s is %d characters, outside %d…%d", name, n, minimum, maximum))
	}
}

func (b *bounds) optionalText(name string, value *string, minimum, maximum int) {
	if value != nil {
		b.text(name, *value, minimum, maximum)
	}
}

func (b *bounds) atMost(name, value string, maximum int) { b.text(name, value, 0, maximum) }

func (b *bounds) number(name string, value, minimum, maximum int64) {
	if value < minimum || value > maximum {
		b.problems = append(b.problems, fmt.Errorf("%s %d is outside %d…%d", name, value, minimum, maximum))
	}
}

func (b *bounds) optionalNumber(name string, value *int64, minimum, maximum int64) {
	if value != nil {
		b.number(name, *value, minimum, maximum)
	}
}

func (b *bounds) items(name string, n, minimum, maximum int) {
	if n < minimum || n > maximum {
		b.problems = append(b.problems, fmt.Errorf("%s has %d items, outside %d…%d", name, n, minimum, maximum))
	}
}

// boundsCheck is one request kind's bounds (P5-r0a): each domain's bounds_<domain>.go registers its kinds from init,
// so no two batches edit the switch below.
type boundsCheck struct {
	// kind is the request's $defs name in core-api.schema.json (lowerCamel: "mailboxPage"); TestStoreRequestBounds
	// walks every registered kind's schema.
	kind string
	// check adds the request's out-of-range members to b; it does nothing for a request of another kind.
	check func(request api.Request, b *bounds)
}

// boundsChecks are the registered kinds, written only by init.
var boundsChecks []boundsCheck

// registerBounds adds a request kind's bounds. It panics on a kind registered twice.
func registerBounds(kind string, check func(request api.Request, b *bounds)) {
	if kind == "" || check == nil {
		panic("registerBounds: a kind needs a name and a check")
	}
	mustRegisterBeforeOpen("registerBounds")
	for _, existing := range boundsChecks {
		if existing.kind == kind {
			panic("registerBounds: " + kind + " is registered twice")
		}
	}
	boundsChecks = append(boundsChecks, boundsCheck{kind: kind, check: check})
}

// validateStoreRequest enforces the schema bounds (maxLength, minLength, maximum, minimum, maxItems, minItems) of
// the phase 4 store and mail requests the generated decoder doesn't check (spec A2: out of range is
// invalid_request): P4-c sync, P4-d2 mail actions, drafts, the outbox and AI writes, P4-d3 send requests and
// server drafts, and P4-e2's Node store ops; then every registered kind's (registerBounds). Every bounded member is
// covered by bounds_test.go, which walks the schema.
func validateStoreRequest(request api.Request) error {
	b := &bounds{}
	text, optionalText, atMost := b.text, b.optionalText, b.atMost
	number, optionalNumber, items := b.number, b.optionalNumber, b.items
	const unbounded = unboundedNumber
	anchors := func(values []string, maxItems, itemMax int) {
		items("trustAnchorsDER", len(values), 0, maxItems)
		for _, v := range values {
			atMost("trustAnchorsDER[]", v, itemMax)
		}
	}
	expectedSource := func(e *api.ExpectedMailSource) {
		if e == nil {
			return
		}
		text("expectedSource.accountID", e.AccountID, api.ExpectedMailSourceAccountIDMinLength, api.ExpectedMailSourceAccountIDMaxLength)
		number("expectedSource.generation", e.Generation, api.ExpectedMailSourceGenerationMinimum, unbounded)
	}
	draft := func(d api.DraftRecord) {
		text("draft.id", d.ID, api.DraftRecordIDMinLength, api.DraftRecordIDMaxLength)
		text("draft.accountID", d.AccountID, api.DraftRecordAccountIDMinLength, api.DraftRecordAccountIDMaxLength)
		atMost("draft.from", d.From, api.DraftRecordFromMaxLength)
		for _, list := range []struct {
			name           string
			values         []string
			maxItems, item int
		}{
			{"draft.to", d.To, api.DraftRecordToMaxItems, api.DraftRecordToItemMaxLength},
			{"draft.cc", d.Cc, api.DraftRecordCcMaxItems, api.DraftRecordCcItemMaxLength},
			{"draft.bcc", d.Bcc, api.DraftRecordBccMaxItems, api.DraftRecordBccItemMaxLength},
			{"draft.references", d.References, api.DraftRecordReferencesMaxItems, api.DraftRecordReferencesItemMaxLength},
		} {
			items(list.name, len(list.values), 0, list.maxItems)
			for _, v := range list.values {
				atMost(list.name+"[]", v, list.item)
			}
		}
		atMost("draft.createdBy", d.CreatedBy, api.DraftRecordCreatedByMaxLength)
		if d.SourceThreadID != nil {
			atMost("draft.sourceThreadID", *d.SourceThreadID, api.DraftRecordSourceThreadIDMaxLength)
		}
		if d.InReplyTo != nil {
			atMost("draft.inReplyTo", *d.InReplyTo, api.DraftRecordInReplyToMaxLength)
		}
		items("draft.attachments", len(d.Attachments), 0, api.DraftRecordAttachmentsMaxItems)
		for _, a := range d.Attachments {
			text("draft.attachments[].id", a.ID, api.DraftAttachmentIDMinLength, api.DraftAttachmentIDMaxLength)
			text("draft.attachments[].filename", a.Filename, api.DraftAttachmentFilenameMinLength, api.DraftAttachmentFilenameMaxLength)
			text("draft.attachments[].mimeType", a.MimeType, api.DraftAttachmentMimeTypeMinLength, api.DraftAttachmentMimeTypeMaxLength)
			atMost("draft.attachments[].data", a.Data, api.DraftAttachmentDataMaxLength)
		}
		optionalNumber("draft.serverDraftUID", d.ServerDraftUID, api.DraftRecordServerDraftUIDMinimum, unbounded)
		if d.ServerDraftMailboxID != nil {
			atMost("draft.serverDraftMailboxID", *d.ServerDraftMailboxID, api.DraftRecordServerDraftMailboxIDMaxLength)
		}
		items("draft.recipientNames", len(d.RecipientNames), 0, api.DraftRecordRecipientNamesMaxItems)
		for _, pair := range d.RecipientNames {
			atMost("draft.recipientNames[].address", pair.Address, api.DraftRecipientNameAddressMaxLength)
			atMost("draft.recipientNames[].name", pair.Name, api.DraftRecipientNameNameMaxLength)
		}
	}
	switch {
	// P4-c sync.
	case request.SyncNow != nil:
		optionalText("accountID", request.SyncNow.AccountID, api.SyncNowAccountIDMinLength, api.SyncNowAccountIDMaxLength)
	case request.HistoricalSync != nil:
		r := request.HistoricalSync
		text("accountID", r.AccountID, api.HistoricalSyncAccountIDMinLength, api.HistoricalSyncAccountIDMaxLength)
		optionalText("mailbox", r.Mailbox, api.HistoricalSyncMailboxMinLength, api.HistoricalSyncMailboxMaxLength)
	case request.DebugStartIMAPFixture != nil:
		r := request.DebugStartIMAPFixture
		text("username", r.Username, api.DebugStartIMAPFixtureUsernameMinLength, api.DebugStartIMAPFixtureUsernameMaxLength)
		text("password", r.Password, api.DebugStartIMAPFixturePasswordMinLength, api.DebugStartIMAPFixturePasswordMaxLength)
		number("messageCount", r.MessageCount, api.DebugStartIMAPFixtureMessageCountMinimum, api.DebugStartIMAPFixtureMessageCountMaximum)
	case request.DebugTrustCertificate != nil:
		text("certificateDER", request.DebugTrustCertificate.CertificateDER, api.DebugTrustCertificateCertificateDERMinLength, api.DebugTrustCertificateCertificateDERMaxLength)
	// P4-d2 mail actions, drafts, outbox, AI writes.
	case request.MailboxAction != nil:
		r := request.MailboxAction
		text("accountID", r.AccountID, api.MailboxActionAccountIDMinLength, api.MailboxActionAccountIDMaxLength)
		text("messageID", r.MessageID, api.MailboxActionMessageIDMinLength, api.MailboxActionMessageIDMaxLength)
		optionalText("destination", r.Destination, api.MailboxActionDestinationMinLength, api.MailboxActionDestinationMaxLength)
		optionalText("shownIn", r.ShownIn, api.MailboxActionShownInMinLength, api.MailboxActionShownInMaxLength)
		optionalNumber("shownUID", r.ShownUID, api.MailboxActionShownUIDMinimum, api.MailboxActionShownUIDMaximum)
		optionalNumber("expectedSourceGeneration", r.ExpectedSourceGeneration, api.MailboxActionExpectedSourceGenerationMinimum, unbounded)
		// Client-runtime A4: the store-first route's members.
		optionalText("operationID", r.OperationID, api.MailboxActionOperationIDMinLength, api.MailboxActionOperationIDMaxLength)
		optionalNumber("undoWindowMs", r.UndoWindowMs, api.MailboxActionUndoWindowMsMinimum, api.MailboxActionUndoWindowMsMaximum)
		optionalText("undoTitle", r.UndoTitle, api.MailboxActionUndoTitleMinLength, api.MailboxActionUndoTitleMaxLength)
	case request.SetMessageLabel != nil:
		r := request.SetMessageLabel
		text("messageID", r.MessageID, api.SetMessageLabelMessageIDMinLength, api.SetMessageLabelMessageIDMaxLength)
		text("labelID", r.LabelID, api.SetMessageLabelLabelIDMinLength, api.SetMessageLabelLabelIDMaxLength)
		expectedSource(r.ExpectedSource)
	// P4-f1b labels and rules.
	case request.MailLabelWrite != nil:
		items("ops", len(request.MailLabelWrite.Ops), api.MailLabelWriteOpsMinItems, api.MailLabelWriteOpsMaxItems)
		expectedSource(request.MailLabelWrite.ExpectedSource)
		labelIDs := func(values []string, maxItems, itemMin, itemMax int) {
			items("labelIDs", len(values), 0, maxItems)
			for _, v := range values {
				text("labelIDs[]", v, itemMin, itemMax)
			}
		}
		for _, op := range request.MailLabelWrite.Ops {
			switch {
			case op.UpsertMailLabel != nil:
				l := op.UpsertMailLabel.Label
				text("label.id", l.ID, api.MailLabelRowIDMinLength, api.MailLabelRowIDMaxLength)
				text("label.title", l.Title, api.MailLabelRowTitleMinLength, api.MailLabelRowTitleMaxLength)
				text("label.normalizedTitle", l.NormalizedTitle, api.MailLabelRowNormalizedTitleMinLength, api.MailLabelRowNormalizedTitleMaxLength)
				atMost("label.description", l.Description, api.MailLabelRowDescriptionMaxLength)
				optionalText("label.scopeAccountID", l.ScopeAccountID, api.MailLabelRowScopeAccountIDMinLength, api.MailLabelRowScopeAccountIDMaxLength)
			case op.DeleteMailLabel != nil:
				text("labelID", op.DeleteMailLabel.LabelID, api.DeleteMailLabelLabelIDMinLength, api.DeleteMailLabelLabelIDMaxLength)
			case op.MergeMailLabel != nil:
				text("fromLabelID", op.MergeMailLabel.FromLabelID, api.MergeMailLabelFromLabelIDMinLength, api.MergeMailLabelFromLabelIDMaxLength)
				text("intoLabelID", op.MergeMailLabel.IntoLabelID, api.MergeMailLabelIntoLabelIDMinLength, api.MergeMailLabelIntoLabelIDMaxLength)
			case op.DropRuleLabels != nil:
				text("ruleID", op.DropRuleLabels.RuleID, api.DropRuleLabelsRuleIDMinLength, api.DropRuleLabelsRuleIDMaxLength)
				labelIDs(op.DropRuleLabels.LabelIDs, api.DropRuleLabelsLabelIDsMaxItems,
					api.DropRuleLabelsLabelIDsItemMinLength, api.DropRuleLabelsLabelIDsItemMaxLength)
			case op.ReplaceRuleLabels != nil:
				r := op.ReplaceRuleLabels
				text("ruleID", r.RuleID, api.ReplaceRuleLabelsRuleIDMinLength, api.ReplaceRuleLabelsRuleIDMaxLength)
				text("messageID", r.MessageID, api.ReplaceRuleLabelsMessageIDMinLength, api.ReplaceRuleLabelsMessageIDMaxLength)
				labelIDs(r.LabelIDs, api.ReplaceRuleLabelsLabelIDsMaxItems,
					api.ReplaceRuleLabelsLabelIDsItemMinLength, api.ReplaceRuleLabelsLabelIDsItemMaxLength)
			}
		}
	case request.RecordRuleActions != nil:
		r := request.RecordRuleActions
		text("messageID", r.MessageID, api.RecordRuleActionsMessageIDMinLength, api.RecordRuleActionsMessageIDMaxLength)
		text("accountID", r.AccountID, api.RecordRuleActionsAccountIDMinLength, api.RecordRuleActionsAccountIDMaxLength)
		items("actions", len(r.Actions), api.RecordRuleActionsActionsMinItems, api.RecordRuleActionsActionsMaxItems)
		items("sourceRuleIDs", len(r.SourceRuleIDs), 0, api.RecordRuleActionsSourceRuleIDsMaxItems)
		for _, v := range r.SourceRuleIDs {
			atMost("sourceRuleIDs[]", v, api.RecordRuleActionsSourceRuleIDsItemMaxLength)
		}
		optionalNumber("expectedSourceGeneration", r.ExpectedSourceGeneration, api.RecordRuleActionsExpectedSourceGenerationMinimum, unbounded)
	case request.MailRuleRunWrite != nil:
		items("ops", len(request.MailRuleRunWrite.Ops), api.MailRuleRunWriteOpsMinItems, api.MailRuleRunWriteOpsMaxItems)
		jobs := func(values []string, minimum, maximum, itemMax int) {
			items("jobIDs", len(values), minimum, maximum)
			for _, v := range values {
				atMost("jobIDs[]", v, itemMax)
			}
		}
		for _, op := range request.MailRuleRunWrite.Ops {
			switch {
			case op.InsertRuleRunItems != nil:
				r := op.InsertRuleRunItems
				text("runID", r.RunID, api.InsertRuleRunItemsRunIDMinLength, api.InsertRuleRunItemsRunIDMaxLength)
				items("items", len(r.Items), 0, api.InsertRuleRunItemsItemsMaxItems)
				for _, item := range r.Items {
					number("items[].ordinal", item.Ordinal, api.RuleRunItemOrdinalMinimum, unbounded)
					text("items[].messageID", item.MessageID, api.RuleRunItemMessageIDMinLength, api.RuleRunItemMessageIDMaxLength)
					text("items[].accountID", item.AccountID, api.RuleRunItemAccountIDMinLength, api.RuleRunItemAccountIDMaxLength)
					items("items[].actions", len(item.Actions), 0, api.RuleRunItemActionsMaxItems)
				}
			case op.FinishRuleRunItem != nil:
				r := op.FinishRuleRunItem
				text("runID", r.RunID, api.FinishRuleRunItemRunIDMinLength, api.FinishRuleRunItemRunIDMaxLength)
				text("messageID", r.MessageID, api.FinishRuleRunItemMessageIDMinLength, api.FinishRuleRunItemMessageIDMaxLength)
				jobs(r.JobIDs, 0, api.FinishRuleRunItemJobIDsMaxItems, api.FinishRuleRunItemJobIDsItemMaxLength)
				if r.ErrorMessage != nil {
					atMost("errorMessage", *r.ErrorMessage, api.FinishRuleRunItemErrorMessageMaxLength)
				}
			case op.CancelNodeRuleRunItems != nil:
				text("runID", op.CancelNodeRuleRunItems.RunID, api.CancelNodeRuleRunItemsRunIDMinLength, api.CancelNodeRuleRunItemsRunIDMaxLength)
			case op.CancelRuleRunItem != nil:
				r := op.CancelRuleRunItem
				text("runID", r.RunID, api.CancelRuleRunItemRunIDMinLength, api.CancelRuleRunItemRunIDMaxLength)
				text("messageID", r.MessageID, api.CancelRuleRunItemMessageIDMinLength, api.CancelRuleRunItemMessageIDMaxLength)
				items("actions", len(r.Actions), 0, api.CancelRuleRunItemActionsMaxItems)
				jobs(r.JobIDs, api.CancelRuleRunItemJobIDsMinItems, api.CancelRuleRunItemJobIDsMaxItems, api.CancelRuleRunItemJobIDsItemMaxLength)
			}
		}
	case request.SaveDraft != nil:
		draft(request.SaveDraft.Draft)
		optionalText("expectedHash", request.SaveDraft.ExpectedHash, api.SaveDraftExpectedHashMinLength, api.SaveDraftExpectedHashMaxLength)
		optionalNumber("expectedSourceGeneration", request.SaveDraft.ExpectedSourceGeneration, api.SaveDraftExpectedSourceGenerationMinimum, unbounded)
		optionalNumber("baseRevision", request.SaveDraft.BaseRevision, api.SaveDraftBaseRevisionMinimum, unbounded)
		optionalNumber("serverBase", request.SaveDraft.ServerBase, api.SaveDraftServerBaseMinimum, unbounded)
		optionalText("sendLaterJobID", request.SaveDraft.SendLaterJobID, api.SaveDraftSendLaterJobIDMinLength, api.SaveDraftSendLaterJobIDMaxLength)
	case request.DeleteDraft != nil:
		r := request.DeleteDraft
		text("draftID", r.DraftID, api.DeleteDraftDraftIDMinLength, api.DeleteDraftDraftIDMaxLength)
		optionalText("expectedHash", r.ExpectedHash, api.DeleteDraftExpectedHashMinLength, api.DeleteDraftExpectedHashMaxLength)
	case request.RenderDraft != nil:
		draft(request.RenderDraft.Draft)
		optionalText("dateHeader", request.RenderDraft.DateHeader, api.RenderDraftDateHeaderMinLength, api.RenderDraftDateHeaderMaxLength)
	case request.SendDraft != nil:
		r := request.SendDraft
		text("draftID", r.DraftID, api.SendDraftDraftIDMinLength, api.SendDraftDraftIDMaxLength)
		text("expectedHash", r.ExpectedHash, api.SendDraftExpectedHashMinLength, api.SendDraftExpectedHashMaxLength)
		optionalText("accountID", r.AccountID, api.SendDraftAccountIDMinLength, api.SendDraftAccountIDMaxLength)
		optionalText("sentMailbox", r.SentMailbox, api.SendDraftSentMailboxMinLength, api.SendDraftSentMailboxMaxLength)
		anchors(r.TrustAnchorsDER, api.SendDraftTrustAnchorsDERMaxItems, api.SendDraftTrustAnchorsDERItemMaxLength)
		optionalNumber("expectedSourceGeneration", r.ExpectedSourceGeneration, api.SendDraftExpectedSourceGenerationMinimum, unbounded)
	case request.DeliverApprovedSend != nil:
		r := request.DeliverApprovedSend
		text("requestID", r.RequestID, api.DeliverApprovedSendRequestIDMinLength, api.DeliverApprovedSendRequestIDMaxLength)
		text("actorID", r.ActorID, api.DeliverApprovedSendActorIDMinLength, api.DeliverApprovedSendActorIDMaxLength)
		optionalText("operationID", r.OperationID, api.DeliverApprovedSendOperationIDMinLength, api.DeliverApprovedSendOperationIDMaxLength)
		optionalText("idempotencyKey", r.IdempotencyKey, api.DeliverApprovedSendIdempotencyKeyMinLength, api.DeliverApprovedSendIdempotencyKeyMaxLength)
		optionalText("sentMailbox", r.SentMailbox, api.DeliverApprovedSendSentMailboxMinLength, api.DeliverApprovedSendSentMailboxMaxLength)
		anchors(r.TrustAnchorsDER, api.DeliverApprovedSendTrustAnchorsDERMaxItems, api.DeliverApprovedSendTrustAnchorsDERItemMaxLength)
	case request.DenySend != nil:
		r := request.DenySend
		text("requestID", r.RequestID, api.DenySendRequestIDMinLength, api.DenySendRequestIDMaxLength)
		text("actorID", r.ActorID, api.DenySendActorIDMinLength, api.DenySendActorIDMaxLength)
	case request.CancelSendRequest != nil:
		r := request.CancelSendRequest
		text("requestID", r.RequestID, api.CancelSendRequestRequestIDMinLength, api.CancelSendRequestRequestIDMaxLength)
		text("actorID", r.ActorID, api.CancelSendRequestActorIDMinLength, api.CancelSendRequestActorIDMaxLength)
	case request.ClaimRoutedSend != nil:
		r := request.ClaimRoutedSend
		text("requestID", r.RequestID, api.ClaimRoutedSendRequestIDMinLength, api.ClaimRoutedSendRequestIDMaxLength)
		text("actorID", r.ActorID, api.ClaimRoutedSendActorIDMinLength, api.ClaimRoutedSendActorIDMaxLength)
		text("currentDraftHash", r.CurrentDraftHash, api.ClaimRoutedSendCurrentDraftHashMinLength, api.ClaimRoutedSendCurrentDraftHashMaxLength)
		text("deliveryOperationID", r.DeliveryOperationID, api.ClaimRoutedSendDeliveryOperationIDMinLength, api.ClaimRoutedSendDeliveryOperationIDMaxLength)
	case request.SettleRoutedSend != nil:
		r := request.SettleRoutedSend
		text("requestID", r.RequestID, api.SettleRoutedSendRequestIDMinLength, api.SettleRoutedSendRequestIDMaxLength)
		if r.DeliveryOperationID != nil {
			text("deliveryOperationID", *r.DeliveryOperationID, api.SettleRoutedSendDeliveryOperationIDMinLength, api.SettleRoutedSendDeliveryOperationIDMaxLength)
		}
	case request.SetClassification != nil:
		r := request.SetClassification
		text("messageID", r.MessageID, api.SetClassificationMessageIDMinLength, api.SetClassificationMessageIDMaxLength)
		text("category", r.Category, api.SetClassificationCategoryMinLength, api.SetClassificationCategoryMaxLength)
		optionalText("priority", r.Priority, api.SetClassificationPriorityMinLength, api.SetClassificationPriorityMaxLength)
	case request.SetClassifications != nil:
		r := request.SetClassifications
		items("items", len(r.Items), api.SetClassificationsItemsMinItems, api.SetClassificationsItemsMaxItems)
		for _, item := range r.Items {
			text("items[].messageID", item.MessageID, api.ClassificationItemMessageIDMinLength, api.ClassificationItemMessageIDMaxLength)
			text("items[].category", item.Category, api.ClassificationItemCategoryMinLength, api.ClassificationItemCategoryMaxLength)
			optionalText("items[].priority", item.Priority, api.ClassificationItemPriorityMinLength, api.ClassificationItemPriorityMaxLength)
		}
	case request.SetAILabels != nil:
		r := request.SetAILabels
		text("messageID", r.MessageID, api.SetAILabelsMessageIDMinLength, api.SetAILabelsMessageIDMaxLength)
		items("labelIDs", len(r.LabelIDs), 0, api.SetAILabelsLabelIDsMaxItems)
		for _, id := range r.LabelIDs {
			text("labelIDs[]", id, api.SetAILabelsLabelIDsItemMinLength, api.SetAILabelsLabelIDsItemMaxLength)
		}
	case request.MarkAutoDone != nil:
		r := request.MarkAutoDone
		text("messageID", r.MessageID, api.MarkAutoDoneMessageIDMinLength, api.MarkAutoDoneMessageIDMaxLength)
		text("labelID", r.LabelID, api.MarkAutoDoneLabelIDMinLength, api.MarkAutoDoneLabelIDMaxLength)
		text("accountID", r.AccountID, api.MarkAutoDoneAccountIDMinLength, api.MarkAutoDoneAccountIDMaxLength)
	// P4-d3 send requests and server drafts.
	case request.RequestSend != nil:
		r := request.RequestSend
		text("draftID", r.DraftID, api.RequestSendDraftIDMinLength, api.RequestSendDraftIDMaxLength)
		optionalText("expectedHash", r.ExpectedHash, api.RequestSendExpectedHashMinLength, api.RequestSendExpectedHashMaxLength)
		text("actor.id", r.Actor.ID, api.SendActorIDMinLength, api.SendActorIDMaxLength)
		if r.Reason != nil {
			atMost("reason", *r.Reason, api.RequestSendReasonMaxLength)
		}
		optionalText("idempotencyKey", r.IdempotencyKey, api.RequestSendIdempotencyKeyMinLength, api.RequestSendIdempotencyKeyMaxLength)
		optionalText("requiredDraftIDPrefix", r.RequiredDraftIDPrefix, api.RequestSendRequiredDraftIDPrefixMinLength, api.RequestSendRequiredDraftIDPrefixMaxLength)
	case request.SyncDraftToServer != nil:
		r := request.SyncDraftToServer
		text("draftID", r.DraftID, api.SyncDraftToServerDraftIDMinLength, api.SyncDraftToServerDraftIDMaxLength)
		optionalText("mailbox", r.Mailbox, api.SyncDraftToServerMailboxMinLength, api.SyncDraftToServerMailboxMaxLength)
	case request.DownloadAttachments != nil:
		r := request.DownloadAttachments
		text("accountID", r.AccountID, api.DownloadAttachmentsAccountIDMinLength, api.DownloadAttachmentsAccountIDMaxLength)
		text("messageID", r.MessageID, api.DownloadAttachmentsMessageIDMinLength, api.DownloadAttachmentsMessageIDMaxLength)
		if r.PartPaths != nil {
			items("partPaths", len(r.PartPaths), api.DownloadAttachmentsPartPathsMinItems, api.DownloadAttachmentsPartPathsMaxItems)
		}
		for _, path := range r.PartPaths {
			text("partPaths[]", path, api.DownloadAttachmentsPartPathsItemMinLength, api.DownloadAttachmentsPartPathsItemMaxLength)
		}
		if r.InlineWithin != nil {
			number("inlineWithin", *r.InlineWithin, api.DownloadAttachmentsInlineWithinMinimum, api.DownloadAttachmentsInlineWithinMaximum)
		}
	// P4-e2 Node store ops (the op count is checked in dispatchNodeStore too).
	case request.ApplyMirrorBatch != nil:
		items("ops", len(request.ApplyMirrorBatch.Ops), api.ApplyMirrorBatchOpsMinItems, api.ApplyMirrorBatchOpsMaxItems)
		for _, op := range request.ApplyMirrorBatch.Ops {
			b.mirrorOp(op)
		}
	case request.JournalIntent != nil:
		items("ops", len(request.JournalIntent.Ops), api.JournalIntentOpsMinItems, api.JournalIntentOpsMaxItems)
		for _, op := range request.JournalIntent.Ops {
			b.journalOp(op)
		}
	case request.QueuedChange != nil:
		items("ops", len(request.QueuedChange.Ops), api.QueuedChangeOpsMinItems, api.QueuedChangeOpsMaxItems)
	}
	for _, registered := range boundsChecks {
		registered.check(request, b)
	}
	return errors.Join(b.problems...)
}

// mirrorOp checks one ApplyMirrorBatch op's bounds (HostMirrorWrite's ops are its subset; P6-f).
func (b *bounds) mirrorOp(op api.MirrorOp) {
	switch {
	case op.SaveNodeMirrorAccountBootstrap != nil:
		b.number("bootstrap.snapshotGeneration", op.SaveNodeMirrorAccountBootstrap.Bootstrap.SnapshotGeneration,
			api.NodeMirrorAccountBootstrapSnapshotGenerationMinimum, unboundedNumber)
	case op.CompleteMirrorHydration != nil:
		for _, a := range op.CompleteMirrorHydration.Attachments {
			b.number("attachments[].byteCount", a.ByteCount, api.MirrorHydrationAttachmentByteCountMinimum, unboundedNumber)
		}
	case op.RecordDesiredSeen != nil: // P4-f1b
		b.text("messageID", op.RecordDesiredSeen.MessageID, api.RecordDesiredSeenMessageIDMinLength, api.RecordDesiredSeenMessageIDMaxLength)
	}
}

// journalOp checks one JournalIntent op's bounds (AccountStoreWrite's ops are its subset; P6-f).
func (b *bounds) journalOp(op api.JournalOp) {
	switch {
	case op.DeferDirectMailIntent != nil && op.DeferDirectMailIntent.Transient != nil:
		b.number("transient.attempts", op.DeferDirectMailIntent.Transient.Attempts, api.TransientDirectDeferralAttemptsMinimum, unboundedNumber)
	case op.CreateNodeBackedAccount != nil:
		b.number("source.generation", op.CreateNodeBackedAccount.Source.Generation, api.AccountMailSourceGenerationMinimum, unboundedNumber)
	case op.ReplaceMailSource != nil:
		b.number("source.generation", op.ReplaceMailSource.Source.Generation, api.AccountMailSourceGenerationMinimum, unboundedNumber)
		b.number("expectedGeneration", op.ReplaceMailSource.ExpectedGeneration, api.ReplaceMailSourceExpectedGenerationMinimum, unboundedNumber)
	case op.ReleaseNodeBackedAccountToDirect != nil:
		b.number("source.generation", op.ReleaseNodeBackedAccountToDirect.Source.Generation, api.AccountMailSourceGenerationMinimum, unboundedNumber)
	// P4-f1b: the device's account writes.
	case op.CacheAccountSetup != nil:
		r := op.CacheAccountSetup
		b.text("accountID", r.AccountID, api.CacheAccountSetupAccountIDMinLength, api.CacheAccountSetupAccountIDMaxLength)
		b.text("inbox.id", r.Inbox.ID, api.SetupInboxIDMinLength, api.SetupInboxIDMaxLength)
		b.atMost("inbox.name", r.Inbox.Name, api.SetupInboxNameMaxLength)
		b.atMost("inbox.path", r.Inbox.Path, api.SetupInboxPathMaxLength)
		b.optionalText("inbox.specialUse", r.Inbox.SpecialUse, 0, api.SetupInboxSpecialUseMaxLength)
	case op.SaveSyncPreferences != nil:
		r := op.SaveSyncPreferences
		b.text("accountID", r.AccountID, api.SaveSyncPreferencesAccountIDMinLength, api.SaveSyncPreferencesAccountIDMaxLength)
		b.number("recentMessageLimit", r.RecentMessageLimit, api.SaveSyncPreferencesRecentMessageLimitMinimum, api.SaveSyncPreferencesRecentMessageLimitMaximum)
		b.optionalNumber("keepDays", r.KeepDays, api.SaveSyncPreferencesKeepDaysMinimum, api.SaveSyncPreferencesKeepDaysMaximum)
	case op.SaveMailboxSyncPreference != nil:
		r := op.SaveMailboxSyncPreference
		b.text("accountID", r.AccountID, api.SaveMailboxSyncPreferenceAccountIDMinLength, api.SaveMailboxSyncPreferenceAccountIDMaxLength)
		b.atMost("mailboxPath", r.MailboxPath, api.SaveMailboxSyncPreferenceMailboxPathMaxLength)
	case op.AdoptImplicitDirectSources != nil:
		r := op.AdoptImplicitDirectSources
		b.items("accountIDs", len(r.AccountIDs), api.AdoptImplicitDirectSourcesAccountIDsMinItems, api.AdoptImplicitDirectSourcesAccountIDsMaxItems)
		for _, id := range r.AccountIDs {
			b.text("accountIDs[]", id, api.AdoptImplicitDirectSourcesAccountIDsItemMinLength, api.AdoptImplicitDirectSourcesAccountIDsItemMaxLength)
		}
	case op.PurgeAccountMail != nil:
		r := op.PurgeAccountMail
		b.text("accountID", r.AccountID, api.PurgeAccountMailAccountIDMinLength, api.PurgeAccountMailAccountIDMaxLength)
		b.optionalNumber("expectedDirectGeneration", r.ExpectedDirectGeneration, api.PurgeAccountMailExpectedDirectGenerationMinimum, unboundedNumber)
		b.optionalNumber("expectedNodeGeneration", r.ExpectedNodeGeneration, api.PurgeAccountMailExpectedNodeGenerationMinimum, unboundedNumber)
	}
}
