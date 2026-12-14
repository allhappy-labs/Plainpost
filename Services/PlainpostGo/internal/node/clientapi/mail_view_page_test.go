package clientapi

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// viewPageStoreFake serves its messages, newest first, as any view's, and records what the service asked the store.
type viewPageStoreFake struct {
	*clientProjectionStoreFake
	scope    []projectionScope
	messages []projectionMessage
	requests []postgres.ClientProjectionViewPageRequest
	err      error
}

func (store *viewPageStoreFake) ViewPage(_ context.Context, _ identity.AccountID, request postgres.ClientProjectionViewPageRequest) (projectionSnapshotPage, error) {
	store.requests = append(store.requests, request)
	if store.err != nil {
		return projectionSnapshotPage{}, store.err
	}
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

func TestViewPagePassesItsFilterAndBindsItsCursorToIt(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := clientMailbox(t, 0x33)
	at := func(hour int) time.Time { return time.Date(2026, 9, 14, hour, 0, 0, 0, time.UTC) }
	store := &viewPageStoreFake{clientProjectionStoreFake: &clientProjectionStoreFake{},
		scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "Archive", ProviderEpoch: 3, LogicalCreatedAt: 11}, {LogicalMailbox: logical, ProviderMailboxID: "INBOX", ProviderEpoch: 5, LogicalCreatedAt: 11}}}
	for index, id := range []string{"m1", "m2", "m3", "m4"} {
		store.messages = append(store.messages, clientProjectionMessage(id, at(11-index), logical))
	}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(43)}, &clientAttachmentIssuer{})
	ctx := context.Background()
	thread := ViewFilter{Kind: ViewFilterThread, Roots: []string{"a@x.test", "b@x.test"}}
	first, err := service.ViewPage(ctx, principal, ViewPageRequest{Before: &MailboxPageBoundary{MessageID: "m1", ReceivedAt: "2026-09-14T11:00:00Z"}, Filter: thread, Limit: 2, LogicalMailboxID: logical})
	if err != nil || liveMessageIDs(first.Messages) != "m2,m3" || first.NextCursor == "" || first.Revision != "9" {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	if got := store.requests[0]; got.Before == nil || got.Before.MessageID != "m1" || got.After != nil || got.Limit != 3 || got.LogicalMailbox != logical ||
		got.Filter.Kind != postgres.ClientProjectionViewThread || !slices.Equal(got.Filter.Roots, thread.Roots) || got.Filter.MailboxPath != "" {
		t.Fatalf("first store request = %+v", got)
	}
	next, err := service.ViewPage(ctx, principal, ViewPageRequest{After: first.NextCursor, Filter: thread, Limit: 2, LogicalMailboxID: logical})
	if err != nil || liveMessageIDs(next.Messages) != "m4" || next.NextCursor != "" {
		t.Fatalf("continuation = %+v, %v", next, err)
	}
	if got := store.requests[1]; got.Before != nil || got.After == nil || got.After.MessageID != "m3" {
		t.Fatalf("continuation store request = %+v", got)
	}

	stale := func(name string, request ViewPageRequest) {
		t.Helper()
		if _, err := service.ViewPage(ctx, principal, request); ProblemCategory(err) != ProblemStaleCursor {
			t.Fatalf("%s = %v; want stale cursor", name, err)
		}
	}
	again := func(filter ViewFilter) ViewPageRequest {
		return ViewPageRequest{After: first.NextCursor, Filter: filter, Limit: 2, LogicalMailboxID: logical}
	}
	stale("other roots", again(ViewFilter{Kind: ViewFilterThread, Roots: []string{"a@x.test"}}))
	stale("flagged", again(ViewFilter{Kind: ViewFilterFlagged}))
	stale("unseen", again(ViewFilter{Kind: ViewFilterUnseen, MailboxPath: "INBOX"}))
	stale("another provider account", ViewPageRequest{After: first.NextCursor, Filter: thread, Limit: 2, LogicalMailboxID: clientMailbox(t, 0x34)})
	stale("another limit", ViewPageRequest{After: first.NextCursor, Filter: thread, Limit: 3, LogicalMailboxID: logical})
	if _, err := service.AccountSnapshot(ctx, principal, AccountSnapshotRequest{After: first.NextCursor, Limit: 2, LogicalMailboxID: logical}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("a view cursor on the account snapshot = %v; want stale cursor", err)
	}
	store.scope[1].ProviderEpoch = 6
	stale("a folder's new epoch", again(thread))
	store.scope[1].ProviderEpoch = 5
	store.scope = append(store.scope, projectionScope{LogicalMailbox: logical, ProviderMailboxID: "Later", ProviderEpoch: 1, LogicalCreatedAt: 11})
	stale("a folder added", again(thread))
	store.scope = store.scope[:1]
	stale("a folder removed", again(thread))
}

func TestViewPageRefusesWhatItCannotServe(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := clientMailbox(t, 0x33)
	ctx := context.Background()
	plain := newService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(43)}, &clientAttachmentIssuer{})
	if _, err := plain.ViewPage(ctx, principal, ViewPageRequest{Filter: ViewFilter{Kind: ViewFilterFlagged}, Limit: 2, LogicalMailboxID: logical}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("without view pages = %v; want unavailable", err)
	}
	store := &viewPageStoreFake{clientProjectionStoreFake: &clientProjectionStoreFake{}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(43)}, &clientAttachmentIssuer{})
	for name, request := range map[string]ViewPageRequest{
		"no limit":           {Filter: ViewFilter{Kind: ViewFilterFlagged}, LogicalMailboxID: logical},
		"no filter":          {Limit: 2, LogicalMailboxID: logical},
		"unseen without one": {Filter: ViewFilter{Kind: ViewFilterUnseen}, Limit: 2, LogicalMailboxID: logical},
		"roots unsorted":     {Filter: ViewFilter{Kind: ViewFilterThread, Roots: []string{"b@x", "a@x"}}, Limit: 2, LogicalMailboxID: logical},
		"a root bracketed":   {Filter: ViewFilter{Kind: ViewFilterThread, Roots: []string{"<a@x>"}}, Limit: 2, LogicalMailboxID: logical},
		"after and before":   {After: "cursor", Before: &MailboxPageBoundary{MessageID: "m1", ReceivedAt: "2026-09-14T11:00:00Z"}, Filter: ViewFilter{Kind: ViewFilterFlagged}, Limit: 2, LogicalMailboxID: logical},
	} {
		if _, err := service.ViewPage(ctx, principal, request); ProblemCategory(err) != ProblemInvalidRequest {
			t.Fatalf("%s = %v; want invalid request", name, err)
		}
	}
	if len(store.requests) != 0 {
		t.Fatalf("refused requests reached the store: %+v", store.requests)
	}
	store.err = mail.ErrNotFound
	if _, err := service.ViewPage(ctx, principal, ViewPageRequest{Filter: ViewFilter{Kind: ViewFilterFlagged}, Limit: 2, LogicalMailboxID: logical}); ProblemCategory(err) != ProblemUnauthorized {
		t.Fatalf("foreign logical mailbox = %v; want unauthorized", err)
	}
	store.err = postgres.ErrProjectionUnavailable
	if _, err := service.ViewPage(ctx, principal, ViewPageRequest{Filter: ViewFilter{Kind: ViewFilterUnseen, MailboxPath: "Importing"}, Limit: 2, LogicalMailboxID: logical}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("importing = %v; want unavailable", err)
	}
}
