// Package wire owns the live IMAP wire protocol used by the provider adapter.
// It deliberately exposes only bounded, Plainpost-neutral values to its parent.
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
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-sasl"

	"github.com/allhappy-labs/plainpost/services/core/provider/netfailure"
)

const commandLimit = 30 * time.Second
const fetchLimit = 2 * time.Minute
const connectLimit = 10 * time.Second
const idleLeaseLimit = 25 * time.Minute
const maxResponseLines = 65536
const maxResponseBytes = 8 << 20

// AppendWindow is how long one APPEND may take: the fetch limit plus a second per 128 KiB
// (1 Mbit/s), so a 35 MiB draft gets about 6½ minutes instead of the 2 a small one gets.
func AppendWindow(messageBytes int) time.Duration {
	return fetchLimit + time.Duration(messageBytes/(128<<10))*time.Second
}

// ConnectWindow bounds opening an authenticated session: the dial, then TLS and the
// login under one command deadline. CommandWindow bounds one ordinary command.
const (
	ConnectWindow = connectLimit + commandLimit
	CommandWindow = commandLimit
	FetchWindow   = fetchLimit
)

// MaxAppendBytes bounds one APPEND literal: provider.MaxMessageBytes (35 MiB), the
// largest Node draft. The package cannot import provider; a provider test pins the two.
const MaxAppendBytes = 35 << 20
const maxLineBytes = 64 << 10

// readBufferBytes sizes each connection's read buffer. A Node keeps two
// connections open per idle mailbox, so this buffer is paid once per
// connection for as long as the account stays connected. Nearly every response
// line (status, CAPABILITY, LIST, a FETCH of flags or labels) fits in 4 KiB,
// bufio's own default and one memory page. A longer line, up to maxLineBytes,
// is gathered on demand by readRawLine, and a literal larger than the buffer is
// read straight from the connection into the caller's slice, so a bigger
// buffer would only hold memory while the connection sits in IDLE.
const readBufferBytes = 4 << 10

var (
	ErrProtocol       = errors.New("imap protocol")
	ErrAuthentication = errors.New("imap authentication")
	ErrUnavailable    = errors.New("imap unavailable")
	// ErrTLS is distinct from a dial/read outage: callers must surface a
	// rejected certificate as a non-retryable security error.
	ErrTLS = errors.New("imap TLS rejected")
	// ErrCertificate is the TLS failure of a certificate this side refused (issue #51): errors.Is(err, ErrTLS) holds
	// too, but it doesn't heal on its own, so it is shown at once rather than retried until it lasts.
	ErrCertificate   = fmt.Errorf("%w: certificate refused", ErrTLS)
	ErrResourceLimit = errors.New("imap resource limit")
	// ErrMessageMissing is a UID FETCH that completed without the requested
	// data: the message was expunged after the caller learned its UID.
	ErrMessageMissing = errors.New("imap message missing")
	ErrUnsupported    = errors.New("imap unsupported")
	// ErrPreconditionFailed is the provider-neutral meaning of a CONDSTORE
	// MODIFIED response. Its caller decides the domain outcome rather than
	// treating an expected optimistic-concurrency conflict as a bad protocol.
	ErrPreconditionFailed = errors.New("imap precondition failed")
	// ErrIdleEnded is an IDLE whose lease ended with a clean DONE: its
	// connection is ready for the next command. It is also ErrUnavailable,
	// as every ended lease used to be.
	ErrIdleEnded error = idleEnded{}
)

type idleEnded struct{}

func (idleEnded) Error() string        { return ErrUnavailable.Error() }
func (idleEnded) Is(target error) bool { return target == ErrUnavailable }

type Endpoint struct {
	Host string
	Port uint16
}

type Options struct {
	DialContext func(context.Context, string, string) (net.Conn, error)
	TLSConfig   func(string) *tls.Config
	// StartTLS connects in plaintext (port 143) and upgrades with STARTTLS
	// before any credential is sent. False is implicit TLS (port 993).
	StartTLS bool
}

type Capabilities struct {
	XGMExt1    bool
	Idle       bool
	Move       bool
	UIDPlus    bool
	UIDExpunge bool
	Condstore  bool
	QResync    bool
	// SpecialUse and ListExtended together permit LIST ... RETURN
	// (SPECIAL-USE); a server lacking either answers that form BAD.
	SpecialUse   bool
	ListExtended bool
	StartTLS     bool
}

type Client struct {
	conn net.Conn
	r    *bufio.Reader
	tag  uint64
	caps Capabilities
	// selected is the argument of the last SELECT the server took (the quoted mailbox and any parameters); ""
	// once another SELECT, EXAMINE, CLOSE or UNSELECT is sent, as RFC 3501 deselects even on a refusal.
	selected string
	// taggedOK is the tagged OK line of the last command that succeeded (CommandTagged's).
	taggedOK string
	// qresync: the server answered ENABLE QRESYNC with ENABLED QRESYNC on this connection.
	qresync bool
}

// EnableQResync sends ENABLE QRESYNC (RFC 7162) to a server that advertises it, and reports whether the server
// enabled it. It belongs right after sign-in: ENABLE is refused once a mailbox is selected. From then on the
// connection reports expunges as VANISHED, and UID FETCH takes the VANISHED modifier.
func (c *Client) EnableQResync(ctx context.Context) (bool, error) {
	if c == nil || !c.caps.QResync {
		return false, nil
	}
	lines, err := c.Command(ctx, "ENABLE QRESYNC")
	if err != nil {
		return false, err
	}
	for _, line := range lines {
		fields := strings.Fields(strings.ToUpper(line))
		if len(fields) < 3 || fields[0] != "*" || fields[1] != "ENABLED" {
			continue
		}
		for _, field := range fields[2:] {
			if field == "QRESYNC" {
				c.qresync = true
			}
		}
	}
	return c.qresync, nil
}

// QResyncEnabled reports whether QRESYNC is enabled on this connection (EnableQResync).
func (c *Client) QResyncEnabled() bool { return c != nil && c.qresync }

// AppendResult is the bounded provider identity assigned by a successful
// APPENDUID response. An empty UID means the server accepted APPEND without
// advertising or returning UIDPLUS metadata.
type AppendResult struct {
	// UIDValidity and UID are APPENDUID's (RFC 4315): the UID is a coordinate under that UIDVALIDITY only.
	UIDValidity string
	UID         string
}

// Authenticate proves the greeting, executes CAPABILITY before credentials,
// and then uses the selected authentication mechanism. A caller owns Close.
func Authenticate(ctx context.Context, connection net.Conn, username, credential string, xoauth bool) (*Client, error) {
	if connection == nil || !validInput(username) || !validInput(credential) {
		return nil, ErrProtocol
	}
	c := &Client{conn: connection, r: bufio.NewReaderSize(connection, readBufferBytes)}
	greeting, err := c.readLine(ctx)
	if err != nil {
		return nil, err
	}
	if err := c.greeting(greeting); err != nil {
		return nil, err
	}
	if err := c.authenticate(ctx, username, credential, xoauth); err != nil {
		return nil, err
	}
	return c, nil
}

