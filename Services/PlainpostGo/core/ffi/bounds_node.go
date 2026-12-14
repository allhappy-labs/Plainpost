package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The Node reads' schema bounds (P6-q). Which selector a request names is reads_node.go's Validate.

func init() {
	registerBounds("nodeClientStatus", func(r api.Request, b *bounds) {
		if s := r.NodeClientStatus; s != nil {
			b.optionalText("mirrorPassOf", s.MirrorPassOf, 0, api.NodeClientStatusMirrorPassOfMaxLength)
		}
	})
	registerBounds("nodeMessageLinks", func(r api.Request, b *bounds) {
		l := r.NodeMessageLinks
		if l == nil {
			return
		}
		if k := l.NodeMessages; k != nil {
			b.atMost("nodeMessages.accountID", k.AccountID, api.NodeMessageLinkKeysAccountIDMaxLength)
			stringsBounds(b, "nodeMessages.nodeMessageIDs", k.NodeMessageIDs, api.NodeMessageLinkKeysNodeMessageIDsMaxItems,
				api.NodeMessageLinkKeysNodeMessageIDsItemMaxLength)
		}
		stringsBounds(b, "messageIDs", l.MessageIDs, api.NodeMessageLinksMessageIDsMaxItems, api.NodeMessageLinksMessageIDsItemMaxLength)
		if p := l.Page; p != nil {
			b.atMost("page.accountID", p.AccountID, api.NodeMessageLinkPageAccountIDMaxLength)
			b.atMost("page.after", p.After, api.NodeMessageLinkPageAfterMaxLength)
			b.number("page.limit", p.Limit, api.NodeMessageLinkPageLimitMinimum, api.NodeMessageLinkPageLimitMaximum)
		}
	})
	registerBounds("mailIntents", func(r api.Request, b *bounds) {
		m := r.MailIntents
		if m == nil {
			return
		}
		stringsBounds(b, "operationIDs", m.OperationIDs, api.MailIntentsOperationIDsMaxItems, api.MailIntentsOperationIDsItemMaxLength)
		stringsBounds(b, "waitingForNode", m.WaitingForNode, api.MailIntentsWaitingForNodeMaxItems, api.MailIntentsWaitingForNodeItemMaxLength)
		if w := m.UnreportedSends; w != nil {
			b.atMost("unreportedSends.afterOperationID", w.AfterOperationID, api.MailIntentWatermarkAfterOperationIDMaxLength)
			b.number("unreportedSends.limit", w.Limit, api.MailIntentWatermarkLimitMinimum, api.MailIntentWatermarkLimitMaximum)
		}
		b.optionalText("latestSendsOf", m.LatestSendsOf, 0, api.MailIntentsLatestSendsOfMaxLength)
		if s := m.Sends; s != nil {
			b.items("sends.states", len(s.States), api.MailIntentSendsStatesMinItems, api.MailIntentSendsStatesMaxItems)
		}
	})
	registerBounds("nodeBulkJobs", func(r api.Request, b *bounds) {
		if j := r.NodeBulkJobs; j != nil {
			b.optionalText("stillInMailbox", j.StillInMailbox, 0, api.NodeBulkJobsStillInMailboxMaxLength)
		}
	})
	registerBounds("nodeSendIntents", func(r api.Request, b *bounds) {
		if s := r.NodeSendIntents; s != nil {
			b.atMost("accountID", s.AccountID, api.NodeSendIntentsAccountIDMaxLength)
		}
	})
	registerBounds("sendRequestIDs", func(r api.Request, b *bounds) {
		if s := r.SendRequestIDs; s != nil {
			b.optionalText("deliveryOperationID", s.DeliveryOperationID, 0, api.SendRequestIDsDeliveryOperationIDMaxLength)
			b.optionalText("status", s.Status, 0, api.SendRequestIDsStatusMaxLength)
		}
	})
}
