// Package wire owns bounded SMTP transport, authentication, and DATA-phase I/O.
package wire

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"

	"github.com/allhappy-labs/plainpost/services/core/provider/netfailure"
)

const commandLimit = 30 * time.Second
const connectLimit = 10 * time.Second
const dataLimit = 2 * time.Minute
const maxResponseLines = 65536
const maxResponseBytes = 8 << 20
const maxLineBytes = 64 << 10

// maxReplyText bounds the reply text a Failure keeps.
const maxReplyText = 4 << 10

var (
	ErrProtocol    = errors.New("smtp protocol")
	ErrUnavailable = errors.New("smtp unavailable")
	ErrTLS         = errors.New("smtp tls")
	// ErrCertificate is the TLS failure of a certificate this side refused (issue #51); errors.Is(err, ErrTLS) holds.
	ErrCertificate    = fmt.Errorf("%w: certificate refused", ErrTLS)
	ErrAuthentication = errors.New("smtp authentication")
	ErrResourceLimit  = errors.New("smtp resource limit")
	// ErrClientAuthDisabled is Exchange Online refusing every SMTP AUTH for the
	// mailbox or tenant ("535 5.7.139 ... SmtpClientAuthentication is disabled").
	// It is not ErrAuthentication: no new token or sign-in fixes it.
	ErrClientAuthDisabled = errors.New("smtp client authentication disabled")
	// ErrMechanismUnavailable is the post-TLS EHLO not advertising the
	// mechanism the credential needs (AUTH PLAIN or AUTH XOAUTH2): no
	// credential was sent. errors.Is also reports ErrAuthentication for it, so
	// a caller with no distinct handling (the Node) keeps treating it as one.
	ErrMechanismUnavailable error = mechanismUnavailableError{}
)

type mechanismUnavailableError struct{}

func (mechanismUnavailableError) Error() string { return "smtp authentication mechanism unavailable" }

// Is reports ErrAuthentication too (see ErrMechanismUnavailable).
func (mechanismUnavailableError) Is(target error) bool { return target == ErrAuthentication }

// Security is how a connection is secured.
type Security uint8

const (
	// SecuritySTARTTLS upgrades a plaintext connection with STARTTLS (port
	// 587). A server that doesn't advertise STARTTLS is refused (ErrProtocol):
	// nothing is ever sent in the clear.
	SecuritySTARTTLS Security = iota
	// SecurityImplicitTLS starts TLS on connect (port 465, RFC 8314).
	SecurityImplicitTLS
	// SecurityOnThisMac is plaintext SMTP to a server on this machine (Proton
	// Mail Bridge, the apps' "On this Mac"). Only a loopback host is accepted
	// ("localhost" or a loopback IP literal), and the connected peer must be a
	// loopback address too; anything else is ErrTLS before a byte is sent. Only
	// a request that asks for it gets it: the Node never selects it.
	SecurityOnThisMac
)

type Endpoint struct {
	Host string
	Port uint16
}
type Options struct {
	DialContext func(context.Context, string, string) (net.Conn, error)
	// TLSConfig supplies the TLS configuration (and its trust anchors) for
	// both implicit TLS and STARTTLS. SecurityOnThisMac doesn't use it.
	TLSConfig func(string) *tls.Config
	// commandDeadline and dataDeadline are package-internal test seams. Zero
	// values retain the fixed production command and DATA deadlines.
	commandDeadline time.Duration
	dataDeadline    time.Duration
	// OnConnection lets the session own and interrupt exactly this fresh socket.
	// It returns a release function called when Submit is finished.
	OnConnection func(net.Conn) func()
	// Security picks implicit TLS, STARTTLS (the zero value) or the loopback
	// plaintext of SecurityOnThisMac.
	Security Security
	// CommandTimeout, when set, bounds each command (its write and each reply
	// line) on its own, as the apps do, instead of the Node's fixed windows
	// (the connection, TLS and authentication under one 30 s deadline, the
	// transaction under DataWindow). The message write gets CommandTimeout
	// plus a second per 128 KiB.
	CommandTimeout time.Duration
	// FinalReplyTimeout, when set, bounds the wait for the reply to the
	// message's final dot (CommandTimeout's otherwise).
	FinalReplyTimeout time.Duration
	// SMTPUTF8Required asks for SMTPUTF8 even when the envelope and header
	// bytes alone don't need it (a server without it gets Unsupported).
	SMTPUTF8Required bool
	// MaxRecipients bounds the envelope's recipients; zero is the Node's
	// DefaultMaxRecipients. The apps' stateless SubmitSMTP allows
	// MaxSchemaRecipients, the core API's bound.
	MaxRecipients int
}

