package clientapi

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// mailModeRouteMethods is the closed /v1/mail/* route matrix. Any other path
// under the prefix is not found; a known path on a Node whose service does not
// provide MailModeService is unavailable.
var mailModeRouteMethods = map[string]string{
	"/v1/mail/capabilities":                     http.MethodGet,
	"/v1/mail/accounts":                         http.MethodGet,
	"/v1/mail/snapshot":                         http.MethodPost,
	mailMailboxPagePath:                         http.MethodPost,
	mailViewPagePath:                            http.MethodPost,
	"/v1/mail/deltas":                           http.MethodPost,
	"/v1/mail/providers/google/import":          http.MethodPost,
	"/v1/mail/providers/google/capabilities":    http.MethodGet,
	"/v1/mail/providers/google/authorize":       http.MethodPost,
	"/v1/mail/providers/microsoft/capabilities": http.MethodGet,
	"/v1/mail/providers/microsoft/authorize":    http.MethodPost,
	"/v1/mail/providers/imap/import":            http.MethodPost,
	"/v1/mail/providers/gmail/password-import":  http.MethodPost,
	"/v1/mail/providers/remove":                 http.MethodPost,
	"/v1/mail/mirror/coordinates":               http.MethodPost,
}

// GET /v1/mail/unread-counts (mail_unread_counts.go) sits beside the matrix
// too: its service is a separate optional capability, so a service without it
// still serves every other mail-mode route.
//
// The two scoped read routes carry the logical mailbox as a path segment, so
// they sit beside the exact-path matrix: each accepts exactly
// <prefix><logicalMailboxID>/<segment> and nothing else under its prefix.
const (
	mailScopedMessagesPrefix    = "/v1/mail/messages/"
	mailScopedAttachmentsPrefix = "/v1/mail/attachments/"
)

