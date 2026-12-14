package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestPythonAcceptanceFixtureDrivesGenericSnapshot crosses the exact Python
// fixture used by the private-transport Compose gate with the production
// generic provider runtime. A parser-only fixture cannot catch a malformed
// response sequence or a missing literal boundary.
func TestPythonAcceptanceFixtureDrivesGenericSnapshot(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	fixtureRoot := t.TempDir()
	state := map[string]any{
		"uidValidity": 1,
		"nextUID":     2,
		"messages": []map[string]any{{
			"uid":    1,
			"flags":  []string{},
			"labels": []string{"INBOX"},
			"raw": "Message-ID: <python-fixture@example.test>\r\n" +
				"Subject: Python fixture é\r\n" +
				"MIME-Version: 1.0\r\n" +
				"Content-Type: multipart/mixed; boundary=\"outer\"\r\n\r\n" +
				"--outer\r\n" +
				"Content-Type: multipart/alternative; boundary=\"alternative\"\r\n\r\n" +
				"--alternative\r\n" +
				"Content-Type: text/plain; charset=utf-8\r\n" +
				"Content-Transfer-Encoding: 8bit\r\n\r\n" +
				"Body from Python fixture é\r\n" +
				"--alternative\r\n" +
				"Content-Type: text/html; charset=utf-8\r\n" +
				"Content-Transfer-Encoding: 8bit\r\n\r\n" +
				"<p>HTML from Python fixture é</p>\r\n" +
				"--alternative--\r\n" +
				"--outer\r\n" +
				"Content-Type: application/octet-stream; name=\"fixture.bin\"\r\n" +
				"Content-Transfer-Encoding: base64\r\n" +
				"Content-Disposition: attachment; filename=\"fixture.bin\"\r\n\r\n" +
				"Rml4dHVyZQ==\r\n" +
				"--outer--\r\n",
		}},
	}
	stateBytes, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), stateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	certificate, roots := localCertificate(t, "localhost")
	certPath := filepath.Join(fixtureRoot, "fixture.crt")
	keyPath := filepath.Join(fixtureRoot, "fixture.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	command, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", append(os.Environ(),
		"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath,
		"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
	))
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, err := identity.ParseAccountID("87878787-8787-4787-8787-878787878787")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Open(context.Background(), SessionConfig{
		Account:      account,
		Logical:      logical,
		Provider:     ProviderGeneric,
		IMAPUsername: "acceptance@example.test",
		SMTPUsername: "acceptance@example.test",
		Generic: &GenericProfile{
			Authentication: AuthenticationPassword,
			IMAP:           Endpoint{Host: "localhost", Port: uint16(port), Security: TransportImplicitTLS},
			SMTP:           Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS},
			SentPolicy:     SentDisabled,
		},
	}, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	catalog, err := opened.DiscoverMailboxes(context.Background())
	if err != nil {
		t.Fatalf("Python fixture DiscoverMailboxes() = %#v, %v", catalog, err)
	}
	if len(catalog.Mailboxes) != 6 {
		t.Fatalf("Python fixture mailbox catalog = %#v, want six special-use mailboxes", catalog)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 2})
	if err != nil {
		t.Fatalf("Python fixture Synchronize() = %#v, %v", page, err)
	}
	if len(page.Changes) != 1 || page.Changes[0].Message == nil || page.Changes[0].Message.RFCMessageID != "<python-fixture@example.test>" ||
		page.Changes[0].Message.TextBody != (BodyValue{State: BodyComplete, Value: "Body from Python fixture é"}) ||
		page.Changes[0].Message.HTMLBody != (BodyValue{State: BodyComplete, Value: "<p>HTML from Python fixture é</p>"}) ||
		len(page.Changes[0].Message.Parts) != 1 {
		t.Fatalf("Python fixture snapshot = %#v, want one complete message", page)
	}
	attachment := page.Changes[0].Message.Parts[0]
	if attachment.Path != "2" || attachment.Filename != "fixture.bin" || attachment.MIMEType != "application/octet-stream" || attachment.DeclaredSize != 7 {
		t.Fatalf("Python fixture attachment = %#v, want path 2 fixture.bin application/octet-stream size 7", attachment)
	}
	fetched, err := opened.FetchPart(context.Background(), PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: "2"})
	if err != nil {
		t.Fatalf("Python fixture FetchPart() = %v", err)
	}
	bytes, readErr := io.ReadAll(fetched)
	closeErr := fetched.Close()
	if readErr != nil || closeErr != nil || string(bytes) != "Fixture" {
		t.Fatalf("Python fixture FetchPart() = %q, read=%v close=%v, want decoded Fixture", bytes, readErr, closeErr)
	}
	change, err := opened.WaitForChange(context.Background(), ChangeRequest{
		Mailbox:     mailbox,
		Cursor:      page.NextCursor,
		MaximumWait: time.Second,
	})
	if err != nil {
		t.Fatalf("Python fixture WaitForChange() = %#v, %v", change, err)
	}
	if change.Kind != SignalPollDue {
		t.Fatalf("Python fixture change signal = %#v, want poll due", change)
	}
	transition := pythonFixtureCommand(t, fixtureScript, "transition")
	transition.Env = command.Env
	if output, err := transition.CombinedOutput(); err != nil {
		t.Fatalf("Python fixture transition = %v (%s)", err, output)
	}
	incremental, err := opened.Synchronize(context.Background(), SyncRequest{
		Mailbox: mailbox, Mode: SyncIncremental, Cursor: page.NextCursor, PageSize: 100,
	})
	if err != nil {
		t.Fatalf("Python fixture incremental transition = %#v, %v", incremental, err)
	}
	transitionFound := false
	for _, candidate := range incremental.Changes {
		if candidate.Message != nil && candidate.Message.RFCMessageID == "<provider-transition-2@example.test>" {
			transitionFound = true
			break
		}
	}
	if !transitionFound {
		t.Fatalf("Python fixture incremental transition = %#v, want provider UID 2", incremental)
	}

	// Exercise the same production generic-provider APPEND used by the Node's
	// SaveDraft mutation. Keep the fixture assertion at this boundary because
	// the full PostgreSQL mutation service requires the live acceptance stack;
	// this still proves Drafts resolution, literal framing, APPENDUID parsing,
	// and the provider-visible durable effect without inventing a test adapter.
	draftMessage := []byte("Message-ID: <python-draft@example.test>\r\n" +
		"From: acceptance@example.test\r\n" +
		"To: recipient@example.test\r\n" +
		"Subject: Python draft\r\n\r\n" +
		"Draft body\r\n")
	draftOutcome, err := opened.Apply(context.Background(), Operation{
		ID: "python-draft-append", Kind: OperationAppend,
		Append: &AppendOperation{
			Destination: MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Drafts", Epoch: 1}, ExpectedUIDValidity: 1},
			Message:     draftMessage,
			MessageID:   "<python-draft@example.test>",
			Purpose:     AppendDraft,
		},
	})
	if err != nil || draftOutcome.State != OutcomeApplied || draftOutcome.DestinationRawID != "3" {
		t.Fatalf("Python fixture draft APPEND = %#v, %v; want applied APPENDUID 3", draftOutcome, err)
	}
	persisted := readAuthoritativeMailStatus(t, root, fixtureRoot)
	var draftFound bool
	for _, message := range persisted.Messages {
		if message.UID == 3 {
			draftFound = true
			labelDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(`["Drafts"]`)))
			rawDigest := fmt.Sprintf("%x", sha256.Sum256(draftMessage))
			if message.LabelDigest != labelDigest || message.RawDigest != rawDigest {
				t.Fatalf("Python fixture persisted draft digest = %#v, want authoritative Drafts/raw digests", message)
			}
		}
	}
	if !draftFound {
		t.Fatal("Python fixture did not persist draft UID 3")
	}
}

func TestPythonAcceptanceFixtureMIMENormalizationAndAttachmentBoundaries(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	certificate, roots := localCertificate(t, "localhost")
	fixtureRoot := t.TempDir()
	certPath, keyPath := writePythonFixtureCertificate(t, fixtureRoot, "mime", certificate)
	raw := "Message-ID: <mime-boundary@example.test>\r\n" +
		"Subject: =?UTF-8?B?VGVzdCDwn5iA?=\r\n" +
		"From: =?UTF-8?Q?Jos=C3=A9?= <jose@example.test>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"outer\"\r\n\r\n" +
		"--outer\r\n" +
		"Content-Type: multipart/related; boundary=\"related\"\r\n\r\n" +
		"--related\r\n" +
		"Content-Type: multipart/alternative; boundary=\"alternative\"\r\n\r\n" +
		"--alternative\r\n" +
		"Content-Type: text/plain; charset=iso-8859-1\r\n" +
		"Content-Transfer-Encoding: quoted-printable\r\n\r\n" +
		"caf=E9\r\n" +
		"--alternative\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		"PHA+SMOpbGxvPC9wPg==\r\n" +
		"--alternative--\r\n" +
		"--related\r\n" +
		"Content-Type: image/png; name=logo.png\r\n" +
		"Content-ID: <logo@example.test>\r\n" +
		"Content-Disposition: inline\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		"aW1hZ2U=\r\n" +
		"--related--\r\n" +
		"--outer\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=empty.bin\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n\r\n" +
		"\r\n" +
		"--outer\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=\"../../secret.txt\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		"ZXZpbA==\r\n" +
		"--outer\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename*=utf-8''caf%C3%A9.txt\r\n" +
		"Content-Transfer-Encoding: quoted-printable\r\n\r\n" +
		"caf=C3=A9\r\n" +
		"--outer--\r\n"
	state := map[string]any{
		"uidValidity": 1,
		"nextUID":     2,
		"messages": []map[string]any{{
			"uid": 1, "flags": []string{}, "labels": []string{"INBOX"}, "raw": raw,
		}},
	}
	stateBytes, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), stateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	environment := append(os.Environ(),
		"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath,
		"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
	)
	_, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, err := identity.ParseAccountID("96969696-9696-4696-8696-969696969696")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x96}, 32))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Open(context.Background(), SessionConfig{
		Account: account, Logical: logical, Provider: ProviderGeneric,
		IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test",
		Generic: &GenericProfile{
			Authentication: AuthenticationPassword,
			IMAP:           Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS},
			SMTP:           Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS},
			SentPolicy:     SentDisabled,
		},
	}, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 10})
	if err != nil {
		t.Fatalf("MIME Synchronize() = %#v, %v", page, err)
	}
	if len(page.Changes) != 1 || page.Changes[0].Message == nil {
		t.Fatalf("MIME Synchronize() = %#v, want one complete message", page)
	}
	message := page.Changes[0].Message
	if message.Subject != "Test 😀" || message.TextBody != (BodyValue{State: BodyComplete, Value: "café"}) || message.HTMLBody != (BodyValue{State: BodyComplete, Value: "<p>Héllo</p>"}) {
		t.Fatalf("MIME normalized headers/bodies = %#v, want exact decoded values", message)
	}
	wantParts := []PartDescriptor{
		{Path: "1.2", Filename: "logo.png", MIMEType: "image/png", Disposition: DispositionInline, ContentID: "<logo@example.test>", DeclaredSize: 5},
		{Path: "2", Filename: "empty.bin", MIMEType: "application/octet-stream", Disposition: DispositionAttachment, DeclaredSize: 0},
		{Path: "3", Filename: ".._.._secret.txt", MIMEType: "application/octet-stream", Disposition: DispositionAttachment, DeclaredSize: 4},
		{Path: "4", Filename: "café.txt", MIMEType: "application/octet-stream", Disposition: DispositionAttachment, DeclaredSize: 5},
	}
	if !reflect.DeepEqual(message.Parts, wantParts) {
		t.Fatalf("MIME parts = %#v, want %#v", message.Parts, wantParts)
	}
	wantBytes := map[string][]byte{"1.2": []byte("image"), "2": {}, "3": []byte("evil"), "4": []byte("café")}
	for _, descriptor := range wantParts {
		fetched, fetchErr := opened.FetchPart(context.Background(), PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: descriptor.Path, ExpectedSize: &descriptor.DeclaredSize})
		if fetchErr != nil {
			t.Fatalf("MIME FetchPart(%s) = %v", descriptor.Path, fetchErr)
		}
		got, readErr := io.ReadAll(fetched)
		closeErr := fetched.Close()
		if readErr != nil || closeErr != nil || !bytes.Equal(got, wantBytes[descriptor.Path]) {
			t.Fatalf("MIME FetchPart(%s) = %q, read=%v close=%v, want %q", descriptor.Path, got, readErr, closeErr, wantBytes[descriptor.Path])
		}
		digest := sha256.Sum256(got)
		actualDigest, ok := fetched.SHA256()
		if !ok || actualDigest != digest || fetched.BytesRead() != uint64(len(got)) {
			t.Fatalf("MIME FetchPart(%s) digest/size = %x/%v, want %x/%d", descriptor.Path, actualDigest, fetched.BytesRead(), digest, len(got))
		}
	}
}