// DefaultMaxRecipients is the Node's recipient bound.
const DefaultMaxRecipients = 256

// MaxSchemaRecipients is core-api-v1's submitEnvelope bound (the apps').
const MaxSchemaRecipients = 1000

func (o Options) maxRecipients() int {
	if o.MaxRecipients > 0 {
		return o.MaxRecipients
	}
	return DefaultMaxRecipients
}

type Result uint8

type Capabilities struct {
	SMTPUTF8 bool
}

const (
	Rejected Result = iota
	Accepted
	DeliveryUncertain
	Unsupported
	// TooLarge: the message is over the SIZE the server advertised (RFC 1870), so it was
	// never offered. Nothing was sent.
	TooLarge
)

// Phase is the step of a submission a failure happened in.
type Phase string

const (
	// PhaseConnect: the dial, the greeting, or a refused plaintext peer.
	PhaseConnect Phase = "connect"
	// PhaseTLS: the STARTTLS command or a TLS handshake.
	PhaseTLS Phase = "tls"
	// PhaseEHLO: an EHLO reply, including a missing STARTTLS advertisement.
	PhaseEHLO Phase = "ehlo"
	PhaseAuth Phase = "auth"
	// PhaseMail: MAIL FROM, or a message refused before it (SIZE, SMTPUTF8).
	PhaseMail Phase = "mail"
	PhaseRcpt Phase = "rcpt"
	// PhaseData: the DATA command, its 354, or writing the message.
	PhaseData Phase = "data"
	// PhaseFinal: the reply to the message's final dot.
	PhaseFinal Phase = "final"
)

// Failure is what a failed submission proves: where it stopped and the
// server's reply there. It is both the error (wrapping its class: ErrAuthentication,
// ErrUnavailable, a context error, …) and, for a Rejected, TooLarge,
// Unsupported or DeliveryUncertain result, Report.Failure. Its Error is its
// class's, so callers that only ask errors.Is see no change.
type Failure struct {
	Phase Phase
	// Code is the reply code (0: no reply).
	Code int
	// EnhancedCode is the reply's RFC 3463 status code ("5.7.8"), or "".
	EnhancedCode string
	// Address is the recipient a RCPT failure was for.
	Address string
	// Reply is the reply's text, its lines joined by CRLF, bounded.
	Reply string
	// Challenged: an XOAUTH2 334 challenge was answered before this reply.
	Challenged bool
	// Cause is the I/O error underneath, when there was one.
	Cause error
	// Err is the class; nil for a result without an error.
	Err error
}

func (f *Failure) Error() string {
	if f == nil || f.Err == nil {
		return "smtp failure"
	}
	return f.Err.Error()
}

func (f *Failure) Unwrap() error {
	if f == nil {
		return nil
	}
	return f.Err
}

// Report is one submission's whole outcome.
type Report struct {
	Result       Result
	Capabilities Capabilities
	// Failure holds the facts of any result other than Accepted, and of an
	// error. Nil on Accepted.
	Failure *Failure
	// FinalReply is the reply text to the message on Accepted.
	FinalReply string
}

// Submit opens one bounded TLS socket (STARTTLS, or implicit TLS when the
// options say so), authenticates, and retains the final DATA response as a
// closed result rather than hiding it in a helper.
func Submit(ctx context.Context, endpoint Endpoint, username, secret string, xoauth bool, from string, recipients []string, message []byte, options Options) (Result, error) {
	result, _, err := SubmitWithCapabilities(ctx, endpoint, username, secret, xoauth, from, recipients, message, options)
	return result, err
}

// SubmitWithCapabilities returns the authenticated post-TLS SMTP snapshot with
// the delivery decision so the provider session can publish only observed
// extension support.
func SubmitWithCapabilities(ctx context.Context, endpoint Endpoint, username, secret string, xoauth bool, from string, recipients []string, message []byte, options Options) (Result, Capabilities, error) {
	report, err := SubmitReport(ctx, endpoint, username, secret, xoauth, from, recipients, message, options)
	return report.Result, report.Capabilities, err
}

