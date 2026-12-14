package accounts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
)

// purpose is which server a credential is for: password accounts have one password each.
type purpose uint8

const (
	purposeIMAP purpose = iota
	purposeSMTP
)

// credential is one login: a password (plain) or an access token (XOAUTH2).
type credential struct {
	xoauth2 bool
	secret  string
}

// withCredential runs attempt with the account's credential for p. A password is never retried. An access
// token the server refuses (failure.AuthFailed) is dropped, refreshed and tried once more
// (MailCredentialResolver.retryingRejectedToken); a refreshed token refused again marks the account
// needsSignIn. attempt's failure is returned as a *ProviderError.
func (e *Engine) withCredential(ctx context.Context, entry *entry, p purpose, attempt func(credential) *failure.ProviderFailure) error {
	account := entry.account
	if account.Auth == AuthPassword {
		ref := account.SMTPPassword
		if p == purposeIMAP {
			ref = account.IMAPPassword
		}
		secret, _, _, err := e.readSecret(ctx, entry, ref)
		if err != nil {
			return err
		}
		defer clear(secret)
		if f := attempt(credential{secret: string(secret)}); f != nil {
			return &ProviderError{Failure: f}
		}
		return nil
	}
	first, err := e.accessToken(ctx, entry, resourceMail)
	if err != nil {
		return err
	}
	f := attempt(credential{xoauth2: true, secret: first.value})
	if f == nil {
		return nil
	}
	if f.Kind != failure.AuthFailed {
		return &ProviderError{Failure: f}
	}
	e.invalidate(entry, resourceMail, first.value)
	refreshed, err := e.accessToken(ctx, entry, resourceMail)
	if err != nil {
		return err
	}
	f = attempt(credential{xoauth2: true, secret: refreshed.value})
	if f == nil {
		return nil
	}
	if f.Kind == failure.AuthFailed {
		e.setState(ctx, entry, StateNeedsSignIn, "the server refused a freshly refreshed token")
	}
	return &ProviderError{Failure: f}
}

// SendOptions are a send's knobs beyond the account (core-api-v1 SendSMTP).
type SendOptions struct {
	SMTPUTF8Required  bool
	CommandTimeout    time.Duration
	FinalReplyTimeout time.Duration
	// TrustAnchorsDER: a test server's roots (Config.allowTestAnchors only).
	TrustAnchorsDER [][]byte
}

// SendResult is an accepted send.
type SendResult struct {
	FinalReply string
	SMTPUTF8   bool
	// ViaGraph: Graph's sendMail took it (FinalReply is "Graph <status>").
	ViaGraph bool
}

// Send sends one message for a registered account: core-api-v1 SendSMTP with accountID. A Microsoft OAuth
// account goes through Graph first (sendGraphFirst); every other account over SMTP with withCredential.
func (e *Engine) Send(ctx context.Context, accountID, from string, to []string, message []byte, options SendOptions) (SendResult, error) {
	entry := e.lookup(accountID)
	if entry == nil {
		return SendResult{}, ErrUnknownAccount
	}
	if entry.account.Auth == AuthOAuthMicrosoft {
		return e.sendGraphFirst(ctx, entry, from, to, message, options)
	}
	return e.sendSMTP(ctx, entry, from, to, message, options)
}

func (e *Engine) sendSMTP(ctx context.Context, entry *entry, from string, to []string, message []byte, options SendOptions) (SendResult, error) {
	account := entry.account
	var result SendResult
	err := e.withCredential(ctx, entry, purposeSMTP, func(login credential) *failure.ProviderFailure {
		request := provider.SMTPSubmitRequest{
			Host: account.SMTP.Host, Port: account.SMTP.Port, Security: provider.SMTPSecurity(account.SMTP.Security),
			Mechanism: provider.SMTPAuthPlain, Username: account.Username, Secret: login.secret,
			From: from, To: to, Message: message, SMTPUTF8Required: options.SMTPUTF8Required,
			CommandTimeout: options.CommandTimeout, FinalReplyTimeout: options.FinalReplyTimeout,
			TrustAnchorsDER: options.TrustAnchorsDER, DialContext: e.deps.DialContext,
		}
		if login.xoauth2 {
			request.Mechanism = provider.SMTPAuthXOAUTH2
		}
		submitted, f := provider.SubmitSMTP(ctx, request)
		if f == nil {
			result = SendResult{FinalReply: submitted.FinalReply, SMTPUTF8: submitted.SMTPUTF8}
		}
		return f
	})
	return result, err
}