func TestPythonAcceptanceFixtureMalformedMIMEHeaderDoesNotCommitPartialPage(t *testing.T) {
	opened, mailbox := openPythonFixtureMIMESession(t, "Message-ID: <malformed-header@example.test>\r\n"+
		"From: malformed <bad\r\n"+
		"Content-Type: multipart/mixed; boundary=\"bad\"\r\n\r\n"+
		"--bad\r\nContent-Type: text/plain; charset=utf-8\r\n\r\ncomplete body\r\n"+
		"--bad\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=bad.bin\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\n%%%\r\n--bad--\r\n")
	page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 10})
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil {
		t.Fatalf("malformed MIME header Synchronize() = %#v, %v; want one bounded message", page, err)
	}
	message := page.Changes[0].Message
	if len(message.From) != 0 || message.TextBody != (BodyValue{State: BodyComplete, Value: "complete body"}) || len(message.Parts) != 1 {
		t.Fatalf("malformed MIME projection = %#v, want empty From, complete body, one attachment", message)
	}
	fetched, err := opened.FetchPart(context.Background(), PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: "2"})
	if err != nil {
		t.Fatalf("malformed attachment FetchPart() = %v, want lazy reader", err)
	}
	value, readErr := io.ReadAll(fetched)
	closeErr := fetched.Close()
	var providerErr *ProviderError
	if len(value) != 0 || readErr == nil || !errors.As(readErr, &providerErr) || providerErr.Tag != TagProtocol || closeErr != nil {
		t.Fatalf("malformed attachment read = %q, read=%v close=%v; want zero bytes and protocol error", value, readErr, closeErr)
	}
}

func TestPythonAcceptanceFixtureAttachmentCountBoundaryIsAtomic(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		count      int
		wantParts  int
		wantErrTag ErrorTag
	}{
		{name: "maximum-accepted", count: 256, wantParts: 256},
		{name: "one-over-kept-minimal", count: 257, wantErrTag: TagResourceLimit},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			raw := "Message-ID: <attachment-boundary@example.test>\r\n" +
				"Content-Type: multipart/mixed; boundary=\"parts\"\r\n\r\n"
			for index := 0; index < testCase.count; index++ {
				raw += fmt.Sprintf("--parts\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"a%03d.bin\"\r\nContent-Transfer-Encoding: base64\r\n\r\nWg==\r\n", index)
			}
			raw += "--parts--\r\n"
			opened, mailbox := openPythonFixtureMIMESession(t, raw)
			page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 10})
			if testCase.wantErrTag == "" {
				if err != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil || len(page.Changes[0].Message.Parts) != testCase.wantParts {
					t.Fatalf("accepted attachment boundary Synchronize() = %#v, %v; want one complete message with %d parts", page, err, testCase.wantParts)
				}
				for _, part := range page.Changes[0].Message.Parts {
					path, parseErr := strconv.Atoi(part.Path)
					if parseErr != nil || path < 1 || path > 256 || part.Filename != fmt.Sprintf("a%03d.bin", path-1) || part.MIMEType != "application/octet-stream" || part.Disposition != DispositionAttachment || part.DeclaredSize != 1 {
						t.Fatalf("accepted attachment descriptor = %#v, want exact path/name/type/disposition/size mapping", part)
					}
				}
				return
			}
			// One attachment past the bound keeps the message minimal, with
			// no partial attachment list: the descriptors stay all-or-none.
			if err != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil || len(page.Changes[0].Message.Parts) != 0 || page.Changes[0].Message.TextBody.State != BodyOmittedOversized {
				t.Fatalf("rejected attachment boundary Synchronize() = %#v, %v; want one minimal message without parts", page, err)
			}
		})
	}
}

func openPythonFixtureMIMESession(t *testing.T, raw string) (ProviderSession, MailboxRef) {
	opened, mailbox, _, _, _, _ := openPythonFixtureMIMESessionWithPort(t, raw)
	return opened, mailbox
}

func openPythonFixtureMIMESessionWithPort(t *testing.T, raw string) (ProviderSession, MailboxRef, uint16, string, []string, *exec.Cmd) {
	t.Helper()
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	fixtureRoot := t.TempDir()
	stateBytes, err := json.Marshal(map[string]any{
		"uidValidity": 1, "nextUID": 2,
		"messages": []map[string]any{{"uid": 1, "flags": []string{}, "labels": []string{"INBOX"}, "raw": raw}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), stateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	certificate, roots := localCertificate(t, "localhost")
	certPath, keyPath := writePythonFixtureCertificate(t, fixtureRoot, "mime-helper", certificate)
	environment := append(os.Environ(),
		"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath,
		"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
	)
	command, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, err := identity.ParseAccountID("97979797-9797-4797-8797-979797979797")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x97}, 32))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Open(context.Background(), SessionConfig{
		Account: account, Logical: logical, Provider: ProviderGeneric,
		IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test",
		Generic: &GenericProfile{
			Authentication: AuthenticationPassword,
			IMAP:           Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS},
			SMTP:           Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled,
		},
	}, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return opened, MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}, port, fixtureRoot, environment, command
}

func TestPythonAcceptanceFixtureFetchPartRebuildsAfterSessionRestart(t *testing.T) {
	raw := "Message-ID: <restart-attachment@example.test>\r\n" +
		"Content-Type: multipart/mixed; boundary=restart\r\n\r\n" +
		"--restart\r\nContent-Type: image/png; name*=utf-8''logo.png\r\n" +
		"Content-ID: <logo@example.test>\r\nContent-Disposition: inline\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		"iVBORw==\r\n--restart--\r\n"
	first, mailbox, _, fixtureRoot, environment, command := openPythonFixtureMIMESessionWithPort(t, raw)
	page, err := first.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 10})
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil || len(page.Changes[0].Message.Parts) != 1 {
		t.Fatalf("session A Synchronize() = %#v, %v; want one inline attachment", page, err)
	}
	descriptor := page.Changes[0].Message.Parts[0]
	if descriptor != (PartDescriptor{Path: "1", Filename: "logo.png", MIMEType: "image/png", Disposition: DispositionInline, ContentID: "<logo@example.test>", DeclaredSize: 4}) {
		t.Fatalf("session A descriptor = %#v, want exact fixture descriptor", descriptor)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if command.Process != nil {
		if err := command.Process.Kill(); err != nil {
			t.Fatal(err)
		}
	}
	if err := command.Wait(); err == nil {
		t.Fatal("session A fixture process remained running after kill")
	} else {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("wait for killed session A fixture = %v", err)
		}
	}
	fixtureScript := filepath.Join(repoRootForProviderTest(t), "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	_, restartedPort := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	account, err := identity.ParseAccountID("97979797-9797-4797-8797-979797979797")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x97}, 32))
	if err != nil {
		t.Fatal(err)
	}
	second, err := Open(context.Background(), SessionConfig{
		Account: account, Logical: logical, Provider: ProviderGeneric,
		IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test",
		Generic: &GenericProfile{
			Authentication: AuthenticationPassword,
			IMAP:           Endpoint{Host: "localhost", Port: restartedPort, Security: TransportImplicitTLS},
			SMTP:           Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled,
		},
	}, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = second.Close() })
	part, err := second.FetchPart(context.Background(), PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: descriptor.Path})
	if err != nil {
		t.Fatalf("session B FetchPart(%q) = %v; want descriptor reconstruction after restart", descriptor.Path, err)
	}
	got, readErr := io.ReadAll(part)
	closeErr := part.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(got, []byte{0x89, 0x50, 0x4e, 0x47}) || part.Descriptor() != descriptor {
		t.Fatalf("session B FetchPart() = descriptor %#v bytes %x read=%v close=%v; want exact descriptor/bytes", part.Descriptor(), got, readErr, closeErr)
	}
}