// authenticate runs on a connection whose greeting (and, for STARTTLS, the TLS
// upgrade) is already done.
func (c *Client) authenticate(ctx context.Context, username, credential string, xoauth bool) error {
	commandCtx, cancel := c.bounded(ctx, commandLimit)
	defer cancel()
	lines, err := c.command(commandCtx, "CAPABILITY")
	if err != nil {
		return err
	}
	c.caps = parseCapabilities(lines)
	if xoauth {
		if !c.hasXOAUTH2(lines) {
			return ErrUnsupported
		}
		payload := base64.StdEncoding.EncodeToString([]byte("user=" + username + "\x01auth=Bearer " + credential + "\x01\x01"))
		// With SASL-IR (RFC 4959) the initial response rides on the command;
		// without it the token follows the server's first continuation.
		command, pending := "AUTHENTICATE XOAUTH2 "+payload, ""
		if !hasCapability(lines, "SASL-IR") {
			command, pending = "AUTHENTICATE XOAUTH2", payload
		}
		challenged := false
		readLine := func(ctx context.Context) (string, error) {
			return c.readAnsweringChallenge(ctx, &pending, &challenged)
		}
		if _, err := c.commandReading(commandCtx, command, readLine); err != nil {
			return xoauth2Failure(err, challenged)
		}
	} else if _, err := c.command(commandCtx, "LOGIN "+Quote(username)+" "+Quote(credential)); err != nil {
		return loginFailure(err)
	}
	// Capabilities can change after authentication (notably Gmail's X-GM-EXT-1),
	// so only the post-auth response is published to callers.
	lines, err = c.command(commandCtx, "CAPABILITY")
	if err != nil {
		return err
	}
	c.caps = parseCapabilities(lines)
	return nil
}

// loginFailure classifies a failed LOGIN or AUTHENTICATE. Only a tagged NO
// that blames the credential (RFC 5530 AUTHENTICATIONFAILED, AUTHORIZATIONFAILED,
// EXPIRED, or no response code at all) is an authentication failure. A server
// that is busy, over a connection limit, in use or broken, and one that hangs up
// (BYE, then EOF) is an outage the caller retries; a BAD is a protocol failure.
// provider-failure-v1 imap-login-refusals pins the LOGIN half with Swift's
// IMAPClient.loginRefusal.
func loginFailure(err error) error {
	var failure *TaggedFailure
	if !errors.As(err, &failure) {
		// ErrProtocol here is an unexpected continuation (a third "+" during
		// XOAUTH2), as IMAPClient's protocolError.
		if errors.Is(err, ErrResourceLimit) || errors.Is(err, ErrPreconditionFailed) || errors.Is(err, ErrProtocol) {
			return ErrProtocol
		}
		return ErrUnavailable
	}
	if failure.Status == "BAD" {
		return ErrProtocol
	}
	switch failure.Code {
	case "UNAVAILABLE", "LIMIT", "INUSE", "SERVERBUG", "OVERQUOTA":
		return ErrUnavailable
	}
	return ErrAuthentication
}

// webLoginRefusalText is Gmail's durable "re-approve this grant in a browser"
// wording, sent as free text beside [ALERT] or [WEBALERT].
const webLoginRefusalText = "log in via your web browser"

// xoauth2Failure classifies a refused AUTHENTICATE XOAUTH2 as the apps do
// (IMAPClient.xoauth2Refusal; provider-failure-v1 imap-xoauth2-refusals). Only
// a credential refusal may drive token refresh and reauthorization:
//   - [LIMIT] or [INUSE] is a connection limit, even after the SASL error
//     challenge (the challenge is Gmail's generic "did not complete");
//   - [WEBALERT …] or "log in via your web browser" is a grant Gmail wants
//     re-approved in a browser: it never clears by itself, a credential refusal;
//   - after the challenge, any other NO is a credential refusal, as is an
//     RFC 5530 AUTHENTICATIONFAILED, AUTHORIZATIONFAILED or EXPIRED;
//   - every other NO (Gmail sends its load refusals as [ALERT] too, and a bare
//     NO) is temporary.
func xoauth2Failure(err error, challenged bool) error {
	var failure *TaggedFailure
	if !errors.As(err, &failure) || failure.Status == "BAD" {
		return loginFailure(err)
	}
	switch failure.Code {
	case "LIMIT", "INUSE":
		return ErrUnavailable
	case "WEBALERT":
		return ErrAuthentication
	}
	if strings.Contains(strings.ToLower(failure.Text), webLoginRefusalText) || challenged {
		return ErrAuthentication
	}
	switch failure.Code {
	case "AUTHENTICATIONFAILED", "AUTHORIZATIONFAILED", "EXPIRED":
		return ErrAuthentication
	}
	return ErrUnavailable
}

// CanonicalUID uses the pinned IMAP model to keep every emitted UID in its
// canonical positive-decimal protocol representation without leaking that type.
func CanonicalUID(value uint32) string { return imap.UIDSetNum(imap.UID(value)).String() }

func plainInitialResponse(username, secret string) ([]byte, error) {
	_, response, err := sasl.NewPlainClient("", username, secret).Start()
	return response, err
}

func DialAndAuthenticate(ctx context.Context, endpoint Endpoint, username, credential string, xoauth bool, options Options) (*Client, error) {
	if endpoint.Host == "" || endpoint.Port == 0 || options.DialContext == nil || options.TLSConfig == nil {
		return nil, ErrProtocol
	}
	if !validInput(username) || !validInput(credential) {
		return nil, ErrProtocol
	}
	connectCtx, cancel := context.WithTimeout(ctx, connectLimit)
	defer cancel()
	connection, err := options.DialContext(connectCtx, "tcp", net.JoinHostPort(endpoint.Host, strconv.Itoa(int(endpoint.Port))))
	if err != nil {
		return nil, &netfailure.Error{Kind: netfailure.Of(err), Unavailable: ErrUnavailable}
	}
	config := options.TLSConfig(endpoint.Host)
	if config == nil {
		_ = connection.Close()
		return nil, ErrProtocol
	}
	config = config.Clone()
	config.MinVersion = max(config.MinVersion, uint16(tls.VersionTLS12))
	config.ServerName = endpoint.Host
	config.InsecureSkipVerify = false
	if options.StartTLS {
		reader, err := startTLS(connectCtx, connection)
		if err != nil {
			_ = connection.Close()
			return nil, err
		}
		secured := tls.Client(connection, config)
		if err := secured.HandshakeContext(connectCtx); err != nil {
			_ = connection.Close()
			return nil, handshakeFailure(connectCtx, err)
		}
		// RFC 3501 6.2.1: no greeting follows the upgrade, and every
		// pre-TLS capability is discarded. startTLS proved the plaintext reader
		// empty, so its buffer is reused for the TLS stream rather than a second
		// one allocated.
		reader.Reset(secured)
		client := &Client{conn: secured, r: reader}
		if err := client.authenticate(ctx, username, credential, xoauth); err != nil {
			_ = secured.Close()
			return nil, err
		}
		return client, nil
	}
	secured := tls.Client(connection, config)
	if err := secured.HandshakeContext(connectCtx); err != nil {
		_ = connection.Close()
		return nil, handshakeFailure(connectCtx, err)
	}
	client, err := Authenticate(ctx, secured, username, credential, xoauth)
	if err != nil {
		_ = secured.Close()
		return nil, err
	}
	return client, nil
}

// handshakeFailure tells a handshake the network broke (reset, timed out or
// cancelled), which is unavailable and retried, from one the server or its
// certificate refused, which is ErrTLS. A peer that hangs up mid-handshake
// stays ErrTLS, as in the SMTP client: a legacy server refusing TLS 1.2 does
// that.
func handshakeFailure(ctx context.Context, err error) error {
	var networkErr net.Error
	if ctx.Err() != nil || errors.As(err, &networkErr) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) {
		return &netfailure.Error{Kind: netfailure.Of(err), Unavailable: ErrUnavailable}
	}
	if netfailure.CertificateRefused(err) {
		return ErrCertificate
	}
	return ErrTLS
}