// GraphDecision is the apps' decision on one Graph sendMail answer or failure (Protocol/graph-send-v1, app).
type GraphDecision string

const (
	GraphSent GraphDecision = "sent"
	// GraphSMTPFallback: Graph provably didn't take it; SMTP XOAUTH2 may send it.
	GraphSMTPFallback GraphDecision = "smtpFallback"
	// GraphRefreshAndRetry: 401; drop the Graph token, refresh and post once more.
	GraphRefreshAndRetry GraphDecision = "refreshAndRetry"
	// GraphUnreachableBeforeData: nothing was sent and a retry is safe.
	GraphUnreachableBeforeData GraphDecision = "unreachableBeforeData"
	// GraphDeliveryUncertain: Graph may have taken it; never resent.
	GraphDeliveryUncertain GraphDecision = "deliveryUncertain"
	// GraphCancelled: the caller cancelled before the request left.
	GraphCancelled GraphDecision = "cancelled"
)

// DecideGraphStatus is the decision on Graph's status (MicrosoftGraphMailSender.decision(status:)).
func DecideGraphStatus(status int) GraphDecision {
	switch {
	case status >= 200 && status <= 299:
		return GraphSent
	case status == 401:
		return GraphRefreshAndRetry
	case status == 400 || status == 403 || status == 404 || status == 413:
		return GraphSMTPFallback
	case status == 429:
		// Throttled: Graph refused it, so nothing was sent.
		return GraphUnreachableBeforeData
	}
	return GraphDeliveryUncertain
}

// DecideGraphFailure is the decision on a sendMail that got no answer
// (MicrosoftGraphMailSender.decision(failure:) over ProviderFailureAdapter.graphSendError).
func DecideGraphFailure(f *failure.ProviderFailure) GraphDecision {
	switch {
	case f.Kind == failure.TooLarge && !f.RequestWritten:
		return GraphSMTPFallback
	case f.Kind == failure.Cancelled && !f.RequestWritten:
		return GraphCancelled
	case f.Kind == failure.Uncertain || f.RequestWritten:
		return GraphDeliveryUncertain
	}
	return GraphUnreachableBeforeData
}

// fallbackReason is why a send went over SMTP instead of Graph.
type fallbackReason uint8

const (
	fallbackGraphUnavailable fallbackReason = iota
	fallbackTooLarge
)

