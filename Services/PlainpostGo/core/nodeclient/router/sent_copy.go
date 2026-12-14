package router

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/mail/compose"
	coreidentity "github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// recordNodeSentCopy is the local Sent copy of a send the Sync Node confirmed (docs/plans/2026-12-03-sent-copy-design.md):
// the approved draft rendered as a send renders it, read by the sync's reader (device.SentCopy) and written by the
// store's sync mapping (RecordSent), so the message shows in Sent at once, as it went out, until the mirror brings
// the Node's copy onto the same row (the canonical ID of `<draftID@plainpost.local>`), which replaces its local key.
// Best effort, like the rest of a confirmed change's presentation: the Node has the message and the mirror brings
// it. A draft that is gone or no longer the approved content writes nothing.
func (r *Router) recordNodeSentCopy(ctx context.Context, record sqlite.MailIntentRecord) {
	if record.Kind != sqlite.MailIntentSend || record.State != sqlite.MailIntentConfirmed || record.Route == nil ||
		*record.Route != sqlite.MailIntentRouteNode || record.DraftID == nil || record.ContentHash == nil {
		return
	}
	draft, found, err := r.cfg.Store.LoadDraft(ctx, *record.DraftID)
	if err != nil || !found || draft.AccountID != record.AccountID || draft.ContentHash() != *record.ContentHash {
		return
	}
	sentAt := r.now()
	message, err := compose.Render(device.ComposeDraft(draft), compose.DateHeader(sentAt))
	if err != nil {
		return
	}
	copy, err := device.SentCopy(draft, message.Bytes(), sentAt)
	if err != nil {
		return
	}
	if _, err := r.cfg.Store.RecordSent(ctx, sqlite.SentRecord{Draft: draft, Copy: copy,
		MessageID: coreidentity.SentMessageID(draft.AccountID, draft.ID), SentMailbox: r.sentMailbox(ctx, draft.AccountID)}, sentAt); err != nil {
		return
	}
	r.changed()
}
