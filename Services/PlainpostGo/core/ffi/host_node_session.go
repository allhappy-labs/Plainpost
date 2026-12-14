package ffi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
)

// The NodeSession host port (P6-a; phase 6 plan, decision 3). The core's Node client speaks HTTPS itself;
// the host keeps custody of the device key (Secure Enclave) and the session's ThisDeviceOnly Keychain record
// (the next sequence, the pending request, the retained mutation, the client binding and the custody
// lease). Each custody step is one host request, answered by Swift's CoreNodeSessionHost. Nothing in the
// core calls these yet: P6-t's lane will, through hostNodeSession. DebugNodeHost drives them from tests.

// nodeSessionRefused is a NodeSession custody refusal: the host changed nothing.
type nodeSessionRefused struct{ refusal api.NodeSessionRefusal }

func (e nodeSessionRefused) Error() string {
	return "the host refused the custody step: " + string(e.refusal)
}

// hostNodeSession is the core's side of the port: one method per host request, each checking the
// host's answer the way the lane relies on it.
type hostNodeSession struct{ c *core }

// nodeSessionCheck is NodeSessionCheck's answer for an admitted session.
type nodeSessionCheck struct {
	Binding    string
	Endpoint   *url.URL
	ClientID   string
	NodeID     string
	TrustEpoch uint64
}

// nodeSessionPrepared is a signed, reserved request.
type nodeSessionPrepared struct {
	SignedRequest       string
	SignedRequestDigest []byte
	Sequence            uint64
	IssuedAt            string
	RequestDigest       []byte
	NewlyReserved       bool
}

// nodeSessionHeld is a pending request or retained mutation; Body is nil when it didn't survive.
type nodeSessionHeld struct {
	Sequence      uint64
	IssuedAt      string
	RequestDigest []byte
	Method        string
	Path          string
	Body          []byte
}

func (s hostNodeSession) ask(ctx context.Context, request api.HostRequest) (api.HostResult, error) {
	response, err := s.c.askHostContext(ctx, request)
	if err != nil {
		return api.HostResult{}, err
	}
	// askHostContext checked that the result is the request's kind.
	if err := checkNodeHostResult(request, *response.Result); err != nil {
		return api.HostResult{}, err
	}
	return *response.Result, nil
}

func (s hostNodeSession) Check(ctx context.Context, nodeAccountID string) (nodeSessionCheck, error) {
	result, err := s.ask(ctx, api.HostRequest{HostNodeSessionCheck: &api.HostNodeSessionCheck{NodeAccountID: nodeAccountID}})
	if err != nil {
		return nodeSessionCheck{}, err
	}
	r := result.HostNodeSessionCheckResult
	if r.Refusal != nil {
		return nodeSessionCheck{}, nodeSessionRefused{*r.Refusal}
	}
	endpoint, _ := url.Parse(*r.Endpoint)
	epoch, _ := strconv.ParseUint(*r.TrustEpoch, 10, 64)
	return nodeSessionCheck{Binding: *r.Binding, Endpoint: endpoint, ClientID: *r.ClientID, NodeID: *r.NodeID, TrustEpoch: epoch}, nil
}

// BindClient answers whether the record restarted at sequence 1 for clientID.
func (s hostNodeSession) BindClient(ctx context.Context, nodeAccountID, clientID string) (bool, error) {
	result, err := s.ask(ctx, api.HostRequest{HostNodeSessionBindClient: &api.HostNodeSessionBindClient{NodeAccountID: nodeAccountID, ClientID: clientID}})
	if err != nil {
		return false, err
	}
	if r := result.HostNodeSessionBindClientResult; r.Refusal != nil {
		return false, nodeSessionRefused{*r.Refusal}
	}
	return result.HostNodeSessionBindClientResult.Reset, nil
}

