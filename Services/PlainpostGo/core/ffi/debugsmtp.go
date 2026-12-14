package ffi

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The DebugStartSMTPFixture server (debugHooks only): a scripted SMTP server inside the core, so
// the Swift bridge tests reach a real TLS, STARTTLS or plaintext server on macOS and on the iOS
// simulator, where a test can't run one of its own. It's small on purpose: the transcript
// vectors (Protocol/provider-fixtures/smtp-transcripts.json) pin the wire; this only answers a
// well-behaved client.

type smtpFixture struct {
	id       int64
	listener net.Listener
	config   api.DebugStartSMTPFixture
	tls      *tls.Config
	der      []byte

	mu       sync.Mutex
	messages []api.DebugSMTPFixtureMessage
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
	stopOnce sync.Once
}

type smtpFixtures struct {
	mu     sync.Mutex
	nextID int64
	byID   map[int64]*smtpFixture
}

func (c *core) startSMTPFixture(request api.DebugStartSMTPFixture) api.ResponseEnvelope {
	if !request.Security.Known() || !request.Mechanism.Known() || (request.FailAt != nil && !request.FailAt.Known()) {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "DebugStartSMTPFixture names a value this core doesn't know")
	}
	certificate, der, err := fixtureCertificate()
	if err != nil {
		return errorResponse(api.CoreErrorCodeInternal, "fixture certificate: "+err.Error())
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return errorResponse(api.CoreErrorCodeInternal, "fixture listen: "+err.Error())
	}
	c.fixtures.mu.Lock()
	if c.fixtures.byID == nil {
		c.fixtures.byID = map[int64]*smtpFixture{}
	}
	c.fixtures.nextID++
	fixture := &smtpFixture{
		id: c.fixtures.nextID, listener: listener, config: request, der: der, conns: map[net.Conn]struct{}{},
		tls: &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12},
	}
	c.fixtures.byID[fixture.id] = fixture
	c.fixtures.mu.Unlock()
	fixture.wg.Add(1)
	go fixture.serve()
	return okResponse(api.Result{DebugSMTPFixtureStarted: &api.DebugSMTPFixtureStarted{
		FixtureID: fixture.id, Port: int64(listener.Addr().(*net.TCPAddr).Port), CertificateDER: base64.StdEncoding.EncodeToString(der),
	}})
}

func (c *core) reportSMTPFixture(request api.DebugSMTPFixtureReport) api.ResponseEnvelope {
	c.fixtures.mu.Lock()
	fixture := c.fixtures.byID[request.FixtureID]
	stop := request.Stop != nil && *request.Stop
	if stop {
		delete(c.fixtures.byID, request.FixtureID)
	}
	c.fixtures.mu.Unlock()
	if fixture == nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "no SMTP fixture has this ID")
	}
	if stop {
		fixture.stop()
	}
	fixture.mu.Lock()
	messages := append([]api.DebugSMTPFixtureMessage{}, fixture.messages...)
	fixture.mu.Unlock()
	return okResponse(api.Result{DebugSMTPFixtureReportResult: &api.DebugSMTPFixtureReportResult{Messages: messages}})
}

// stopSMTPFixtures stops every fixture (Close).
func (c *core) stopSMTPFixtures() {
	c.fixtures.mu.Lock()
	fixtures := c.fixtures.byID
	c.fixtures.byID = nil
	c.fixtures.mu.Unlock()
	for _, fixture := range fixtures {
		fixture.stop()
	}
}

func (f *smtpFixture) stop() {
	f.stopOnce.Do(func() {
		_ = f.listener.Close()
		f.mu.Lock()
		for conn := range f.conns {
			_ = conn.Close()
		}
		f.mu.Unlock()
		f.wg.Wait()
	})
}

func (f *smtpFixture) serve() {
	defer f.wg.Done()
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conns[conn] = struct{}{}
		f.mu.Unlock()
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			defer func() {
				_ = recover() // a fixture never takes the core down
				f.mu.Lock()
				delete(f.conns, conn)
				f.mu.Unlock()
				_ = conn.Close()
			}()
			f.session(conn)
		}()
	}
}

type fixtureSession struct {
	conn   net.Conn
	reader *bufio.Reader
}

func (s *fixtureSession) reply(lines ...string) bool {
	_ = s.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_, err := s.conn.Write([]byte(strings.Join(lines, "\r\n") + "\r\n"))
	return err == nil
}

func (s *fixtureSession) line() (string, bool) {
	_ = s.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	text, err := s.reader.ReadString('\n')
	if err != nil || len(text) > 64<<10 {
		return "", false
	}
	return strings.TrimRight(text, "\r\n"), true
}

func (s *fixtureSession) upgrade(config *tls.Config) bool {
	server := tls.Server(s.conn, config)
	_ = server.SetDeadline(time.Now().Add(30 * time.Second))
	if server.Handshake() != nil {
		return false
	}
	_ = server.SetDeadline(time.Time{})
	s.conn = server
	s.reader = bufio.NewReader(server)
	return true
}