// startTLS reads the plaintext greeting and upgrades a port-143 connection. A
// server that does not advertise STARTTLS is refused as a TLS failure: no
// credential is ever sent in plaintext. It returns the plaintext reader, empty,
// for the caller to reset onto the TLS connection.
func startTLS(ctx context.Context, connection net.Conn) (*bufio.Reader, error) {
	plain := &Client{conn: connection, r: bufio.NewReaderSize(connection, readBufferBytes)}
	greeting, err := plain.readLine(ctx)
	if err != nil {
		return nil, err
	}
	if err := plain.greeting(greeting); err != nil {
		return nil, err
	}
	lines, err := plain.command(ctx, "CAPABILITY")
	if err != nil {
		return nil, err
	}
	if !parseCapabilities(lines).StartTLS {
		return nil, ErrTLS
	}
	if _, err := plain.command(ctx, "STARTTLS"); err != nil {
		var failure *TaggedFailure
		if errors.As(err, &failure) {
			return nil, ErrTLS
		}
		return nil, err
	}
	// Bytes the server sent after its OK, before the handshake, would be read
	// as if they came over TLS (CVE-2011-0411 style injection).
	if plain.r.Buffered() != 0 {
		return nil, ErrProtocol
	}
	return plain.r, nil
}

func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}
func (c *Client) Capabilities() Capabilities {
	if c == nil {
		return Capabilities{}
	}
	return c.caps
}

func (c *Client) Command(ctx context.Context, command string) ([]string, error) {
	if c == nil || command == "" || strings.ContainsAny(command, "\r\n\x00") {
		return nil, ErrProtocol
	}
	commandCtx, cancel := c.bounded(ctx, commandLimit)
	defer cancel()
	return c.command(commandCtx, command)
}

// CommandTagged is Command that also returns the tagged OK line, whose response code some
// commands answer on (UID COPY's COPYUID, RFC 4315 §3).
func (c *Client) CommandTagged(ctx context.Context, command string) ([]string, string, error) {
	if c == nil || command == "" || strings.ContainsAny(command, "\r\n\x00") {
		return nil, "", ErrProtocol
	}
	commandCtx, cancel := c.bounded(ctx, commandLimit)
	defer cancel()
	c.taggedOK = ""
	lines, err := c.command(commandCtx, command)
	if err != nil {
		return nil, "", err
	}
	return lines, c.taggedOK, nil
}

// maxSearchUIDs bounds one UID SEARCH answer. A mailbox past it is a genuine
// resource limit: the sync plan needs the whole membership in memory.
const maxSearchUIDs = 1 << 21

// UIDSearch runs "UID SEARCH <criteria>" and returns the UIDs of its single
// untagged SEARCH response, in server order. A big mailbox answers with one
// physical line far past maxLineBytes (about 9,000 UIDs fill 64 KiB), so the
// SEARCH line is parsed one read buffer at a time rather than held as one string;
// every other response line keeps the ordinary line bound. UIDs must be
// canonical nonzero 32-bit values; the caller rejects repeats.
func (c *Client) UIDSearch(ctx context.Context, criteria string) ([]uint32, error) {
	if c == nil || criteria == "" || strings.ContainsAny(criteria, "\r\n\x00") {
		return nil, ErrProtocol
	}
	searchCtx, cancel := c.bounded(ctx, fetchLimit)
	defer cancel()
	c.tag++
	tag := fmt.Sprintf("A%04d", c.tag)
	if err := c.write(searchCtx, tag+" UID SEARCH "+criteria+"\r\n"); err != nil {
		return nil, err
	}
	return c.readSearchResponse(searchCtx, tag)
}

// MaxSearchLiteralBytes bounds the text UIDSearchLiteral sends.
const MaxSearchLiteralBytes = 4 << 10

// UIDSearchLiteral runs "UID SEARCH CHARSET UTF-8 <key> {n}" and sends text as
// the one synchronizing literal, so the text can never be read as search
// syntax. n is the byte length of text's UTF-8 encoding. The literal bytes go
// out only after the server's "+" continuation; a tagged answer instead of
// "+" (a refused charset, say) is returned as that failure with nothing sent.
// key is TEXT or X-GM-RAW. text must be nonempty valid UTF-8 of at most
// MaxSearchLiteralBytes without control characters. The answer is read by the
// same bounded parser as UIDSearch.
func (c *Client) UIDSearchLiteral(ctx context.Context, key string, text string) ([]uint32, error) {
	if c == nil || key != "TEXT" && key != "X-GM-RAW" || !validSearchLiteral(text) {
		return nil, ErrProtocol
	}
	searchCtx, cancel := c.bounded(ctx, fetchLimit)
	defer cancel()
	c.tag++
	tag := fmt.Sprintf("A%04d", c.tag)
	if err := c.write(searchCtx, tag+" UID SEARCH CHARSET UTF-8 "+key+" {"+strconv.Itoa(len(text))+"}\r\n"); err != nil {
		return nil, err
	}
	for untagged := 0; ; untagged++ {
		line, err := c.readLine(searchCtx)
		if err != nil {
			return nil, err
		}
		switch {
		case strings.HasPrefix(line, "+"):
			if err := c.write(searchCtx, text+"\r\n"); err != nil {
				return nil, err
			}
			return c.readSearchResponse(searchCtx, tag)
		case strings.HasPrefix(line, tag+" NO") || strings.HasPrefix(line, tag+" BAD"):
			return nil, taggedFailure(line)
		case strings.HasPrefix(line, "* ") && untagged < maxResponseLines:
		default:
			return nil, ErrProtocol
		}
	}
}

// SearchToken is one element of a structured UID SEARCH command: either Raw IMAP syntax (keywords, UID ranges,
// dates, parentheses) or a Literal string sent as a synchronizing literal ({n}\r\n<bytes>) so untrusted text
// can never alter the command grammar.
type SearchToken struct {
	Raw     string
	Literal string
}

// UIDSearchTokens runs "UID SEARCH [CHARSET <charset>] <tokens...>", sending every Literal token as a
// synchronizing literal after waiting for the server's "+" continuation. charset is "" or "UTF-8".
func (c *Client) UIDSearchTokens(ctx context.Context, charset string, tokens []SearchToken) ([]uint32, error) {
	if c == nil || len(tokens) == 0 || (charset != "" && charset != "UTF-8") {
		return nil, ErrProtocol
	}
	for _, token := range tokens {
		hasRaw := token.Raw != ""
		hasLit := token.Literal != ""
		if hasRaw == hasLit {
			return nil, ErrProtocol
		}
		if hasRaw && (strings.ContainsAny(token.Raw, "\r\n") || !utf8.ValidString(token.Raw)) {
			return nil, ErrProtocol
		}
		if hasLit && !validSearchLiteral(token.Literal) {
			return nil, ErrProtocol
		}
	}
	searchCtx, cancel := c.bounded(ctx, fetchLimit)
	defer cancel()
	c.tag++
	tag := fmt.Sprintf("A%04d", c.tag)
	var buf strings.Builder
	buf.WriteString(tag)
	buf.WriteString(" UID SEARCH")
	if charset != "" {
		buf.WriteString(" CHARSET ")
		buf.WriteString(charset)
	}
	prevOpened := false
	for i, token := range tokens {
		closes := token.Raw != "" && strings.HasPrefix(token.Raw, ")")
		if i == 0 || (!prevOpened && !closes) {
			buf.WriteByte(' ')
		}
		if token.Raw != "" {
			buf.WriteString(token.Raw)
			prevOpened = strings.HasSuffix(token.Raw, "(")
			continue
		}
		prevOpened = false
		buf.WriteByte('{')
		buf.WriteString(strconv.Itoa(len(token.Literal)))
		buf.WriteString("}\r\n")
		if err := c.write(searchCtx, buf.String()); err != nil {
			return nil, err
		}
		buf.Reset()
		// Wait for "+" continuation before sending the literal bytes.
		for untagged := 0; ; untagged++ {
			line, err := c.readLine(searchCtx)
			if err != nil {
				return nil, err
			}
			switch {
			case strings.HasPrefix(line, "+"):
				goto sendLiteral
			case strings.HasPrefix(line, tag+" NO") || strings.HasPrefix(line, tag+" BAD"):
				return nil, taggedFailure(line)
			case strings.HasPrefix(line, "* ") && untagged < maxResponseLines:
			default:
				return nil, ErrProtocol
			}
		}
	sendLiteral:
		buf.WriteString(token.Literal)
	}
	buf.WriteString("\r\n")
	if err := c.write(searchCtx, buf.String()); err != nil {
		return nil, err
	}
	return c.readSearchResponse(searchCtx, tag)
}

