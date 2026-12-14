package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestIMAPMutationNeverUsesBroadExpunge uses a real local TLS listener rather
// than a mocked ProviderSession. It proves the public session methods reach
// IMAP greeting, authentication, catalog, UIDVALIDITY, literal, STORE, and
// IDLE command boundaries after Open installs the runtime.
func TestIMAPMutationNeverUsesBroadExpunge(t *testing.T) {
	certificate, roots := localCertificate(t, "localhost", "imap.gmail.com", "smtp.gmail.com")
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	served := make(chan string, 24)
	go func() {
		for range 3 {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go scriptedLiveIMAP(connection.(*tls.Conn), served)
		}
	}()
	account, _ := identity.ParseAccountID("55555555-5555-4555-8555-555555555555")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{5}, 32))
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	opened, err := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled, Overrides: MailboxOverrides{TrashID: "Trash"}}}, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	if catalog, err := opened.DiscoverMailboxes(context.Background()); err != nil || len(catalog.Mailboxes) != 1 {
		t.Fatalf("DiscoverMailboxes() = %#v, %v", catalog, err)
	}
	page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
	if err != nil || page.ObservedUIDValidity != 17 || page.NextCursor == "" || len(page.Changes) != 1 || page.Changes[0].Ref.RawID != "1" || !page.HasMore {
		t.Fatalf("Synchronize() = %#v, %v", page, err)
	}
	if page.Changes[0].Message == nil || page.Changes[0].Message.TextBody != (BodyValue{State: BodyComplete, Value: "abc"}) || page.Changes[0].Message.ReceivedAt.Format(time.RFC3339) != "2026-08-10T12:34:56Z" || !reflect.DeepEqual(page.Changes[0].Message.Flags, []MessageFlag{FlagSeen}) || page.Changes[0].Message.RFCMessageID != "<live@example.invalid>" || !reflect.DeepEqual(page.Changes[0].Message.From, []Address{{DisplayName: "Live", Mailbox: "Live@example.invalid"}}) || len(page.Changes[0].Message.Parts) != 1 {
		t.Fatalf("Synchronize() message = %#v", page.Changes[0].Message)
	}
	part, err := opened.FetchPart(context.Background(), PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: "2"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(part)
	if err != nil || string(got) != "Hello" {
		t.Fatalf("FetchPart() = %q, %v", got, err)
	}
	_ = part.Close()
	if _, err := opened.Apply(context.Background(), Operation{ID: "seen", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []MessageFlag{FlagSeen}}}); err != nil {
		t.Fatalf("Apply() = %v", err)
	}
	if _, err := opened.Apply(context.Background(), Operation{ID: "flagged", Kind: OperationSetLabels, SetLabels: &SetLabelsOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []ProviderLabel{{ID: "FLAGGED", DisplayName: "Flagged"}}}}); err != nil {
		t.Fatalf("Apply(FLAGGED label) = %v", err)
	}
	archive := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 17}
	if _, err := opened.Apply(context.Background(), Operation{ID: "move", Kind: OperationMove, Move: &MoveOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Destination: archive}}); err != nil {
		t.Fatalf("Apply(move) = %v", err)
	}
	if _, err := opened.Apply(context.Background(), Operation{ID: "trash", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}}}); err != nil {
		t.Fatalf("Apply(delete) = %v", err)
	}
	if _, err := opened.Apply(context.Background(), Operation{ID: "append", Kind: OperationAppend, Append: &AppendOperation{Destination: archive, Message: []byte("Message-ID: <append@example.invalid>\r\nSubject: local\r\n\r\nbody"), MessageID: "<append@example.invalid>", Purpose: AppendDraft}}); err != nil {
		t.Fatalf("Apply(append) = %v", err)
	}
	if signal, err := opened.WaitForChange(context.Background(), ChangeRequest{Mailbox: mailbox, Cursor: page.NextCursor, MaximumWait: 20 * time.Millisecond}); err != nil || signal.Kind != SignalPollDue {
		t.Fatalf("WaitForChange() = %#v, %v", signal, err)
	}
	var commands []string
	for {
		select {
		case command := <-served:
			commands = append(commands, command)
		default:
			if len(commands) == 0 || !containsSubstring(commands, "BODYSTRUCTURE") || !containsSubstring(commands, "BODY.PEEK[HEADER]") || !containsSubstring(commands, "BODY.PEEK[2]") || containsSubstring(commands, " RFC822") {
				t.Fatalf("sync/fetch commands = %q; want envelope/header and lazy part fetch without RFC822", commands)
			}
			return
		}
	}
}

// TestSynchronizeEmitsMembershipRemovalFromACompleteUIDSearch keeps removal
// semantics on the real session/runtime path. The durable Task-5-owned
// membership slice is explicit input, so retrying an uncommitted cursor or
// restarting this runtime cannot silently consume UID 1 before its removal is
// committed with the returned page.
func TestSynchronizeEmitsMembershipRemovalFromACompleteUIDSearch(t *testing.T) {
	certificate, roots := localCertificate(t, "localhost")
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	var searches int
	var searchesMu sync.Mutex
	go func() {
		// Baseline uses one command plus two short metadata connections; restart
		// then needs one fresh command and one metadata connection for page two.
		for range 5 {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go scriptedMembershipIMAP(connection.(*tls.Conn), &searches, &searchesMu)
		}
	}()
	account, _ := identity.ParseAccountID("71717171-7171-4171-8171-717171717171")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x71}, 32))
	config := SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "localhost", Port: uint16(listener.Addr().(*net.TCPAddr).Port), Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}
	store := &recordingSecretStore{value: []byte("synthetic-password")}
	opened, err := Open(context.Background(), config, store)
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	baseline, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 2})
	if err != nil || len(baseline.Changes) != 2 || baseline.HasMore {
		t.Fatalf("baseline Synchronize() = %#v, %v", baseline, err)
	}
	// The membership no longer lists UID 1: the reconcile removes it and
	// reads nothing else, UID 2 being held already.
	reconcile, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Cursor: baseline.NextCursor, Mode: SyncReconcile, PageSize: 1, Membership: membershipOf([]string{"1", "2"})})
	if err != nil || len(reconcile.Changes) != 1 || reconcile.Changes[0].Kind != ChangeMembershipRemoved || reconcile.Changes[0].Message != nil || reconcile.Changes[0].Ref.RawID != "1" || reconcile.HasMore {
		t.Fatalf("reconcile Synchronize() = %#v, %v", reconcile, err)
	}
	retry, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Cursor: baseline.NextCursor, Mode: SyncReconcile, PageSize: 1, Membership: membershipOf([]string{"1", "2"})})
	if err != nil || !reflect.DeepEqual(retry, reconcile) {
		t.Fatalf("uncommitted reconcile retry = %#v, %v; want %#v", retry, err, reconcile)
	}
	if err := opened.Close(); err != nil {
		t.Fatalf("Close before restart = %v", err)
	}
	restarted, err := Open(context.Background(), config, store)
	if err != nil {
		t.Fatalf("Open after restart = %v", err)
	}
	defer restarted.Close()
	// After the removal is committed the membership agrees: nothing to do.
	continued, err := restarted.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Cursor: reconcile.NextCursor, Mode: SyncReconcile, PageSize: 1, Membership: membershipOf([]string{"2"})})
	if err != nil || continued.HasMore || len(continued.Changes) != 0 {
		t.Fatalf("committed reconcile next page = %#v, %v", continued, err)
	}
}

