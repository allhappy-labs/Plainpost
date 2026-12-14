package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	netmail "net/mail"
	"strings"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
)

// Microsoft Graph, for a Microsoft account: /me proves who signed in, and
// /me/sendMail sends where SMTP AUTH is turned off (many Microsoft 365 tenants
// and some new Outlook.com mailboxes). The Graph token comes from the stored
// refresh token in a token call of its own; it lives in memory only.

const microsoftGraphEndpointURL = "https://graph.microsoft.com"

// MicrosoftGraphMaxBodyBytes is the largest base64 MIME body the Node hands to
// Graph sendMail, under Graph's 4 MB request cap. A larger message goes over
// SMTP XOAUTH2.
const MicrosoftGraphMaxBodyBytes = 3_900_000

func microsoftGraphEndpoint() string {
	if override := microsoftGraphEndpointOverride.Load(); override != nil {
		return *override
	}
	return microsoftGraphEndpointURL
}

// microsoftGraphToken is one Graph access token and what it may do. It never
// formats or logs its token.
type microsoftGraphToken struct {
	accessToken string
	expiresAt   time.Time
	userRead    bool
	mailSend    bool
	// scopeNamed: the answer named its scopes. Without it userRead and
	// mailSend are assumed (Graph is tried), but sending isn't proved.
	scopeNamed bool
}

const redactedMicrosoftGraphToken = "provider.microsoftGraphToken{redacted}"

func (microsoftGraphToken) String() string   { return redactedMicrosoftGraphToken }
func (microsoftGraphToken) GoString() string { return redactedMicrosoftGraphToken }
func (microsoftGraphToken) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, redactedMicrosoftGraphToken)
}
func (microsoftGraphToken) LogValue() slog.Value {
	return slog.StringValue(redactedMicrosoftGraphToken)
}

var (
	_ fmt.Formatter  = microsoftGraphToken{}
	_ slog.LogValuer = microsoftGraphToken{}
)

// usable reports whether the token is still good for a minute at now.
func (token microsoftGraphToken) usable(now time.Time) bool {
	return token.accessToken != "" && token.expiresAt.After(now.Add(time.Minute))
}