// SubmitReport is Submit with the facts of its outcome: the one SMTP
// submission every caller (the Node's session, the core's stateless
// SubmitSMTP) goes through.
func SubmitReport(ctx context.Context, endpoint Endpoint, username, secret string, xoauth bool, from string, recipients []string, message []byte, options Options) (Report, error) {
	if !valid(from) || len(recipients) == 0 || len(recipients) > options.maxRecipients() || len(message) == 0 {
		failure := &Failure{Phase: PhaseMail, Err: ErrProtocol}
		return Report{Result: Rejected, Failure: failure}, failure
	}
	c, finish, err := connectAndAuthenticate(ctx, endpoint, username, secret, xoauth, options)
	if err != nil {
		return Report{Result: Rejected, Failure: asFailure(err)}, err
	}
	defer finish()
	c.utf8Required = options.SMTPUTF8Required
	dataCtx, dataCancel := c.bounded(ctx, options.dataWindow(len(message)))
	defer dataCancel()
	result, err := c.submit(dataCtx, from, recipients, message)
	report := Report{Result: result, Capabilities: Capabilities{SMTPUTF8: c.smtpUTF8}}
	if result == Accepted && err == nil {
		report.FinalReply = c.finalReply
		return report, nil
	}
	report.Failure = c.failure
	if report.Failure == nil {
		report.Failure = asFailure(err)
	}
	return report, err
}

// Probe connects, secures and authenticates exactly as Submit does, then
// QUITs without a transaction. It proves an SMTP setup and credential.
func Probe(ctx context.Context, endpoint Endpoint, username, secret string, xoauth bool, options Options) (Capabilities, error) {
	c, finish, err := connectAndAuthenticate(ctx, endpoint, username, secret, xoauth, options)
	if err != nil {
		return Capabilities{}, err
	}
	defer finish()
	quitCtx, cancel := c.bounded(ctx, options.commandWindow())
	defer cancel()
	c.quit(quitCtx)
	return Capabilities{SMTPUTF8: c.smtpUTF8}, nil
}

func asFailure(err error) *Failure {
	if err == nil {
		return nil
	}
	var failure *Failure
	if errors.As(err, &failure) {
		return failure
	}
	return &Failure{Err: err}
}

func connectAndAuthenticate(ctx context.Context, endpoint Endpoint, username, secret string, xoauth bool, options Options) (*client, func(), error) {
	needsTLS := options.Security != SecurityOnThisMac
	if endpoint.Host == "" || endpoint.Port == 0 || !valid(username) || !ValidSecret(secret, xoauth) || options.DialContext == nil || (needsTLS && options.TLSConfig == nil) || options.Security > SecurityOnThisMac {
		return nil, nil, &Failure{Phase: PhaseConnect, Err: ErrProtocol}
	}
	if !needsTLS && !loopbackHost(endpoint.Host) {
		// Plaintext only ever goes to this machine.
		return nil, nil, &Failure{Phase: PhaseConnect, Err: ErrTLS}
	}
	connectWindow := connectLimit
	if options.CommandTimeout > 0 {
		connectWindow = options.CommandTimeout
	}
	connectCtx, connectCancel := bounded(ctx, connectWindow)
	defer connectCancel()
	conn, err := options.DialContext(connectCtx, "tcp", net.JoinHostPort(endpoint.Host, strconv.Itoa(int(endpoint.Port))))
	if err != nil {
		return nil, nil, &Failure{Phase: PhaseConnect, Err: &netfailure.Error{Kind: netfailure.Of(err), Unavailable: ErrUnavailable}, Cause: err}
	}
	if !needsTLS && !loopbackPeer(conn) {
		_ = conn.Close()
		return nil, nil, &Failure{Phase: PhaseConnect, Err: ErrTLS}
	}
	var release func()
	if options.OnConnection != nil {
		release = options.OnConnection(conn)
	}
	finish := func() {
		_ = conn.Close()
		if release != nil {
			release()
		}
	}
	c := &client{conn: conn, r: bufio.NewReaderSize(conn, maxLineBytes+1), perCommand: options.CommandTimeout, finalReplyLimit: options.FinalReplyTimeout}
	commandCtx, commandCancel := c.bounded(ctx, options.commandWindow())
	switch options.Security {
	case SecurityImplicitTLS:
		err = c.implicitTLS(commandCtx, endpoint.Host, options.TLSConfig)
	case SecurityOnThisMac:
		err = c.plaintext(commandCtx)
	default:
		err = c.startTLS(commandCtx, endpoint.Host, options.TLSConfig)
	}
	if err == nil {
		err = c.auth(commandCtx, username, secret, xoauth)
	}
	commandCancel()
	if err != nil {
		finish()
		return nil, nil, err
	}
	return c, finish, nil
}

// loopbackHost reports whether host names this machine: "localhost" (or the
// fully qualified "localhost.") or a loopback IP literal.
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") || strings.EqualFold(host, "localhost.") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// loopbackPeer reports whether conn is a TCP connection to a loopback address.
func loopbackPeer(conn net.Conn) bool {
	address, ok := conn.RemoteAddr().(*net.TCPAddr)
	return ok && address.IP.IsLoopback()
}

// commandWindow bounds connection, TLS and authentication together; zero (no
// window of its own) when the request bounds each command instead.
func (o Options) commandWindow() time.Duration {
	if o.commandDeadline > 0 {
		return o.commandDeadline
	}
	if o.CommandTimeout > 0 {
		return 0
	}
	return commandLimit
}