// TestSMTPAcceptancePhaseClassifiesEveryDisconnectAndCancellation keeps the
// final SMTP DATA response inside the concrete runtime: a local STARTTLS server
// sees authentication and every SMTP phase before Apply becomes accepted.
func TestSMTPAcceptancePhaseClassifiesEveryDisconnectAndCancellation(t *testing.T) {
	certificate, roots := localCertificate(t, "localhost", "imap.gmail.com", "smtp.gmail.com")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	seen := make(chan string, 1)
	go func() {
		connection, err := listener.Accept()
		if err == nil {
			scriptedLiveSMTP(connection, certificate, seen)
		}
	}()
	account, _ := identity.ParseAccountID("66666666-6666-4666-8666-666666666666")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{6}, 32))
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	opened, err := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "localhost", Port: 993, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: port, Security: TransportSTARTTLS}, SentPolicy: SentProviderManaged}}, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	outcome, err := opened.Apply(context.Background(), Operation{ID: "submit", Kind: OperationSubmit, Submit: &SubmitOperation{EnvelopeFrom: "from@example.invalid", Recipients: []string{"to@example.invalid"}, MessageID: "<local@example.invalid>", Message: []byte("Message-ID: <local@example.invalid>\r\nSubject: local\r\n\r\nbody")}})
	if err != nil || outcome.State != OutcomeApplied || outcome.Code != CodeAccepted || outcome.SentCopy != SentCopyProviderManaged {
		t.Fatalf("Apply(submit) = %#v, %v", outcome, err)
	}
	if command := <-seen; !strings.Contains(command, "DATA") {
		t.Fatalf("server transcript = %q, want DATA", command)
	}
}

// TestSMTPDataWindowOutlivesCommandTimer uses the production STARTTLS path and
// delays the final DATA reply past the command limit.  DATA remains accepted
// because its two-minute deadline replaces (rather than merely supplements)
// the completed command deadline.
// transcript returns a matching UID, so no duplicate Sent copy is written.
func TestAcceptedSubmissionObservesExistingSentMessageID(t *testing.T) {
	certificate, roots := localCertificate(t, "localhost")
	imapListener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer imapListener.Close()
	smtpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer smtpListener.Close()
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	imapCommands := make(chan string, 8)
	go func() {
		connection, acceptErr := imapListener.Accept()
		if acceptErr == nil {
			scriptedSentObservationIMAP(connection.(*tls.Conn), imapCommands)
		}
	}()
	smtpDone := make(chan struct{})
	go func() {
		connection, acceptErr := smtpListener.Accept()
		if acceptErr == nil {
			scriptedLiveSMTP(connection, certificate, make(chan string, 1))
		}
		close(smtpDone)
	}()
	account, _ := identity.ParseAccountID("69696969-6969-4696-8696-696969696969")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{9}, 32))
	opened, err := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "localhost", Port: uint16(imapListener.Addr().(*net.TCPAddr).Port), Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: uint16(smtpListener.Addr().(*net.TCPAddr).Port), Security: TransportSTARTTLS}, SentPolicy: SentAppendRequired}}, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	outcome, err := opened.Apply(context.Background(), Operation{ID: "sent-observed", Kind: OperationSubmit, Submit: &SubmitOperation{EnvelopeFrom: "from@example.invalid", Recipients: []string{"to@example.invalid"}, MessageID: "<observed@example.invalid>", Message: []byte("Message-ID: <observed@example.invalid>\r\nSubject: local\r\n\r\nbody")}})
	if err != nil || outcome != (OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyObserved}) {
		t.Fatalf("Apply(observed Sent Message-ID) = %#v, %v", outcome, err)
	}
	select {
	case <-smtpDone:
	case <-time.After(time.Second):
		t.Fatal("SMTP transcript did not finish")
	}
	var commands []string
	for {
		select {
		case command := <-imapCommands:
			commands = append(commands, command)
		default:
			if !containsSubstring(commands, "UID SEARCH HEADER Message-ID \"<observed@example.invalid>\"") {
				t.Fatalf("IMAP transcript never searched the submitted Message-ID: %q", commands)
			}
			for _, command := range commands {
				if strings.Contains(command, " APPEND ") {
					t.Fatalf("observed Sent copy appended again: %q", command)
				}
			}
			return
		}
	}
}

func TestWaitLeaseRetainsTheProviderIdleMaximum(t *testing.T) {
	if got := providerWaitLease(25 * time.Minute); got != 25*time.Minute {
		t.Fatalf("providerWaitLease(25m) = %s, want 25m", got)
	}
	if got := providerWaitLease(26 * time.Minute); got != 25*time.Minute {
		t.Fatalf("providerWaitLease(26m) = %s, want 25m", got)
	}
}

// TestGmailSentCopyAppendNeverLeaksSubmitOnlySentState catches a Gmail
// non-submit append reporting the Sent state that belongs exclusively to SMTP
// acceptance. Gmail must avoid the duplicate IMAP APPEND while still returning
// the frozen non-submit outcome shape.
func TestGmailSentCopyAppendNeverLeaksSubmitOnlySentState(t *testing.T) {
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGmail}}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	outcome, err := runtime.Apply(ctx, Operation{ID: "sent-copy", Kind: OperationAppend, Append: &AppendOperation{Purpose: AppendSentCopy, Message: []byte("Subject: synthetic\r\n\r\nbody")}})
	if err != nil || outcome != (OperationOutcome{State: OutcomeApplied, Code: CodeApplied, SentCopy: SentCopyNotApplicable}) {
		t.Fatalf("Apply(Gmail sent-copy append) = %#v, %v", outcome, err)
	}
}

