package wire

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509/pkix"
	"math/big"
)

// purelymailCapability is the CAPABILITY Purelymail's IMAP server advertises:
// no LIST-EXTENDED, no SPECIAL-USE, and AUTH=PLAIN only.
const purelymailCapability = "* CAPABILITY IMAP4rev1 LITERAL+ CHILDREN I18NLEVEL=1 NAMESPACE IDLE ENABLE CONDSTORE QRESYNC ANNOTATION AUTH=PLAIN SASL-IR RIGHTS= WITHIN ESEARCH ESORT SEARCHRES SORT MOVE UIDPLUS UNSELECT COMPRESS=DEFLATE"

// loginTranscript answers the greeting and the pre-auth CAPABILITY, then
// writes loginAnswer (with %s replaced by the LOGIN tag) and closes.
func loginTranscript(t *testing.T, loginAnswer string, closeAfter bool) (*Client, error) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	go func() {
		defer serverConn.Close()
		reader := bufio.NewReader(serverConn)
		_, _ = serverConn.Write([]byte("* OK PM IMAP ready\r\n"))
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = serverConn.Write([]byte(purelymailCapability + "\r\n" + strings.Fields(line)[0] + " OK CAPABILITY completed.\r\n"))
		line, err = reader.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = serverConn.Write([]byte(strings.ReplaceAll(loginAnswer, "%s", strings.Fields(line)[0])))
		if closeAfter {
			return
		}
		line, err = reader.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = serverConn.Write([]byte(purelymailCapability + "\r\n" + strings.Fields(line)[0] + " OK CAPABILITY completed.\r\n"))
		_, _ = reader.ReadString('\n')
	}()
	return Authenticate(context.Background(), clientConn, "user@example.test", "synthetic-password", false)
}

// A LOGIN refusal that names the credential is authentication; a server that is
// busy, over a limit, in use or that hangs up is an outage worth retrying, and a
// BAD is a protocol failure, not a wrong password.
func TestAuthenticateClassifiesTheLoginAnswer(t *testing.T) {
	for _, test := range []struct {
		answer string
		close  bool
		want   error
	}{
		{"%s NO [AUTHENTICATIONFAILED] Authentication failed.\r\n", false, ErrAuthentication},
		{"%s NO Login failed.\r\n", false, ErrAuthentication},
		{"%s NO [AUTHORIZATIONFAILED] not allowed\r\n", false, ErrAuthentication},
		{"%s NO [EXPIRED] password expired\r\n", false, ErrAuthentication},
		{"%s NO [UNAVAILABLE] try again later\r\n", false, ErrUnavailable},
		{"%s NO [LIMIT] too many connections\r\n", false, ErrUnavailable},
		{"%s NO [INUSE] mailbox in use\r\n", false, ErrUnavailable},
		{"%s NO [SERVERBUG] oops\r\n", false, ErrUnavailable},
		{"* BYE Too many connections\r\n", true, ErrUnavailable},
		{"", true, ErrUnavailable},
		{"%s BAD Unknown command.\r\n", false, ErrProtocol},
	} {
		client, err := loginTranscript(t, test.answer, test.close)
		if client != nil {
			_ = client.Close()
		}
		if !errors.Is(err, test.want) {
			t.Errorf("LOGIN answer %q: err = %v, want %v", test.answer, err, test.want)
		}
		if test.want != ErrAuthentication && errors.Is(err, ErrAuthentication) {
			t.Errorf("LOGIN answer %q is classified as authentication", test.answer)
		}
	}
}

// Gmail answers a refused XOAUTH2 token with a challenge carrying its error; the
// client sends the empty response and gets the tagged NO, which is
// authentication, without waiting out the command deadline.
func TestAuthenticateAnswersTheXOAUTH2ErrorChallenge(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	go func() {
		reader := bufio.NewReader(serverConn)
		_, _ = serverConn.Write([]byte("* OK Gimap ready\r\n"))
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = serverConn.Write([]byte("* CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR\r\n" + strings.Fields(line)[0] + " OK\r\n"))
		line, err = reader.ReadString('\n')
		if err != nil {
			return
		}
		tag := strings.Fields(line)[0]
		_, _ = serverConn.Write([]byte("+ eyJzdGF0dXMiOiI0MDEifQ==\r\n"))
		if empty, err := reader.ReadString('\n'); err != nil || empty != "\r\n" {
			return
		}
		_, _ = serverConn.Write([]byte(tag + " NO [AUTHENTICATIONFAILED] Invalid credentials (Failure)\r\n"))
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Authenticate(ctx, clientConn, "user@example.test", "token", true); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("Authenticate() = %v; want ErrAuthentication", err)
	}
}

