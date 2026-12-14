package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestProviderSessionDeepInterfaceAndFakeConformance catches accidental leakage
// of a transport implementation through the Plainpost-owned session seam.
func TestProviderSessionDeepInterfaceAndFakeConformance(t *testing.T) {
	var _ ProviderSession = (*fakeProviderSession)(nil)
}

// TestProviderTypesRejectUnknownTagsInconsistentUnionsAndBoundsBeforeIO catches
// a caller reaching credentials or a transport with malformed semantic input.
func TestProviderTypesRejectUnknownTagsInconsistentUnionsAndBoundsBeforeIO(t *testing.T) {
	account, err := identity.ParseAccountID("11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	store := &recordingSecretStore{}
	config := SessionConfig{
		Account:  account,
		Logical:  logical,
		Provider: ProviderKind("unknown"),
	}
	if _, err := Open(context.Background(), config, store); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Open() error = %v, want ErrInvalid", err)
	}
	if store.gets != 0 || store.puts != 0 {
		t.Fatalf("malformed config touched SecretStore: gets=%d puts=%d", store.gets, store.puts)
	}

	err = (Operation{ID: "op", Kind: OperationSetFlags}).Validate()
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("incomplete operation error = %v, want ErrInvalid", err)
	}
}

func TestOperationBindsVerifiedMailboxAuthorityAcrossEveryReference(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	other, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 3}, ExpectedUIDValidity: 17}
	operation := Operation{ID: "move", Kind: OperationMove, Move: &MoveOperation{
		Ref:         ProviderMessageRef{Mailbox: mailbox, RawID: "11"},
		Destination: MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 3}, ExpectedUIDValidity: 18},
	}}
	// The logical writer epoch is a separately verified mailbox fence. It must
	// never be compared to the provider folder epoch (3 here): a provider
	// UIDVALIDITY/reset may be 3 while the writer authority is 17.
	if !operation.BindsVerifiedMailboxAuthority(logical) {
		t.Fatal("move did not bind its source and destination logical mailbox")
	}
	if operation.BindsVerifiedMailboxAuthority(other) {
		t.Fatal("operation accepted a different logical mailbox")
	}
	if !(Operation{ID: "submit", Kind: OperationSubmit, Submit: &SubmitOperation{EnvelopeFrom: "from@example.test", Recipients: []string{"to@example.test"}, MessageID: "<submit@example.test>", Message: []byte("Message-ID: <submit@example.test>\r\n\r\nbody")}}).BindsVerifiedMailboxAuthority(logical) {
		t.Fatal("submit should defer its authority binding to verified metadata")
	}
}

// Mutation admission needs a remote UIDVALIDITY fence for every IMAP mailbox
// command. MailboxRef.Validate intentionally remains usable by non-mutation
// read paths, so this narrower binding guard owns the fail-closed requirement.
func TestOperationBindsVerifiedMailboxAuthorityRequiresUIDValidityForEveryIMAPReference(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 3}, ExpectedUIDValidity: 17}
	destination := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 4}, ExpectedUIDValidity: 18}
	missingMailbox := MailboxRef{Logical: logical, Provider: mailbox.Provider}
	missingDestination := MailboxRef{Logical: logical, Provider: destination.Provider}
	ref := ProviderMessageRef{Mailbox: missingMailbox, RawID: "11"}
	message := []byte("Message-ID: <append@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody")
	cases := []struct {
		name string
		op   Operation
	}{
		{name: "set flags source", op: Operation{ID: "flags", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{Ref: ref, Add: []MessageFlag{FlagSeen}}}},
		{name: "set labels source", op: Operation{ID: "labels", Kind: OperationSetLabels, SetLabels: &SetLabelsOperation{Ref: ref, Add: []ProviderLabel{{ID: "Work"}}}}},
		{name: "move source", op: Operation{ID: "move-source", Kind: OperationMove, Move: &MoveOperation{Ref: ref, Destination: destination}}},
		{name: "move destination", op: Operation{ID: "move-destination", Kind: OperationMove, Move: &MoveOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "12"}, Destination: missingDestination}}},
		{name: "delete source", op: Operation{ID: "delete", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ref}}},
		{name: "append destination", op: Operation{ID: "append", Kind: OperationAppend, Append: &AppendOperation{Destination: missingDestination, Message: message, MessageID: "<append@example.test>", Purpose: AppendDraft}}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if err := test.op.Validate(); err != nil {
				t.Fatalf("operation shape = %v", err)
			}
			if test.op.BindsVerifiedMailboxAuthority(logical) {
				t.Fatal("mailbox operation without ExpectedUIDValidity bound mutation authority")
			}
		})
	}
	if !(Operation{ID: "submit", Kind: OperationSubmit, Submit: &SubmitOperation{EnvelopeFrom: "from@example.test", Recipients: []string{"to@example.test"}, MessageID: "<submit@example.test>", Message: []byte("Message-ID: <submit@example.test>\r\n\r\nbody")}}).BindsVerifiedMailboxAuthority(logical) {
		t.Fatal("mailbox-free SMTP submit should remain valid")
	}
}

// TestCapabilitiesExposeOnlyNormalizedNegotiatedBehavior prevents profile
// selection from advertising a Gmail extension before authenticated CAPABILITY.
func TestCapabilitiesExposeOnlyNormalizedNegotiatedBehavior(t *testing.T) {
	caps := profileCapabilities(SessionConfig{Provider: ProviderGmail})
	if caps.ConditionalStore || caps.LabelMode != LabelFolderMembership || caps.DeleteMode != DeleteUnsupported {
		t.Fatalf("pre-negotiation Gmail capabilities = %#v", caps)
	}
}

func TestGenericProfileSyncMailboxScopeDefaultsToAllAndHonorsExplicitScope(t *testing.T) {
	defaultProfile := GenericProfile{}
	if !defaultProfile.SyncsMailbox("Drafts") {
		t.Fatal("empty sync scope disabled a provider mailbox")
	}
	scoped := GenericProfile{SyncMailboxIDs: []string{"INBOX"}}
	if !scoped.SyncsMailbox("INBOX") || scoped.SyncsMailbox("Drafts") {
		t.Fatalf("explicit sync scope = %#v; want only INBOX", scoped.SyncMailboxIDs)
	}
}

