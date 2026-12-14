package wire

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestSMTPStartTLSClassifiesCertificateFailureAsTLS keeps an untrusted SMTP
// peer from being collapsed into a retryable transport outage. The provider
// mutation journal must be able to terminalize this deterministic rejection.
func TestSMTPStartTLSClassifiesCertificateFailureAsTLS(t *testing.T) {
	certificate := smtpTestCertificate(t)
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		defer serverConn.Close()
		reader := bufio.NewReader(serverConn)
		_, _ = io.WriteString(serverConn, "220 fixture\r\n")
		for _, response := range []string{"250-fixture\r\n250-STARTTLS\r\n250 fixture\r\n", "220 ready\r\n"} {
			if _, err := reader.ReadString('\n'); err != nil {
				return
			}
			if _, err := io.WriteString(serverConn, response); err != nil {
				return
			}
		}
		_ = tls.Server(serverConn, &tls.Config{Certificates: []tls.Certificate{certificate}}).Handshake()
	}()
	client := &client{conn: clientConn, r: bufio.NewReader(clientConn)}
	err := client.startTLS(context.Background(), "localhost", func(string) *tls.Config { return &tls.Config{} })
	if !errors.Is(err, ErrTLS) {
		t.Fatalf("startTLS() = %v, want ErrTLS", err)
	}
	_ = clientConn.Close()
	<-serverDone
}

func TestSMTPStartTLSPreHandshakeFailuresRemainRetryable(t *testing.T) {
	for _, test := range []struct {
		name string
		ctx  func() context.Context
		peer func(net.Conn)
		want error
	}{
		{
			name: "peer closes before STARTTLS response",
			ctx:  context.Background,
			peer: func(connection net.Conn) { _ = connection.Close() },
			want: ErrUnavailable,
		},
		{
			name: "context canceled before greeting",
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			peer: func(net.Conn) {},
			want: context.Canceled,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			test.peer(serverConn)
			defer clientConn.Close()
			defer serverConn.Close()
			client := &client{conn: clientConn, r: bufio.NewReader(clientConn)}
			err := client.startTLS(test.ctx(), "localhost", func(string) *tls.Config { return &tls.Config{} })
			if !errors.Is(err, test.want) {
				t.Fatalf("startTLS() = %v, want %v", err, test.want)
			}
		})
	}
}

func TestClassifySMTPHandshakeFailurePreservesTransientErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reset := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	for _, test := range []struct {
		name string
		ctx  context.Context
		err  error
		want error
	}{
		{name: "canceled handshake", ctx: ctx, err: io.EOF, want: context.Canceled},
		{name: "reset handshake", ctx: context.Background(), err: reset, want: ErrUnavailable},
		{name: "legacy peer eof", ctx: context.Background(), err: io.EOF, want: ErrTLS},
		{name: "untrusted certificate", ctx: context.Background(), err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, want: ErrCertificate},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := classifyTLSHandshakeFailure(test.ctx, test.err)
			if !errors.Is(got, test.want) {
				t.Fatalf("classifyTLSHandshakeFailure() = %v, want %v", got, test.want)
			}
			// Only a refused certificate is a certificate failure, and it is still a TLS one (#51).
			if (test.want == ErrCertificate) != errors.Is(got, ErrCertificate) || (test.want == ErrCertificate && !errors.Is(got, ErrTLS)) {
				t.Fatalf("classifyTLSHandshakeFailure() = %v", got)
			}
		})
	}
}