// sendGraphFirst is MicrosoftGraphMailSender.send: Graph's sendMail, SMTP only when Graph provably didn't
// take the message.
func (e *Engine) sendGraphFirst(ctx context.Context, entry *entry, from string, to []string, message []byte, options SendOptions) (SendResult, error) {
	graphMessage, ok := MessageCarryingEnvelope(message, to)
	if !ok {
		return e.fallback(ctx, entry, fallbackGraphUnavailable, from, to, message, options)
	}
	if encodedLength(len(graphMessage)) > provider.MicrosoftGraphMaxBodyBytes {
		return e.fallback(ctx, entry, fallbackTooLarge, from, to, message, options)
	}
	access, err := e.accessToken(ctx, entry, resourceGraph)
	if err != nil {
		var refused *ProviderError
		switch {
		case ctx.Err() != nil:
			return SendResult{}, err
		case errors.As(err, &refused) && refused.Failure.Message == NeedsSignInMessage:
			return SendResult{}, err
		case errors.As(err, &refused) && ClassifyRefreshFailure(provider.OAuthMicrosoft, refused.Failure) == RefreshUnavailable:
			// Microsoft's token endpoint is unreachable or busy: nothing was sent and a retry is safe. SMTP now
			// would turn a blip into a hard failure for a mailbox with SMTP AUTH off.
			return SendResult{}, &ProviderError{Failure: &failure.ProviderFailure{Kind: failure.Unavailable, Phase: failure.PhaseHTTP, HTTPStatus: refused.Failure.HTTPStatus, RetryAfterSeconds: refused.Failure.RetryAfterSeconds}}
		case errors.As(err, new(*CredentialError)):
			return SendResult{}, err
		}
		// No Graph grant (refused, an older consent): SMTP decides with the Exchange token.
		return e.fallback(ctx, entry, fallbackGraphUnavailable, from, to, message, options)
	}
	if access.mailSend == MailSendMissing {
		return e.fallback(ctx, entry, fallbackGraphUnavailable, from, to, message, options)
	}
	for attempt := 0; ; attempt++ {
		answer, f := provider.SendGraph(ctx, e.deps.HTTP, provider.GraphSendRequest{AccessToken: access.value, Message: graphMessage, SaveToSentItems: true})
		var decision GraphDecision
		if f != nil {
			decision = DecideGraphFailure(f)
		} else {
			decision = DecideGraphStatus(answer.Status)
		}
		switch decision {
		case GraphSent:
			return SendResult{FinalReply: fmt.Sprintf("Graph %d", answer.Status), ViaGraph: true}, nil
		case GraphSMTPFallback:
			// A 400/403/404/413 answer is a refusal (graphUnavailable); only a message over Graph's cap, never
			// posted, is too large.
			reason := fallbackGraphUnavailable
			if f != nil && f.Kind == failure.TooLarge {
				reason = fallbackTooLarge
			}
			return e.fallback(ctx, entry, reason, from, to, message, options)
		case GraphRefreshAndRetry:
			if attempt > 0 {
				return SendResult{}, &ProviderError{Failure: graphStatusFailure(failure.AuthFailed, answer)}
			}
			e.invalidate(entry, resourceGraph, access.value)
			refreshed, err := e.accessToken(ctx, entry, resourceGraph)
			if err != nil {
				if ctx.Err() != nil {
					return SendResult{}, err
				}
				return SendResult{}, &ProviderError{Failure: graphStatusFailure(failure.AuthFailed, answer)}
			}
			access = refreshed
			continue
		case GraphUnreachableBeforeData:
			if f != nil {
				return SendResult{}, &ProviderError{Failure: &failure.ProviderFailure{Kind: failure.Unavailable, Phase: failure.PhaseHTTP}}
			}
			// The facts stay (status, Retry-After); the kind says nothing was sent.
			return SendResult{}, &ProviderError{Failure: graphStatusFailure(failure.Unavailable, answer)}
		case GraphCancelled:
			return SendResult{}, &ProviderError{Failure: f}
		default:
			if f != nil {
				uncertain := *f
				uncertain.Kind = failure.Uncertain
				return SendResult{}, &ProviderError{Failure: &uncertain}
			}
			return SendResult{}, &ProviderError{Failure: graphStatusFailure(failure.Uncertain, answer)}
		}
	}
}

func encodedLength(n int) int { return (n + 2) / 3 * 4 }

func graphStatusFailure(kind failure.Kind, answer provider.GraphSendResult) *failure.ProviderFailure {
	return &failure.ProviderFailure{Kind: kind, Phase: failure.PhaseHTTP, HTTPStatus: answer.Status, RequestWritten: answer.RequestWritten, RetryAfterSeconds: answer.RetryAfterSeconds}
}

// fallback sends over SMTP XOAUTH2. Exchange's refusal of SMTP AUTH for a mailbox that has it off
// (535 5.7.139, failure.AuthDisabled) means Graph was the only way: a message Graph couldn't take for its
// size is failure.TooLarge with the SMTP facts (the apps' "too large to send" copy), any other is
// failure.AuthFailed with them (MicrosoftGraphMailSender.fallback).
func (e *Engine) fallback(ctx context.Context, entry *entry, reason fallbackReason, from string, to []string, message []byte, options SendOptions) (SendResult, error) {
	result, err := e.sendSMTP(ctx, entry, from, to, message, options)
	var refused *ProviderError
	if err == nil || !errors.As(err, &refused) || refused.Failure.Kind != failure.AuthDisabled {
		return result, err
	}
	disabled := *refused.Failure
	disabled.Kind = failure.AuthFailed
	if reason == fallbackTooLarge {
		disabled.Kind = failure.TooLarge
	}
	return SendResult{}, &ProviderError{Failure: &disabled}
}