func TestGenericProfileComposingIdentityIsExplicitCanonicalEmail(t *testing.T) {
	for _, test := range []struct {
		name, identity, want string
		valid                bool
	}{
		{name: "legacy absent", identity: "", valid: true},
		{name: "explicit email", identity: "sender@example.test", want: "sender@example.test", valid: true},
		{name: "authentication login", identity: "login-id", valid: false},
		{name: "noncanonical case", identity: "Sender@example.test", valid: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			profile := GenericProfile{ProviderIdentity: test.identity}
			got, available := profile.ComposingIdentity()
			if got != test.want || available != (test.valid && test.want != "") {
				t.Fatalf("ComposingIdentity() = %q, %v; want %q, %v", got, available, test.want, test.valid && test.want != "")
			}
			if validProviderIdentityOrAbsent(test.identity) != test.valid {
				t.Fatalf("validProviderIdentityOrAbsent(%q) mismatch", test.identity)
			}
		})
	}
}

func TestGenericProfileLegacyJSONDecodesWithoutComposingIdentity(t *testing.T) {
	var profile GenericProfile
	if err := json.Unmarshal([]byte(`{"IMAP":{"Host":"imap.example.test","Port":993,"Security":"implicit-tls"},"SMTP":{"Host":"smtp.example.test","Port":587,"Security":"starttls"},"Authentication":"password","SentPolicy":"disabled","Overrides":{}}`), &profile); err != nil {
		t.Fatal(err)
	}
	if profile.ProviderIdentity != "" {
		t.Fatalf("legacy profile identity = %q; want absent", profile.ProviderIdentity)
	}
	if identity, available := profile.ComposingIdentity(); identity != "" || available {
		t.Fatalf("legacy composing identity = %q, %v; want unavailable", identity, available)
	}
}

func TestGenericProfileRejectsDuplicateSyncMailboxIDs(t *testing.T) {
	if validSyncMailboxIDs([]string{"INBOX", "INBOX"}) {
		t.Fatal("duplicate sync mailbox IDs were accepted")
	}
}

func TestProviderProfilesMatchGmailICloudAndGenericSemantics(t *testing.T) {
	gmail, ok := fixedProfile(ProviderGmail)
	if !ok || gmail.IMAP.Host != "imap.gmail.com" || gmail.SMTP.Host != "smtp.gmail.com" || gmail.Authentication != AuthenticationOAuthBearer || gmail.SentPolicy != SentProviderManaged {
		t.Fatalf("Gmail profile = %#v, %t", gmail, ok)
	}
	icloud, ok := fixedProfile(ProviderICloud)
	if !ok || icloud.IMAP.Host != "imap.mail.me.com" || icloud.SMTP.Host != "smtp.mail.me.com" || icloud.Authentication != AuthenticationAppPassword || icloud.SentPolicy != SentAppendRequired {
		t.Fatalf("iCloud profile = %#v, %t", icloud, ok)
	}
	generic := profileFor(SessionConfig{Provider: ProviderGeneric, Generic: &GenericProfile{IMAP: Endpoint{Host: "imap.example.invalid", Port: 993, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "smtp.example.invalid", Port: 587, Security: TransportSTARTTLS}, Authentication: AuthenticationPassword, SentPolicy: SentDisabled}})
	if generic.IMAP.Host != "imap.example.invalid" || generic.Authentication != AuthenticationPassword || generic.SentPolicy != SentDisabled {
		t.Fatalf("generic profile = %#v", generic)
	}
}

// TestProviderErrorsAndCapturedLogsContainNoRuntimeMarkers catches returning a
// raw provider response or runtime credential marker through the error seam.
func TestProviderErrorsAndCapturedLogsContainNoRuntimeMarkers(t *testing.T) {
	marker := "runtime-secret-marker-7c246a"
	err := NewError(TagAuthentication, RetryNever, 0, errors.New(marker))
	if got := err.Error(); got != "provider authentication" {
		t.Fatalf("Error() = %q", got)
	}
	if errors.Is(err, errors.New(marker)) {
		t.Fatal("raw cause must not be discoverable")
	}
	if !errors.Is(err, ErrAuthentication) {
		t.Fatalf("errors.Is = false, want ErrAuthentication")
	}
}

// TestSMTPErrorPreservesCancellationIdentity prevents a canceled pre-DATA
// submit from becoming an anonymous retryable provider error. Callers must be
// able to distinguish context cancellation from a transport outage.
func TestSMTPErrorPreservesCancellationIdentity(t *testing.T) {
	err := smtpError(context.Canceled)
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("smtpError(context.Canceled) = %v; want unavailable that unwraps cancellation", err)
	}
}

// TestWireErrorsNeverEscapeProviderBoundary catches protocol sentinels leaking
// from an already-open socket through the public semantic session.
func TestWireErrorsNeverEscapeProviderBoundary(t *testing.T) {
	for _, wireErr := range []error{imapwire.ErrUnavailable, imapwire.ErrTLS, imapwire.ErrProtocol, imapwire.ErrUnsupported, smtpwire.ErrUnavailable, smtpwire.ErrTLS, smtpwire.ErrProtocol, smtpwire.ErrAuthentication} {
		var err error
		if strings.HasPrefix(wireErr.Error(), "imap") {
			err = imapError(wireErr)
		} else {
			err = smtpError(wireErr)
		}
		var providerErr *ProviderError
		if !errors.As(err, &providerErr) || strings.Contains(err.Error(), "imap ") || strings.Contains(err.Error(), "smtp ") {
			t.Fatalf("wire error %v escaped as %T %v", wireErr, err, err)
		}
	}
}