func TestSMTPStartTLSCancellationDuringHandshakeRemainsRetryable(t *testing.T) {
	clientPipe, serverConn := net.Pipe()
	defer clientPipe.Close()
	defer serverConn.Close()
	serverReady := make(chan struct{})
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		reader := bufio.NewReader(serverConn)
		_, _ = io.WriteString(serverConn, "220 fixture\r\n")
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
		_, _ = io.WriteString(serverConn, "250-fixture\r\n250-STARTTLS\r\n250 fixture\r\n")
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
		_, _ = io.WriteString(serverConn, "220 ready\r\n")
		close(serverReady)
		_, _ = io.Copy(io.Discard, serverConn)
	}()
	started := make(chan struct{})
	client := &client{conn: &handshakeSignalConn{Conn: clientPipe, started: started}, r: bufio.NewReader(clientPipe)}
	ctx, cancel := context.WithCancel(context.Background())
	errDone := make(chan error, 1)
	go func() {
		errDone <- client.startTLS(ctx, "localhost", func(string) *tls.Config { return &tls.Config{} })
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("TLS handshake did not start")
	}
	cancel()
	select {
	case err := <-errDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("startTLS() = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("startTLS() did not stop after handshake cancellation")
	}
	_ = clientPipe.Close()
	_ = serverConn.Close()
	<-serverDone
}

type handshakeSignalConn struct {
	net.Conn
	started chan struct{}
	once    sync.Once
}

func (c *handshakeSignalConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	return c.Conn.Write(p)
}

func smtpTestCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// TestSMTPAuthRequiresAdvertisedPostTLSMechanism prevents a STARTTLS peer from
// accepting an authentication command the authenticated capability snapshot
// did not advertise. The check must happen before any credential-bearing wire
// write.
func TestSMTPAuthRequiresAdvertisedPostTLSMechanism(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	client := &client{
		conn:           clientConn,
		r:              bufio.NewReader(clientConn),
		authMechanisms: map[string]struct{}{"PLAIN": {}},
	}
	if err := client.auth(context.Background(), "user@example.invalid", "synthetic-secret", true); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("auth() = %v, want ErrAuthentication", err)
	}
}

// Exchange Online's "SMTP AUTH is off" refusal is its own error, so no caller
// asks for a new sign-in that cannot help; any other 535 stays an
// authentication failure.
func TestSMTPAuthRecognisesExchangeClientAuthDisabled(t *testing.T) {
	for _, tc := range []struct {
		answer string
		want   error
	}{
		{"535 5.7.139 Authentication unsuccessful, SmtpClientAuthentication is disabled for the Mailbox. Visit https://aka.ms/smtp_auth_disabled for more information.\r\n", ErrClientAuthDisabled},
		{"535 5.7.3 Authentication unsuccessful, SmtpClientAuthentication is disabled for the Tenant.\r\n", ErrClientAuthDisabled},
		{"535 5.7.8 Username and Password not accepted.\r\n", ErrAuthentication},
		{"534 5.7.139 something else\r\n", ErrAuthentication},
	} {
		clientConn, serverConn := net.Pipe()
		go func() {
			reader := bufio.NewReader(serverConn)
			_, _ = reader.ReadString('\n')
			_, _ = serverConn.Write([]byte(tc.answer))
		}()
		client := &client{conn: clientConn, r: bufio.NewReader(clientConn), authMechanisms: map[string]struct{}{"XOAUTH2": {}}}
		err := client.auth(context.Background(), "user@example.invalid", "synthetic-secret", true)
		if !errors.Is(err, tc.want) || (tc.want == ErrClientAuthDisabled && errors.Is(err, ErrAuthentication)) {
			t.Fatalf("auth(%q) = %v, want %v", tc.answer, err, tc.want)
		}
		_ = clientConn.Close()
		_ = serverConn.Close()
	}
}

// TestSMTPDataDotStuffingPreservesLeadingDots keeps a body line from becoming
// the SMTP DATA terminator on the live adapter path.
func TestSMTPDataDotStuffingPreservesLeadingDots(t *testing.T) {
	got := dotStuff([]byte("Subject: local\r\n\r\n.leading\r\n.\r\nnormal"))
	want := []byte("Subject: local\r\n\r\n..leading\r\n..\r\nnormal\r\n.\r\n")
	if !bytes.Equal(got, want) {
		t.Fatalf("dotStuff() = %q, want %q", got, want)
	}
}