func (s hostNodeSession) Prepare(ctx context.Context, nodeAccountID string, method api.HostNodeSessionPrepareMethod, path string, body []byte, issuedAt time.Time) (nodeSessionPrepared, error) {
	result, err := s.ask(ctx, api.HostRequest{HostNodeSessionPrepare: &api.HostNodeSessionPrepare{
		NodeAccountID: nodeAccountID, Method: method, Path: path,
		Body: base64.StdEncoding.EncodeToString(body), IssuedAt: nodeSessionTimestamp(issuedAt),
	}})
	if err != nil {
		return nodeSessionPrepared{}, err
	}
	r := result.HostNodeSessionPrepareResult
	if r.Refusal != nil {
		return nodeSessionPrepared{}, nodeSessionRefused{*r.Refusal}
	}
	p := r.Prepared
	sequence, _ := parseNodeSequence(p.Reservation.Sequence)
	signedDigest, _ := decodeNodeDigest(p.SignedRequestDigest)
	requestDigest, _ := decodeNodeDigest(p.Reservation.RequestDigest)
	return nodeSessionPrepared{
		SignedRequest: p.SignedRequest, SignedRequestDigest: signedDigest, Sequence: sequence,
		IssuedAt: p.Reservation.IssuedAt, RequestDigest: requestDigest, NewlyReserved: p.NewlyReserved,
	}, nil
}

// Settle settles the pending reservation (nil only for clearRetained).
func (s hostNodeSession) Settle(ctx context.Context, nodeAccountID string, reservation *api.NodeSessionReservationRef, outcome api.NodeSessionOutcome) (api.HostNodeSessionSettleResult, error) {
	result, err := s.ask(ctx, api.HostRequest{HostNodeSessionSettle: &api.HostNodeSessionSettle{NodeAccountID: nodeAccountID, Reservation: reservation, Outcome: outcome}})
	if err != nil {
		return api.HostNodeSessionSettleResult{}, err
	}
	r := *result.HostNodeSessionSettleResult
	if r.Refusal != nil {
		return api.HostNodeSessionSettleResult{}, nodeSessionRefused{*r.Refusal}
	}
	return r, nil
}

// Pending answers the pending request and the retained mutation (each nil when absent).
func (s hostNodeSession) Pending(ctx context.Context, nodeAccountID string) (pending, retained *nodeSessionHeld, err error) {
	result, err := s.ask(ctx, api.HostRequest{HostNodeSessionPending: &api.HostNodeSessionPending{NodeAccountID: nodeAccountID}})
	if err != nil {
		return nil, nil, err
	}
	r := result.HostNodeSessionPendingResult
	if r.Refusal != nil {
		return nil, nil, nodeSessionRefused{*r.Refusal}
	}
	return heldRequest(r.Pending), heldRequest(r.RetainedMutation), nil
}

// SignOperation answers the canonical signed node-sync.operation.v2 of operation (the variant's canonical JSON),
// signed for actor.
func (s hostNodeSession) SignOperation(ctx context.Context, nodeAccountID, logicalMailboxID string, authorityEpoch uint64, idempotencyKey string, issuedAt time.Time, actor activity.OperationActor, operation []byte) ([]byte, error) {
	result, err := s.ask(ctx, api.HostRequest{HostNodeSessionSignOperation: &api.HostNodeSessionSignOperation{
		Actor:         nodeOperationActor(actor),
		NodeAccountID: nodeAccountID, LogicalMailboxID: logicalMailboxID, AuthorityEpoch: strconv.FormatUint(authorityEpoch, 10),
		IdempotencyKey: idempotencyKey, IssuedAt: nodeSessionTimestamp(issuedAt), Operation: base64.StdEncoding.EncodeToString(operation),
	}})
	if err != nil {
		return nil, err
	}
	r := result.HostNodeSessionSignOperationResult
	if r.Refusal != nil {
		return nil, nodeSessionRefused{*r.Refusal}
	}
	signed, _ := base64.StdEncoding.DecodeString(*r.SignedOperation)
	return signed, nil
}

// nodeOperationActor is actor as the sign request carries it.
func nodeOperationActor(actor activity.OperationActor) api.NodeOperationActor {
	value := api.NodeOperationActor{Origin: api.NodeOperationActorOrigin(actor.Origin)}
	if actor.RunID != "" {
		value.RunID = &actor.RunID
	}
	if actor.Surface != "" {
		value.Surface = &actor.Surface
	}
	return value
}