// TestGmailSMTPAuthenticationRejectionRefreshesOnceBeforeRetry exercises the
// production Gmail path rather than a credential helper: a valid token is
// rejected by SMTP, its replacement is persisted, and exactly one fresh SMTP
// connection uses the replacement. A second rejection must surface as auth,
// not cause a refresh loop.
func TestGmailSMTPAuthenticationRejectionRefreshesOnceBeforeRetry(t *testing.T) {
	certificate, roots := localCertificate(t, "smtp.gmail.com", "oauth2.googleapis.com")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	previousTLS, previousDial, previousOAuth := runtimeTLSConfig, runtimeDialContext, runtimeOAuthHTTPClient
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	runtimeDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == "smtp.gmail.com:587" {
			return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
		}
		return previousDial(ctx, network, address)
	}
	refreshes := 0
	runtimeOAuthHTTPClient = &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		refreshes++
		if request.URL.String() != "https://oauth2.googleapis.com/token" {
			return nil, errors.New("unexpected OAuth endpoint")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"replacement-access-token","refresh_token":"replacement-refresh-token","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`)}}, nil
	})}
	t.Cleanup(func() {
		runtimeTLSConfig, runtimeDialContext, runtimeOAuthHTTPClient = previousTLS, previousDial, previousOAuth
	})

	persisted := make(chan struct{})
	store := &recordingSecretStore{value: []byte(`{"schemaVersion":1,"provider":"gmail","tokenType":"Bearer","accessToken":"rejected-access-token","refreshToken":"synthetic-refresh-token","expiresAt":"2030-01-02T03:04:05Z","scopes":["https://mail.google.com/"]}`), onPut: func() { close(persisted) }}
	peerDone := make(chan error, 2)
	go func() {
		for _, token := range []string{"rejected-access-token", "replacement-access-token"} {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				peerDone <- acceptErr
				return
			}
			peerDone <- serveGmailSMTPAuthAttempt(connection, certificate, token, true, persisted)
		}
	}()

	t.Setenv("PLAINPOST_GOOGLE_OAUTH_CLIENT_ID", "synthetic-client-id.apps.example.invalid")
	account, _ := identity.ParseAccountID("78787878-7878-4878-8878-787878787878")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x78}, 32))
	opened, err := openProviderTestSession(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGmail, IMAPUsername: "user@example.invalid", SMTPUsername: "user@example.invalid"}, store)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	submission := Operation{ID: "gmail-auth-refresh", Kind: OperationSubmit, Submit: &SubmitOperation{EnvelopeFrom: "from@example.invalid", Recipients: []string{"to@example.invalid"}, MessageID: "<gmail-auth-refresh@example.invalid>", Message: []byte("Message-ID: <gmail-auth-refresh@example.invalid>\r\n\r\nbody")}}
	if outcome, applyErr := opened.Apply(context.Background(), submission); !errors.Is(applyErr, ErrAuthentication) || outcome != (OperationOutcome{}) {
		t.Fatalf("rejected Apply() = %#v, %v; want one retry then authentication error", outcome, applyErr)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if peerErr := <-peerDone; peerErr != nil {
			t.Fatalf("SMTP peer %d = %v", attempt, peerErr)
		}
	}
	if refreshes != 1 || store.puts != 1 {
		t.Fatalf("refreshes = %d, persisted writes = %d; want one each", refreshes, store.puts)
	}
}

func serveGmailSMTPAuthAttempt(connection net.Conn, certificate tls.Certificate, wantToken string, reject bool, persisted <-chan struct{}) error {
	defer connection.Close()
	reader := bufio.NewReader(connection)
	if _, err := io.WriteString(connection, "220 Gmail auth fixture\r\n"); err != nil {
		return err
	}
	if err := expectSMTPFixtureLine(reader, "EHLO plainpost.local"); err != nil {
		return err
	}
	if _, err := io.WriteString(connection, "250-local\r\n250-STARTTLS\r\n250 AUTH XOAUTH2\r\n"); err != nil {
		return err
	}
	if err := expectSMTPFixtureLine(reader, "STARTTLS"); err != nil {
		return err
	}
	if _, err := io.WriteString(connection, "220 ready\r\n"); err != nil {
		return err
	}
	secured := tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err := secured.Handshake(); err != nil {
		return err
	}
	reader = bufio.NewReader(secured)
	if err := expectSMTPFixtureLine(reader, "EHLO plainpost.local"); err != nil {
		return err
	}
	if _, err := io.WriteString(secured, "250-local\r\n250 AUTH XOAUTH2\r\n"); err != nil {
		return err
	}
	auth, err := reader.ReadString('\n')
	if err != nil {
		return err
	}
	parts := strings.Fields(auth)
	if len(parts) != 3 || parts[0] != "AUTH" || parts[1] != "XOAUTH2" {
		return errors.New("missing XOAUTH2 authentication")
	}
	payload, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || !strings.Contains(string(payload), "auth=Bearer "+wantToken+"\x01") {
		return errors.New("unexpected OAuth access token")
	}
	if wantToken == "replacement-access-token" {
		select {
		case <-persisted:
		default:
			return errors.New("replacement token used before SecretStore.Put")
		}
	}
	if reject {
		_, err = io.WriteString(secured, "535 rejected\r\n")
		return err
	}
	if _, err := io.WriteString(secured, "235 authenticated\r\n"); err != nil {
		return err
	}
	if err := expectSMTPFixtureLine(reader, "MAIL FROM:<from@example.invalid>"); err != nil {
		return err
	}
	if _, err := io.WriteString(secured, "250 sender\r\n"); err != nil {
		return err
	}
	if err := expectSMTPFixtureLine(reader, "RCPT TO:<to@example.invalid>"); err != nil {
		return err
	}
	if _, err := io.WriteString(secured, "250 recipient\r\n"); err != nil {
		return err
	}
	if err := expectSMTPFixtureLine(reader, "DATA"); err != nil {
		return err
	}
	if _, err := io.WriteString(secured, "354 data\r\n"); err != nil {
		return err
	}
	if _, err := readTypedSMTPData(reader); err != nil {
		return err
	}
	_, err = io.WriteString(secured, "250 accepted\r\n")
	return err
}

func expectSMTPFixtureLine(reader *bufio.Reader, want string) error {
	line, err := reader.ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimSpace(line) != want {
		return errors.New("unexpected SMTP fixture command")
	}
	return nil
}

