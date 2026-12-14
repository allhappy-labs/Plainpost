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

// MailViewPagesCapability is the /v1/capabilities feature a Node lists when it answers POST /v1/mail/view-page.
const MailViewPagesCapability = "mail_view_pages.v1"

const mailViewPagePath = "/v1/mail/view-page"

// ViewPageService is an optional HTTPService capability: POST /v1/mail/view-page.
type ViewPageService interface {
	ViewPage(context.Context, sessionauth.Principal, ViewPageRequest) (SnapshotPage, error) // existing snapshot-page family
}

// viewPageStore reads one page of a view; postgresProjectionStore implements it.
type viewPageStore interface {
	ViewPage(context.Context, identity.AccountID, postgres.ClientProjectionViewPageRequest) (projectionSnapshotPage, error)
}

func (store postgresProjectionStore) ViewPage(ctx context.Context, account identity.AccountID, request postgres.ClientProjectionViewPageRequest) (projectionSnapshotPage, error) {
	return store.repository.ClientProjectionViewPage(ctx, account, request)
}

// ViewPage pages the messages of one provider account that match a view's filter, newest received first: flagged in
// any served folder, unseen in one folder, or of some threads, each once, without provider-confirmed tombstones,
// exactly as the account snapshot serves them. The logical mailbox must belong to the principal's Plainpost account;
// a foreign or unknown one is unauthorized. An unseen filter naming a folder the account doesn't have is an empty page.
//
// Before and After are the mailbox page's. The cursor is bound to the account, the logical mailbox, the filter (its
// kind, mailbox path and roots, by digest) and the limit, and to the account's scope as the account snapshot binds
// it, with its incarnation: a folder added or removed, a UIDVALIDITY change, or the account removed and added again
// make it stale_cursor. New mail does not.
func (service *Service) ViewPage(ctx context.Context, principal sessionauth.Principal, request ViewPageRequest) (SnapshotPage, error) {
	if err := validatePrincipal(principal); err != nil {
		return SnapshotPage{}, err
	}
	if service == nil || service.store == nil || request.validate() != nil {
		return SnapshotPage{}, serviceProblem(ProblemInvalidRequest)
	}
	store, ok := service.store.(viewPageStore)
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
	filter := postgres.ClientProjectionViewFilter{Kind: postgres.ClientProjectionViewFilterKind(request.Filter.Kind), MailboxPath: request.Filter.MailboxPath, Roots: request.Filter.Roots}
	digest := viewFilterDigest(request.Filter)
	payload := append(append([]byte(principal.AccountID.String()), 0), logical.Bytes()...)
	payload = append(append(payload, 0), digest[:]...)
	// The account's scope, as mailboxPageScopeDigest digests it: every served folder's epoch, the incarnation and the
	// restore generation.
	binding := projectionPageBinding{label: "account-view-page", payload: payload, scopeDigest: mailboxPageScopeDigest}
	page, err := service.projectionPage(ctx, principal, request.After, request.Limit, binding, func(after *projectionSnapshotBoundary, _ uint64) (projectionSnapshotPage, error) {
		storeRequest := postgres.ClientProjectionViewPageRequest{LogicalMailbox: logical, Filter: filter, Limit: int(request.Limit) + 1, After: after}
		if after == nil {
			storeRequest.Before = before
		}
		stored, err := store.ViewPage(ctx, principal.AccountID, storeRequest)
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

// viewFilterDigest names a filter in a cursor: its kind, mailbox path and roots, each length-prefixed.
func viewFilterDigest(filter ViewFilter) [sha256.Size]byte {
	payload := appendLength(nil, []byte(filter.Kind))
	payload = appendLength(payload, []byte(filter.MailboxPath))
	for _, root := range filter.Roots {
		payload = appendLength(payload, []byte(root))
	}
	return sha256.Sum256(payload)
}
