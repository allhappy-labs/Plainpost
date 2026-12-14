package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The Node lane requests' schema bounds (P6-t).

func init() {
	registerBounds("nodeProxyRequest", func(r api.Request, b *bounds) {
		if s := r.NodeProxyRequest; s != nil {
			b.text("nodeAccountID", s.NodeAccountID, api.NodeProxyRequestNodeAccountIDMinLength, api.NodeProxyRequestNodeAccountIDMaxLength)
			b.text("path", s.Path, api.NodeProxyRequestPathMinLength, api.NodeProxyRequestPathMaxLength)
			b.atMost("body", s.Body, api.NodeProxyRequestBodyMaxLength)
		}
	})
	registerBounds("nodeAttachmentFetch", func(r api.Request, b *bounds) {
		if s := r.NodeAttachmentFetch; s != nil {
			b.text("nodeAccountID", s.NodeAccountID, api.NodeAttachmentFetchNodeAccountIDMinLength, api.NodeAttachmentFetchNodeAccountIDMaxLength)
			b.text("path", s.Path, api.NodeAttachmentFetchPathMinLength, api.NodeAttachmentFetchPathMaxLength)
			b.text("destination", s.Destination, api.NodeAttachmentFetchDestinationMinLength, api.NodeAttachmentFetchDestinationMaxLength)
		}
	})
	registerBounds("nodeClientInvalidate", func(r api.Request, b *bounds) {
		if s := r.NodeClientInvalidate; s != nil {
			b.optionalText("nodeAccountID", s.NodeAccountID, api.NodeClientInvalidateNodeAccountIDMinLength, api.NodeClientInvalidateNodeAccountIDMaxLength)
		}
	})
}