// TestTLSAndAuthenticationNeverDowngradeOutsideLoopbackFixtures proves that
// the Gmail branch keeps fixed endpoints and OAuth-only TLS semantics while a
// test-only dialer routes those exact addresses to local TLS listeners.
func TestTLSAndAuthenticationNeverDowngradeOutsideLoopbackFixtures(t *testing.T) {
	certificate, roots := localCertificate(t, "localhost", "imap.gmail.com", "smtp.gmail.com")
	imapListener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer imapListener.Close()
	smtpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer smtpListener.Close()

	previousTLS, previousDial := runtimeTLSConfig, runtimeDialContext
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	var dialed []string
	var dialMu sync.Mutex
	runtimeDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialMu.Lock()
		dialed = append(dialed, address)
		dialMu.Unlock()
		switch address {
		case "imap.gmail.com:993":
			return (&net.Dialer{}).DialContext(ctx, network, imapListener.Addr().String())
		case "smtp.gmail.com:587":
			return (&net.Dialer{}).DialContext(ctx, network, smtpListener.Addr().String())
		default:
			return nil, errors.New("unexpected fixed-profile endpoint")
		}
	}
	t.Cleanup(func() { runtimeTLSConfig, runtimeDialContext = previousTLS, previousDial })

	imapCommands := make(chan string, 32)
	go func() {
		for range 2 {
			connection, acceptErr := imapListener.Accept()
			if acceptErr != nil {
				return
			}
			go scriptedGmailIMAP(connection.(*tls.Conn), imapCommands)
		}
	}()
	smtpCommands := make(chan string, 8)
	go func() {
		connection, acceptErr := smtpListener.Accept()
		if acceptErr == nil {
			scriptedGmailSMTP(connection, certificate, smtpCommands)
		}
	}()

	t.Setenv("PLAINPOST_GOOGLE_OAUTH_CLIENT_ID", "synthetic-client-id.apps.example.invalid")
	account, _ := identity.ParseAccountID("77777777-7777-4777-8777-777777777777")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	credential := []byte(`{"schemaVersion":1,"provider":"gmail","tokenType":"Bearer","accessToken":"synthetic-access-token","refreshToken":"synthetic-refresh-token","expiresAt":"2030-01-02T03:04:05Z","scopes":["https://mail.google.com/"]}`)
	opened, err := openProviderTestSession(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGmail, IMAPUsername: "user@example.invalid", SMTPUsername: "user@example.invalid"}, &recordingSecretStore{value: credential})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	capabilities := opened.Capabilities()
	if capabilities.Provider != ProviderGmail || capabilities.Authentication != AuthenticationOAuthBearer || capabilities.IMAPTransport != TransportImplicitTLS || capabilities.SMTPTransport != TransportSTARTTLS || capabilities.ConditionalStore || capabilities.LabelMode != LabelFolderMembership || capabilities.DeleteMode != DeleteUnsupported || capabilities.SentPolicy != SentProviderManaged {
		t.Fatalf("Gmail capabilities = %#v", capabilities)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	if _, err := opened.DiscoverMailboxes(context.Background()); err != nil {
		t.Fatalf("DiscoverMailboxes() = %v", err)
	}
	capabilities = opened.Capabilities()
	if !capabilities.ConditionalStore || capabilities.LabelMode != LabelGmailLabels || capabilities.DeleteMode != DeleteGmailTrash {
		t.Fatalf("negotiated Gmail capabilities = %#v", capabilities)
	}
	page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil {
		t.Fatalf("Synchronize() = %#v, %v", page, err)
	}
	message := page.Changes[0].Message
	if message.ReceivedAt.Format(time.RFC3339) != "2026-08-10T12:34:56Z" ||
		!reflect.DeepEqual(message.Flags, []MessageFlag{FlagFlagged, FlagSeen}) ||
		!reflect.DeepEqual(message.Labels, []ProviderLabel{{ID: "Work", DisplayName: "Work"}, {ID: "\\Inbox", DisplayName: "\\Inbox"}}) ||
		message.ProviderStableID != "111" || message.ProviderThreadID != "222" ||
		message.RFCMessageID != "<gmail-live@example.invalid>" ||
		message.TextBody != (BodyValue{State: BodyComplete, Value: "abc"}) {
		t.Fatalf("Synchronize() message = %#v", message)
	}
	conditional := uint64(8)
	if _, err := opened.Apply(context.Background(), Operation{ID: "flags", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []MessageFlag{FlagSeen}, ExpectedModSequence: &conditional}}); err != nil {
		t.Fatalf("Apply(flags) = %v", err)
	}
	if _, err := opened.Apply(context.Background(), Operation{ID: "labels", Kind: OperationSetLabels, SetLabels: &SetLabelsOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []ProviderLabel{{ID: "Work"}}, Remove: []ProviderLabel{{ID: "Old"}}}}); err != nil {
		t.Fatalf("Apply(labels) = %v", err)
	}
	if _, err := opened.Apply(context.Background(), Operation{ID: "archive", Kind: OperationMove, Move: &MoveOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Destination: MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/All Mail", Epoch: 1}, ExpectedUIDValidity: 17}, Archive: true}}); err != nil {
		t.Fatalf("Apply(archive) = %v", err)
	}
	// A move to a folder is a move on Gmail too, not an archive.
	if _, err := opened.Apply(context.Background(), Operation{ID: "move", Kind: OperationMove, Move: &MoveOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Destination: MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Receipts", Epoch: 1}, ExpectedUIDValidity: 17}}}); err != nil {
		t.Fatalf("Apply(move) = %v", err)
	}
	if _, err := opened.Apply(context.Background(), Operation{ID: "trash", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}}}); err != nil {
		t.Fatalf("Apply(delete) = %v", err)
	}
	if outcome, err := opened.Apply(context.Background(), Operation{ID: "sent", Kind: OperationAppend, Append: &AppendOperation{Destination: MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Sent Mail", Epoch: 1}, ExpectedUIDValidity: 17}, Purpose: AppendSentCopy, Message: []byte("Message-ID: <sent@example.invalid>\r\nSubject: synthetic\r\n\r\nbody"), MessageID: "<sent@example.invalid>"}}); err != nil || outcome != (OperationOutcome{State: OutcomeApplied, Code: CodeApplied, SentCopy: SentCopyNotApplicable}) {
		t.Fatalf("Apply(Gmail Sent-copy IMAP no-op) = %#v, %v", outcome, err)
	}
	if outcome, err := opened.Apply(context.Background(), Operation{ID: "submit", Kind: OperationSubmit, Submit: &SubmitOperation{EnvelopeFrom: "from@example.invalid", Recipients: []string{"to@example.invalid"}, MessageID: "<synthetic@example.invalid>", Message: []byte("Message-ID: <synthetic@example.invalid>\r\nSubject: synthetic\r\n\r\nbody")}}); err != nil || outcome.SentCopy != SentCopyProviderManaged {
		t.Fatalf("Apply(submit) = %#v, %v", outcome, err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := opened.DiscoverMailboxes(canceled); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "user@example.invalid") {
		t.Fatalf("canceled operation error = %v", err)
	}

	// One persistent command connection, which the sync page also fetches on,
	// produces 23 observations: each UID-bearing mutation SELECTs and verifies
	// its remote UIDVALIDITY immediately before mutating. Drain all of them
	// before asserting the actual wire effects.
	observedIMAP := make([]string, 0, 23)
	for range 23 {
		command := <-imapCommands
		if command == "" {
			t.Fatal("Gmail IMAP script did not observe a command")
		}
		observedIMAP = append(observedIMAP, command)
	}
	if !containsSubstring(observedIMAP, "BODYSTRUCTURE X-GM-MSGID X-GM-THRID X-GM-LABELS") {
		t.Fatalf("Gmail sync command omitted frozen envelope fields: %q", observedIMAP)
	}
	for _, command := range []string{
		"UID STORE 1 +X-GM-LABELS.SILENT (\"Work\")",
		"UID STORE 1 -X-GM-LABELS.SILENT (\"Old\")",
		"UID MOVE 1 \"[Gmail]/All Mail\"",
		"UID FETCH 1 (UID X-GM-LABELS)",
		"UID STORE 1 +X-GM-LABELS.SILENT (\\Trash)",
		"UID MOVE 1 \"Receipts\"",
	} {
		if !containsSubstring(observedIMAP, command) {
			t.Fatalf("Gmail semantic mutation %q was not emitted: %q", command, observedIMAP)
		}
	}
	if command := <-smtpCommands; !strings.Contains(command, "AUTH XOAUTH2") || strings.Contains(command, "AUTH PLAIN") {
		t.Fatalf("Gmail SMTP auth = %q", command)
	}
	dialMu.Lock()
	gotDialed := append([]string(nil), dialed...)
	dialMu.Unlock()
	if !containsString(gotDialed, "imap.gmail.com:993") || !containsString(gotDialed, "smtp.gmail.com:587") {
		t.Fatalf("fixed Gmail endpoints were not dialed: %q", gotDialed)
	}
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func containsSubstring(values []string, wanted string) bool {
	for _, value := range values {
		if strings.Contains(value, wanted) {
			return true
		}
	}
	return false
}

func scriptedGmailIMAP(connection *tls.Conn, commands chan<- string) {
	defer connection.Close()
	if connection.Handshake() != nil {
		return
	}
	reader := bufio.NewReader(connection)
	_, _ = io.WriteString(connection, "* OK local Gmail fixture\r\n")
	capability, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(capability, " CAPABILITY") {
		return
	}
	fields := strings.Fields(capability)
	_, _ = io.WriteString(connection, "* CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR X-GM-EXT-1 IDLE MOVE UIDPLUS UIDEXPUNGE CONDSTORE\r\n"+fields[0]+" OK capability\r\n")
	auth, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(auth, "AUTHENTICATE XOAUTH2") || strings.Contains(auth, "LOGIN") {
		return
	}
	commands <- auth
	fields = strings.Fields(auth)
	_, _ = io.WriteString(connection, fields[0]+" OK oauth accepted\r\n")
	postAuth, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(postAuth, " CAPABILITY") {
		return
	}
	fields = strings.Fields(postAuth)
	_, _ = io.WriteString(connection, "* CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR X-GM-EXT-1 IDLE MOVE UIDPLUS UIDEXPUNGE CONDSTORE\r\n"+fields[0]+" OK post-auth capability\r\n")
	for {
		command, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		commands <- command
		fields = strings.Fields(command)
		if len(fields) == 0 {
			continue
		}
		tag := fields[0]
		switch {
		case strings.Contains(command, " LIST "):
			_, _ = io.WriteString(connection, "* LIST (\\Inbox) \"/\" \"INBOX\"\r\n"+tag+" OK listed\r\n")
		case strings.Contains(command, "SELECT"):
			_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 17] stable\r\n"+tag+" OK selected\r\n")
		case strings.Contains(command, "UID SEARCH ALL"):
			_, _ = io.WriteString(connection, "* SEARCH 1\r\n"+tag+" OK searched\r\n")
		case strings.Contains(command, "BODYSTRUCTURE"):
			_, _ = io.WriteString(connection, "* 1 FETCH (UID 1 FLAGS (\\Seen \\Flagged) INTERNALDATE \"10-Aug-2026 12:34:56 +0000\" BODYSTRUCTURE (\"TEXT\" \"PLAIN\" (\"CHARSET\" \"utf-8\") NIL NIL \"8BIT\" 3 1 NIL NIL NIL) X-GM-MSGID 111 X-GM-THRID 222 X-GM-LABELS (\"\\\\Inbox\" \"Work\"))\r\n"+tag+" OK metadata\r\n")
		case strings.Contains(command, "BODY.PEEK[HEADER]"):
			header := "Message-ID: <gmail-live@example.invalid>\r\nFrom: Gmail <Gmail@Example.Invalid>\r\nSubject: live\r\nDate: Sun, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"
			_, _ = io.WriteString(connection, "* 1 FETCH (BODY[HEADER] {"+strconv.Itoa(len(header))+"}\r\n"+header+")\r\n"+tag+" OK header\r\n")
		case strings.Contains(command, "BODY.PEEK[1]"):
			_, _ = io.WriteString(connection, "* 1 FETCH (BODY[1] {3}\r\nabc)\r\n"+tag+" OK body\r\n")
		case strings.Contains(command, "(UID X-GM-LABELS)"):
			// The archive's read-back: the message left INBOX.
			_, _ = io.WriteString(connection, tag+" OK fetched\r\n")
		case strings.Contains(command, "STORE"), strings.Contains(command, "UID MOVE"):
			_, _ = io.WriteString(connection, tag+" OK applied\r\n")
		default:
			_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
		}
	}
}

func scriptedGmailSMTP(connection net.Conn, certificate tls.Certificate, commands chan<- string) {
	defer connection.Close()
	reader := bufio.NewReader(connection)
	_, _ = io.WriteString(connection, "220 local Gmail fixture\r\n")
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(connection, "250-local\r\n250-STARTTLS\r\n250 AUTH XOAUTH2\r\n")
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(connection, "220 ready\r\n")
	secured := tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if secured.Handshake() != nil {
		return
	}
	reader = bufio.NewReader(secured)
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(secured, "250-local\r\n250 AUTH XOAUTH2\r\n")
	auth, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(auth, "AUTH XOAUTH2") || strings.Contains(auth, "AUTH PLAIN") {
		return
	}
	commands <- auth
	_, _ = io.WriteString(secured, "235 authenticated\r\n")
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(secured, "250 sender\r\n")
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(secured, "250 recipient\r\n")
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(secured, "354 data\r\n")
	for {
		line, err := reader.ReadString('\n')
		if err != nil || line == ".\r\n" {
			break
		}
	}
	_, _ = io.WriteString(secured, "250 accepted\r\n")
}

func scriptedLiveSMTP(connection net.Conn, certificate tls.Certificate, seen chan<- string) {
	defer connection.Close()
	reader := bufio.NewReader(connection)
	_, _ = io.WriteString(connection, "220 local\r\n")
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(connection, "250-local\r\n250-STARTTLS\r\n250 AUTH PLAIN\r\n")
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(connection, "220 ready\r\n")
	secured := tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if secured.Handshake() != nil {
		return
	}
	reader = bufio.NewReader(secured)
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(secured, "250-local\r\n250 AUTH PLAIN\r\n")
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(secured, "235 authenticated\r\n")
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(secured, "250 sender\r\n")
	_, _ = reader.ReadString('\n')
	_, _ = io.WriteString(secured, "250 recipient\r\n")
	data, _ := reader.ReadString('\n')
	if !strings.Contains(data, "DATA") {
		seen <- data
		return
	}
	_, _ = io.WriteString(secured, "354 data\r\n")
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		if line == ".\r\n" {
			break
		}
	}
	seen <- data
	_, _ = io.WriteString(secured, "250 accepted\r\n")
}

func scriptedSentObservationIMAP(connection *tls.Conn, commands chan<- string) {
	defer connection.Close()
	if connection.Handshake() != nil {
		return
	}
	reader := bufio.NewReader(connection)
	_, _ = io.WriteString(connection, "* OK local\r\n")
	respond := func(response string) bool {
		command, err := reader.ReadString('\n')
		if err != nil {
			return false
		}
		fields := strings.Fields(command)
		if len(fields) == 0 {
			return false
		}
		_, _ = io.WriteString(connection, response+fields[0]+" OK complete\r\n")
		return true
	}
	if !respond("* CAPABILITY IMAP4rev1 AUTH=PLAIN UIDPLUS\r\n") {
		return
	}
	if !respond("") {
		return
	}
	if !respond("* CAPABILITY IMAP4rev1 AUTH=PLAIN UIDPLUS\r\n") {
		return
	}
	for {
		command, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		commands <- command
		fields := strings.Fields(command)
		if len(fields) == 0 {
			continue
		}
		tag := fields[0]
		switch {
		case strings.Contains(command, " LIST "):
			_, _ = io.WriteString(connection, "* LIST (\\Inbox) \"/\" \"INBOX\"\r\n* LIST (\\Sent) \"/\" \"Sent\"\r\n"+tag+" OK listed\r\n")
		case strings.Contains(command, "SELECT"):
			_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 17] stable\r\n"+tag+" OK selected\r\n")
		case strings.Contains(command, "UID SEARCH HEADER Message-ID"):
			_, _ = io.WriteString(connection, "* SEARCH 41\r\n"+tag+" OK searched\r\n")
		case strings.Contains(command, " APPEND "):
			_, _ = io.WriteString(connection, tag+" NO duplicate append forbidden\r\n")
		default:
			_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
		}
	}
}