// SendGraph posts one message through Graph for a Microsoft OAuth account: core-api-v1 SendGraph with
// accountID. On a 401 it drops the token, refreshes and posts once more; the answer after that is the result.
func (e *Engine) SendGraph(ctx context.Context, accountID string, message []byte) (provider.GraphSendResult, error) {
	entry := e.lookup(accountID)
	if entry == nil {
		return provider.GraphSendResult{}, ErrUnknownAccount
	}
	if entry.account.Auth != AuthOAuthMicrosoft {
		return provider.GraphSendResult{}, ErrWrongAuth
	}
	access, err := e.accessToken(ctx, entry, resourceGraph)
	if err != nil {
		return provider.GraphSendResult{}, err
	}
	answer, f := provider.SendGraph(ctx, e.deps.HTTP, provider.GraphSendRequest{AccessToken: access.value, Message: message, SaveToSentItems: true})
	if f == nil && answer.Status == 401 {
		e.invalidate(entry, resourceGraph, access.value)
		if access, err = e.accessToken(ctx, entry, resourceGraph); err != nil {
			return provider.GraphSendResult{}, err
		}
		answer, f = provider.SendGraph(ctx, e.deps.HTTP, provider.GraphSendRequest{AccessToken: access.value, Message: message, SaveToSentItems: true})
	}
	if f != nil {
		return provider.GraphSendResult{}, &ProviderError{Failure: f}
	}
	return answer, nil
}

// MessageCarryingEnvelope is message with a Bcc header naming each envelope recipient no To, Cc or Bcc header
// names, at the end of the header block: Graph takes the recipients from the headers, and Exchange strips
// Bcc from delivered copies (MicrosoftGraphMailSender.messageCarryingEnvelope). ok is false when the message
// has no header block.
func MessageCarryingEnvelope(message []byte, recipients []string) ([]byte, bool) {
	separator := bytes.Index(message, []byte("\r\n\r\n"))
	if separator < 0 {
		return nil, false
	}
	headerBlock := string(message[:separator])
	named := headerAddressText(headerBlock)
	seen := map[string]bool{}
	var missing []string
	for _, address := range recipients {
		key := strings.ToLower(address)
		if seen[key] {
			continue
		}
		seen[key] = true
		found := false
		for _, value := range named {
			if namesAddress(value, key) {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, address)
		}
	}
	if len(missing) == 0 {
		return message, true
	}
	out := make([]byte, 0, len(message)+64*len(missing))
	out = append(out, headerBlock...)
	out = append(out, "\r\n"...)
	out = append(out, bccHeader(missing)...)
	out = append(out, message[separator:]...)
	return out, true
}

func headerAddressText(headerBlock string) []string {
	unfolded := strings.ReplaceAll(strings.ReplaceAll(headerBlock, "\r\n ", " "), "\r\n\t", " ")
	var values []string
	for _, line := range strings.Split(unfolded, "\r\n") {
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(line[:colon])) {
		case "to", "cc", "bcc":
			values = append(values, strings.ToLower(line[colon+1:]))
		}
	}
	return values
}

// namesAddress reports whether value names address as a whole mailbox (bare, or in <>).
func namesAddress(value, address string) bool {
	boundary := func(b byte) bool { return strings.IndexByte("<>, \t;:", b) >= 0 }
	for start := 0; start <= len(value); {
		index := strings.Index(value[start:], address)
		if index < 0 || address == "" {
			return false
		}
		index += start
		end := index + len(address)
		if (index == 0 || boundary(value[index-1])) && (end == len(value) || boundary(value[end])) {
			return true
		}
		start = index + 1
	}
	return false
}

// bccHeader is "Bcc: a, b, …", folded before 78 characters where an address allows.
func bccHeader(addresses []string) string {
	var lines []string
	current := "Bcc:"
	for i, address := range addresses {
		piece := address
		if i < len(addresses)-1 {
			piece += ","
		}
		if len(current)+1+len(piece) > 78 && current != "Bcc:" {
			lines = append(lines, current)
			current = " " + piece
		} else {
			current += " " + piece
		}
	}
	lines = append(lines, current)
	return strings.Join(lines, "\r\n")
}