// A certificate the wire refused keeps one cause through the provider boundary, the bare sentinel, so sync health
// can show it at once (#51); a broken handshake keeps none.
func TestARefusedCertificateKeepsItsCauseAndNothingElse(t *testing.T) {
	for _, wireErr := range []error{imapwire.ErrCertificate, smtpwire.ErrCertificate} {
		var err error
		if strings.HasPrefix(wireErr.Error(), "imap") {
			err = imapError(wireErr)
		} else {
			err = smtpError(wireErr)
		}
		var providerErr *ProviderError
		if !errors.As(err, &providerErr) || providerErr.Tag != TagTLS || !errors.Is(err, ErrCertificateRefused) ||
			!errors.Is(err, ErrTLS) || errors.Unwrap(err) != ErrCertificateRefused {
			t.Fatalf("%v became %#v", wireErr, err)
		}
	}
	for _, err := range []error{imapError(imapwire.ErrTLS), smtpError(smtpwire.ErrTLS)} {
		if errors.Is(err, ErrCertificateRefused) || errors.Unwrap(err) != nil {
			t.Fatalf("a broken handshake kept a cause: %#v", err)
		}
	}
	if errors.Unwrap(NewError(TagTLS, RetryNever, 0, errors.New("x509: certificate signed by unknown authority"))) != nil {
		t.Fatal("NewError kept a cause that could name the server")
	}
}

// TestGmailClientIDIsRequiredBeforeSecretStoreIO catches a deployment missing
// its non-secret public Gmail client identifier from attempting credential I/O.
func TestGmailClientIDIsRequiredBeforeSecretStoreIO(t *testing.T) {
	t.Setenv("PLAINPOST_GOOGLE_OAUTH_CLIENT_ID", "")
	account, err := identity.ParseAccountID("22222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	store := &recordingSecretStore{}
	_, err = Open(context.Background(), SessionConfig{
		Account:      account,
		Logical:      logical,
		Provider:     ProviderGmail,
		IMAPUsername: "synthetic-user",
		SMTPUsername: "synthetic-user",
	}, store)
	if !errors.Is(err, ErrAuthentication) {
		t.Fatalf("Open() error = %v, want ErrAuthentication", err)
	}
	if store.gets != 0 || store.puts != 0 {
		t.Fatalf("missing public client ID touched SecretStore: gets=%d puts=%d", store.gets, store.puts)
	}
	if got := os.Getenv("PLAINPOST_GOOGLE_OAUTH_CLIENT_ID"); got != "" {
		t.Fatal("test setup must not expose a deployed client ID")
	}
}

// TestGmailOAuthCredentialRejectsUnknownFieldsAndScopeBeforeSessionUse catches
// scope widening or a substituted credential document before provider I/O.
func TestGmailOAuthCredentialRejectsUnknownFieldsAndScopeBeforeSessionUse(t *testing.T) {
	t.Setenv("PLAINPOST_GOOGLE_OAUTH_CLIENT_ID", "synthetic-client-id.apps.example.invalid")
	account, err := identity.ParseAccountID("33333333-3333-4333-8333-333333333333")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	credential := []byte(`{"schemaVersion":1,"provider":"gmail","tokenType":"Bearer","accessToken":"synthetic-access-marker","refreshToken":"synthetic-refresh-marker","expiresAt":"2030-01-02T03:04:05Z","scopes":["https://mail.google.com/"],"unexpected":true}`)
	store := &recordingSecretStore{value: credential}
	_, err = openProviderTestSession(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGmail, IMAPUsername: "synthetic-user", SMTPUsername: "synthetic-user"}, store)
	if !errors.Is(err, ErrAuthentication) {
		t.Fatalf("Open() error = %v, want ErrAuthentication", err)
	}
	if store.gets != 1 || store.puts != 0 {
		t.Fatalf("credential read/write = %d/%d, want 1/0", store.gets, store.puts)
	}
	if _, err := parseGmailCredential([]byte(`{"schemaVersion":1,"provider":"gmail","tokenType":"Bearer","accessToken":"synthetic-access-marker","refreshToken":"synthetic-refresh-marker","expiresAt":"2030-01-02T03:04:05Z","scopes":["https://mail.google.com/", "scope-widened"]}`), time.Now()); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("scope-widening error = %v, want ErrAuthentication", err)
	}
}

// TestOpenInstallsConcreteRuntime catches regressing Open back to the old
// dispatcher-only session: an accepted credential must result in an owned
// protocol runtime before the session is handed to a mailbox worker.
func TestOpenInstallsConcreteRuntime(t *testing.T) {
	account, err := identity.ParseAccountID("44444444-4444-4444-8444-444444444444")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	store := &recordingSecretStore{value: []byte("synthetic-app-password")}
	opened, err := Open(context.Background(), SessionConfig{
		Account: account, Logical: logical, Provider: ProviderGeneric,
		IMAPUsername: "user", SMTPUsername: "user",
		Generic: &GenericProfile{
			Authentication: AuthenticationAppPassword,
			IMAP:           Endpoint{Host: "mail.example.invalid", Port: 993, Security: TransportImplicitTLS},
			SMTP:           Endpoint{Host: "smtp.example.invalid", Port: 587, Security: TransportSTARTTLS},
			SentPolicy:     SentDisabled,
		},
	}, store)
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer opened.Close()
	concrete, ok := opened.(*session)
	if !ok || concrete.runtime == nil {
		t.Fatalf("Open() runtime = %#v, want concrete runtime", concrete)
	}
}

// TestFetchPartStreamsExactBytesDigestAndClosesAtLimit catches a caller being
// given an unbounded or falsely complete attachment stream.
func TestFetchPartStreamsExactBytesDigestAndClosesAtLimit(t *testing.T) {
	descriptor := PartDescriptor{Path: "1.2", Filename: "synthetic.txt", MIMEType: "text/plain", Disposition: DispositionAttachment}
	part := newFetchedPart(bytes.NewReader([]byte("abc")), descriptor, 3, 3)
	got, err := io.ReadAll(part)
	if err != nil || string(got) != "abc" {
		t.Fatalf("ReadAll() = %q, %v", got, err)
	}
	digest, complete := part.SHA256()
	if !complete || digest != sha256.Sum256([]byte("abc")) {
		t.Fatalf("SHA256() = %x, %t", digest, complete)
	}
	if err := part.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := part.Read(make([]byte, 1)); !errors.Is(err, ErrClosed) {
		t.Fatalf("Read() after Close error = %v, want ErrClosed", err)
	}

	mismatch := newFetchedPart(bytes.NewReader([]byte("abcd")), descriptor, 4, 3)
	if _, err := io.ReadAll(mismatch); !errors.Is(err, ErrProtocol) {
		t.Fatalf("size mismatch error = %v, want ErrProtocol", err)
	}
	if _, complete := mismatch.SHA256(); complete {
		t.Fatal("mismatched stream reported a complete digest")
	}
}