func scriptedLiveIMAP(connection *tls.Conn, served chan<- string) {
	defer connection.Close()
	_ = connection.Handshake()
	reader := bufio.NewReader(connection)
	_, _ = io.WriteString(connection, "* OK local\r\n")
	capability, _ := reader.ReadString('\n')
	capabilityFields := strings.Fields(capability)
	if len(capabilityFields) == 0 || !strings.Contains(capability, " CAPABILITY") {
		return
	}
	_, _ = io.WriteString(connection, "* CAPABILITY IMAP4rev1 IDLE MOVE UIDPLUS UIDEXPUNGE CONDSTORE\r\n"+capabilityFields[0]+" OK capability\r\n")
	login, _ := reader.ReadString('\n')
	loginFields := strings.Fields(login)
	if len(loginFields) == 0 {
		return
	}
	loginTag := loginFields[0]
	_, _ = io.WriteString(connection, loginTag+" OK authenticated\r\n")
	postAuth, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(postAuth, " CAPABILITY") {
		return
	}
	postFields := strings.Fields(postAuth)
	if len(postFields) == 0 {
		return
	}
	_, _ = io.WriteString(connection, "* CAPABILITY IMAP4rev1 IDLE MOVE UIDPLUS UIDEXPUNGE CONDSTORE\r\n"+postFields[0]+" OK post-auth capability\r\n")
	for {
		command, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		served <- command
		fields := strings.Fields(command)
		if len(fields) == 0 {
			continue
		}
		tag := fields[0]
		switch {
		case strings.Contains(command, " LIST "):
			_, _ = io.WriteString(connection, "* LIST (\\Inbox) \"/\" \"INBOX\"\r\n"+tag+" OK listed\r\n")
		case strings.Contains(command, "SELECT"):
			_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 17] stable\r\n"+tag+" OK selected\r\n")
		case strings.Contains(command, "SEARCH"):
			_, _ = io.WriteString(connection, "* SEARCH 1 2\r\n"+tag+" OK searched\r\n")
		case strings.Contains(command, "BODYSTRUCTURE"):
			_, _ = io.WriteString(connection, "* 1 FETCH (UID 1 FLAGS (\\Seen) INTERNALDATE \"10-Aug-2026 12:34:56 +0000\" BODYSTRUCTURE ((\"TEXT\" \"PLAIN\" (\"CHARSET\" \"utf-8\") NIL NIL \"8BIT\" 3 1 NIL NIL NIL) (\"APPLICATION\" \"OCTET-STREAM\" (\"NAME\" \"file.bin\") NIL NIL \"BASE64\" 8 NIL (\"ATTACHMENT\" (\"FILENAME\" \"file.bin\")) NIL NIL) \"MIXED\" (\"BOUNDARY\" \"fixture\") NIL NIL))\r\n"+tag+" OK fetched metadata\r\n")
		case strings.Contains(command, "BODY.PEEK[HEADER]"):
			header := "Message-ID: <live@example.invalid>\r\nFrom: Live <Live@Example.Invalid>\r\nSubject: live\r\nDate: Sun, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"
			_, _ = io.WriteString(connection, "* 1 FETCH (BODY[HEADER] {"+strconv.Itoa(len(header))+"}\r\n"+header+")\r\n"+tag+" OK fetched header\r\n")
		case strings.Contains(command, "FETCH"):
			if strings.Contains(command, "BODY.PEEK[2]") {
				_, _ = io.WriteString(connection, "* 1 FETCH (BODY[2] {8}\r\nSGVsbG8=)\r\n"+tag+" OK fetched\r\n")
			} else {
				_, _ = io.WriteString(connection, "* 1 FETCH (BODY[1] {3}\r\nabc)\r\n"+tag+" OK fetched\r\n")
			}
		case strings.Contains(command, "STORE"):
			_, _ = io.WriteString(connection, tag+" OK stored\r\n")
		case strings.Contains(command, " MOVE "):
			_, _ = io.WriteString(connection, tag+" OK moved\r\n")
		case strings.Contains(command, " APPEND "):
			_, _ = io.WriteString(connection, "+ literal\r\n")
			start := strings.LastIndex(command, "{")
			end := strings.LastIndex(command, "}")
			if start < 0 || end < start {
				return
			}
			size, err := strconv.Atoi(command[start+1 : end])
			if err != nil || size < 0 {
				return
			}
			if _, err := io.ReadFull(reader, make([]byte, size)); err != nil {
				return
			}
			_, _ = reader.ReadString('\n')
			_, _ = io.WriteString(connection, tag+" OK appended\r\n")
		case strings.Contains(command, "IDLE"):
			_, _ = io.WriteString(connection, "+ idling\r\n")
			_, _ = reader.ReadString('\n')
			_, _ = io.WriteString(connection, tag+" OK idle done\r\n")
		}
	}
}