// DataWindow bounds the transaction that carries the message: dataLimit plus a second per
// 128 KiB (1 Mbit/s), so a 35 MiB draft gets about 6½ minutes instead of the 2 a small one
// gets.
func DataWindow(messageBytes int) time.Duration {
	return dataLimit + time.Duration(max(messageBytes, 0)/(128<<10))*time.Second
}

// ConnectWindow bounds one Submit before its transaction: the dial, then TLS and
// authentication under one command deadline.
const ConnectWindow = connectLimit + commandLimit

func (o Options) dataWindow(messageBytes int) time.Duration {
	if o.dataDeadline > 0 {
		return o.dataDeadline
	}
	if o.CommandTimeout > 0 {
		return 0
	}
	return DataWindow(messageBytes)
}

type client struct {
	conn           net.Conn
	r              *bufio.Reader
	smtpUTF8       bool
	authMechanisms map[string]struct{}
	// maxSize is the server's advertised SIZE (0: none).
	maxSize int64
	// perCommand bounds each write and reply line when set (Options.CommandTimeout).
	perCommand time.Duration
	// finalReplyLimit bounds the final reply when set (Options.FinalReplyTimeout).
	finalReplyLimit time.Duration
	// utf8Required is Options.SMTPUTF8Required.
	utf8Required bool
	// phase is the step in progress; failure the facts of the last refusal or error.
	phase   Phase
	failure *Failure
	// lastIOError is the I/O error behind the last failed read or write.
	lastIOError error
	finalReply  string
}

// fail records err (from a write or a read) as the failure of the phase in
// progress and returns it as the error.
func (c *client) fail(err error) error {
	if err == nil {
		return nil
	}
	var existing *Failure
	if errors.As(err, &existing) {
		c.failure = existing
		return existing
	}
	c.failure = &Failure{Phase: c.phase, Err: err, Cause: c.lastIOError}
	return c.failure
}

// refuse records a reply that ends the submission (the result says how) and
// returns err (nil for a Rejected result with no error).
func (c *client) refuse(code int, lines []string, address string, err error) error {
	c.failure = &Failure{Phase: c.phase, Code: code, EnhancedCode: enhancedCode(code, lines), Address: address, Reply: replyText(code, lines), Err: err}
	if err == nil {
		return nil
	}
	return c.failure
}

func (c *client) startTLS(ctx context.Context, host string, tlsConfig func(string) *tls.Config) error {
	c.phase = PhaseConnect
	if code, lines, err := c.response(ctx); err != nil {
		return c.fail(err)
	} else if code != 220 {
		return c.refuse(code, lines, "", ErrProtocol)
	}
	c.phase = PhaseEHLO
	if err := c.write(ctx, "EHLO plainpost.local"); err != nil {
		return c.fail(err)
	}
	code, lines, err := c.response(ctx)
	if err != nil {
		return c.fail(err)
	}
	if code/100 != 2 || !hasSTARTTLS(lines) {
		// Never downgrade: a server that doesn't offer STARTTLS gets nothing.
		return c.refuse(code, lines, "", ErrProtocol)
	}
	c.phase = PhaseTLS
	if err := c.write(ctx, "STARTTLS"); err != nil {
		return c.fail(err)
	}
	if code, lines, err := c.response(ctx); err != nil {
		return c.fail(err)
	} else if code != 220 {
		return c.refuse(code, lines, "", ErrProtocol)
	}
	config := tlsConfig(host)
	if config == nil {
		return c.fail(ErrProtocol)
	}
	config = config.Clone()
	config.MinVersion = max(config.MinVersion, uint16(tls.VersionTLS12))
	config.ServerName = host
	config.InsecureSkipVerify = false
	secured := tls.Client(c.conn, config)
	if err := c.handshake(ctx, secured); err != nil {
		return err
	}
	c.conn, c.r = secured, bufio.NewReaderSize(secured, maxLineBytes+1)
	return c.ehlo(ctx)
}

// handshake runs the TLS handshake. When the request bounds each command
// (Options.CommandTimeout) the handshake gets that window too, as a
// connection deadline: a server that accepts and then stays silent fails as
// unavailable with a timeout cause, as a silent reply does, instead of holding
// the whole submission.
func (c *client) handshake(ctx context.Context, secured *tls.Conn) error {
	if c.perCommand > 0 {
		if err := c.deadline(ctx); err != nil {
			return c.fail(err)
		}
	}
	if err := secured.HandshakeContext(ctx); err != nil {
		c.lastIOError = err
		return c.fail(classifyTLSHandshakeFailure(ctx, err))
	}
	return nil
}

