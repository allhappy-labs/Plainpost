package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// mailScopedReadHTTPServiceSpy adds the scoped read capability to the mail
// mode spy and records the scope each accepted request carried.
type mailScopedReadHTTPServiceSpy struct {
	*mailModeHTTPServiceSpy
	scopedMessageCalls, scopedAttachmentCalls int
	messageScope, attachmentScope             identity.LogicalMailboxID
}

func (spy *mailScopedReadHTTPServiceSpy) ScopedMessage(ctx context.Context, principal sessionauth.Principal, logical identity.LogicalMailboxID, request MessageRequest) (*MessageResult, error) {
	spy.scopedMessageCalls++
	spy.messageScope = logical
	return spy.clientAPIHTTPServiceSpy.Message(ctx, principal, request)
}

func (spy *mailScopedReadHTTPServiceSpy) OpenScopedAttachment(ctx context.Context, principal sessionauth.Principal, logical identity.LogicalMailboxID, request AttachmentRequest) (*AttachmentOpenResult, error) {
	spy.scopedAttachmentCalls++
	spy.attachmentScope = logical
	return spy.clientAPIHTTPServiceSpy.OpenAttachment(ctx, principal, request)
}

var _ MailScopedReadService = (*mailScopedReadHTTPServiceSpy)(nil)

func mailScopedPath(route string, logical identity.LogicalMailboxID, segment string) string {
	return "/v1/mail/" + route + "/" + base64.RawURLEncoding.EncodeToString(logical.Bytes()) + "/" + segment
}

func mailScopedMessageSegment(id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(id))
}