func TestSMTPUTF8RequirementExcludesASCIIBody(t *testing.T) {
	if requiresSMTPUTF8("from@example.invalid", []string{"to@example.invalid"}, []byte("Subject: local\r\n\r\n\xc3\xa9")) {
		t.Fatal("UTF-8 body bytes must not require SMTPUTF8")
	}
	if !requiresSMTPUTF8("from@example.invalid", []string{"to@example.invalid"}, []byte("Subject: café\r\n\r\nbody")) {
		t.Fatal("UTF-8 header must require SMTPUTF8")
	}
}

// TestSMTPRecipientAtomicityAndSMTPUTF8Negotiation exercises the live SMTP
// command writer over a socket: a rejected later recipient must reset the
// whole envelope, while a negotiated UTF-8 envelope must advertise SMTPUTF8
// before any recipient or DATA command.
func TestSMTPRecipientAtomicityAndSMTPUTF8Negotiation(t *testing.T) {
	t.Run("recipient rejection resets the envelope before returning", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		commands := make(chan []string, 1)
		go func() {
			defer serverConn.Close()
			reader := bufio.NewReader(serverConn)
			var got []string
			for _, reply := range []string{"250 sender", "250 first recipient", "550 second recipient", "250 reset"} {
				line, err := reader.ReadString('\n')
				if err != nil {
					commands <- append(got, "<"+err.Error()+">")
					return
				}
				got = append(got, strings.TrimSpace(line))
				_, _ = serverConn.Write([]byte(reply + "\r\n"))
			}
			commands <- got
		}()
		client := &client{conn: clientConn, r: bufio.NewReader(clientConn)}
		result, err := client.submit(context.Background(), "from@example.invalid", []string{"one@example.invalid", "two@example.invalid"}, []byte("Subject: local\r\n\r\nbody"))
		if err != nil || result != Rejected {
			t.Fatalf("submit = %v, %v", result, err)
		}
		_ = clientConn.Close()
		got := <-commands
		want := []string{
			"MAIL FROM:<from@example.invalid>",
			"RCPT TO:<one@example.invalid>",
			"RCPT TO:<two@example.invalid>",
			"RSET",
		}
		if !equalCommands(got, want) {
			t.Fatalf("commands = %#v, want %#v", got, want)
		}
	})

	t.Run("UTF-8 envelope is negotiated before recipients", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		commands := make(chan []string, 1)
		go func() {
			defer serverConn.Close()
			reader := bufio.NewReader(serverConn)
			var got []string
			for _, reply := range []string{"250 sender", "250 recipient", "354 send data"} {
				line, err := reader.ReadString('\n')
				if err != nil {
					commands <- append(got, "<"+err.Error()+">")
					return
				}
				got = append(got, strings.TrimSpace(line))
				_, _ = serverConn.Write([]byte(reply + "\r\n"))
			}
			data, err := reader.ReadString('\n')
			if err != nil {
				commands <- append(got, "<"+err.Error()+">")
				return
			}
			var payload strings.Builder
			payload.WriteString(data)
			for !strings.HasSuffix(payload.String(), "\r\n.\r\n") {
				line, err := reader.ReadString('\n')
				if err != nil {
					commands <- append(got, "<"+err.Error()+">")
					return
				}
				payload.WriteString(line)
			}
			_, _ = serverConn.Write([]byte("250 accepted\r\n"))
			got = append(got, strings.TrimSuffix(payload.String(), "\r\n"))
			commands <- got
		}()
		client := &client{conn: clientConn, r: bufio.NewReader(clientConn), smtpUTF8: true}
		result, err := client.submit(context.Background(), "séndér@example.invalid", []string{"to@example.invalid"}, []byte("Subject: local\r\n\r\nbody"))
		if err != nil || result != Accepted {
			t.Fatalf("submit = %v, %v", result, err)
		}
		got := <-commands
		if len(got) != 4 || got[0] != "MAIL FROM:<séndér@example.invalid> SMTPUTF8" || got[1] != "RCPT TO:<to@example.invalid>" || got[2] != "DATA" || got[3] != "Subject: local\r\n\r\nbody\r\n." {
			t.Fatalf("commands = %#v", got)
		}
	})
}