// TestDecodedFetchedPartCloseClosesWrappedLiteral catches transfer decoding
// turning a closable IMAP literal into an io.Reader-only wrapper.  Early close
// must tear down the live literal/socket instead of waiting for its deadline.
func TestDecodedFetchedPartCloseClosesWrappedLiteral(t *testing.T) {
	closed := make(chan struct{})
	reader := &testClosingReader{Reader: bytes.NewReader([]byte("SGVsbG8=")), closed: closed}
	part := newDecodedFetchedPart(reader, PartDescriptor{Path: "1", MIMEType: "application/octet-stream", Disposition: DispositionAttachment}, 1024, nil, "base64")
	if err := part.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close() did not close the wrapped transfer literal")
	}
}

type testClosingReader struct {
	io.Reader
	closed chan struct{}
}

func (r *testClosingReader) Close() error {
	select {
	case <-r.closed:
	default:
		close(r.closed)
	}
	return nil
}

// TestProviderCursorBindsProviderMailboxEpochUIDValidityAndVersion catches a
// cursor replay against a different provider mailbox or generation.
func TestProviderCursorBindsProviderMailboxEpochUIDValidityAndVersion(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 9}}
	cursor, err := NewCursor(ProviderGeneric, mailbox, 17, 23)
	if err != nil {
		t.Fatal(err)
	}
	validity, lastUID, err := ParseCursor(cursor, ProviderGeneric, mailbox)
	if err != nil || validity != 17 || lastUID != 23 {
		t.Fatalf("ParseCursor() = %d, %d, %v", validity, lastUID, err)
	}
	other := mailbox
	other.Provider.ID = "Archive"
	if _, _, err := ParseCursor(cursor, ProviderGeneric, other); !errors.Is(err, ErrInvalid) {
		t.Fatalf("substituted mailbox error = %v, want ErrInvalid", err)
	}
}

// TestProviderCursorPersistsDeterministicScanCheckpoint ensures the page
// selection state survives a process restart. A caller commits this opaque
// cursor atomically with the returned page; the runtime must never keep the
// authoritative scan position only in memory.
func TestProviderCursorPersistsDeterministicScanCheckpoint(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x9a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 7}}
	cursor, err := newCursorWithCheckpoint(ProviderGeneric, mailbox, 17, cursorCheckpoint{LastUID: 23, ScanUID: 19})
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, validity, err := parseCursorCheckpoint(cursor, ProviderGeneric, mailbox)
	if err != nil || validity != 17 || checkpoint != (cursorCheckpoint{LastUID: 23, ScanUID: 19}) {
		t.Fatalf("parseCursorCheckpoint() = %#v, %d, %v", checkpoint, validity, err)
	}
}

// TestMIMEFilenameSanitizationNeverCreatesPathSyntax catches decoded RFC 2231
// filenames escaping their attachment namespace through path syntax or NULs.
func TestMIMEFilenameSanitizationNeverCreatesPathSyntax(t *testing.T) {
	if got := sanitizeFilename("  ../synthetic\\name\x00.txt  "); got != ".._synthetic_name_.txt" {
		t.Fatalf("sanitizeFilename() = %q", got)
	}
	if got := sanitizeFilename("."); got != "Attachment" {
		t.Fatalf("dot filename = %q", got)
	}
}

// TestNormalizeMIMEMessagePrefersPlainTextAndPreservesAttachmentIdentity
// catches a normalizer publishing HTML as the canonical display body or
// collapsing two same-named attachments into one unsafe identity.
func TestNormalizeMIMEMessagePrefersPlainTextAndPreservesAttachmentIdentity(t *testing.T) {
	raw := []byte("From: =?utf-8?q?J=C3=B6rg?= <joerg@example.invalid>\r\n" +
		"To: Reader <reader@example.invalid>\r\n" +
		"Subject: =?utf-8?q?Gr=C3=BC=C3=9Fe?=\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=outer\r\n\r\n" +
		"--outer\r\nContent-Type: multipart/alternative; boundary=alt\r\n\r\n" +
		"--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nPlain body\r\n" +
		"--alt\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<b>HTML body</b>\r\n--alt--\r\n" +
		"--outer\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename*=utf-8''r%C3%A9sum%C3%A9.txt\r\nContent-Transfer-Encoding: base64\r\n\r\nc2FmZQ==\r\n" +
		"--outer\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=resume.txt\r\nContent-Transfer-Encoding: base64\r\n\r\nc2FmZQ==\r\n--outer--\r\n")

	got, err := NormalizeMIMEMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != "Grüße" || got.From[0] != (Address{DisplayName: "Jörg", Mailbox: "joerg@example.invalid"}) {
		t.Fatalf("headers = %#v", got)
	}
	if got.TextBody != (BodyValue{State: BodyComplete, Value: "Plain body"}) || got.HTMLBody != (BodyValue{State: BodyComplete, Value: "<b>HTML body</b>"}) {
		t.Fatalf("bodies = %#v / %#v", got.TextBody, got.HTMLBody)
	}
	if len(got.Parts) != 2 || got.Parts[0].Path == got.Parts[1].Path || got.Parts[0].Filename != "résumé.txt" || got.Parts[1].Filename != "resume.txt" {
		t.Fatalf("parts = %#v", got.Parts)
	}
}