func serveMailScoped(t *testing.T, service HTTPService, ready func(context.Context) error, method, path string, body []byte, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request := httptest.NewRequest(method, path, reader)
	for name, values := range header {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	response := httptest.NewRecorder()
	mailModeHTTPHandler(t, service, ready).ServeHTTP(response, request)
	return response
}

func TestMailModeScopedReadRoutesEnforceMethodBodyRangeAdmissionAndSegments(t *testing.T) {
	logical := clientMailbox(t, 101)
	encodedLogical := base64.RawURLEncoding.EncodeToString(logical.Bytes())
	messageSegment := mailScopedMessageSegment("<scoped@example.test>")
	capability := clientAPIAttachmentID()
	messagePath := mailScopedPath("messages", logical, messageSegment)
	attachmentPath := mailScopedPath("attachments", logical, capability)

	spy := &mailScopedReadHTTPServiceSpy{mailModeHTTPServiceSpy: newMailModeHTTPServiceSpy(t)}
	response := serveMailScoped(t, spy, clientAPIHTTPReady, http.MethodGet, messagePath, nil, nil)
	if response.Code != http.StatusOK || spy.scopedMessageCalls != 1 || spy.messageScope != logical || spy.message.MessageID != "<scoped@example.test>" {
		t.Fatalf("scoped message = %d calls=%d scope=%x request=%#v body=%s", response.Code, spy.scopedMessageCalls, spy.messageScope.Bytes()[:1], spy.message, response.Body.String())
	}
	assertClientAPIHTTPWire(t, response.Body.Bytes(), EncodeMessageResultV1, MessageResult{Message: clientAPIHTTPMessage("<scoped@example.test>")})
	response = serveMailScoped(t, spy, clientAPIHTTPReady, http.MethodGet, attachmentPath, nil, nil)
	if response.Code != http.StatusOK || spy.scopedAttachmentCalls != 1 || spy.attachmentScope != logical || spy.attachment.AttachmentID != capability || response.Body.String() != "data" {
		t.Fatalf("scoped attachment = %d calls=%d request=%#v body=%q", response.Code, spy.scopedAttachmentCalls, spy.attachment, response.Body.String())
	}
	if spy.messageCalls != 1 || spy.attachmentCalls != 1 {
		t.Fatalf("scoped routes reached the legacy service methods directly: %d/%d", spy.messageCalls, spy.attachmentCalls)
	}

	zeroLogical := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	nonCanonicalLogical := encodedLogical[:42] + "Z" // final character carries nonzero padding bits
	notReady := func(context.Context) error { return errors.New("not ready") }
	for _, test := range []struct {
		name, method, path string
		body               []byte
		header             http.Header
		ready              func(context.Context) error
		status             int
		problem            NodeSyncProblem
	}{
		{name: "message wrong method", method: http.MethodPost, path: messagePath, ready: clientAPIHTTPReady, status: http.StatusMethodNotAllowed, problem: ProblemInvalidRequest},
		{name: "attachment wrong method", method: http.MethodDelete, path: attachmentPath, ready: clientAPIHTTPReady, status: http.StatusMethodNotAllowed, problem: ProblemInvalidRequest},
		{name: "message body", method: http.MethodGet, path: messagePath, body: []byte("x"), ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "attachment body", method: http.MethodGet, path: attachmentPath, body: []byte("x"), ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "attachment range", method: http.MethodGet, path: attachmentPath, header: http.Header{"Range": {"bytes=0-1"}}, ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "message not admitted", method: http.MethodGet, path: messagePath, ready: notReady, status: http.StatusServiceUnavailable, problem: ProblemUnavailable},
		{name: "attachment not admitted", method: http.MethodGet, path: attachmentPath, ready: notReady, status: http.StatusServiceUnavailable, problem: ProblemUnavailable},
		{name: "message ID noncanonical", method: http.MethodGet, path: "/v1/mail/messages/" + encodedLogical + "/AB", ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "message ID NUL", method: http.MethodGet, path: "/v1/mail/messages/" + encodedLogical + "/AA", ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "message ID padded", method: http.MethodGet, path: "/v1/mail/messages/" + encodedLogical + "/YQ==", ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "attachment capability short", method: http.MethodGet, path: "/v1/mail/attachments/" + encodedLogical + "/a", ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "attachment capability noncanonical", method: http.MethodGet, path: "/v1/mail/attachments/" + encodedLogical + "/" + strings.Repeat("A", 42) + "B", ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "message logical noncanonical", method: http.MethodGet, path: "/v1/mail/messages/" + nonCanonicalLogical + "/" + messageSegment, ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "attachment logical noncanonical", method: http.MethodGet, path: "/v1/mail/attachments/" + nonCanonicalLogical + "/" + capability, ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "message logical zero", method: http.MethodGet, path: "/v1/mail/messages/" + zeroLogical + "/" + messageSegment, ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "message logical short", method: http.MethodGet, path: "/v1/mail/messages/" + encodedLogical[:40] + "/" + messageSegment, ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "attachment logical padded", method: http.MethodGet, path: "/v1/mail/attachments/" + base64.URLEncoding.EncodeToString(logical.Bytes()) + "/" + capability, ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "message extra segment", method: http.MethodGet, path: messagePath + "/extra", ready: clientAPIHTTPReady, status: http.StatusNotFound, problem: ProblemInvalidRequest},
		{name: "attachment extra segment", method: http.MethodGet, path: attachmentPath + "/extra", ready: clientAPIHTTPReady, status: http.StatusNotFound, problem: ProblemInvalidRequest},
		{name: "message trailing slash", method: http.MethodGet, path: messagePath + "/", ready: clientAPIHTTPReady, status: http.StatusNotFound, problem: ProblemInvalidRequest},
		{name: "message missing ID", method: http.MethodGet, path: "/v1/mail/messages/" + encodedLogical, ready: clientAPIHTTPReady, status: http.StatusNotFound, problem: ProblemInvalidRequest},
		{name: "message empty ID", method: http.MethodGet, path: "/v1/mail/messages/" + encodedLogical + "/", ready: clientAPIHTTPReady, status: http.StatusNotFound, problem: ProblemInvalidRequest},
		{name: "attachment missing capability", method: http.MethodGet, path: "/v1/mail/attachments/" + encodedLogical, ready: clientAPIHTTPReady, status: http.StatusNotFound, problem: ProblemInvalidRequest},
		{name: "message empty logical", method: http.MethodGet, path: "/v1/mail/messages//" + messageSegment, ready: clientAPIHTTPReady, status: http.StatusNotFound, problem: ProblemInvalidRequest},
		{name: "message prefix only", method: http.MethodGet, path: "/v1/mail/messages/", ready: clientAPIHTTPReady, status: http.StatusNotFound, problem: ProblemInvalidRequest},
		{name: "messages collection", method: http.MethodGet, path: "/v1/mail/messages", ready: clientAPIHTTPReady, status: http.StatusNotFound, problem: ProblemInvalidRequest},
		{name: "attachments collection", method: http.MethodGet, path: "/v1/mail/attachments", ready: clientAPIHTTPReady, status: http.StatusNotFound, problem: ProblemInvalidRequest},
		{name: "percent encoded segment", method: http.MethodGet, path: "/v1/mail/messages/" + encodedLogical + "/a%2Fb", ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
		{name: "query string", method: http.MethodGet, path: messagePath + "?logicalMailboxID=" + encodedLogical, ready: clientAPIHTTPReady, status: http.StatusBadRequest, problem: ProblemInvalidRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := serveMailScoped(t, spy, test.ready, test.method, test.path, test.body, test.header)
			assertClientAPIProblem(t, response, test.status, test.problem)
		})
	}
	if spy.scopedMessageCalls != 1 || spy.scopedAttachmentCalls != 1 {
		t.Fatalf("rejected scoped requests reached the service: %d/%d", spy.scopedMessageCalls, spy.scopedAttachmentCalls)
	}

	spy.messageAbsent, spy.attachmentAbsent = true, true
	assertClientAPIProblem(t, serveMailScoped(t, spy, clientAPIHTTPReady, http.MethodGet, messagePath, nil, nil), http.StatusNotFound, ProblemConflict)
	assertClientAPIProblem(t, serveMailScoped(t, spy, clientAPIHTTPReady, http.MethodGet, attachmentPath, nil, nil), http.StatusNotFound, ProblemConflict)
}

// A Node whose service lacks the scoped read capability answers the known
// scoped routes unavailable and never falls back to the account-wide read.
func TestMailModeScopedReadRoutesAreUnavailableWithoutTheScopedCapability(t *testing.T) {
	logical := clientMailbox(t, 102)
	messagePath := mailScopedPath("messages", logical, mailScopedMessageSegment("m1"))
	attachmentPath := mailScopedPath("attachments", logical, clientAPIAttachmentID())
	legacySpy, mailSpy := newClientAPIHTTPServiceSpy(t), newMailModeHTTPServiceSpy(t)
	for _, test := range []struct {
		name    string
		service HTTPService
		legacy  *clientAPIHTTPServiceSpy
	}{
		{name: "legacy service", service: legacySpy, legacy: legacySpy},
		{name: "mail mode service", service: mailSpy, legacy: mailSpy.clientAPIHTTPServiceSpy},
	} {
		for _, path := range []string{messagePath, attachmentPath} {
			assertClientAPIProblem(t, serveMailScoped(t, test.service, clientAPIHTTPReady, http.MethodGet, path, nil, nil), http.StatusServiceUnavailable, ProblemUnavailable)
		}
		if test.legacy.messageCalls != 0 || test.legacy.attachmentCalls != 0 {
			t.Fatalf("%s: scoped routes fell back to the account-wide read: %d/%d", test.name, test.legacy.messageCalls, test.legacy.attachmentCalls)
		}
	}

	// A malformed request is 400, not 503: segment validation runs before the
	// scoped-capability check, so a Node without scoped reads still rejects a
	// bad request instead of masking it as unavailable.
	zeroLogical := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	for _, test := range []struct {
		name string
		path string
	}{
		{name: "malformed message logical", path: "/v1/mail/messages/" + zeroLogical + "/" + mailScopedMessageSegment("m1")},
		{name: "malformed message ID", path: "/v1/mail/messages/" + base64.RawURLEncoding.EncodeToString(logical.Bytes()) + "/AB"},
		{name: "malformed attachment logical", path: "/v1/mail/attachments/" + zeroLogical + "/" + clientAPIAttachmentID()},
		{name: "malformed attachment capability", path: "/v1/mail/attachments/" + base64.RawURLEncoding.EncodeToString(logical.Bytes()) + "/a"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertClientAPIProblem(t, serveMailScoped(t, legacySpy, clientAPIHTTPReady, http.MethodGet, test.path, nil, nil), http.StatusBadRequest, ProblemInvalidRequest)
		})
	}

	// The production service with attachment capabilities that cannot scope an
	// open is unavailable too, while its legacy route still opens.
	principal := clientAPIHTTPPrincipal(t)
	opened := &clientContentReader{Reader: strings.NewReader("abc")}
	digest := sha256.Sum256([]byte("abc"))
	capabilities := &clientContentCapabilities{opened: attachment.OpenedCapability{Attachment: mail.Attachment{PartID: "1", Filename: "safe.txt", MIME: "text/plain", Size: 3, Hydrated: true, ContentDigest: digest[:], Disposition: mail.DispositionAttachment}, Reader: opened}}
	service := newContentService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(102)}, capabilities, &clientContentSearch{account: principal.AccountID})
	assertClientAPIProblem(t, serveMailScoped(t, service, clientAPIHTTPReady, http.MethodGet, attachmentPath, nil, nil), http.StatusServiceUnavailable, ProblemUnavailable)
	if response := serveMailScoped(t, service, clientAPIHTTPReady, http.MethodGet, "/v1/attachments/"+clientAPIAttachmentID(), nil, nil); response.Code != http.StatusOK || response.Body.String() != "abc" {
		t.Fatalf("legacy attachment route = %d %q", response.Code, response.Body.String())
	}
}

