package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/search"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A regression here would either make the wire scope select a different
// search universe, lose the deep module's signed cursor, or map stale IDs
// without the Task 2 account-scoped projection check.
func TestClientContentSearchMapsScopeRereadsOrderedIDsAndPreservesCursor(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000031")
	logical := clientMailbox(t, 31)
	when := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	store := &clientProjectionStoreFake{messages: map[string]projectionMessage{
		principal.AccountID.String() + "/first":  clientProjectionMessage("first", when, logical),
		principal.AccountID.String() + "/second": clientProjectionMessage("second", when.Add(-time.Second), logical),
	}}
	engine := &clientContentSearch{account: principal.AccountID, page: search.Page{
		Results:          []mail.SearchResult{{MessageID: "first", Rank: 1, ReceivedAt: when}, {MessageID: "second", Rank: 2, ReceivedAt: when.Add(-time.Second)}},
		NextCursor:       "deep-module-authenticated-cursor",
		MaxScopeRevision: 17,
	}}
	service := newContentService(store, &clientProjectionSecretStore{key: cursorKey(31)}, &clientContentCapabilities{}, engine)

	page, err := searchPage(service, context.Background(), principal, SearchRequest{After: "prior-deep-cursor", Limit: 2, LogicalMailboxIDs: []identity.LogicalMailboxID{logical}, Query: "exact needle"})
	if err != nil {
		t.Fatalf("Search() = %v", err)
	}
	if got := messageIDs(page.Messages); len(got) != 2 || got[0] != "first" || got[1] != "second" || page.NextCursor != "deep-module-authenticated-cursor" || page.Revision != "17" {
		t.Fatalf("Search() = %#v, want ordered reread IDs, original cursor, and durable revision", page)
	}
	if len(engine.requests) != 1 {
		t.Fatalf("search requests = %d, want one", len(engine.requests))
	}
	request := engine.requests[0]
	if request.Scope.Kind != search.ScopeSelected || len(request.Scope.Mailboxes) != 1 || request.Scope.Mailboxes[0] != logical || request.Query != "exact needle" || request.Cursor != "prior-deep-cursor" || request.Limit != 2 {
		t.Fatalf("deep search request = %#v, want direct selected-scope mapping", request)
	}
}

// A regression here would widen an explicitly empty wire scope into selected
// mailboxes rather than preserving all-current semantics.
func TestClientContentSearchMapsEmptyWireScopeToAllCurrent(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000032")
	engine := &clientContentSearch{account: principal.AccountID, page: search.Page{Results: []mail.SearchResult{}, MaxScopeRevision: 3}}
	service := newContentService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(32)}, &clientContentCapabilities{}, engine)

	if _, err := searchPage(service, context.Background(), principal, SearchRequest{Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "needle"}); err != nil {
		t.Fatalf("Search() = %v", err)
	}
	if len(engine.requests) != 1 || engine.requests[0].Scope.Kind != search.ScopeAllCurrent || len(engine.requests[0].Scope.Mailboxes) != 0 {
		t.Fatalf("scope = %#v, want all-current empty scope", engine.requests)
	}
}

// A regression here would turn invalid, substituted, or expired authenticated
// search cursors into a projection read or a non-stale public problem.
func TestClientContentSearchFailsClosedForRejectedDeepCursor(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000033")
	for _, rejected := range []error{search.ErrInvalidCursor, search.ErrStaleCursor} {
		t.Run(rejected.Error(), func(t *testing.T) {
			engine := &clientContentSearch{account: principal.AccountID, err: rejected}
			store := &clientProjectionStoreFake{}
			service := newContentService(store, &clientProjectionSecretStore{key: cursorKey(33)}, &clientContentCapabilities{}, engine)
			if _, err := searchPage(service, context.Background(), principal, SearchRequest{After: "substituted-or-expired", Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "needle"}); ProblemCategory(err) != ProblemStaleCursor {
				t.Fatalf("Search() = %v, want stale cursor", err)
			}
			if len(store.messages) != 0 {
				t.Fatal("rejected cursor reached projection reread")
			}
		})
	}
}

// A regression here would serialize an empty/zero durable scope revision even
// though the frozen wire revision is a positive decimal value.
func TestClientContentSearchFailsClosedForMissingDurableScopeRevision(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000034")
	engine := &clientContentSearch{account: principal.AccountID, page: search.Page{Results: []mail.SearchResult{}}}
	service := newContentService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(34)}, &clientContentCapabilities{}, engine)
	if _, err := searchPage(service, context.Background(), principal, SearchRequest{Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "needle"}); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("Search() = %v, want conflict for zero scope revision", err)
	}
}

