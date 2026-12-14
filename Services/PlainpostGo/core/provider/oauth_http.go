package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
)

// The one bounded JSON call under every OAuth token, Gmail profile and Graph
// /me request, the Node's and the stateless entry points' alike. It returns
// the 200 JSON body, or the facts of why there is none; each caller maps those
// facts to its own error (the Node to a ProviderError, the stateless entry
// points to a failure.ProviderFailure).

type httpFailureKind uint8

const (
	// httpTransport: no answer at all (err).
	httpTransport httpFailureKind = iota + 1
	// httpBodyLost: a 200 whose body was cut short.
	httpBodyLost
	// httpStatus: an answer other than 200 (status, code, quota).
	httpStatus
	// httpInvalid: a 200 that isn't a usable JSON answer.
	httpInvalid
)

type httpCallFailure struct {
	kind    httpFailureKind
	err     error
	written bool
	status  int
	// code is the answer's fixed OAuth "error" code, or a Gmail 403's reason
	// (only a [A-Za-z_] token is kept, never free text).
	code string
	// quota is a Gmail quota 403, or a 403 whose body couldn't be read.
	quota      bool
	retryAfter int64
}

func (f *httpCallFailure) Error() string { return "provider http call failed" }

// redirects is whether a call follows an HTTP redirect.
type redirects bool

const (
	// noRedirects answers a redirect as it is (a non-200 status): the Node's
	// calls, and every Microsoft call (the apps' MicrosoftOAuthHTTP never
	// followed one either).
	noRedirects redirects = false
	// followRedirects follows them as net/http does: the apps' Google token
	// and Gmail profile calls, which went through URLSession's default
	// redirect handling before Spec A phase 3.
	followRedirects redirects = true
)

// boundedJSONCall runs request (following a redirect only when follow says so)
// and returns the bounded 200 JSON body. The caller wipes it.
func boundedJSONCall(client *http.Client, request *http.Request, follow redirects) ([]byte, *httpCallFailure) {
	var written atomic.Bool
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			written.Store(true)
		}
	}}))
	if !follow {
		client = noRedirectClient(client)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, &httpCallFailure{kind: httpTransport, err: err, written: written.Load()}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		failure := &httpCallFailure{kind: httpStatus, written: true, status: response.StatusCode, retryAfter: retryAfterSeconds(response.Header.Get("Retry-After"), time.Now())}
		failure.code, failure.quota = errorBodyFacts(response.Body)
		return nil, failure
	}
	if !validGoogleHTTPResponse(response) {
		return nil, &httpCallFailure{kind: httpInvalid, written: true, status: http.StatusOK}
	}
	value, err := io.ReadAll(io.LimitReader(response.Body, googleHTTPMaximum+1))
	if err != nil {
		wipe(value)
		return nil, &httpCallFailure{kind: httpBodyLost, err: err, written: true, status: http.StatusOK}
	}
	if len(value) > googleHTTPMaximum {
		wipe(value)
		return nil, &httpCallFailure{kind: httpInvalid, written: true, status: http.StatusOK}
	}
	return value, nil
}

// errorBodyFacts reads a non-200 body for its fixed code and Gmail's quota
// reasons. A body that couldn't be read is "quota" (the reason is unknown, so
// Gmail's 403 is retried); an oversized one is neither.
func errorBodyFacts(body io.Reader) (code string, quota bool) {
	value, err := io.ReadAll(io.LimitReader(body, googleHTTPMaximum+1))
	defer wipe(value)
	if err != nil {
		return "", true
	}
	if len(value) > googleHTTPMaximum {
		return "", false
	}
	var payload struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(value, &payload) != nil || len(payload.Error) == 0 {
		return "", false
	}
	var text string
	if json.Unmarshal(payload.Error, &text) == nil {
		return failure.FixedCode(text), false
	}
	var detail struct {
		Status string `json:"status"`
		Errors []struct {
			Reason string `json:"reason"`
		} `json:"errors"`
		Details []struct {
			Reason string `json:"reason"`
		} `json:"details"`
	}
	if json.Unmarshal(payload.Error, &detail) != nil {
		return "", false
	}
	// quota is the Node's rule (unchanged): RESOURCE_EXHAUSTED or a legacy
	// rate-limit reason.
	if detail.Status == "RESOURCE_EXHAUSTED" {
		quota = true
	}
	var reasons []string
	for _, item := range detail.Errors {
		if item.Reason == "rateLimitExceeded" || item.Reason == "userRateLimitExceeded" {
			quota = true
		}
		reasons = append(reasons, item.Reason)
	}
	for _, item := range detail.Details {
		reasons = append(reasons, item.Reason)
	}
	// code is the reason the apps read (GoogleOAuthTokenClient's 403
	// reasons) when one is given, else the first reason, else the status.
	for _, reason := range reasons {
		switch reason {
		case "accessNotConfigured", "SERVICE_DISABLED", "insufficientPermissions", "rateLimitExceeded", "userRateLimitExceeded", "dailyLimitExceeded":
			return reason, quota
		}
	}
	for _, reason := range reasons {
		if code = failure.FixedCode(reason); code != "" {
			return code, quota
		}
	}
	return failure.FixedCode(detail.Status), quota
}