func equalCommands(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}

// TestDataDeadlineOutlivesReleasedCommandDeadline uses the package-internal
// deadline seam to prove a completed command watcher cannot close the socket
// while a still-valid DATA window is active. Production retains 30s/2m.
func TestDataDeadlineOutlivesReleasedCommandDeadline(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	options := Options{commandDeadline: 10 * time.Millisecond, dataDeadline: 200 * time.Millisecond}
	client := &client{conn: clientConn}
	commandCtx, releaseCommand := client.bounded(context.Background(), options.commandDeadline)
	releaseCommand()
	if commandCtx.Err() == nil {
		t.Fatal("released command deadline remains active")
	}
	dataCtx, releaseData := client.bounded(context.Background(), options.dataDeadline)
	defer releaseData()
	time.Sleep(30 * time.Millisecond)
	if err := dataCtx.Err(); err != nil {
		t.Fatalf("DATA deadline inherited released command deadline: %v", err)
	}
}

// TestDataWindowGrowsWithTheMessage keeps a 35 MiB draft's submission from running into the
// two minutes a small message gets.
func TestDataWindowGrowsWithTheMessage(t *testing.T) {
	if got := (Options{}).dataWindow(100); got != dataLimit {
		t.Fatalf("small message window = %v", got)
	}
	if got := (Options{}).dataWindow(35 << 20); got != dataLimit+280*time.Second {
		t.Fatalf("35 MiB window = %v", got)
	}
	if got := (Options{dataDeadline: time.Second}).dataWindow(35 << 20); got != time.Second {
		t.Fatalf("a test deadline = %v", got)
	}
}

// A message over the SIZE the server advertised is never offered: no MAIL, no DATA, and a
// result that proves nothing was sent.
func TestSMTPMessageOverTheAdvertisedSizeIsNeverOffered(t *testing.T) {
	if got := advertisedSize([]string{"smtp.gmail.com at your service", "SIZE 35882577", "8BITMIME"}); got != 35882577 {
		t.Fatalf("SIZE = %d", got)
	}
	for _, lines := range [][]string{{"SIZE"}, {"SIZE 0"}, {"SIZE x"}, {"PIPELINING"}} {
		if got := advertisedSize(lines); got != 0 {
			t.Fatalf("%v = %d, want no limit", lines, got)
		}
	}
	clientConn, serverConn := net.Pipe()
	commands := make(chan []string, 1)
	go func() {
		defer serverConn.Close()
		reader := bufio.NewReader(serverConn)
		var got []string
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				commands <- got
				return
			}
			got = append(got, strings.TrimSpace(line))
			_, _ = serverConn.Write([]byte("221 bye\r\n"))
		}
	}()
	client := &client{conn: clientConn, r: bufio.NewReader(clientConn), maxSize: 10}
	result, err := client.submit(context.Background(), "from@example.invalid", []string{"to@example.invalid"}, []byte("Subject: big\r\n\r\nmore than ten bytes"))
	_ = clientConn.Close()
	if err != nil || result != TooLarge {
		t.Fatalf("submit = %v, %v", result, err)
	}
	if got := <-commands; !equalCommands(got, []string{"QUIT"}) {
		t.Fatalf("commands = %#v, want only QUIT", got)
	}
}

// Bare LF and bare CR become CRLF before dot-stuffing, as the apps always
// sent them; CRLF is kept as is.
func TestSMTPDataNormalisesBareLineEndingsBeforeDotStuffing(t *testing.T) {
	got := dotStuff([]byte("Subject: local\n\n.lf dot\r.cr dot\r\n.crlf dot\nend"))
	want := []byte("Subject: local\r\n\r\n..lf dot\r\n..cr dot\r\n..crlf dot\r\nend\r\n.\r\n")
	if !bytes.Equal(got, want) {
		t.Fatalf("dotStuff() = %q, want %q", got, want)
	}
}