// TestNormalizeMIMEMessagePreservesCanonicalInboundIdentity catches the
// inbound canonicalization bug that folded a case-sensitive local part and
// stripped the RFC Message-ID delimiters while the fixture expectation made
// the same mistake.  A future change that silently accepts duplicate or
// unbounded reply IDs must also fail at this provider boundary.
func TestNormalizeMIMEMessagePreservesCanonicalInboundIdentity(t *testing.T) {
	raw := []byte("From: Jos\303\251 <JOSE@Example.Invalid>\r\n" +
		"To: Zo\303\253 <ZOE@Example.Invalid>\r\n" +
		"Message-ID: <Root@Example.Invalid>\r\n" +
		"In-Reply-To: <First@Example.Invalid> <First@Example.Invalid> <Second@Example.Invalid>\r\n" +
		"References: malformed <Ref@Example.Invalid> <Ref@Example.Invalid>\r\n\r\nbody")
	got, err := NormalizeMIMEMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got.RFCMessageID != "<Root@Example.Invalid>" {
		t.Fatalf("RFCMessageID = %q, want canonical angle-bracket Message-ID", got.RFCMessageID)
	}
	if len(got.From) != 1 || got.From[0].Mailbox != "JOSE@example.invalid" {
		t.Fatalf("From = %#v, want local-part case preserved and domain canonicalized", got.From)
	}
	if len(got.To) != 1 || got.To[0].Mailbox != "ZOE@example.invalid" {
		t.Fatalf("To = %#v, want local-part case preserved and domain canonicalized", got.To)
	}
	if want := []string{"<First@Example.Invalid>", "<Second@Example.Invalid>"}; !sameStringSlice(got.InReplyTo, want) {
		t.Fatalf("InReplyTo = %#v, want %#v", got.InReplyTo, want)
	}
	if want := []string{"<Ref@Example.Invalid>"}; !sameStringSlice(got.References, want) {
		t.Fatalf("References = %#v, want %#v", got.References, want)
	}
}

