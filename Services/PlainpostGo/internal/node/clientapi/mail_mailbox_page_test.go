package clientapi

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// mailboxPageStoreFake serves one folder's messages, newest first, and records what the service asked the store.
type mailboxPageStoreFake struct {
	*clientProjectionStoreFake
	scope    []projectionScope
	messages []projectionMessage
	requests []postgres.ClientProjectionMailboxPageRequest
}

func (store *mailboxPageStoreFake) MailboxPage(_ context.Context, _ identity.AccountID, request postgres.ClientProjectionMailboxPageRequest) (projectionSnapshotPage, error) {
	store.requests = append(store.requests, request)
	page := projectionSnapshotPage{Head: 9, Scope: store.scope}
	for _, message := range store.messages {
		at, id := message.Message.ReceivedAt, string(message.Message.ID)
		if bound := request.After; bound != nil && !(at.Before(bound.ReceivedAt) || at.Equal(bound.ReceivedAt) && id > string(bound.MessageID)) {
			continue
		}
		if bound := request.Before; bound != nil && !(at.Before(bound.ReceivedAt) || at.Before(bound.ReceivedAt.Add(time.Second)) && id > string(bound.MessageID)) {
			continue
		}
		if len(page.Messages) < request.Limit {
			page.Messages = append(page.Messages, message)
		}
	}
	return page, nil
}

func TestMailboxPagePassesTheEdgeOnlyToTheFirstPageAndBindsItsCursor(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := clientMailbox(t, 0x31)
	at := func(hour int) time.Time { return time.Date(2026, 9, 14, hour, 0, 0, 0, time.UTC) }
	store := &mailboxPageStoreFake{clientProjectionStoreFake: &clientProjectionStoreFake{},
		scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "Archive", ProviderEpoch: 3, LogicalCreatedAt: 11}}}
	for index, id := range []string{"a1", "a2", "a3", "a4"} {
		store.messages = append(store.messages, clientProjectionMessage(id, at(11-index), logical))
	}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(41)}, &clientAttachmentIssuer{})
	ctx := context.Background()
	request := MailboxPageRequest{Before: &MailboxPageBoundary{MessageID: "a1", ReceivedAt: "2026-09-14T11:00:00Z"}, Limit: 2, LogicalMailboxID: logical, MailboxPath: "Archive"}
	first, err := service.MailboxPage(ctx, principal, request)
	if err != nil || liveMessageIDs(first.Messages) != "a2,a3" || first.NextCursor == "" || first.Revision != "9" {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	if got := store.requests[0]; got.Before == nil || got.Before.MessageID != "a1" || !got.Before.ReceivedAt.Equal(at(11)) || got.After != nil || got.Limit != 3 || got.MailboxPath != "Archive" || got.LogicalMailbox != logical {
		t.Fatalf("first store request = %+v", got)
	}
	next, err := service.MailboxPage(ctx, principal, MailboxPageRequest{After: first.NextCursor, Limit: 2, LogicalMailboxID: logical, MailboxPath: "Archive"})
	if err != nil || liveMessageIDs(next.Messages) != "a4" || next.NextCursor != "" {
		t.Fatalf("continuation = %+v, %v", next, err)
	}
	if got := store.requests[1]; got.Before != nil || got.After == nil || got.After.MessageID != "a3" || !got.After.ReceivedAt.Equal(at(9)) {
		t.Fatalf("continuation store request = %+v", got)
	}

	stale := func(name string, request MailboxPageRequest) {
		t.Helper()
		if _, err := service.MailboxPage(ctx, principal, request); ProblemCategory(err) != ProblemStaleCursor {
			t.Fatalf("%s = %v; want stale cursor", name, err)
		}
	}
	stale("another folder", MailboxPageRequest{After: first.NextCursor, Limit: 2, LogicalMailboxID: logical, MailboxPath: "INBOX"})
	stale("another provider account", MailboxPageRequest{After: first.NextCursor, Limit: 2, LogicalMailboxID: clientMailbox(t, 0x32), MailboxPath: "Archive"})
	stale("another limit", MailboxPageRequest{After: first.NextCursor, Limit: 3, LogicalMailboxID: logical, MailboxPath: "Archive"})
	if _, err := service.AccountSnapshot(ctx, principal, AccountSnapshotRequest{After: first.NextCursor, Limit: 2, LogicalMailboxID: logical}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("a mailbox cursor on the account snapshot = %v; want stale cursor", err)
	}
	store.scope[0].ProviderEpoch = 4
	stale("a new epoch", MailboxPageRequest{After: first.NextCursor, Limit: 2, LogicalMailboxID: logical, MailboxPath: "Archive"})
	store.scope[0].ProviderEpoch, store.scope[0].LogicalCreatedAt = 3, 12
	stale("the account added again", MailboxPageRequest{After: first.NextCursor, Limit: 2, LogicalMailboxID: logical, MailboxPath: "Archive"})
	store.scope = nil
	stale("the folder gone", MailboxPageRequest{After: first.NextCursor, Limit: 2, LogicalMailboxID: logical, MailboxPath: "Archive"})
}

