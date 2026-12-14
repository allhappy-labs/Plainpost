package provider

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// purelymailSMTPServer is a loopback submission server shaped like
// smtp.purelymail.com:465: implicit TLS, AUTH LOGIN PLAIN, 8BITMIME and SIZE,
// and no SMTPUTF8. It accepts exactly one PLAIN credential.
type purelymailSMTPServer struct {
	listener net.Listener
	password string
	// tempFailAuth answers AUTH with a 454 temporary failure.
	tempFailAuth bool

	mu       sync.Mutex
	commands []string
	messages []string
	clients  sync.WaitGroup
}

func startPurelymailSMTPServer(t *testing.T, imap *purelymailServer, password string) *purelymailSMTPServer {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{imap.certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	server := &purelymailSMTPServer{listener: listener, password: password}
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			server.clients.Add(1)
			go func() {
				defer server.clients.Done()
				server.serve(connection)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-accepted
		server.clients.Wait()
	})
	return server
}

func (server *purelymailSMTPServer) port() uint16 {
	return uint16(server.listener.Addr().(*net.TCPAddr).Port)
}

func (server *purelymailSMTPServer) seen() []string {
	server.mu.Lock()
	defer server.mu.Unlock()
	return append([]string(nil), server.commands...)
}

func (server *purelymailSMTPServer) delivered() []string {
	server.mu.Lock()
	defer server.mu.Unlock()
	return append([]string(nil), server.messages...)
}

func (server *purelymailSMTPServer) serve(connection net.Conn) {
	defer connection.Close()
	reader := bufio.NewReader(connection)
	write := func(value string) { _, _ = io.WriteString(connection, value) }
	write("220 smtp.purelymail.com\r\n")
	authenticated := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb := strings.ToUpper(strings.Fields(line + " x")[0])
		server.mu.Lock()
		if verb == "AUTH" {
			server.commands = append(server.commands, "AUTH")
		} else {
			server.commands = append(server.commands, line)
		}
		server.mu.Unlock()
		switch verb {
		case "EHLO":
			write("250-smtp.purelymail.com Hello\r\n250-AUTH LOGIN PLAIN\r\n250-AUTH=LOGIN PLAIN\r\n250-PIPELINING\r\n250-ENHANCEDSTATUSCODES\r\n250-8BITMIME\r\n250 SIZE 51200000\r\n")
		case "AUTH":
			fields := strings.Fields(line)
			if server.tempFailAuth {
				write("454 4.7.0 Temporary authentication failure\r\n")
				continue
			}
			decoded, _ := base64.StdEncoding.DecodeString(fields[len(fields)-1])
			parts := strings.Split(string(decoded), "\x00")
			if len(fields) == 3 && strings.EqualFold(fields[1], "PLAIN") && len(parts) == 3 && parts[2] == server.password {
				authenticated = true
				write("235 2.7.0 Authentication successful\r\n")
			} else {
				write("535 5.7.8 Authentication credentials invalid\r\n")
			}
		case "MAIL", "RCPT":
			if !authenticated {
				write("530 5.7.0 Authentication required\r\n")
				continue
			}
			write("250 2.1.0 OK\r\n")
		case "DATA":
			write("354 Start mail input; end with <CRLF>.<CRLF>\r\n")
			var message strings.Builder
			for {
				dataLine, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				if dataLine == ".\r\n" {
					break
				}
				message.WriteString(dataLine)
			}
			server.mu.Lock()
			server.messages = append(server.messages, message.String())
			server.mu.Unlock()
			write("250 2.0.0 OK queued\r\n")
		case "QUIT":
			write("221 2.0.0 Bye\r\n")
			return
		case "RSET", "NOOP":
			write("250 2.0.0 OK\r\n")
		default:
			write("502 5.5.2 Command not recognized\r\n")
		}
	}
}

// A Purelymail account set up with SMTP on 465 (implicit TLS), as the import
// accepts, sends its mail.
func TestSubmitOverImplicitTLSSMTP(t *testing.T) {
	imap := startPurelymailServer(t, nil)
	smtp := startPurelymailSMTPServer(t, imap, "synthetic-password")
	config := purelymailSessionConfig(t, imap, 0x97)
	config.Generic.SMTP = Endpoint{Host: "localhost", Port: smtp.port(), Security: TransportImplicitTLS}
	config.Generic.SentPolicy = SentDisabled
	opened, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	message := []byte("From: ada@example.test\r\nTo: bob@example.test\r\nSubject: Hello\r\nMessage-ID: <hello@example.test>\r\n\r\nHi Bob\r\n")
	outcome, err := opened.Apply(context.Background(), Operation{ID: "submit-465", Kind: OperationSubmit, Submit: &SubmitOperation{
		EnvelopeFrom: "ada@example.test", Recipients: []string{"bob@example.test"}, Message: message, MessageID: "<hello@example.test>",
	}})
	if err != nil || outcome.State != OutcomeApplied || outcome.Code != CodeAccepted {
		t.Fatalf("Apply(submit over 465) = %+v, %v; commands %q", outcome, err, smtp.seen())
	}
	if delivered := smtp.delivered(); len(delivered) != 1 || !strings.Contains(delivered[0], "Hi Bob") {
		t.Fatalf("delivered = %q", delivered)
	}
	if seen := strings.Join(smtp.seen(), "|"); strings.Contains(seen, "STARTTLS") {
		t.Fatalf("sent STARTTLS on an implicit-TLS connection: %q", seen)
	}
}