// The Node has no distinct handling of an unadvertised mechanism: it must
// still read as ErrAuthentication there, and as itself for the core's facts.
func TestMechanismUnavailableIsDistinctAndStillAuthentication(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	client := &client{conn: clientConn, r: bufio.NewReader(clientConn), authMechanisms: map[string]struct{}{"XOAUTH2": {}}}
	err := client.auth(context.Background(), "user@example.invalid", "synthetic-secret", false)
	if !errors.Is(err, ErrMechanismUnavailable) || !errors.Is(err, ErrAuthentication) || errors.Is(ErrAuthentication, ErrMechanismUnavailable) {
		t.Fatalf("auth() = %v, want ErrMechanismUnavailable (also ErrAuthentication)", err)
	}
	var failure *Failure
	if !errors.As(err, &failure) || failure.Phase != PhaseAuth {
		t.Fatalf("auth() facts = %+v", failure)
	}
}

// An XOAUTH2 334 challenge is answered with an empty line and the final reply
// classified as any AUTH reply: 535 the credential, 454 temporary.
func TestXOAUTH2ChallengeIsAnsweredAndTheFinalReplyClassified(t *testing.T) {
	for _, tc := range []struct {
		final string
		want  error
		code  int
	}{
		{"535 5.7.8 Username and Password not accepted.\r\n", ErrAuthentication, 535},
		{"454 4.7.0 Try again later\r\n", ErrUnavailable, 454},
		{"235 2.7.0 Accepted\r\n", nil, 0},
	} {
		clientConn, serverConn := net.Pipe()
		answered := make(chan string, 1)
		go func() {
			reader := bufio.NewReader(serverConn)
			_, _ = reader.ReadString('\n')
			_, _ = serverConn.Write([]byte("334 eyJzdGF0dXMiOiI0MDEifQ==\r\n"))
			line, _ := reader.ReadString('\n')
			answered <- line
			_, _ = serverConn.Write([]byte(tc.final))
		}()
		client := &client{conn: clientConn, r: bufio.NewReader(clientConn), authMechanisms: map[string]struct{}{"XOAUTH2": {}}}
		err := client.auth(context.Background(), "user@example.invalid", "synthetic-secret", true)
		if line := <-answered; line != "\r\n" {
			t.Fatalf("challenge answer = %q, want an empty line", line)
		}
		if tc.want == nil {
			if err != nil {
				t.Fatalf("auth() = %v, want nil", err)
			}
		} else {
			var failure *Failure
			if !errors.Is(err, tc.want) || !errors.As(err, &failure) || !failure.Challenged || failure.Code != tc.code {
				t.Fatalf("auth(%q) = %v (%+v), want %v", tc.final, err, failure, tc.want)
			}
		}
		_ = clientConn.Close()
		_ = serverConn.Close()
	}
}

// SecurityOnThisMac sends plaintext only to a loopback host and peer.
func TestOnThisMacRefusesAnythingButLoopback(t *testing.T) {
	dialed := false
	dial := func(context.Context, string, string) (net.Conn, error) {
		dialed = true
		clientConn, serverConn := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, serverConn) }()
		return clientConn, nil
	}
	options := Options{DialContext: dial, Security: SecurityOnThisMac}
	_, err := Submit(context.Background(), Endpoint{Host: "smtp.example.invalid", Port: 1025}, "user", "secret", false, "from@example.invalid", []string{"to@example.invalid"}, []byte("Subject: x\r\n\r\nbody"), options)
	if !errors.Is(err, ErrTLS) || dialed {
		t.Fatalf("non-loopback host: Submit() = %v, dialed %v; want ErrTLS without a dial", err, dialed)
	}
	// A loopback name whose connection isn't a loopback TCP peer (here a pipe).
	_, err = Submit(context.Background(), Endpoint{Host: "127.0.0.1", Port: 1025}, "user", "secret", false, "from@example.invalid", []string{"to@example.invalid"}, []byte("Subject: x\r\n\r\nbody"), options)
	if !errors.Is(err, ErrTLS) || !dialed {
		t.Fatalf("non-loopback peer: Submit() = %v; want ErrTLS", err)
	}
}

