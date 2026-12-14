package clientapi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// MailScopedReadService is the optional scoped read capability behind
// GET /v1/mail/messages/<logical>/<message> and
// GET /v1/mail/attachments/<logical>/<capability>. It is separate from
// MailModeService so existing mail-mode services keep compiling; a Node whose
// service lacks it answers those routes unavailable and never falls back to
// the account-wide legacy read.
type MailScopedReadService interface {
	ScopedMessage(context.Context, sessionauth.Principal, identity.LogicalMailboxID, MessageRequest) (*MessageResult, error)
	OpenScopedAttachment(context.Context, sessionauth.Principal, identity.LogicalMailboxID, AttachmentRequest) (*AttachmentOpenResult, error)
}

// scopedAttachmentOpener is the optional scoped open of an
// AttachmentCapabilities instance (attachment.CapabilityService provides it).
// It refuses a capability of another logical mailbox before any hydrate or
// blob open.
type scopedAttachmentOpener interface {
	OpenScoped(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (attachment.OpenedCapability, error)
}

var (
	_ MailScopedReadService  = (*Service)(nil)
	_ scopedAttachmentOpener = (*attachment.CapabilityService)(nil)
)

// ScopedMessage returns the message only when its owner logical mailbox is
// the scope. Another logical mailbox's message, an unknown message and a
// logical mailbox the account does not have are all "no object", exactly like
// an unknown message on the legacy route. The owner check runs before any
// attachment capability is issued.
func (service *Service) ScopedMessage(ctx context.Context, principal sessionauth.Principal, logical identity.LogicalMailboxID, request MessageRequest) (*MessageResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return nil, err
	}
	if logical == (identity.LogicalMailboxID{}) {
		return nil, serviceProblem(ProblemInvalidRequest)
	}
	return service.message(ctx, principal, &logical, request)
}

// OpenScopedAttachment opens a capability only when it was issued for the
// scope. Attachment capabilities without a scoped open fail closed as
// unavailable.
func (service *Service) OpenScopedAttachment(ctx context.Context, principal sessionauth.Principal, logical identity.LogicalMailboxID, request AttachmentRequest) (*AttachmentOpenResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return nil, err
	}
	if service == nil || logical == (identity.LogicalMailboxID{}) || request.validate() != nil {
		return nil, serviceProblem(ProblemInvalidRequest)
	}
	opener, ok := service.attachments.(scopedAttachmentOpener)
	if !ok {
		return nil, serviceProblem(ProblemUnavailable)
	}
	opened, err := opener.OpenScoped(ctx, principal.AccountID, logical, request.AttachmentID)
	return openedAttachmentResult(request, opened, err)
}