// retryAfterSeconds reads a Retry-After header (seconds, or an HTTP date),
// bounded to a day; 0 when absent or unreadable.
func retryAfterSeconds(value string, now time.Time) int64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		date, dateErr := http.ParseTime(value)
		if dateErr != nil {
			return 0
		}
		seconds = int64(date.Sub(now).Round(time.Second) / time.Second)
	}
	return min(max(seconds, 0), 24*60*60)
}

// --- The Node's classification of the facts (unchanged from before the
// stateless entry points shared this call). ---

// transportError is a request or body that never fully arrived.
func (f *httpCallFailure) transportError() error {
	if f.kind == httpTransport {
		return googleTransportFailure().withDetail(googleTransportDetail(f.err))
	}
	return googleTransportFailure()
}

// googleTokenError classifies a failed Google token call. Timeouts, rate
// limits and server errors are transient. Every other status stays an
// authentication failure: invalid_grant or unauthorized_client (a revoked,
// expired or foreign credential) and the Node-side request or client errors a
// retry cannot fix, except a Node client Google refuses, which only an operator
// can fix (retried, so the account recovers once the Node is reconfigured).
func (f *httpCallFailure) googleTokenError() error {
	switch f.kind {
	case httpTransport, httpBodyLost:
		return f.transportError()
	case httpInvalid:
		return NewError(TagAuthentication, RetryNever, 0, nil)
	}
	if err := transientStatusError(f.status); err != nil {
		return err
	}
	if f.status == http.StatusBadRequest || f.status == http.StatusUnauthorized {
		switch f.code {
		case "invalid_client", "redirect_uri_mismatch", "deleted_client":
			slog.Error("sync node google oauth client configuration rejected", "error", f.code)
			return NewError(TagUnavailable, RetrySafe, 0, nil).withDetail(DetailNodeConfiguration)
		}
	}
	return NewError(TagAuthentication, RetryNever, 0, nil)
}

// googleProfileError classifies a failed Gmail profile call: 401 and every
// 403 but Gmail's quota 403 are authentication failures.
func (f *httpCallFailure) googleProfileError() error {
	switch f.kind {
	case httpTransport, httpBodyLost:
		return f.transportError()
	case httpInvalid:
		return NewError(TagAuthentication, RetryNever, 0, nil)
	}
	if err := transientStatusError(f.status); err != nil {
		return err
	}
	if f.status == http.StatusForbidden && f.quota {
		return NewError(TagUnavailable, RetrySafe, 0, nil)
	}
	return NewError(TagAuthentication, RetryNever, 0, nil)
}

// microsoftTokenError classifies a failed Microsoft token call. Rate limits,
// server errors and temporarily_unavailable are retried. A client or secret
// Entra refuses is the operator's to fix, so it is retried too and never asks
// the user to sign in again. Everything else, invalid_grant included, is the
// account's credential.
func (f *httpCallFailure) microsoftTokenError() error {
	switch f.kind {
	case httpTransport, httpBodyLost:
		return f.transportError()
	case httpInvalid:
		return NewError(TagAuthentication, RetryNever, 0, nil)
	}
	if err := transientStatusError(f.status); err != nil {
		return err
	}
	switch f.code {
	case "temporarily_unavailable":
		return NewError(TagUnavailable, RetrySafe, 0, nil)
	case "invalid_client", "unauthorized_client":
		slog.Error("sync node microsoft oauth client configuration rejected", "error", f.code)
		return NewError(TagUnavailable, RetrySafe, 0, nil).withDetail(DetailNodeConfiguration)
	}
	return NewError(TagAuthentication, RetryNever, 0, nil)
}

