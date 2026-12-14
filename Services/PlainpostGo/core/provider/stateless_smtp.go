package provider

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"github.com/allhappy-labs/plainpost/services/core/provider/nosigpipe"
	"net"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
)

// The stateless provider entry points (Spec A phase 3): each call carries its
// own credential and settings, uses no SecretStore and no Node config, and
// reports a failure as a failure.ProviderFailure. The core's FFI calls them for
// the apps; the Node's session paths share the implementations underneath.

// SMTPSecurity is a SubmitSMTP endpoint's security.
type SMTPSecurity string

const (
	SMTPSecurityImplicitTLS SMTPSecurity = "implicitTLS"
	SMTPSecuritySTARTTLS    SMTPSecurity = "startTLS"
	// SMTPSecurityOnThisMac is plaintext to a loopback server (Proton Mail
	// Bridge). Only a loopback host and peer are accepted.
	SMTPSecurityOnThisMac SMTPSecurity = "onThisMac"
)

// SMTPAuthMechanism is a SubmitSMTP credential's mechanism.
type SMTPAuthMechanism string

const (
	SMTPAuthPlain   SMTPAuthMechanism = "plain"
	SMTPAuthXOAUTH2 SMTPAuthMechanism = "xoauth2"
)

// SMTPSubmitRequest is one stateless submission.
type SMTPSubmitRequest struct {
	Host     string
	Port     uint16
	Security SMTPSecurity
	// Mechanism, Username and Secret (a password, or an access token for
	// XOAUTH2) authenticate.
	Mechanism SMTPAuthMechanism
	Username  string
	Secret    string
	From      string
	To        []string
	// Message is the RFC 5322 message; line endings become CRLF on the wire.
	Message []byte
	// SMTPUTF8Required asks for SMTPUTF8 even if the envelope and headers
	// alone don't need it.
	SMTPUTF8Required bool
	// CommandTimeout bounds each command; FinalReplyTimeout the reply to the
	// message. Zero is the Node's fixed windows.
	CommandTimeout    time.Duration
	FinalReplyTimeout time.Duration
	// TrustAnchorsDER, when set, are the only roots TLS trusts (a test
	// server); otherwise the system's.
	TrustAnchorsDER [][]byte
	// DialContext dials; nil is a plain net.Dialer.
	DialContext func(context.Context, string, string) (net.Conn, error)
}

// SMTPSubmitResult is an accepted submission.
type SMTPSubmitResult struct {
	Accepted   bool
	FinalReply string
	// SMTPUTF8 reports whether the server advertised SMTPUTF8.
	SMTPUTF8 bool
}

// SubmitSMTP submits one message. A nil failure means the server accepted it
// (Accepted true); otherwise the failure says where it stopped and whether it
// may have been sent (failure.Uncertain).
func SubmitSMTP(ctx context.Context, request SMTPSubmitRequest) (SMTPSubmitResult, *failure.ProviderFailure) {
	mechanism, options, f := smtpSession(request)
	if f != nil {
		return SMTPSubmitResult{}, f
	}
	report, err := smtpwire.SubmitReport(ctx, smtpwire.Endpoint{Host: statelessSMTPHost(request.Host), Port: request.Port}, request.Username, request.Secret, mechanism == failure.XOAUTH2, request.From, request.To, request.Message, options)
	if providerFailure := failure.FromSMTP(ctx, mechanism, report, err); providerFailure != nil {
		return SMTPSubmitResult{}, providerFailure
	}
	return SMTPSubmitResult{Accepted: true, FinalReply: report.FinalReply, SMTPUTF8: report.Capabilities.SMTPUTF8}, nil
}

