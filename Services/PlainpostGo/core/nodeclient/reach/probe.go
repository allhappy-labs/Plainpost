package reach

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
)

// Sessions opens the session the supervisor probes. Production: the device's trusted Node lane and one of its
// accounts' sessions (the Swift broker's client()); the host's P6-h0 facade supplies it.
type Sessions interface {
	// ProbeSession opens (or reuses) the session and names the Node it answers for. An error refusing admission
	// (custody's notAdmitted or noSession, or nodeclient.ErrAuthenticationRejected) reads as unauthorized; any
	// other error is an unhealthy probe.
	ProbeSession(ctx context.Context) (nodeID string, session nodeclient.Session, err error)
}

// probeOutcome is NodeReachabilitySupervisor.ProbeOutcome.
type probeOutcome uint8

const (
	probeHealthy probeOutcome = iota
	probeUnhealthy
	probeTimedOut
	probeUnauthorized
	probeUpdateRequired
	// probeClockWrong: the Node refused the probe's signature and its Date says the device clock is off
	// (nodeclient.ErrClockSkew): a reconnect can't help, a corrected clock can (ENG-4).
	probeClockWrong
	// probeAppUpdateRequired: the Node serves no client at this app's protocol level (the version handshake's
	// client_update_required), or an answer from a Node above this core's level failed to decode: neither a reconnect
	// nor a wait can help, an updated Plainpost can (issue #22). Never unhealthy, so the accounts never fall back to
	// Direct over it.
	probeAppUpdateRequired
)

func (o probeOutcome) String() string {
	switch o {
	case probeHealthy:
		return "healthy"
	case probeUnhealthy:
		return "unhealthy"
	case probeTimedOut:
		return "timedOut"
	case probeUnauthorized:
		return "unauthorized"
	case probeClockWrong:
		return "clockWrong"
	case probeAppUpdateRequired:
		return "appUpdateRequired"
	default:
		return "updateRequired"
	}
}

// probeResult is one probe's answer. confirmed: this probe read the Node's mail-mode capabilities (the only thing
// that records compatibility).
type probeResult struct {
	outcome   probeOutcome
	nodeID    string
	confirmed bool
}

// The node-sync answers a probe reads (clientapi's kinds), and the version handshake's refusal reason.
const (
	clientUpdateRequired = "client_update_required"

	statusResultKind     = "node-sync.status-result.v1"
	mailCapabilitiesKind = "node-sync.mail-capabilities.v1"
)

// performProbe is NodeReachabilitySupervisor.performProbe: a status read and, until the Node's mail mode was
// confirmed (compatible names the Node it was confirmed for), a mail-capabilities read. Only the Node's own
// capabilities answer confirms mail mode: a transport failure, a refusal or an undecodable answer confirms nothing
// and is unhealthy; a 404 is a Node before mail mode (updateRequired); client_update_required, or an undecodable
// answer from a Node above this core's level, is appUpdateRequired.
func performProbe(ctx context.Context, sessions Sessions, compatible string) probeResult {
	nodeID, session, err := sessions.ProbeSession(ctx)
	if err != nil {
		if errors.Is(err, nodeclient.ErrClockSkew) {
			return probeResult{outcome: probeClockWrong}
		}
		if refusesAdmission(err) {
			return probeResult{outcome: probeUnauthorized}
		}
		return probeResult{outcome: probeUnhealthy}
	}
	nodeID = strings.ToLower(nodeID)
	if err := read(ctx, session, "/v1/status", statusResultKind); err != nil {
		if errors.Is(err, errNodeTooOld) {
			return probeResult{outcome: probeUpdateRequired}
		}
		if errors.Is(err, errAppTooOld) {
			return probeResult{outcome: probeAppUpdateRequired}
		}
		if errors.Is(err, errClockWrong) {
			return probeResult{outcome: probeClockWrong}
		}
		if errors.Is(err, errUnauthorized) {
			return probeResult{outcome: probeUnauthorized}
		}
		return probeResult{outcome: probeUnhealthy}
	}
	if compatible != nodeID {
		switch err := read(ctx, session, "/v1/mail/capabilities", mailCapabilitiesKind); {
		case err == nil:
			return probeResult{outcome: probeHealthy, nodeID: nodeID, confirmed: true}
		case errors.Is(err, errNotFound), errors.Is(err, errNodeTooOld):
			return probeResult{outcome: probeUpdateRequired}
		case errors.Is(err, errAppTooOld):
			return probeResult{outcome: probeAppUpdateRequired}
		case errors.Is(err, errClockWrong):
			return probeResult{outcome: probeClockWrong}
		default:
			return probeResult{outcome: probeUnhealthy}
		}
	}
	return probeResult{outcome: probeHealthy, nodeID: nodeID}
}