// The scoped message route serves exactly the legacy bytes for a message of
// its logical mailbox. A message of another logical mailbox, an unknown
// message, and a logical mailbox the account does not have are all the
// legacy not-found, and no attachment capability is issued for them.
func TestMailModeScopedMessageServesOnlyItsLogicalMailbox(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	principal := clientAPIHTTPPrincipal(t)
	owner, other, absent := clientMailbox(t, 103), clientMailbox(t, 104), clientMailbox(t, 105)
	ownerMessage := clientProjectionMessage("owner-message", time.Date(2026, 9, 17, 9, 0, 0, 0, time.UTC), owner)
	ownerMessage.Message.Attachments = []mail.Attachment{{PartID: "2", Filename: "owner.txt", MIME: "text/plain", Size: 4, Disposition: mail.DispositionAttachment}}
	otherMessage := clientProjectionMessage("other-message", time.Date(2026, 9, 17, 10, 0, 0, 0, time.UTC), other)
	otherMessage.Message.Attachments = []mail.Attachment{{PartID: "3", Filename: "other.txt", MIME: "text/plain", Size: 4, Disposition: mail.DispositionAttachment}}
	store := &clientProjectionStoreFake{messages: map[string]projectionMessage{
		principal.AccountID.String() + "/owner-message": ownerMessage,
		principal.AccountID.String() + "/other-message": otherMessage,
	}}
	issuer := &clientAttachmentIssuer{}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(103)}, issuer)

	legacy := serveMailScoped(t, service, clientAPIHTTPReady, http.MethodGet, "/v1/messages/"+mailScopedMessageSegment("owner-message"), nil, nil)
	scoped := serveMailScoped(t, service, clientAPIHTTPReady, http.MethodGet, mailScopedPath("messages", owner, mailScopedMessageSegment("owner-message")), nil, nil)
	if legacy.Code != http.StatusOK || scoped.Code != http.StatusOK || !bytes.Equal(scoped.Body.Bytes(), legacy.Body.Bytes()) || scoped.Header().Get("Content-Type") != legacy.Header().Get("Content-Type") {
		t.Fatalf("scoped owner read = %d %s; legacy = %d %s", scoped.Code, scoped.Body.String(), legacy.Code, legacy.Body.String())
	}
	if result, err := DecodeMessageResultV1(scoped.Body.Bytes()); err != nil || result.Message.ID != "owner-message" || len(result.Message.Attachments) != 1 {
		t.Fatalf("scoped owner family = %#v, %v", result, err)
	}
	if issuer.calls != 2 || issuer.owner != owner {
		t.Fatalf("owner reads issued %d capabilities for %x, want 2 for the owner", issuer.calls, issuer.owner.Bytes()[:1])
	}

	for name, path := range map[string]string{
		"another logical mailbox's message":  mailScopedPath("messages", owner, mailScopedMessageSegment("other-message")),
		"message through another scope":      mailScopedPath("messages", other, mailScopedMessageSegment("owner-message")),
		"unknown message":                    mailScopedPath("messages", owner, mailScopedMessageSegment("missing-message")),
		"logical mailbox the account lacks":  mailScopedPath("messages", absent, mailScopedMessageSegment("owner-message")),
		"unknown message in a foreign scope": mailScopedPath("messages", absent, mailScopedMessageSegment("missing-message")),
	} {
		response := serveMailScoped(t, service, clientAPIHTTPReady, http.MethodGet, path, nil, nil)
		assertClientAPIProblem(t, response, http.StatusNotFound, ProblemConflict)
		if strings.Contains(response.Body.String(), "message") {
			t.Fatalf("%s: problem body leaked a message: %s", name, response.Body.String())
		}
	}
	if issuer.calls != 2 {
		t.Fatalf("refused scoped reads issued %d attachment capabilities", issuer.calls-2)
	}
	// The legacy route stays account-wide.
	if response := serveMailScoped(t, service, clientAPIHTTPReady, http.MethodGet, "/v1/messages/"+mailScopedMessageSegment("other-message"), nil, nil); response.Code != http.StatusOK {
		t.Fatalf("legacy read of another logical mailbox = %d", response.Code)
	}
	if strings.Contains(logs.String(), "owner-message") || strings.Contains(logs.String(), "other-message") {
		t.Fatalf("scoped reads logged a message ID: %s", logs.String())
	}

	// Store failures map like the legacy route.
	store.readErr = errors.New("database is down")
	assertClientAPIProblem(t, serveMailScoped(t, service, clientAPIHTTPReady, http.MethodGet, mailScopedPath("messages", owner, mailScopedMessageSegment("owner-message")), nil, nil), http.StatusServiceUnavailable, ProblemUnavailable)
}