func TestAuthenticatePublishesListAndStartTLSCapabilities(t *testing.T) {
	client, err := loginTranscript(t, "%s OK Logged in.\r\n", false)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if caps := client.Capabilities(); caps.SpecialUse || caps.ListExtended || !caps.Idle || !caps.Move || !caps.UIDPlus {
		t.Fatalf("Purelymail capabilities = %#v; want no SPECIAL-USE or LIST-EXTENDED", caps)
	}
	parsed := parseCapabilities([]string{"* CAPABILITY IMAP4rev1 SPECIAL-USE LIST-EXTENDED STARTTLS"})
	if !parsed.SpecialUse || !parsed.ListExtended || !parsed.StartTLS {
		t.Fatalf("parseCapabilities = %#v", parsed)
	}
}

// A mailbox name the server sends as a literal comes back as the quoted string
// it stands for, so a name with spaces or quotes stays one token, and a second
// literal on the same response is reassembled too.
func TestCommandQuotingLiteralsKeepsALiteralNameOneToken(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	go func() {
		reader := bufio.NewReader(serverConn)
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		tag := strings.Fields(line)[0]
		name := `Project "Q3" Notes`
		_, _ = serverConn.Write([]byte("* LIST (\\HasNoChildren) \"/\" {" + strconv.Itoa(len(name)) + "}\r\n" + name + " (\"OLDNAME\" ({3}\r\nOld))\r\n" +
			"* LIST (\\HasNoChildren) \"/\" {4}\r\nA\r\nB\r\n" +
			tag + " OK listed\r\n"))
	}()
	client := &Client{conn: clientConn, r: bufio.NewReader(clientConn)}
	lines, err := client.CommandQuotingLiterals(context.Background(), `LIST "" "*"`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`* LIST (\HasNoChildren) "/" "Project \"Q3\" Notes" ("OLDNAME" ("Old"))`,
		`* LIST (\HasNoChildren) "/" {4}`,
	}
	if len(lines) != len(want) || lines[0] != want[0] || lines[1] != want[1] {
		t.Fatalf("lines = %q\nwant %q", lines, want)
	}
}

// STARTTLS on port 143 upgrades before any credential is sent, and the client
// re-reads CAPABILITY over TLS.
func TestDialAndAuthenticateUpgradesWithSTARTTLS(t *testing.T) {
	certificate, roots := wireLocalCertificate(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	plaintextCommands := make(chan []string, 1)
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer connection.Close()
		reader := bufio.NewReader(connection)
		_, _ = connection.Write([]byte("* OK ready\r\n"))
		var seen []string
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				plaintextCommands <- seen
				return
			}
			fields := strings.Fields(line)
			seen = append(seen, fields[1])
			switch strings.ToUpper(fields[1]) {
			case "CAPABILITY":
				_, _ = connection.Write([]byte("* CAPABILITY IMAP4rev1 STARTTLS LOGINDISABLED\r\n" + fields[0] + " OK done\r\n"))
				continue
			case "STARTTLS":
				_, _ = connection.Write([]byte(fields[0] + " OK Begin TLS\r\n"))
			default:
				_, _ = connection.Write([]byte(fields[0] + " BAD not before TLS\r\n"))
				continue
			}
			break
		}
		plaintextCommands <- seen
		secured := tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
		if err := secured.Handshake(); err != nil {
			return
		}
		reader = bufio.NewReader(secured)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			fields := strings.Fields(line)
			switch strings.ToUpper(fields[1]) {
			case "CAPABILITY":
				_, _ = secured.Write([]byte(purelymailCapability + "\r\n" + fields[0] + " OK done\r\n"))
			case "LOGIN":
				_, _ = secured.Write([]byte(fields[0] + " OK Logged in\r\n"))
			default:
				_, _ = secured.Write([]byte(fields[0] + " OK\r\n"))
			}
		}
	}()
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := DialAndAuthenticate(ctx, Endpoint{Host: "localhost", Port: port}, "user", "synthetic-password", false, Options{
		DialContext: (&net.Dialer{}).DialContext,
		TLSConfig: func(host string) *tls.Config {
			return &tls.Config{ServerName: host, RootCAs: roots, MinVersion: tls.VersionTLS12}
		},
		StartTLS: true,
	})
	if err != nil {
		t.Fatalf("DialAndAuthenticate(STARTTLS) = %v", err)
	}
	defer client.Close()
	if seen := <-plaintextCommands; strings.Join(seen, " ") != "CAPABILITY STARTTLS" {
		t.Fatalf("plaintext commands = %q; want only CAPABILITY then STARTTLS", seen)
	}
	if !client.Capabilities().Idle {
		t.Fatalf("post-TLS capabilities were not read: %#v", client.Capabilities())
	}
	if size := client.r.Size(); size != readBufferBytes {
		t.Fatalf("read buffer = %d bytes, want %d", size, readBufferBytes)
	}
}

func wireLocalCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"}, DNSNames: []string{"localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}