// serveMailModeHTTP owns only method, body, admission, canonical decoding and
// response encoding. The Plainpost account always comes from the verified
// principal; credential-bearing request values are never logged here.
func serveMailModeHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal) {
	path := request.URL.Path
	if rest, ok := strings.CutPrefix(path, mailScopedMessagesPrefix); ok {
		serveMailScopedMessageHTTP(writer, request, dependencies, principal, rest)
		return
	}
	if rest, ok := strings.CutPrefix(path, mailScopedAttachmentsPrefix); ok {
		serveMailScopedAttachmentHTTP(writer, request, dependencies, principal, rest)
		return
	}
	if path == mailUnreadCountsPath {
		serveMailUnreadCountsHTTP(writer, request, dependencies, principal, false)
		return
	}
	if path == mailUnreadConversationCountsPath {
		serveMailUnreadCountsHTTP(writer, request, dependencies, principal, true)
		return
	}
	method, known := mailModeRouteMethods[path]
	if !known {
		writeHTTPProblem(writer, http.StatusNotFound, ProblemInvalidRequest)
		return
	}
	if !requireHTTPMethod(writer, request, method) {
		return
	}
	if method == http.MethodGet {
		if !requireEmptyHTTPBody(writer, request) {
			return
		}
	} else if !requireJSONContentType(writer, request) {
		return
	}
	if !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	if gmailOAuthRoutes[path] && dependencies.Hosted.refuseGmailOAuth(writer) {
		return
	}
	service, ok := dependencies.Service.(MailModeService)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	ctx := request.Context()
	switch path {
	case "/v1/mail/capabilities":
		result, err := service.MailCapabilities(ctx, principal)
		writeHTTPJSONResult(writer, result, err, EncodeMailCapabilitiesV1)
	case "/v1/mail/accounts":
		result, err := service.MailAccounts(ctx, principal)
		writeHTTPJSONResult(writer, result, err, EncodeMailAccountsResultV1)
	case "/v1/mail/snapshot":
		value, ok := decodeMailModeHTTPRequest(writer, request, DecodeAccountSnapshotRequestV1)
		if !ok {
			return
		}
		page, err := service.AccountSnapshot(ctx, principal, value)
		writeHTTPJSONResult(writer, page, err, EncodeSnapshotPageV1)
	case mailMailboxPagePath:
		value, ok := decodeMailModeHTTPRequest(writer, request, DecodeMailboxPageRequestV1)
		if !ok {
			return
		}
		// Its own optional capability: a mail-mode service without it keeps the route unavailable.
		pages, ok := dependencies.Service.(MailboxPageService)
		if !ok {
			writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
			return
		}
		page, err := pages.MailboxPage(ctx, principal, value)
		writeHTTPJSONResult(writer, page, err, EncodeSnapshotPageV1)
	case mailViewPagePath:
		value, ok := decodeMailModeHTTPRequest(writer, request, DecodeViewPageRequestV1)
		if !ok {
			return
		}
		// Its own optional capability, as the mailbox page.
		pages, ok := dependencies.Service.(ViewPageService)
		if !ok {
			writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
			return
		}
		page, err := pages.ViewPage(ctx, principal, value)
		writeHTTPJSONResult(writer, page, err, EncodeSnapshotPageV1)
	case "/v1/mail/deltas":
		value, ok := decodeMailModeHTTPRequest(writer, request, DecodeDeltaRequestV1)
		if !ok {
			return
		}
		page, err := service.AllAccountDeltas(ctx, principal, value)
		writeHTTPJSONResult(writer, page, err, EncodeMailDeltaPageV1)
	case "/v1/mail/providers/google/import":
		value, ok := decodeMailModeHTTPRequest(writer, request, DecodeGoogleTokenImportRequestV1)
		if !ok {
			return
		}
		result, err := service.ImportGoogleToken(ctx, principal, value)
		logMailProviderRoute("google_import", err)
		writeHTTPJSONResult(writer, result, err, EncodeProviderImportResultV1)
	case "/v1/mail/providers/google/capabilities":
		result, err := service.GoogleProviderCapabilities(ctx, principal)
		writeHTTPJSONResult(writer, result, err, EncodeGoogleProviderCapabilitiesV1)
	case "/v1/mail/providers/google/authorize":
		value, ok := decodeMailModeHTTPRequest(writer, request, DecodeGoogleAuthorizeRequestV1)
		if !ok {
			return
		}
		result, err := service.AuthorizeGoogleProvider(ctx, principal, value)
		logMailProviderRoute("google_authorize", err)
		writeHTTPJSONResult(writer, result, err, EncodeProviderImportResultV1)
	case "/v1/mail/providers/microsoft/capabilities":
		// Served on every Node: off is an answer, so the app can explain it.
		result, err := service.MicrosoftProviderCapabilities(ctx, principal)
		writeHTTPJSONResult(writer, result, err, EncodeMicrosoftProviderCapabilitiesV1)
	case "/v1/mail/providers/microsoft/authorize":
		value, ok := decodeMailModeHTTPRequest(writer, request, DecodeMicrosoftAuthorizeRequestV1)
		if !ok {
			return
		}
		result, err := service.AuthorizeMicrosoftProvider(ctx, principal, value)
		logMailProviderRoute("microsoft_authorize", err)
		writeHTTPJSONResult(writer, result, err, EncodeProviderImportResultV1)
	case "/v1/mail/providers/imap/import":
		value, ok := decodeMailModeHTTPRequest(writer, request, DecodeIMAPProviderImportRequestV1)
		if !ok {
			return
		}
		result, err := service.ImportIMAPProvider(ctx, principal, value)
		logMailProviderRoute("imap_import", err)
		writeHTTPJSONResult(writer, result, err, EncodeProviderImportResultV1)
	case "/v1/mail/providers/gmail/password-import":
		// Served on every Node: Gmail OAuth off (hosted) never refuses it.
		value, ok := decodeMailModeHTTPRequest(writer, request, DecodeGmailPasswordImportRequestV1)
		if !ok {
			return
		}
		result, err := service.ImportGmailAppPassword(ctx, principal, value)
		logMailProviderRoute("gmail_password_import", err)
		writeHTTPJSONResult(writer, result, err, EncodeProviderImportResultV1)
	case "/v1/mail/providers/remove":
		value, ok := decodeMailModeHTTPRequest(writer, request, DecodeProviderRemoveRequestV1)
		if !ok {
			return
		}
		result, err := service.RemoveProvider(ctx, principal, value)
		logMailProviderRoute("provider_remove", err)
		writeHTTPJSONResult(writer, result, err, EncodeProviderRemoveResultV1)
	case "/v1/mail/mirror/coordinates":
		value, ok := decodeMailModeHTTPRequest(writer, request, DecodeMirrorCoordinatesRequestV1)
		if !ok {
			return
		}
		result, err := service.MirrorCoordinates(ctx, principal, value)
		logMailMirrorRoute(err)
		writeHTTPJSONResult(writer, result, err, EncodeMirrorCoordinatesResultV1)
	}
}