// operationActorOf is the sign request's actor, back.
func operationActorOf(value api.NodeOperationActor) activity.OperationActor {
	actor := activity.OperationActor{Origin: activity.Origin(value.Origin)}
	if value.RunID != nil {
		actor.RunID = *value.RunID
	}
	if value.Surface != nil {
		actor.Surface = *value.Surface
	}
	return actor
}

// Lease answers the lease ID when granted, else who holds it.
func (s hostNodeSession) Lease(ctx context.Context, nodeAccountID string, holder api.NodeSessionLeaseHolder) (leaseID string, heldBy api.NodeSessionLeaseHolder, err error) {
	result, err := s.ask(ctx, api.HostRequest{HostNodeSessionLease: &api.HostNodeSessionLease{NodeAccountID: nodeAccountID, Holder: holder}})
	if err != nil {
		return "", "", err
	}
	r := result.HostNodeSessionLeaseResult
	switch {
	case r.Refusal != nil:
		return "", "", nodeSessionRefused{*r.Refusal}
	case r.Granted:
		return *r.LeaseID, "", nil
	default:
		return "", *r.HeldBy, nil
	}
}

func (s hostNodeSession) Release(ctx context.Context, nodeAccountID, leaseID string) (bool, error) {
	result, err := s.ask(ctx, api.HostRequest{HostNodeSessionRelease: &api.HostNodeSessionRelease{NodeAccountID: nodeAccountID, LeaseID: leaseID}})
	if err != nil {
		return false, err
	}
	return result.HostNodeSessionReleaseResult.Released, nil
}

func heldRequest(held *api.NodeSessionHeldRequest) *nodeSessionHeld {
	if held == nil {
		return nil
	}
	sequence, _ := parseNodeSequence(held.Sequence)
	digest, _ := decodeNodeDigest(held.RequestDigest)
	out := &nodeSessionHeld{Sequence: sequence, IssuedAt: held.IssuedAt, RequestDigest: digest}
	if held.Method != nil {
		out.Method = string(*held.Method)
	}
	if held.Path != nil {
		out.Path = *held.Path
	}
	if held.Body != nil {
		out.Body, _ = base64.StdEncoding.DecodeString(*held.Body)
	}
	return out
}

// nodeSessionTimestamp is the transcript's issuedAt: UTC, whole seconds.
func nodeSessionTimestamp(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z")
}

func parseNodeSequence(text string) (uint64, bool) {
	value, err := strconv.ParseUint(text, 10, 64)
	return value, err == nil && value > 0 && strconv.FormatUint(value, 10) == text
}

func decodeNodeDigest(text string) ([]byte, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(text)
	return raw, err == nil && len(raw) == sha256.Size && base64.RawURLEncoding.EncodeToString(raw) == text
}

func validNodeTimestamp(text string) bool {
	parsed, err := time.Parse("2006-01-02T15:04:05Z", text)
	return err == nil && nodeSessionTimestamp(parsed) == text
}

func validNodeBody(text string, limit int) bool {
	raw, err := base64.StdEncoding.DecodeString(text)
	return err == nil && len(raw) <= limit
}

// nodeSessionMaxBodyBytes is sessionauth's request body ceiling (node-session-v1 requestBodyLimit, 1 MiB).
const nodeSessionMaxBodyBytes = 1 << 20

func refusalIs(refusal *api.NodeSessionRefusal, allowed ...api.NodeSessionRefusal) bool {
	for _, value := range allowed {
		if *refusal == value {
			return true
		}
	}
	return false
}

func badHostAnswer(kind, format string, args ...any) error {
	return coreErr{api.CoreErrorCodeHostFailed, "the host's " + kind + " " + fmt.Sprintf(format, args...)}
}

