package clientapi

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/authz"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
)

// HTTPService is the transport-neutral Task 1–3 surface exposed after the
// private session middleware has installed its authenticated principal.
// HTTP owns only canonical decoding, route admission, and response encoding.
type HTTPService interface {
	Snapshot(context.Context, sessionauth.Principal, SnapshotRequest) (SnapshotPage, error)
	Deltas(context.Context, sessionauth.Principal, DeltaRequest) (DeltaPage, error)
	Message(context.Context, sessionauth.Principal, MessageRequest) (*MessageResult, error)
	OpenAttachment(context.Context, sessionauth.Principal, AttachmentRequest) (*AttachmentOpenResult, error)
	ApplyMutation(context.Context, sessionauth.Principal, MutationRequest) (MutationResult, error)
	ConfigureGoogleAccount(context.Context, sessionauth.Principal, GoogleProvisionRequest) (GoogleProvisionResult, error)
	AssignMailbox(context.Context, sessionauth.Principal, MailboxAssignmentsRequest) (MailboxAssignmentsResult, error)
	ReadMailboxAssignments(context.Context, sessionauth.Principal) (MailboxAssignmentsResult, error)
	Status(context.Context, sessionauth.Principal, StatusRequest) (StatusResult, error)
	Backup(context.Context, sessionauth.Principal, BackupRequest) (BackupOperationResult, error)
	Erase(context.Context, sessionauth.Principal, EraseRequest) (EraseOperationResult, error)
}

// DraftStateReader is an optional authenticated capability on the production
// service. Keeping it separate from HTTPService preserves the closed test
// doubles and makes the route unavailable unless durable storage is wired.
type DraftStateReader interface {
	ReadDraftState(context.Context, sessionauth.Principal, string) (DraftState, error)
}

// HTTPDependencies keeps the post-authentication runtime admission boundary
// next to the routes it protects. httpserver owns only the earlier
// restore/deletion base gate and sessionauth owns the outer 1 MiB request
// bound. MutationReady is intentionally narrower while durable recovery is
// blocked; every other route requires ClientAPIReady.
type HTTPDependencies struct {
	Service        HTTPService
	ClientAPIReady func(context.Context) error
	MutationReady  func(context.Context) error
	// Hosted is what a hosted Node refuses; the zero value refuses nothing. Hosted.Multi
	// is the managed tier, which requires its own protocol level from the Apple apps.
	Hosted HostedPolicy
}