func validSearchLiteral(text string) bool {
	if text == "" || len(text) > MaxSearchLiteralBytes || !utf8.ValidString(text) {
		return false
	}
	for _, value := range text {
		if value < 0x20 || value == 0x7f || value >= 0x80 && value < 0xa0 {
			return false
		}
	}
	return true
}

// readSearchResponse reads the single untagged SEARCH answer and the tagged
// completion of tag.
func (c *Client) readSearchResponse(searchCtx context.Context, tag string) ([]uint32, error) {
	var result []uint32
	seenSearch := false
	lines := 0
	for {
		if err := c.deadline(searchCtx); err != nil {
			return nil, err
		}
		chunk, err := c.r.ReadSlice('\n')
		long := errors.Is(err, bufio.ErrBufferFull)
		if err != nil && !long {
			return nil, ErrUnavailable
		}
		lines++
		if lines > maxResponseLines {
			return nil, ErrResourceLimit
		}
		if !bytes.HasPrefix(chunk, []byte("* SEARCH")) || len(chunk) > len("* SEARCH") && chunk[len("* SEARCH")] != ' ' && chunk[len("* SEARCH")] != '\r' {
			if long {
				// Another response line longer than the read buffer is gathered
				// whole, under the ordinary line bound.
				if chunk, err = c.gatherLine(chunk); errors.Is(err, ErrResourceLimit) {
					return nil, err
				} else if err != nil {
					return nil, ErrUnavailable
				}
			}
			if len(chunk) > maxLineBytes {
				return nil, ErrResourceLimit
			}
			if !bytes.HasSuffix(chunk, []byte("\r\n")) {
				return nil, ErrUnavailable
			}
			line := string(chunk[:len(chunk)-2])
			if strings.HasPrefix(line, tag+" OK") {
				if !seenSearch {
					return nil, ErrProtocol
				}
				return result, nil
			}
			if strings.HasPrefix(line, tag+" NO") || strings.HasPrefix(line, tag+" BAD") {
				return nil, taggedFailure(line)
			}
			continue
		}
		if seenSearch {
			return nil, ErrProtocol
		}
		seenSearch = true
		parser := searchUIDParser{}
		chunk = chunk[len("* SEARCH"):]
		for {
			if err := parser.feed(chunk, &result); err != nil {
				return nil, err
			}
			if !long {
				break
			}
			if err := c.deadline(searchCtx); err != nil {
				return nil, err
			}
			chunk, err = c.r.ReadSlice('\n')
			long = errors.Is(err, bufio.ErrBufferFull)
			if err != nil && !long {
				return nil, ErrUnavailable
			}
		}
		if !parser.ended {
			return nil, ErrUnavailable
		}
	}
}

// searchUIDParser reads "<SP>uid<SP>uid...\r\n" across chunk boundaries.
type searchUIDParser struct {
	current uint64
	digits  int
	ended   bool
	cr      bool
}

func (p *searchUIDParser) feed(chunk []byte, result *[]uint32) error {
	for _, value := range chunk {
		switch {
		case p.ended:
			return ErrProtocol
		case p.cr:
			if value != '\n' {
				return ErrProtocol
			}
			p.ended = true
		case value >= '0' && value <= '9':
			if p.digits == 0 && value == '0' {
				return ErrProtocol
			}
			p.current = p.current*10 + uint64(value-'0')
			p.digits++
			if p.digits > 10 || p.current > uint64(^uint32(0)) {
				return ErrProtocol
			}
		case value == ' ' || value == '\r':
			if err := p.emit(result); err != nil {
				return err
			}
			p.cr = value == '\r'
		default:
			return ErrProtocol
		}
	}
	return nil
}

func (p *searchUIDParser) emit(result *[]uint32) error {
	if p.digits == 0 {
		return nil
	}
	uid := uint32(p.current)
	p.current, p.digits = 0, 0
	if len(*result) == maxSearchUIDs {
		return ErrResourceLimit
	}
	*result = append(*result, uid)
	return nil
}

// FetchLiteral sends command, a FETCH of one body section (`UID FETCH 5 (BODY.PEEK[1.2])`), and returns that
// section's literal as a stream. It holds the authenticated socket until the returned reader is consumed or closed;
// the caller must not issue another command on c first.
//
// Only a literal of a `* n FETCH (` response naming the requested section (and the requested UID, when the
// response carries one) is the answer (PRV-4). Any other response is read past, a literal in it included, so a
// `* OK [ALERT] ... {tonight}` or an unsolicited FETCH of another message can't stand in for the part. After the
// literal the reader accepts the rest of the FETCH item list (`... UID 5)`) and any untagged response (`* 2 EXISTS`)
// before the tagged completion, all bounded like other responses.
//
// The time allowed scales with the literal (LiteralWindow, PRV-3): the first line must arrive within the fetch limit,
// then the whole command gets LiteralWindow(n) from when it was sent, and the transfer fails sooner when no byte
// arrives for literalIdleLimit.
func (c *Client) FetchLiteral(ctx context.Context, command string, maximum int64) (io.ReadCloser, uint64, error) {
	if c == nil || maximum < 0 || command == "" || strings.ContainsAny(command, "\r\n\x00") {
		return nil, 0, ErrProtocol
	}
	want := fetchTargetOf(command)
	started := time.Now()
	headerCtx, cancelHeader := c.bounded(ctx, fetchLimit)
	headerOwned := true
	defer func() {
		if headerOwned {
			cancelHeader()
		}
	}()
	c.tag++
	tag := fmt.Sprintf("A%04d", c.tag)
	if err := c.write(headerCtx, tag+" "+command+"\r\n"); err != nil {
		return nil, 0, err
	}
	var scan responseBudget
	continuation := false
	for {
		line, err := c.readLine(headerCtx)
		if err != nil {
			return nil, 0, err
		}
		if err := scan.line(line); err != nil {
			return nil, 0, err
		}
		if !continuation {
			if strings.HasPrefix(line, tag+" OK") {
				return nil, 0, ErrMessageMissing
			}
			if strings.HasPrefix(line, tag+" NO") || strings.HasPrefix(line, tag+" BAD") {
				return nil, 0, taggedFailure(line)
			}
		}
		n, marker, ok := literalMarker(line)
		if !ok {
			continuation = false
			continue
		}
		if !continuation && want.answeredBy(line[:marker]) {
			if n > maximum {
				return nil, 0, ErrResourceLimit
			}
			// The header deadline ends here; the literal gets its size-scaled window, counted from the command.
			headerOwned = false
			cancelHeader()
			literalCtx, cancel := c.bounded(ctx, time.Until(started.Add(LiteralWindow(n))))
			return &literal{client: c, remaining: n, tag: tag, want: want, ctx: literalCtx, cancel: cancel}, uint64(n), nil
		}
		if err := c.discardLiteral(headerCtx, n, &scan); err != nil {
			return nil, 0, err
		}
		continuation = true
	}
}

// LiteralWindow is how long one FETCH whose literal is n bytes may take: the fetch limit plus a second per 64 KiB
// (512 kbit/s), so a 34 MiB base64 attachment gets about 11 minutes on a slow link instead of 2 (PRV-3).
// literalIdleLimit ends it sooner when the connection stalls.
func LiteralWindow(n int64) time.Duration {
	if n < 0 {
		n = 0
	}
	return fetchLimit + time.Duration(n/(64<<10))*time.Second
}

