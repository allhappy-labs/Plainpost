package ffi

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/mail/compose"
	"github.com/allhappy-labs/plainpost/services/core/policy/sendrequest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// P4-d2: mail actions, drafts, the outbox and the AI writes (core-api-v1 MailboxAction … MarkAutoDone); P4-d3: the
// send request (RequestSend) and server drafts (SyncDraftToServer). Network requests (MailboxAction, SendDraft,
// DeliverApprovedSend, SyncDraftToServer) are submit only; the rest are local writes, call or
// submit. RenderDraft is pure and any role takes it; every other request needs the writer. Client-runtime A4: a
// MailboxAction naming operationID, undoWindowMs or undoTitle goes store first through the router
// (journalMailboxAction, submit_intents.go).

func init() {
	registerSubmit(submitSpec{Kind: api.MailboxActionKind, Has: func(r api.Request) bool { return r.MailboxAction != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.MailboxActionKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.SetMessageLabelKind, Has: func(r api.Request) bool { return r.SetMessageLabel != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.SetMessageLabelKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.MailLabelWriteKind, Has: func(r api.Request) bool { return r.MailLabelWrite != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.MailLabelWriteKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.RecordRuleActionsKind, Has: func(r api.Request) bool { return r.RecordRuleActions != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.RecordRuleActionsKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.MailRuleRunWriteKind, Has: func(r api.Request) bool { return r.MailRuleRunWrite != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.MailRuleRunWriteKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.SaveDraftKind, Has: func(r api.Request) bool { return r.SaveDraft != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.SaveDraftKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.DeleteDraftKind, Has: func(r api.Request) bool { return r.DeleteDraft != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.DeleteDraftKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.RenderDraftKind, Has: func(r api.Request) bool { return r.RenderDraft != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.RenderDraftKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.SendDraftKind, Has: func(r api.Request) bool { return r.SendDraft != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.SendDraftKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.DeliverApprovedSendKind, Has: func(r api.Request) bool { return r.DeliverApprovedSend != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.DeliverApprovedSendKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.DenySendKind, Has: func(r api.Request) bool { return r.DenySend != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.DenySendKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.CancelSendRequestKind, Has: func(r api.Request) bool { return r.CancelSendRequest != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.CancelSendRequestKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.ClaimRoutedSendKind, Has: func(r api.Request) bool { return r.ClaimRoutedSend != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.ClaimRoutedSendKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.SettleRoutedSendKind, Has: func(r api.Request) bool { return r.SettleRoutedSend != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.SettleRoutedSendKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.SetClassificationKind, Has: func(r api.Request) bool { return r.SetClassification != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.SetClassificationKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.SetClassificationsKind, Has: func(r api.Request) bool { return r.SetClassifications != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.SetClassificationsKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.SetAILabelsKind, Has: func(r api.Request) bool { return r.SetAILabels != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.SetAILabelsKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.MarkAutoDoneKind, Has: func(r api.Request) bool { return r.MarkAutoDone != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.MarkAutoDoneKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.RequestSendKind, Has: func(r api.Request) bool { return r.RequestSend != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.RequestSendKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.SyncDraftToServerKind, Has: func(r api.Request) bool { return r.SyncDraftToServer != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.SyncDraftToServerKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.DownloadAttachmentsKind, Has: func(r api.Request) bool { return r.DownloadAttachments != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.dispatchMail(ctx, request, api.DownloadAttachmentsKind, submitted)
		},
	})
}

// startJournal starts the writer's mail job runner (journal.go) once the store and engine are open.
func (c *core) startJournal() {
	if c.sync.engine == nil {
		return
	}
	if err := c.sync.engine.StartJournal(c.ctx); err != nil {
		c.log(api.LogEventLevelWarning, "mail jobs: "+err.Error(), "")
	}
}

// keepMovedToInbox is a Direct move to the Inbox's guard: moved back on this device, the message is never Auto Done's
// again (decision 5's kept). The move went, so a request cancelled since still writes it (as the router's does).
func keepMovedToInbox(ctx context.Context, db *sqlite.DB, r api.MailboxAction) {
	if r.Action == api.MailboxActionActionMove && strings.EqualFold(deref(r.Destination), "INBOX") {
		_, _ = db.MarkAutoDoneKept(context.WithoutCancel(ctx), []string{r.MessageID})
	}
}

func (c *core) dispatchMail(ctx context.Context, request api.Request, kind string, submitted bool) api.ResponseEnvelope {
	if ctx == nil {
		ctx = c.ctx
	}
	if request.RenderDraft != nil {
		return renderDraft(*request.RenderDraft, time.Now())
	}
	if c.sync.engine == nil || c.sync.store == nil {
		return errorResponse(api.CoreErrorCodeForbidden, kind+" needs a writer core")
	}
	engine, db := c.sync.engine, c.sync.store
	switch kind {
	case "MailboxAction", "SendDraft", "DeliverApprovedSend", "SyncDraftToServer", "DownloadAttachments":
		if !submitted {
			return errorResponse(api.CoreErrorCodeUnsupportedRequest, kind+" waits on the network: submit only")
		}
	}
	switch {
	case request.MailboxAction != nil && storeFirstAction(*request.MailboxAction):
		return c.journalMailboxAction(ctx, engine, db, *request.MailboxAction)
	case request.MailboxAction != nil:
		r := *request.MailboxAction
		result, err := engine.PerformAction(ctx, device.ActionRequest{AccountID: r.AccountID, MessageID: r.MessageID, Action: device.Action(r.Action),
			Destination: deref(r.Destination), ShownIn: deref(r.ShownIn), ShownUID: r.ShownUID, ExpectedSourceGeneration: r.ExpectedSourceGeneration})
		if err != nil {
			return mailErrorResponse(err)
		}
		keepMovedToInbox(ctx, db, r)
		out := api.MailboxActionResult{MessageID: result.MessageID, Seen: result.Seen, Deleted: result.Deleted, AlreadyArchived: result.AlreadyArchived}
		if result.MailboxPath != "" {
			out.MailboxPath = &result.MailboxPath
		}
		if result.DeleteOutcome != "" {
			outcome := api.MailboxActionResultDeleteOutcome(result.DeleteOutcome)
			out.DeleteOutcome = &outcome
		}
		return okResponse(api.Result{MailboxActionResult: &out})
	case request.SetMessageLabel != nil:
		r := *request.SetMessageLabel
		seq, err := db.SetUserLabelFenced(ctx, r.MessageID, r.LabelID, r.Add, expectedSourceFence(r.ExpectedSource))
		if err != nil {
			return mailErrorResponse(err)
		}
		c.mailChanged(ctx, r.MessageID, seq)
		return okResponse(api.Result{Accepted: &api.Accepted{}})
	case request.MailLabelWrite != nil:
		return c.mailLabelWrite(ctx, db, *request.MailLabelWrite)
	case request.RecordRuleActions != nil:
		return c.recordRuleActions(ctx, engine, db, *request.RecordRuleActions)
	case request.MailRuleRunWrite != nil:
		return c.mailRuleRunWrite(ctx, db, *request.MailRuleRunWrite)
	case request.SaveDraft != nil:
		draft, err := draftRecord(request.SaveDraft.Draft)
		if err != nil {
			return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
		}
		r := *request.SaveDraft
		saved, err := db.SaveDraftChecked(ctx, draft, sqlite.DraftSaveCheck{ExpectedHash: r.ExpectedHash, BaseRevision: r.BaseRevision,
			Fence: generationFence(draft.AccountID, r.ExpectedSourceGeneration), ServerBase: r.ServerBase, SendLaterJobID: deref(r.SendLaterJobID)})
		if err != nil {
			return mailErrorResponse(err)
		}
		c.emitMailboxChanged(draft.AccountID, "", saved.Seq)
		return okResponse(api.Result{DraftSaved: &api.DraftSaved{DraftID: draft.ID, ContentHash: saved.Hash, Revision: &saved.Revision}})
	case request.DeleteDraft != nil:
		stored, _, _ := db.LoadDraft(ctx, request.DeleteDraft.DraftID)
		seq, err := db.DeleteDraft(ctx, request.DeleteDraft.DraftID, request.DeleteDraft.ExpectedHash)
		if err != nil {
			return mailErrorResponse(err)
		}
		if stored.AccountID != "" {
			c.emitMailboxChanged(stored.AccountID, "", seq)
		}
		engine.KickJournal() // the draft's server copy, if it had one, is erased by a mail job (P4-d3)
		return okResponse(api.Result{Accepted: &api.Accepted{}})
	case request.SendDraft != nil:
		r := *request.SendDraft
		anchors, response := c.testAnchors(r.TrustAnchorsDER)
		if response != nil {
			return *response
		}
		result, err := engine.SendDraft(ctx, device.SendRequest{DraftID: r.DraftID, ExpectedHash: r.ExpectedHash, AccountID: deref(r.AccountID),
			SentMailbox: deref(r.SentMailbox), TrustAnchorsDER: anchors, ExpectedSourceGeneration: r.ExpectedSourceGeneration})
		if err != nil {
			return mailErrorResponse(err)
		}
		return okResponse(api.Result{DraftSent: &api.DraftSent{MessageID: result.MessageID, RemoteSentCopyAppended: result.RemoteSentCopyAppended, ViaGraph: result.ViaGraph}})
	case request.DeliverApprovedSend != nil:
		r := *request.DeliverApprovedSend
		anchors, response := c.testAnchors(r.TrustAnchorsDER)
		if response != nil {
			return *response
		}
		result, err := engine.DeliverApprovedSend(ctx, device.ApprovedSend{RequestID: r.RequestID, ActorID: r.ActorID, OperationID: deref(r.OperationID),
			IdempotencyKey: deref(r.IdempotencyKey), SentMailbox: deref(r.SentMailbox), TrustAnchorsDER: anchors})
		if err != nil {
			return mailErrorResponse(err)
		}
		return okResponse(api.Result{DraftSent: &api.DraftSent{MessageID: result.MessageID, RemoteSentCopyAppended: result.RemoteSentCopyAppended, ViaGraph: result.ViaGraph}})
	case request.DenySend != nil:
		if err := engine.DenySend(ctx, request.DenySend.RequestID, request.DenySend.ActorID); err != nil {
			return mailErrorResponse(err)
		}
		return okResponse(api.Result{Accepted: &api.Accepted{}})
	case request.CancelSendRequest != nil:
		if err := engine.CancelSendRequest(ctx, request.CancelSendRequest.RequestID); err != nil {
			return mailErrorResponse(err)
		}
		return okResponse(api.Result{Accepted: &api.Accepted{}})
	case request.ClaimRoutedSend != nil:
		r := request.ClaimRoutedSend
		if err := engine.ClaimRoutedSend(ctx, r.RequestID, r.ActorID, r.CurrentDraftHash, r.DeliveryOperationID); err != nil {
			return mailErrorResponse(err)
		}
		return okResponse(api.Result{RoutedSendTransitioned: &api.RoutedSendTransitioned{Changed: true}})
	case request.SettleRoutedSend != nil:
		r := request.SettleRoutedSend
		changed, err := engine.SettleRoutedSend(ctx, r.RequestID, string(r.Status), deref(r.DeliveryOperationID))
		if err != nil {
			return mailErrorResponse(err)
		}
		return okResponse(api.Result{RoutedSendTransitioned: &api.RoutedSendTransitioned{Changed: changed}})
	case request.SetClassification != nil:
		r := *request.SetClassification
		classification := sqlite.Classification{MessageID: r.MessageID, Category: r.Category, Enriched: r.Priority != nil,
			Priority: deref(r.Priority), RequiresAction: r.RequiresAction != nil && *r.RequiresAction, Confidence: r.Confidence}
		applied, seq, err := db.SetClassification(ctx, classification)
		if err != nil {
			return mailErrorResponse(err)
		}
		c.mailChanged(ctx, r.MessageID, seq)
		return okResponse(api.Result{AiWriteResult: &api.AiWriteResult{Applied: applied}})
	case request.SetClassifications != nil:
		items := make([]sqlite.Classification, len(request.SetClassifications.Items))
		for i, r := range request.SetClassifications.Items {
			items[i] = sqlite.Classification{MessageID: r.MessageID, Category: r.Category, Enriched: r.Priority != nil,
				Priority: deref(r.Priority), RequiresAction: r.RequiresAction != nil && *r.RequiresAction, Confidence: r.Confidence}
		}
		applied, seq, err := db.SetClassifications(ctx, items)
		if err != nil {
			return mailErrorResponse(err)
		}
		for _, id := range applied {
			c.mailChanged(ctx, id, seq)
		}
		return okResponse(api.Result{SetClassificationsResult: &api.SetClassificationsResult{AppliedMessageIDs: nonNil(applied)}})
	case request.SetAILabels != nil:
		r := *request.SetAILabels
		kept, seq, err := db.SetAILabels(ctx, r.MessageID, r.LabelIDs)
		if err != nil {
			return mailErrorResponse(err)
		}
		c.mailChanged(ctx, r.MessageID, seq)
		if len(kept) > 0 {
			c.nudgeAutoDone() // a label with Auto Done may have made a candidate
		}
		return okResponse(api.Result{AiWriteResult: &api.AiWriteResult{Applied: true, LabelIDs: kept}})
	case request.RequestSend != nil:
		return requestSend(ctx, engine, *request.RequestSend)
	case request.SyncDraftToServer != nil:
		r := *request.SyncDraftToServer
		result, err := engine.SyncDraftToServer(ctx, device.DraftSync{DraftID: r.DraftID, Mailbox: deref(r.Mailbox)})
		if err != nil {
			return mailErrorResponse(err)
		}
		out := api.DraftServerSynced{DraftID: result.DraftID, Mailbox: result.Mailbox, ContentHash: result.ContentHash, Revision: &result.Revision}
		if result.UID > 0 {
			out.ServerDraftUID = &result.UID
		}
		if result.ConflictCopies > 0 {
			copies := int64(result.ConflictCopies)
			out.ConflictCopies = &copies
		}
		return okResponse(api.Result{DraftServerSynced: &out})
	case request.DownloadAttachments != nil:
		// Issue #60: the parts a Direct account's sync left for later, downloaded now that they are opened.
		r := *request.DownloadAttachments
		if (len(r.PartPaths) > 0) == (r.InlineWithin != nil) {
			return errorResponse(api.CoreErrorCodeInvalidRequest, "DownloadAttachments: exactly one of partPaths and inlineWithin")
		}
		download := device.AttachmentDownload{AccountID: r.AccountID, MessageID: r.MessageID, PartPaths: r.PartPaths}
		if r.InlineWithin != nil {
			download.InlineWithin = *r.InlineWithin
		}
		result, err := engine.DownloadAttachments(ctx, download)
		if err != nil {
			return mailErrorResponse(err)
		}
		// The store logged the change with the bytes: the host reads the message again.
		c.mailChanged(ctx, r.MessageID, result.Seq)
		return okResponse(api.Result{DownloadAttachmentsResult: &api.DownloadAttachmentsResult{
			Outcome: api.DownloadAttachmentsResultOutcome(result.Outcome), Stored: nonNil(result.Stored)}})
	case request.MarkAutoDone != nil:
		r := *request.MarkAutoDone
		fresh, err := db.MarkAutoDone(ctx, r.MessageID, r.LabelID, r.AccountID)
		if err != nil {
			return mailErrorResponse(err)
		}
		if fresh {
			c.requestUserRecordPass() // a Node-backed account's auto_done.v1 goes now
		}
		return okResponse(api.Result{AiWriteResult: &api.AiWriteResult{Applied: fresh}})
	}
	return errorResponse(api.CoreErrorCodeInvalidRequest, "the request names no kind this core handles")
}

// requestSend answers RequestSend (P4-d3).
func requestSend(ctx context.Context, engine *device.Engine, r api.RequestSend) api.ResponseEnvelope {
	result, err := engine.RequestSend(ctx, device.SendRequestCommand{DraftID: r.DraftID, ExpectedHash: r.ExpectedHash,
		Actor:  sendrequest.Actor{ID: r.Actor.ID, Kind: string(r.Actor.Kind), RequestSend: r.Actor.RequestSend},
		Reason: r.Reason, IdempotencyKey: deref(r.IdempotencyKey), RequiredDraftIDPrefix: r.RequiredDraftIDPrefix})
	if err != nil {
		return mailErrorResponse(err)
	}
	stored := result.Request
	out := api.SendRequested{Request: api.SendRequestRecord{ID: stored.ID, DraftID: stored.DraftID, RequestedBy: stored.RequestedBy, Status: stored.Status,
		RequestedDraftHash: stored.RequestedDraftHash, RiskScore: int64(stored.RiskScore), RiskFlags: stored.RiskFlags, Reason: stored.Reason}}
	if out.Request.RiskFlags == nil {
		out.Request.RiskFlags = []string{}
	}
	if result.Receipt != nil {
		out.Receipt = &api.DeliveryReceipt{MutationID: result.Receipt.ID, State: api.DeliveryReceiptState(result.Receipt.State)}
	}
	return okResponse(api.Result{SendRequested: &out})
}

// mailChanged emits MailboxChanged for a message's account after a local write.
func (c *core) mailChanged(ctx context.Context, messageID string, seq int64) {
	if seq <= 0 {
		return
	}
	accountID, _, _, _, err := c.sync.store.MessageOwner(ctx, messageID)
	if err == nil && accountID != "" {
		c.emitMailboxChanged(accountID, "", seq)
	}
}

// draftRecord is a core-api DraftRecord as the store keeps it (Swift's Draft encoding).
func draftRecord(r api.DraftRecord) (sqlite.DraftRecord, error) {
	out := sqlite.DraftRecord{ID: r.ID, AccountID: r.AccountID, From: r.From, To: r.To, Cc: r.Cc, Bcc: r.Bcc, Subject: r.Subject,
		BodyPlain: r.BodyPlain, BodyMarkdown: r.BodyMarkdown, CreatedBy: r.CreatedBy, AIGenerated: r.AiGenerated, SourceThreadID: r.SourceThreadID,
		InReplyTo: r.InReplyTo, References: r.References, ServerDraftUID: r.ServerDraftUID, ServerDraftMailboxID: r.ServerDraftMailboxID,
		ScheduledSendAt: r.ScheduledSendAt, FollowUpAt: r.FollowUpAt, FollowUpAlerts: r.FollowUpAlerts, RepliesToAll: r.RepliesToAll != nil && *r.RepliesToAll}
	for _, a := range r.Attachments {
		data, err := base64.StdEncoding.DecodeString(a.Data)
		if err != nil {
			return sqlite.DraftRecord{}, fmt.Errorf("attachment %s isn't base64", a.ID)
		}
		out.Attachments = append(out.Attachments, sqlite.DraftAttachment{ID: a.ID, Filename: a.Filename, MIMEType: a.MimeType, Data: data})
	}
	if len(r.RecipientNames) > 0 {
		out.RecipientNames = map[string]string{}
		for _, pair := range r.RecipientNames {
			out.RecipientNames[strings.ToLower(pair.Address)] = pair.Name
		}
	}
	return out, nil
}

func renderDraft(r api.RenderDraft, now time.Time) api.ResponseEnvelope {
	draft, err := draftRecord(r.Draft)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	date := compose.DateHeader(now)
	if r.DateHeader != nil {
		date = *r.DateHeader
	}
	message, err := compose.Render(device.ComposeDraft(draft), date)
	if err != nil {
		var invalid *compose.ValidationError
		if errors.As(err, &invalid) {
			return errorResponse(api.CoreErrorCodeMailRefused, invalid.Message)
		}
		return errorResponse(api.CoreErrorCodeInternal, err.Error())
	}
	recipients := message.EnvelopeRecipients
	if recipients == nil {
		recipients = []string{}
	}
	return okResponse(api.Result{RenderedDraft: &api.RenderedDraft{Headers: message.Headers, Body: message.Body, EnvelopeRecipients: recipients}})
}

// mailErrorResponse maps the engine's and store's errors to core-api-v1 codes.
func mailErrorResponse(err error) api.ResponseEnvelope {
	var refusal *sqlite.ActionRefusal
	var intent *sqlite.SendIntentError
	var transition *sqlite.ErrRequestTransition
	var revision *sqlite.DraftRevisionConflict
	switch {
	case errors.As(err, &revision):
		response := errorResponse(api.CoreErrorCodeDraftConflict, draftRevisionConflictMessage(revision))
		response.Error.DraftConflict = apiDraftConflict(revision)
		return response
	case errors.As(err, &refusal):
		return errorResponse(api.CoreErrorCodeMailRefused, refusal.Message)
	case errors.As(err, &intent):
		return errorResponse(api.CoreErrorCodeAlreadySubmitted, intent.State)
	case errors.As(err, &transition):
		return errorResponse(api.CoreErrorCodeMailRefused, transition.Error())
	case errors.Is(err, sendrequest.ErrPermissionDenied), errors.Is(err, sqlite.ErrDraftAccessDenied):
		return errorResponse(api.CoreErrorCodeForbidden, err.Error())
	case errors.Is(err, sqlite.ErrDraftNotFound):
		return errorResponse(api.CoreErrorCodeNotFound, "The draft was not found.")
	case errors.Is(err, sqlite.ErrDraftConflict), errors.Is(err, sqlite.ErrDraftMismatch):
		return errorResponse(api.CoreErrorCodeDraftConflict, "The draft changed. Reload it before sending.")
	case errors.Is(err, device.ErrWrongAccount):
		return errorResponse(api.CoreErrorCodeWrongAccount, err.Error())
	case errors.Is(err, device.ErrSendUncertain):
		return errorResponse(api.CoreErrorCodeSendUncertain, err.Error())
	case errors.Is(err, device.ErrLocalPersistence):
		return errorResponse(api.CoreErrorCodeSentNotRecorded, err.Error())
	case errors.Is(err, sqlite.ErrSourceChanged):
		refusal := api.StoreRefusalGenerationConflict
		response := errorResponse(api.CoreErrorCodeStoreRefused, err.Error())
		response.Error.StoreRefusal = &refusal
		return response
	case errors.Is(err, sqlite.ErrMembershipChanged):
		return errorResponse(api.CoreErrorCodeMailRefused, "This message changed. Sync, then try again.")
	case errors.Is(err, accounts.ErrUnknownAccount):
		return errorResponse(api.CoreErrorCodeUnknownAccount, err.Error())
	}
	return syncErrorResponse(err)
}

// apiDraftConflict is a revision conflict on the wire (core-api draftRevisionConflict); nil for none.
func apiDraftConflict(conflict *sqlite.DraftRevisionConflict) *api.DraftRevisionConflict {
	if conflict == nil {
		return nil
	}
	return &api.DraftRevisionConflict{Location: api.DraftRevisionConflictLocation(conflict.Where), Current: conflict.Current}
}

// draftRevisionConflictMessage is a revision conflict's log text (the apps word the choice themselves).
func draftRevisionConflictMessage(conflict *sqlite.DraftRevisionConflict) string {
	switch {
	case conflict.Where == sqlite.DraftConflictLocal:
		return "The draft changed here since it was opened. Reload it."
	case conflict.Current == 0:
		return "The draft's saved copy is gone: it was sent, discarded or taken over elsewhere."
	}
	return "The draft changed on another device."
}
