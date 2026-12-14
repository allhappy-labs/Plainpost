package notification

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	maxRelayHTTPBodyBytes   = 8 * 1024
	defaultRelayHTTPTimeout = 15 * time.Second
	relaySubmissionKind     = "producer.notification.submit.v2"
	relayResponseKind       = "producer.notification.submit-response.v2"
)

// HTTPRelay is the Node side of the ciphertext-only relay, under the Node's
// Central link. Central authenticates the link and checks the envelope's
// signature against the link's Node key. No plaintext notification fields
// are accepted by this transport.
type HTTPRelay struct {
	origin  string
	headers RelayHeaderAuthenticator
	client  *http.Client
}

// RelayHeaderAuthenticator authorizes a relay request with its own headers:
// the Central link's "PlainpostLink" credential and Node-signed proof
// (Batch 7). It returns ErrRetryable when the link can't be used yet and
// ErrUnauthorized when the Node has no usable link.
type RelayHeaderAuthenticator interface {
	AuthorizeRelayHeaders(context.Context, string, string, []byte) (http.Header, error)
}

// RelayRefusalObserver is told when Central refused a request under the
// link (401, 403, 404), so the Node resyncs its recipients and resumes its
// credential.
type RelayRefusalObserver interface {
	// RelayRefused gets Central's status and its problem code ("" when the
	// body names none).
	RelayRefused(status int, code string)
}

// NotEntitledProblemType is the problem type of Central's relay answer when
// the link's push entitlement lapsed (notificationrelay.NotEntitledProblemType).
const NotEntitledProblemType = "urn:plainpost:notification-not-entitled"

// relayProblemCode is the "code" member of Central's problem body, or
// "not-entitled" for the relay's not-entitled problem type, or "".
func relayProblemCode(body []byte) string {
	var problem struct {
		Code string `json:"code"`
		Type string `json:"type"`
	}
	if json.Unmarshal(body, &problem) != nil || len(problem.Code) > 64 {
		return ""
	}
	if problem.Code == "" && problem.Type == NotEntitledProblemType {
		return "not-entitled"
	}
	return problem.Code
}

// NewLinkHTTPRelay is the relay under the Node's Central link.
func NewLinkHTTPRelay(origin string, headers RelayHeaderAuthenticator, client *http.Client) (*HTTPRelay, error) {
	if headers == nil {
		return nil, fmt.Errorf("%w: notification relay authenticator", ErrNotConfigured)
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("%w: notification relay origin", ErrConflict)
	}
	if client == nil {
		client = &http.Client{Timeout: defaultRelayHTTPTimeout}
	}
	// A copy that never follows a redirect: a followed 307 would replay the
	// envelope and the link proof to whatever URL the answer names. A 3xx is
	// then a non-200 answer, retried.
	copy := *client
	if copy.Timeout <= 0 {
		copy.Timeout = defaultRelayHTTPTimeout
	}
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client = &copy
	return &HTTPRelay{origin: strings.TrimRight(origin, "/"), headers: headers, client: client}, nil
}

type relayHTTPSubmission struct {
	Kind     string `json:"kind"`
	Envelope string `json:"envelope"`
}

type relayHTTPResponse struct {
	Kind    string  `json:"kind"`
	Outcome Outcome `json:"outcome"`
}

func (relay *HTTPRelay) Submit(ctx context.Context, submission Submission) (Outcome, error) {
	if relay == nil || ctx == nil || len(submission.Envelope) == 0 || len(submission.Envelope) > maxEnvelopeBytes {
		return "", fmt.Errorf("%w: notification relay submission", ErrConflict)
	}
	document, err := json.Marshal(relayHTTPSubmission{Kind: relaySubmissionKind, Envelope: base64.RawURLEncoding.EncodeToString(submission.Envelope)})
	if err != nil {
		return "", ErrRetryable
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, relay.origin+"/v1/notifications", bytes.NewReader(document))
	if err != nil {
		return "", fmt.Errorf("%w: notification relay request", ErrConflict)
	}
	request.Header.Set("Content-Type", "application/json")
	headers, authErr := relay.headers.AuthorizeRelayHeaders(ctx, http.MethodPost, "/v1/notifications", document)
	if authErr != nil || len(headers) == 0 {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(authErr, ErrRetryable) {
			return "", ErrRetryable
		}
		return "", ErrUnauthorized
	}
	for name, values := range headers {
		request.Header[name] = values
	}
	response, err := relay.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", ErrRetryable
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxRelayHTTPBodyBytes+1))
	if readErr != nil || len(body) > maxRelayHTTPBodyBytes {
		return "", ErrRetryable
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound {
		// Under the Central link a refusal is no verdict on the envelope:
		// Central may not hold this recipient yet (the Node's recipient sync
		// is behind) or the link credential needs resuming. The Node resyncs
		// and resumes; the envelope retries until its own expiry ends it.
		if observer, ok := relay.headers.(RelayRefusalObserver); ok {
			observer.RelayRefused(response.StatusCode, relayProblemCode(body))
		}
		return "", ErrRetryable
	}
	if response.StatusCode == http.StatusBadRequest || response.StatusCode == http.StatusUnprocessableEntity {
		return "", ErrMalformed
	}
	if response.StatusCode == http.StatusGone {
		return "", ErrExpired
	}
	if response.StatusCode == http.StatusConflict {
		return "", ErrConflict
	}
	if response.StatusCode == http.StatusServiceUnavailable || response.StatusCode == http.StatusTooManyRequests {
		return "", ErrRetryable
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: notification relay status", ErrRetryable)
	}
	var result relayHTTPResponse
	if err := json.Unmarshal(body, &result); err != nil || result.Kind != relayResponseKind || !validOutcome(result.Outcome) {
		return "", fmt.Errorf("%w: notification relay response", ErrConflict)
	}
	return result.Outcome, nil
}

var _ Relay = (*HTTPRelay)(nil)

var ErrUnauthorized = errors.New("notification relay unauthorized")