func (f *smtpFixture) session(conn net.Conn) {
	s := &fixtureSession{conn: conn, reader: bufio.NewReader(conn)}
	secured := false
	switch f.config.Security {
	case api.SubmitSecurityImplicitTLS:
		if !s.upgrade(f.tls) {
			return
		}
		secured = true
	}
	failAt := ""
	if f.config.FailAt != nil {
		failAt = string(*f.config.FailAt)
	}
	if !s.reply("220 127.0.0.1 plainpost fixture ready") {
		return
	}
	var from string
	var to []string
	for {
		line, ok := s.line()
		if !ok {
			return
		}
		verb := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(verb, "EHLO"), strings.HasPrefix(verb, "HELO"):
			lines := []string{"250-127.0.0.1"}
			if f.config.Security == api.SubmitSecurityStartTLS && !secured {
				lines = append(lines, "250 STARTTLS")
			} else {
				lines = append(lines, "250-8BITMIME", "250-SMTPUTF8", "250 AUTH PLAIN XOAUTH2")
			}
			if !s.reply(lines...) {
				return
			}
		case verb == "STARTTLS":
			if f.config.Security != api.SubmitSecurityStartTLS || secured {
				s.reply("503 5.5.1 TLS already active")
				continue
			}
			if !s.reply("220 2.0.0 ready to start TLS") || !s.upgrade(f.tls) {
				return
			}
			secured = true
		case strings.HasPrefix(verb, "AUTH "):
			if !f.authenticate(s, line, failAt) {
				return
			}
		case strings.HasPrefix(verb, "MAIL FROM:"):
			from, to = fixtureAddress(line[len("MAIL FROM:"):]), nil
			s.reply("250 2.1.0 sender ok")
		case strings.HasPrefix(verb, "RCPT TO:"):
			if failAt == "rcptRejected" {
				s.reply("550 5.1.1 No such user")
				continue
			}
			to = append(to, fixtureAddress(line[len("RCPT TO:"):]))
			s.reply("250 2.1.5 recipient ok")
		case verb == "DATA":
			if !s.reply("354 end data with <CR><LF>.<CR><LF>") {
				return
			}
			data, ok := s.data()
			if !ok {
				return
			}
			switch failAt {
			case "dropBeforeFinal":
				return
			case "finalRejected":
				s.reply("554 5.6.0 Message rejected")
				continue
			}
			f.mu.Lock()
			f.messages = append(f.messages, api.DebugSMTPFixtureMessage{From: from, To: append([]string{}, to...), DataBase64: base64.StdEncoding.EncodeToString(data)})
			f.mu.Unlock()
			s.reply("250 2.0.0 queued as fixture")
		case verb == "RSET", verb == "NOOP":
			s.reply("250 2.0.0 ok")
		case verb == "QUIT":
			s.reply("221 2.0.0 bye")
			return
		default:
			s.reply("502 5.5.2 not implemented")
		}
	}
}

func (f *smtpFixture) authenticate(s *fixtureSession, line, failAt string) bool {
	parts := strings.SplitN(line, " ", 3)
	if len(parts) != 3 {
		return s.reply("501 5.5.4 syntax")
	}
	decoded, err := base64.StdEncoding.DecodeString(parts[2])
	mechanism := strings.ToUpper(parts[1])
	var accepted bool
	switch {
	case err != nil:
	case mechanism == "PLAIN" && f.config.Mechanism == api.DebugStartSMTPFixtureMechanismPlain:
		accepted = string(decoded) == "\x00"+f.config.Username+"\x00"+f.config.Secret
	case mechanism == "XOAUTH2" && f.config.Mechanism == api.DebugStartSMTPFixtureMechanismXoauth2:
		accepted = string(decoded) == "user="+f.config.Username+"\x01auth=Bearer "+f.config.Secret+"\x01\x01"
	}
	switch {
	case failAt == "xoauth2Challenge" || (!accepted && mechanism == "XOAUTH2"):
		// Google's error challenge: base64 JSON, answered by the client with an empty line.
		if !s.reply("334 eyJzdGF0dXMiOiI0MDAiLCJzY2hlbWVzIjoiQmVhcmVyIiwic2NvcGUiOiJodHRwczovL21haWwuZ29vZ2xlLmNvbS8ifQ==") {
			return false
		}
		if _, ok := s.line(); !ok {
			return false
		}
		return s.reply("535 5.7.8 Username and Password not accepted")
	case failAt == "authRejected" || !accepted:
		return s.reply("535 5.7.8 Authentication credentials invalid")
	}
	return s.reply("235 2.7.0 Authentication successful")
}

// data reads DATA up to the lone dot, dot-unstuffed, with CRLF line endings.
func (s *fixtureSession) data() ([]byte, bool) {
	var out bytes.Buffer
	for {
		_ = s.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		text, err := s.reader.ReadString('\n')
		if err != nil {
			return nil, false
		}
		if text == ".\r\n" {
			return out.Bytes(), true
		}
		if strings.HasPrefix(text, ".") {
			text = text[1:]
		}
		out.WriteString(text)
		if out.Len() > messageFileMaximum*2 {
			return nil, false
		}
	}
}

func fixtureAddress(value string) string {
	value = strings.TrimSpace(value)
	if end := strings.IndexByte(value, '>'); strings.HasPrefix(value, "<") && end > 0 {
		return value[1:end]
	}
	return value
}

// fixtureCertificate is a fresh self-signed P-256 certificate for 127.0.0.1 and localhost.
func fixtureCertificate() (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "plainpost fixture"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true,
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, DNSNames: []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	if len(der) > api.DebugSMTPFixtureStartedCertificateDERMaxLength*3/4 {
		return tls.Certificate{}, nil, errors.New("certificate too large")
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, der, nil
}
