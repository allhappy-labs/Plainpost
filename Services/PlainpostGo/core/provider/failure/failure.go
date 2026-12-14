// Package failure is the core's ProviderFailure (core-api-v1): the plain facts
// of a failed SMTP, Graph or OAuth call plus a coarse kind. The core reports
// facts; each app's adapter maps them to its own errors (Spec A phase 3,
// "Behaviour decisions"), pinned by Protocol/provider-failure-v1.
package failure

import (
	"context"
	"errors"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/provider/netfailure"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
)

// Kind is a closed vocabulary.
type Kind string

const (
	// AuthFailed: the server refused the credential. Over XOAUTH2 only the
	// replies the apps treat as a credential refusal (530/534/535 after the
	// 334 challenge, 535 5.7.8, 534 5.7.14); every other XOAUTH2 5xx is Rejected.
	AuthFailed Kind = "authFailed"
	// AuthDisabled: Exchange has SMTP AUTH off for the mailbox (535 5.7.139).
	AuthDisabled Kind = "authDisabled"
	// MechanismUnavailable: the post-TLS EHLO doesn't offer the mechanism; no
	// credential was sent.
	MechanismUnavailable Kind = "mechanismUnavailable"
	// InvalidCredentialCharacters: the username or token can't be framed.
	InvalidCredentialCharacters Kind = "invalidCredentialCharacters"
	// RecipientRejected: a RCPT TO was refused (any code; Address names it).
	RecipientRejected Kind = "recipientRejected"
	// Rejected: any other refusal (Phase says where).
	Rejected Kind = "rejected"
	// TooLarge: over the server's SIZE (never offered) or Graph's cap.
	TooLarge Kind = "tooLarge"
	// SMTPUTF8Unavailable: the message needs SMTPUTF8 and the server lacks it.
	SMTPUTF8Unavailable Kind = "smtpUTF8Unavailable"
	// ResourceLimit: a reply over the framing bounds.
	ResourceLimit Kind = "resourceLimit"
	// Unavailable: not reached, or a temporary refusal (a 4xx at AUTH, an
	// HTTP 408/429/5xx); nothing was sent.
	Unavailable Kind = "unavailable"
	// Uncertain: the message may have been sent (lost after DATA began, or an
	// HTTP request written with no answer). Never resent.
	Uncertain Kind = "uncertain"
	TLS       Kind = "tls"
	// Timeout: a deadline passed before anything was sent.
	Timeout   Kind = "timeout"
	Cancelled Kind = "cancelled"
)

// Kinds is every kind, in a fixed order.
func Kinds() []Kind {
	return []Kind{AuthFailed, AuthDisabled, MechanismUnavailable, InvalidCredentialCharacters, RecipientRejected, Rejected, TooLarge, SMTPUTF8Unavailable, ResourceLimit, Unavailable, Uncertain, TLS, Timeout, Cancelled}
}

// Phase is where a failure happened.
type Phase string

const (
	PhaseConnect Phase = "connect"
	PhaseTLS     Phase = "tls"
	PhaseEHLO    Phase = "ehlo"
	PhaseAuth    Phase = "auth"
	PhaseMail    Phase = "mail"
	PhaseRcpt    Phase = "rcpt"
	PhaseData    Phase = "data"
	PhaseFinal   Phase = "final"
	PhaseHTTP    Phase = "http"
)

// ProviderFailure is the facts of one failed provider call. Zero fields are
// unknown or not applicable. Message is the server's reply text (SMTP), or the
// provider's fixed error code (OAuth "invalid_grant", a Gmail 403 reason);
// never a credential.
type ProviderFailure struct {
	Kind              Kind   `json:"kind"`
	Phase             Phase  `json:"phase,omitempty"`
	SMTPCode          int    `json:"smtpCode,omitempty"`
	EnhancedCode      string `json:"enhancedCode,omitempty"`
	Address           string `json:"address,omitempty"`
	HTTPStatus        int    `json:"httpStatus,omitempty"`
	RequestWritten    bool   `json:"requestWritten,omitempty"`
	RetryAfterSeconds int64  `json:"retryAfterSeconds,omitempty"`
	Message           string `json:"message,omitempty"`
}

func (f *ProviderFailure) Error() string {
	if f == nil {
		return "provider failure"
	}
	text := "provider failure: " + string(f.Kind)
	if f.Phase != "" {
		text += " at " + string(f.Phase)
	}
	return text
}

// Mechanism is the SMTP authentication the request used.
type Mechanism uint8

const (
	Plain Mechanism = iota
	XOAUTH2
)