// graphIdentityError classifies a failed Graph /me call.
func (f *httpCallFailure) graphIdentityError() error {
	switch f.kind {
	case httpTransport, httpBodyLost:
		return f.transportError()
	case httpInvalid:
		return NewError(TagAuthentication, RetryNever, 0, nil)
	}
	if err := transientStatusError(f.status); err != nil {
		return err
	}
	return NewError(TagAuthentication, RetryNever, 0, nil)
}

func transientStatusError(status int) error {
	if status == http.StatusTooManyRequests {
		return NewError(TagUnavailable, RetrySafe, 0, nil).withDetail(DetailRateLimited)
	}
	if status == http.StatusRequestTimeout || status >= http.StatusInternalServerError {
		return NewError(TagUnavailable, RetrySafe, 0, nil)
	}
	return nil
}

// --- The stateless entry points' facts. ---

// providerFailure is the facts as a ProviderFailure. An OAuth or /me call is
// never Uncertain: repeating it sends nothing.
func (f *httpCallFailure) providerFailure(caller context.Context) *failure.ProviderFailure {
	result := &failure.ProviderFailure{Phase: failure.PhaseHTTP, RequestWritten: f.written}
	switch f.kind {
	case httpTransport, httpBodyLost:
		result.Kind = failure.TransportKind(caller, false, f.err)
		if f.kind == httpBodyLost {
			result.HTTPStatus = http.StatusOK
		}
	case httpInvalid:
		result.Kind, result.HTTPStatus, result.Message = failure.Rejected, f.status, "invalid_response"
	default:
		result.Kind = failure.HTTPStatusKind(f.status, f.status == http.StatusForbidden && f.quota)
		result.HTTPStatus, result.Message, result.RetryAfterSeconds = f.status, f.code, f.retryAfter
	}
	return result
}

// tokenAnswer reads a 200 token answer's fields. ok is false for an answer
// that isn't one JSON object with a positive expires_in under a year.
func tokenAnswer(value []byte, now time.Time) (googleToken, bool) {
	var payload struct {
		AccessToken  string      `json:"access_token"`
		RefreshToken string      `json:"refresh_token"`
		TokenType    string      `json:"token_type"`
		ExpiresIn    json.Number `json:"expires_in"`
		Scope        string      `json:"scope"`
	}
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	if decoder.Decode(&payload) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return googleToken{}, false
	}
	seconds, err := strconv.ParseInt(payload.ExpiresIn.String(), 10, 64)
	if err != nil || seconds <= 0 || seconds > int64((365*24*time.Hour)/time.Second) {
		return googleToken{}, false
	}
	lifetime := time.Duration(seconds) * time.Second
	return googleToken{accessToken: payload.AccessToken, refreshToken: payload.RefreshToken, tokenType: payload.TokenType, expiresAt: now.UTC().Add(lifetime).Truncate(time.Second), lifetime: lifetime, scope: payload.Scope}, true
}

// postTokenForm posts one form to a token endpoint, adding client_secret when
// one is given, and reads the answer.
func postTokenForm(ctx context.Context, client *http.Client, endpoint string, form map[string][]string, secret []byte, follow redirects) (googleToken, *httpCallFailure) {
	values := make(map[string][]string, len(form)+1)
	for key, value := range form {
		values[key] = value
	}
	if len(secret) != 0 {
		values["client_secret"] = []string{string(secret)}
	}
	body := []byte(url.Values(values).Encode())
	defer wipe(body)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return googleToken{}, &httpCallFailure{kind: httpInvalid}
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	value, failure := boundedJSONCall(client, request, follow)
	if failure != nil {
		return googleToken{}, failure
	}
	defer wipe(value)
	token, ok := tokenAnswer(value, time.Now())
	if !ok {
		return googleToken{}, &httpCallFailure{kind: httpInvalid, written: true, status: http.StatusOK}
	}
	return token, nil
}

// getBearerJSON GETs endpoint with an access token and returns the 200 body.
func getBearerJSON(ctx context.Context, client *http.Client, endpoint, accessToken string, follow redirects) ([]byte, *httpCallFailure) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, &httpCallFailure{kind: httpInvalid}
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
	request.Header.Set("Accept", "application/json")
	return boundedJSONCall(client, request, follow)
}