// TestPythonAcceptanceFixtureIMAPFaults exercises the typed Python peer from
// the production generic provider boundary. Every injected loss is one-shot:
// failed page reads return no partial SyncPage, while lazy part faults surface
// while reading their returned stream; a fresh session then recovers from the
// unchanged authoritative mailbox projection.
func TestPythonAcceptanceFixtureIMAPFaults(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	control := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_control.py")
	rawPlain := "Message-ID: <imap-fault@example.test>\r\nSubject: IMAP fault\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nbody\r\n"
	rawMultipart := "Message-ID: <imap-attachment@example.test>\r\nContent-Type: multipart/mixed; boundary=parts\r\n\r\n--parts\r\nContent-Type: application/octet-stream; name=x.bin\r\nContent-Disposition: attachment; filename=x.bin\r\nContent-Transfer-Encoding: base64\r\n\r\nRmF1bHQ=\r\n--parts--\r\n"
	cases := []struct {
		name      string
		fault     string
		result    string
		kind      string
		raw       string
		operation string
	}{
		{name: "authentication-rejection", kind: "auth", raw: rawPlain},
		{name: "typed-authentication-rejection", fault: "imap-authentication", result: "rejected", kind: "auth-fault", raw: rawPlain, operation: "discover"},
		{name: "catalog-loss", fault: "imap-catalog", result: "disconnect", kind: "catalog", raw: rawPlain, operation: "discover"},
		{name: "header-loss", fault: "imap-header-fetch", result: "disconnect", kind: "fetch", raw: rawPlain, operation: "sync"},
		{name: "body-loss", fault: "imap-body-fetch", result: "disconnect", kind: "fetch", raw: rawPlain, operation: "sync"},
		{name: "attachment-loss", fault: "imap-attachment-fetch", result: "disconnect", kind: "attachment", raw: rawMultipart, operation: "part"},
		{name: "truncated-literal", fault: "imap-truncated-literal", result: "truncated", kind: "attachment", raw: rawMultipart, operation: "part"},
	}
	for index, testCase := range cases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			fixtureRoot := t.TempDir()
			state := map[string]any{"uidValidity": 1, "nextUID": 2, "messages": []map[string]any{{"uid": 1, "flags": []string{}, "labels": []string{"INBOX"}, "raw": testCase.raw}}}
			stateBytes, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), stateBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			certificate, _, roots := localCertificateAuthorityLeaves(t, "localhost", "wrong-host")
			certPath, keyPath := writePythonFixtureCertificate(t, fixtureRoot, "fixture", certificate)
			environment := append(os.Environ(),
				"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
				"PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath,
				"PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath,
				"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
			)
			_, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
			previousTLS := runtimeTLSConfig
			runtimeTLSConfig = func(host string) *tls.Config {
				return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
			}
			t.Cleanup(func() { runtimeTLSConfig = previousTLS })
			armFault := func() {
				arm := pythonFixtureCommand(t, control, "--root", fixtureRoot, "arm-fault", testCase.fault, "1", testCase.result)
				arm.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
				if output, err := arm.CombinedOutput(); err != nil {
					t.Fatalf("arm %s = %v (%s)", testCase.fault, err, output)
				}
			}
			if testCase.fault != "" && testCase.fault != "imap-truncated-literal" {
				armFault()
			}
			account, err := identity.ParseAccountID(fmt.Sprintf("%08d-0000-4000-8000-%012d", 91000000+index, index+1))
			if err != nil {
				t.Fatal(err)
			}
			logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{byte(index + 1)}, 32))
			if err != nil {
				t.Fatal(err)
			}
			secret := testCase.kind == "auth"
			credential := "acceptance-password"
			if secret {
				credential = "wrong-password"
			}
			sessionConfig := SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test", Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}
			secretStore := &recordingSecretStore{value: []byte(credential)}
			opened, err := Open(context.Background(), sessionConfig, secretStore)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = opened.Close() })
			mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
			if testCase.operation == "discover" || testCase.kind == "auth" {
				catalog, callErr := opened.DiscoverMailboxes(context.Background())
				if callErr == nil || catalog.Mailboxes != nil {
					t.Fatalf("DiscoverMailboxes() = %#v, %v; want an empty failed result", catalog, callErr)
				}
				if testCase.kind == "auth" && !errors.Is(callErr, ErrAuthentication) {
					t.Fatalf("DiscoverMailboxes() = %v, want ErrAuthentication", callErr)
				}
				if testCase.kind == "catalog" && !errors.Is(callErr, ErrUnavailable) {
					t.Fatalf("DiscoverMailboxes() = %v, want ErrUnavailable", callErr)
				}
				if testCase.kind == "auth" {
					return
				}
			} else if testCase.operation == "sync" {
				page, callErr := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
				if callErr == nil || len(page.Changes) != 0 || page.NextCursor != "" || page.ObservedUIDValidity != 0 {
					t.Fatalf("Synchronize() = %#v, %v; want no partial page", page, callErr)
				}
				if !errors.Is(callErr, ErrUnavailable) {
					t.Fatalf("Synchronize() = %v, want ErrUnavailable", callErr)
				}
			} else {
				baseline, callErr := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
				if callErr != nil || len(baseline.Changes) != 1 {
					t.Fatalf("baseline Synchronize() = %#v, %v", baseline, callErr)
				}
				if testCase.fault == "imap-truncated-literal" {
					armFault()
				}
				pause := pythonFixtureCommand(t, control, "--root", fixtureRoot, "phase", "imap", "attachment-fetch", "1", "pause")
				pause.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
				if output, err := pause.CombinedOutput(); err != nil {
					t.Fatalf("pause attachment phase = %v (%s)", err, output)
				}
				resume := func() {
					command := pythonFixtureCommand(t, control, "--root", fixtureRoot, "phase", "imap", "attachment-fetch", "1", "resume")
					command.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
					_, _ = command.CombinedOutput()
				}
				t.Cleanup(resume)
				type partResult struct {
					part FetchedPart
					err  error
				}
				partDone := make(chan partResult, 1)
				partContext, cancelPart := context.WithTimeout(context.Background(), fixtureWait(5*time.Second))
				defer cancelPart()
				go func() {
					part, err := opened.FetchPart(partContext, PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: "1"})
					partDone <- partResult{part: part, err: err}
				}()
				wait := pythonFixtureCommand(t, control, "--root", fixtureRoot, "wait-phase", "imap", "attachment-fetch", "1", "--timeout-ms", fixtureWaitMS(5000))
				wait.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
				if output, err := wait.CombinedOutput(); err != nil || !strings.Contains(string(output), `"occurrence":1`) {
					resume()
					t.Fatalf("wait attachment phase = %v (%s)", err, output)
				}
				resume()
				var result partResult
				select {
				case result = <-partDone:
				case <-time.After(fixtureWait(5 * time.Second)):
					t.Fatal("FetchPart() did not return after literal barrier resume")
				}
				part, callErr := result.part, result.err
				if callErr != nil || part == nil {
					t.Fatalf("FetchPart() = %v, want a lazy reader for failed literal", callErr)
				}
				value, readErr := io.ReadAll(part)
				_ = part.Close()
				if testCase.fault == "imap-attachment-fetch" && len(value) != 0 {
					t.Fatalf("FetchPart() partial value = %q, want no bytes before disconnect", value)
				}
				if testCase.fault == "imap-truncated-literal" && string(value) != "Fault" {
					t.Fatalf("FetchPart() partial value = %q, want decoded Fault", value)
				}
				if !errors.Is(readErr, ErrProtocol) {
					t.Fatalf("FetchPart() read error = %v, want ErrProtocol", readErr)
				}
			}
			// A consumed fault must not poison recovery. Reopen a fresh
			// production session; the second operation must observe the same
			// mailbox without a second injected failure.
			_ = opened.Close()
			opened, err = Open(context.Background(), sessionConfig, secretStore)
			if err != nil {
				t.Fatal(err)
			}
			if testCase.operation == "discover" {
				catalog, err := opened.DiscoverMailboxes(context.Background())
				if err != nil || len(catalog.Mailboxes) != 6 {
					t.Fatalf("recovered DiscoverMailboxes() = %#v, %v; want six mailboxes", catalog, err)
				}
				for index, want := range []string{"INBOX", "Sent", "Drafts", "Trash", "Archive", "All"} {
					if catalog.Mailboxes[index].ID != want || !catalog.Mailboxes[index].Selectable {
						t.Fatalf("recovered mailbox[%d] = %#v, want selectable %s", index, catalog.Mailboxes[index], want)
					}
				}
			} else if testCase.operation == "sync" {
				page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
				if err != nil || len(page.Changes) != 1 || page.ObservedUIDValidity != 1 || page.HasMore || page.NextCursor == "" {
					t.Fatalf("recovered Synchronize() = %#v, %v", page, err)
				}
				validity, lastUID, cursorErr := ParseCursor(page.NextCursor, ProviderGeneric, mailbox)
				if cursorErr != nil || validity != 1 || lastUID != 1 {
					t.Fatalf("recovered cursor = %q, validity=%d uid=%d err=%v", page.NextCursor, validity, lastUID, cursorErr)
				}
				change := page.Changes[0]
				if change.Kind != ChangeUpsert || change.Ref.RawID != "1" || change.Message == nil || change.Message.RFCMessageID != "<imap-fault@example.test>" || change.Message.Subject != "IMAP fault" || change.Message.TextBody != (BodyValue{State: BodyComplete, Value: "body"}) || len(change.Message.Parts) != 0 {
					t.Fatalf("recovered normalized change = %#v, want exact IMAP fault message", change)
				}
			} else if testCase.operation == "part" {
				page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
				if err != nil || len(page.Changes) != 1 || page.ObservedUIDValidity != 1 || page.HasMore || page.NextCursor == "" || page.Changes[0].Message == nil || page.Changes[0].Message.RFCMessageID != "<imap-attachment@example.test>" || len(page.Changes[0].Message.Parts) != 1 || page.Changes[0].Message.Parts[0] != (PartDescriptor{Path: "1", Filename: "x.bin", MIMEType: "application/octet-stream", Disposition: DispositionAttachment, DeclaredSize: 5}) {
					t.Fatalf("recovered baseline Synchronize() = %#v, %v", page, err)
				}
				part, err := opened.FetchPart(context.Background(), PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: "1"})
				if err != nil || part == nil {
					t.Fatalf("recovered FetchPart() = %v", err)
				}
				value, readErr := io.ReadAll(part)
				closeErr := part.Close()
				gotDigest := sha256.Sum256(value)
				expectedDigest := sha256.Sum256([]byte("Fault"))
				partDigest, complete := part.SHA256()
				if readErr != nil || closeErr != nil || string(value) != "Fault" || gotDigest != expectedDigest || partDigest != expectedDigest || !complete || part.Descriptor().Path != "1" || part.Descriptor().DeclaredSize != 5 {
					t.Fatalf("recovered FetchPart() = %q, read=%v close=%v", value, readErr, closeErr)
				}
			}
			status := readAuthoritativeMailStatus(t, root, fixtureRoot)
			if len(status.Messages) != 1 || status.Messages[0].UID != 1 || status.NextUID != 2 {
				t.Fatalf("authoritative projection after %s = %#v, want unchanged UID 1", testCase.name, status)
			}
			if testCase.fault != "" {
				wantSeen := 2
				if len(status.Faults) != 1 || status.Faults[0].Name != testCase.fault || status.Faults[0].Seen != wantSeen || status.Faults[0].Consumed != 1 {
					t.Fatalf("fault status after %s = %#v, want one consumed occurrence after retry", testCase.name, status.Faults)
				}
			}
		})
	}
}

func TestPythonAcceptanceFixtureIMAPDelayedLiteral(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	control := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_control.py")
	fixtureRoot := t.TempDir()
	raw := "Message-ID: <imap-delay@example.test>\r\nSubject: delayed\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nbody\r\n"
	stateBytes, err := json.Marshal(map[string]any{"uidValidity": 1, "nextUID": 2, "messages": []map[string]any{{"uid": 1, "flags": []string{}, "labels": []string{"INBOX"}, "raw": raw}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), stateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	certificate, _, roots := localCertificateAuthorityLeaves(t, "localhost", "wrong-host")
	certPath, keyPath := writePythonFixtureCertificate(t, fixtureRoot, "fixture", certificate)
	environment := append(os.Environ(),
		"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath,
		"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
	)
	_, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	phase := pythonFixtureCommand(t, control, "--root", fixtureRoot, "phase", "imap", "header-fetch", "1", "pause")
	phase.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	if output, err := phase.CombinedOutput(); err != nil {
		t.Fatalf("configure delayed IMAP phase = %v (%s)", err, output)
	}
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, err := identity.ParseAccountID("92000001-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x92}, 32))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test", Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	type syncResult struct {
		page SyncPage
		err  error
	}
	done := make(chan syncResult, 1)
	syncContext, cancelSync := context.WithTimeout(context.Background(), fixtureWait(5*time.Second))
	defer cancelSync()
	go func() {
		page, err := opened.Synchronize(syncContext, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
		done <- syncResult{page: page, err: err}
	}()
	wait := pythonFixtureCommand(t, control, "--root", fixtureRoot, "wait-phase", "imap", "header-fetch", "1", "--timeout-ms", fixtureWaitMS(5000))
	wait.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	if output, err := wait.CombinedOutput(); err != nil || !strings.Contains(string(output), `"occurrence":1`) {
		resume := pythonFixtureCommand(t, control, "--root", fixtureRoot, "phase", "imap", "header-fetch", "1", "resume")
		resume.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
		_, _ = resume.CombinedOutput()
		t.Fatalf("wait delayed IMAP phase = %v (%s)", err, output)
	}
	resume := pythonFixtureCommand(t, control, "--root", fixtureRoot, "phase", "imap", "header-fetch", "1", "resume")
	resume.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	if output, err := resume.CombinedOutput(); err != nil {
		t.Fatalf("resume delayed IMAP phase = %v (%s)", err, output)
	}
	var result syncResult
	select {
	case result = <-done:
	case <-time.After(fixtureWait(5 * time.Second)):
		t.Fatal("Synchronize() did not return after literal barrier resume")
	}
	page, err := result.page, result.err
	if err != nil || len(page.Changes) != 1 {
		t.Fatalf("delayed Synchronize() = %#v, %v", page, err)
	}
	if page.ObservedUIDValidity != 1 || page.HasMore || page.NextCursor == "" || page.Changes[0].Ref.RawID != "1" || page.Changes[0].Message == nil || page.Changes[0].Message.RFCMessageID != "<imap-delay@example.test>" || page.Changes[0].Message.Subject != "delayed" || page.Changes[0].Message.TextBody != (BodyValue{State: BodyComplete, Value: "body"}) {
		t.Fatalf("delayed Synchronize() projection = %#v, want exact normalized message", page)
	}
	status := readAuthoritativeMailStatus(t, root, fixtureRoot)
	if len(status.Messages) != 1 || status.Messages[0].UID != 1 {
		t.Fatalf("delayed projection = %#v, want unchanged mailbox", status)
	}
}

func TestPythonAcceptanceFixtureUIDGapsExpungeAndUIDValidityReset(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	fixtureRoot := t.TempDir()
	messages := []map[string]any{
		{"uid": 1, "flags": []string{}, "labels": []string{"INBOX"}, "raw": "Message-ID: <uid-1@example.test>\r\nSubject: one\r\n\r\none\r\n"},
		{"uid": 4, "flags": []string{}, "labels": []string{"INBOX"}, "raw": "Message-ID: <uid-4@example.test>\r\nSubject: four\r\n\r\nfour\r\n"},
		{"uid": 9, "flags": []string{}, "labels": []string{"INBOX"}, "raw": "Message-ID: <uid-9@example.test>\r\nSubject: nine\r\n\r\nnine\r\n"},
	}
	stateBytes, err := json.Marshal(map[string]any{"uidValidity": 11, "nextUID": 10, "messages": messages})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), stateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	certificate, roots := localCertificate(t, "localhost")
	certPath, keyPath := writePythonFixtureCertificate(t, fixtureRoot, "fixture", certificate)
	command, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", append(os.Environ(),
		"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath,
		"PLAINPOST_ACCEPTANCE_IMAP_UIDEXPUNGE=1",
		"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
	))
	t.Cleanup(func() {
		if command.Process != nil {
			_ = command.Process.Kill()
		}
		_ = command.Wait()
	})
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, err := identity.ParseAccountID("93000001-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x93}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 11}
	opened, err := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test", Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled, Overrides: MailboxOverrides{TrashID: "Trash"}}}, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	page1, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 2})
	if err != nil || page1.ObservedUIDValidity != 11 || !page1.HasMore || len(page1.Changes) != 2 || page1.Changes[0].Ref.RawID != "1" || page1.Changes[1].Ref.RawID != "4" {
		t.Fatalf("UID-gap page 1 = %#v, %v; want exact UIDs 1,4 with continuation", page1, err)
	}
	validity, lastUID, err := ParseCursor(page1.NextCursor, ProviderGeneric, mailbox)
	if err != nil || validity != 11 || lastUID != 4 {
		t.Fatalf("UID-gap page 1 cursor = %q, validity=%d uid=%d err=%v", page1.NextCursor, validity, lastUID, err)
	}
	page2, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, Cursor: page1.NextCursor, PageSize: 2})
	if err != nil || page2.ObservedUIDValidity != 11 || page2.HasMore || len(page2.Changes) != 1 || page2.Changes[0].Ref.RawID != "9" || page2.NextCursor == "" {
		t.Fatalf("UID-gap page 2 = %#v, %v; want only UID 9 and committed cursor", page2, err)
	}
	mutate := func(source string) {
		t.Helper()
		mutation := pythonFixtureCommand(t, "-c", source)
		mutation.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
		if output, err := mutation.CombinedOutput(); err != nil {
			t.Fatalf("authoritative fixture mutation = %v (%s)", err, output)
		}
	}
	deleted, err := opened.Apply(context.Background(), Operation{ID: "expunge-uid-4", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "4"}}})
	if err != nil || deleted.State != OutcomeApplied || deleted.Code != CodeApplied {
		t.Fatalf("UID EXPUNGE delete = %#v, %v; want applied outcome", deleted, err)
	}
	reconcile, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: page2.NextCursor, PageSize: 10, Membership: membershipOf([]string{"1", "4", "9"})})
	// UIDs 1 and 9 are held already: the reconcile reads neither again.
	if err != nil || len(reconcile.Changes) != 1 || reconcile.Changes[0].Ref.RawID != "4" || reconcile.Changes[0].Kind != ChangeMembershipRemoved || reconcile.HasMore {
		t.Fatalf("expunge reconcile = %#v, %v; want one exact membership removal without duplicate UIDs", reconcile, err)
	}
	mutate("import os; from pathlib import Path; from plainpost_acceptance_mail_state import configure_root, transaction; configure_root(Path(os.environ['PLAINPOST_ACCEPTANCE_MAIL_ROOT'])); transaction(lambda state: state.update(uidValidity=12, nextUID=3, messages=[{'uid': 2, 'flags': [], 'labels': ['INBOX'], 'raw': 'Message-ID: <uid-reset@example.test>\\r\\nSubject: reset\\r\\n\\r\\nreset\\r\\n'}]))")
	reset, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: page2.NextCursor, PageSize: 10})
	if err != nil || !reset.EpochReset || reset.ObservedUIDValidity != 12 || reset.NextCursor != "" || reset.HasMore || len(reset.Changes) != 0 {
		t.Fatalf("UIDVALIDITY reset = %#v, %v; want empty fenced result", reset, err)
	}
	baseline, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 10})
	if err != nil || len(baseline.Changes) != 1 || baseline.ObservedUIDValidity != 12 || baseline.Changes[0].Ref.RawID != "2" || baseline.Changes[0].Message == nil || baseline.Changes[0].Message.Subject != "reset" {
		t.Fatalf("post-reset baseline = %#v, %v; want only UID 2 reset message", baseline, err)
	}
}