// literalIdleLimit bounds a literal read that makes no progress: a read waiting this long for a byte fails.
const literalIdleLimit = time.Minute

// responseBudget counts one command's response lines and bytes against maxResponseLines and maxResponseBytes.
type responseBudget struct {
	lines int
	bytes int64
}

func (b *responseBudget) line(line string) error {
	b.lines++
	return b.add(int64(len(line)) + 2)
}

func (b *responseBudget) add(n int64) error {
	b.bytes += n
	if b.lines > maxResponseLines || b.bytes > maxResponseBytes {
		return ErrResourceLimit
	}
	return nil
}

// discardLiteral reads past a literal of n bytes that isn't the one asked for, within budget.
func (c *Client) discardLiteral(ctx context.Context, n int64, budget *responseBudget) error {
	if n > maxResponseBytes {
		return ErrResourceLimit
	}
	if err := budget.add(n); err != nil {
		return err
	}
	for n > 0 {
		if err := c.deadline(ctx); err != nil {
			return err
		}
		step := min(n, readBufferBytes)
		read, err := c.r.Discard(int(step))
		n -= int64(read)
		if err != nil {
			return ErrUnavailable
		}
	}
	return nil
}

// fetchTarget is what one FETCH command asks for: the section of its BODY[...] or BODY.PEEK[...] item, its partial
// range ("<0.4096>" asks for "<0>" back), and its UID when it is a UID FETCH of one message.
type fetchTarget struct {
	section string
	partial string
	uid     string
}

func fetchTargetOf(command string) fetchTarget {
	var target fetchTarget
	fields := strings.Fields(command)
	if len(fields) >= 3 && strings.EqualFold(fields[0], "UID") && strings.EqualFold(fields[1], "FETCH") && isDigits(fields[2]) {
		target.uid = fields[2]
	}
	upper := strings.ToUpper(command)
	open := strings.Index(upper, "BODY.PEEK[")
	width := len("BODY.PEEK[")
	if open < 0 {
		open, width = strings.Index(upper, "BODY["), len("BODY[")
	}
	if open < 0 {
		return target
	}
	rest := command[open+width:]
	closing := strings.IndexByte(rest, ']')
	if closing < 0 {
		return target
	}
	target.section = rest[:closing]
	if partial := rest[closing+1:]; strings.HasPrefix(partial, "<") {
		if dot := strings.IndexAny(partial, ".>"); dot > 1 {
			target.partial = partial[1:dot]
		}
	}
	return target
}

// answeredBy reports whether prefix, a response line up to its literal marker, is this command's answer: a
// `* n FETCH (` response whose last item before the literal is BODY[section] (with the partial origin when one was
// asked for), carrying no other UID. A HEADER.FIELDS section matches on its first word, as servers spell the field
// list their own way.
func (t fetchTarget) answeredBy(prefix string) bool {
	if !strings.HasPrefix(prefix, "* ") {
		return false
	}
	rest := prefix[2:]
	space := strings.IndexByte(rest, ' ')
	if space <= 0 || !isDigits(rest[:space]) {
		return false
	}
	rest = rest[space+1:]
	if len(rest) < len("FETCH (") || !strings.EqualFold(rest[:len("FETCH (")], "FETCH (") {
		return false
	}
	items := strings.TrimRight(rest[len("FETCH ("):], " ")
	upper := strings.ToUpper(items)
	open := strings.LastIndex(upper, "BODY[")
	if open < 0 {
		return false
	}
	body := items[open+len("BODY["):]
	closing := strings.IndexByte(body, ']')
	if closing < 0 || !sameSection(body[:closing], t.section) {
		return false
	}
	origin := body[closing+1:]
	if t.partial != "" {
		if origin != "<"+t.partial+">" {
			return false
		}
	} else if origin != "" {
		return false
	}
	return t.uidAgrees(items[:open])
}

// uidAgrees reports whether the FETCH items name no UID other than the one asked for.
func (t fetchTarget) uidAgrees(items string) bool {
	if t.uid == "" {
		return true
	}
	fields := strings.Fields(items)
	for i := 0; i+1 < len(fields); i++ {
		if strings.EqualFold(fields[i], "UID") {
			if strings.TrimRight(fields[i+1], ")") != t.uid {
				return false
			}
		}
	}
	return true
}

func sameSection(got, want string) bool {
	if space := strings.IndexByte(want, ' '); space >= 0 {
		head := want[:space]
		return len(got) > len(head) && strings.EqualFold(got[:len(head)], head) && got[len(head)] == ' '
	}
	return strings.EqualFold(got, want)
}