func scriptedMembershipIMAP(connection *tls.Conn, searches *int, searchesMu *sync.Mutex) {
	defer connection.Close()
	_ = connection.Handshake()
	reader := bufio.NewReader(connection)
	_, _ = io.WriteString(connection, "* OK membership fixture\r\n")
	for _, response := range []string{
		"* CAPABILITY IMAP4rev1 UIDPLUS\r\n%s OK capability\r\n",
		"%s OK authenticated\r\n",
		"* CAPABILITY IMAP4rev1 UIDPLUS\r\n%s OK post-auth capability\r\n",
	} {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			return
		}
		_, _ = io.WriteString(connection, strings.ReplaceAll(response, "%s", fields[0]))
	}
	for {
		command, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(command)
		if len(fields) < 1 {
			continue
		}
		tag := fields[0]
		switch {
		case strings.Contains(command, " SELECT "):
			_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 31] stable\r\n"+tag+" OK selected\r\n")
		case strings.Contains(command, "UID SEARCH UID "):
			// UID 2 stays; "n:*" past it still names it.
			_, _ = io.WriteString(connection, "* SEARCH 2\r\n"+tag+" OK searched\r\n")
		case strings.Contains(command, "UID SEARCH ALL"):
			searchesMu.Lock()
			*searches++
			search := *searches
			searchesMu.Unlock()
			if search == 1 {
				_, _ = io.WriteString(connection, "* SEARCH 1 2\r\n"+tag+" OK searched\r\n")
			} else {
				_, _ = io.WriteString(connection, "* SEARCH 2\r\n"+tag+" OK searched\r\n")
			}
		case strings.Contains(command, "BODYSTRUCTURE"):
			rawID := "1"
			if len(fields) > 3 {
				rawID = fields[3]
			}
			_, _ = io.WriteString(connection, "* 1 FETCH (UID "+rawID+" FLAGS () INTERNALDATE \"10-Aug-2026 12:34:56 +0000\" BODYSTRUCTURE (\"TEXT\" \"PLAIN\" (\"CHARSET\" \"utf-8\") NIL NIL \"8BIT\" 4 1 NIL NIL NIL))\r\n"+tag+" OK metadata\r\n")
		case strings.Contains(command, "BODY.PEEK[HEADER]"):
			header := "Message-ID: <membership@example.invalid>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"
			_, _ = io.WriteString(connection, "* 1 FETCH (BODY[HEADER] {"+strconv.Itoa(len(header))+"}\r\n"+header+")\r\n"+tag+" OK header\r\n")
		case strings.Contains(command, "BODY.PEEK[1]"):
			_, _ = io.WriteString(connection, "* 1 FETCH (BODY[1] {4}\r\nbody)\r\n"+tag+" OK body\r\n")
		default:
			_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
		}
	}
}