// checkNodeHostResult checks a Node host answer beyond its shape: what the lane relies on. A refusal
// carries nothing else and is one of the step's refusals.
func checkNodeHostResult(request api.HostRequest, result api.HostResult) error {
	switch {
	case request.HostNodeSessionCheck != nil:
		r := result.HostNodeSessionCheckResult
		const kind = "NodeSessionCheckResult"
		if r.Admission == api.HostNodeSessionCheckResultAdmissionRefused {
			if r.Refusal == nil || !refusalIs(r.Refusal, api.NodeSessionRefusalNoSession, api.NodeSessionRefusalNotAdmitted) ||
				r.Binding != nil || r.Endpoint != nil || r.ClientID != nil || r.NodeID != nil || r.TrustEpoch != nil {
				return badHostAnswer(kind, "refused without a noSession/notAdmitted refusal alone")
			}
			return nil
		}
		if r.Admission != api.HostNodeSessionCheckResultAdmissionReadWrite || r.Refusal != nil ||
			r.Binding == nil || r.Endpoint == nil || r.ClientID == nil || r.NodeID == nil || r.TrustEpoch == nil {
			return badHostAnswer(kind, "admits without its binding, endpoint, clientID, nodeID and trustEpoch")
		}
		if *r.Binding == "" || *r.ClientID == "" || *r.NodeID == "" {
			return badHostAnswer(kind, "admits with an empty binding, clientID or nodeID")
		}
		if _, ok := parseNodeSequence(*r.TrustEpoch); !ok {
			return badHostAnswer(kind, "trustEpoch isn't a positive decimal")
		}
		endpoint, err := url.Parse(*r.Endpoint)
		if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.Port() == "" ||
			endpoint.User != nil || (endpoint.Path != "" && endpoint.Path != "/") || endpoint.RawQuery != "" || endpoint.Fragment != "" {
			return badHostAnswer(kind, "endpoint isn't https://host:port")
		}
	case request.HostNodeSessionBindClient != nil:
		r := result.HostNodeSessionBindClientResult
		if r.Refusal != nil && (r.Reset || !refusalIs(r.Refusal, api.NodeSessionRefusalNoSession, api.NodeSessionRefusalClientMismatch)) {
			return badHostAnswer("NodeSessionBindClientResult", "refuses with %s", *r.Refusal)
		}
	case request.HostNodeSessionPrepare != nil:
		r := result.HostNodeSessionPrepareResult
		const kind = "NodeSessionPrepareResult"
		if (r.Prepared == nil) == (r.Refusal == nil) {
			return badHostAnswer(kind, "has not exactly one of prepared and refusal")
		}
		if r.Refusal != nil {
			if !refusalIs(r.Refusal, api.NodeSessionRefusalNoSession, api.NodeSessionRefusalNotAdmitted, api.NodeSessionRefusalLaneSuspended,
				api.NodeSessionRefusalTerminal, api.NodeSessionRefusalPendingMismatch, api.NodeSessionRefusalInvalidRequest) {
				return badHostAnswer(kind, "refuses with %s", *r.Refusal)
			}
			return nil
		}
		p := r.Prepared
		if _, ok := parseNodeSequence(p.Reservation.Sequence); !ok {
			return badHostAnswer(kind, "reservation sequence isn't a positive decimal")
		}
		if _, ok := decodeNodeDigest(p.Reservation.RequestDigest); !ok || !validNodeTimestamp(p.Reservation.IssuedAt) {
			return badHostAnswer(kind, "reservation has no request digest or issuedAt")
		}
		if p.NewlyReserved && p.Reservation.IssuedAt != request.HostNodeSessionPrepare.IssuedAt {
			return badHostAnswer(kind, "newly reserved at another issuedAt")
		}
		digest, ok := decodeNodeDigest(p.SignedRequestDigest)
		sum := sha256.Sum256([]byte(p.SignedRequest))
		if !ok || p.SignedRequest == "" || len(p.SignedRequest) > api.NodeSessionPreparedSignedRequestMaxLength || string(digest) != string(sum[:]) {
			return badHostAnswer(kind, "signedRequestDigest isn't the SHA-256 of signedRequest")
		}
	case request.HostNodeSessionSettle != nil:
		r := result.HostNodeSessionSettleResult
		if r.Refusal != nil && (r.FastForwarded || r.Terminal || !refusalIs(r.Refusal, api.NodeSessionRefusalNoSession,
			api.NodeSessionRefusalReservationMismatch, api.NodeSessionRefusalInvalidRequest, api.NodeSessionRefusalTerminal)) {
			return badHostAnswer("NodeSessionSettleResult", "refuses with %s", *r.Refusal)
		}
		if r.FastForwarded && request.HostNodeSessionSettle.Outcome.Kind != api.NodeSessionOutcomeKindFastForward {
			return badHostAnswer("NodeSessionSettleResult", "fast-forwarded on a %s", request.HostNodeSessionSettle.Outcome.Kind)
		}
		// Only a commit can use the last sequence; a terminal outcome that wasn't refused did.
		switch outcome := request.HostNodeSessionSettle.Outcome.Kind; {
		case r.Refusal == nil && outcome == api.NodeSessionOutcomeKindTerminal && !r.Terminal:
			return badHostAnswer("NodeSessionSettleResult", "settles terminal without answering terminal")
		case r.Terminal && outcome != api.NodeSessionOutcomeKindTerminal && outcome != api.NodeSessionOutcomeKindCommit &&
			outcome != api.NodeSessionOutcomeKindAbandonLostBody:
			return badHostAnswer("NodeSessionSettleResult", "answers terminal on a %s", outcome)
		}
	case request.HostNodeSessionPending != nil:
		r := result.HostNodeSessionPendingResult
		const kind = "NodeSessionPendingResult"
		if r.Refusal != nil {
			if r.Pending != nil || r.RetainedMutation != nil || !refusalIs(r.Refusal, api.NodeSessionRefusalNoSession) {
				return badHostAnswer(kind, "refuses with %s", *r.Refusal)
			}
			return nil
		}
		for _, held := range []*api.NodeSessionHeldRequest{r.Pending, r.RetainedMutation} {
			if held == nil {
				continue
			}
			_, sequenceOK := parseNodeSequence(held.Sequence)
			_, digestOK := decodeNodeDigest(held.RequestDigest)
			if !sequenceOK || !digestOK || !validNodeTimestamp(held.IssuedAt) || (held.Method == nil) != (held.Path == nil) ||
				(held.Body != nil && !validNodeBody(*held.Body, nodeSessionMaxBodyBytes)) {
				return badHostAnswer(kind, "holds a request without its sequence, digest, issuedAt, route or a valid body")
			}
		}
		if m := r.RetainedMutation; m != nil && (m.Method == nil || *m.Method != api.NodeSessionHeldRequestMethodPOST ||
			*m.Path != "/v1/mutations" || m.Body == nil) {
			return badHostAnswer(kind, "retains a mutation that isn't a POST /v1/mutations body")
		}
	case request.HostNodeSessionSignOperation != nil:
		r := result.HostNodeSessionSignOperationResult
		const kind = "NodeSessionSignOperationResult"
		if (r.SignedOperation == nil) == (r.Refusal == nil) {
			return badHostAnswer(kind, "has not exactly one of signedOperation and refusal")
		}
		if r.Refusal != nil && !refusalIs(r.Refusal, api.NodeSessionRefusalNoSession, api.NodeSessionRefusalNotAdmitted, api.NodeSessionRefusalInvalidRequest) {
			return badHostAnswer(kind, "refuses with %s", *r.Refusal)
		}
		if r.SignedOperation != nil && (*r.SignedOperation == "" || !validNodeBody(*r.SignedOperation, nodeSessionMaxBodyBytes)) {
			return badHostAnswer(kind, "signedOperation isn't base64")
		}
	case request.HostNodeSessionLease != nil:
		r := result.HostNodeSessionLeaseResult
		const kind = "NodeSessionLeaseResult"
		switch {
		case r.Refusal != nil:
			if r.Granted || r.LeaseID != nil || r.HeldBy != nil || !refusalIs(r.Refusal, api.NodeSessionRefusalNoSession) {
				return badHostAnswer(kind, "refuses with %s", *r.Refusal)
			}
		case r.Granted:
			if r.LeaseID == nil || *r.LeaseID == "" || r.HeldBy != nil {
				return badHostAnswer(kind, "grants without a leaseID alone")
			}
		default:
			if r.LeaseID != nil || r.HeldBy == nil {
				return badHostAnswer(kind, "refuses the lease without naming its holder")
			}
		}
	}
	return nil
}