// A committed deep page cannot safely skip a vanished ID, but a projection
// outage or cancellation is not evidence of a stale cursor. Also reject a
// substituted projection row instead of returning its unrelated message.
func TestClientContentSearchClassifiesProjectionRereadsAndFencesIDs(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000039")
	when := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	for _, fixture := range []struct {
		name string
		err  error
		want NodeSyncProblem
	}{
		{name: "missing", err: mail.ErrNotFound, want: ProblemConflict},
		{name: "unavailable", err: postgres.ErrProjectionUnavailable, want: ProblemUnavailable},
		{name: "cancelled", err: context.Canceled, want: ProblemUnavailable},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			store := &clientProjectionStoreFake{readErr: fixture.err}
			engine := &clientContentSearch{account: principal.AccountID, page: search.Page{Results: []mail.SearchResult{{MessageID: "wanted", Rank: 1, ReceivedAt: when}}, MaxScopeRevision: 1}}
			service := newContentService(store, &clientProjectionSecretStore{key: cursorKey(39)}, &clientContentCapabilities{}, engine)
			if _, err := searchPage(service, context.Background(), principal, SearchRequest{Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "needle"}); ProblemCategory(err) != fixture.want {
				t.Fatalf("Search() = %v, want %s", err, fixture.want)
			}
		})
	}

	logical := clientMailbox(t, 39)
	store := &clientProjectionStoreFake{messages: map[string]projectionMessage{
		principal.AccountID.String() + "/wanted": clientProjectionMessage("substituted", when, logical),
	}}
	engine := &clientContentSearch{account: principal.AccountID, page: search.Page{Results: []mail.SearchResult{{MessageID: "wanted", Rank: 1, ReceivedAt: when}}, MaxScopeRevision: 1}}
	service := newContentService(store, &clientProjectionSecretStore{key: cursorKey(39)}, &clientContentCapabilities{}, engine)
	if _, err := searchPage(service, context.Background(), principal, SearchRequest{Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "needle"}); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("Search(substituted projection row) = %v, want conflict", err)
	}
}

// A next cursor means the deep search truncated exactly at the requested
// boundary. A short or empty page with a cursor would skip an unaccounted
// result on continuation.
func TestClientContentSearchRejectsImpossibleDeepCursorShape(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000040")
	when := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	for _, fixture := range []struct {
		name    string
		limit   uint16
		results []mail.SearchResult
	}{
		{name: "empty", limit: 1},
		{name: "short", limit: 2, results: []mail.SearchResult{{MessageID: "one", Rank: 1, ReceivedAt: when}}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			store := &clientProjectionStoreFake{}
			engine := &clientContentSearch{account: principal.AccountID, page: search.Page{Results: fixture.results, NextCursor: "impossible-deep-cursor", MaxScopeRevision: 1}}
			service := newContentService(store, &clientProjectionSecretStore{key: cursorKey(40)}, &clientContentCapabilities{}, engine)
			if _, err := searchPage(service, context.Background(), principal, SearchRequest{Limit: fixture.limit, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "needle"}); ProblemCategory(err) != ProblemConflict {
				t.Fatalf("Search() = %v, want conflict", err)
			}
		})
	}
}

// A regression here would let body bytes overflow the frozen family limit,
// or would discard a metadata-only page after body omission is exhausted.
func TestClientContentSearchOmitsHTMLThenTextAndRejectsMetadataOnlyOverflow(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000035")
	logical := clientMailbox(t, 35)
	when := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	first := clientProjectionMessage("first", when, logical)
	first.Message.HTMLBody = mail.BodyValue{State: mail.BodyComplete, Value: strings.Repeat("h", 600<<10)}
	first.Message.TextBody = mail.BodyValue{State: mail.BodyComplete, Value: strings.Repeat("t", 1<<20)}
	second := clientProjectionMessage("second", when.Add(-time.Second), logical)
	second.Message.HTMLBody = mail.BodyValue{State: mail.BodyComplete, Value: "html"}
	second.Message.TextBody = mail.BodyValue{State: mail.BodyComplete, Value: "text"}
	store := &clientProjectionStoreFake{messages: map[string]projectionMessage{
		principal.AccountID.String() + "/first": first, principal.AccountID.String() + "/second": second,
	}}
	engine := &clientContentSearch{account: principal.AccountID, page: search.Page{Results: []mail.SearchResult{{MessageID: "first", Rank: 1, ReceivedAt: when}, {MessageID: "second", Rank: 2, ReceivedAt: when.Add(-time.Second)}}, MaxScopeRevision: 1}}
	service := newContentService(store, &clientProjectionSecretStore{key: cursorKey(35)}, &clientContentCapabilities{}, engine)
	page, err := searchPage(service, context.Background(), principal, SearchRequest{Limit: 2, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "needle"})
	if err != nil || len(page.Messages) != 2 || page.Messages[0].HTMLBody.State != BodyOmittedOversized || page.Messages[1].HTMLBody.State != BodyOmittedOversized || page.Messages[0].TextBody.State != BodyOmittedOversized || page.Messages[1].TextBody.State != BodyComplete {
		t.Fatalf("Search() = %#v, %v; want global HTML-before-text omission", page, err)
	}

	metadata := make(map[string]projectionMessage)
	results := make([]mail.SearchResult, 0, 12)
	for index := 0; index < 12; index++ {
		id := "metadata-" + string(rune('a'+index))
		message := clientProjectionMessage(id, when.Add(-time.Duration(index)*time.Second), logical)
		message.Message.TextBody = mail.BodyValue{State: mail.BodyAbsent}
		message.Message.HTMLBody = mail.BodyValue{State: mail.BodyAbsent}
		message.Labels = make([]string, 200)
		for label := range message.Labels {
			message.Labels[label] = strings.Repeat("l", 508) + string(rune('a'+label/26)) + string(rune('a'+label%26)) + "xx"
		}
		metadata[principal.AccountID.String()+"/"+id] = message
		results = append(results, mail.SearchResult{MessageID: mail.MessageID(id), Rank: float64(index + 1), ReceivedAt: message.Message.ReceivedAt})
	}
	service.store = &clientProjectionStoreFake{messages: metadata}
	engine.page = search.Page{Results: results, MaxScopeRevision: 2}
	if _, err := searchPage(service, context.Background(), principal, SearchRequest{Limit: 12, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "needle"}); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("metadata-only Search() = %v, want conflict", err)
	}
}