func TestMailboxPageRefusesWhatItCannotServe(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := clientMailbox(t, 0x31)
	ctx := context.Background()
	// A projection store without mailbox pages (an older assembly) keeps the route unavailable.
	plain := newService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(41)}, &clientAttachmentIssuer{})
	if _, err := plain.MailboxPage(ctx, principal, MailboxPageRequest{Limit: 2, LogicalMailboxID: logical, MailboxPath: "Archive"}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("without mailbox pages = %v; want unavailable", err)
	}
	store := &mailboxPageStoreFake{clientProjectionStoreFake: &clientProjectionStoreFake{}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(41)}, &clientAttachmentIssuer{})
	for name, request := range map[string]MailboxPageRequest{
		"no limit":         {LogicalMailboxID: logical, MailboxPath: "Archive"},
		"no folder":        {Limit: 2, LogicalMailboxID: logical},
		"after and before": {After: "cursor", Before: &MailboxPageBoundary{MessageID: "a1", ReceivedAt: "2026-09-14T11:00:00Z"}, Limit: 2, LogicalMailboxID: logical, MailboxPath: "Archive"},
		"not a second":     {Before: &MailboxPageBoundary{MessageID: "a1", ReceivedAt: "2026-02-30T11:00:00Z"}, Limit: 2, LogicalMailboxID: logical, MailboxPath: "Archive"},
	} {
		if _, err := service.MailboxPage(ctx, principal, request); ProblemCategory(err) != ProblemInvalidRequest {
			t.Fatalf("%s = %v; want invalid request", name, err)
		}
	}
	if len(store.requests) != 0 {
		t.Fatalf("refused requests reached the store: %+v", store.requests)
	}
	// The store's not-found is a logical mailbox the account doesn't have: unauthorized, as on the account snapshot.
	foreign := &foreignMailboxPageStore{clientProjectionStoreFake: &clientProjectionStoreFake{}}
	if _, err := newService(foreign, &clientProjectionSecretStore{key: cursorKey(41)}, &clientAttachmentIssuer{}).MailboxPage(ctx, principal, MailboxPageRequest{Limit: 2, LogicalMailboxID: logical, MailboxPath: "Archive"}); ProblemCategory(err) != ProblemUnauthorized {
		t.Fatalf("foreign logical mailbox = %v; want unauthorized", err)
	}
}

type foreignMailboxPageStore struct{ *clientProjectionStoreFake }

func (foreignMailboxPageStore) MailboxPage(context.Context, identity.AccountID, postgres.ClientProjectionMailboxPageRequest) (projectionSnapshotPage, error) {
	return projectionSnapshotPage{}, mail.ErrNotFound
}