// checkNodeHostRequest checks DebugNodeHost's request: a Node host kind within its schema bounds.
func checkNodeHostRequest(request api.HostRequest) error {
	text := func(name, value string, max int) error {
		if value == "" || len([]rune(value)) > max {
			return fmt.Errorf("%s must be 1…%d characters", name, max)
		}
		return nil
	}
	switch {
	case request.HostNodeSessionCheck != nil:
		return text("nodeAccountID", request.HostNodeSessionCheck.NodeAccountID, api.HostNodeSessionCheckNodeAccountIDMaxLength)
	case request.HostNodeSessionBindClient != nil:
		r := request.HostNodeSessionBindClient
		if err := text("nodeAccountID", r.NodeAccountID, api.HostNodeSessionBindClientNodeAccountIDMaxLength); err != nil {
			return err
		}
		return text("clientID", r.ClientID, api.HostNodeSessionBindClientClientIDMaxLength)
	case request.HostNodeSessionPrepare != nil:
		r := request.HostNodeSessionPrepare
		if err := text("nodeAccountID", r.NodeAccountID, api.HostNodeSessionPrepareNodeAccountIDMaxLength); err != nil {
			return err
		}
		if err := text("path", r.Path, api.HostNodeSessionPreparePathMaxLength); err != nil {
			return err
		}
		if !validNodeBody(r.Body, nodeSessionMaxBodyBytes) {
			return fmt.Errorf("body must be standard base64 of at most %d bytes", nodeSessionMaxBodyBytes)
		}
		if !validNodeTimestamp(r.IssuedAt) {
			return fmt.Errorf("issuedAt must be a UTC whole-second timestamp")
		}
	case request.HostNodeSessionSettle != nil:
		r := request.HostNodeSessionSettle
		if err := text("nodeAccountID", r.NodeAccountID, api.HostNodeSessionSettleNodeAccountIDMaxLength); err != nil {
			return err
		}
		if res := r.Reservation; res != nil {
			if _, ok := parseNodeSequence(res.Sequence); !ok {
				return fmt.Errorf("reservation.sequence must be a positive decimal")
			}
			if _, ok := decodeNodeDigest(res.RequestDigest); !ok {
				return fmt.Errorf("reservation.requestDigest must be a base64url SHA-256")
			}
		}
		if s := r.Outcome.NodeLastSequence; s != nil {
			if _, ok := parseNodeSequence(*s); !ok {
				return fmt.Errorf("outcome.nodeLastSequence must be a positive decimal")
			}
		}
	case request.HostNodeSessionPending != nil:
		return text("nodeAccountID", request.HostNodeSessionPending.NodeAccountID, api.HostNodeSessionPendingNodeAccountIDMaxLength)
	case request.HostNodeSessionSignOperation != nil:
		r := request.HostNodeSessionSignOperation
		if err := text("nodeAccountID", r.NodeAccountID, api.HostNodeSessionSignOperationNodeAccountIDMaxLength); err != nil {
			return err
		}
		if err := text("idempotencyKey", r.IdempotencyKey, api.HostNodeSessionSignOperationIdempotencyKeyMaxLength); err != nil {
			return err
		}
		if _, ok := decodeNodeDigest(r.LogicalMailboxID); !ok {
			return fmt.Errorf("logicalMailboxID must be a base64url 32-byte ID")
		}
		if _, ok := parseNodeSequence(r.AuthorityEpoch); !ok {
			return fmt.Errorf("authorityEpoch must be a positive decimal")
		}
		if !validNodeTimestamp(r.IssuedAt) {
			return fmt.Errorf("issuedAt must be a UTC whole-second timestamp")
		}
		if operationActorOf(r.Actor).Validate() != nil {
			return fmt.Errorf("actor must name an origin, with a run exactly for agent")
		}
		if !validNodeBody(r.Operation, nodeSessionMaxBodyBytes) {
			return fmt.Errorf("operation must be standard base64")
		}
	case request.HostNodeSessionLease != nil:
		return text("nodeAccountID", request.HostNodeSessionLease.NodeAccountID, api.HostNodeSessionLeaseNodeAccountIDMaxLength)
	case request.HostNodeSessionRelease != nil:
		r := request.HostNodeSessionRelease
		if err := text("nodeAccountID", r.NodeAccountID, api.HostNodeSessionReleaseNodeAccountIDMaxLength); err != nil {
			return err
		}
		return text("leaseID", r.LeaseID, api.HostNodeSessionReleaseLeaseIDMaxLength)
	default:
		return fmt.Errorf("DebugNodeHost takes a NodeSession* host request")
	}
	return nil
}