// A request-scoped command timeout bounds each reply on its own: a silent
// server fails fast, as unavailable (the Node's class) with the timeout as cause.
func TestCommandTimeoutBoundsEachReply(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	dial := func(context.Context, string, string) (net.Conn, error) { return clientConn, nil }
	started := time.Now()
	_, err := Submit(context.Background(), Endpoint{Host: "localhost", Port: 587}, "user", "secret", false, "from@example.invalid", []string{"to@example.invalid"}, []byte("Subject: x\r\n\r\nbody"),
		Options{DialContext: dial, TLSConfig: func(string) *tls.Config { return &tls.Config{} }, CommandTimeout: 100 * time.Millisecond})
	var failure *Failure
	if !errors.Is(err, ErrUnavailable) || !errors.As(err, &failure) || failure.Phase != PhaseConnect || time.Since(started) > 5*time.Second {
		t.Fatalf("Submit() = %v (%+v) after %v", err, failure, time.Since(started))
	}
	var netErr net.Error
	if !errors.As(failure.Cause, &netErr) || !netErr.Timeout() {
		t.Fatalf("cause = %v, want a timeout", failure.Cause)
	}
}

// The command timeout bounds the TLS handshake too: a server that accepts and
// says nothing fails fast for implicit TLS, as for a silent reply.
func TestCommandTimeoutBoundsTheTLSHandshake(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	go func() { _, _ = io.Copy(io.Discard, serverConn) }()
	dial := func(context.Context, string, string) (net.Conn, error) { return clientConn, nil }
	started := time.Now()
	_, err := Submit(context.Background(), Endpoint{Host: "localhost", Port: 465}, "user", "secret", false, "from@example.invalid", []string{"to@example.invalid"}, []byte("Subject: x\r\n\r\nbody"),
		Options{DialContext: dial, TLSConfig: func(string) *tls.Config { return &tls.Config{} }, Security: SecurityImplicitTLS, CommandTimeout: 100 * time.Millisecond})
	var failure *Failure
	if !errors.Is(err, ErrUnavailable) || !errors.As(err, &failure) || failure.Phase != PhaseTLS || time.Since(started) > 5*time.Second {
		t.Fatalf("Submit() = %v (%+v) after %v", err, failure, time.Since(started))
	}
}

// A Microsoft access token (1-2.5 KB) and a password with any character but
// NUL go to the server whole, on the Node's path and the apps' alike: the
// secret's bound is core-api-v1's 16 KiB, not the 512 bytes of an address.
func TestCredentialsUpToTheSchemaBoundReachTheServer(t *testing.T) {
	token := "eyJ0eXAiOiJKV1QifQ." + strings.Repeat("c3ludGhldGljLXRva2Vu", 100) + "." + strings.Repeat("c2lnbmF0dXJl", 45)
	for _, tc := range []struct {
		name, secret, want string
		xoauth             bool
	}{
		{"2.5 KB XOAUTH2 token", token, "user=user@example.invalid\x01auth=Bearer " + token + "\x01\x01", true},
		{"password with angle brackets", "ab<cd>12", "\x00user@example.invalid\x00ab<cd>12", false},
		{"long password with CR, LF and spaces", strings.Repeat("p\r\n <>", 1000), "\x00user@example.invalid\x00" + strings.Repeat("p\r\n <>", 1000), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			received := make(chan string, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					received <- ""
					return
				}
				defer conn.Close()
				reader := bufio.NewReaderSize(conn, 64<<10)
				_, _ = conn.Write([]byte("220 ready\r\n"))
				_, _ = reader.ReadString('\n')
				_, _ = conn.Write([]byte("250-fixture\r\n250 AUTH PLAIN XOAUTH2\r\n"))
				line, _ := reader.ReadString('\n')
				fields := strings.Fields(line)
				decoded := []byte{}
				if len(fields) == 3 {
					decoded, _ = base64.StdEncoding.DecodeString(fields[2])
				}
				received <- string(decoded)
				_, _ = conn.Write([]byte("235 accepted\r\n"))
				_, _ = reader.ReadString('\n')
				_, _ = conn.Write([]byte("221 bye\r\n"))
			}()
			port, _ := strconv.Atoi(strings.Split(listener.Addr().String(), ":")[1])
			_, err = Probe(context.Background(), Endpoint{Host: "127.0.0.1", Port: uint16(port)}, "user@example.invalid", tc.secret, tc.xoauth,
				Options{DialContext: (&net.Dialer{}).DialContext, Security: SecurityOnThisMac})
			if err != nil {
				t.Fatalf("Probe() = %v", err)
			}
			if got := <-received; got != tc.want {
				t.Fatalf("server decoded %d bytes, want %d", len(got), len(tc.want))
			}
		})
	}
}