func TestPythonAcceptanceFixtureIMAPIdleWakeup(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	control := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_control.py")
	fixtureRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), []byte(`{"uidValidity":1,"nextUID":2,"messages":[{"uid":1,"flags":[],"labels":["INBOX"],"raw":"Message-ID: <idle-baseline@example.test>\r\nSubject: idle baseline\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nbody\r\n"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	certificate, roots := localCertificate(t, "localhost")
	certPath, keyPath := writePythonFixtureCertificate(t, fixtureRoot, "fixture", certificate)
	environment := append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath, "PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath, "PLAINPOST_ACCEPTANCE_IMAP_IDLE=1", "PLAINPOST_ACCEPTANCE_IMAP_WAIT_FOR_IDLE_CHANGE=1", "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	command, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	t.Cleanup(func() {
		if command.Process != nil {
			_ = command.Process.Kill()
		}
		_ = command.Wait()
	})
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, err := identity.ParseAccountID("93000002-0000-4000-8000-000000000002")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x94}, 32))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test", Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	baseline, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 10})
	if err != nil || baseline.ObservedUIDValidity != 1 || baseline.NextCursor == "" || baseline.HasMore || len(baseline.Changes) != 1 || baseline.Changes[0].Ref.RawID != "1" || baseline.Changes[0].Message == nil || baseline.Changes[0].Message.RFCMessageID != "<idle-baseline@example.test>" || baseline.Changes[0].Message.Subject != "idle baseline" || baseline.Changes[0].Message.TextBody != (BodyValue{State: BodyComplete, Value: "body"}) {
		t.Fatalf("IDLE baseline = %#v, %v; want exact one-message projection and cursor", baseline, err)
	}
	type changeResult struct {
		signal ChangeSignal
		err    error
	}
	done := make(chan changeResult, 1)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureWait(5*time.Second))
	defer cancel()
	go func() {
		signal, err := opened.WaitForChange(ctx, ChangeRequest{Mailbox: mailbox, Cursor: baseline.NextCursor, MaximumWait: 4 * time.Second})
		done <- changeResult{signal: signal, err: err}
	}()
	wait := pythonFixtureCommand(t, control, "--root", fixtureRoot, "wait-phase", "imap", "idle", "1", "--timeout-ms", fixtureWaitMS(3000))
	wait.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	if output, err := wait.CombinedOutput(); err != nil || !strings.Contains(string(output), `"occurrence":1`) {
		select {
		case result := <-done:
			t.Fatalf("wait IDLE barrier = %v (%s), fixture phases=%#v, wait result=%#v/%v", err, output, readAuthoritativeMailStatus(t, root, fixtureRoot).PhaseCounters, result.signal, result.err)
		default:
			t.Fatalf("wait IDLE barrier = %v (%s), fixture phases=%#v", err, output, readAuthoritativeMailStatus(t, root, fixtureRoot).PhaseCounters)
		}
	}
	appendMessage := pythonFixtureCommand(t, control, "--root", fixtureRoot, "append-matrix-message")
	appendMessage.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	if output, err := appendMessage.CombinedOutput(); err != nil || !strings.Contains(string(output), `"operation":"append-matrix-message"`) || !strings.Contains(string(output), `"uid":2`) {
		t.Fatalf("append IDLE transition = %v (%s)", err, output)
	}
	select {
	case result := <-done:
		if result.err != nil || result.signal.Kind != SignalProviderChange || result.signal.Mailbox != mailbox {
			t.Fatalf("IDLE WaitForChange() = %#v, %v; want exact provider change signal", result.signal, result.err)
		}
	case <-time.After(fixtureWait(5 * time.Second)):
		t.Fatal("IDLE WaitForChange() did not return after authoritative append")
	}
	status := readAuthoritativeMailStatus(t, root, fixtureRoot)
	if status.UIDValidity != 1 || status.NextUID != 3 || len(status.Messages) != 2 || status.Messages[0].UID != 1 || status.Messages[1].UID != 2 || imapPhaseCount(status, "idle") != 1 {
		t.Fatalf("IDLE authoritative state = %#v; want exact two-message state and one IDLE phase", status)
	}
}

func TestPythonAcceptanceFixtureIMAPPollFallbackPublishesExactTransition(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	control := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_control.py")
	fixtureRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), []byte(`{"uidValidity":1,"nextUID":2,"messages":[{"uid":1,"flags":[],"labels":["INBOX"],"raw":"Message-ID: <poll-baseline@example.test>\r\nSubject: poll baseline\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nbody\r\n"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	certificate, roots := localCertificate(t, "localhost")
	certPath, keyPath := writePythonFixtureCertificate(t, fixtureRoot, "poll", certificate)
	environment := append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath, "PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	_, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, err := identity.ParseAccountID("93000003-0000-4000-8000-000000000003")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x95}, 32))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test", Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	baseline, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 10})
	if err != nil || baseline.ObservedUIDValidity != 1 || baseline.NextCursor == "" || baseline.HasMore || len(baseline.Changes) != 1 || baseline.Changes[0].Ref.RawID != "1" || baseline.Changes[0].Message == nil || baseline.Changes[0].Message.RFCMessageID != "<poll-baseline@example.test>" || baseline.Changes[0].Message.Subject != "poll baseline" || baseline.Changes[0].Message.TextBody != (BodyValue{State: BodyComplete, Value: "body"}) {
		t.Fatalf("poll baseline = %#v, %v; want exact one-message projection and cursor", baseline, err)
	}
	signal, err := opened.WaitForChange(context.Background(), ChangeRequest{Mailbox: mailbox, Cursor: baseline.NextCursor, MaximumWait: time.Second})
	if err != nil || signal.Kind != SignalPollDue || signal.Mailbox != mailbox {
		t.Fatalf("poll WaitForChange() = %#v, %v; want bounded poll-due signal", signal, err)
	}
	appendMessage := pythonFixtureCommand(t, control, "--root", fixtureRoot, "append-matrix-message")
	appendMessage.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	if output, err := appendMessage.CombinedOutput(); err != nil || !strings.Contains(string(output), `"operation":"append-matrix-message"`) || !strings.Contains(string(output), `"uid":2`) {
		t.Fatalf("append poll transition = %v (%s)", err, output)
	}
	incremental, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: baseline.NextCursor, PageSize: 10})
	validity, lastUID, cursorErr := ParseCursor(incremental.NextCursor, ProviderGeneric, mailbox)
	// UID 1 is held already and is not read again; only the new UID 2 is.
	if err != nil || incremental.ObservedUIDValidity != 1 || incremental.NextCursor == "" || incremental.HasMore || len(incremental.Changes) != 1 || cursorErr != nil || validity != 1 || lastUID != 2 {
		t.Fatalf("poll incremental = %#v, %v; cursor validity=%d lastUID=%d cursorErr=%v; want the new message alone with UID 2 cursor", incremental, err, validity, lastUID, cursorErr)
	}
	transitionChange := incremental.Changes[0]
	if transitionChange.Kind != ChangeUpsert || transitionChange.Ref.RawID != "2" || transitionChange.Message == nil {
		t.Fatalf("poll incremental transition change = %#v; want exact normalized UID 2 transition", transitionChange)
	}
	transition := transitionChange.Message
	if transition.RFCMessageID != "<imap-matrix-transition@example.test>" || transition.ProviderStableID != genericProviderMessageIdentity(mailbox, "2") || transition.ProviderThreadID != genericProviderMessageIdentity(mailbox, "2") || len(transition.InReplyTo) != 0 || len(transition.References) != 0 || !reflect.DeepEqual(transition.From, []Address{{Mailbox: "acceptance@example.test"}}) || transition.Sender != nil || len(transition.ReplyTo) != 0 || !reflect.DeepEqual(transition.To, []Address{{Mailbox: "recipient@example.test"}}) || len(transition.CC) != 0 || len(transition.BCC) != 0 || transition.Subject != "IMAP matrix transition" || !transition.ReceivedAt.Equal(time.Date(2026, 8, 10, 12, 34, 56, 0, time.UTC)) || transition.SentAt != nil || len(transition.Flags) != 0 || len(transition.Labels) != 0 || transition.TextBody != (BodyValue{State: BodyComplete, Value: "IMAP matrix transition body"}) || transition.HTMLBody != (BodyValue{State: BodyAbsent}) || len(transition.Parts) != 0 {
		t.Fatalf("poll incremental transition message = %#v; want exact normalized UID 2 transition", *transition)
	}
	status := readAuthoritativeMailStatus(t, root, fixtureRoot)
	if status.UIDValidity != 1 || status.NextUID != 3 || len(status.Messages) != 2 || status.Messages[0].UID != 1 || status.Messages[1].UID != 2 || imapPhaseCount(status, "idle") != 0 {
		t.Fatalf("poll authoritative state = %#v; want exact two-message state and no IDLE phase", status)
	}
}

func TestPythonAcceptanceFixtureDrivesGenericSMTPSubmit(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	fixtureRoot := t.TempDir()
	certificate, roots := localCertificate(t, "localhost")
	certPath := filepath.Join(fixtureRoot, "fixture.crt")
	keyPath := filepath.Join(fixtureRoot, "fixture.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	_, port := startPythonFixture(t, fixtureScript, fixtureRoot, "smtp", append(os.Environ(),
		"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath,
		"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
	))
	control := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_control.py")
	arm := pythonFixtureCommand(t, control, "--root", fixtureRoot, "arm-fault", "smtp-delivery", "2", "temporary")
	arm.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	if output, err := arm.CombinedOutput(); err != nil {
		t.Fatalf("arm SMTP occurrence fault = %v (%s)", err, output)
	}
	submit := func() (smtpwire.Result, error) {
		result, _, err := smtpwire.SubmitWithCapabilities(context.Background(), smtpwire.Endpoint{Host: "localhost", Port: port}, "acceptance@example.test", "acceptance-password", false, "sender@example.test", []string{"recipient@example.test"}, []byte("Message-ID: <submit@example.test>\r\nSubject: submit\r\n\r\nbody\r\n"), smtpwire.Options{
			DialContext: (&net.Dialer{}).DialContext,
			TLSConfig: func(host string) *tls.Config {
				return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
			},
		})
		if err != nil || result != smtpwire.Accepted {
			return result, fmt.Errorf("result=%v err=%v", result, err)
		}
		return result, nil
	}
	results := make(chan struct {
		result smtpwire.Result
		err    error
	}, 3)
	for range 3 {
		go func() {
			result, err := submit()
			results <- struct {
				result smtpwire.Result
				err    error
			}{result, err}
		}()
	}
	accepted := 0
	temporary := 0
	for range 3 {
		outcome := <-results
		if outcome.err != nil {
			temporary++
			continue
		}
		if outcome.result == smtpwire.Accepted {
			accepted++
		}
	}
	if accepted != 2 || temporary != 1 {
		t.Fatalf("occurrence-N SMTP outcomes = accepted %d temporary %d, want 2/1", accepted, temporary)
	}
	statusOutput, err := pythonFixtureCommand(t, control, "--root", fixtureRoot, "status").Output()
	if err != nil {
		t.Fatal(err)
	}
	var authorityStatus struct {
		Faults       []struct{ Seen, Consumed int } `json:"faults"`
		Observations []struct{ Kind string }        `json:"observations"`
	}
	if err := json.Unmarshal(statusOutput, &authorityStatus); err != nil {
		t.Fatal(err)
	}
	faultObservations := 0
	for _, observation := range authorityStatus.Observations {
		if observation.Kind == "fault-fired" {
			faultObservations++
		}
	}
	if len(authorityStatus.Faults) != 1 || authorityStatus.Faults[0].Seen != 3 || authorityStatus.Faults[0].Consumed != 1 || faultObservations != 1 {
		t.Fatalf("occurrence-N SMTP authority = %s", statusOutput)
	}
	status := readAuthoritativeMailStatus(t, root, fixtureRoot)
	if lines := len(status.Deliveries); lines != 2 {
		t.Fatalf("Python fixture persisted %d authoritative deliveries, want two identical accepted DATA rows", lines)
	}
}