func sameStringSlice(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// TestNormalizeMIMEMessageDecodesWindowsFlowedText proves the production MIME
// normalizer handles the declared charset and RFC 3676 joining rule rather
// than exposing encoded/physical-line bytes as a display body.
func TestNormalizeMIMEMessageDecodesWindowsFlowedText(t *testing.T) {
	raw := []byte("Content-Type: text/plain; charset=windows-1252; format=flowed; delsp=yes\r\n\r\nPrice: \x93quoted\x94 \r\ncontinues")
	got, err := NormalizeMIMEMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got.TextBody != (BodyValue{State: BodyComplete, Value: "Price: “quoted”continues"}) {
		t.Fatalf("TextBody = %#v", got.TextBody)
	}
}

// TestNormalizeMIMEMessageMakesOversizedBodyExplicitAndNeverReturnsContent
// catches a length limit being silently truncated into a body that consumers
// could mistake for complete display content.
func TestNormalizeMIMEMessageMakesOversizedBodyExplicitAndNeverReturnsContent(t *testing.T) {
	raw := []byte("Content-Type: text/plain; charset=utf-8\r\n\r\n" + string(bytes.Repeat([]byte("x"), maxTextBytes+1)))
	got, err := NormalizeMIMEMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got.TextBody != (BodyValue{State: BodyOmittedOversized}) || got.HTMLBody.State != BodyAbsent {
		t.Fatalf("bodies = %#v / %#v", got.TextBody, got.HTMLBody)
	}
}

// TestNormalizeMIMEMessageDefersAttachmentTransferBytesToFetchPart keeps sync
// metadata-only even when attachment transfer bytes are malformed.
func TestNormalizeMIMEMessageDefersAttachmentTransferBytesToFetchPart(t *testing.T) {
	marker := "raw-provider-marker-8fd6"
	message, err := NormalizeMIMEMessage(bytes.NewBufferString("Content-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=x\r\nContent-Transfer-Encoding: base64\r\n\r\n" + marker))
	if err != nil || len(message.Parts) != 1 || message.Parts[0].DeclaredSize != 0 {
		t.Fatalf("NormalizeMIMEMessage() = %#v, %v", message, err)
	}
}

// TestDecodeMIMEAttachmentsReturnsExactDecodedBytes makes corpus conformance
// compare the production hydrator's actual payload rather than only metadata
// copied out of expected fixture state.
func TestDecodeMIMEAttachmentsReturnsExactDecodedBytes(t *testing.T) {
	raw := []byte("Content-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: text/plain\r\n\r\nbody\r\n--x\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=hello.bin\r\nContent-Transfer-Encoding: base64\r\n\r\nSGVsbG8=\r\n--x--\r\n")
	parts, err := DecodeMIMEAttachments(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || parts[0].Descriptor.Path != "2" || parts[0].Descriptor.Filename != "hello.bin" || string(parts[0].Bytes) != "Hello" {
		t.Fatalf("parts = %#v", parts)
	}
}

// TestMIMEEntityAndBODYSTRUCTUREShareLeafDescriptorClassifier prevents the
// RFC 5322 and IMAP adapters from silently diverging on the same attachment
// metadata. The classifier is the internal seam; each adapter only decodes
// its own wire grammar before handing canonical leaf facts to it.
func TestMIMEEntityAndBODYSTRUCTUREShareLeafDescriptorClassifier(t *testing.T) {
	entity, err := message.Read(bytes.NewBufferString("Content-Type: application/octet-stream; name=\"cafe\u0301.txt\"\r\nContent-Disposition: inline; filename=\"cafe\u0301.txt\"\r\nContent-ID: <logo@example.invalid>\r\nContent-Transfer-Encoding: base64\r\nContent-Length: 12\r\n\r\nSGVsbG8=\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	rawLeaf, err := describeMIMEEntityLeaf([]int{1}, entity.Header, nil)
	if err != nil {
		t.Fatal(err)
	}

	structureLeaf, err := imapBodyLeaf(imapBodyValue{isList: true, list: []imapBodyValue{
		{scalar: "APPLICATION"},
		{scalar: "OCTET-STREAM"},
		{isList: true, list: []imapBodyValue{{scalar: "NAME"}, {scalar: "cafe\u0301.txt"}}},
		{scalar: "<logo@example.invalid>"},
		{isNil: true},
		{scalar: "BASE64"},
		{scalar: "12"},
		{isList: true, list: []imapBodyValue{
			{scalar: "INLINE"},
			{isList: true, list: []imapBodyValue{{scalar: "FILENAME"}, {scalar: "cafe\u0301.txt"}}},
		}},
	}}, []int{1})
	if err != nil {
		t.Fatal(err)
	}
	if rawLeaf.descriptor != structureLeaf.descriptor || !rawLeaf.isAttachment {
		t.Fatalf("raw=%#v BODYSTRUCTURE=%#v", rawLeaf, structureLeaf)
	}
}

func TestDecodeMIMEAttachmentsRejectsMalformedOrUnsupportedTransferBytes(t *testing.T) {
	for _, encoding := range []string{"base64\r\n\r\n%%%", "x-opaque\r\n\r\nopaque"} {
		raw := []byte("Content-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=bad.bin\r\nContent-Transfer-Encoding: " + encoding)
		if _, err := DecodeMIMEAttachments(bytes.NewReader(raw)); !errors.Is(err, ErrProtocol) {
			t.Fatalf("DecodeMIMEAttachments(%q) = %v, want ErrProtocol", encoding, err)
		}
	}
}

func TestDecodeMIMEAttachmentsRejectsUnknownNonAttachmentTransfer(t *testing.T) {
	raw := []byte("Content-Type: text/plain\r\nContent-Transfer-Encoding: x-opaque\r\n\r\nopaque")
	if _, err := DecodeMIMEAttachments(bytes.NewReader(raw)); !errors.Is(err, ErrProtocol) {
		t.Fatalf("DecodeMIMEAttachments() = %v, want ErrProtocol", err)
	}
}

// TestOperationOutcomesMapExactlyToMailProjectionStates catches impossible
// delivery-uncertain/Sent-copy combinations before projection mapping.
func TestOperationOutcomesMapExactlyToMailProjectionStates(t *testing.T) {
	invalid := OperationOutcome{State: OutcomeDeliveryUncertain, Code: CodeAcceptanceUnknown, SentCopy: SentCopyProviderManaged}
	if err := invalid.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid uncertainty error = %v, want ErrInvalid", err)
	}
	valid := OperationOutcome{State: OutcomeDeliveryUncertain, Code: CodeAcceptanceUnknown, SentCopy: SentCopyUnknown}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid uncertainty error = %v", err)
	}
}

// TestOperationValidationRejectsUnsafeProtocolFieldsBeforeRuntimeIO catches
// command-injection and ambiguous mutation values before a live runtime can
// interpolate them into IMAP or SMTP grammar.
func TestOperationValidationRejectsUnsafeProtocolFieldsBeforeRuntimeIO(t *testing.T) {
	cases := []Operation{
		{ID: "flags", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{Add: []MessageFlag{FlagSeen, FlagSeen}}},
		{ID: "labels", Kind: OperationSetLabels, SetLabels: &SetLabelsOperation{Add: []ProviderLabel{{ID: "Inbox\r\nUID EXPUNGE 1"}}}},
		{ID: "submit", Kind: OperationSubmit, Submit: &SubmitOperation{EnvelopeFrom: "from@example.invalid\r\nRCPT TO:<attacker@example.invalid>", Recipients: []string{"to@example.invalid", "TO@example.invalid"}, MessageID: "<different@example.invalid>", Message: []byte("Message-ID: <other@example.invalid>\r\n\r\nbody")}},
	}
	for _, operation := range cases {
		if err := operation.Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Validate(%q) = %v, want ErrInvalid", operation.ID, err)
		}
	}
}

// TestOperationValidationClosesEveryWireInterpolatedField
// keeps every operation payload closed before the runtime can interpolate it
// into a provider command.  Each row names a production validation omission
// that would otherwise reach the wire adapter.
func TestOperationValidationClosesEveryWireInterpolatedField(t *testing.T) {
	validMessage := []byte("Message-ID: <operation@example.invalid>\r\n\r\nbody")
	tooLarge := make([]byte, MaxMessageBytes+1)
	cases := []Operation{
		{ID: "zero-modseq", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{Ref: ProviderMessageRef{RawID: "1"}, Add: []MessageFlag{FlagSeen}, ExpectedModSequence: uint64ptr(0)}},
		{ID: "move-raw-id", Kind: OperationMove, Move: &MoveOperation{Ref: ProviderMessageRef{RawID: "1\r\nUID EXPUNGE 1"}}},
		{ID: "delete-raw-id", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ProviderMessageRef{RawID: "01"}}},
		{ID: "append-purpose", Kind: OperationAppend, Append: &AppendOperation{Flags: []MessageFlag{FlagSeen}, Message: validMessage, MessageID: "<operation@example.invalid>", Purpose: "other"}},
		{ID: "append-message-id", Kind: OperationAppend, Append: &AppendOperation{Flags: []MessageFlag{FlagSeen}, Message: validMessage, MessageID: "<different@example.invalid>", Purpose: AppendDraft}},
		{ID: "append-size", Kind: OperationAppend, Append: &AppendOperation{Flags: []MessageFlag{FlagSeen}, Message: tooLarge, MessageID: "<operation@example.invalid>", Purpose: AppendDraft}},
		{ID: "invalid-message-id", Kind: OperationSubmit, Submit: &SubmitOperation{EnvelopeFrom: "from@example.invalid", Recipients: []string{"to@example.invalid"}, Message: validMessage, MessageID: "<a b@example.invalid>"}},
		{ID: "case-folded-header", Kind: OperationSubmit, Submit: &SubmitOperation{EnvelopeFrom: "from@example.invalid", Recipients: []string{"to@example.invalid"}, Message: []byte("message-id: <operation@example.invalid>\r\nMessage-ID: <operation@example.invalid>\r\n\r\nbody"), MessageID: "<operation@example.invalid>"}},
	}
	for _, operation := range cases {
		if err := operation.Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Validate(%q) = %v, want ErrInvalid", operation.ID, err)
		}
	}
}