// refusesAdmission: the device left the Node account, or the Node refused its signature (the broker's notAdmitted,
// NodeSessionError.authenticationRejected): the user must reconnect.
func refusesAdmission(err error) bool {
	switch nodeclient.RefusalOf(err) {
	case nodeclient.RefusalNotAdmitted, nodeclient.RefusalNoSession:
		return true
	}
	return errors.Is(err, nodeclient.ErrAuthenticationRejected)
}

var (
	errUnauthorized = errors.New("reach: unauthorized")
	errClockWrong   = errors.New("reach: the device clock is wrong")
	errNotFound     = errors.New("reach: not found")
	// errNodeTooOld: the Node's protocol level is two or more below this core's (handshake.JudgeNode): the
	// person has to update the Sync Node.
	errNodeTooOld = errors.New("reach: the Node's protocol level is too old")
	// errAppTooOld: the Node answered client_update_required (it serves no client at this app's protocol level), or
	// an answer from a Node above this core's level failed to decode (handshake.JudgeDecodeFailure).
	errAppTooOld   = errors.New("reach: this app's protocol level is too old for the Node")
	errUnavailable = errors.New("reach: unavailable")
	errInvalid     = errors.New("reach: invalid response")
	errTransport   = errors.New("reach: transport")
)

// maximumAttempts is NodeSyncClient's: a read goes at most twice.
const maximumAttempts = 2

// read is NodeSyncClient.execute for one retryable GET, with the answer's kind checked as its decode would: a
// 2xx answer that isn't the kind fails (errInvalid, not retried); an unavailable answer, a transport failure or
// an answer lost after dispatch goes once more; an unreachable Node doesn't (the caller's own back-off retries).
func read(ctx context.Context, session nodeclient.Session, path, kind string) error {
	for attempt := 0; ; attempt++ {
		response, err := session.Send(ctx, nodeclient.Request{Method: http.MethodGet, Path: path})
		var failure error
		switch {
		case err != nil && ctx.Err() != nil:
			return ctx.Err()
		case err != nil && errors.Is(err, nodeclient.ErrClockSkew):
			return errClockWrong
		case err != nil && refusesAdmission(err):
			return errUnauthorized
		case err != nil && errors.Is(err, nodeclient.ErrNodeUnreachable):
			return errTransport
		case err != nil:
			failure = errTransport
		case response.Status >= 200 && response.Status <= 299:
			// The version handshake's window: a Node at this core's level or one below is used (one that sends
			// no Plainpost-Node predates the handshake, level 0); a Node further below is not.
			if handshake.JudgeNode(handshake.Level, handshake.ParseNode(response.Header.Get(handshake.NodeHeader))) == handshake.NodeUpdateRequired {
				return errNodeTooOld
			}
			if !hasKind(response.Body, kind) {
				if nodeclient.NodeAhead(response.Header) {
					return errAppTooOld
				}
				return errInvalid
			}
			return nil
		default:
			failure = mapAnswer(response)
		}
		retryable := errors.Is(failure, errTransport) || errors.Is(failure, errUnavailable)
		if !retryable || attempt+1 >= maximumAttempts {
			return failure
		}
	}
}

// mapAnswer is NodeSyncClient.map for a non-2xx answer.
func mapAnswer(response nodeclient.Response) error {
	if response.Status == http.StatusNotFound {
		return errNotFound
	}
	var problem struct {
		Category *string `json:"category"`
		Kind     string  `json:"kind"`
		Reason   string  `json:"reason"`
	}
	if json.Unmarshal(response.Body, &problem) == nil && problem.Category != nil && problem.Kind == "node-sync.problem.v1" {
		if problem.Reason == clientUpdateRequired {
			return errAppTooOld
		}
		switch *problem.Category {
		case "unauthorized":
			return errUnauthorized
		case "unavailable":
			return errUnavailable
		case "conflict", "stale_cursor", "invalid_request":
			return errInvalid
		}
		// A category a newer Node added: its status says what kind of failure it is.
		switch {
		case response.Status == http.StatusUnauthorized || response.Status == http.StatusForbidden:
			return errUnauthorized
		case response.Status >= 500:
			return errUnavailable
		}
		return errInvalid
	}
	if response.Status >= 500 {
		return errUnavailable
	}
	return errInvalid
}

// hasKind: body is a JSON object whose kind is kind.
func hasKind(body []byte, kind string) bool {
	var head struct {
		Kind string `json:"kind"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&head); err != nil {
		return false
	}
	return head.Kind == kind
}