// TestPythonAcceptanceFixtureSMTPFaultsDriveProductionOutcomes crosses the
// typed SMTP controls with the production provider runtime. The expected
// operation class is asserted independently from the private fixture counts:
// rejection never accepts DATA, while a post-DATA disconnect records one
// delivery and remains delivery-uncertain.
func TestPythonAcceptanceFixtureSMTPFaultsDriveProductionOutcomes(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	cases := []struct {
		name            string
		fault           string
		faultOccurrence int
		resultClass     string
		wantOutcome     OperationOutcome
		wantDeliveries  int
		needsIMAP       bool
		wantErrorTag    ErrorTag
	}{
		{name: "authentication-rejection", fault: "smtp-authentication", resultClass: "rejected", wantErrorTag: TagAuthentication},
		{name: "recipient-451", fault: "smtp-recipient-451", resultClass: "temporary", wantOutcome: OperationOutcome{State: OutcomeRejected, Code: CodeProviderRejected, SentCopy: SentCopyNotApplicable}},
		{name: "recipient-550", fault: "smtp-recipient-550", resultClass: "rejected", wantOutcome: OperationOutcome{State: OutcomeRejected, Code: CodeProviderRejected, SentCopy: SentCopyNotApplicable}},
		{name: "after-354-uncertain", fault: "smtp-after-354", resultClass: "disconnect", wantOutcome: OperationOutcome{State: OutcomeDeliveryUncertain, Code: CodeAcceptanceUnknown, SentCopy: SentCopyUnknown}},
		{name: "mid-data-uncertain", fault: "smtp-mid-data", resultClass: "disconnect", wantOutcome: OperationOutcome{State: OutcomeDeliveryUncertain, Code: CodeAcceptanceUnknown, SentCopy: SentCopyUnknown}},
		{name: "after-data-uncertain", fault: "smtp-final-reply", resultClass: "disconnect", wantOutcome: OperationOutcome{State: OutcomeDeliveryUncertain, Code: CodeAcceptanceUnknown, SentCopy: SentCopyUnknown}, wantDeliveries: 1},
		{name: "quit-loss-after-acceptance", fault: "smtp-quit-loss", resultClass: "disconnect", wantOutcome: OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyNotApplicable}, wantDeliveries: 1},
		{name: "sent-append-failure", fault: "imap-sent-append", faultOccurrence: 1, resultClass: "temporary", wantOutcome: OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyMissing}, needsIMAP: true, wantDeliveries: 1},
	}
	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			root := repoRootForProviderTest(t)
			fixtureRoot := t.TempDir()
			certificate, roots := localCertificate(t, "localhost")
			certPath := filepath.Join(fixtureRoot, "fixture.crt")
			keyPath := filepath.Join(fixtureRoot, "fixture.key")
			if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}), 0o600); err != nil {
				t.Fatal(err)
			}
			keyDER, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
				t.Fatal(err)
			}
			environment := append(os.Environ(),
				"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
				"PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath,
				"PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath,
				"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
			)
			_, smtpPort := startPythonFixture(t, filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py"), fixtureRoot, "smtp", environment)
			var imapPort uint16
			if testCase.needsIMAP {
				imapPort = func() uint16 {
					_, port := startPythonFixture(t, filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py"), fixtureRoot, "imap", environment)
					return port
				}()
			}
			if imapPort == 0 {
				imapPort = 1
			}
			control := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_control.py")
			faultOccurrence := testCase.faultOccurrence
			if faultOccurrence == 0 {
				faultOccurrence = 1
			}
			arm := pythonFixtureCommand(t, control, "--root", fixtureRoot, "arm-fault", testCase.fault, strconv.Itoa(faultOccurrence), testCase.resultClass)
			arm.Env = append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
			if output, err := arm.CombinedOutput(); err != nil {
				t.Fatalf("arm %s = %v (%s)", testCase.fault, err, output)
			}
			previousTLS := runtimeTLSConfig
			runtimeTLSConfig = func(host string) *tls.Config {
				return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
			}
			t.Cleanup(func() { runtimeTLSConfig = previousTLS })
			account, err := identity.ParseAccountID("91919191-9191-4919-8919-919191919191")
			if err != nil {
				t.Fatal(err)
			}
			logical, err := identity.NewLogicalMailboxID(make([]byte, 32))
			if err != nil {
				t.Fatal(err)
			}
			sentPolicy := SentDisabled
			if testCase.needsIMAP {
				sentPolicy = SentAppendRequired
			}
			opened, err := Open(context.Background(), SessionConfig{
				Account: account, Logical: logical, Provider: ProviderGeneric,
				IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test",
				Generic: &GenericProfile{
					Authentication: AuthenticationPassword,
					IMAP:           Endpoint{Host: "localhost", Port: imapPort, Security: TransportImplicitTLS},
					SMTP:           Endpoint{Host: "localhost", Port: smtpPort, Security: TransportSTARTTLS},
					SentPolicy:     sentPolicy, Overrides: MailboxOverrides{SentID: "Sent"},
				},
			}, &recordingSecretStore{value: []byte("acceptance-password")})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = opened.Close() })
			outcome, applyErr := opened.Apply(context.Background(), Operation{ID: "typed-smtp", Kind: OperationSubmit, Submit: &SubmitOperation{
				EnvelopeFrom: "sender@example.test", Recipients: []string{"recipient@example.test"},
				MessageID: "<typed-smtp@example.test>", Message: []byte("Message-ID: <typed-smtp@example.test>\r\nSubject: typed\r\n\r\nbody\r\n"),
			}})
			if testCase.wantErrorTag != "" {
				var providerErr *ProviderError
				if applyErr == nil || !errors.As(applyErr, &providerErr) || providerErr.Tag != testCase.wantErrorTag || outcome != (OperationOutcome{}) {
					t.Fatalf("Python fixture %s error outcome = %#v, %v; want %s", testCase.name, outcome, applyErr, testCase.wantErrorTag)
				}
			} else if applyErr != nil || outcome != testCase.wantOutcome {
				t.Fatalf("Python fixture %s outcome = %#v, %v; want %#v", testCase.name, outcome, applyErr, testCase.wantOutcome)
			}
			status := readAuthoritativeMailStatus(t, root, fixtureRoot)
			if got := len(status.Deliveries); got != testCase.wantDeliveries {
				t.Fatalf("Python fixture %s deliveries = %d, want %d", testCase.name, got, testCase.wantDeliveries)
			}
		})
	}
}

// TestPythonAcceptanceFixtureSMTPTLSModesRejectBeforeAuthenticationAndRecover
// crosses the fixture's startup modes with the production generic SMTP
// provider. Certificate and protocol-version failures must happen before the
// fixture receives any authentication command, and restoring the normal mode
// must permit the next authenticated submission.
func TestPythonAcceptanceFixtureSMTPTLSModesRejectBeforeAuthenticationAndRecover(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	fixtureRoot := t.TempDir()
	validCertificate, wrongCertificate, roots := localCertificateAuthorityLeaves(t, "localhost", "wrong-host.example.test")
	validCertPath, validKeyPath := writePythonFixtureCertificate(t, fixtureRoot, "valid", validCertificate)
	wrongCertPath, wrongKeyPath := writePythonFixtureCertificate(t, fixtureRoot, "wrong-host", wrongCertificate)
	untrustedCertificate, _ := localCertificate(t, "localhost")
	untrustedCertPath, untrustedKeyPath := writePythonFixtureCertificate(t, fixtureRoot, "untrusted", untrustedCertificate)
	baseEnvironment := append(os.Environ(),
		"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+validCertPath,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+validKeyPath,
		"PLAINPOST_ACCEPTANCE_SMTP_WRONG_HOST_TLS_CERT="+wrongCertPath,
		"PLAINPOST_ACCEPTANCE_SMTP_WRONG_HOST_TLS_KEY="+wrongKeyPath,
		"PLAINPOST_ACCEPTANCE_SMTP_UNTRUSTED_TLS_CERT="+untrustedCertPath,
		"PLAINPOST_ACCEPTANCE_SMTP_UNTRUSTED_TLS_KEY="+untrustedKeyPath,
		"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
	)
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })

	apply := func(t *testing.T, mode, operationID string) (OperationOutcome, error) {
		t.Helper()
		environment := append(append([]string{}, baseEnvironment...), "PLAINPOST_ACCEPTANCE_SMTP_TLS_MODE="+mode)
		command, smtpPort := startPythonFixture(t, fixtureScript, fixtureRoot, "smtp", environment)
		defer func() {
			if command.Process != nil {
				_ = command.Process.Kill()
			}
			_ = command.Wait()
		}()
		account, err := identity.ParseAccountID("92929292-9292-4929-8929-929292929292")
		if err != nil {
			t.Fatal(err)
		}
		logicalBytes := make([]byte, 32)
		copy(logicalBytes, operationID)
		logical, err := identity.NewLogicalMailboxID(logicalBytes)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := Open(context.Background(), SessionConfig{
			Account: account, Logical: logical, Provider: ProviderGeneric,
			IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test",
			Generic: &GenericProfile{
				Authentication: AuthenticationPassword,
				IMAP:           Endpoint{Host: "localhost", Port: 1, Security: TransportImplicitTLS},
				SMTP:           Endpoint{Host: "localhost", Port: smtpPort, Security: TransportSTARTTLS},
				SentPolicy:     SentDisabled,
			},
		}, &recordingSecretStore{value: []byte("acceptance-password")})
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Close()
		return opened.Apply(context.Background(), Operation{ID: operationID, Kind: OperationSubmit, Submit: &SubmitOperation{
			EnvelopeFrom: "sender@example.test", Recipients: []string{"recipient@example.test"},
			MessageID: "<" + operationID + "@example.test>",
			Message:   []byte("Message-ID: <" + operationID + "@example.test>\r\nSubject: TLS mode\r\n\r\nbody\r\n"),
		}})
	}

	for _, testCase := range []struct {
		mode                   string
		tag                    ErrorTag
		authenticationCommands int
	}{
		{mode: "wrong-host", tag: TagTLS},
		{mode: "untrusted-cert", tag: TagTLS},
		{mode: "legacy-tls", tag: TagTLS},
		{mode: "auth-before-starttls", tag: TagProtocol},
	} {
		outcome, applyErr := apply(t, testCase.mode, "tls-"+testCase.mode)
		var providerErr *ProviderError
		if applyErr == nil || !errors.As(applyErr, &providerErr) || providerErr.Tag != testCase.tag || outcome != (OperationOutcome{}) {
			t.Errorf("Python fixture SMTP mode %s outcome = %#v, %v; want %s before authentication", testCase.mode, outcome, applyErr, testCase.tag)
		}
		if got := smtpPhaseCount(readAuthoritativeMailStatus(t, root, fixtureRoot), "authentication-command"); got != testCase.authenticationCommands {
			t.Errorf("Python fixture SMTP mode %s authentication-command count = %d, want %d", testCase.mode, got, testCase.authenticationCommands)
		}
	}

	outcome, applyErr := apply(t, "normal", "tls-normal-recovery")
	if applyErr != nil || outcome != (OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyNotApplicable}) {
		t.Fatalf("Python fixture restored normal SMTP outcome = %#v, %v; want accepted", outcome, applyErr)
	}
	if got := smtpPhaseCount(readAuthoritativeMailStatus(t, root, fixtureRoot), "authentication"); got != 1 {
		t.Fatalf("Python fixture restored normal SMTP authentication count = %d, want one", got)
	}
	if got := smtpPhaseCount(readAuthoritativeMailStatus(t, root, fixtureRoot), "authentication-command"); got != 1 {
		t.Fatalf("Python fixture restored normal SMTP authentication-command count = %d, want one", got)
	}
}