func decodeMailModeHTTPRequest[T any](writer http.ResponseWriter, request *http.Request, decode func([]byte) (T, error)) (T, bool) {
	var zero T
	raw, ok := readHTTPJSON(writer, request)
	if !ok {
		return zero, false
	}
	value, err := decode(raw)
	wipeClientKey(raw)
	if err != nil {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return zero, false
	}
	return value, true
}

// logMailProviderRoute records only fixed vocabulary: the route name, the
// outcome and the problem category. Identities, credentials, endpoints and
// mailbox paths never reach a log.
func logMailProviderRoute(route string, err error) {
	if err != nil {
		slog.Warn("sync node mail provider route", "route", route, "outcome", "failed", "category", string(ProblemCategory(err)))
		return
	}
	slog.Info("sync node mail provider route", "route", route, "outcome", "succeeded")
}

// logMailMirrorRoute records only a failed mirror coordinates read, in fixed
// vocabulary: the route name, the outcome and the problem category. Message
// IDs, RFC Message-IDs, mailbox paths, UIDs and flags never reach a log, and
// the frequent successful reads are not logged.
func logMailMirrorRoute(err error) {
	if err != nil {
		slog.Warn("sync node mail mirror route", "route", "mirror_coordinates", "outcome", "failed", "category", string(ProblemCategory(err)))
	}
}

// splitMailScopedSegments answers the logical mailbox and resource segments of
// a scoped read path remainder, or not found for anything but exactly two
// non-empty segments.
func splitMailScopedSegments(writer http.ResponseWriter, rest string) (string, string, bool) {
	logical, resource, found := strings.Cut(rest, "/")
	if !found || logical == "" || resource == "" || strings.Contains(resource, "/") {
		writeHTTPProblem(writer, http.StatusNotFound, ProblemInvalidRequest)
		return "", "", false
	}
	return logical, resource, true
}

// serveMailScopedMessageHTTP is GET /v1/mail/messages/<logical>/<message>: the
// legacy message read, answered only for a message of that logical mailbox.
// Any other message is the legacy not-found. Nothing is logged: the route is
// a frequent read and its identifiers are private.
func serveMailScopedMessageHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal, rest string) {
	logicalSegment, messageSegment, ok := splitMailScopedSegments(writer, rest)
	if !ok {
		return
	}
	if !requireHTTPMethod(writer, request, http.MethodGet) || !requireEmptyHTTPBody(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	logical, err := DecodeLogicalMailboxIDV1(logicalSegment)
	if err != nil {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return
	}
	messageID, ok := decodeHTTPMessageID(messageSegment)
	if !ok {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return
	}
	// Segment validation runs before the capability check, so a malformed
	// request is 400 even on a Node whose service lacks scoped reads.
	service, ok := dependencies.Service.(MailScopedReadService)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	result, err := service.ScopedMessage(request.Context(), principal, logical, MessageRequest{MessageID: messageID})
	if err != nil {
		writeHTTPServiceError(writer, err)
		return
	}
	if result == nil {
		writeHTTPProblem(writer, http.StatusNotFound, ProblemConflict)
		return
	}
	writeHTTPJSONResult(writer, *result, nil, EncodeMessageResultV1)
}

// serveMailScopedAttachmentHTTP is GET /v1/mail/attachments/<logical>/<capability>:
// the legacy attachment stream, answered only for a capability issued for
// that logical mailbox. Any other capability is the legacy not-found.
func serveMailScopedAttachmentHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal, rest string) {
	logicalSegment, capability, ok := splitMailScopedSegments(writer, rest)
	if !ok {
		return
	}
	if !requireHTTPMethod(writer, request, http.MethodGet) || !requireEmptyHTTPBody(writer, request) {
		return
	}
	if len(request.Header.Values("Range")) != 0 {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return
	}
	if !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	logical, err := DecodeLogicalMailboxIDV1(logicalSegment)
	if err != nil || !attachment.ValidClientAttachmentCapability(capability) {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return
	}
	// Segment validation runs before the capability check, so a malformed
	// request is 400 even on a Node whose service lacks scoped reads.
	service, ok := dependencies.Service.(MailScopedReadService)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	result, err := service.OpenScopedAttachment(request.Context(), principal, logical, AttachmentRequest{AttachmentID: capability})
	if err != nil {
		writeHTTPServiceError(writer, err)
		return
	}
	if result == nil {
		writeHTTPProblem(writer, http.StatusNotFound, ProblemConflict)
		return
	}
	writeHTTPAttachment(writer, result)
}