func isDigits(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func (c *Client) Append(ctx context.Context, mailbox string, message []byte) error {
	_, err := c.AppendWithFlags(ctx, mailbox, nil, message)
	return err
}

// AppendWithFlags sends the requested system flags as part of APPEND and
// returns the destination UID only when the tagged completion contains a
// well-formed APPENDUID response code.
func (c *Client) AppendWithFlags(ctx context.Context, mailbox string, flags []string, message []byte) (AppendResult, error) {
	if c == nil || !validInput(mailbox) || !validAppendFlags(flags) || len(message) == 0 || len(message) > MaxAppendBytes {
		return AppendResult{}, ErrProtocol
	}
	appendCtx, cancel := c.bounded(ctx, AppendWindow(len(message)))
	defer cancel()
	c.tag++
	tag := fmt.Sprintf("A%04d", c.tag)
	flagList := ""
	if len(flags) > 0 {
		flagList = " (" + strings.Join(flags, " ") + ")"
	}
	if err := c.write(appendCtx, tag+" APPEND "+Quote(mailbox)+flagList+" {"+strconv.Itoa(len(message))+"}\r\n"); err != nil {
		return AppendResult{}, err
	}
	line, err := c.readLine(appendCtx)
	if err != nil {
		return AppendResult{}, err
	}
	if !strings.HasPrefix(line, "+") {
		return AppendResult{}, ErrProtocol
	}
	if err := c.write(appendCtx, string(message)+"\r\n"); err != nil {
		return AppendResult{}, err
	}
	var lines, aggregate int
	for {
		line, err = c.readLine(appendCtx)
		if err != nil {
			return AppendResult{}, err
		}
		if strings.HasPrefix(line, tag+" OK") {
			return parseAppendResult(line)
		}
		if strings.HasPrefix(line, tag+" NO") || strings.HasPrefix(line, tag+" BAD") {
			return AppendResult{}, taggedFailure(line)
		}
		lines, aggregate = lines+1, aggregate+len(line)+2
		if lines > maxResponseLines || aggregate > maxResponseBytes {
			return AppendResult{}, ErrResourceLimit
		}
	}
}

func parseAppendResult(line string) (AppendResult, error) {
	const marker = "[APPENDUID"
	start := strings.Index(strings.ToUpper(line), marker)
	if start < 0 {
		return AppendResult{}, nil
	}
	rest := strings.TrimSpace(line[start+len(marker):])
	end := strings.IndexByte(rest, ']')
	if end < 0 {
		return AppendResult{}, ErrProtocol
	}
	values := strings.Fields(rest[:end])
	if len(values) != 2 || !canonicalPositiveUID(values[0]) || !canonicalPositiveUID(values[1]) {
		return AppendResult{}, ErrProtocol
	}
	return AppendResult{UIDValidity: values[0], UID: values[1]}, nil
}

func canonicalPositiveUID(value string) bool {
	if value == "" || strings.HasPrefix(value, "0") {
		return false
	}
	n, err := strconv.ParseUint(value, 10, 32)
	return err == nil && n > 0 && strconv.FormatUint(n, 10) == value
}

// Idle waits only while IDLE was negotiated. A canceled lease sends DONE and
// closes the socket if the server cannot complete the command promptly.
func (c *Client) Idle(ctx context.Context) error {
	_, err := c.IdleUntilChange(ctx)
	return err
}

// IdleUntilChange reports whether the server emitted an untagged response
// during the lease. The caller still owns the semantic meaning of that
// response, but must not collapse a real mailbox change into a polling tick.
func (c *Client) IdleUntilChange(ctx context.Context) (bool, error) {
	if c == nil || !c.caps.Idle {
		return false, ErrUnsupported
	}
	handshakeCtx, finishHandshake := c.bounded(ctx, commandLimit)
	c.tag++
	tag := fmt.Sprintf("A%04d", c.tag)
	if err := c.write(handshakeCtx, tag+" IDLE\r\n"); err != nil {
		finishHandshake()
		return false, err
	}
	line, err := c.readLine(handshakeCtx)
	if err != nil {
		finishHandshake()
		return false, err
	}
	if !strings.HasPrefix(line, "+") {
		finishHandshake()
		return false, ErrProtocol
	}
	// The handshake has a short deadline, but a valid IDLE lease can run much
	// longer. Stop the handshake watcher before the caller's lease can expire:
	// otherwise it closes the socket just before DONE needs to be written.
	finishHandshake()
	// The lease is read on this goroutine, not on a reader of its own: an
	// account holds two IDLE connections for as long as it is connected, and a
	// parked reader goroutine per connection was most of an idle account's
	// stack memory. The end of the lease interrupts the read with a past read
	// deadline instead; crypto/tls and bufio keep what they had read, so the
	// connection stays usable for DONE and its tagged answer.
	if err := c.conn.SetDeadline(c.idleReadDeadline(ctx)); err != nil {
		return false, ErrUnavailable
	}
	interrupted := make(chan struct{})
	stopInterrupt := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		_ = c.conn.SetReadDeadline(time.Now())
	})
	var partial []byte
	line, err = c.readIdleLine(&partial)
	if !stopInterrupt() {
		// The interrupt ran or is running: let it finish before any later
		// deadline is set, so it cannot cut the cleanup short.
		<-interrupted
	}
	// finish sends DONE and reads up to the tagged OK, reporting whether an
	// untagged response (a change) came first.
	finish := func() (bool, error) {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), commandLimit)
		defer cancel()
		if err := c.write(cleanupCtx, "DONE\r\n"); err != nil {
			_ = c.Close()
			return false, err
		}
		untagged := false
		for attempts := 0; attempts < maxResponseLines; attempts++ {
			line, err := c.readIdleLine(&partial)
			if err != nil {
				_ = c.Close()
				return false, idleReadFailure(err)
			}
			if strings.HasPrefix(line, tag+" OK") {
				return untagged, nil
			}
			if strings.HasPrefix(line, tag+" NO") || strings.HasPrefix(line, tag+" BAD") {
				return false, ErrProtocol
			}
			untagged = untagged || strings.HasPrefix(line, "* ")
		}
		_ = c.Close()
		return false, ErrResourceLimit
	}
	if err != nil {
		if ctx.Err() == nil || !errors.Is(err, os.ErrDeadlineExceeded) {
			return false, idleReadFailure(err)
		}
		// The lease ended. A clean DONE leaves the connection ready for the
		// next command; a change that raced the DONE is still reported.
		changed, err := finish()
		if err != nil {
			return false, ErrUnavailable
		}
		if changed {
			return true, nil
		}
		return false, ErrIdleEnded
	}
	if strings.HasPrefix(line, tag+" OK") {
		return false, nil
	}
	if _, err := finish(); err != nil {
		return false, err
	}
	return true, nil
}

// idleReadDeadline bounds a stalled peer during an IDLE lease, independently
// of the lease itself: on cancellation, Idle must still be able to send DONE
// and consume the final tagged response.
func (c *Client) idleReadDeadline(ctx context.Context) time.Time {
	if callerDeadline, ok := ctx.Deadline(); ok {
		return callerDeadline.Add(commandLimit)
	}
	return time.Now().Add(idleLeaseLimit + commandLimit)
}

// readIdleLine reads one line of an IDLE exchange under the deadline already
// set on the connection. A read cut off by a deadline keeps the part of the
// line it had read in *partial, and the next call completes that line, so
// interrupting the lease never loses a response the server had begun.
func (c *Client) readIdleLine(partial *[]byte) (string, error) {
	line, err := c.readRawLine()
	if len(*partial) > 0 && !errors.Is(err, ErrResourceLimit) {
		line = append(*partial, line...)
		*partial = nil
		if len(line) > maxLineBytes {
			return "", ErrResourceLimit
		}
	}
	if err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) && len(line) > 0 {
			*partial = append([]byte(nil), line...)
		}
		return "", err
	}
	if !bytes.HasSuffix(line, []byte("\r\n")) {
		return "", ErrUnavailable
	}
	return string(line[:len(line)-2]), nil
}

// idleReadFailure is the error an IDLE read reports: a line past the limit
// stays ErrResourceLimit, every other read failure is an outage.
func idleReadFailure(err error) error {
	if errors.Is(err, ErrResourceLimit) {
		return err
	}
	return ErrUnavailable
}

// CommandQuotingLiterals is Command for a response whose literals are strings,
// such as LIST: each server literal is replaced by the quoted string it stands
// for, so a mailbox name with spaces or quotes stays one token for the parser.
// A literal a quoted string cannot carry (CR, LF or NUL) keeps its {n} marker,
// so the caller refuses only that response line.
func (c *Client) CommandQuotingLiterals(ctx context.Context, command string) ([]string, error) {
	if c == nil || command == "" || strings.ContainsAny(command, "\r\n\x00") {
		return nil, ErrProtocol
	}
	commandCtx, cancel := c.bounded(ctx, commandLimit)
	defer cancel()
	return c.commandReading(commandCtx, command, c.readQuotedLiteralLine)
}

func (c *Client) command(ctx context.Context, command string) ([]string, error) {
	return c.commandReading(ctx, command, c.readCommandLine)
}

// Selected is the argument of the SELECT that holds the connection's selected state ("" for none): what a caller
// that needs a mailbox selected compares with Quote(mailbox) before sending SELECT again.
func (c *Client) Selected() string {
	if c == nil {
		return ""
	}
	return c.selected
}

func (c *Client) commandReading(ctx context.Context, command string, readLine func(context.Context) (string, error)) ([]string, error) {
	verb, argument, _ := strings.Cut(command, " ")
	verb = strings.ToUpper(verb)
	switch verb {
	case "SELECT", "EXAMINE", "CLOSE", "UNSELECT":
		c.selected = ""
	}
	lines, err := c.commandReadingLines(ctx, command, readLine)
	if err == nil && verb == "SELECT" {
		c.selected = argument
	}
	return lines, err
}

func (c *Client) commandReadingLines(ctx context.Context, command string, readLine func(context.Context) (string, error)) ([]string, error) {
	c.tag++
	tag := fmt.Sprintf("A%04d", c.tag)
	if err := c.write(ctx, tag+" "+command+"\r\n"); err != nil {
		return nil, err
	}
	lines := make([]string, 0, 8)
	aggregate := 0
	for {
		line, err := readLine(ctx)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(line, tag+" OK") {
			// RFC 7162 permits a conditional STORE conflict on tagged OK as
			// well as NO. The response code is the semantic decision; never
			// let the broad success prefix erase it.
			if strings.Contains(strings.ToUpper(line), "[MODIFIED") {
				return nil, ErrPreconditionFailed
			}
			c.taggedOK = line
			return lines, nil
		}
		if strings.HasPrefix(line, tag+" NO") || strings.HasPrefix(line, tag+" BAD") {
			return nil, taggedFailure(line)
		}
		lines = append(lines, line)
		aggregate += len(line) + 2
		if len(lines) > maxResponseLines || aggregate > maxResponseBytes {
			return nil, ErrResourceLimit
		}
	}
}