func TestPythonAcceptanceFixtureIMAPTLSModesRejectBeforeAuthenticationAndRecover(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	fixtureRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), []byte(`{"uidValidity":1,"nextUID":1,"messages":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	validCertificate, wrongCertificate, roots := localCertificateAuthorityLeaves(t, "localhost", "wrong-host.example.test")
	validCertPath, validKeyPath := writePythonFixtureCertificate(t, fixtureRoot, "imap-valid", validCertificate)
	wrongCertPath, wrongKeyPath := writePythonFixtureCertificate(t, fixtureRoot, "imap-wrong-host", wrongCertificate)
	untrustedCertificate, _ := localCertificate(t, "localhost")
	untrustedCertPath, untrustedKeyPath := writePythonFixtureCertificate(t, fixtureRoot, "imap-untrusted", untrustedCertificate)
	baseEnvironment := append(os.Environ(),
		"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+validCertPath,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+validKeyPath,
		"PLAINPOST_ACCEPTANCE_IMAP_WRONG_HOST_TLS_CERT="+wrongCertPath,
		"PLAINPOST_ACCEPTANCE_IMAP_WRONG_HOST_TLS_KEY="+wrongKeyPath,
		"PLAINPOST_ACCEPTANCE_IMAP_UNTRUSTED_TLS_CERT="+untrustedCertPath,
		"PLAINPOST_ACCEPTANCE_IMAP_UNTRUSTED_TLS_KEY="+untrustedKeyPath,
		"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
	)
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, err := identity.ParseAccountID("95000001-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x99}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		mode string
		want ErrorTag
	}{
		{mode: "wrong-host", want: TagTLS},
		{mode: "untrusted-cert", want: TagTLS},
		{mode: "legacy-tls", want: TagTLS},
	} {
		t.Run(testCase.mode, func(t *testing.T) {
			environment := append(append([]string{}, baseEnvironment...), "PLAINPOST_ACCEPTANCE_IMAP_TLS_MODE="+testCase.mode)
			command, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
			opened, openErr := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test", Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, &recordingSecretStore{value: []byte("acceptance-password")})
			if openErr != nil {
				t.Fatal(openErr)
			}
			t.Cleanup(func() { _ = opened.Close() })
			catalog, callErr := opened.DiscoverMailboxes(context.Background())
			if callErr == nil || catalog.Mailboxes != nil {
				t.Fatalf("IMAP TLS mode %s catalog = %#v, %v; want empty failed result", testCase.mode, catalog, callErr)
			}
			var providerErr *ProviderError
			if !errors.As(callErr, &providerErr) || providerErr.Tag != testCase.want {
				t.Fatalf("IMAP TLS mode %s error = %v; want %s", testCase.mode, callErr, testCase.want)
			}
			if err := opened.Close(); err != nil {
				t.Fatal(err)
			}
			status := readAuthoritativeMailStatus(t, root, fixtureRoot)
			if got := imapPhaseCount(status, "authentication"); got != 0 {
				t.Fatalf("IMAP TLS mode %s authentication count = %d; want zero", testCase.mode, got)
			}
			if command.Process != nil {
				_ = command.Process.Kill()
			}
			_ = command.Wait()
		})
	}
	t.Run("normal-recovery", func(t *testing.T) {
		environment := append(append([]string{}, baseEnvironment...), "PLAINPOST_ACCEPTANCE_IMAP_TLS_MODE=normal")
		command, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
		opened, openErr := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test", Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, &recordingSecretStore{value: []byte("acceptance-password")})
		if openErr != nil {
			t.Fatal(openErr)
		}
		t.Cleanup(func() { _ = opened.Close() })
		catalog, callErr := opened.DiscoverMailboxes(context.Background())
		if callErr != nil || len(catalog.Mailboxes) != 6 {
			t.Fatalf("normal IMAP TLS recovery catalog = %#v, %v; want six mailboxes", catalog, callErr)
		}
		if err := opened.Close(); err != nil {
			t.Fatal(err)
		}
		if got := imapPhaseCount(readAuthoritativeMailStatus(t, root, fixtureRoot), "authentication"); got != 1 {
			t.Fatalf("normal IMAP TLS recovery authentication count = %d; want one", got)
		}
		if command.Process != nil {
			_ = command.Process.Kill()
		}
		_ = command.Wait()
	})
}

func TestPythonAcceptanceFixtureTransitionsSurviveRestart(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	fixtureRoot := t.TempDir()
	initial := []byte(`{"uidValidity":1,"nextUID":1,"messages":[]}`)
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), initial, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mail-state.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	environment := append(os.Environ(),
		"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
		"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
	)
	for range 2 {
		command := pythonFixtureCommand(t, fixtureScript, "transition")
		command.Env = environment
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("provider transition = %v (%s)", err, output)
		}
	}
	persisted := readAuthoritativeMailStatus(t, root, fixtureRoot)
	if persisted.NextUID != 3 || len(persisted.Messages) != 2 || persisted.Messages[0].UID != 1 || persisted.Messages[1].UID != 2 {
		t.Fatalf("transitions persisted = %#v, want UIDs 1 and 2", persisted)
	}
	// A fresh process must use the SQLite authority and repair the projection,
	// rather than re-importing the old JSON snapshot.
	restart := pythonFixtureCommand(t, fixtureScript, "transition")
	restart.Env = environment
	if output, err := restart.CombinedOutput(); err != nil {
		t.Fatalf("restart transition = %v (%s)", err, output)
	}
	persisted = readAuthoritativeMailStatus(t, root, fixtureRoot)
	if persisted.NextUID != 4 || len(persisted.Messages) != 3 {
		t.Fatalf("restart projection = %#v, want three durable messages", persisted)
	}
}

func TestPythonAcceptanceFixtureConcurrentProductionIMAPAppendAndTransition(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	fixtureRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), []byte(`{"uidValidity":1,"nextUID":1,"messages":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	certificate, roots := localCertificate(t, "localhost")
	certPath := filepath.Join(fixtureRoot, "fixture.crt")
	keyPath := filepath.Join(fixtureRoot, "fixture.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	environment := append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath, "PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	_, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, err := identity.ParseAccountID("89898989-8989-4898-8898-898989898989")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test", Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	control := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_control.py")
	configurePause := pythonFixtureCommand(t, control, "--root", fixtureRoot, "phase", "imap", "append", "1", "pause")
	configurePause.Env = environment
	if output, err := configurePause.CombinedOutput(); err != nil {
		t.Fatalf("configure IMAP append pause = %v (%s)", err, output)
	}
	appendDone := make(chan error, 1)
	go func() {
		_, appendErr := opened.Apply(context.Background(), Operation{ID: "concurrent-append", Kind: OperationAppend, Append: &AppendOperation{Destination: MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 1}, Message: []byte("Message-ID: <concurrent-append@example.test>\r\n\r\nbody\r\n"), MessageID: "<concurrent-append@example.test>", Purpose: AppendDraft}})
		appendDone <- appendErr
	}()
	reached := pythonFixtureCommand(t, control, "--root", fixtureRoot, "wait-phase", "imap", "append", "1", "--timeout-ms", fixtureWaitMS(5000))
	reached.Env = environment
	if output, err := reached.CombinedOutput(); err != nil {
		t.Fatalf("wait for IMAP append boundary = %v (%s)", err, output)
	}
	transition := pythonFixtureCommand(t, fixtureScript, "transition")
	attempted := filepath.Join(fixtureRoot, "transition-attempted")
	completed := filepath.Join(fixtureRoot, "transition-completed")
	transition.Env = append(environment, "PLAINPOST_ACCEPTANCE_MAIL_TRANSITION_ATTEMPT_FILE="+attempted, "PLAINPOST_ACCEPTANCE_MAIL_TRANSITION_COMPLETE_FILE="+completed)
	var transitionOutput bytes.Buffer
	transition.Stdout = &transitionOutput
	transition.Stderr = &transitionOutput
	if err := transition.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if transition.ProcessState == nil {
			_ = transition.Process.Kill()
		}
		_ = transition.Wait()
	})
	if !waitForFile(attempted, fixtureWait(5*time.Second)) {
		t.Fatal("provider transition did not publish its attempt handshake")
	}
	lock, err := os.Open(filepath.Join(fixtureRoot, "mail-state-transaction.lock"))
	if err != nil {
		t.Fatal(err)
	}
	lockErr := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	_ = lock.Close()
	if lockErr == nil {
		t.Fatal("IMAP append did not hold the transaction boundary")
	}
	if lockErr != syscall.EWOULDBLOCK && lockErr != syscall.EAGAIN {
		t.Fatalf("transaction boundary probe = %v, want EWOULDBLOCK", lockErr)
	}
	if _, err := os.Stat(completed); err == nil {
		t.Fatal("provider transition completed before the held boundary was resumed")
	}
	resume := pythonFixtureCommand(t, control, "--root", fixtureRoot, "phase", "imap", "append", "1", "resume")
	resume.Env = environment
	if output, err := resume.CombinedOutput(); err != nil {
		t.Fatalf("resume IMAP append boundary = %v (%s)", err, output)
	}
	if !waitForFile(completed, fixtureWait(5*time.Second)) {
		t.Fatal("provider transition did not publish completion handshake")
	}
	if err := transition.Wait(); err != nil {
		t.Fatalf("concurrent provider transition = %v (%s)", err, transitionOutput.String())
	}
	if err := <-appendDone; err != nil {
		t.Fatalf("concurrent production IMAP APPEND = %v", err)
	}
	persisted := readAuthoritativeMailStatus(t, root, fixtureRoot)
	if len(persisted.Messages) != 2 {
		t.Fatalf("concurrent production IMAP state = %d messages, want 2", len(persisted.Messages))
	}
}