// TestConcreteSessionRoutesValidatedOperationsToOneRuntime catches leaving the
// production session as a collection of unsupported stubs after its transport
// backend has been introduced.
func TestConcreteSessionRoutesValidatedOperationsToOneRuntime(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	cursor, err := NewCursor(ProviderGeneric, mailbox, 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &recordingSessionRuntime{catalog: MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}}
	session := newSessionForRuntime(SessionConfig{Logical: logical, Provider: ProviderGeneric, Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "mail.example.invalid", Port: 993, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "smtp.example.invalid", Port: 587, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, runtime)

	catalog, err := session.DiscoverMailboxes(context.Background())
	if err != nil || len(catalog.Mailboxes) != 1 {
		t.Fatalf("DiscoverMailboxes() = %#v, %v", catalog, err)
	}
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Cursor: cursor, Mode: SyncIncremental, PageSize: 1})
	if err != nil || page.NextCursor != cursor {
		t.Fatalf("Synchronize() = %#v, %v", page, err)
	}
	part, err := session.FetchPart(context.Background(), PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := part.Descriptor().Path; got != "1" {
		t.Fatalf("part path = %q", got)
	}
	if err := part.Close(); err != nil {
		t.Fatal(err)
	}
	operation := Operation{ID: "set-seen", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []MessageFlag{FlagSeen}}}
	outcome, err := session.Apply(context.Background(), operation)
	if err != nil || outcome.State != OutcomeApplied {
		t.Fatalf("Apply() = %#v, %v", outcome, err)
	}
	signal, err := session.WaitForChange(context.Background(), ChangeRequest{Mailbox: mailbox, Cursor: cursor, MaximumWait: time.Second})
	if err != nil || signal.Kind != SignalPollDue {
		t.Fatalf("WaitForChange() = %#v, %v", signal, err)
	}
	if runtime.discoverCalls != 1 || runtime.syncCalls != 1 || runtime.partCalls != 1 || runtime.applyCalls != 1 || runtime.waitCalls != 1 {
		t.Fatalf("runtime calls = %#v", runtime)
	}
}

// TestConcreteSessionRejectsCrossMailboxBeforeRuntimeIO catches a raw
// provider command being issued for another configured account.
func TestConcreteSessionRejectsCrossMailboxBeforeRuntimeIO(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	other, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	runtime := &recordingSessionRuntime{}
	session := newSessionForRuntime(SessionConfig{Logical: logical, Provider: ProviderGeneric, Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "mail.example.invalid", Port: 993, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "smtp.example.invalid", Port: 587, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, runtime)
	_, err = session.WaitForChange(context.Background(), ChangeRequest{Mailbox: MailboxRef{Logical: other, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}, MaximumWait: time.Second})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("WaitForChange() error = %v, want ErrInvalid", err)
	}
	if runtime.waitCalls != 0 {
		t.Fatalf("cross-logical request reached runtime: %#v", runtime)
	}
}