func purelymailImportRequest(t *testing.T, imap *purelymailServer, smtpPort uint16, password string) IMAPImport {
	t.Helper()
	request := testIMAPImport(t)
	request.Password = []byte(password)
	request.Profile.IMAP = Endpoint{Host: "localhost", Port: imap.port(), Security: TransportImplicitTLS}
	request.Profile.SMTP = Endpoint{Host: "localhost", Port: smtpPort, Security: TransportImplicitTLS}
	request.Profile.Overrides = MailboxOverrides{SentID: "Sent", TrashID: "Trash"}
	request.Roles = map[SpecialUse]string{SpecialUseInbox: "INBOX", SpecialUseSent: "Sent", SpecialUseDrafts: "Drafts", SpecialUseTrash: "Trash", SpecialUseArchive: "Archive"}
	return request
}

func purelymailImporter(t *testing.T, repository *recordingImportRepository) *ProviderImport {
	t.Helper()
	opener, err := NewOpener(GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	importer := newTestProviderImport(t, newRecordingSecretStore(), repository, &fakeGoogle{})
	importer.discoverGeneric = func(ctx context.Context, config SessionConfig, password []byte) (MailboxCatalog, error) {
		return discoverGenericMailboxCatalog(ctx, config, password, opener)
	}
	importer.probeSMTP = probeGenericSMTP
	return importer
}

// The import signs in to SMTP with the password it was given, so a setup that
// can't send fails the import, tagged, instead of on the first message.
func TestImportIMAPProbesSMTP(t *testing.T) {
	imap := startPurelymailServer(t, nil)
	smtp := startPurelymailSMTPServer(t, imap, "imap-password")

	repository := newRecordingImportRepository()
	importer := purelymailImporter(t, repository)
	outcome, err := importer.ImportIMAP(context.Background(), testAccount(t), purelymailImportRequest(t, imap, smtp.port(), "imap-password"))
	if err != nil || outcome.State != ImportStateCreated {
		t.Fatalf("ImportIMAP() with a working SMTP setup = %+v, %v; SMTP %q", outcome, err, smtp.seen())
	}
	if seen := smtp.seen(); len(seen) < 3 || !strings.HasPrefix(seen[0], "EHLO") || seen[1] != "AUTH" || seen[len(seen)-1] != "QUIT" {
		t.Fatalf("SMTP probe commands = %q; want EHLO, AUTH, QUIT", seen)
	}

	wrong := startPurelymailSMTPServer(t, imap, "a-different-password")
	repository = newRecordingImportRepository()
	_, err = purelymailImporter(t, repository).ImportIMAP(context.Background(), testAccount(t), purelymailImportRequest(t, imap, wrong.port(), "imap-password"))
	if !errors.Is(err, ErrAuthentication) || len(repository.records) != 0 {
		t.Fatalf("ImportIMAP() with a refused SMTP password = %v (%d records); want authentication, nothing stored", err, len(repository.records))
	}

	busy := startPurelymailSMTPServer(t, imap, "imap-password")
	busy.tempFailAuth = true
	_, err = purelymailImporter(t, newRecordingImportRepository()).ImportIMAP(context.Background(), testAccount(t), purelymailImportRequest(t, imap, busy.port(), "imap-password"))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ImportIMAP() with a temporarily failing SMTP = %v; want unavailable", err)
	}

	// Implicit TLS set against a plaintext submission port (587): the security
	// doesn't match the server, which is a setup error.
	plaintext, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer plaintext.Close()
	go func() {
		for {
			connection, err := plaintext.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(connection, "220 smtp.purelymail.com ESMTP\r\n")
			_, _ = io.Copy(io.Discard, connection)
			_ = connection.Close()
		}
	}()
	mismatched := purelymailImportRequest(t, imap, uint16(plaintext.Addr().(*net.TCPAddr).Port), "imap-password")
	_, err = purelymailImporter(t, newRecordingImportRepository()).ImportIMAP(context.Background(), testAccount(t), mismatched)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("ImportIMAP() with STARTTLS against an implicit-TLS port = %v; want invalid", err)
	}
}

var _ = mail.ProviderMailbox{}