// scopedClientContentCapabilities opens only capabilities of its one logical
// mailbox, the way attachment.CapabilityService.OpenScoped does.
type scopedClientContentCapabilities struct {
	clientContentCapabilities
	owner                  identity.LogicalMailboxID
	openCalls, scopedCalls int
	scopes                 []identity.LogicalMailboxID
}

func (capabilities *scopedClientContentCapabilities) Open(ctx context.Context, account identity.AccountID, handle string) (attachment.OpenedCapability, error) {
	capabilities.openCalls++
	return capabilities.clientContentCapabilities.Open(ctx, account, handle)
}

func (capabilities *scopedClientContentCapabilities) OpenScoped(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, handle string) (attachment.OpenedCapability, error) {
	capabilities.scopedCalls++
	capabilities.scopes = append(capabilities.scopes, logical)
	if logical != capabilities.owner {
		return attachment.OpenedCapability{}, attachment.ErrNotFound
	}
	return capabilities.clientContentCapabilities.Open(ctx, account, handle)
}

func TestMailModeScopedAttachmentOpensOnlyWithinItsLogicalMailbox(t *testing.T) {
	principal := clientAPIHTTPPrincipal(t)
	owner, other := clientMailbox(t, 106), clientMailbox(t, 107)
	digest := sha256.Sum256([]byte("abc"))
	reader := &clientContentReader{Reader: strings.NewReader("abc")}
	capabilities := &scopedClientContentCapabilities{owner: owner, clientContentCapabilities: clientContentCapabilities{opened: attachment.OpenedCapability{
		Attachment: mail.Attachment{PartID: "1", Filename: "safe.txt", MIME: "text/plain", Size: 3, Hydrated: true, ContentDigest: digest[:], Disposition: mail.DispositionAttachment},
		Reader:     reader,
	}}}
	service := newContentService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(106)}, capabilities, &clientContentSearch{account: principal.AccountID})
	capability := clientAPIAttachmentID()

	assertClientAPIProblem(t, serveMailScoped(t, service, clientAPIHTTPReady, http.MethodGet, mailScopedPath("attachments", other, capability), nil, nil), http.StatusNotFound, ProblemConflict)
	if capabilities.openCalls != 0 || capabilities.scopedCalls != 1 || capabilities.scopes[0] != other || reader.closed {
		t.Fatalf("foreign scoped open = open:%d scoped:%d", capabilities.openCalls, capabilities.scopedCalls)
	}
	response := serveMailScoped(t, service, clientAPIHTTPReady, http.MethodGet, mailScopedPath("attachments", owner, capability), nil, nil)
	if response.Code != http.StatusOK || response.Body.String() != "abc" || response.Header().Get("Content-Type") != "text/plain" || !reader.closed {
		t.Fatalf("owner scoped open = %d %q %q closed=%t", response.Code, response.Body.String(), response.Header().Get("Content-Type"), reader.closed)
	}
	if capabilities.openCalls != 0 || capabilities.scopedCalls != 2 || capabilities.scopes[1] != owner {
		t.Fatalf("owner scoped open used open:%d scoped:%d", capabilities.openCalls, capabilities.scopedCalls)
	}

	for name, err := range map[string]error{"unavailable": attachment.ErrUnavailable, "conflict": attachment.ErrConflict} {
		capabilities.openErr = err
		response := serveMailScoped(t, service, clientAPIHTTPReady, http.MethodGet, mailScopedPath("attachments", owner, capability), nil, nil)
		want, category := http.StatusServiceUnavailable, ProblemUnavailable
		if name == "conflict" {
			want, category = http.StatusConflict, ProblemConflict
		}
		assertClientAPIProblem(t, response, want, category)
	}
}