func TestPythonAcceptanceFixtureRestartRepairsAllStateProjections(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	stateModule := filepath.Join(root, "Scripts", "lib")
	fixtureRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), []byte(`{"uidValidity":1,"nextUID":1,"messages":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	environment := append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PYTHONPATH="+stateModule)
	seed := pythonFixtureCommand(t, "-c", "from plainpost_acceptance_mail_state import *; configure_root(__import__('pathlib').Path(__import__('os').environ['PLAINPOST_ACCEPTANCE_MAIL_ROOT'])); initialize(); arm_fault('smtp-delivery', 2, 'temporary'); trigger_fault('smtp-delivery'); trigger_fault('smtp-delivery'); configure_phase('smtp', 'delivery', 2, 'pause', 0); phase('smtp', 'delivery'); record_delivery('Message-ID: <identical@example.test>' + chr(10) + chr(10) + 'identical'); record_delivery('Message-ID: <identical@example.test>' + chr(10) + chr(10) + 'identical'); record_observation('fault-fired', 'smtp', 'delivery', 2, 'secret=not-output')")
	seed.Env = environment
	if output, err := seed.CombinedOutput(); err != nil {
		t.Fatalf("seed all state classes = %v (%s)", err, output)
	}
	for _, name := range []string{"mailbox.json", "smtp-deliveries.jsonl", "mail-control.json", "mail-observations.jsonl"} {
		if err := os.WriteFile(filepath.Join(fixtureRoot, name), []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	restart := pythonFixtureCommand(t, "-c", "from plainpost_acceptance_mail_state import initialize; initialize()")
	restart.Env = environment
	if output, err := restart.CombinedOutput(); err != nil {
		t.Fatalf("restart with stale projections = %v (%s)", err, output)
	}
	read := pythonFixtureCommand(t, "-c", "import json; from plainpost_acceptance_mail_state import read; print(json.dumps(read()))")
	read.Env = environment
	output, err := read.Output()
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Messages      []json.RawMessage `json:"messages"`
		Deliveries    []json.RawMessage `json:"deliveries"`
		Faults        []json.RawMessage `json:"faults"`
		Phases        []json.RawMessage `json:"phases"`
		PhaseCounters []json.RawMessage `json:"phase_counters"`
		Observations  []json.RawMessage `json:"observations"`
	}
	if err := json.Unmarshal(output, &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Messages) != 0 || len(state.Deliveries) != 2 || len(state.Faults) != 1 || len(state.Phases) != 1 || len(state.PhaseCounters) != 1 || len(state.Observations) != 3 {
		t.Fatalf("restart state classes = messages=%d deliveries=%d faults=%d phases=%d phase_counters=%d observations=%d", len(state.Messages), len(state.Deliveries), len(state.Faults), len(state.Phases), len(state.PhaseCounters), len(state.Observations))
	}
	var fault struct {
		Name        string `json:"name"`
		Occurrence  int    `json:"occurrence"`
		ResultClass string `json:"result_class"`
		Consumed    int    `json:"consumed"`
		Seen        int    `json:"seen"`
	}
	if err := json.Unmarshal(state.Faults[0], &fault); err != nil || fault.Name != "smtp-delivery" || fault.Occurrence != 2 || fault.ResultClass != "temporary" || fault.Seen != 2 || fault.Consumed != 1 {
		t.Fatalf("restart fault state = %s", state.Faults[0])
	}
	var phase struct {
		Protocol   string `json:"protocol"`
		Phase      string `json:"phase"`
		Occurrence int    `json:"occurrence"`
		Action     string `json:"action"`
		DelayMS    int    `json:"delay_ms"`
	}
	if err := json.Unmarshal(state.Phases[0], &phase); err != nil || phase.Protocol != "smtp" || phase.Phase != "delivery" || phase.Occurrence != 2 || phase.Action != "pause" || phase.DelayMS != 0 {
		t.Fatalf("restart phase state = %s", state.Phases[0])
	}
	var counter struct {
		Protocol string `json:"protocol"`
		Phase    string `json:"phase"`
		Count    int    `json:"count"`
	}
	if err := json.Unmarshal(state.PhaseCounters[0], &counter); err != nil || counter.Protocol != "smtp" || counter.Phase != "delivery" || counter.Count != 1 {
		t.Fatalf("restart phase counter state = %s", state.PhaseCounters[0])
	}
	var observations []struct {
		Sequence int `json:"sequence"`
	}
	for _, raw := range state.Observations {
		var observation struct {
			Sequence int `json:"sequence"`
		}
		if err := json.Unmarshal(raw, &observation); err != nil {
			t.Fatalf("restart observation = %s: %v", raw, err)
		}
		observations = append(observations, observation)
	}
	for index, observation := range observations {
		if observation.Sequence <= 0 || (index > 0 && observation.Sequence <= observations[index-1].Sequence) {
			t.Fatalf("restart observation sequences = %#v", observations)
		}
	}
	projection, err := os.ReadFile(filepath.Join(fixtureRoot, "mail-observations.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(projection, []byte(`"sequence"`)) {
		t.Fatalf("observation projection leaked authority sequence: %s", projection)
	}
}

func TestPythonAcceptanceFixtureProviderRestartMidPageAndAfterCommit(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	control := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_control.py")
	fixtureRoot := t.TempDir()
	state := map[string]any{
		"uidValidity": 1,
		"nextUID":     2,
		"messages":    []map[string]any{{"uid": 1, "flags": []string{}, "labels": []string{"INBOX"}, "raw": "Message-ID: <restart@example.test>\r\nSubject: restart\r\n\r\nbody\r\n"}},
	}
	stateBytes, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), stateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	certificate, roots := localCertificate(t, "localhost")
	certPath, keyPath := writePythonFixtureCertificate(t, fixtureRoot, "restart", certificate)
	environment := append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath, "PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	command, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	phase := pythonFixtureCommand(t, control, "--root", fixtureRoot, "phase", "imap", "header-fetch", "1", "pause")
	phase.Env = environment
	if output, err := phase.CombinedOutput(); err != nil {
		t.Fatalf("configure restart page barrier = %v (%s)", err, output)
	}
	account, err := identity.ParseAccountID("94000001-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x95}, 32))
	if err != nil {
		t.Fatal(err)
	}
	config := SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test", Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}
	opened, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 1}
	type result struct {
		page SyncPage
		err  error
	}
	pageDone := make(chan result, 1)
	pageCtx, cancel := context.WithTimeout(context.Background(), fixtureWait(5*time.Second))
	go func() {
		page, callErr := opened.Synchronize(pageCtx, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 10})
		pageDone <- result{page: page, err: callErr}
	}()
	reached := pythonFixtureCommand(t, control, "--root", fixtureRoot, "wait-phase", "imap", "header-fetch", "1", "--timeout-ms", fixtureWaitMS(3000))
	reached.Env = environment
	if output, err := reached.CombinedOutput(); err != nil {
		t.Fatalf("wait restart page barrier = %v (%s)", err, output)
	}
	if command.Process != nil {
		_ = command.Process.Kill()
	}
	if err := command.Wait(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("stop fixture mid-page = %v", err)
		}
	}
	resume := pythonFixtureCommand(t, control, "--root", fixtureRoot, "phase", "imap", "header-fetch", "1", "resume")
	resume.Env = environment
	if output, err := resume.CombinedOutput(); err != nil {
		t.Fatalf("release stopped page barrier = %v (%s)", err, output)
	}
	select {
	case failed := <-pageDone:
		if failed.err == nil || failed.page.Changes != nil || failed.page.NextCursor != "" {
			t.Fatalf("mid-page restart result = %#v, %v; want empty failed result", failed.page, failed.err)
		}
	case <-time.After(fixtureWait(5 * time.Second)):
		t.Fatal("mid-page synchronization did not terminate after fixture restart")
	}
	cancel()
	if err := opened.Close(); err != nil {
		t.Fatalf("close node after mid-page restart = %v", err)
	}
	restarted, restartedPort := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	restartedConfig := config
	restartedProfile := *config.Generic
	restartedProfile.IMAP.Port = restartedPort
	restartedConfig.Generic = &restartedProfile
	recovered, err := Open(context.Background(), restartedConfig, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	page, err := recovered.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 10})
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Ref.RawID != "1" || page.NextCursor == "" {
		t.Fatalf("post-restart baseline = %#v, %v; want one exact committed message", page, err)
	}
	if err := recovered.Close(); err != nil {
		t.Fatalf("close node after committed baseline = %v", err)
	}
	if restarted.Process != nil {
		_ = restarted.Process.Kill()
	}
	_ = restarted.Wait()
	restarted, restartedPort = startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	restartedConfig.Generic = &restartedProfile
	restartedConfig.Generic.IMAP.Port = restartedPort
	afterCommit, err := Open(context.Background(), restartedConfig, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer afterCommit.Close()
	incremental, err := afterCommit.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: page.NextCursor, PageSize: 10})
	// The committed page's message is held: a restart does not read it again.
	if err != nil || len(incremental.Changes) != 0 || incremental.NextCursor == "" || incremental.HasMore {
		t.Fatalf("post-commit restart incremental = %#v, %v; want nothing read again", incremental, err)
	}
}

func TestPythonAcceptanceFixtureConcurrentClientsAndStaleAuthority(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	fixtureRoot := t.TempDir()
	messages := make([]map[string]any, 0, 4)
	for uid := 1; uid <= 4; uid++ {
		messages = append(messages, map[string]any{"uid": uid, "flags": []string{}, "labels": []string{"INBOX"}, "raw": fmt.Sprintf("Message-ID: <concurrent-%d@example.test>\r\nSubject: concurrent %d\r\n\r\nbody\r\n", uid, uid)})
	}
	stateBytes, err := json.Marshal(map[string]any{"uidValidity": 1, "nextUID": 5, "messages": messages})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), stateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	certificate, roots := localCertificate(t, "localhost")
	certPath, keyPath := writePythonFixtureCertificate(t, fixtureRoot, "concurrent", certificate)
	environment := append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath, "PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath, "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	_, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account1, err := identity.ParseAccountID("94000002-0000-4000-8000-000000000002")
	if err != nil {
		t.Fatal(err)
	}
	account2, err := identity.ParseAccountID("94000003-0000-4000-8000-000000000003")
	if err != nil {
		t.Fatal(err)
	}
	logical1, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x96}, 32))
	if err != nil {
		t.Fatal(err)
	}
	logical2, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x97}, 32))
	if err != nil {
		t.Fatal(err)
	}
	newConfig := func(account identity.AccountID, logical identity.LogicalMailboxID) SessionConfig {
		return SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test", Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled, Overrides: MailboxOverrides{TrashID: "Trash"}}}
	}
	client1, err := Open(context.Background(), newConfig(account1, logical1), &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	client2, err := Open(context.Background(), newConfig(account2, logical2), &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	mailbox1 := MailboxRef{Logical: logical1, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 1}
	mailbox2 := MailboxRef{Logical: logical2, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 1}
	if page, err := client1.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox1, Mode: SyncBaseline, PageSize: 10}); err != nil || len(page.Changes) != 4 {
		t.Fatalf("client 1 baseline = %#v, %v; want four messages", page, err)
	}
	if page, err := client2.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox2, Mode: SyncBaseline, PageSize: 10}); err != nil || len(page.Changes) != 4 {
		t.Fatalf("client 2 baseline = %#v, %v; want four messages", page, err)
	}
	start := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		<-start
		_, callErr := client1.Apply(context.Background(), Operation{ID: "concurrent-label-1", Kind: OperationSetLabels, SetLabels: &SetLabelsOperation{Ref: ProviderMessageRef{Mailbox: mailbox1, RawID: "1"}, Add: []ProviderLabel{{ID: "FLAGGED"}}}})
		firstDone <- callErr
	}()
	secondDone := make(chan error, 1)
	go func() {
		<-start
		_, labelErr := client2.Apply(context.Background(), Operation{ID: "concurrent-label-2", Kind: OperationSetLabels, SetLabels: &SetLabelsOperation{Ref: ProviderMessageRef{Mailbox: mailbox2, RawID: "2"}, Add: []ProviderLabel{{ID: "FLAGGED"}}}})
		if labelErr == nil {
			_, labelErr = client2.Apply(context.Background(), Operation{ID: "concurrent-archive", Kind: OperationMove, Move: &MoveOperation{Ref: ProviderMessageRef{Mailbox: mailbox2, RawID: "3"}, Destination: MailboxRef{Logical: logical2, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 1}}})
		}
		if labelErr == nil {
			_, labelErr = client2.Apply(context.Background(), Operation{ID: "concurrent-delete", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ProviderMessageRef{Mailbox: mailbox2, RawID: "4"}}})
		}
		secondDone <- labelErr
	}()
	close(start)
	select {
	case callErr := <-secondDone:
		if callErr != nil {
			t.Fatalf("client 2 concurrent label/archive/delete = %v", callErr)
		}
	case <-time.After(fixtureWait(5 * time.Second)):
		t.Fatalf("client 2 mutations exceeded bounded transaction wait; fixture phases=%#v", readAuthoritativeMailStatus(t, root, fixtureRoot).PhaseCounters)
	}
	if err := <-firstDone; err != nil {
		t.Fatalf("client 1 concurrent label = %v", err)
	}
	if err := client1.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client2.Close(); err != nil {
		t.Fatal(err)
	}
	verification, err := Open(context.Background(), newConfig(account1, logical1), &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer verification.Close()
	for _, testCase := range []struct {
		name  string
		id    string
		wants []string
	}{
		{name: "inbox", id: "INBOX", wants: []string{"1", "2"}},
		{name: "archive", id: "Archive", wants: []string{"3"}},
		{name: "trash", id: "Trash", wants: []string{"4"}},
	} {
		ref := MailboxRef{Logical: logical1, Provider: mail.ProviderMailbox{ID: testCase.id, Epoch: 1}, ExpectedUIDValidity: 1}
		page, callErr := verification.Synchronize(context.Background(), SyncRequest{Mailbox: ref, Mode: SyncBaseline, PageSize: 10})
		if callErr != nil || len(page.Changes) != len(testCase.wants) {
			t.Fatalf("%s projection = %#v, %v; want exact UIDs %v", testCase.name, page, callErr, testCase.wants)
		}
		for index, change := range page.Changes {
			if change.Kind != ChangeUpsert || change.Ref.RawID != testCase.wants[index] || change.Message == nil || change.Message.Subject == "" {
				t.Fatalf("%s projection = %#v; want exact message UID %s", testCase.name, page, testCase.wants[index])
			}
		}
	}
	stale, err := Open(context.Background(), newConfig(account2, logical2), &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Close()
	mutate := pythonFixtureCommand(t, "-c", "import os; from pathlib import Path; from plainpost_acceptance_mail_state import configure_root, transaction; configure_root(Path(os.environ['PLAINPOST_ACCEPTANCE_MAIL_ROOT'])); transaction(lambda state: state.update(uidValidity=2))")
	mutate.Env = environment
	if output, err := mutate.CombinedOutput(); err != nil {
		t.Fatalf("replace authoritative UIDVALIDITY = %v (%s)", err, output)
	}
	_, staleErr := stale.Apply(context.Background(), Operation{ID: "stale-label", Kind: OperationSetLabels, SetLabels: &SetLabelsOperation{Ref: ProviderMessageRef{Mailbox: mailbox2, RawID: "2"}, Add: []ProviderLabel{{ID: "FLAGGED"}}}})
	var providerErr *ProviderError
	if staleErr == nil || !errors.As(staleErr, &providerErr) || providerErr.Tag != TagConflict || providerErr.Retry != RetrySafe {
		t.Fatalf("stale authority mutation = %v; want retry-safe conflict before command", staleErr)
	}
}

func TestPythonAcceptanceFixtureNodeRestartAroundMutationAcknowledgement(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	control := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_control.py")
	fixtureRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(fixtureRoot, "mailbox.json"), []byte(`{"uidValidity":1,"nextUID":2,"messages":[{"uid":1,"flags":[],"labels":["INBOX"],"raw":"Message-ID: <node-restart@example.test>\r\nSubject: node restart\r\n\r\nbody\r\n"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	certificate, roots := localCertificate(t, "localhost")
	certPath, keyPath := writePythonFixtureCertificate(t, fixtureRoot, "node-restart", certificate)
	environment := append(os.Environ(), "PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot, "PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath, "PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath, "PLAINPOST_ACCEPTANCE_IMAP_MUTATION_PHASE=1", "PYTHONPATH="+filepath.Join(root, "Scripts", "lib"))
	_, port := startPythonFixture(t, fixtureScript, fixtureRoot, "imap", environment)
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, err := identity.ParseAccountID("94000004-0000-4000-8000-000000000004")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x98}, 32))
	if err != nil {
		t.Fatal(err)
	}
	config := SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test", Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 1}
	opened, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	configure := pythonFixtureCommand(t, control, "--root", fixtureRoot, "phase", "imap", "mutation", "1", "pause")
	configure.Env = environment
	if output, err := configure.CombinedOutput(); err != nil {
		t.Fatalf("configure node acknowledgement barrier = %v (%s)", err, output)
	}
	ctx, cancel := context.WithCancel(context.Background())
	applyDone := make(chan error, 1)
	go func() {
		_, callErr := opened.Apply(ctx, Operation{ID: "node-before-ack", Kind: OperationSetLabels, SetLabels: &SetLabelsOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []ProviderLabel{{ID: "FLAGGED"}}}})
		applyDone <- callErr
	}()
	reached := pythonFixtureCommand(t, control, "--root", fixtureRoot, "wait-phase", "imap", "mutation", "1", "--timeout-ms", fixtureWaitMS(3000))
	reached.Env = environment
	if output, err := reached.CombinedOutput(); err != nil {
		t.Fatalf("wait node acknowledgement barrier = %v (%s)", err, output)
	}
	cancel()
	resume := pythonFixtureCommand(t, control, "--root", fixtureRoot, "phase", "imap", "mutation", "1", "resume")
	resume.Env = environment
	if output, err := resume.CombinedOutput(); err != nil {
		t.Fatalf("resume node acknowledgement barrier = %v (%s)", err, output)
	}
	select {
	case callErr := <-applyDone:
		if callErr == nil {
			t.Fatal("mutation canceled before acknowledgement unexpectedly returned success")
		}
	case <-time.After(fixtureWait(5 * time.Second)):
		t.Fatal("canceled mutation did not terminate after barrier resume")
	}
	if err := opened.Close(); err != nil {
		t.Fatalf("node restart before acknowledgement = %v", err)
	}
	restarted, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Apply(context.Background(), Operation{ID: "node-after-restart", Kind: OperationSetLabels, SetLabels: &SetLabelsOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []ProviderLabel{{ID: "FLAGGED"}}}}); err != nil {
		t.Fatalf("mutation retry after node restart = %v", err)
	}
	if err := restarted.Close(); err != nil {
		t.Fatalf("node restart after acknowledgement = %v", err)
	}
	after, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	page, err := after.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 10})
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Ref.RawID != "1" || page.Changes[0].Message == nil || len(page.Changes[0].Message.Flags) != 1 || page.Changes[0].Message.Flags[0] != FlagFlagged {
		t.Fatalf("post-node-restart projection = %#v, %v; want one flagged message", page, err)
	}
}