// FromSMTP derives the failure of one smtpwire submission (its report and
// error), or nil when it was accepted. caller is the context the caller passed
// in: its own cancellation is Cancelled, any other deadline Timeout.
func FromSMTP(caller context.Context, mechanism Mechanism, report smtpwire.Report, err error) *ProviderFailure {
	if err == nil && report.Result == smtpwire.Accepted {
		return nil
	}
	facts := report.Failure
	if facts == nil {
		var wireFailure *smtpwire.Failure
		if errors.As(err, &wireFailure) {
			facts = wireFailure
		} else {
			facts = &smtpwire.Failure{Err: err}
		}
	}
	result := &ProviderFailure{
		Phase: Phase(facts.Phase), SMTPCode: facts.Code, EnhancedCode: facts.EnhancedCode,
		Address: facts.Address, Message: facts.Reply,
	}
	if err == nil {
		switch report.Result {
		case smtpwire.DeliveryUncertain:
			result.Kind = Uncertain
		case smtpwire.TooLarge:
			result.Kind = TooLarge
		case smtpwire.Unsupported:
			result.Kind = SMTPUTF8Unavailable
		default:
			if facts.Phase == smtpwire.PhaseRcpt {
				result.Kind = RecipientRejected
			} else {
				result.Kind = Rejected
			}
		}
		return result
	}
	result.Kind = smtpErrorKind(caller, mechanism, facts, err)
	return result
}

func smtpErrorKind(caller context.Context, mechanism Mechanism, facts *smtpwire.Failure, err error) Kind {
	switch {
	case errors.Is(err, context.Canceled):
		if caller != nil && caller.Err() == nil {
			return Timeout
		}
		return Cancelled
	case errors.Is(err, context.DeadlineExceeded):
		return Timeout
	case errors.Is(err, smtpwire.ErrClientAuthDisabled):
		return AuthDisabled
	case errors.Is(err, smtpwire.ErrMechanismUnavailable):
		return MechanismUnavailable
	case errors.Is(err, smtpwire.ErrAuthentication):
		if mechanism == XOAUTH2 && !xoauth2CredentialRefusal(facts) {
			return Rejected
		}
		return AuthFailed
	case errors.Is(err, smtpwire.ErrTLS):
		return TLS
	case errors.Is(err, smtpwire.ErrResourceLimit):
		return ResourceLimit
	case errors.Is(err, smtpwire.ErrUnavailable):
		if facts.Code == 0 && (netfailure.KindOf(err) == netfailure.Timeout || netfailure.Of(facts.Cause) == netfailure.Timeout) {
			return Timeout
		}
		return Unavailable
	default:
		return Rejected
	}
}

// xoauth2CredentialRefusal is the apps' rule for which XOAUTH2 refusals are
// the token's (and so drive a refresh and reauthorization): 530/534/535 after
// the 334 challenge, 535 5.7.8, or Gmail's 534 5.7.14.
func xoauth2CredentialRefusal(facts *smtpwire.Failure) bool {
	switch {
	case facts.Challenged && (facts.Code == 530 || facts.Code == 534 || facts.Code == 535):
		return true
	case facts.Code == 535 && facts.EnhancedCode == "5.7.8":
		return true
	case facts.Code == 534 && facts.EnhancedCode == "5.7.14":
		return true
	}
	return false
}

// HTTPStatusKind is the kind of an HTTP answer that failed an OAuth or Graph
// call: 408, 429 and 5xx are temporary; 400, 401 and 403 the credential's (a
// quota 403 is temporary); anything else a refusal.
func HTTPStatusKind(status int, quota bool) Kind {
	switch {
	case status == 408 || status == 429 || status >= 500:
		return Unavailable
	case status == 403 && quota:
		return Unavailable
	case status == 400 || status == 401 || status == 403:
		return AuthFailed
	default:
		return Rejected
	}
}

// TransportKind is the kind of an HTTP request that got no answer: Cancelled
// when the caller cancelled, Uncertain once the request was written, else
// Timeout for a deadline and Unavailable for the rest.
func TransportKind(caller context.Context, written bool, err error) Kind {
	if caller != nil && errors.Is(caller.Err(), context.Canceled) {
		return Cancelled
	}
	if written {
		return Uncertain
	}
	if errors.Is(err, context.DeadlineExceeded) || netfailure.Of(err) == netfailure.Timeout {
		return Timeout
	}
	return Unavailable
}

// FixedCode keeps an OAuth error code only when it is a short token of
// [a-z_]: never free text from a response.
func FixedCode(code string) string {
	if code == "" || len(code) > 64 || strings.Trim(code, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_") != "" {
		return ""
	}
	return code
}