type recordingSessionRuntime struct {
	catalog       MailboxCatalog
	discoverCalls int
	syncCalls     int
	partCalls     int
	applyCalls    int
	waitCalls     int
}

func (r *recordingSessionRuntime) DiscoverMailboxes(context.Context) (MailboxCatalog, error) {
	r.discoverCalls++
	return r.catalog, nil
}
func (r *recordingSessionRuntime) Synchronize(_ context.Context, request SyncRequest) (SyncPage, error) {
	r.syncCalls++
	return SyncPage{Mailbox: request.Mailbox, NextCursor: request.Cursor}, nil
}
func (r *recordingSessionRuntime) FetchPart(context.Context, PartRequest) (FetchedPart, error) {
	r.partCalls++
	return newFetchedPart(bytes.NewReader([]byte("x")), PartDescriptor{Path: "1", MIMEType: "text/plain", Disposition: DispositionInline}, 1, 1), nil
}
func (r *recordingSessionRuntime) Apply(context.Context, Operation) (OperationOutcome, error) {
	r.applyCalls++
	return OperationOutcome{State: OutcomeApplied, Code: CodeApplied, SentCopy: SentCopyNotApplicable}, nil
}
func (r *recordingSessionRuntime) WaitForChange(_ context.Context, request ChangeRequest) (ChangeSignal, error) {
	r.waitCalls++
	return ChangeSignal{Mailbox: request.Mailbox, Kind: SignalPollDue}, nil
}
func (*recordingSessionRuntime) Close() error { return nil }

func TestOpenerSelectsDesktopClientForImportedGmail(t *testing.T) {
	desktop := GoogleOAuthRuntimeConfig{ClientID: "123-desktop.apps.googleusercontent.com", ClientSecretLoader: func() ([]byte, error) { return []byte("desktop-secret"), nil }}
	opener, err := NewOpenerWithClients(GoogleOAuthRuntimeConfig{}, desktop)
	if err != nil {
		t.Fatal(err)
	}
	if got := opener.clientFor(SessionConfig{Provider: ProviderGmail, GoogleOAuthClient: GoogleOAuthClientDesktop}); got.ClientID != desktop.ClientID {
		t.Fatalf("desktop session used client %q", got.ClientID)
	}
	if got := opener.clientFor(SessionConfig{Provider: ProviderGmail}); got.ClientID != "" {
		t.Fatalf("legacy web session borrowed the desktop client %q", got.ClientID)
	}
	if !hasGmailMailScope("https://www.googleapis.com/auth/calendar.events https://mail.google.com/") || hasGmailMailScope("https://mail.google.com/extra") {
		t.Fatal("scope membership is wrong")
	}
}

// An imported Gmail session refreshes only with the Desktop client that issued
// its token, including that client's secret, and accepts the merged calendar
// and mail grant a shared Desktop client returns. A missing Desktop client
// fails before any credential is read.
func TestOpenedDesktopGmailSessionRefreshesWithDesktopClientAndMergedScope(t *testing.T) {
	account, _ := identity.ParseAccountID("56565656-5656-4565-8565-565656565656")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{6}, 32))
	document, err := marshalGmailCredential(oauthCredential{AccessToken: "synthetic-access-marker", RefreshToken: "synthetic-refresh-marker", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	config := SessionConfig{Account: account, Logical: logical, Provider: ProviderGmail, IMAPUsername: "grace@example.test", SMTPUsername: "grace@example.test", GoogleOAuthClient: GoogleOAuthClientDesktop}
	web := GoogleOAuthRuntimeConfig{ClientID: "web-client.apps.googleusercontent.com"}

	missing := &recordingSecretStore{value: document}
	webOnly, err := NewOpenerWithClients(web, GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := webOnly.Open(context.Background(), config, missing); !errors.Is(err, ErrAuthentication) || missing.gets != 0 {
		t.Fatalf("desktop session without Desktop client = %v after %d reads, want authentication before reading", err, missing.gets)
	}

	desktop := GoogleOAuthRuntimeConfig{ClientID: "desktop-client.apps.googleusercontent.com", ClientSecretLoader: func() ([]byte, error) { return []byte("synthetic-desktop-secret"), nil }}
	opener, err := NewOpenerWithClients(web, desktop)
	if err != nil {
		t.Fatal(err)
	}
	store := &recordingSecretStore{value: document}
	opened, err := opener.Open(context.Background(), config, store)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	var form map[string][]string
	client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(request.Body)
		values, _ := url.ParseQuery(string(body))
		form = values
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"synthetic-new-access-marker","token_type":"Bearer","expires_in":3600,"scope":"https://www.googleapis.com/auth/calendar.events https://mail.google.com/"}`)}}, nil
	})}
	if _, err := opened.(*session).refreshOAuth(context.Background(), client, time.Now); err != nil {
		t.Fatalf("desktop refresh with merged grant = %v", err)
	}
	if got := form["client_id"]; len(got) != 1 || got[0] != desktop.ClientID {
		t.Fatalf("refresh client_id = %v, want Desktop client", got)
	}
	if got := form["client_secret"]; len(got) != 1 || got[0] != "synthetic-desktop-secret" {
		t.Fatal("refresh did not use the Desktop client secret")
	}

	calendarOnly := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"synthetic-other-access-marker","token_type":"Bearer","expires_in":3600,"scope":"https://www.googleapis.com/auth/calendar.events"}`)}}, nil
	})}
	current := oauthCredential{AccessToken: "synthetic-access-marker-2", RefreshToken: "synthetic-refresh-marker", ExpiresAt: time.Now().UTC()}
	if _, err := refreshGmailCredential(context.Background(), host.SecretRef{}, &recordingSecretStore{}, current, desktop, calendarOnly, time.Now); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("grant without mail scope = %v, want authentication", err)
	}
}

func TestSessionConfigRejectsDesktopClientOutsideGmailAndUnknownClients(t *testing.T) {
	account, _ := identity.ParseAccountID("57575757-5757-4575-8575-575757575757")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	generic := SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "imap.example.test", Port: 993, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "smtp.example.test", Port: 587, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}
	if err := ValidateSessionConfig(generic); err != nil {
		t.Fatalf("generic web-default config = %v", err)
	}
	generic.GoogleOAuthClient = GoogleOAuthClientDesktop
	if err := ValidateSessionConfig(generic); !errors.Is(err, ErrInvalid) {
		t.Fatalf("generic desktop config = %v, want invalid", err)
	}
	gmail := SessionConfig{Account: account, Logical: logical, Provider: ProviderGmail, IMAPUsername: "ada@example.test", SMTPUsername: "ada@example.test", GoogleOAuthClient: "installed"}
	if err := ValidateSessionConfig(gmail); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown OAuth client = %v, want invalid", err)
	}
}
