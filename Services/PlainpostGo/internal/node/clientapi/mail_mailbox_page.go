package clientapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// MailMailboxPagesCapability is the /v1/capabilities feature a Node lists when it answers POST /v1/mail/mailbox-page.
const MailMailboxPagesCapability = "mail_mailbox_pages.v1"

const mailMailboxPagePath = "/v1/mail/mailbox-page"

// MailboxPageService is an optional HTTPService capability: POST /v1/mail/mailbox-page.
type MailboxPageService interface {
	MailboxPage(context.Context, sessionauth.Principal, MailboxPageRequest) (SnapshotPage, error) // existing snapshot-page family
}

// mailboxPageStore reads one provider mailbox's page; postgresProjectionStore implements it.
type mailboxPageStore interface {
	MailboxPage(context.Context, identity.AccountID, postgres.ClientProjectionMailboxPageRequest) (projectionSnapshotPage, error)
}

func (store postgresProjectionStore) MailboxPage(ctx context.Context, account identity.AccountID, request postgres.ClientProjectionMailboxPageRequest) (projectionSnapshotPage, error) {
	return store.repository.ClientProjectionMailboxPage(ctx, account, request)
}

// MailboxPage pages one provider mailbox of one provider account, newest received first: the messages with an active
// membership in it, without provider-confirmed tombstones, exactly as the account snapshot serves them. The logical
// mailbox must belong to the principal's Plainpost account; a foreign or unknown one is unauthorized, as on the
// account snapshot. A mailbox the account doesn't have (or no longer has) is an empty page.
//
// Before starts strictly below a device's edge, at the wire's whole second; After continues a page. The cursor is
// bound to the account, the logical mailbox, the mailbox path and the limit, and to the mailbox's epoch and the
// account's incarnation: a UIDVALIDITY change of that mailbox, its removal, or the account removed and added again
// make it stale_cursor. Commits elsewhere don't: the order does not move under them, and new mail reaches the device
// through its deltas.
func (service *Service) MailboxPage(ctx context.Context, principal sessionauth.Principal, request MailboxPageRequest) (SnapshotPage, error) {
	if err := validatePrincipal(principal); err != nil {
		return SnapshotPage{}, err
	}
	if service == nil || service.store == nil || request.validate() != nil {
		return SnapshotPage{}, serviceProblem(ProblemInvalidRequest)
	}
	store, ok := service.store.(mailboxPageStore)
	if !ok {
		return SnapshotPage{}, serviceProblem(ProblemUnavailable)
	}
	var before *projectionSnapshotBoundary
	if request.Before != nil {
		receivedAt, err := time.Parse(time.RFC3339, request.Before.ReceivedAt)
		if err != nil {
			return SnapshotPage{}, serviceProblem(ProblemInvalidRequest)
		}
		before = &projectionSnapshotBoundary{ReceivedAt: receivedAt.UTC(), MessageID: mail.MessageID(request.Before.MessageID)}
	}
	logical := request.LogicalMailboxID
	payload := append(append([]byte(principal.AccountID.String()), 0), logical.Bytes()...)
	payload = append(append(payload, 0), request.MailboxPath...)
	binding := projectionPageBinding{label: "account-mailbox-page", payload: payload, scopeDigest: mailboxPageScopeDigest}
	page, err := service.projectionPage(ctx, principal, request.After, request.Limit, binding, func(after *projectionSnapshotBoundary, _ uint64) (projectionSnapshotPage, error) {
		storeRequest := postgres.ClientProjectionMailboxPageRequest{LogicalMailbox: logical, MailboxPath: request.MailboxPath, Limit: int(request.Limit) + 1, After: after}
		if after == nil {
			storeRequest.Before = before
		}
		stored, err := store.MailboxPage(ctx, principal.AccountID, storeRequest)
		if errors.Is(err, mail.ErrNotFound) {
			return projectionSnapshotPage{}, errForeignLogicalMailbox
		}
		if err != nil {
			return projectionSnapshotPage{}, mapProjectionError(err)
		}
		return stored, nil
	})
	if errors.Is(err, errForeignLogicalMailbox) {
		return SnapshotPage{}, serviceProblem(ProblemUnauthorized)
	}
	return page, err
}

// mailboxPageScopeDigest binds a mailbox page's cursor to the mailbox's view: its epoch, the account's incarnation
// (removed and added again under the same logical mailbox) and the restore generation. An empty scope (the mailbox
// is gone) digests differently from every view.
func mailboxPageScopeDigest(key [sha256.Size]byte, stored projectionSnapshotPage) [sha256.Size]byte {
	digest := projectionScopeDigest(key, stored.Scope, stored.RestoreGeneration)
	payload := append([]byte(nil), digest[:]...)
	for _, item := range stored.Scope {
		payload = appendInt64(payload, item.LogicalCreatedAt)
	}
	return projectionDigest(key, "mailbox-page-scope", payload)
}