func TestPythonAcceptanceFixtureDrivesGenericSendAndSentAppend(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	root := repoRootForProviderTest(t)
	fixtureScript := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_fixture.py")
	fixtureRoot := t.TempDir()
	certificate, roots := localCertificate(t, "localhost")
	certPath := filepath.Join(fixtureRoot, "fixture.crt")
	keyPath := filepath.Join(fixtureRoot, "fixture.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	environment := append(os.Environ(),
		"PLAINPOST_ACCEPTANCE_MAIL_ROOT="+fixtureRoot,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_CERT="+certPath,
		"PLAINPOST_ACCEPTANCE_MAIL_TLS_KEY="+keyPath,
		"PYTHONPATH="+filepath.Join(root, "Scripts", "lib"),
	)
	start := func(kind string) uint16 {
		_, port := startPythonFixture(t, fixtureScript, fixtureRoot, kind, environment)
		return port
	}
	imapPort := start("imap")
	smtpPort := start("smtp")
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, err := identity.ParseAccountID("89898989-8989-4898-8898-898989898989")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Open(context.Background(), SessionConfig{
		Account: account, Logical: logical, Provider: ProviderGeneric,
		IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test",
		Generic: &GenericProfile{
			Authentication: AuthenticationPassword,
			IMAP:           Endpoint{Host: "localhost", Port: imapPort, Security: TransportImplicitTLS},
			SMTP:           Endpoint{Host: "localhost", Port: smtpPort, Security: TransportSTARTTLS},
			SentPolicy:     SentAppendRequired,
			Overrides:      MailboxOverrides{SentID: "Sent"},
		},
	}, &recordingSecretStore{value: []byte("acceptance-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	outcome, err := opened.Apply(context.Background(), Operation{ID: "send", Kind: OperationSubmit, Submit: &SubmitOperation{
		EnvelopeFrom: "sender@example.test", Recipients: []string{"recipient@example.test"},
		MessageID: "<python-send@example.test>",
		Message:   []byte("Message-ID: <python-send@example.test>\r\nSubject: send\r\n\r\nbody\r\n"),
	}})
	if err != nil || outcome != (OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyAppended}) {
		t.Fatalf("Python fixture generic send = %#v, %v", outcome, err)
	}
	if len(readAuthoritativeMailStatus(t, root, fixtureRoot).Deliveries) != 1 {
		t.Fatal("Python fixture did not persist exactly one authoritative SMTP delivery")
	}
}

func repoRootForProviderTest(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(cwd, "../../../.."))
}

type authoritativeMailStatus struct {
	UIDValidity uint32 `json:"uidValidity"`
	NextUID     int    `json:"nextUID"`
	Messages    []struct {
		UID         int    `json:"uid"`
		LabelDigest string `json:"label_digest"`
		RawDigest   string `json:"raw_digest"`
	} `json:"messages"`
	Deliveries []struct {
		MessageDigest string `json:"message_digest"`
	} `json:"deliveries"`
	Faults []struct {
		Name     string `json:"name"`
		Seen     int    `json:"seen"`
		Consumed int    `json:"consumed"`
	} `json:"faults"`
	PhaseCounters []struct {
		Protocol string `json:"protocol"`
		Phase    string `json:"phase"`
		Count    int    `json:"count"`
	} `json:"phase_counters"`
}

func smtpPhaseCount(status authoritativeMailStatus, phase string) int {
	for _, counter := range status.PhaseCounters {
		if counter.Protocol == "smtp" && counter.Phase == phase {
			return counter.Count
		}
	}
	return 0
}

func imapPhaseCount(status authoritativeMailStatus, phase string) int {
	for _, counter := range status.PhaseCounters {
		if counter.Protocol == "imap" && counter.Phase == phase {
			return counter.Count
		}
	}
	return 0
}

func localCertificateAuthorityLeaves(t *testing.T, validName, wrongName string) (tls.Certificate, tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Plainpost acceptance CA"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(serial int64, name string) tls.Certificate {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		template := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
			NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
			KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der, caDER}, PrivateKey: key}
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return leaf(2, validName), leaf(3, wrongName), roots
}

func writePythonFixtureCertificate(t *testing.T, directory, name string, certificate tls.Certificate) (string, string) {
	t.Helper()
	certPath := filepath.Join(directory, name+".crt")
	keyPath := filepath.Join(directory, name+".key")
	var certificatePEM []byte
	for _, der := range certificate.Certificate {
		certificatePEM = append(certificatePEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	if err := os.WriteFile(certPath, certificatePEM, 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func readAuthoritativeMailStatus(t *testing.T, root, fixtureRoot string) authoritativeMailStatus {
	t.Helper()
	control := filepath.Join(root, "Scripts", "lib", "plainpost_acceptance_mail_control.py")
	command := pythonFixtureCommand(t, control, "--root", fixtureRoot, "status")
	output, err := command.Output()
	if err != nil {
		t.Fatalf("authoritative mail status = %v", err)
	}
	var status authoritativeMailStatus
	if err := json.Unmarshal(output, &status); err != nil {
		t.Fatalf("authoritative mail status JSON = %v", err)
	}
	return status
}

// pythonFixtureProcessLimit bounds any process these tests start, the fixture
// servers included. A package run takes under two minutes; this turns a stuck
// process into that test's failure rather than the whole package's timeout.
const pythonFixtureProcessLimit = 3 * time.Minute

// pythonFixtureCommand is python3 with arguments, killed at
// pythonFixtureProcessLimit or when the test ends. WaitDelay makes Wait return
// even when a process that outlived the kill still holds its output pipes,
// which plain exec.Cmd would wait for without end.
func pythonFixtureCommand(t *testing.T, arguments ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), pythonFixtureProcessLimit)
	t.Cleanup(cancel)
	command := exec.CommandContext(ctx, "python3", arguments...)
	command.WaitDelay = 5 * time.Second
	return command
}

// pythonFixtureWaitScale stretches every barrier these tests wait at (a
// fixture phase reached, a call returning after the fixture acted, a file
// appearing). Each bounds only how long to wait for an event the test then
// asserts on, so a longer wait never lets a wrong result pass; under a loaded
// -race run the original 3-5 s barriers expired before the event.
const pythonFixtureWaitScale = 4

// fixtureWait is d stretched by pythonFixtureWaitScale.
func fixtureWait(d time.Duration) time.Duration { return d * pythonFixtureWaitScale }

// fixtureWaitMS is a wait-phase --timeout-ms argument stretched like fixtureWait.
func fixtureWaitMS(ms int) string { return strconv.Itoa(ms * pythonFixtureWaitScale) }

// pythonFixtureReadyWithin bounds a fixture's start: Python's start-up and
// its TLS context take well under a second on an idle machine but several
// under a loaded -race run, which the old 5 s bound missed. A fixture that
// exits is reported as soon as it is seen gone, so the long bound only costs
// time on a hang.
const pythonFixtureReadyWithin = time.Minute

func startPythonFixture(t *testing.T, script, fixtureRoot, kind string, environment []string) (*exec.Cmd, uint16) {
	t.Helper()
	ready := filepath.Join(fixtureRoot, ".ready-"+kind+"-"+strconv.Itoa(os.Getpid()))
	_ = os.Remove(ready)
	command := pythonFixtureCommand(t, script, kind, "0")
	command.Env = append(environment, "PLAINPOST_ACCEPTANCE_MAIL_READY_FILE="+ready)
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = &output
	if err := command.Start(); err != nil {
		t.Fatalf("start Python fixture %s: %v", kind, err)
	}
	t.Cleanup(func() {
		if command.Process != nil {
			_ = command.Process.Kill()
		}
		_ = command.Wait()
		_ = os.Remove(ready)
	})
	deadline := time.Now().Add(pythonFixtureReadyWithin)
	for time.Now().Before(deadline) {
		// The fixture publishes the file with a rename, so a read sees all of it or nothing.
		if contents, err := os.ReadFile(ready); err == nil {
			port, parseErr := strconv.ParseUint(string(contents), 10, 16)
			if parseErr == nil && port > 0 {
				return command, uint16(port)
			}
			t.Fatalf("Python fixture %s wrote invalid readiness port %q", kind, contents)
		}
		if pythonFixtureExited(command.Process) {
			_ = command.Wait()
			t.Fatalf("Python fixture %s exited before readiness: %s", kind, output.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = command.Process.Kill()
	_ = command.Wait()
	t.Fatalf("Python fixture %s did not publish readiness within %v: %s", kind, pythonFixtureReadyWithin, output.String())
	return nil, 0
}

// pythonFixtureExited reports a fixture process that is gone. The caller owns
// Wait, so an exited process stays a zombie that Signal(0) still reaches; on
// Linux its /proc state ("Z") tells it apart.
func pythonFixtureExited(process *os.Process) bool {
	if process.Signal(syscall.Signal(0)) != nil {
		return true
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(process.Pid) + "/stat")
	if err != nil {
		return false
	}
	end := bytes.LastIndexByte(stat, ')')
	return end >= 0 && end+2 < len(stat) && stat[end+2] == 'Z'
}

func waitForFile(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