// NewHTTPHandler exposes the closed node-sync-v1 route matrix. It deliberately
// does not register a mux, directory handler, alias, or redirecting route.
func NewHTTPHandler(dependencies HTTPDependencies) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		principal, ok := sessionauth.PrincipalFromContext(request.Context())
		if !ok {
			writeHTTPProblem(writer, http.StatusForbidden, ProblemUnauthorized)
			return
		}
		if request.URL == nil || request.URL.RawQuery != "" || request.URL.ForceQuery || request.URL.RawPath != "" || strings.Contains(request.URL.EscapedPath(), "%") {
			writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
			return
		}
		// What the version handshake admitted (HandshakeMiddleware); nothing when a test serves this handler bare.
		admitted, handshaken := HandshakeFrom(request.Context())
		principal, ok = authorizeRoute(writer, request, principal)
		if !ok {
			return
		}

		path := request.URL.Path
		switch {
		case strings.HasPrefix(path, "/v1/calendar/"):
			serveCalendarHTTP(writer, request, dependencies, principal)
		case strings.HasPrefix(path, "/v1/mail/"):
			serveMailModeHTTP(writer, request, dependencies, principal)
		case strings.HasPrefix(path, userRecordsPrefix):
			serveUserRecordsHTTP(writer, request, dependencies, principal)
		case path == conversationObjectChangesPath:
			if !requireHTTPMethod(writer, request, http.MethodPost) {
				return
			}
			serveConversationObjectsHTTP(writer, request, dependencies, principal)
		case path == conversationObjectWritePath:
			if !requireHTTPMethod(writer, request, http.MethodPost) {
				return
			}
			serveConversationObjectsHTTP(writer, request, dependencies, principal)
		case path == "/v1/scheduled-jobs/read":
			serveScheduledJobsReadHTTP(writer, request, dependencies, principal)
		case path == bulkMailJobsReadPath:
			serveBulkMailJobReadHTTP(writer, request, dependencies, principal)
		case path == "/v1/held-drafts/read":
			serveHeldDraftReadHTTP(writer, request, dependencies, principal)
		case path == "/v1/held-drafts/chunk":
			serveHeldDraftChunkHTTP(writer, request, dependencies, principal)
		case path == "/v1/draft-uploads/read":
			serveDraftUploadHTTP(writer, request, dependencies, principal, false)
		case path == "/v1/draft-uploads/chunk":
			serveDraftUploadHTTP(writer, request, dependencies, principal, true)
		case path == "/v1/snapshot":
			if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			raw, ok := readHTTPJSON(writer, request)
			if !ok {
				return
			}
			value, err := DecodeSnapshotRequestV1(raw)
			if err != nil {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			page, err := callHTTPSnapshot(request.Context(), dependencies.Service, principal, value)
			writeHTTPJSONResult(writer, page, err, EncodeSnapshotPageV1)
		case path == "/v1/deltas":
			if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			raw, ok := readHTTPJSON(writer, request)
			if !ok {
				return
			}
			value, err := DecodeDeltaRequestV1(raw)
			if err != nil {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			page, err := callHTTPDeltas(request.Context(), dependencies.Service, principal, value)
			writeHTTPJSONResult(writer, page, err, EncodeDeltaPageV1)
		case path == "/v1/search":
			if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			raw, ok := readHTTPJSON(writer, request)
			if !ok {
				return
			}
			// Only node-sync.search-request.v2 is served: the merged search
			// (provider_search.v1).
			value, err := DecodeSearchRequestV2(raw)
			if err != nil {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			serveSearchV2(writer, request, dependencies, principal, value)
		case path == "/v1/mutations":
			if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireMutationHTTPAdmission(writer, request, dependencies.MutationReady) {
				return
			}
			raw, ok := readHTTPJSON(writer, request)
			if !ok {
				return
			}
			value, err := DecodeMutationRequestV1(raw)
			if err != nil {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			if dependencies.Hosted.Lifecycle != nil {
				if operation, err := DecodeOperationV2(value.CanonicalOperation); err == nil && dependencies.Hosted.refuseScheduling(request.Context(), writer, operation.Unsigned.Variant.Kind) {
					return
				}
			}
			value.AcceptsRecorded = admitted.Client.Has(handshake.MutationRecorded)
			result, err := callHTTPMutation(request.Context(), dependencies.Service, principal, value)
			logMutationBoundary(err, result.State)
			writeHTTPJSONResult(writer, result, err, EncodeMutationResultV1)
		case path == "/v1/providers/google":
			if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) || dependencies.Hosted.refuseGmailOAuth(writer) {
				return
			}
			raw, ok := readHTTPJSON(writer, request)
			if !ok {
				return
			}
			value, err := DecodeGoogleProvisionRequestV1(raw)
			if err != nil {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			result, err := callHTTPGoogleProvision(request.Context(), dependencies.Service, principal, value)
			writeHTTPJSONResult(writer, result, err, EncodeGoogleProvisionResultV1)
		case path == "/v1/mailboxes/assignments":
			if request.Method == http.MethodGet {
				if !requireEmptyHTTPBody(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
					return
				}
				result, err := callHTTPReadAssignments(request.Context(), dependencies.Service, principal)
				writeHTTPJSONResult(writer, result, err, EncodeMailboxAssignmentsResultV1)
				return
			}
			// PUT promotes the pending Gmail OAuth credential: refused with
			// the Gmail OAuth routes.
			if !requireHTTPMethod(writer, request, http.MethodPut) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) || dependencies.Hosted.refuseGmailOAuth(writer) {
				return
			}
			raw, ok := readHTTPJSON(writer, request)
			if !ok {
				return
			}
			value, err := DecodeMailboxAssignmentsRequestV1(raw)
			if err != nil {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			result, err := callHTTPAssignments(request.Context(), dependencies.Service, principal, value)
			writeHTTPJSONResult(writer, result, err, EncodeMailboxAssignmentsResultV1)
		case path == "/v1/capabilities":
			if !requireHTTPMethod(writer, request, http.MethodGet) || !requireEmptyHTTPBody(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			service, ok := dependencies.Service.(CapabilitiesService)
			if !ok {
				writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
				return
			}
			// Beside Plainpost-Node, the list names the Node's level and the lowest level it
			// serves this client's class (node-sync.schema.json nodeProtocol).
			result, err := service.Capabilities(request.Context(), principal)
			if err == nil && handshaken {
				// The Node's level, and the lowest it serves the client that asked.
				result.Protocol = &NodeProtocol{Level: admitted.Level, Minimum: admitted.Minimum}
			}
			writeHTTPJSONResult(writer, result, err, EncodeNodeCapabilitiesV1)
		case path == "/v1/status":
			if !requireHTTPMethod(writer, request, http.MethodGet) || !requireEmptyHTTPBody(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			result, err := callHTTPStatus(request.Context(), dependencies.Service, principal)
			writeHTTPJSONResult(writer, result, err, EncodeStatusResultV1)
		case path == "/v1/provider-sync":
			if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			syncer, ok := dependencies.Service.(ProviderSyncService)
			if !ok {
				writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
				return
			}
			raw, ok := readHTTPJSON(writer, request)
			if !ok {
				return
			}
			value, err := DecodeProviderSyncRequestV1(raw)
			if err != nil {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			err = syncer.RequestProviderSync(request.Context(), principal, value)
			if err != nil {
				writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
				return
			}
			writer.WriteHeader(http.StatusNoContent)
		case path == "/v1/notifications/policy/read":
			if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			reader, ok := dependencies.Service.(NotificationPolicyService)
			if !ok {
				writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
				return
			}
			raw, ok := readHTTPJSON(writer, request)
			if !ok {
				return
			}
			value, err := DecodeNotificationPolicyReadRequestV1(raw)
			if err != nil {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			result, err := reader.ReadNotificationPolicy(request.Context(), principal, value)
			writeHTTPJSONResult(writer, result, err, EncodeNotificationPolicyResultV1)
		case path == "/v1/notifications/policy":
			if !requireHTTPMethod(writer, request, http.MethodPut) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			updater, ok := dependencies.Service.(NotificationPolicyService)
			if !ok {
				writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
				return
			}
			raw, ok := readHTTPJSON(writer, request)
			if !ok {
				return
			}
			value, err := DecodeNotificationPolicyUpdateRequestV1(raw)
			if err != nil {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			result, err := updater.UpdateNotificationPolicy(request.Context(), principal, value)
			writeHTTPJSONResult(writer, result, err, EncodeNotificationPolicyResultV1)
		case path == dataExportPath:
			serveDataExportHTTP(writer, request, dependencies, principal)
		case path == EraseScheduleCancelPath:
			serveEraseScheduleCancelHTTP(writer, request, dependencies, principal)
		case path == searchSettingsPath:
			serveSearchSettingsHTTP(writer, request, dependencies, principal)
		case path == deviceActivityPath:
			serveDeviceActivityHTTP(writer, request, dependencies, principal)
		case strings.HasPrefix(path, "/v1/drafts/"):
			if !requireHTTPMethod(writer, request, http.MethodGet) || !requireEmptyHTTPBody(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			reader, ok := dependencies.Service.(DraftStateReader)
			if !ok {
				writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
				return
			}
			draftID := strings.TrimPrefix(path, "/v1/drafts/")
			if draftID == "" || strings.Contains(draftID, "/") || !validIdentifier(draftID) {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			result, err := reader.ReadDraftState(request.Context(), principal, draftID)
			if errors.Is(err, errDraftNotFound) {
				writeHTTPProblem(writer, http.StatusNotFound, ProblemConflict)
				return
			}
			writeHTTPJSONResult(writer, result, err, EncodeDraftStateV1)
		case path == "/v1/operations/backup":
			if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			if dependencies.Hosted.refuseInstallationOperation(writer) {
				return
			}
			raw, ok := readHTTPJSON(writer, request)
			if !ok {
				return
			}
			value, err := DecodeBackupRequestV1(raw)
			if err != nil {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			result, err := callHTTPBackup(request.Context(), dependencies.Service, principal, value)
			writeHTTPJSONResult(writer, result, err, EncodeBackupOperationResultV1)
		case path == "/v1/operations/erase":
			if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			if dependencies.Hosted.refuseInstallationOperation(writer) {
				return
			}
			raw, ok := readHTTPJSON(writer, request)
			if !ok {
				return
			}
			value, err := DecodeEraseRequestV1(raw)
			if err != nil {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			result, err := callHTTPErase(request.Context(), dependencies.Service, principal, value)
			writeHTTPJSONResult(writer, result, err, EncodeEraseOperationResultV1)
		case strings.HasPrefix(path, "/v1/messages/"):
			segment := strings.TrimPrefix(path, "/v1/messages/")
			if segment == "" || strings.Contains(segment, "/") {
				writeHTTPProblem(writer, http.StatusNotFound, ProblemInvalidRequest)
				return
			}
			if !requireHTTPMethod(writer, request, http.MethodGet) || !requireEmptyHTTPBody(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
				return
			}
			messageID, ok := decodeHTTPMessageID(segment)
			if !ok {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			result, err := callHTTPMessage(request.Context(), dependencies.Service, principal, MessageRequest{MessageID: messageID})
			if err != nil {
				writeHTTPServiceError(writer, err)
				return
			}
			if result == nil {
				writeHTTPProblem(writer, http.StatusNotFound, ProblemConflict)
				return
			}
			writeHTTPJSONResult(writer, *result, nil, EncodeMessageResultV1)
		case strings.HasPrefix(path, "/v1/attachments/"):
			segment := strings.TrimPrefix(path, "/v1/attachments/")
			if segment == "" || strings.Contains(segment, "/") {
				writeHTTPProblem(writer, http.StatusNotFound, ProblemInvalidRequest)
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
			if !attachment.ValidClientAttachmentCapability(segment) {
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			}
			result, err := callHTTPAttachment(request.Context(), dependencies.Service, principal, AttachmentRequest{AttachmentID: segment})
			if err != nil {
				writeHTTPServiceError(writer, err)
				return
			}
			if result == nil {
				writeHTTPProblem(writer, http.StatusNotFound, ProblemConflict)
				return
			}
			writeHTTPAttachment(writer, result)
		default:
			writeHTTPProblem(writer, http.StatusNotFound, ProblemInvalidRequest)
		}
	})
}

// authorizeRoute is the policy point (team-foundations design §3.1): the request's act
// comes from the static route table (authz.Routes) and is decided for its principal
// before any route runs, so a refused request reads no body and reaches no service. A
// request the table has no route for keeps no authority: the dispatch answers it 404 or
// 405 and can reach no service as the caller.
func authorizeRoute(writer http.ResponseWriter, request *http.Request, principal sessionauth.Principal) (sessionauth.Principal, bool) {
	route, known := authz.Lookup(request.Method, request.URL.Path)
	if !known {
		return sessionauth.Principal{}, true
	}
	if authz.Decide(authz.Device(principal), route.Act, authz.Resource{}) {
		return principal, true
	}
	writeAuthzRefusal(writer, route.Family)
	return principal, false
}

// AuthorizeHTTP is the same policy point for the authenticated routes the Node serves
// beside this handler (trust, Central link, erase authorization). It reports whether
// the request may go on; a refusal is written. A request without a principal or
// without a route in the table goes on unchanged: its handler refuses or answers it.
func AuthorizeHTTP(writer http.ResponseWriter, request *http.Request) bool {
	principal, ok := sessionauth.PrincipalFromContext(request.Context())
	if !ok || request.URL == nil {
		return true
	}
	route, known := authz.Lookup(request.Method, request.URL.Path)
	if !known || authz.Decide(authz.Device(principal), route.Act, authz.Resource{}) {
		return true
	}
	writeAuthzRefusal(writer, route.Family)
	return false
}

// writeAuthzRefusal is the policy point's 403 unauthorized, in the route's problem
// family. The trust and Central link families have no unauthorized code of their own;
// only an agent grant (TF-15) is refused there, and it reads the node-sync problem.
func writeAuthzRefusal(writer http.ResponseWriter, family authz.Family) {
	writer.Header().Set("Cache-Control", "no-store")
	if family == authz.FamilyCalendar {
		writeCalendarProblem(writer, http.StatusForbidden, ProblemUnauthorized)
		return
	}
	writeHTTPProblem(writer, http.StatusForbidden, ProblemUnauthorized)
}

func requireHTTPMethod(writer http.ResponseWriter, request *http.Request, method string) bool {
	if request.Method == method {
		return true
	}
	writer.Header().Set("Allow", method)
	writeHTTPProblem(writer, http.StatusMethodNotAllowed, ProblemInvalidRequest)
	return false
}

func requireJSONContentType(writer http.ResponseWriter, request *http.Request) bool {
	values := request.Header.Values("Content-Type")
	if len(values) == 1 && values[0] == "application/json" {
		return true
	}
	writeHTTPProblem(writer, http.StatusUnsupportedMediaType, ProblemInvalidRequest)
	return false
}

func requireHTTPAdmission(writer http.ResponseWriter, request *http.Request, ready func(context.Context) error) bool {
	if ready != nil && ready(request.Context()) == nil {
		return true
	}
	writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
	return false
}

// requireMutationHTTPAdmission keeps the only two public mutation failure
// boundaries distinguishable in acceptance logs without recording canonical
// bytes, identities, or provider data. The fixed 503 response remains the
// protocol contract; the diagnostic is intentionally local-only metadata.
func requireMutationHTTPAdmission(writer http.ResponseWriter, request *http.Request, ready func(context.Context) error) bool {
	if ready != nil && ready(request.Context()) == nil {
		slog.Debug("sync node mutation boundary", "boundary", "mutation-admission", "outcome", "admitted")
		return true
	}
	slog.Warn("sync node mutation boundary", "boundary", "mutation-admission", "outcome", "rejected")
	writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
	return false
}

func logMutationBoundary(err error, state string) {
	if err != nil {
		slog.Warn("sync node mutation boundary", "boundary", "mutation-service", "outcome", "error", "category", ProblemCategory(err))
		return
	}
	slog.Debug("sync node mutation boundary", "boundary", "mutation-service", "outcome", state)
}

func requireEmptyHTTPBody(writer http.ResponseWriter, request *http.Request) bool {
	if request.Body == nil {
		return true
	}
	var byteBuffer [1]byte
	count, err := request.Body.Read(byteBuffer[:])
	if err == io.EOF && count == 0 {
		return true
	}
	writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
	return false
}

func readHTTPJSON(writer http.ResponseWriter, request *http.Request) ([]byte, bool) {
	if request.ContentLength > maxCanonicalFamilyBytes {
		writeHTTPProblem(writer, http.StatusRequestEntityTooLarge, ProblemInvalidRequest)
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, maxCanonicalFamilyBytes+1))
	if err != nil {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return nil, false
	}
	if len(raw) > maxCanonicalFamilyBytes {
		writeHTTPProblem(writer, http.StatusRequestEntityTooLarge, ProblemInvalidRequest)
		return nil, false
	}
	return raw, true
}

func decodeHTTPMessageID(segment string) (string, bool) {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(segment)
	if err != nil || base64.RawURLEncoding.EncodeToString(decoded) != segment || len(decoded) == 0 || len(decoded) > maxIdentifierBytes || !utf8.Valid(decoded) || strings.IndexByte(string(decoded), 0) >= 0 {
		return "", false
	}
	request := MessageRequest{MessageID: string(decoded)}
	return request.MessageID, request.validate() == nil
}

func writeHTTPAttachment(writer http.ResponseWriter, result *AttachmentOpenResult) {
	if result == nil || result.Reader == nil || result.Attachment.validate() != nil {
		if result != nil && result.Reader != nil {
			_ = result.Reader.Close()
		}
		writeHTTPProblem(writer, http.StatusConflict, ProblemConflict)
		return
	}
	defer result.Reader.Close()
	var digest []byte
	if result.Attachment.ContentDigest != nil {
		var err error
		digest, err = decodeBase64URL(*result.Attachment.ContentDigest)
		if err != nil || len(digest) != 32 {
			writeHTTPProblem(writer, http.StatusConflict, ProblemConflict)
			return
		}
	}
	size, err := strconv.ParseUint(result.Attachment.Size, 10, 64)
	if err != nil || strconv.FormatUint(size, 10) != result.Attachment.Size || size > uint64(^uint(0)>>1) {
		writeHTTPProblem(writer, http.StatusConflict, ProblemConflict)
		return
	}
	mediaType, _, err := mime.ParseMediaType(result.Attachment.MIME)
	if err != nil || mediaType != result.Attachment.MIME {
		writeHTTPProblem(writer, http.StatusConflict, ProblemConflict)
		return
	}
	dispositionType := result.Attachment.Disposition
	if dispositionType == "none" {
		dispositionType = "attachment"
	}
	disposition := mime.FormatMediaType(dispositionType, map[string]string{"filename": result.Attachment.Filename})
	if disposition == "" {
		writeHTTPProblem(writer, http.StatusConflict, ProblemConflict)
		return
	}
	if disposition == dispositionType+"; filename="+result.Attachment.Filename {
		// The formatter has established that this is a token-only filename.
		// Keep the frozen ordinary-file spelling while leaving every non-token
		// (including hostile Unicode/control input) to mime.FormatMediaType.
		disposition = dispositionType + "; filename=" + strconv.Quote(result.Attachment.Filename)
	}
	writer.Header().Set("Content-Type", mediaType)
	writer.Header().Set("Content-Length", strconv.FormatUint(size, 10))
	if digest != nil {
		writer.Header().Set("Content-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(digest)+":")
	}
	writer.Header().Set("Content-Disposition", disposition)
	writer.WriteHeader(http.StatusOK)
	if _, err := io.CopyN(writer, result.Reader, int64(size)); err != nil {
		logHTTPAttachmentStream("copy", "failed", attachmentStreamErrorClass(err))
		return
	}
	logHTTPAttachmentStream("copy", "completed", "none")
	// CopyN stops exactly at the declared size. The capability reader's final
	// integrity check deliberately runs only when we prove its source is also
	// exhausted, so probe without writing a possible overlong byte.
	var probe [1]byte
	count, err := result.Reader.Read(probe[:])
	if count != 0 {
		logHTTPAttachmentStream("trailing-probe", "failed", "trailing-data")
		return
	}
	if err != io.EOF {
		logHTTPAttachmentStream("trailing-probe", "failed", attachmentStreamErrorClass(err))
		return
	}
	logHTTPAttachmentStream("trailing-probe", "completed", "none")
}

// logHTTPAttachmentStream emits only fixed stream-boundary facts. The route,
// phases, and error classes are deliberately closed vocabulary so reader,
// writer, capability, and provider details never reach the runtime log.
func logHTTPAttachmentStream(phase, outcome, errorClass string) {
	level := slog.LevelDebug
	if outcome == "failed" {
		level = slog.LevelError
	}
	slog.LogAttrs(context.Background(), level, "[DEBUG-sync-node-attachment]",
		slog.String("category", "stream"),
		slog.String("route", "attachment"),
		slog.String("phase", phase),
		slog.String("outcome", outcome),
		slog.String("error_class", errorClass),
	)
}

func attachmentStreamErrorClass(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	default:
		return "stream"
	}
}

func writeHTTPJSONResult[T any](writer http.ResponseWriter, value T, serviceErr error, encode func(T) ([]byte, error)) {
	if serviceErr != nil {
		writeHTTPServiceError(writer, serviceErr)
		return
	}
	raw, err := encode(value)
	if err != nil {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(raw)
}

func writeHTTPServiceError(writer http.ResponseWriter, err error) {
	category := ProblemCategory(err)
	reason := ProblemReasonOf(err)
	status := http.StatusServiceUnavailable
	switch category {
	case ProblemInvalidRequest:
		status = http.StatusBadRequest
		if reason == ReasonProviderMethodUnavailable {
			status = http.StatusForbidden
		}
	case ProblemUnauthorized:
		status = http.StatusForbidden
	case ProblemConflict, ProblemStaleCursor:
		status = http.StatusConflict
	}
	writeHTTPProblemBecause(writer, status, category, reason)
}

func writeHTTPProblem(writer http.ResponseWriter, status int, category NodeSyncProblem) {
	writeHTTPProblemBecause(writer, status, category, "")
}

func writeHTTPProblemBecause(writer http.ResponseWriter, status int, category NodeSyncProblem, reason ProblemReason) {
	writeHTTPProblemValue(writer, status, Problem{Category: category, Reason: reason})
}

func writeHTTPProblemValue(writer http.ResponseWriter, status int, problem Problem) {
	raw, err := EncodeProblemV1(problem)
	if err != nil {
		return
	}
	writer.Header().Set("Content-Type", "application/problem+json")
	writer.WriteHeader(status)
	_, _ = writer.Write(raw)
}

func callHTTPSnapshot(ctx context.Context, service HTTPService, principal sessionauth.Principal, request SnapshotRequest) (SnapshotPage, error) {
	if service == nil {
		return SnapshotPage{}, serviceProblem(ProblemUnavailable)
	}
	return service.Snapshot(ctx, principal, request)
}

func callHTTPDeltas(ctx context.Context, service HTTPService, principal sessionauth.Principal, request DeltaRequest) (DeltaPage, error) {
	if service == nil {
		return DeltaPage{}, serviceProblem(ProblemUnavailable)
	}
	return service.Deltas(ctx, principal, request)
}

func callHTTPMessage(ctx context.Context, service HTTPService, principal sessionauth.Principal, request MessageRequest) (*MessageResult, error) {
	if service == nil {
		return nil, serviceProblem(ProblemUnavailable)
	}
	return service.Message(ctx, principal, request)
}

func callHTTPAttachment(ctx context.Context, service HTTPService, principal sessionauth.Principal, request AttachmentRequest) (*AttachmentOpenResult, error) {
	if service == nil {
		return nil, serviceProblem(ProblemUnavailable)
	}
	return service.OpenAttachment(ctx, principal, request)
}

func callHTTPMutation(ctx context.Context, service HTTPService, principal sessionauth.Principal, request MutationRequest) (MutationResult, error) {
	if service == nil {
		return MutationResult{}, serviceProblem(ProblemUnavailable)
	}
	return service.ApplyMutation(ctx, principal, request)
}

func callHTTPGoogleProvision(ctx context.Context, service HTTPService, principal sessionauth.Principal, request GoogleProvisionRequest) (GoogleProvisionResult, error) {
	if service == nil {
		return GoogleProvisionResult{}, serviceProblem(ProblemUnavailable)
	}
	return service.ConfigureGoogleAccount(ctx, principal, request)
}

func callHTTPAssignments(ctx context.Context, service HTTPService, principal sessionauth.Principal, request MailboxAssignmentsRequest) (MailboxAssignmentsResult, error) {
	if service == nil {
		return MailboxAssignmentsResult{}, serviceProblem(ProblemUnavailable)
	}
	return service.AssignMailbox(ctx, principal, request)
}

func callHTTPReadAssignments(ctx context.Context, service HTTPService, principal sessionauth.Principal) (MailboxAssignmentsResult, error) {
	if service == nil {
		return MailboxAssignmentsResult{}, serviceProblem(ProblemUnavailable)
	}
	return service.ReadMailboxAssignments(ctx, principal)
}

func callHTTPStatus(ctx context.Context, service HTTPService, principal sessionauth.Principal) (StatusResult, error) {
	if service == nil {
		return StatusResult{}, serviceProblem(ProblemUnavailable)
	}
	return service.Status(ctx, principal, StatusRequest{})
}

func callHTTPBackup(ctx context.Context, service HTTPService, principal sessionauth.Principal, request BackupRequest) (BackupOperationResult, error) {
	if service == nil {
		return BackupOperationResult{}, serviceProblem(ProblemUnavailable)
	}
	return service.Backup(ctx, principal, request)
}

func callHTTPErase(ctx context.Context, service HTTPService, principal sessionauth.Principal, request EraseRequest) (EraseOperationResult, error) {
	if service == nil {
		return EraseOperationResult{}, serviceProblem(ProblemUnavailable)
	}
	return service.Erase(ctx, principal, request)
}