// A regression here would shed text from an earlier result while a later
// result still carries HTML. The frozen policy is global: all result HTML in
// result order, then all result text in result order.
func TestClientContentSearchShedsBodiesWithGlobalHTMLThenTextPriority(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000038")
	logical := clientMailbox(t, 38)
	when := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	first := clientProjectionMessage("first", when, logical)
	second := clientProjectionMessage("second", when.Add(-time.Second), logical)
	for _, message := range []*projectionMessage{&first, &second} {
		message.Message.HTMLBody = mail.BodyValue{State: mail.BodyComplete, Value: strings.Repeat("h", 700<<10)}
		message.Message.TextBody = mail.BodyValue{State: mail.BodyComplete, Value: strings.Repeat("t", 350<<10)}
	}
	store := &clientProjectionStoreFake{messages: map[string]projectionMessage{
		principal.AccountID.String() + "/first": first, principal.AccountID.String() + "/second": second,
	}}
	engine := &clientContentSearch{account: principal.AccountID, page: search.Page{Results: []mail.SearchResult{{MessageID: "first", Rank: 1, ReceivedAt: when}, {MessageID: "second", Rank: 2, ReceivedAt: when.Add(-time.Second)}}, MaxScopeRevision: 1}}
	service := newContentService(store, &clientProjectionSecretStore{key: cursorKey(38)}, &clientContentCapabilities{}, engine)

	page, err := searchPage(service, context.Background(), principal, SearchRequest{Limit: 2, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "needle"})
	if err != nil || len(page.Messages) != 2 || page.Messages[0].HTMLBody.State != BodyOmittedOversized || page.Messages[1].HTMLBody.State != BodyOmittedOversized || page.Messages[0].TextBody.State != BodyComplete || page.Messages[1].TextBody.State != BodyComplete {
		t.Fatalf("Search() = %#v, %v; want all HTML omitted before any text", page, err)
	}
}

// A regression here would let a missing, malformed, or foreign capability
// reveal a distinct error, storage reference, or attachment metadata.
func TestClientContentOpenAttachmentMakesMissingMalformedAndForeignIndistinguishable(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000036")
	capabilities := &clientContentCapabilities{openErr: attachment.ErrNotFound}
	service := newContentService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(36)}, capabilities, &clientContentSearch{account: principal.AccountID})
	for _, id := range []string{"malformed", "foreign-but-well-formed"} {
		result, err := service.OpenAttachment(context.Background(), principal, AttachmentRequest{AttachmentID: id})
		if err != nil || result != nil {
			t.Fatalf("OpenAttachment(%q) = %#v, %v; want no object", id, result, err)
		}
	}
}

