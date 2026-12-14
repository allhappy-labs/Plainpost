package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The router requests' schema bounds (P6-r1; the undo requests, client-runtime A4). Which folder an intent takes is
// the router's check (invalidIntent).

func init() {
	registerBounds("performMailIntent", func(r api.Request, b *bounds) {
		p := r.PerformMailIntent
		if p == nil {
			return
		}
		b.text("messageID", p.MessageID, api.PerformMailIntentMessageIDMinLength, api.PerformMailIntentMessageIDMaxLength)
		b.optionalText("folder", p.Folder, api.PerformMailIntentFolderMinLength, api.PerformMailIntentFolderMaxLength)
		b.optionalText("operationID", p.OperationID, api.PerformMailIntentOperationIDMinLength, api.PerformMailIntentOperationIDMaxLength)
	})
	registerBounds("saveNodeDraft", func(r api.Request, b *bounds) {
		s := r.SaveNodeDraft
		if s == nil {
			return
		}
		b.text("draftID", s.DraftID, api.SaveNodeDraftDraftIDMinLength, api.SaveNodeDraftDraftIDMaxLength)
		b.optionalText("operationID", s.OperationID, api.SaveNodeDraftOperationIDMinLength, api.SaveNodeDraftOperationIDMaxLength)
		if l := s.SendLater; l != nil {
			b.optionalText("sendLater.baseRevision", l.BaseRevision, api.NodeDraftSendLaterBaseRevisionMinLength,
				api.NodeDraftSendLaterBaseRevisionMaxLength)
		}
	})
	registerBounds("cancelMailIntent", func(r api.Request, b *bounds) {
		if c := r.CancelMailIntent; c != nil {
			b.text("operationID", c.OperationID, api.CancelMailIntentOperationIDMinLength, api.CancelMailIntentOperationIDMaxLength)
		}
	})
	registerBounds("undoStack", func(r api.Request, b *bounds) {
		if u := r.UndoStack; u != nil {
			b.optionalText("scope", u.Scope, 0, api.UndoStackScopeMaxLength)
		}
	})
}