// ehlo sends EHLO on the secured (or loopback) connection and records its
// capability snapshot, the only one authentication is selected from.
func (c *client) ehlo(ctx context.Context) error {
	c.phase = PhaseEHLO
	if err := c.write(ctx, "EHLO plainpost.local"); err != nil {
		return c.fail(err)
	}
	code, lines, err := c.response(ctx)
	if err != nil {
		return c.fail(err)
	}
	if code/100 != 2 {
		return c.refuse(code, lines, "", ErrProtocol)
	}
	c.smtpUTF8 = hasSMTPUTF8(lines)
	c.authMechanisms = advertisedAuthMechanisms(lines)
	c.maxSize = advertisedSize(lines)
	return nil
}

// implicitTLS secures the connection before the greeting (RFC 8314), then
// reads the post-TLS EHLO snapshot exactly as startTLS does after its upgrade.
func (c *client) implicitTLS(ctx context.Context, host string, tlsConfig func(string) *tls.Config) error {
	c.phase = PhaseTLS
	config := tlsConfig(host)
	if config == nil {
		return c.fail(ErrProtocol)
	}
	config = config.Clone()
	config.MinVersion = max(config.MinVersion, uint16(tls.VersionTLS12))
	config.ServerName = host
	config.InsecureSkipVerify = false
	secured := tls.Client(c.conn, config)
	if err := c.handshake(ctx, secured); err != nil {
		return err
	}
	c.conn, c.r = secured, bufio.NewReaderSize(secured, maxLineBytes+1)
	return c.greetingThenEHLO(ctx)
}

// plaintext is SecurityOnThisMac: the greeting and EHLO on the loopback
// connection connectAndAuthenticate already checked.
func (c *client) plaintext(ctx context.Context) error {
	return c.greetingThenEHLO(ctx)
}

func (c *client) greetingThenEHLO(ctx context.Context) error {
	c.phase = PhaseConnect
	if code, lines, err := c.response(ctx); err != nil {
		return c.fail(err)
	} else if code != 220 {
		return c.refuse(code, lines, "", ErrProtocol)
	}
	return c.ehlo(ctx)
}

func classifyTLSHandshakeFailure(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) {
		return ErrUnavailable
	}
	if netfailure.CertificateRefused(err) {
		return ErrCertificate
	}
	return ErrTLS
}

func (c *client) auth(ctx context.Context, user, secret string, xoauth bool) error {
	c.phase = PhaseAuth
	wantedMechanism := "PLAIN"
	if xoauth {
		wantedMechanism = "XOAUTH2"
	}
	if _, advertised := c.authMechanisms[wantedMechanism]; !advertised {
		return c.fail(ErrMechanismUnavailable)
	}
	var command string
	if xoauth {
		command = "AUTH XOAUTH2 " + base64.StdEncoding.EncodeToString([]byte("user="+user+"\x01auth=Bearer "+secret+"\x01\x01"))
	} else {
		mechanism, response, err := sasl.NewPlainClient("", user, secret).Start()
		if err != nil || mechanism != sasl.Plain {
			return c.fail(ErrProtocol)
		}
		command = "AUTH " + mechanism + " " + base64.StdEncoding.EncodeToString(response)
	}
	if err := c.write(ctx, command); err != nil {
		return c.fail(err)
	}
	code, lines, err := c.response(ctx)
	challenged := false
	if err == nil && xoauth && code == 334 {
		// Google's XOAUTH2 error challenge (base64 JSON): answer with an empty
		// line and the server finishes with its real reply (RFC 7628 3.2.3).
		challenged = true
		if err = c.write(ctx, ""); err == nil {
			code, lines, err = c.response(ctx)
		}
	}
	var class error
	switch {
	case err != nil:
		// The answer was lost; that says nothing about the credential.
		failure := c.fail(err)
		c.failure.Challenged = challenged
		return failure
	case code/100 == 2:
		return nil
	case code/100 == 4:
		// 454 and friends: a temporary server failure (RFC 4954 section 6).
		class = ErrUnavailable
	case clientAuthDisabled(code, lines):
		class = ErrClientAuthDisabled
	default:
		class = ErrAuthentication
	}
	failure := c.refuse(code, lines, "", class)
	c.failure.Challenged = challenged
	return failure
}