// TestOperationValidationRejectsRawUIDOverflowAndOversizedHeaderBlock keeps
// every UID interpolation within the IMAP UInt32 grammar and bounds RFC header
// parsing before net/mail may allocate an unbounded header map.
func TestOperationValidationRejectsRawUIDOverflowAndOversizedHeaderBlock(t *testing.T) {
	overflowHeader := append([]byte("Message-ID: <operation@example.invalid>\r\nX-Large: "), bytes.Repeat([]byte("a"), 2<<20)...)
	overflowHeader = append(overflowHeader, []byte("\r\n\r\nbody")...)
	if validRFCMessage(overflowHeader, "<operation@example.invalid>") {
		t.Fatal("oversized raw header block passed validation")
	}
	if !validRFCMessage([]byte("Message-ID: <operation@example.invalid>\r\n\r\nbody"), "<operation@example.invalid>") {
		t.Fatal("valid bounded header block failed validation")
	}
	for _, rawID := range []string{"4294967296", "18446744073709551616"} {
		if err := (Operation{ID: "uid-overflow", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ProviderMessageRef{RawID: rawID}}}).Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Validate(raw UID %q) = %v, want ErrInvalid", rawID, err)
		}
	}
	if err := (Operation{ID: "uid-at-limit", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ProviderMessageRef{RawID: "4294967295"}}}).Validate(); err != nil {
		t.Fatalf("Validate(max UInt32) = %v, want nil", err)
	}
}

// TestSubmitValidationCanonicalizesOnlyEnvelopeDomain proves recipient
// identity retains the local-part spelling while comparison normalizes the DNS
// domain as required by the semantic envelope contract.
func TestSubmitValidationCanonicalizesOnlyEnvelopeDomain(t *testing.T) {
	message := []byte("Message-ID: <case@example.invalid>\r\n\r\nbody")
	operation := Operation{ID: "case-sensitive-local-parts", Kind: OperationSubmit, Submit: &SubmitOperation{
		EnvelopeFrom: "sender@Example.Invalid",
		Recipients:   []string{"User@Example.Invalid", "user@example.invalid"},
		Message:      message,
		MessageID:    "<case@example.invalid>",
	}}
	if err := operation.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
}

func TestSubmitValidationCarriesBccOnlyInTheEnvelope(t *testing.T) {
	operation := Operation{ID: "bcc-envelope", Kind: OperationSubmit, Submit: &SubmitOperation{
		EnvelopeFrom: "sender@example.test",
		Recipients:   nil,
		BCC:          []string{"blind@example.test"},
		MessageID:    "<bcc-envelope@example.test>",
		Message:      []byte("Message-ID: <bcc-envelope@example.test>\r\nFrom: sender@example.test\r\nTo: to@example.test\r\n\r\nbody\r\n"),
	}}
	if err := operation.Validate(); err != nil {
		t.Fatalf("Bcc envelope submit rejected: %v", err)
	}
	if bytes.Contains(operation.Submit.Message, []byte("Bcc:")) {
		t.Fatal("Bcc must not be emitted in the RFC message")
	}
}

func TestSubmitValidationUsesAggregateRecipientContract(t *testing.T) {
	message := []byte("Message-ID: <aggregate@example.test>\r\nFrom: sender@example.test\r\nTo: User@Example.Test\r\nCc: copy@example.test\r\n\r\nbody\r\n")
	valid := SubmitOperation{EnvelopeFrom: "sender@example.test", Recipients: []string{"User@Example.Test", "copy@example.test"}, BCC: []string{"blind@example.test"}, MessageID: "<aggregate@example.test>", Message: message}
	if err := (Operation{ID: "aggregate", Kind: OperationSubmit, Submit: &valid}).Validate(); err != nil {
		t.Fatalf("aggregate recipients rejected: %v", err)
	}
	duplicate := valid
	duplicate.BCC = []string{"User@example.test"}
	if err := (Operation{ID: "duplicate", Kind: OperationSubmit, Submit: &duplicate}).Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("domain-normalized duplicate Validate() = %v, want ErrInvalid", err)
	}
	oversized := valid
	oversized.Recipients = []string{strings.Repeat("a", 308) + "@example.test"}
	if err := (Operation{ID: "oversized", Kind: OperationSubmit, Submit: &oversized}).Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("321-byte recipient Validate() = %v, want ErrInvalid", err)
	}
}

