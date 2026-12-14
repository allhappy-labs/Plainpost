package clientapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// Conversation objects (conversation-objects-v1; the conversation-state design, §3.3):
// POST /v1/conversation-objects/changes pages one scope's records (act mail.read), POST
// /v1/conversation-objects/write stores one put or delete (act mail.change). The policy point
// decides the act before the route runs; the service's scope check (convobject) decides which
// objects: an owner-only object is its person's alone, a scope-visible one every person's of
// the tenant, and a person writes only objects they or the team own.
const (
	conversationObjectChangesPath = "/v1/conversation-objects/changes"
	conversationObjectWritePath   = "/v1/conversation-objects/write"
)

// ConversationObjectsCapability is the /v1/capabilities string of these routes.
const ConversationObjectsCapability = convobject.Capability

// ConversationObjectConflictError is the service's answer to a write that lost a
// compare-and-set. It reads as a conflict problem to anything that only knows problems; the
// HTTP route writes its convobjects.Conflict body instead.
type ConversationObjectConflictError struct {
	Conflict convobjects.Conflict
}

func (e *ConversationObjectConflictError) Error() string { return "conversation object conflict" }

func (e *ConversationObjectConflictError) Unwrap() error { return serviceProblem(ProblemConflict) }

// ConversationObjectService is optional on HTTPService; without it both routes answer
// unavailable.
type ConversationObjectService interface {
	ConversationObjectChanges(context.Context, sessionauth.Principal, convobjects.ChangesRequest) (convobjects.ChangesResult, error)
	WriteConversationObject(context.Context, sessionauth.Principal, convobjects.WriteRequest) (convobjects.WriteResult, error)
}

// ConversationObjectChanges is one scope's changes page for the principal's person.
func (service *Service) ConversationObjectChanges(ctx context.Context, principal sessionauth.Principal, request convobjects.ChangesRequest) (convobjects.ChangesResult, error) {
	objects, asker, err := service.requireConversationObjects(ctx, principal)
	if err != nil {
		return convobjects.ChangesResult{}, err
	}
	result, err := objects.Changes(ctx, asker, request)
	if err != nil {
		return convobjects.ChangesResult{}, mapConversationObjectError(err)
	}
	return result, nil
}

// WriteConversationObject stores one write for the principal's person.
func (service *Service) WriteConversationObject(ctx context.Context, principal sessionauth.Principal, request convobjects.WriteRequest) (convobjects.WriteResult, error) {
	objects, asker, err := service.requireConversationObjects(ctx, principal)
	if err != nil {
		return convobjects.WriteResult{}, err
	}
	result, err := objects.Write(ctx, asker, request)
	var stale *convobject.RevisionConflict
	if errors.As(err, &stale) {
		return convobjects.WriteResult{}, &ConversationObjectConflictError{Conflict: convobjects.Conflict{Current: stale.Current}}
	}
	if err != nil {
		return convobjects.WriteResult{}, mapConversationObjectError(err)
	}
	return result, nil
}

// requireConversationObjects admits only the current trust epoch, as user records do: a
// removed device's still-valid session can neither read nor write. A principal without a
// person (no trust v2 record) is unauthorized.
func (service *Service) requireConversationObjects(ctx context.Context, principal sessionauth.Principal) (convobject.Service, convobject.Asker, error) {
	if err := validatePrincipal(principal); err != nil {
		return convobject.Service{}, convobject.Asker{}, err
	}
	if service == nil || service.conversationObjects == nil || service.currentAuthority == nil {
		return convobject.Service{}, convobject.Asker{}, serviceProblem(ProblemUnavailable)
	}
	if err := service.requireCurrentPolicyAuthority(ctx, principal); err != nil {
		return convobject.Service{}, convobject.Asker{}, err
	}
	asker, err := convobject.AskerOf(principal)
	if err != nil {
		return convobject.Service{}, convobject.Asker{}, mapConversationObjectError(err)
	}
	return convobject.Service{Store: service.conversationObjects, Now: service.now}, asker, nil
}

func mapConversationObjectError(err error) error {
	switch {
	case errors.Is(err, convobject.ErrUnauthorized):
		return serviceProblem(ProblemUnauthorized)
	case errors.Is(err, convobject.ErrInvalid):
		return serviceProblem(ProblemInvalidRequest)
	case errors.Is(err, convobject.ErrOperationConflict):
		return serviceProblem(ProblemConflict)
	case errors.Is(err, convobject.ErrStaleCursor):
		return serviceProblem(ProblemStaleCursor)
	default:
		return serviceProblem(ProblemUnavailable)
	}
}

func encodeJSONMarshaler[T interface{ MarshalJSON() ([]byte, error) }](value T) ([]byte, error) {
	return value.MarshalJSON()
}

// serveConversationObjectsHTTP serves both routes once the dispatch checked the method (POST):
// a JSON body, ordinary admission.
func serveConversationObjectsHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal) {
	if !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	service, ok := dependencies.Service.(ConversationObjectService)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	raw, ok := readHTTPJSON(writer, request)
	if !ok {
		return
	}
	if request.URL.Path == conversationObjectChangesPath {
		value, err := convobjects.DecodeChangesRequest(raw)
		if err != nil {
			writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
			return
		}
		result, err := service.ConversationObjectChanges(request.Context(), principal, value)
		writeHTTPJSONResult(writer, result, err, encodeJSONMarshaler[convobjects.ChangesResult])
		return
	}
	value, err := convobjects.DecodeWriteRequest(raw)
	if err != nil {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return
	}
	result, err := service.WriteConversationObject(request.Context(), principal, value)
	var stale *ConversationObjectConflictError
	if errors.As(err, &stale) {
		body, encodeErr := stale.Conflict.MarshalJSON()
		if encodeErr != nil {
			writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusConflict)
		_, _ = writer.Write(body)
		return
	}
	writeHTTPJSONResult(writer, result, err, encodeJSONMarshaler[convobjects.WriteResult])
}

var _ ConversationObjectService = (*Service)(nil)