// readAnsweringChallenge answers the server's continuations during
// AUTHENTICATE XOAUTH2, as IMAPClient.authenticateXOAUTH2 does. The first
// continuation, while the initial response is still pending (no SASL-IR),
// takes the token. A later one is the SASL error challenge ("+ <base64 JSON>",
// RFC 7628 3.2.3), answered with the empty response, after which the server
// sends its tagged NO; without that answer a refused token waits out the
// command deadline. challenged is set once a challenge was answered; a third
// continuation is a protocol failure.
func (c *Client) readAnsweringChallenge(ctx context.Context, pending *string, challenged *bool) (string, error) {
	for {
		line, err := c.readCommandLine(ctx)
		if err != nil || !strings.HasPrefix(line, "+") {
			return line, err
		}
		answer := ""
		switch {
		case *pending != "":
			answer, *pending = *pending, ""
		case !*challenged:
			*challenged = true
		default:
			return "", ErrProtocol
		}
		if err := c.write(ctx, answer+"\r\n"); err != nil {
			return "", err
		}
	}
}

// readCommandLine reconstructs a bounded server literal embedded in an
// untagged command response. BODYSTRUCTURE can legitimately exceed an IMAP
// physical-line limit at the exact part-count boundary; treating it as one
// semantic response keeps the ordinary Command API bounded by its aggregate
// response limit instead of silently requiring a different sync path.
func (c *Client) readCommandLine(ctx context.Context) (string, error) {
	line, err := c.readLine(ctx)
	if err != nil {
		return "", err
	}
	// One response may carry several literals (a FETCH with two literal
	// strings); each is spliced in turn so none is left unread on the socket.
	var assembled strings.Builder
	for {
		length, marker, ok := literalMarker(line)
		if !ok {
			assembled.WriteString(line)
			if assembled.Len() > maxResponseBytes {
				return "", ErrResourceLimit
			}
			return assembled.String(), nil
		}
		if length > maxResponseBytes || int64(assembled.Len()+marker)+length > maxResponseBytes {
			return "", ErrResourceLimit
		}
		if err := c.deadline(ctx); err != nil {
			return "", err
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(c.r, payload); err != nil {
			return "", ErrUnavailable
		}
		assembled.WriteString(line[:marker])
		assembled.Write(payload)
		line, err = c.readLine(ctx)
		if err != nil {
			return "", err
		}
	}
}

// literalMarker reports a trailing IMAP literal "{n}" and where it starts. A
// trailing brace group that is not a decimal length is ordinary text.
func literalMarker(line string) (int64, int, bool) {
	if !strings.HasSuffix(line, "}") {
		return 0, 0, false
	}
	marker := strings.LastIndex(line, "{")
	if marker < 0 || marker+2 > len(line)-1 {
		return 0, 0, false
	}
	digits := line[marker+1 : len(line)-1]
	for _, character := range digits {
		if character < '0' || character > '9' {
			return 0, 0, false
		}
	}
	if len(digits) > 18 {
		return maxResponseBytes + 1, marker, true
	}
	length, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return maxResponseBytes + 1, marker, true
	}
	return length, marker, true
}

// readQuotedLiteralLine reassembles one response line, replacing each server
// literal with its quoted-string form (see CommandQuotingLiterals).
func (c *Client) readQuotedLiteralLine(ctx context.Context) (string, error) {
	line, err := c.readLine(ctx)
	if err != nil {
		return "", err
	}
	var assembled strings.Builder
	for {
		marker := strings.LastIndex(line, "{")
		if marker < 0 || !strings.HasSuffix(line, "}") {
			assembled.WriteString(line)
			return assembled.String(), nil
		}
		length, err := strconv.ParseInt(strings.TrimSuffix(line[marker+1:len(line)-1], "+"), 10, 64)
		if err != nil || length < 0 || length > maxResponseBytes {
			return "", ErrResourceLimit
		}
		if err := c.deadline(ctx); err != nil {
			return "", err
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(c.r, payload); err != nil {
			return "", ErrUnavailable
		}
		assembled.WriteString(line[:marker])
		if strings.ContainsAny(string(payload), "\r\n\x00") {
			assembled.WriteString(line[marker:])
		} else {
			assembled.WriteString(Quote(string(payload)))
		}
		if line, err = c.readLine(ctx); err != nil {
			return "", err
		}
		if assembled.Len()+len(line) > maxResponseBytes {
			return "", ErrResourceLimit
		}
	}
}

func taggedFailure(line string) error {
	if strings.Contains(strings.ToUpper(line), "[MODIFIED") {
		return ErrPreconditionFailed
	}
	status, text := "", ""
	fields := strings.SplitN(line, " ", 3)
	if len(fields) >= 2 {
		status = strings.ToUpper(fields[1])
	}
	if len(fields) == 3 {
		text = fields[2]
	}
	return &TaggedFailure{Code: taggedResponseCode(line), Status: status, Text: text}
}

// TaggedFailure is a tagged NO or BAD answer. Every caller that asks errors.Is sees
// ErrProtocol, as before; Code keeps the answer's response code (RFC 5530), such as
// "UNAVAILABLE" or "ALREADYEXISTS", or "" when there is none.
//
// Status is "NO" or "BAD" ("" when unknown).
type TaggedFailure struct {
	Code   string
	Status string
	// Text is the answer after its status, response code included.
	Text string
}

func (f *TaggedFailure) Error() string        { return ErrProtocol.Error() }
func (f *TaggedFailure) Is(target error) bool { return target == ErrProtocol }

// ResponseCode returns the response code of a tagged NO or BAD answer, or "".
func ResponseCode(err error) string {
	var failure *TaggedFailure
	if errors.As(err, &failure) {
		return failure.Code
	}
	return ""
}

// taggedResponseCode reads the atom of "<tag> NO [CODE ...] text", upper-cased.
func taggedResponseCode(line string) string {
	fields := strings.SplitN(line, " ", 3)
	if len(fields) < 3 || !strings.HasPrefix(fields[2], "[") {
		return ""
	}
	closing := strings.IndexByte(fields[2], ']')
	if closing < 0 {
		return ""
	}
	code := fields[2][1:closing]
	if end := strings.IndexByte(code, ' '); end >= 0 {
		code = code[:end]
	}
	if code == "" || len(code) > 64 {
		return ""
	}
	return strings.ToUpper(code)
}

func (c *Client) greeting(line string) error {
	if !strings.HasPrefix(line, "* OK") {
		return ErrProtocol
	}
	return nil
}
func (c *Client) readLine(ctx context.Context) (string, error) {
	if err := c.deadline(ctx); err != nil {
		return "", err
	}
	line, err := c.readRawLine()
	if errors.Is(err, ErrResourceLimit) {
		return "", err
	}
	if err != nil || !bytes.HasSuffix(line, []byte("\r\n")) {
		return "", ErrUnavailable
	}
	return string(line[:len(line)-2]), nil
}

// readRawLine reads one physical line, CRLF included. A line that fits the
// read buffer is returned as a slice of it, valid until the next read, so the
// common short line costs no allocation beyond its string. A longer line is
// gathered by gatherLine. A line past maxLineBytes is ErrResourceLimit; any
// other failure is the read error, with what was read before it.
func (c *Client) readRawLine() ([]byte, error) {
	line, err := c.r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return c.gatherLine(line)
	}
	if len(line) > maxLineBytes {
		return nil, ErrResourceLimit
	}
	return line, err
}