// ProbeSMTP connects, secures and authenticates exactly as SubmitSMTP does, then QUITs without a transaction:
// account setup's SMTP check (AddAccount and UpdateAccount, core-account-registry design CR-5). From, To and
// Message are not used. A refusal is the same ProviderFailure a send would have met before MAIL FROM.
func ProbeSMTP(ctx context.Context, request SMTPSubmitRequest) *failure.ProviderFailure {
	mechanism, options, f := smtpSession(request)
	if f != nil {
		return f
	}
	_, err := smtpwire.Probe(ctx, smtpwire.Endpoint{Host: statelessSMTPHost(request.Host), Port: request.Port}, request.Username, request.Secret, mechanism == failure.XOAUTH2, options)
	if err == nil {
		return nil
	}
	return failure.FromSMTP(ctx, mechanism, smtpwire.Report{}, err)
}

// smtpSession checks a request's security, mechanism and credential framing, and builds the wire options.
func smtpSession(request SMTPSubmitRequest) (failure.Mechanism, smtpwire.Options, *failure.ProviderFailure) {
	var security smtpwire.Security
	switch request.Security {
	case SMTPSecurityImplicitTLS:
		security = smtpwire.SecurityImplicitTLS
	case SMTPSecuritySTARTTLS:
		security = smtpwire.SecuritySTARTTLS
	case SMTPSecurityOnThisMac:
		security = smtpwire.SecurityOnThisMac
	default:
		return 0, smtpwire.Options{}, &failure.ProviderFailure{Kind: failure.Rejected, Phase: failure.PhaseConnect, Message: "unsupported security"}
	}
	mechanism := failure.Plain
	switch request.Mechanism {
	case SMTPAuthPlain:
	case SMTPAuthXOAUTH2:
		mechanism = failure.XOAUTH2
	default:
		return 0, smtpwire.Options{}, &failure.ProviderFailure{Kind: failure.MechanismUnavailable, Phase: failure.PhaseAuth}
	}
	if !framableUsername(request.Username) || !smtpwire.ValidSecret(request.Secret, mechanism == failure.XOAUTH2) {
		// A credential that can't be framed: nothing is sent.
		return 0, smtpwire.Options{}, &failure.ProviderFailure{Kind: failure.InvalidCredentialCharacters, Phase: failure.PhaseAuth}
	}
	dial := request.DialContext
	if dial == nil {
		dial = nosigpipe.Dialer(net.Dialer{}).DialContext
	}
	options := smtpwire.Options{
		DialContext: dial, TLSConfig: statelessTLSConfig(request.TrustAnchorsDER), Security: security,
		CommandTimeout: request.CommandTimeout, FinalReplyTimeout: request.FinalReplyTimeout, SMTPUTF8Required: request.SMTPUTF8Required,
		// The apps had no recipient bound of their own: the core API's.
		MaxRecipients: smtpwire.MaxSchemaRecipients,
	}
	return mechanism, options, nil
}

// framableUsername is the apps' XOAUTH2 username rule
// (XOAUTH2.initialClientResponse), for PLAIN too: not empty, no control
// character; and within the bounds the wire keeps for a username (512 bytes,
// no angle brackets).
func framableUsername(value string) bool {
	if value == "" || len(value) > 512 {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return !strings.ContainsAny(value, "<>")
}

// statelessSMTPHost is the host as a dial address takes it: an IPv6 literal
// without its brackets ("[::1]" is "::1"), so JoinHostPort brackets it once.
// The apps normalise the host before the request (trimmed, one trailing dot
// dropped); this only guards the brackets.
func statelessSMTPHost(host string) string {
	if len(host) > 2 && host[0] == '[' && host[len(host)-1] == ']' {
		return host[1 : len(host)-1]
	}
	return host
}

// statelessTLSConfig trusts only anchors when given, else the system roots (and a test's certificates, TLSConfig).
func statelessTLSConfig(anchors [][]byte) func(string) *tls.Config {
	return func(host string) *tls.Config {
		if len(anchors) == 0 {
			return TLSConfig(host)
		}
		config := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
		pool := x509.NewCertPool()
		for _, der := range anchors {
			certificate, err := x509.ParseCertificate(der)
			if err != nil {
				return nil
			}
			pool.AddCert(certificate)
		}
		config.RootCAs = pool
		return config
	}
}
