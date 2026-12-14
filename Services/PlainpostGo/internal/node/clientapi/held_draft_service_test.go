package clientapi

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

type fakeHeldDraftStore struct {
	draft  mail.Draft
	holder bool
}

func (f fakeHeldDraftStore) ReadDraft(_ context.Context, _ identity.AccountID, id mail.DraftID) (mail.Draft, error) {
	if id != f.draft.ID {
		return mail.Draft{}, mail.ErrNotFound
	}
	return f.draft, nil
}

func (f fakeHeldDraftStore) ScheduledSendHolder(context.Context, identity.AccountID, mail.DraftID) (string, bool, error) {
	return "job-1", f.holder, nil
}

func TestReadHeldDraftServesOnlyAHeldSavedDraftOfThatMailbox(t *testing.T) {
	logical, _ := DecodeLogicalMailboxIDV1("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
	other, _ := DecodeLogicalMailboxIDV1("AQECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
	draft := mail.Draft{ID: "drf_a", Revision: 6, LogicalMailbox: logical, SyncState: mail.DraftAppended, MarkdownBody: "**Hi**",
		RFC5322: []byte("Message-ID: <drf_a@plainpost.local>\r\n\r\nHi"), BCC: []mail.Address{{Mailbox: "hidden@example.test"}}}
	reader := heldDraftReader{store: fakeHeldDraftStore{draft: draft, holder: true}}
	account := identity.AccountID{}
	held, err := reader.readHeldDraft(context.Background(), account, HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: "drf_a"})
	if err != nil || held.Revision != "6" || string(held.RFC5322) != string(draft.RFC5322) || len(held.BCC) != 1 || held.BCC[0] != "hidden@example.test" || string(held.BodyMarkdown) != "**Hi**" {
		t.Fatalf("held = %#v, %v", held, err)
	}
	olderClient := draft
	olderClient.MarkdownBody = ""
	if held, err := (heldDraftReader{store: fakeHeldDraftStore{draft: olderClient, holder: true}}).readHeldDraft(context.Background(), account, HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: "drf_a"}); err != nil || held.BodyMarkdown != nil {
		t.Fatalf("a draft an older client saved has no Markdown source: %#v, %v", held, err)
	}
	filing := draft
	filing.SyncState, filing.Revision = mail.DraftAppendPending, 7
	if held, err := (heldDraftReader{store: fakeHeldDraftStore{draft: filing, holder: true}}).readHeldDraft(context.Background(), account, HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: "drf_a"}); err != nil || held.Revision != "7" {
		t.Fatalf("an edit not yet filed in Drafts must still open: %#v, %v", held, err)
	}
	for name, test := range map[string]struct {
		reader  heldDraftReader
		request HeldDraftReadRequest
	}{
		"not held":        {heldDraftReader{store: fakeHeldDraftStore{draft: draft, holder: false}}, HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: "drf_a"}},
		"other mailbox":   {reader, HeldDraftReadRequest{LogicalMailboxID: other, DraftID: "drf_a"}},
		"unknown draft":   {reader, HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: "drf_x"}},
		"already sending": {heldDraftReader{store: fakeHeldDraftStore{draft: func() mail.Draft { d := draft; d.SyncState = mail.DraftSendPending; return d }(), holder: true}}, HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: "drf_a"}},
	} {
		if _, err := test.reader.readHeldDraft(context.Background(), account, test.request); !errors.Is(err, errDraftNotFound) {
			t.Fatalf("%s: err = %v; want not found", name, err)
		}
	}
}

type heldDraftRouteService struct {
	*clientAPIHTTPServiceSpy
	last HeldDraftReadRequest
	err  error
}

func (s *heldDraftRouteService) ReadHeldDraft(_ context.Context, _ sessionauth.Principal, request HeldDraftReadRequest) (HeldDraft, error) {
	s.last = request
	if s.err != nil {
		return HeldDraft{}, s.err
	}
	return HeldDraft{DraftID: "drf_a", Revision: "6", RFC5322: []byte("Message-ID: <drf_a@plainpost.local>\r\n\r\nHi"), BodyMarkdown: []byte("**Hi**")}, nil
}

func TestHeldDraftReadRoute(t *testing.T) {
	service := &heldDraftRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t)}
	body := `{"draftID":"drf_a","kind":"node-sync.held-draft-read-request.v1","logicalMailboxID":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"}`
	response := serveUserRecord(t, service, http.MethodPost, "/v1/held-drafts/read", body)
	want := `{"bodyMarkdown":"KipIaSoq","bodyMarkdownBytes":6,"draftID":"drf_a","kind":"node-sync.held-draft.v1","revision":"6","rfc5322":"TWVzc2FnZS1JRDogPGRyZl9hQHBsYWlucG9zdC5sb2NhbD4NCg0KSGk","rfc5322Bytes":41}`
	if response.Code != http.StatusOK || response.Body.String() != want || service.last.DraftID != "drf_a" {
		t.Fatalf("read = %d %s", response.Code, response.Body.String())
	}
	if get := serveUserRecord(t, service, http.MethodGet, "/v1/held-drafts/read", body); get.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", get.Code)
	}
	if bad := serveUserRecord(t, service, http.MethodPost, "/v1/held-drafts/read", `{"draftID":"drf_a","kind":"node-sync.held-draft-read-request.v1"}`); bad.Code != http.StatusBadRequest {
		t.Fatalf("bad request = %d", bad.Code)
	}
	if unavailable := serveUserRecord(t, newClientAPIHTTPServiceSpy(t), http.MethodPost, "/v1/held-drafts/read", body); unavailable.Code != http.StatusServiceUnavailable {
		t.Fatalf("unsupported service = %d", unavailable.Code)
	}
	service.err = errDraftNotFound
	if missing := serveUserRecord(t, service, http.MethodPost, "/v1/held-drafts/read", body); missing.Code != http.StatusNotFound {
		t.Fatalf("not held = %d", missing.Code)
	}
}

func TestReadHeldDraftRequiresTheCurrentTrustAuthority(t *testing.T) {
	principal := clientAPIHTTPPrincipalForPolicy()
	logical, _ := DecodeLogicalMailboxIDV1("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
	draft := mail.Draft{ID: "drf_a", Revision: 6, LogicalMailbox: logical, SyncState: mail.DraftAppended, RFC5322: []byte("Message-ID: <drf_a@plainpost.local>\r\n\r\nHi")}
	request := HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: "drf_a"}
	reads := heldDraftReader{store: fakeHeldDraftStore{draft: draft, holder: true}}

	current := currentAuthorityLoaderStub{state: accounttrust.Head{Checkpoint: trust.TrustCheckpoint{Epoch: principal.TrustEpoch, Revision: 1}, CommitWire: []byte("verified")}}
	if held, err := (&Service{heldDrafts: reads, currentAuthority: current}).ReadHeldDraft(context.Background(), principal, request); err != nil || held.Revision != "6" {
		t.Fatalf("current authority = %#v, %v", held, err)
	}
	stale := currentAuthorityLoaderStub{state: accounttrust.Head{Checkpoint: trust.TrustCheckpoint{Epoch: principal.TrustEpoch + 1, Revision: 1}, CommitWire: []byte("verified")}}
	if _, err := (&Service{heldDrafts: reads, currentAuthority: stale}).ReadHeldDraft(context.Background(), principal, request); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("a stale trust epoch = %v; want conflict", err)
	}
	if _, err := (&Service{heldDrafts: reads}).ReadHeldDraft(context.Background(), principal, request); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("no authority loader = %v; want unavailable", err)
	}
}