// A regression here would return an unbounded reader or omit the exact safe
// metadata the future HTTP adapter needs to stream the already-authorized part.
func TestClientContentOpenAttachmentReturnsFrozenMetadataAndBoundedReader(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000037")
	digest := sha256.Sum256([]byte("abc"))
	reader := &clientContentReader{Reader: bytes.NewReader([]byte("abc"))}
	capabilities := &clientContentCapabilities{opened: attachment.OpenedCapability{
		Attachment: mail.Attachment{PartID: "1", Filename: "safe.txt", MIME: "text/plain", Size: 3, Hydrated: true, ContentDigest: digest[:], Disposition: mail.DispositionAttachment},
		Reader:     reader,
	}}
	service := newContentService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(37)}, capabilities, &clientContentSearch{account: principal.AccountID})
	opened, err := service.OpenAttachment(context.Background(), principal, AttachmentRequest{AttachmentID: "opaque-capability"})
	if err != nil {
		t.Fatalf("OpenAttachment() = %v", err)
	}
	if opened == nil || opened.Attachment.ID != "opaque-capability" || opened.Attachment.Filename != "safe.txt" || opened.Attachment.MIME != "text/plain" || opened.Attachment.Size != "3" || opened.Reader == nil {
		t.Fatalf("OpenAttachment() = %#v, want safe frozen metadata and reader", opened)
	}
	data, readErr := io.ReadAll(opened.Reader)
	closeErr := opened.Reader.Close()
	if readErr != nil || closeErr != nil || string(data) != "abc" || !reader.closed {
		t.Fatalf("opened reader = %q, read=%v close=%v closed=%t", data, readErr, closeErr, reader.closed)
	}
}

func TestClientContentMapAttachmentNormalizesEmptyDisposition(t *testing.T) {
	wire, err := mapAttachment("opaque-capability", mail.Attachment{PartID: "1", Filename: "safe.txt", MIME: "text/plain", Size: 3})
	if err != nil || wire.Disposition != "none" || wire.validate() != nil {
		t.Fatalf("mapAttachment(empty disposition) = %#v, %v; want valid none disposition", wire, err)
	}
}

func TestClientContentMapMessageClassifiesCapabilityIssueFailures(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000049")
	logical := clientMailbox(t, 49)
	item := clientProjectionMessage("message-49", time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC), logical)
	item.Message.Attachments = []mail.Attachment{{PartID: "1", Filename: "safe.txt", MIME: "text/plain", Size: 3, Disposition: mail.DispositionAttachment}}
	for _, fixture := range []struct {
		name string
		err  error
		want NodeSyncProblem
	}{
		{name: "unavailable", err: attachment.ErrUnavailable, want: ProblemUnavailable},
		{name: "cancelled", err: context.Canceled, want: ProblemUnavailable},
		{name: "not-found", err: attachment.ErrNotFound, want: ProblemConflict},
		{name: "conflict", err: attachment.ErrConflict, want: ProblemConflict},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			service := newContentService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(49)}, &clientContentCapabilities{issueErr: fixture.err}, &clientContentSearch{account: principal.AccountID})
			if _, err := service.mapMessage(context.Background(), principal.AccountID, item); ProblemCategory(err) != fixture.want {
				t.Fatalf("mapMessage() = %v, want %s", err, fixture.want)
			}
		})
	}
}

type clientContentSearch struct {
	account  identity.AccountID
	page     search.Page
	err      error
	requests []search.Request
	// Search v2.
	pageV2         search.PageV2
	providersGiven bool
	gatesV2        []*search.ProviderGate
}

// SearchV2 answers pageV2, or page (bodySearched false) when pageV2 is unset.
func (service *clientContentSearch) SearchV2(_ context.Context, request search.RequestV2, providers search.ProviderSearcher) (search.PageV2, error) {
	service.requests = append(service.requests, request.Request)
	service.gatesV2 = append(service.gatesV2, request.Gate)
	service.providersGiven = providers != nil
	if service.err != nil {
		return search.PageV2{}, service.err
	}
	if service.pageV2.Results == nil && service.pageV2.MaxScopeRevision == 0 {
		return search.PageV2{Page: service.page}, nil
	}
	return service.pageV2, nil
}

func (service *clientContentSearch) AccountID() identity.AccountID { return service.account }

// searchPage is the service's search v2 without bodySearched.
func searchPage(service *Service, ctx context.Context, principal sessionauth.Principal, request SearchRequest) (SearchPage, error) {
	page, _, err := service.SearchV2(ctx, principal, request)
	return page, err
}

type clientContentCapabilities struct {
	issueErr error
	openErr  error
	opened   attachment.OpenedCapability
}

func (capabilities *clientContentCapabilities) Issue(context.Context, identity.AccountID, identity.LogicalMailboxID, mail.MessageID, mail.Attachment) (string, error) {
	if capabilities.issueErr != nil {
		return "", capabilities.issueErr
	}
	return "opaque-issued-capability", nil
}
func (capabilities *clientContentCapabilities) Open(context.Context, identity.AccountID, string) (attachment.OpenedCapability, error) {
	if capabilities.openErr != nil {
		return attachment.OpenedCapability{}, capabilities.openErr
	}
	return capabilities.opened, nil
}

type clientContentReader struct {
	io.Reader
	closed bool
}

func (reader *clientContentReader) Close() error {
	reader.closed = true
	return nil
}

var _ accountSearch = (*clientContentSearch)(nil)
var _ AttachmentCapabilities = (*clientContentCapabilities)(nil)