// verifiedMicrosoftGraphToken reads a Graph token answer. A grant naming no
// scope is what was asked for (OAuth 2.0), but proves nothing: scopeNamed is
// then false. One naming an Outlook-resource scope (prefixed
// https://outlook.office.com/ or https://outlook.office365.com/) or Google's
// mail scope is no Graph token: its audience is another resource. Microsoft
// may name scopes in any case and without the resource prefix, as the apps
// accept (Protocol/oauth-v1, granted-scopes-v1).
//
// IMAP.AccessAsUser.All and SMTP.Send are Microsoft Graph delegated
// permissions (learn.microsoft.com/graph/permissions-reference), and an
// unprefixed scope means Graph (learn.microsoft.com/entra/identity-platform/
// scopes-oidc), so a Graph answer listing the consented Graph scopes may name
// them unprefixed. That is no audience signal and is not refused.
func verifiedMicrosoftGraphToken(token googleToken, now func() time.Time) (microsoftGraphToken, error) {
	expiresAt := token.expiresAt.UTC().Truncate(time.Second)
	if !strings.EqualFold(token.tokenType, "Bearer") || !validToken(token.accessToken) || token.expiresAt.IsZero() || !expiresAt.After(now().UTC().Truncate(time.Second)) {
		return microsoftGraphToken{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	result := microsoftGraphToken{accessToken: token.accessToken, expiresAt: expiresAt}
	granted := strings.Fields(token.scope)
	if len(granted) == 0 {
		result.userRead, result.mailSend = true, true
		return result, nil
	}
	result.scopeNamed = true
	for _, value := range granted {
		if isOutlookResourceScope(value) || strings.EqualFold(value, gmailMailScope) {
			// Any Outlook resource scope, not only the two mailbox ones.
			return microsoftGraphToken{}, NewError(TagAuthentication, RetryNever, 0, nil)
		}
		switch normalizedMicrosoftScope(value) {
		case normalizedMicrosoftScope(microsoftGraphUserReadScope):
			result.userRead = true
		case normalizedMicrosoftScope(microsoftGraphMailSendScope):
			result.mailSend = true
		}
	}
	return result, nil
}

// isOutlookResourceScope reports whether scope belongs to the Outlook
// (Exchange Online) resource, by either of its resource URIs.
func isOutlookResourceScope(scope string) bool {
	lower := strings.ToLower(scope)
	return strings.HasPrefix(lower, "https://outlook.office.com/") || strings.HasPrefix(lower, "https://outlook.office365.com/")
}

// normalizedMicrosoftScope lowercases a Graph scope and drops its resource
// prefix, so "Mail.Send", "mail.send" and the full URI compare equal. Outlook
// scopes are refused before this is asked.
func normalizedMicrosoftScope(scope string) string {
	lower := strings.ToLower(scope)
	if rest, found := strings.CutPrefix(lower, "https://graph.microsoft.com/"); found {
		return rest
	}
	return lower
}

// refreshMicrosoftGraph asks for a Graph token with current's refresh token.
// A rotated refresh token is persisted first, through the same compare-and-
// persist lane as an Exchange refresh, whatever the rest of the answer is:
// losing it is the one way this call could strand the account. rotated is the
// credential now stored (current with the new refresh token), or current when
// nothing rotated. On a persist error nothing else of the answer is used.
func refreshMicrosoftGraph(caller context.Context, ref host.SecretRef, store host.SecretStore, current oauthCredential, config MicrosoftOAuthRuntimeConfig, client *http.Client, now func() time.Time) (graph microsoftGraphToken, rotated oauthCredential, err error) {
	if store == nil || !ValidMicrosoftClientID(config.ClientID) || !validToken(current.RefreshToken) || client == nil || now == nil {
		return microsoftGraphToken{}, current, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	ctx, cancel := context.WithTimeout(caller, gmailRefreshTimeout)
	defer cancel()
	tokens, err := newMicrosoftTokenClient(client, config)
	if err != nil {
		return microsoftGraphToken{}, current, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	token, err := tokens.Graph(ctx, current.RefreshToken)
	if err != nil {
		return microsoftGraphToken{}, current, googleCallFailure(caller, err)
	}
	rotated = current
	if token.refreshToken != "" && token.refreshToken != current.RefreshToken {
		if !validToken(token.refreshToken) {
			return microsoftGraphToken{}, current, NewError(TagAuthentication, RetryNever, 0, nil)
		}
		rotated.RefreshToken = token.refreshToken
		if err := persistRefreshedCredential(caller, ref, store, current, rotated, parseMicrosoftCredential, marshalMicrosoftCredential, now); err != nil {
			return microsoftGraphToken{}, current, err
		}
	}
	graph, err = verifiedMicrosoftGraphToken(token, now)
	return graph, rotated, err
}

// microsoftGraphIdentity reads who signed in from /me: the address (mail,
// else userPrincipalName, the first that is an address) and the Graph user ID,
// the credential's subject (credential-v2). A Node credential needs both.
func microsoftGraphIdentity(ctx context.Context, client *http.Client, accessToken string) (CredentialSubject, error) {
	if client == nil || !validToken(accessToken) {
		return CredentialSubject{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	user, failure := microsoftGraphAddress(ctx, client, accessToken)
	if failure != nil {
		return CredentialSubject{}, failure.graphIdentityError()
	}
	subject := CredentialSubject{Issuer: microsoftCredentialIssuer, ID: user.id, Address: user.address}
	if !validCredentialSubject(subject, microsoftCredentialIssuer) {
		// Without a stable ID nobody can be named as the subject.
		return CredentialSubject{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	return subject, nil
}

// microsoftGraphUser is what /me names: the address and the Graph user ID
// ("" when the answer has none; only the Node needs it).
type microsoftGraphUser struct {
	address, id string
}

// microsoftGraphAddress is the one /me call, the Node's and MicrosoftVerify's.
func microsoftGraphAddress(ctx context.Context, client *http.Client, accessToken string) (microsoftGraphUser, *httpCallFailure) {
	value, failure := getBearerJSON(ctx, client, microsoftGraphEndpoint()+"/v1.0/me?$select=id,mail,userPrincipalName", accessToken, noRedirects)
	if failure != nil {
		return microsoftGraphUser{}, failure
	}
	defer wipe(value)
	var payload struct {
		ID                *string `json:"id"`
		Mail              *string `json:"mail"`
		UserPrincipalName *string `json:"userPrincipalName"`
	}
	if json.Unmarshal(value, &payload) != nil {
		return microsoftGraphUser{}, &httpCallFailure{kind: httpInvalid, written: true, status: http.StatusOK}
	}
	for _, candidate := range []*string{payload.Mail, payload.UserPrincipalName} {
		if candidate == nil {
			continue
		}
		if parsed, err := netmail.ParseAddress(*candidate); err == nil && parsed.Address == *candidate && parsed.Name == "" && len(*candidate) <= 320 {
			user := microsoftGraphUser{address: *candidate}
			if payload.ID != nil {
				user.id = *payload.ID
			}
			return user, nil
		}
	}
	return microsoftGraphUser{}, &httpCallFailure{kind: httpInvalid, written: true, status: http.StatusOK}
}

func noRedirectClient(client *http.Client) *http.Client {
	bounded := *client
	bounded.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &bounded
}

// graphSendResult is what one Graph sendMail call proves.
type graphSendResult uint8

const (
	// graphSent: 202, the message was accepted.
	graphSent graphSendResult = iota
	// graphNotSent: the request never fully left the Node, or Graph throttled
	// it (429); nothing was sent and a later retry is safe.
	graphNotSent
	// graphUnauthorized: 401, the token was refused; nothing was sent.
	graphUnauthorized
	// graphForbidden: 400, 403 or 404, Graph will not send this (no Mail.Send,
	// a tenant that blocks it, or a body Graph can't read); nothing was sent.
	// SMTP may.
	graphForbidden
	// graphTooLarge: 413, the request was over Graph's cap; nothing was sent.
	graphTooLarge
	// graphRejected: another 4xx, the message was refused; nothing was sent.
	graphRejected
	// graphUncertain: the request was sent and no definitive answer came back
	// (408, 5xx, a timeout or a lost connection). It may have been sent, so it
	// is never retried anywhere, over Graph or SMTP.
	graphUncertain
)

// MicrosoftGraphSendWindow bounds one Graph sendMail call of bodyBytes (base64).
func MicrosoftGraphSendWindow(bodyBytes int) time.Duration {
	return time.Minute + time.Duration(max(bodyBytes, 0)/(128<<10))*time.Second
}

// graphHTTPOutcome is what one sendMail POST proves: the answer's status
// (0: none), whether the request was fully written, and its Retry-After.
type graphHTTPOutcome struct {
	status     int
	written    bool
	retryAfter int64
	err        error
}

// postGraphSendMail posts one base64 MIME body to /me/sendMail: the one Graph
// send, the Node's and SendGraph's. It never follows a redirect. window bounds
// the call (the Node's MicrosoftGraphSendWindow); zero leaves it to caller's
// deadline (SendGraph: the request's timeoutSeconds).
func postGraphSendMail(caller context.Context, client *http.Client, accessToken string, body []byte, window time.Duration) graphHTTPOutcome {
	ctx, cancel := caller, context.CancelFunc(func() {})
	if window > 0 {
		ctx, cancel = context.WithTimeout(caller, window)
	}
	defer cancel()
	var written atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			written.Store(true)
		}
	}})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, microsoftGraphEndpoint()+"/v1.0/me/sendMail", bytes.NewReader(body))
	if err != nil || client == nil {
		return graphHTTPOutcome{err: errors.Join(err, errors.New("no graph request"))}
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
	request.Header.Set("Content-Type", "text/plain")
	response, err := noRedirectClient(client).Do(request)
	if err != nil {
		return graphHTTPOutcome{written: written.Load(), err: err}
	}
	defer response.Body.Close()
	// The answer's body is never read into a log; drain a bounded part of it so
	// the connection may be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, googleHTTPMaximum))
	return graphHTTPOutcome{status: response.StatusCode, written: true, retryAfter: retryAfterSeconds(response.Header.Get("Retry-After"), time.Now())}
}

// graphSendOutcome is the Node's reading of one sendMail POST.
func graphSendOutcome(outcome graphHTTPOutcome) graphSendResult {
	if outcome.status == 0 {
		if outcome.written {
			return graphUncertain
		}
		return graphNotSent
	}
	switch status := outcome.status; {
	case status >= 200 && status < 300:
		return graphSent
	case status == http.StatusUnauthorized:
		return graphUnauthorized
	case status == http.StatusForbidden || status == http.StatusBadRequest || status == http.StatusNotFound:
		// Graph did not take it (no Mail.Send, a blocking tenant, a MIME body
		// Graph can't read, or no Exchange mailbox behind Graph); SMTP may, as
		// it does in the apps.
		return graphForbidden
	case status == http.StatusRequestEntityTooLarge:
		return graphTooLarge
	case status == http.StatusTooManyRequests:
		// Throttled: Graph refused the request, so a later retry is safe.
		return graphNotSent
	case status == http.StatusRequestTimeout || status >= 500:
		return graphUncertain
	default:
		// Another 4xx (or a redirect, never followed): Graph refused the send.
		return graphRejected
	}
}

// sendMicrosoftGraph posts one base64 MIME body to /me/sendMail. retryAfter is Graph's Retry-After when it
// throttled the send (429), else zero.
func sendMicrosoftGraph(caller context.Context, client *http.Client, accessToken string, body []byte) (result graphSendResult, throttled bool, retryAfter time.Duration) {
	outcome := postGraphSendMail(caller, client, accessToken, body, MicrosoftGraphSendWindow(len(body)))
	throttled = outcome.status == http.StatusTooManyRequests
	if throttled {
		retryAfter = time.Duration(outcome.retryAfter) * time.Second
	}
	return graphSendOutcome(outcome), throttled, retryAfter
}

// microsoftGraphMessage is the message Graph sends: Graph takes its recipients
// from the MIME headers, so every envelope recipient that is not in To or Cc is
// added as a Bcc header (Exchange removes it from delivered copies). Only Graph
// ever gets this copy; SMTP never carries a Bcc header. ok is false when the
// headers cannot be read: the caller then uses SMTP, which takes the envelope.
func microsoftGraphMessage(submission SubmitOperation) (message []byte, ok bool) {
	parsed, err := netmail.ReadMessage(bytes.NewReader(submission.Message))
	if err != nil {
		return nil, false
	}
	listed := map[string]bool{}
	for _, name := range []string{"To", "Cc", "Bcc"} {
		if len(parsed.Header[name]) == 0 {
			continue
		}
		addresses, err := parsed.Header.AddressList(name)
		if err != nil {
			return nil, false
		}
		for _, address := range addresses {
			listed[strings.ToLower(address.Address)] = true
		}
	}
	var blind []string
	for _, recipient := range submission.EnvelopeRecipients() {
		key := strings.ToLower(recipient)
		if listed[key] {
			continue
		}
		listed[key] = true
		blind = append(blind, recipient)
	}
	if len(blind) == 0 {
		return append([]byte(nil), submission.Message...), true
	}
	header := make([]byte, 0, len("Bcc: \r\n")+len(blind)*64)
	header = append(header, "Bcc: "...)
	for index, recipient := range blind {
		if index > 0 {
			// One address per line keeps every header line under 998 octets.
			header = append(header, ",\r\n "...)
		}
		header = append(header, recipient...)
	}
	header = append(header, "\r\n"...)
	return append(header, submission.Message...), true
}

// microsoftGraphBody is the sendMail body of message: its base64, or nil when
// that would be over MicrosoftGraphMaxBodyBytes.
func microsoftGraphBody(message []byte) []byte {
	if base64.StdEncoding.EncodedLen(len(message)) > MicrosoftGraphMaxBodyBytes {
		return nil
	}
	body := make([]byte, base64.StdEncoding.EncodedLen(len(message)))
	base64.StdEncoding.Encode(body, message)
	return body
}

// submitMicrosoftGraph sends a Microsoft account's message through Graph.
// handled is false when SMTP XOAUTH2 must send it instead, and nothing was
// sent: the message is too large for Graph (tooLarge), its headers cannot be
// read, or Graph will not send for this account (no Graph grant, no Mail.Send,
// a 403). Once a request may have reached Graph nothing falls back: an
// unanswered send is delivery-uncertain. A refused token is renewed once; a
// second refusal is an authentication failure.
func (r *liveRuntime) submitMicrosoftGraph(ctx context.Context, submission SubmitOperation) (result smtpwire.Result, handled, tooLarge bool, err error) {
	if r.s.opensSharedMailbox() {
		// /me/sendMail sends as the subject; a shared mailbox sends over SMTP
		// as itself.
		return smtpwire.Rejected, false, false, nil
	}
	message, ok := microsoftGraphMessage(submission)
	if !ok {
		return smtpwire.Rejected, false, false, nil
	}
	body := microsoftGraphBody(message)
	wipe(message)
	if body == nil {
		return smtpwire.Rejected, false, true, nil
	}
	defer wipe(body)
	stale := ""
	for range 2 {
		token, err := r.s.microsoftGraphAccess(ctx, stale, r.s.oauthHTTPClient(), r.clockNow)
		if err != nil {
			if errors.Is(err, ErrAuthentication) && stale == "" {
				// No usable Graph grant (an older consent, or a tenant that
				// blocks Graph): SMTP still may send.
				return smtpwire.Rejected, false, false, nil
			}
			return smtpwire.Rejected, false, false, err
		}
		if !token.mailSend {
			return smtpwire.Rejected, false, false, nil
		}
		sent, throttled, retryAfter := sendMicrosoftGraph(ctx, r.s.oauthHTTPClient(), token.accessToken, body)
		switch sent {
		case graphSent:
			return smtpwire.Accepted, true, false, nil
		case graphUncertain:
			return smtpwire.DeliveryUncertain, true, false, nil
		case graphRejected:
			return smtpwire.Rejected, true, false, nil
		case graphForbidden:
			return smtpwire.Rejected, false, false, nil
		case graphTooLarge:
			return smtpwire.Rejected, false, true, nil
		case graphNotSent:
			if throttled {
				// PRV-8: Graph's Retry-After paces the Node's retry, as the stateless path's does.
				return smtpwire.Rejected, false, false, NewError(TagUnavailable, RetrySafe, retryAfter, nil).withDetail(DetailRateLimited)
			}
			return smtpwire.Rejected, false, false, NewError(TagUnavailable, RetrySafe, 0, ctx.Err())
		case graphUnauthorized:
			stale = token.accessToken
		}
	}
	return smtpwire.Rejected, false, false, NewError(TagAuthentication, RetryNever, 0, nil)
}