func TestValidSecret(t *testing.T) {
	for _, tc := range []struct {
		secret string
		xoauth bool
		want   bool
	}{
		{"ab<cd>12", false, true},
		{"pass word\t\r\n", false, true},
		{strings.Repeat("p", MaxSecretBytes), false, true},
		{strings.Repeat("p", MaxSecretBytes+1), false, false},
		{"pass\x00word", false, false},
		{"", false, false},
		{"eyJ<a>.b-c_d~", true, true},
		{strings.Repeat("t", MaxSecretBytes), true, true},
		{strings.Repeat("t", MaxSecretBytes+1), true, false},
		{"tok en", true, false},
		{"tok\x01en", true, false},
		{"tok\r\nen", true, false},
		{"", true, false},
	} {
		if got := ValidSecret(tc.secret, tc.xoauth); got != tc.want {
			t.Errorf("ValidSecret(%q…, %v) = %v, want %v", tc.secret[:min(len(tc.secret), 12)], tc.xoauth, got, tc.want)
		}
	}
}

// The Node keeps its 256-recipient bound; the apps' stateless path asks for
// the core API's 1000. Over the bound nothing is dialled.
func TestRecipientBoundIsTheCallers(t *testing.T) {
	recipients := make([]string, 1000)
	for i := range recipients {
		recipients[i] = "to" + strconv.Itoa(i) + "@example.invalid"
	}
	dialed := 0
	dial := func(context.Context, string, string) (net.Conn, error) {
		dialed++
		return nil, errors.New("no network here")
	}
	options := Options{DialContext: dial, TLSConfig: func(string) *tls.Config { return &tls.Config{} }}
	for _, tc := range []struct {
		count, bound int
		dials        bool
	}{{256, 0, true}, {257, 0, false}, {1000, MaxSchemaRecipients, true}, {1001, MaxSchemaRecipients, false}} {
		dialed = 0
		options.MaxRecipients = tc.bound
		list := recipients
		if tc.count > len(list) {
			list = append(append([]string{}, recipients...), "extra@example.invalid")
		}
		_, err := Submit(context.Background(), Endpoint{Host: "smtp.example.invalid", Port: 587}, "user", "secret", false, "from@example.invalid", list[:tc.count], []byte("Subject: x\r\n\r\nbody"), options)
		if (dialed == 1) != tc.dials || err == nil {
			t.Fatalf("%d recipients, bound %d: dialled %d, err %v", tc.count, tc.bound, dialed, err)
		}
		var failure *Failure
		if !tc.dials && (!errors.Is(err, ErrProtocol) || !errors.As(err, &failure) || failure.Phase != PhaseMail) {
			t.Fatalf("%d recipients over the bound: %v, want ErrProtocol at mail", tc.count, err)
		}
	}
}

func TestLoopbackHostTakesTheFullyQualifiedLocalhost(t *testing.T) {
	for host, want := range map[string]bool{"localhost": true, "LOCALHOST.": true, "localhost.": true, "127.0.0.1": true, "::1": true, "localhost..": false, "[::1]": false, "127.example": false} {
		if got := loopbackHost(host); got != want {
			t.Errorf("loopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}