// clientAuthDisabled recognises Exchange Online's refusal of SMTP AUTH itself:
// the enhanced code 5.7.139, or its "SmtpClientAuthentication is disabled" text.
func clientAuthDisabled(code int, lines []string) bool {
	if code != 535 {
		return false
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "5.7.139") || strings.Contains(strings.ToLower(line), "smtpclientauthentication is disabled") {
			return true
		}
	}
	return false
}
func (c *client) submit(ctx context.Context, from string, recipients []string, message []byte) (Result, error) {
	c.phase = PhaseMail
	// Over the advertised SIZE the server would refuse it after the whole DATA phase (up to
	// 35 MiB on the wire) or cut it off: never offered, provably not sent.
	if c.maxSize > 0 && int64(len(message)) > c.maxSize {
		c.failure = &Failure{Phase: PhaseMail}
		c.quit(ctx)
		return TooLarge, nil
	}
	requiresUTF8 := c.utf8Required || requiresSMTPUTF8(from, recipients, message)
	options := gosmtp.MailOptions{UTF8: requiresUTF8}
	if options.UTF8 && !c.smtpUTF8 {
		c.failure = &Failure{Phase: PhaseMail}
		c.quit(ctx)
		return Unsupported, nil
	}
	mailCommand := "MAIL FROM:<" + from + ">"
	if options.UTF8 {
		mailCommand += " SMTPUTF8"
	}
	if err := c.write(ctx, mailCommand); err != nil {
		return Rejected, c.fail(err)
	}
	if code, lines, err := c.response(ctx); err != nil {
		return Rejected, c.fail(err)
	} else if code/100 != 2 {
		_ = c.refuse(code, lines, "", nil)
		c.quit(ctx)
		return Rejected, nil
	}
	c.phase = PhaseRcpt
	for _, recipient := range recipients {
		if !valid(recipient) {
			c.failure = &Failure{Phase: PhaseRcpt, Address: recipient, Err: ErrProtocol}
			failure := c.failure
			_ = c.reset(ctx)
			c.quit(ctx)
			return Rejected, failure
		}
		if err := c.write(ctx, "RCPT TO:<"+recipient+">"); err != nil {
			return Rejected, c.failAt(err, recipient)
		}
		if code, lines, err := c.response(ctx); err != nil {
			return Rejected, c.failAt(err, recipient)
		} else if code/100 != 2 {
			_ = c.refuse(code, lines, recipient, nil)
			failure := c.failure
			_ = c.reset(ctx)
			c.quit(ctx)
			c.failure = failure
			return Rejected, nil
		}
	}
	c.phase = PhaseData
	if err := c.write(ctx, "DATA"); err != nil {
		return Rejected, c.fail(err)
	}
	if code, lines, err := c.response(ctx); err != nil {
		return Rejected, c.fail(err)
	} else if code != 354 {
		_ = c.refuse(code, lines, "", nil)
		c.quit(ctx)
		return Rejected, nil
	}
	stuffed := dotStuff(message)
	limit := c.perCommand
	if limit > 0 {
		// The message's write: a command's time plus a second per 128 KiB.
		limit += time.Duration(len(stuffed)/(128<<10)) * time.Second
	}
	if err := c.deadlineWithin(ctx, limit); err != nil {
		c.failure = &Failure{Phase: PhaseData, Cause: err}
		return DeliveryUncertain, nil
	}
	if _, err := c.conn.Write(stuffed); err != nil {
		c.failure = &Failure{Phase: PhaseData, Cause: err}
		return DeliveryUncertain, nil
	}
	c.phase = PhaseFinal
	if c.finalReplyLimit > 0 {
		c.perCommand = c.finalReplyLimit
	}
	code, lines, err := c.response(ctx)
	if err != nil {
		cause := c.lastIOError
		if cause == nil {
			cause = err
		}
		c.failure = &Failure{Phase: PhaseFinal, Cause: cause}
		return DeliveryUncertain, nil
	}
	if code/100 != 2 {
		_ = c.refuse(code, lines, "", nil)
		failure := c.failure
		c.quit(ctx)
		c.failure = failure
		return Rejected, nil
	}
	c.finalReply = replyText(code, lines)
	// The final 2xx reply is the acceptance boundary. QUIT is best-effort
	// cleanup only: a failed write or dropped 221 cannot revise Accepted.
	c.quit(ctx)
	return Accepted, nil
}

// failAt is fail for a RCPT step, naming its recipient.
func (c *client) failAt(err error, address string) error {
	failure := c.fail(err)
	c.failure.Address = address
	return failure
}

func (c *client) quit(ctx context.Context) {
	if c == nil || c.conn == nil {
		return
	}
	if err := c.write(ctx, "QUIT"); err != nil {
		return
	}
	_, _, _ = c.response(ctx)
}