func init() {
	registerHostRequest(hostRequestSpec{Kind: api.HostNodeSessionCheckKind,
		Has:       func(r api.HostRequest) bool { return r.HostNodeSessionCheck != nil },
		HasResult: func(r api.HostResult) bool { return r.HostNodeSessionCheckResult != nil },
	})
	registerHostRequest(hostRequestSpec{Kind: api.HostNodeSessionBindClientKind,
		Has:       func(r api.HostRequest) bool { return r.HostNodeSessionBindClient != nil },
		HasResult: func(r api.HostResult) bool { return r.HostNodeSessionBindClientResult != nil },
	})
	registerHostRequest(hostRequestSpec{Kind: api.HostNodeSessionPrepareKind,
		Has:       func(r api.HostRequest) bool { return r.HostNodeSessionPrepare != nil },
		HasResult: func(r api.HostResult) bool { return r.HostNodeSessionPrepareResult != nil },
	})
	registerHostRequest(hostRequestSpec{Kind: api.HostNodeSessionSettleKind,
		Has:       func(r api.HostRequest) bool { return r.HostNodeSessionSettle != nil },
		HasResult: func(r api.HostResult) bool { return r.HostNodeSessionSettleResult != nil },
	})
	registerHostRequest(hostRequestSpec{Kind: api.HostNodeSessionPendingKind,
		Has:       func(r api.HostRequest) bool { return r.HostNodeSessionPending != nil },
		HasResult: func(r api.HostResult) bool { return r.HostNodeSessionPendingResult != nil },
	})
	registerHostRequest(hostRequestSpec{Kind: api.HostNodeSessionSignOperationKind,
		Has:       func(r api.HostRequest) bool { return r.HostNodeSessionSignOperation != nil },
		HasResult: func(r api.HostResult) bool { return r.HostNodeSessionSignOperationResult != nil },
	})
	registerHostRequest(hostRequestSpec{Kind: api.HostNodeSessionLeaseKind,
		Has:       func(r api.HostRequest) bool { return r.HostNodeSessionLease != nil },
		HasResult: func(r api.HostResult) bool { return r.HostNodeSessionLeaseResult != nil },
	})
	registerHostRequest(hostRequestSpec{Kind: api.HostNodeSessionReleaseKind,
		Has:       func(r api.HostRequest) bool { return r.HostNodeSessionRelease != nil },
		HasResult: func(r api.HostResult) bool { return r.HostNodeSessionReleaseResult != nil },
	})
	registerSubmit(submitSpec{Kind: api.DebugNodeHostKind, Has: func(r api.Request) bool { return r.DebugNodeHost != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if !submitted {
				return errorResponse(api.CoreErrorCodeUnsupportedRequest, "a host round trip is submit only: pp_core_call never waits on the host")
			}
			if c.config.Role != api.CoreRoleWriter {
				return errorResponse(api.CoreErrorCodeForbidden, "the Node host ports serve the writer core's Node client")
			}
			hostRequest := request.DebugNodeHost.Request
			if err := checkNodeHostRequest(hostRequest); err != nil {
				return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
			}
			result, err := hostNodeSession{c}.ask(ctx, hostRequest)
			if err != nil {
				return errorResponseFrom(err)
			}
			return okResponse(api.Result{DebugNodeHostResult: &api.DebugNodeHostResult{Result: result}})
		},
	})
}