// TestMIMEGeneratedBoundaryCasesUseCheckedArithmetic exercises the two MIME
// limits whose result can be represented as a normalized body state or a
// closed resource error, rather than accepting the fixture label as evidence.
func TestMIMEGeneratedBoundaryCasesUseCheckedArithmetic(t *testing.T) {
	contents, err := os.ReadFile(filepath.Join(providerFixturesDir, "mime-corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var document fixtureDocument
	if err := json.Unmarshal(contents, &document); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range document.Cases {
		if len(fixture.Generator) == 0 {
			continue
		}
		generator, err := decodeMIMEFixtureGenerator(fixture.Generator)
		if err != nil {
			t.Fatalf("%s generator: %v", fixture.ID, err)
		}
		boundaries, err := generator.Boundaries()
		if err != nil {
			t.Fatalf("%s generator boundaries: %v", fixture.ID, err)
		}
		for _, boundary := range boundaries {
			if err := runMIMEFixtureBoundary(boundary); err != nil {
				t.Fatalf("%s/%s boundary execution: %v", fixture.ID, boundary.Dimension, err)
			}
		}
	}

	bodyAtLimit := bytes.Repeat([]byte("a"), maxTextBytes)
	message := append([]byte("Subject: boundary\r\n\r\n"), bodyAtLimit...)
	normalized, err := NormalizeMIMEMessage(bytes.NewReader(message))
	if err != nil || normalized.TextBody.State != BodyComplete {
		t.Fatalf("body at limit = %#v, %v", normalized.TextBody, err)
	}
	message = append(message, 'a')
	normalized, err = NormalizeMIMEMessage(bytes.NewReader(message))
	if err != nil || normalized.TextBody.State != BodyOmittedOversized {
		t.Fatalf("body plus one = %#v, %v", normalized.TextBody, err)
	}
	header := append([]byte("Subject: "), bytes.Repeat([]byte("a"), maxMIMEHeaderBytes+1)...)
	header = append(header, []byte("\r\n\r\nbody")...)
	if _, err := NormalizeMIMEMessage(bytes.NewReader(header)); !errors.Is(err, ErrResourceLimit) {
		t.Fatalf("header plus one = %v, want ErrResourceLimit", err)
	}
	// The exact generator owner also crosses the public session and lazy part
	// boundary. A normalizer-only arithmetic check is not release evidence for
	// aggregate hydration limits.
	for _, fixture := range loadMIMEFixtureGenerators(t) {
		fixture := fixture
		t.Run(fixture.id, func(t *testing.T) {
			runLiveMIMEGeneratedBoundary(t, fixture)
		})
	}
}

func TestOperationOutcomeReceiptCodecIsClosedAndBounded(t *testing.T) {
	valid := OperationOutcome{State: OutcomeConflicted, Code: CodePreconditionFailed, SentCopy: SentCopyNotApplicable}
	encoded, err := EncodeOperationOutcomeV1(valid)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeOperationOutcomeV1(encoded)
	if err != nil || decoded != valid {
		t.Fatalf("outcome codec round trip = %#v, %v; want %#v", decoded, err, valid)
	}
	for _, invalid := range []OperationOutcome{
		{},
		{State: OutcomeConflicted, Code: CodePreconditionFailed, SentCopy: SentCopyNotApplicable, ProviderReference: strings.Repeat("x", maxProviderReference+1)},
	} {
		if encoded, err := EncodeOperationOutcomeV1(invalid); err == nil || encoded != nil {
			t.Fatalf("EncodeOperationOutcomeV1(%#v) = %x, %v; want bounded validation error", invalid, encoded, err)
		}
	}
}

// ProviderEpochChanged is retained only in the durable child receipt when a
// local mailbox generation rolls before provider start. It deliberately
// remains a conflicted outcome (and therefore maps to the frozen public
// conflict state) while allowing the draft recovery owner to distinguish it
// from an ordinary precondition failure.
func TestOperationOutcomeProviderEpochChangedIsClosedInternalConflict(t *testing.T) {
	// This exact durable code is intentionally not a node-sync result field.
	// It must nevertheless be admitted by the provider outcome codec so the
	// repository can distinguish a local generation rollover from an ordinary
	// semantic precondition conflict while releasing a prepared draft safely.
	outcome := OperationOutcome{State: OutcomeConflicted, Code: CodeProviderEpochChanged, SentCopy: SentCopyNotApplicable}
	if err := outcome.Validate(); err != nil {
		t.Fatalf("provider generation conflict validation = %v", err)
	}
	if err := outcome.ValidateForOperation(OperationDelete); err != nil {
		t.Fatalf("provider generation conflict delete validation = %v", err)
	}
	if err := (OperationOutcome{State: OutcomeRejected, Code: CodeProviderEpochChanged, SentCopy: SentCopyNotApplicable}).Validate(); err == nil {
		t.Fatal("provider generation conflict was accepted outside conflicted state")
	}
}

func uint64ptr(value uint64) *uint64 { return &value }

type fakeProviderSession struct{}

func (fakeProviderSession) DiscoverMailboxes(context.Context) (MailboxCatalog, error) {
	return MailboxCatalog{}, nil
}
func (fakeProviderSession) Synchronize(context.Context, SyncRequest) (SyncPage, error) {
	return SyncPage{}, nil
}
func (fakeProviderSession) FetchPart(context.Context, PartRequest) (FetchedPart, error) {
	return nil, nil
}
func (fakeProviderSession) Apply(context.Context, Operation) (OperationOutcome, error) {
	return OperationOutcome{}, nil
}
func (fakeProviderSession) WaitForChange(context.Context, ChangeRequest) (ChangeSignal, error) {
	return ChangeSignal{}, nil
}
func (fakeProviderSession) Capabilities() ProviderCapabilities { return ProviderCapabilities{} }
func (fakeProviderSession) Close() error                       { return nil }

type recordingSecretStore struct {
	gets, puts int
	value      []byte
	putValue   []byte
	onPut      func()
	putErr     error
}

func (s *recordingSecretStore) Put(_ context.Context, _ host.SecretRef, value []byte) error {
	if s.putErr != nil {
		return s.putErr
	}
	s.puts++
	s.putValue = append([]byte(nil), value...)
	if s.onPut != nil {
		s.onPut()
	}
	return nil
}
func (s *recordingSecretStore) Get(context.Context, host.SecretRef) ([]byte, error) {
	s.gets++
	if s.value == nil {
		return nil, host.ErrSecretNotFound
	}
	return append([]byte(nil), s.value...), nil
}
func (*recordingSecretStore) Delete(context.Context, host.SecretRef) error { return nil }

// A move's or delete's duplicate copies are canonical UIDs of its mailbox,
// distinct from the message and each other, at most MaxDuplicateCopies.
func TestOperationValidatesDuplicateCopies(t *testing.T) {
	ref := ProviderMessageRef{RawID: "7"}
	destination := MailboxRef{Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 1}
	tooMany := make([]string, MaxDuplicateCopies+1)
	for index := range tooMany {
		tooMany[index] = strconv.Itoa(index + 100)
	}
	for name, duplicates := range map[string][]string{
		"the message itself": {"7"},
		"repeated":           {"8", "8"},
		"not a UID":          {"0"},
		"too many":           tooMany,
	} {
		move := Operation{ID: "move", Kind: OperationMove, Move: &MoveOperation{Ref: ref, Destination: destination, Duplicates: duplicates}}
		remove := Operation{ID: "delete", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ref, Duplicates: duplicates}}
		if move.Validate() == nil || remove.Validate() == nil {
			t.Errorf("%s: duplicates %v were accepted", name, duplicates)
		}
	}
	valid := Operation{ID: "delete", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ref, Duplicates: []string{"8", "9"}}}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid duplicates = %v", err)
	}
	if got := copiesUIDSet(ref, []string{"8", "9"}); got != "7,8,9" {
		t.Fatalf("copies UID set = %q", got)
	}
}