// reset abandons an envelope that reached MAIL FROM but cannot safely reach
// DATA.  Closing a connection also aborts a transaction, but an explicit RSET
// makes the atomicity boundary observable and prevents a pooled/test transport
// from retaining accepted recipients after a later RCPT rejection.
func (c *client) reset(ctx context.Context) error {
	if err := c.write(ctx, "RSET"); err != nil {
		return err
	}
	code, _, err := c.response(ctx)
	if err != nil || code/100 != 2 {
		return ErrProtocol
	}
	return nil
}
func (c *client) write(ctx context.Context, line string) error {
	if err := c.deadline(ctx); err != nil {
		return err
	}
	if _, err := io.WriteString(c.conn, line+"\r\n"); err != nil {
		c.lastIOError = err
		if contextErr := ctx.Err(); contextErr != nil {
			return contextErr
		}
		return ErrUnavailable
	}
	return nil
}
func (c *client) response(ctx context.Context) (int, []string, error) {
	var lines []string
	aggregate := 0
	for {
		if err := c.deadline(ctx); err != nil {
			return 0, nil, err
		}
		line, err := c.r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) || len(line) > maxLineBytes {
			return 0, nil, ErrResourceLimit
		}
		if err != nil {
			c.lastIOError = err
			if contextErr := ctx.Err(); contextErr != nil {
				return 0, nil, contextErr
			}
			return 0, nil, ErrUnavailable
		}
		if len(line) < 5 || !strings.HasSuffix(string(line), "\r\n") {
			return 0, nil, ErrUnavailable
		}
		code, separator, text, ok := replyLine(line[:len(line)-2])
		if !ok {
			return 0, nil, ErrProtocol
		}
		lines = append(lines, text)
		aggregate += len(line)
		if len(lines) > maxResponseLines || aggregate > maxResponseBytes {
			return 0, nil, ErrProtocol
		}
		if separator == ' ' {
			return code, lines, nil
		}
		if separator != '-' {
			return 0, nil, ErrProtocol
		}
	}
}

// replyLine splits one reply line, its CRLF removed, into its three-digit code, its separator (' ' on the last line,
// '-' before another) and its text (PRV-2). RFC 5321 §4.2 lets a reply line carry no text at all ("250"), which is a
// last line; a code that isn't three ASCII digits is not a reply (strconv.Atoi took "+25" or "-25").
func replyLine(body []byte) (code int, separator byte, text string, ok bool) {
	if len(body) < 3 {
		return 0, 0, "", false
	}
	for _, digit := range body[:3] {
		if digit < '0' || digit > '9' {
			return 0, 0, "", false
		}
		code = code*10 + int(digit-'0')
	}
	if len(body) == 3 {
		return code, ' ', "", true
	}
	return code, body[3], string(body[4:]), true
}
func (c *client) deadline(ctx context.Context) error {
	return c.deadlineWithin(ctx, c.perCommand)
}

// deadlineWithin sets the connection's deadline to ctx's, or limit from now
// when that is sooner (limit 0: ctx's alone, or commandLimit without one).
func (c *client) deadlineWithin(ctx context.Context, limit time.Duration) error {
	if err := ctx.Err(); err != nil {
		_ = c.conn.Close()
		return err
	}
	d, ok := ctx.Deadline()
	if limit > 0 {
		if own := time.Now().Add(limit); !ok || own.Before(d) {
			d, ok = own, true
		}
	}
	if !ok {
		d = time.Now().Add(commandLimit)
	}
	if err := c.conn.SetDeadline(d); err != nil {
		return ErrUnavailable
	}
	return nil
}
func (c *client) bounded(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := bounded(parent, limit)
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-ctx.Done():
			_ = c.conn.Close()
		case <-done:
		}
	}()
	return ctx, func() { close(done); <-exited; cancel() }
}

// bounded is parent with a deadline limit from now (or parent's, if sooner);
// limit 0 adds none.
func bounded(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if limit <= 0 {
		return context.WithCancel(parent)
	}
	deadline := time.Now().Add(limit)
	if existing, ok := parent.Deadline(); ok && existing.Before(deadline) {
		deadline = existing
	}
	return context.WithDeadline(parent, deadline)
}

// dotStuff frames message for DATA: every line ending (CRLF, a bare LF or a
// bare CR) becomes CRLF, as the apps always sent it, then each line starting
// with a dot gets another (RFC 5321 4.5.2), and the terminator follows.
func dotStuff(message []byte) []byte {
	result := normalizeLineEndings(message)
	if bytes.HasPrefix(result, []byte(".")) {
		result = append([]byte("."), result...)
	}
	result = bytes.ReplaceAll(result, []byte("\r\n."), []byte("\r\n.."))
	if !bytes.HasSuffix(result, []byte("\r\n")) {
		result = append(result, '\r', '\n')
	}
	return append(result, '.', '\r', '\n')
}