// gatherLine finishes a line whose first part, a full read buffer, is first.
// The pieces are copied into a slice of this call's own, dropped with the line,
// so a connection does not keep the memory of its longest line while idle. The
// line is refused as soon as it passes maxLineBytes, without reading the rest.
func (c *Client) gatherLine(first []byte) ([]byte, error) {
	line := append([]byte(nil), first...)
	for {
		chunk, err := c.r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxLineBytes {
			return nil, ErrResourceLimit
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}
func (c *Client) write(ctx context.Context, value string) error {
	if err := c.deadline(ctx); err != nil {
		return err
	}
	if _, err := io.WriteString(c.conn, value); err != nil {
		return ErrUnavailable
	}
	return nil
}
func (c *Client) deadline(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		_ = c.conn.Close()
		return ErrUnavailable
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(commandLimit)
	}
	if err := c.conn.SetDeadline(deadline); err != nil {
		return ErrUnavailable
	}
	return nil
}

// progressDeadline is deadline, but no further than literalIdleLimit away: a literal read that waits that long
// for a byte fails though the command's window is still open (PRV-3).
func (c *Client) progressDeadline(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		_ = c.conn.Close()
		return ErrUnavailable
	}
	deadline := time.Now().Add(literalIdleLimit)
	if existing, ok := ctx.Deadline(); ok && existing.Before(deadline) {
		deadline = existing
	}
	if err := c.conn.SetDeadline(deadline); err != nil {
		return ErrUnavailable
	}
	return nil
}

// readLineMaking is readLine under progressDeadline.
func (c *Client) readLineMaking(ctx context.Context) (string, error) {
	if err := c.progressDeadline(ctx); err != nil {
		return "", err
	}
	line, err := c.readRawLine()
	if errors.Is(err, ErrResourceLimit) {
		return "", err
	}
	if err != nil || !bytes.HasSuffix(line, []byte("\r\n")) {
		return "", ErrUnavailable
	}
	return string(line[:len(line)-2]), nil
}

func (c *Client) bounded(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(limit)
	if existing, ok := parent.Deadline(); ok && existing.Before(deadline) {
		deadline = existing
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-ctx.Done():
			_ = c.Close()
		case <-done:
		}
	}()
	return ctx, func() { close(done); <-exited; cancel() }
}

// hasCapability reports whether a CAPABILITY response names capability.
func hasCapability(lines []string, capability string) bool {
	for _, line := range lines {
		if !strings.HasPrefix(strings.ToUpper(line), "* CAPABILITY ") {
			continue
		}
		for _, token := range strings.Fields(line)[2:] {
			if strings.EqualFold(token, capability) {
				return true
			}
		}
	}
	return false
}

func (c *Client) hasXOAUTH2(lines []string) bool {
	for _, line := range lines {
		if strings.Contains(strings.ToUpper(line), "AUTH=XOAUTH2") {
			return true
		}
	}
	return false
}
func parseCapabilities(lines []string) Capabilities {
	var out Capabilities
	for _, line := range lines {
		for _, token := range strings.Fields(strings.ToUpper(line)) {
			switch token {
			case "X-GM-EXT-1":
				out.XGMExt1 = true
			case "IDLE":
				out.Idle = true
			case "MOVE":
				out.Move = true
			case "UIDPLUS":
				out.UIDPlus = true
			case "UIDEXPUNGE":
				out.UIDExpunge = true
			case "CONDSTORE":
				out.Condstore = true
			case "QRESYNC":
				out.QResync = true
			case "SPECIAL-USE":
				out.SpecialUse = true
			case "LIST-EXTENDED":
				out.ListExtended = true
			case "STARTTLS":
				out.StartTLS = true
			}
		}
	}
	return out
}
func validInput(value string) bool {
	return value != "" && len(value) <= 16<<10 && !strings.ContainsAny(value, "\r\n\x00")
}

func validAppendFlags(flags []string) bool {
	for _, flag := range flags {
		if flag == "" || len(flag) > 128 || strings.ContainsAny(flag, " (){}\"\r\n\x00") {
			return false
		}
		for i := range flag {
			if flag[i] < 0x21 || flag[i] > 0x7e {
				return false
			}
		}
	}
	return true
}

// Quote returns value as an RFC 3501 quoted string: each backslash becomes
// `\\` and each double quote `\"`, and every other byte is kept. A quoted
// string cannot carry CR, LF or NUL. Command, FetchLiteral and AppendWithFlags
// refuse commands containing them before writing anything; such a value would
// need a literal, which no caller sends.
func Quote(value string) string {
	return `"` + quotedSpecials.Replace(value) + `"`
}

var quotedSpecials = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

type literal struct {
	client    *Client
	remaining int64
	tag       string
	want      fetchTarget
	closed    bool
	complete  bool
	ctx       context.Context
	cancel    context.CancelFunc
}

func (s *literal) Read(p []byte) (int, error) {
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	if s.remaining > 0 {
		if int64(len(p)) > s.remaining {
			p = p[:s.remaining]
		}
		if err := s.client.progressDeadline(s.ctx); err != nil {
			_ = s.Close()
			return 0, err
		}
		n, err := s.client.r.Read(p)
		s.remaining -= int64(n)
		if err != nil {
			_ = s.Close()
			return n, ErrUnavailable
		}
		if s.remaining > 0 || n > 0 {
			return n, nil
		}
	}
	if err := s.finish(); err != nil {
		_ = s.Close()
		return 0, err
	}
	// A clean tagged completion drains this FETCH command completely. Keep the
	// authenticated socket usable for the next bounded metadata/body literal;
	// only an early Close or a read error must tear it down to avoid command
	// interleaving with unread provider bytes.
	s.closed = true
	s.complete = true
	if s.cancel != nil {
		s.cancel()
	}
	return 0, io.EOF
}

// finish reads from the end of the literal to the tagged completion: the rest of the FETCH item list (")" or more
// items, such as " UID 5)", whose UID must agree), then any untagged responses (`* 2 EXISTS`, a FLAGS FETCH, with
// their literals read past), bounded like any response (PRV-4).
func (s *literal) finish() error {
	var budget responseBudget
	line, err := s.client.readLineMaking(s.ctx)
	if err != nil {
		return err
	}
	if err := budget.line(line); err != nil {
		return err
	}
	if !strings.HasPrefix(line, ")") && !strings.HasPrefix(line, " ") {
		return ErrProtocol
	}
	// The item list may carry further literals; the UID check reads the text around them.
	var items []string
	for {
		n, marker, ok := literalMarker(line)
		if !ok {
			items = append(items, line)
			break
		}
		items = append(items, line[:marker])
		if err := s.client.discardLiteral(s.ctx, n, &budget); err != nil {
			return err
		}
		if line, err = s.client.readLineMaking(s.ctx); err != nil {
			return err
		}
		if err := budget.line(line); err != nil {
			return err
		}
	}
	if !s.want.uidAgrees(strings.Join(items, " ")) {
		return ErrProtocol
	}
	continuation := false
	for {
		line, err := s.client.readLineMaking(s.ctx)
		if err != nil {
			return err
		}
		if err := budget.line(line); err != nil {
			return err
		}
		if !continuation {
			switch {
			case strings.HasPrefix(line, s.tag+" OK"):
				return nil
			case strings.HasPrefix(line, s.tag+" "):
				return ErrProtocol
			case !strings.HasPrefix(line, "* "):
				return ErrProtocol
			}
		}
		n, _, ok := literalMarker(line)
		if !ok {
			continuation = false
			continue
		}
		if err := s.client.discardLiteral(s.ctx, n, &budget); err != nil {
			return err
		}
		continuation = true
	}
}

func (s *literal) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
	if s.complete {
		return nil
	}
	return s.client.Close()
}