// normalizeLineEndings returns a copy of message with each bare LF and bare
// CR turned into CRLF.
func normalizeLineEndings(message []byte) []byte {
	result := make([]byte, 0, len(message)+len(message)/64+2)
	for index := 0; index < len(message); index++ {
		switch value := message[index]; value {
		case '\r':
			result = append(result, '\r', '\n')
			if index+1 < len(message) && message[index+1] == '\n' {
				index++
			}
		case '\n':
			result = append(result, '\r', '\n')
		default:
			result = append(result, value)
		}
	}
	return result
}

// enhancedCode is the reply's RFC 3463 status code: the first line's text
// starting "class.subject.detail" with the class of code, or "".
func enhancedCode(code int, lines []string) string {
	for _, line := range lines {
		field, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		parts := strings.Split(field, ".")
		if len(parts) != 3 || len(parts[0]) != 1 || parts[0][0] != byte('0'+code/100) {
			continue
		}
		ok := true
		for _, part := range parts[1:] {
			if len(part) == 0 || len(part) > 3 || strings.Trim(part, "0123456789") != "" {
				ok = false
			}
		}
		if ok {
			return field
		}
	}
	return ""
}

// replyText is the reply as it was received, its lines joined by CRLF,
// bounded to maxReplyText bytes.
func replyText(code int, lines []string) string {
	var builder strings.Builder
	prefix := strconv.Itoa(code)
	for index, line := range lines {
		if index > 0 {
			builder.WriteString("\r\n")
		}
		separator := "-"
		if index == len(lines)-1 {
			separator = " "
		}
		builder.WriteString(prefix + separator + line)
		if builder.Len() > maxReplyText {
			break
		}
	}
	text := builder.String()
	if len(text) > maxReplyText {
		text = text[:maxReplyText]
	}
	return text
}

func hasSTARTTLS(lines []string) bool {
	for _, line := range lines {
		if strings.EqualFold(strings.TrimSpace(line), "STARTTLS") {
			return true
		}
	}
	return false
}

// advertisedSize is the post-TLS EHLO's SIZE limit in bytes (RFC 1870); 0 when none is
// advertised or it is "SIZE" / "SIZE 0" (no fixed limit).
func advertisedSize(lines []string) int64 {
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.EqualFold(fields[0], "SIZE") {
			if size, err := strconv.ParseInt(fields[1], 10, 64); err == nil && size > 0 {
				return size
			}
		}
	}
	return 0
}

func hasSMTPUTF8(lines []string) bool {
	for _, line := range lines {
		if strings.EqualFold(strings.TrimSpace(line), "SMTPUTF8") {
			return true
		}
	}
	return false
}

// advertisedAuthMechanisms records the authenticated EHLO snapshot. SMTP
// authentication is selected only from this post-TLS advertisement; the
// pre-TLS capability list cannot authorize a credential-bearing command.
func advertisedAuthMechanisms(lines []string) map[string]struct{} {
	result := make(map[string]struct{})
	for _, line := range lines {
		fields := strings.Fields(strings.ToUpper(line))
		if len(fields) < 2 || fields[0] != "AUTH" {
			continue
		}
		for _, mechanism := range fields[1:] {
			result[mechanism] = struct{}{}
		}
	}
	return result
}
func requiresSMTPUTF8(from string, recipients []string, message []byte) bool {
	for _, value := range append(append([]string{from}, recipients...), string(message[:headerEnd(message)])) {
		for i := range value {
			if value[i] > 0x7f {
				return true
			}
		}
	}
	return false
}
func headerEnd(message []byte) int {
	if index := bytes.Index(message, []byte("\r\n\r\n")); index >= 0 {
		return index
	}
	return len(message)
}
func valid(value string) bool {
	return value != "" && len(value) <= 512 && !strings.ContainsAny(value, "\r\n<>\x00")
}

// MaxSecretBytes is core-api-v1's bound on a password or an access token.
const MaxSecretBytes = 16 << 10

// ValidSecret is the one rule for a credential's secret, the Node's and the
// apps'. Both go on the wire base64-encoded, so neither can inject a command
// line. A PLAIN password may hold anything but NUL, PLAIN's field separator
// (the apps' rule before Spec A phase 3). An XOAUTH2 access token (a Microsoft
// JWT is 1-2.5 KB) may hold no control character (\x01 is the SASL field
// separator) and no space (XOAUTH2.initialClientResponse).
func ValidSecret(secret string, xoauth bool) bool {
	if secret == "" || len(secret) > MaxSecretBytes {
		return false
	}
	if !xoauth {
		return !strings.Contains(secret, "\x00")
	}
	for i := 0; i < len(secret); i++ {
		if b := secret[i]; b < 0x20 || b == 0x7f || b == ' ' {
			return false
		}
	}
	return true
}
