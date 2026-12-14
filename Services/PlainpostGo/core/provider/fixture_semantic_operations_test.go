package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestTypedSemanticFixtureOperationsDriveRealSession is the semantic half of
// shared provider conformance. Mutating a transcript's final expected client
// line cannot alter any of these method inputs or outputs: this runner opens a
// TLS session and drives Discover/Synchronize/Wait/Apply/FetchPart directly.
func TestTypedSemanticFixtureOperationsDriveRealSession(t *testing.T) {
	document := loadTranscriptFixtureDocument(t, "imap-transcripts.json")
	for _, operation := range document.Operations {
		operation := operation
		t.Run(operation.ID, func(t *testing.T) {
			runSemanticFixtureOperation(t, operation)
		})
	}
}

// TestTypedSemanticFixtureMutationPayloadsDriveRealSession protects the
// otherwise sparse fixed-ID corpus from collapsing its mutation inputs into
// a mark-read convenience path. These actions use the same TLS peer and
// public Apply boundary as the catalog cases, with both flag deltas/modseq
// and Gmail label deltas supplied solely by typed input.
func TestTypedSemanticFixtureMutationPayloadsDriveRealSession(t *testing.T) {
	document := loadTranscriptFixtureDocument(t, "imap-transcripts.json")
	var gmail, generic fixtureSemanticOperation
	for _, operation := range document.Operations {
		switch operation.ID {
		case "gmail-special-use-and-labels":
			gmail = operation
		case "generic-incremental-cursor-page":
			generic = operation
		}
	}
	if gmail.ID == "" || generic.ID == "" {
		t.Fatal("missing typed mutation fixture seeds")
	}
	genericSync, ok := generic.Input.value.(fixtureSemanticSyncIncrementalInput)
	if !ok {
		t.Fatal("generic fixture did not decode as an incremental sync input")
	}
	gmailSync, ok := gmail.Input.value.(fixtureSemanticSyncBaselineInput)
	if !ok {
		t.Fatal("Gmail fixture did not decode as a baseline sync input")
	}
	applied := fixtureSemanticOperationExpected{Result: fixtureSemanticResult{
		Kind: "mutation",
		Mutation: &fixtureSemanticMutation{Outcomes: []fixtureSemanticOperationOutcome{{
			State: "applied", Code: "applied", ProviderReference: "", DestinationRawID: "", SentCopy: "not_applicable",
		}}},
	}}
	modSequence := uint64(7)
	flags := generic
	flags.ID = "typed-conditional-flag-deltas"
	flags.Input = newFixtureSemanticSetFlagsInput(
		genericSync.fixtureSemanticOperationCommon,
		genericSync.Mailbox,
		"1",
		[]string{"flagged"},
		[]string{"seen"},
		&modSequence,
	)
	flags.Expected = applied
	if err := flags.validate(); err != nil {
		t.Fatalf("typed set_flags fixture input = %v", err)
	}
	runSemanticFixtureOperation(t, flags)

	labels := gmail
	labels.ID = "typed-gmail-label-deltas"
	labels.Input = newFixtureSemanticSetLabelsInput(
		gmailSync.fixtureSemanticOperationCommon,
		gmailSync.Mailbox,
		"1",
		[]fixtureSemanticLabel{{ID: "Team", DisplayName: "Team"}},
		[]fixtureSemanticLabel{{ID: "\\Inbox", DisplayName: "\\Inbox"}},
	)
	labels.Expected = applied
	if err := labels.validate(); err != nil {
		t.Fatalf("typed set_labels fixture input = %v", err)
	}
	runSemanticFixtureOperation(t, labels)
}

// TestTypedSMTPFixtureOperationsRequireEveryTranscriptCase is intentionally
// RED until smtp-transcripts.json carries a separate submit stimulus for every
// byte-level transport case.  The operation is the semantic input; its ID is
// only joined to a transcript for transport peer selection.
func TestTypedSMTPFixtureOperationsRequireEveryTranscriptCase(t *testing.T) {
	document := loadSMTPTranscriptFixtureDocument(t)
	if len(document.Operations) != len(document.Cases) {
		t.Fatalf("semantic SMTP operation count = %d, want %d", len(document.Operations), len(document.Cases))
	}
}

// TestTypedSMTPSemanticFixtureOperationsDriveLiveRuntime is the semantic half
// of the SMTP corpus. Each submit input and expected delivery outcome comes
// from the typed operation, while the bound case contributes only fixed
// provider/transport/authentication metadata. It deliberately never replays a
// client command from the byte transcript.
func TestTypedSMTPSemanticFixtureOperationsDriveLiveRuntime(t *testing.T) {
	document := loadSMTPTranscriptFixtureDocument(t)
	caseByID := make(map[string]transcriptFixture, len(document.Cases))
	for _, fixture := range document.Cases {
		caseByID[fixture.ID] = fixture
	}
	for _, operation := range document.Operations {
		operation := operation
		t.Run(operation.ID, func(t *testing.T) {
			binding, err := bindTypedSMTPSemanticOperation(caseByID[operation.ID], operation)
			if err != nil {
				t.Fatal(err)
			}
			runTypedSMTPSemanticOperation(t, binding)
		})
	}
}

// TestTypedSMTPSemanticOperationIgnoresTranscriptFinalClientWire proves the
// SMTP runner cannot become a disguised raw-command test. The mutation is
// passed through the same provider binding, but no byte-script field survives
// in typedSMTPSemanticBinding.
func TestTypedSMTPSemanticOperationIgnoresTranscriptFinalClientWire(t *testing.T) {
	document := loadSMTPTranscriptFixtureDocument(t)
	var fixture transcriptFixture
	var operation fixtureSMTPSemanticOperation
	for _, candidate := range document.Cases {
		if candidate.ID == "final-250-then-quit-drop-is-applied" {
			fixture = candidate
			break
		}
	}
	for _, candidate := range document.Operations {
		if candidate.ID == fixture.ID {
			operation = candidate
			break
		}
	}
	if fixture.ID == "" || operation.ID == "" {
		t.Fatal("missing SMTP anti-circular fixture")
	}
	for index := len(fixture.Script) - 1; index >= 0; index-- {
		if fixture.Script[index].Kind == "wire" && fixture.Script[index].Direction == "client" {
			fixture.Script[index].BytesBase64 = base64.StdEncoding.EncodeToString([]byte("QUIT MUTATED\\r\\n"))
			break
		}
	}
	binding, err := bindTypedSMTPSemanticOperation(fixture, operation)
	if err != nil {
		t.Fatal(err)
	}
	runTypedSMTPSemanticOperation(t, binding)
}

func TestTypedSMTPSemanticExpectedResultMutationFailsWithoutChangingPeerInput(t *testing.T) {
	document := loadSMTPTranscriptFixtureDocument(t)
	var fixture transcriptFixture
	var operation fixtureSMTPSemanticOperation
	for _, candidate := range document.Cases {
		if candidate.ID == "final-250-then-quit-drop-is-applied" {
			fixture = candidate
			break
		}
	}
	for _, candidate := range document.Operations {
		if candidate.ID == fixture.ID {
			operation = candidate
			break
		}
	}
	if fixture.ID == "" || operation.ID == "" {
		t.Fatal("missing SMTP expected-only mutation fixture")
	}
	mutated := operation
	mutated.Expected.Result = fixtureSMTPSemanticResult{Kind: "outcome", Outcome: &fixtureSemanticOperationOutcome{
		State:             "rejected",
		Code:              "provider_rejected",
		ProviderReference: "",
		SentCopy:          "not_applicable",
		DestinationRawID:  "",
	}}
	if !reflect.DeepEqual(mutated.Input, operation.Input) {
		t.Fatal("expected-only mutation changed the SMTP peer input")
	}
	binding, err := bindTypedSMTPSemanticOperation(fixture, operation)
	if err != nil {
		t.Fatal(err)
	}
	actual := runTypedSMTPSemanticResult(t, binding)
	if !reflect.DeepEqual(actual, operation.Expected.Result) {
		t.Fatalf("input-driven SMTP result = %#v, want original %#v", actual, operation.Expected.Result)
	}
	if reflect.DeepEqual(actual, mutated.Expected.Result) {
		t.Fatal("expected-only SMTP result mutation was accepted")
	}
}

// TestTypedSMTPPeerCapabilitiesMutationChangesActualResult pins the other
// side of oracle independence: changing only the peer's negotiated
// capabilities must change what the live client does while the old expected
// result remains fixed. The server is never allowed to infer AUTH from an ID
// or an expected outcome.
func TestTypedSMTPPeerCapabilitiesMutationChangesActualResult(t *testing.T) {
	document := loadSMTPTranscriptFixtureDocument(t)
	var fixture transcriptFixture
	var operation fixtureSMTPSemanticOperation
	for _, candidate := range document.Cases {
		if candidate.ID == "smtputf8-required-but-missing-rejects-before-data" {
			fixture = candidate
			break
		}
	}
	for _, candidate := range document.Operations {
		if candidate.ID == fixture.ID {
			operation = candidate
			break
		}
	}
	if fixture.ID == "" || operation.ID == "" {
		t.Fatal("missing SMTP peer-mutation fixture")
	}
	mutated := operation
	mutated.Input.Capabilities = []string{"STARTTLS", "SMTPUTF8", "AUTH PLAIN"}
	if err := mutated.validate(); err != nil {
		t.Fatalf("mutated typed SMTP peer input = %v", err)
	}
	binding, err := bindTypedSMTPSemanticOperation(fixture, mutated)
	if err != nil {
		t.Fatal(err)
	}
	actual := runTypedSMTPSemanticResult(t, binding)
	if reflect.DeepEqual(actual, operation.Expected.Result) {
		t.Fatal("SMTP capability peer mutation was accepted by unchanged expected result")
	}
}

type typedSMTPSemanticBinding struct {
	Operation      fixtureSMTPSemanticOperation
	Provider       ProviderKind
	Transport      string
	Authentication AuthenticationKind
}

func bindTypedSMTPSemanticOperation(fixture transcriptFixture, operation fixtureSMTPSemanticOperation) (typedSMTPSemanticBinding, error) {
	if fixture.ID == "" || fixture.ID != operation.ID {
		return typedSMTPSemanticBinding{}, ErrInvalid
	}
	provider, err := semanticProvider(operation.Input.Provider)
	if err != nil {
		return typedSMTPSemanticBinding{}, ErrInvalid
	}
	authentication, err := semanticAuthentication(operation.Input.Authentication)
	if err != nil {
		return typedSMTPSemanticBinding{}, ErrInvalid
	}
	if fixture.Provider != operation.Input.Provider || fixture.Transport != operation.Input.Transport || fixture.Authentication != operation.Input.Authentication {
		return typedSMTPSemanticBinding{}, ErrInvalid
	}
	return typedSMTPSemanticBinding{Operation: operation, Provider: provider, Transport: operation.Input.Transport, Authentication: authentication}, nil
}

func runTypedSMTPSemanticOperation(t *testing.T, binding typedSMTPSemanticBinding) {
	t.Helper()
	actual := runTypedSMTPSemanticResult(t, binding)
	if !reflect.DeepEqual(actual, binding.Operation.Expected.Result) {
		actualJSON, _ := json.Marshal(actual)
		expectedJSON, _ := json.Marshal(binding.Operation.Expected.Result)
		t.Fatalf("complete SMTP result = %s, want %s", actualJSON, expectedJSON)
	}
}

// runTypedSMTPSemanticResult drives the live runtime from input and peer
// stimulus alone. The expected result deliberately remains outside this
// function so expected-only mutations cannot affect SMTP behavior.
func runTypedSMTPSemanticResult(t *testing.T, binding typedSMTPSemanticBinding) fixtureSMTPSemanticResult {
	t.Helper()
	operation := binding.Operation
	message, err := base64.StdEncoding.DecodeString(operation.Input.MessageBase64)
	if err != nil {
		t.Fatal(err)
	}
	certificate, roots := localCertificate(t, "localhost", "smtp.gmail.com", "smtp.mail.me.com", "imap.mail.me.com")
	smtpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer smtpListener.Close()
	account, _ := identity.ParseAccountID("76767676-7676-4676-8676-767676767676")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x76}, 32))
	config, secret := typedSMTPSemanticSessionConfig(binding, account, logical, uint16(smtpListener.Addr().(*net.TCPAddr).Port))
	var refreshState *typedSMTPAuthRefreshState
	store := &recordingSecretStore{value: secret}
	if binding.Provider == ProviderGmail && operation.Input.AuthRejections == 1 {
		persisted := make(chan struct{})
		refreshState = &typedSMTPAuthRefreshState{persisted: persisted}
		store.onPut = func() { close(persisted) }
		previousOAuth := runtimeOAuthHTTPClient
		runtimeOAuthHTTPClient = &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.String() != gmailTokenURL {
				return nil, fmt.Errorf("unexpected OAuth endpoint")
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"semantic-replacement-token","refresh_token":"semantic-rotated-refresh-token","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`)}}, nil
		})}
		t.Cleanup(func() { runtimeOAuthHTTPClient = previousOAuth })
	}
	peer := typedSMTPSemanticPeer{
		binding:     binding,
		certificate: certificate,
		message:     message,
		cancelPhase: make(chan struct{}, 1),
		refresh:     refreshState,
	}
	attempts := 1 + int(operation.Input.AuthRejections)
	smtpDone := make(chan error, attempts)
	go func() {
		for attempt := 0; attempt < attempts; attempt++ {
			connection, acceptErr := smtpListener.Accept()
			if acceptErr != nil {
				smtpDone <- acceptErr
				return
			}
			smtpDone <- peer.serve(connection)
		}
	}()

	var imapListener net.Listener
	var imapDone chan error
	if binding.Provider == ProviderICloud && operation.Input.Scenario == "accepted" {
		listener, listenErr := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
		if listenErr != nil {
			t.Fatal(listenErr)
		}
		imapListener = listener
		defer imapListener.Close()
		imapDone = make(chan error, 1)
		go func() {
			connection, acceptErr := imapListener.Accept()
			if acceptErr != nil {
				imapDone <- acceptErr
				return
			}
			imapDone <- serveTypedSMTPSentIMAP(connection.(*tls.Conn), operation.Input.SentBehavior, operation.Input.MessageID, message)
		}()
	}

	previousTLS, previousDial := runtimeTLSConfig, runtimeDialContext
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	runtimeDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		switch address {
		case "smtp.gmail.com:587", "smtp.mail.me.com:587":
			return (&net.Dialer{}).DialContext(ctx, network, smtpListener.Addr().String())
		case "imap.mail.me.com:993":
			if imapListener == nil {
				return nil, fmt.Errorf("unexpected iCloud IMAP connection")
			}
			return (&net.Dialer{}).DialContext(ctx, network, imapListener.Addr().String())
		default:
			return previousDial(ctx, network, address)
		}
	}
	t.Cleanup(func() { runtimeTLSConfig, runtimeDialContext = previousTLS, previousDial })

	if binding.Provider == ProviderGmail {
		t.Setenv("PLAINPOST_GOOGLE_OAUTH_CLIENT_ID", "semantic-client-id.apps.example.invalid")
	}
	opened, err := openProviderTestSession(context.Background(), config, store)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	contextForApply := context.Background()
	cancel := func() {}
	if operation.Input.Cancellation != "none" {
		var applyCancel context.CancelFunc
		contextForApply, applyCancel = context.WithCancel(context.Background())
		cancel = applyCancel
		go func() {
			<-peer.cancelPhase
			applyCancel()
		}()
	}
	outcome, applyErr := opened.Apply(contextForApply, Operation{
		ID:   operation.ID,
		Kind: OperationSubmit,
		Submit: &SubmitOperation{
			EnvelopeFrom: operation.Input.EnvelopeFrom,
			Recipients:   append([]string(nil), operation.Input.Recipients...),
			Message:      message,
			MessageID:    operation.Input.MessageID,
		},
	})
	cancel()
	actual := typedSMTPSemanticResult(outcome, applyErr)
	if operation.Input.Cancellation == "before_data" && !errors.Is(applyErr, context.Canceled) {
		t.Fatalf("pre-DATA cancellation lost identity: Apply(submit) = %v", applyErr)
	}
	if err := opened.Close(); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < attempts; attempt++ {
		awaitTypedSMTPSemanticPeer(t, "SMTP", smtpDone)
	}
	if refreshState != nil && store.puts != 1 {
		t.Fatalf("Gmail auth rejection persisted %d replacements, want one", store.puts)
	}
	if imapDone != nil {
		awaitTypedSMTPSemanticPeer(t, "IMAP Sent", imapDone)
	}
	return actual
}

func typedSMTPSemanticSessionConfig(binding typedSMTPSemanticBinding, account identity.AccountID, logical identity.LogicalMailboxID, smtpPort uint16) (SessionConfig, []byte) {
	switch binding.Provider {
	case ProviderGmail:
		return SessionConfig{Account: account, Logical: logical, Provider: ProviderGmail, IMAPUsername: "user@example.invalid", SMTPUsername: "user@example.invalid"}, []byte(`{"schemaVersion":1,"provider":"gmail","tokenType":"Bearer","accessToken":"semantic-access-token","refreshToken":"semantic-refresh-token","expiresAt":"2030-01-02T03:04:05Z","scopes":["https://mail.google.com/"]}`)
	case ProviderICloud:
		return SessionConfig{Account: account, Logical: logical, Provider: ProviderICloud, IMAPUsername: "user@example.invalid", SMTPUsername: "user@example.invalid"}, []byte("semantic-password")
	default:
		return SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: binding.Authentication, IMAP: Endpoint{Host: "localhost", Port: 993, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: smtpPort, Security: TransportSTARTTLS}, SentPolicy: SentDisabled, Overrides: MailboxOverrides{TrashID: "Trash"}}}, []byte("semantic-password")
	}
}

func typedSMTPSemanticResult(outcome OperationOutcome, err error) fixtureSMTPSemanticResult {
	if err != nil {
		return fixtureSMTPSemanticResult{Kind: "error", Error: semanticErrorResult(err).Error}
	}
	return fixtureSMTPSemanticResult{Kind: "outcome", Outcome: &semanticOutcomes([]OperationOutcome{outcome})[0]}
}

func awaitTypedSMTPSemanticPeer(t *testing.T, name string, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s semantic peer = %v", name, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("%s semantic peer did not finish", name)
	}
}

// typedSMTPSemanticPeer is deliberately a fresh protocol peer, not a relaxed
// transcript replayer. Its behavior is selected solely from the independently
// typed scenario, and it verifies the actual liveRuntime submit envelope,
// authentication phase, and DATA source.
type typedSMTPSemanticPeer struct {
	binding     typedSMTPSemanticBinding
	certificate tls.Certificate
	message     []byte
	cancelPhase chan struct{}
	refresh     *typedSMTPAuthRefreshState
}

type typedSMTPAuthRefreshState struct {
	mu        sync.Mutex
	attempts  int
	persisted <-chan struct{}
}

func (state *typedSMTPAuthRefreshState) next() int {
	state.mu.Lock()
	defer state.mu.Unlock()
	attempt := state.attempts
	state.attempts++
	return attempt
}

func (peer typedSMTPSemanticPeer) serve(connection net.Conn) error {
	defer connection.Close()
	if peer.binding.Operation.Input.Scenario == "oversized_response" {
		_, err := io.WriteString(connection, "220 "+strings.Repeat("x", 64<<10)+"\r\n")
		return err
	}
	reader := bufio.NewReader(connection)
	if _, err := io.WriteString(connection, "220 typed semantic fixture\r\n"); err != nil {
		return err
	}
	if err := expectTypedSMTPLine(reader, "EHLO plainpost.local"); err != nil {
		return err
	}
	if _, err := io.WriteString(connection, typedSMTPCapabilityResponse(peer.binding.Operation.Input.Capabilities)); err != nil {
		return err
	}
	if err := expectTypedSMTPLine(reader, "STARTTLS"); err != nil {
		return err
	}
	if _, err := io.WriteString(connection, "220 begin TLS\r\n"); err != nil {
		return err
	}
	secured := tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{peer.certificate}, MinVersion: tls.VersionTLS12})
	if err := secured.Handshake(); err != nil {
		return err
	}
	reader = bufio.NewReader(secured)
	if err := expectTypedSMTPLine(reader, "EHLO plainpost.local"); err != nil {
		return err
	}
	if _, err := io.WriteString(secured, typedSMTPCapabilityResponse(peer.binding.Operation.Input.Capabilities)); err != nil {
		return err
	}
	attempt := 0
	wantToken := ""
	if peer.refresh != nil {
		attempt = peer.refresh.next()
		if attempt == 0 {
			wantToken = "semantic-access-token"
		} else {
			wantToken = "semantic-replacement-token"
			select {
			case <-peer.refresh.persisted:
			default:
				return fmt.Errorf("Gmail replacement used before SecretStore.Put")
			}
		}
	}
	if err := expectTypedSMTPAuthentication(reader, peer.binding.Authentication, wantToken); err != nil {
		return err
	}
	if peer.refresh != nil && attempt == 0 {
		_, err := io.WriteString(secured, "535 rejected\r\n")
		return err
	}
	if _, err := io.WriteString(secured, "235 authenticated\r\n"); err != nil {
		return err
	}
	if peer.binding.Operation.Input.Scenario == "pre_data_unavailable" {
		return nil
	}
	// The client refuses only a message that needs UTF-8 (envelope or raw
	// header bytes) when the server lacks SMTPUTF8; an ASCII message, such as
	// an RFC 2047-encoded subject on Purelymail, gets a plain MAIL FROM.
	if typedSMTPRequiresUTF8(peer.binding.Operation.Input) && !typedSMTPCapabilityContains(peer.binding.Operation.Input.Capabilities, "SMTPUTF8") {
		return typedSMTPRespondQuit(reader, secured)
	}
	if err := peer.serveEnvelope(reader, secured); err != nil {
		return err
	}
	return nil
}

func typedSMTPAuthName(authentication AuthenticationKind) string {
	if authentication == AuthenticationOAuthBearer {
		return "XOAUTH2"
	}
	return "PLAIN"
}

func typedSMTPCapabilityResponse(capabilities []string) string {
	lines := append([]string{"local"}, capabilities...)
	var response strings.Builder
	for index, capability := range lines {
		separator := "-"
		if index == len(lines)-1 {
			separator = " "
		}
		response.WriteString("250")
		response.WriteString(separator)
		response.WriteString(capability)
		response.WriteString("\r\n")
	}
	return response.String()
}

func typedSMTPCapabilityContains(capabilities []string, want string) bool {
	for _, capability := range capabilities {
		if capability == want {
			return true
		}
	}
	return false
}

func expectTypedSMTPLine(reader *bufio.Reader, want string) error {
	line, err := reader.ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimSpace(line) != want {
		return fmt.Errorf("SMTP line = %q, want %q", line, want)
	}
	return nil
}

func expectTypedSMTPAuthentication(reader *bufio.Reader, authentication AuthenticationKind, wantToken string) error {
	line, err := reader.ReadString('\n')
	if err != nil {
		return err
	}
	want := "AUTH PLAIN "
	if authentication == AuthenticationOAuthBearer {
		want = "AUTH XOAUTH2 "
	}
	if !strings.HasPrefix(strings.TrimSpace(line), want) {
		return fmt.Errorf("SMTP authentication = %q, want %q", line, want)
	}
	if wantToken != "" {
		parts := strings.Fields(line)
		if len(parts) != 3 {
			return fmt.Errorf("SMTP OAuth authentication shape = %q", line)
		}
		payload, decodeErr := base64.StdEncoding.DecodeString(parts[2])
		if decodeErr != nil || !strings.Contains(string(payload), "auth=Bearer "+wantToken+"\x01") {
			return fmt.Errorf("SMTP OAuth authentication did not use current token")
		}
	}
	return nil
}

func (peer typedSMTPSemanticPeer) serveEnvelope(reader *bufio.Reader, secured net.Conn) error {
	operation := peer.binding.Operation
	mailFrom := "MAIL FROM:<" + operation.Input.EnvelopeFrom + ">"
	if typedSMTPRequiresUTF8(operation.Input) {
		mailFrom += " SMTPUTF8"
	}
	if err := expectTypedSMTPLine(reader, mailFrom); err != nil {
		return err
	}
	if _, err := io.WriteString(secured, "250 sender\r\n"); err != nil {
		return err
	}
	for index, recipient := range operation.Input.Recipients {
		if err := expectTypedSMTPLine(reader, "RCPT TO:<"+recipient+">"); err != nil {
			return err
		}
		if operation.Input.Scenario == "recipient_rejected" && index == len(operation.Input.Recipients)-1 {
			if _, err := io.WriteString(secured, "550 recipient rejected\r\n"); err != nil {
				return err
			}
			if err := expectTypedSMTPLine(reader, "RSET"); err != nil {
				return err
			}
			if _, err := io.WriteString(secured, "250 reset\r\n"); err != nil {
				return err
			}
			return typedSMTPRespondQuit(reader, secured)
		}
		if _, err := io.WriteString(secured, "250 recipient\r\n"); err != nil {
			return err
		}
	}
	if err := expectTypedSMTPLine(reader, "DATA"); err != nil {
		return err
	}
	switch operation.Input.Scenario {
	case "cancel_before_data":
		peer.cancelPhase <- struct{}{}
		_, _ = reader.ReadString('\n')
		return nil
	case "disconnect_after_354":
		_, err := io.WriteString(secured, "354 send data\r\n")
		return err
	case "disconnect_while_writing_data":
		if _, err := io.WriteString(secured, "354 send data\r\n"); err != nil {
			return err
		}
		_, _ = reader.ReadByte()
		return nil
	case "cancel_after_data":
		if _, err := io.WriteString(secured, "354 send data\r\n"); err != nil {
			return err
		}
		if _, err := reader.ReadByte(); err != nil {
			return err
		}
		peer.cancelPhase <- struct{}{}
		return nil
	}
	if _, err := io.WriteString(secured, "354 send data\r\n"); err != nil {
		return err
	}
	data, err := readTypedSMTPData(reader)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, append(append([]byte(nil), peer.message...), '\r', '\n')) {
		return fmt.Errorf("SMTP DATA = %q, want typed operation source", data)
	}
	switch operation.Input.Scenario {
	case "disconnect_before_final_reply":
		return nil
	case "final_451":
		if _, err := io.WriteString(secured, "451 temporary final rejection\r\n"); err != nil {
			return err
		}
		return typedSMTPRespondQuit(reader, secured)
	case "final_550":
		if _, err := io.WriteString(secured, "550 final rejection\r\n"); err != nil {
			return err
		}
		return typedSMTPRespondQuit(reader, secured)
	case "accepted_quit_drop":
		if _, err := io.WriteString(secured, "250 accepted\r\n"); err != nil {
			return err
		}
		_, _ = reader.ReadString('\n')
		return nil
	default:
		if _, err := io.WriteString(secured, "250 accepted\r\n"); err != nil {
			return err
		}
		return typedSMTPRespondQuit(reader, secured)
	}
}

func typedSMTPRequiresUTF8(input fixtureSMTPSemanticOperationInput) bool {
	message, err := base64.StdEncoding.DecodeString(input.MessageBase64)
	if err != nil {
		return false
	}
	header := message
	if index := bytes.Index(message, []byte("\r\n\r\n")); index >= 0 {
		header = message[:index]
	}
	values := append([]string{input.EnvelopeFrom}, input.Recipients...)
	values = append(values, string(header))
	for _, value := range values {
		for index := range value {
			if value[index] > 0x7f {
				return true
			}
		}
	}
	return false
}

func readTypedSMTPData(reader *bufio.Reader) ([]byte, error) {
	var data []byte
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if line == ".\r\n" {
			return data, nil
		}
		data = append(data, line...)
	}
}

func typedSMTPRespondQuit(reader *bufio.Reader, secured net.Conn) error {
	if err := expectTypedSMTPLine(reader, "QUIT"); err != nil {
		return err
	}
	_, err := io.WriteString(secured, "221 bye\r\n")
	return err
}

// serveTypedSMTPSentIMAP is only required by the iCloud fixed profile. It
// exposes a single special-use Sent mailbox, proves Message-ID reconciliation
// precedes APPEND, and selects the post-acceptance Sent-copy result from the
// typed operation rather than from any SMTP transcript command.
func serveTypedSMTPSentIMAP(connection *tls.Conn, behavior, messageID string, message []byte) error {
	defer connection.Close()
	if err := connection.Handshake(); err != nil {
		return err
	}
	reader := bufio.NewReader(connection)
	if _, err := io.WriteString(connection, "* OK typed Sent fixture\r\n"); err != nil {
		return err
	}
	if err := typedIMAPRespond(reader, connection, "* CAPABILITY IMAP4rev1 AUTH=PLAIN UIDPLUS\r\n"); err != nil {
		return err
	}
	auth, err := reader.ReadString('\n')
	if err != nil {
		return err
	}
	authFields := strings.Fields(auth)
	if len(authFields) == 0 || !strings.Contains(auth, " LOGIN ") {
		return fmt.Errorf("IMAP Sent authentication = %q", auth)
	}
	if _, err := io.WriteString(connection, authFields[0]+" OK authenticated\r\n"); err != nil {
		return err
	}
	if err := typedIMAPRespond(reader, connection, "* CAPABILITY IMAP4rev1 AUTH=PLAIN UIDPLUS\r\n"); err != nil {
		return err
	}
	for {
		command, err := reader.ReadString('\n')
		if err != nil {
			return nil
		}
		fields := strings.Fields(command)
		if len(fields) == 0 {
			return fmt.Errorf("empty IMAP Sent command")
		}
		tag := fields[0]
		switch {
		case strings.Contains(command, " LIST "):
			if _, err := io.WriteString(connection, "* LIST (\\Sent) \"/\" \"Sent\"\r\n"+tag+" OK listed\r\n"); err != nil {
				return err
			}
		case strings.Contains(command, " SELECT "):
			if _, err := io.WriteString(connection, "* OK [UIDVALIDITY 17] stable\r\n"+tag+" OK selected\r\n"); err != nil {
				return err
			}
		case strings.Contains(command, "UID SEARCH HEADER Message-ID"):
			if !strings.Contains(command, imapwire.Quote(messageID)) {
				return fmt.Errorf("IMAP Sent searched %q, want %q", command, messageID)
			}
			if _, err := io.WriteString(connection, "* SEARCH \r\n"+tag+" OK searched\r\n"); err != nil {
				return err
			}
		case strings.Contains(command, " APPEND "):
			if err := typedIMAPAppend(reader, connection, tag, command, behavior, message); err != nil {
				return err
			}
			if behavior == "append_unavailable" {
				return nil
			}
		default:
			return fmt.Errorf("unexpected IMAP Sent command %q", command)
		}
	}
}

func typedIMAPRespond(reader *bufio.Reader, connection net.Conn, untagged string) error {
	command, err := reader.ReadString('\n')
	if err != nil {
		return err
	}
	fields := strings.Fields(command)
	if len(fields) == 0 || !strings.Contains(command, " CAPABILITY") {
		return fmt.Errorf("IMAP capability = %q", command)
	}
	_, err = io.WriteString(connection, untagged+fields[0]+" OK capability\r\n")
	return err
}

func typedIMAPAppend(reader *bufio.Reader, connection net.Conn, tag, command, behavior string, message []byte) error {
	start, end := strings.LastIndex(command, "{"), strings.LastIndex(command, "}")
	if start < 0 || end <= start {
		return fmt.Errorf("invalid IMAP APPEND literal %q", command)
	}
	size, err := strconv.Atoi(command[start+1 : end])
	if err != nil || size != len(message) {
		return fmt.Errorf("IMAP APPEND literal size = %d, want %d", size, len(message))
	}
	if _, err := io.WriteString(connection, "+ literal\r\n"); err != nil {
		return err
	}
	actual := make([]byte, size)
	if _, err := io.ReadFull(reader, actual); err != nil {
		return err
	}
	if _, err := reader.ReadString('\n'); err != nil {
		return err
	}
	if !bytes.Equal(actual, message) {
		return fmt.Errorf("IMAP APPEND source differs from typed submit")
	}
	switch behavior {
	case "append_success":
		_, err = io.WriteString(connection, tag+" OK [APPENDUID 17 1001] appended\r\n")
	case "append_rejected":
		_, err = io.WriteString(connection, tag+" NO append rejected\r\n")
	case "append_unavailable":
		return nil
	default:
		return fmt.Errorf("unknown typed Sent behavior %q", behavior)
	}
	return err
}

// TestTypedSemanticOperationIgnoresTranscriptFinalClientWire is the
// anti-circularity regression. The legacy byte transcript is deliberately
// corrupted at its final client action; the independently supplied sync input
// still drives the public session and reaches the same frozen output.
func TestTypedSemanticOperationIgnoresTranscriptFinalClientWire(t *testing.T) {
	document := loadTranscriptFixtureDocument(t, "imap-transcripts.json")
	var transcript transcriptFixture
	var operation fixtureSemanticOperation
	for _, candidate := range document.Cases {
		if candidate.ID == "generic-incremental-cursor-page" {
			transcript = candidate
			break
		}
	}
	for _, candidate := range document.Operations {
		if candidate.ID == transcript.ID {
			operation = candidate
			break
		}
	}
	if transcript.ID == "" || operation.ID == "" {
		t.Fatal("missing generic incremental transcript")
	}
	for index := len(transcript.Script) - 1; index >= 0; index-- {
		if transcript.Script[index].Kind == "wire" && transcript.Script[index].Direction == "client" {
			transcript.Script[index].BytesBase64 = base64.StdEncoding.EncodeToString([]byte("A9999 NOOP\r\n"))
			break
		}
	}
	runSemanticFixtureOperation(t, operation)
}

// TestTypedSemanticOperationPeerBehaviorDoesNotDependOnCaseID protects the
// crucial oracle boundary: a stable case ID is only a join key.  The peer
// advertises no safe move capability in its typed input, so renaming the case
// cannot turn the public Move call into an applied operation.
func TestTypedSemanticOperationPeerBehaviorDoesNotDependOnCaseID(t *testing.T) {
	document := loadTranscriptFixtureDocument(t, "imap-transcripts.json")
	var operation fixtureSemanticOperation
	for _, candidate := range document.Operations {
		if candidate.ID == "move-without-safe-expunge-is-unsupported" {
			operation = candidate
			break
		}
	}
	if operation.ID == "" {
		t.Fatal("missing input-only peer fixture")
	}
	operation.ID = "input-only-peer-stimulus"
	runSemanticFixtureOperation(t, operation)
}

func TestTypedSemanticExpectedResultMutationFailsWithoutChangingPeerInput(t *testing.T) {
	document := loadTranscriptFixtureDocument(t, "imap-transcripts.json")
	var operation fixtureSemanticOperation
	for _, candidate := range document.Operations {
		if candidate.ID == "generic-incremental-cursor-page" {
			operation = candidate
			break
		}
	}
	if operation.ID == "" {
		t.Fatal("missing incremental semantic operation")
	}
	mutated := operation
	mutated.Expected.Result = fixtureSemanticResult{Kind: "error", Error: &fixtureSemanticError{Tag: string(TagUnavailable), Retry: string(RetrySafe)}}
	if !reflect.DeepEqual(mutated.Input, operation.Input) {
		t.Fatal("expected-only mutation changed the IMAP peer input")
	}
	actual := runSemanticIncrementalResult(t, operation)
	if err := semanticResultMismatchError(actual, operation.Expected.Result); err != nil {
		t.Fatalf("input-driven semantic operation no longer matches its original result: %v", err)
	}
	if err := semanticResultMismatchError(actual, mutated.Expected.Result); err == nil {
		t.Fatal("expected-only semantic result mutation was accepted")
	}
}

// runSemanticIncrementalResult deliberately takes only the typed stimulus;
// the expected fixture is not consulted until the caller compares the fully
// observed page. It makes expected-only oracle mutations a behavioral proof,
// rather than a comparison of two fixture literals.
func runSemanticIncrementalResult(t *testing.T, fixture fixtureSemanticOperation) fixtureSemanticResult {
	t.Helper()
	input, ok := fixture.Input.value.(fixtureSemanticSyncIncrementalInput)
	if !ok {
		t.Fatalf("%s is not an incremental sync input", fixture.ID)
	}
	common := input.common()
	opened, mailbox, closeSession := openSemanticFixtureSession(t, fixture)
	defer closeSession()
	page, err := opened.Synchronize(context.Background(), SyncRequest{
		Mailbox:  mailbox,
		Mode:     SyncIncremental,
		Cursor:   ProviderCursor(input.Cursor),
		PageSize: input.PageSize,
	})
	if err != nil {
		return semanticErrorResult(err)
	}
	return fixtureSemanticResult{Kind: "page", Page: semanticPageResult(t, ProviderKind(common.Provider), page)}
}

func runSemanticFixtureOperation(t *testing.T, fixture fixtureSemanticOperation) {
	t.Helper()
	common := fixture.Input.common()
	switch common.Peer.Security {
	case "cleartext_nonloopback":
		runSemanticCleartextRejection(t, fixture)
		return
	case "invalid_certificate":
		runSemanticCertificateRejection(t, fixture)
		return
	}
	if common.Peer.Security != "verified" {
		t.Fatalf("unknown semantic security stimulus %q", common.Peer.Security)
	}
	if common.Peer.CatalogBehavior == "oversized" && common.Peer.MetadataBehavior == "oversized_gmail_labels_literal" {
		runSemanticCombinedOversizedBoundaries(t, fixture)
		return
	}
	options := semanticIMAPOptionsFor(fixture)
	opened, mailbox, closeSession := openSemanticFixtureSessionWithOptions(t, fixture, options)
	defer closeSession()
	switch input := fixture.Input.value.(type) {
	case fixtureSemanticDiscoverInput:
		catalog, err := opened.DiscoverMailboxes(context.Background())
		if err != nil {
			assertSemanticResult(t, semanticErrorResult(err), fixture.Expected.Result)
			return
		}
		assertSemanticResult(t, fixtureSemanticResult{Kind: "catalog", Catalog: semanticCatalogResult(catalog)}, fixture.Expected.Result)
	case fixtureSemanticSyncBaselineInput:
		runSemanticSyncResult(t, opened, mailbox, ProviderKind(common.Provider), fixture.Expected.Result, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: input.PageSize})
	case fixtureSemanticSyncIncrementalInput:
		runSemanticSyncResult(t, opened, mailbox, ProviderKind(common.Provider), fixture.Expected.Result, SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: ProviderCursor(input.Cursor), PageSize: input.PageSize})
	case fixtureSemanticSyncReconcileInput:
		runSemanticSyncResult(t, opened, mailbox, ProviderKind(common.Provider), fixture.Expected.Result, SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: ProviderCursor(input.Cursor), PageSize: input.PageSize, Membership: membershipOf(input.KnownRawIDs)})
	case fixtureSemanticFetchPartInput:
		if _, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: input.PageSize}); err != nil {
			t.Fatal(err)
		}
		ref := ProviderMessageRef{Mailbox: mailbox, RawID: input.RawID}
		part, err := opened.FetchPart(context.Background(), PartRequest{Ref: ref, Path: input.Path})
		if err != nil {
			assertSemanticResult(t, semanticErrorResult(err), fixture.Expected.Result)
			return
		}
		actual, readErr := semanticPartResult(part, ref)
		if readErr != nil {
			t.Fatal(readErr)
		}
		assertSemanticResult(t, fixtureSemanticResult{Kind: "part", Part: actual}, fixture.Expected.Result)
	case fixtureSemanticSetFlagsInput:
		ref := ProviderMessageRef{Mailbox: mailbox, RawID: input.RawID}
		outcome, err := opened.Apply(context.Background(), Operation{ID: fixture.ID, Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{Ref: ref, Add: semanticFixtureFlags(input.AddFlags), Remove: semanticFixtureFlags(input.RemoveFlags), ExpectedModSequence: input.ExpectedModSequence}})
		assertSemanticMutationResult(t, []OperationOutcome{outcome}, err, fixture.Expected.Result)
	case fixtureSemanticSetLabelsInput:
		ref := ProviderMessageRef{Mailbox: mailbox, RawID: input.RawID}
		outcome, err := opened.Apply(context.Background(), Operation{ID: fixture.ID, Kind: OperationSetLabels, SetLabels: &SetLabelsOperation{Ref: ref, Add: semanticFixtureLabels(input.AddLabels), Remove: semanticFixtureLabels(input.RemoveLabels)}})
		assertSemanticMutationResult(t, []OperationOutcome{outcome}, err, fixture.Expected.Result)
	case fixtureSemanticMoveInput:
		ref := ProviderMessageRef{Mailbox: mailbox, RawID: input.RawID}
		destination := MailboxRef{Logical: mailbox.Logical, Provider: mail.ProviderMailbox{ID: input.Destination, Epoch: 1}, ExpectedUIDValidity: mailbox.ExpectedUIDValidity}
		// The shared fixtures' Gmail moves are archives (from INBOX a move to All Mail, which drops the Inbox label).
		archive := input.Provider == "gmail"
		outcome, err := opened.Apply(context.Background(), Operation{ID: fixture.ID, Kind: OperationMove, Move: &MoveOperation{Ref: ref, Destination: destination, Archive: archive, Duplicates: input.DuplicateRawIDs}})
		options.mutations.assertActedOnEveryCopy(t, outcome, err, input.RawID, input.DuplicateRawIDs)
		assertSemanticMutationResult(t, []OperationOutcome{outcome}, err, fixture.Expected.Result)
	case fixtureSemanticDeleteInput:
		ref := ProviderMessageRef{Mailbox: mailbox, RawID: input.RawID}
		outcome, err := opened.Apply(context.Background(), Operation{ID: fixture.ID, Kind: OperationDelete, Delete: &DeleteOperation{Ref: ref, Duplicates: input.DuplicateRawIDs}})
		options.mutations.assertActedOnEveryCopy(t, outcome, err, input.RawID, input.DuplicateRawIDs)
		assertSemanticMutationResult(t, []OperationOutcome{outcome}, err, fixture.Expected.Result)
	case fixtureSemanticAppendInput:
		message := semanticFixtureMessage(input.MessageID)
		provider, providerErr := semanticProvider(common.Provider)
		if providerErr != nil {
			t.Fatal(providerErr)
		}
		destinationID := ""
		if input.Destination != nil {
			destinationID = *input.Destination
		}
		destination, err := semanticAppendDestination(context.Background(), opened, provider, mailbox, destinationID)
		if err != nil {
			t.Fatal(err)
		}
		purpose := AppendDraft
		if input.AppendPurpose == "sent_copy" {
			purpose = AppendSentCopy
		}
		outcomes := make([]OperationOutcome, 0, input.AppendAttempts)
		for attempt := uint8(0); attempt < input.AppendAttempts; attempt++ {
			outcome, applyErr := opened.Apply(context.Background(), Operation{ID: fixture.ID + "-" + strconv.Itoa(int(attempt)+1), Kind: OperationAppend, Append: &AppendOperation{Destination: destination, Flags: semanticFixtureFlags(input.Flags), Message: message, MessageID: input.MessageID, Purpose: purpose}})
			if applyErr != nil {
				assertSemanticResult(t, semanticErrorResult(applyErr), fixture.Expected.Result)
				return
			}
			outcomes = append(outcomes, outcome)
		}
		assertSemanticResult(t, fixtureSemanticResult{Kind: "mutation", Mutation: &fixtureSemanticMutation{Outcomes: semanticOutcomes(outcomes)}}, fixture.Expected.Result)
	case fixtureSemanticWaitInput:
		provider, providerErr := semanticProvider(common.Provider)
		if providerErr != nil {
			t.Fatal(providerErr)
		}
		cursor, err := NewCursor(provider, mailbox, common.Peer.UIDValidity, 1)
		if err != nil {
			t.Fatal(err)
		}
		maximumWait := time.Duration(input.MaximumWaitMilliseconds) * time.Millisecond
		if common.Peer.IdleBehavior == "renew" {
			proveSemanticIDLERenewal(t, opened, ChangeRequest{Mailbox: mailbox, Cursor: cursor, MaximumWait: 30 * time.Second})
		}
		signal, err := opened.WaitForChange(context.Background(), ChangeRequest{Mailbox: mailbox, Cursor: cursor, MaximumWait: maximumWait})
		if err != nil {
			assertSemanticResult(t, semanticErrorResult(err), fixture.Expected.Result)
			return
		}
		assertSemanticResult(t, fixtureSemanticResult{Kind: "wait", Wait: semanticWaitResult(signal)}, fixture.Expected.Result)
	default:
		t.Fatalf("unknown semantic operation %q", fixture.Input.action())
	}
}

func runSemanticSyncResult(t *testing.T, opened ProviderSession, mailbox MailboxRef, provider ProviderKind, expected fixtureSemanticResult, request SyncRequest) {
	t.Helper()
	page, err := opened.Synchronize(context.Background(), request)
	if err != nil {
		assertSemanticResult(t, semanticErrorResult(err), expected)
		return
	}
	assertSemanticResult(t, fixtureSemanticResult{Kind: "page", Page: semanticPageResult(t, provider, page)}, expected)
}

// runSemanticCombinedOversizedBoundaries keeps the two independently bounded
// wire failures observable. A single session cannot prove both because the
// oversized LIST line correctly terminates the catalog path before Gmail
// metadata is requested, so each real public entrypoint receives the same
// named peer stimulus with only the other response disabled.
func runSemanticCombinedOversizedBoundaries(t *testing.T, fixture fixtureSemanticOperation) {
	t.Helper()
	input, ok := fixture.Input.value.(fixtureSemanticSyncBaselineInput)
	if !ok {
		t.Fatalf("%s combined oversized fixture is not a baseline sync", fixture.ID)
	}
	common := input.common()
	if common.Provider != string(ProviderGmail) {
		t.Fatalf("%s combined oversized fixture provider = %q, want gmail", fixture.ID, common.Provider)
	}

	t.Run("catalog-response-line", func(t *testing.T) {
		options := semanticIMAPOptionsFor(fixture)
		options.oversizedList = true
		options.oversizedLabelsLiteral = false
		opened, _, closeSession := openSemanticFixtureSessionWithOptions(t, fixture, options)
		defer closeSession()
		_, err := opened.DiscoverMailboxes(context.Background())
		if !errors.Is(err, ErrResourceLimit) {
			t.Fatalf("DiscoverMailboxes() = %v, want resource limit from oversized LIST response line", err)
		}
		assertSemanticResult(t, semanticErrorResult(err), fixture.Expected.Result)
	})

	t.Run("gmail-labels-literal", func(t *testing.T) {
		options := semanticIMAPOptionsFor(fixture)
		options.oversizedList = false
		options.oversizedLabelsLiteral = true
		opened, mailbox, closeSession := openSemanticFixtureSessionWithOptions(t, fixture, options)
		defer closeSession()
		page, err := opened.Synchronize(context.Background(), SyncRequest{
			Mailbox:  mailbox,
			Mode:     SyncBaseline,
			PageSize: input.PageSize,
		})
		// The literal is past the wire bound on both the full and the minimal
		// metadata fetch, so no part of the message can be kept. It is
		// skipped with its reason and the page goes on: one message's labels
		// never stop the mailbox.
		if err != nil || len(page.Changes) == 0 {
			t.Fatalf("Synchronize() = %#v, %v; want each message skipped with resource_limit", page, err)
		}
		for _, change := range page.Changes {
			if change.Kind != ChangeSkipped || change.SkipTag != TagResourceLimit || change.Message != nil {
				t.Fatalf("change = %#v, want a resource_limit skip without content", change)
			}
		}
	})
}

func semanticAppendDestination(ctx context.Context, opened ProviderSession, provider ProviderKind, fallback MailboxRef, input string) (MailboxRef, error) {
	if provider != ProviderICloud {
		if input == "" {
			return fallback, nil
		}
		return MailboxRef{Logical: fallback.Logical, Provider: mail.ProviderMailbox{ID: input, Epoch: 1}, ExpectedUIDValidity: fallback.ExpectedUIDValidity}, nil
	}
	catalog, err := opened.DiscoverMailboxes(ctx)
	if err != nil {
		return MailboxRef{}, err
	}
	for _, row := range catalog.Mailboxes {
		if row.Selectable && row.SpecialUse == SpecialUseSent {
			return MailboxRef{Logical: fallback.Logical, Provider: mail.ProviderMailbox{ID: row.ID, Epoch: 1}, ExpectedUIDValidity: fallback.ExpectedUIDValidity}, nil
		}
	}
	return MailboxRef{}, NewError(TagNotFound, RetryNever, 0, nil)
}

func openSemanticFixtureSession(t *testing.T, fixture fixtureSemanticOperation) (ProviderSession, MailboxRef, func()) {
	return openSemanticFixtureSessionWithOptions(t, fixture, semanticIMAPOptionsFor(fixture))
}

func openSemanticFixtureSessionWithOptions(t *testing.T, fixture fixtureSemanticOperation, options semanticIMAPOptions) (ProviderSession, MailboxRef, func()) {
	t.Helper()
	common := fixture.Input.common()
	provider, err := semanticProvider(common.Provider)
	if err != nil {
		t.Fatal(err)
	}
	authentication, err := semanticAuthentication(common.Authentication)
	if err != nil {
		t.Fatal(err)
	}
	certificate, roots := localCertificate(t, "localhost", "imap.gmail.com", "imap.mail.me.com")
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	previousTLS, previousDial := runtimeTLSConfig, runtimeDialContext
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	runtimeDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		switch address {
		case "imap.gmail.com:993", "imap.mail.me.com:993":
			return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
		default:
			return previousDial(ctx, network, address)
		}
	}
	t.Cleanup(func() { runtimeTLSConfig, runtimeDialContext = previousTLS, previousDial })
	account, _ := identity.ParseAccountID("73737373-7373-4373-8373-737373737373")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x73}, 32))
	config, secret := semanticSessionConfig(provider, authentication, account, logical, uint16(listener.Addr().(*net.TCPAddr).Port))
	store := &recordingSecretStore{value: secret}
	if common.Peer.OAuthBehavior == "refresh_before_connect" {
		persisted := make(chan struct{})
		options.oauthToken = "semantic-replacement-token"
		options.oauthPersisted = persisted
		secret = []byte(`{"schemaVersion":1,"provider":"gmail","tokenType":"Bearer","accessToken":"semantic-expired-token","refreshToken":"semantic-refresh-token","expiresAt":"2000-01-02T03:04:05Z","scopes":["https://mail.google.com/"]}`)
		store = &recordingSecretStore{value: secret, onPut: func() { close(persisted) }}
		previousOAuth := runtimeOAuthHTTPClient
		runtimeOAuthHTTPClient = &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.String() != gmailTokenURL {
				return nil, fmt.Errorf("unexpected OAuth endpoint")
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"semantic-replacement-token","refresh_token":"semantic-rotated-refresh-token","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`)}}, nil
		})}
		t.Cleanup(func() { runtimeOAuthHTTPClient = previousOAuth })
	}
	if common.Peer.IdleBehavior == "renew" {
		options.idleProbe = &semanticIDLEProbe{renewed: make(chan struct{})}
		activeSemanticIDLEProbe = options.idleProbe
		previousRenewal := runtimeIDLERenewal
		t.Cleanup(func() { runtimeIDLERenewal, activeSemanticIDLEProbe = previousRenewal, nil })
	}
	if provider == ProviderGmail {
		t.Setenv("PLAINPOST_GOOGLE_OAUTH_CLIENT_ID", "semantic-client-id.apps.example.invalid")
	}
	// Complete the immutable peer stimulus before accepting a connection. The
	// server goroutine reads this value concurrently with the client handshake,
	// so starting it earlier made the OAuth/IDLE fields race under `-race`.
	go func(peer semanticIMAPOptions) {
		for {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go scriptedSemanticFixtureIMAP(connection.(*tls.Conn), peer)
		}
	}(options)
	opened, err := openProviderTestSession(context.Background(), config, store)
	if err != nil {
		_ = listener.Close()
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: fixtureSemanticInputMailbox(fixture.Input.value), Epoch: 1}, ExpectedUIDValidity: common.Peer.UIDValidity}
	return opened, mailbox, func() {
		_ = opened.Close()
		_ = listener.Close()
		if common.Peer.OAuthBehavior == "refresh_before_connect" && store.puts != 1 {
			t.Errorf("Gmail IMAP refresh persisted %d replacements, want one", store.puts)
		}
		if common.Peer.IdleBehavior == "renew" {
			select {
			case <-options.idleProbe.renewed:
			default:
				t.Errorf("IDLE was not renewed: leases = %d", options.idleProbe.leases.Load())
			}
		}
	}
}

// semanticIDLEProbe is what the fixture server saw of a renewing wait.
type semanticIDLEProbe struct {
	leases      atomic.Int32
	renewed     chan struct{}
	renewedOnce sync.Once
}

// activeSemanticIDLEProbe reaches the renewing fixture's server, as
// runtimeIDLERenewal reaches its client; these tests do not run in parallel.
var activeSemanticIDLEProbe *semanticIDLEProbe

// proveSemanticIDLERenewal runs a wait until the fixture server has seen one
// connection renew its IDLE, then ends it. The lease is the only short timer,
// and a lease that ends inside the IDLE handshake closes the socket by design
// (Client.bounded), so that wait shows no renewal and proves nothing: it repeats
// with a lease twice as long, which takes care of any load. A runtime that never
// renews fails here, once a minute has gone by.
func proveSemanticIDLERenewal(t *testing.T, opened ProviderSession, request ChangeRequest) {
	t.Helper()
	probe := activeSemanticIDLEProbe
	deadline := time.Now().Add(time.Minute)
	var lastErr error
	for renewal := time.Millisecond; time.Now().Before(deadline); renewal *= 2 {
		runtimeIDLERenewal = renewal
		ctx, cancel := context.WithCancel(context.Background())
		stop := make(chan struct{})
		go func() {
			select {
			case <-probe.renewed:
				cancel()
			case <-stop:
			}
		}()
		_, lastErr = opened.WaitForChange(ctx, request)
		close(stop)
		cancel()
		select {
		case <-probe.renewed:
			return
		default:
		}
	}
	t.Fatalf("IDLE was not renewed: leases = %d, last wait error = %v", probe.leases.Load(), lastErr)
}

func semanticSessionConfig(provider ProviderKind, authentication AuthenticationKind, account identity.AccountID, logical identity.LogicalMailboxID, port uint16) (SessionConfig, []byte) {
	switch provider {
	case ProviderGmail:
		return SessionConfig{Account: account, Logical: logical, Provider: ProviderGmail, IMAPUsername: "user@example.invalid", SMTPUsername: "user@example.invalid"}, []byte(`{"schemaVersion":1,"provider":"gmail","tokenType":"Bearer","accessToken":"semantic-access-token","refreshToken":"semantic-refresh-token","expiresAt":"2030-01-02T03:04:05Z","scopes":["https://mail.google.com/"]}`)
	case ProviderICloud:
		return SessionConfig{Account: account, Logical: logical, Provider: ProviderICloud, IMAPUsername: "user@example.invalid", SMTPUsername: "user@example.invalid"}, []byte("semantic-password")
	default:
		return SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: authentication, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled, Overrides: MailboxOverrides{TrashID: "Trash"}}}, []byte("semantic-password")
	}
}

type semanticIMAPOptions struct {
	capabilities           []string
	mailboxes              []fixtureSemanticMailbox
	uidValidity            uint32
	idleBehavior           string
	appendResponses        []string
	disconnectFetch        bool
	oversizedList          bool
	oversizedLabelsLiteral bool
	oauthToken             string
	oauthPersisted         <-chan struct{}
	idleProbe              *semanticIDLEProbe
	mutations              *semanticMutationProbe
	// strayExpunge answers every flags read with an untagged EXPUNGE of
	// another message (sequence 3) before its tagged OK, as a server may while
	// another client expunges.
	strayExpunge bool
}

// semanticMutationProbe is every UID set the fixture server saw a mutating UID
// command (STORE, MOVE, COPY, EXPUNGE) name.
type semanticMutationProbe struct {
	mu   sync.Mutex
	sets []string
}

func (probe *semanticMutationProbe) record(command string) {
	if probe == nil {
		return
	}
	fields := strings.Fields(command)
	for index := 0; index+2 < len(fields); index++ {
		if !strings.EqualFold(fields[index], "UID") {
			continue
		}
		switch strings.ToUpper(fields[index+1]) {
		case "STORE", "MOVE", "COPY", "EXPUNGE":
			probe.mu.Lock()
			probe.sets = append(probe.sets, fields[index+2])
			probe.mu.Unlock()
			return
		}
	}
}

// assertActedOnEveryCopy holds an applied move or delete to every copy of the
// message: each mutating command names rawID and all its duplicates, nothing
// else (imap-transcripts `generic-duplicate-uids-*-every-copy`).
func (probe *semanticMutationProbe) assertActedOnEveryCopy(t *testing.T, outcome OperationOutcome, err error, rawID string, duplicates []string) {
	t.Helper()
	if err != nil || outcome.State != OutcomeApplied {
		return
	}
	probe.mu.Lock()
	sets := append([]string(nil), probe.sets...)
	probe.mu.Unlock()
	want := append([]string{rawID}, duplicates...)
	sort.Strings(want)
	if len(sets) == 0 {
		t.Fatalf("applied mutation sent no UID command")
	}
	for _, set := range sets {
		got := strings.Split(set, ",")
		sort.Strings(got)
		if !slices.Equal(got, want) {
			t.Fatalf("mutation UID set %q, want every copy %v", set, want)
		}
	}
}

func semanticIMAPOptionsFor(fixture fixtureSemanticOperation) semanticIMAPOptions {
	peer := fixture.Input.common().Peer
	return semanticIMAPOptions{
		capabilities:           append([]string(nil), peer.Capabilities...),
		mailboxes:              append([]fixtureSemanticMailbox(nil), peer.Mailboxes...),
		uidValidity:            peer.UIDValidity,
		idleBehavior:           peer.IdleBehavior,
		appendResponses:        append([]string(nil), peer.AppendResponses...),
		disconnectFetch:        peer.Disconnect == "metadata",
		oversizedList:          peer.CatalogBehavior == "oversized",
		oversizedLabelsLiteral: peer.MetadataBehavior == "oversized_gmail_labels_literal",
		strayExpunge:           peer.MetadataBehavior == "stray_expunge",
		mutations:              &semanticMutationProbe{},
	}
}

func fixtureSemanticInputMailbox(input fixtureSemanticActionInput) string {
	switch input := input.(type) {
	case fixtureSemanticSyncBaselineInput:
		return input.Mailbox
	case fixtureSemanticSyncIncrementalInput:
		return input.Mailbox
	case fixtureSemanticSyncReconcileInput:
		return input.Mailbox
	case fixtureSemanticWaitInput:
		return input.Mailbox
	case fixtureSemanticSetFlagsInput:
		return input.Mailbox
	case fixtureSemanticSetLabelsInput:
		return input.Mailbox
	case fixtureSemanticMoveInput:
		return input.Mailbox
	case fixtureSemanticDeleteInput:
		return input.Mailbox
	case fixtureSemanticAppendInput:
		return input.Mailbox
	case fixtureSemanticFetchPartInput:
		return input.Mailbox
	default:
		return ""
	}
}

func scriptedSemanticFixtureIMAP(connection *tls.Conn, options semanticIMAPOptions) {
	defer connection.Close()
	if connection.Handshake() != nil {
		return
	}
	reader := bufio.NewReader(connection)
	idleEnded := false // a lease on this connection has ended with a clean DONE
	if _, err := io.WriteString(connection, "* OK semantic fixture\r\n"); err != nil {
		return
	}
	capability, err := reader.ReadString('\n')
	if err != nil {
		return
	}
	capabilityFields := strings.Fields(capability)
	if len(capabilityFields) == 0 || !strings.Contains(capability, " CAPABILITY") {
		return
	}
	capabilities := strings.Join(options.capabilities, " ")
	if _, err := io.WriteString(connection, "* CAPABILITY "+capabilities+"\r\n"+capabilityFields[0]+" OK capability\r\n"); err != nil {
		return
	}
	auth, err := reader.ReadString('\n')
	if err != nil {
		return
	}
	authFields := strings.Fields(auth)
	if len(authFields) == 0 || (!strings.Contains(auth, " LOGIN ") && !strings.Contains(auth, " AUTHENTICATE XOAUTH2 ")) {
		return
	}
	if options.oauthPersisted != nil {
		select {
		case <-options.oauthPersisted:
		default:
			return
		}
	}
	if options.oauthToken != "" {
		payload, decodeErr := base64.StdEncoding.DecodeString(authFields[len(authFields)-1])
		if decodeErr != nil || !strings.Contains(string(payload), "auth=Bearer "+options.oauthToken+"\x01") {
			return
		}
	}
	if _, err := io.WriteString(connection, authFields[0]+" OK authenticated\r\n"); err != nil {
		return
	}
	postAuth, err := reader.ReadString('\n')
	if err != nil {
		return
	}
	postFields := strings.Fields(postAuth)
	if len(postFields) == 0 || !strings.Contains(postAuth, " CAPABILITY") {
		return
	}
	if _, err := io.WriteString(connection, "* CAPABILITY "+capabilities+"\r\n"+postFields[0]+" OK post-auth capability\r\n"); err != nil {
		return
	}
	for {
		command, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(command)
		if len(fields) == 0 {
			continue
		}
		tag := fields[0]
		switch {
		case strings.Contains(command, " LIST "):
			if options.oversizedList {
				_, _ = io.WriteString(connection, "* LIST () \"/\" \""+strings.Repeat("x", 64<<10)+"\"\r\n"+tag+" OK listed\r\n")
				continue
			}
			rows := ""
			for _, mailbox := range options.mailboxes {
				attributes := semanticIMAPMailboxAttributes(mailbox)
				rows += "* LIST (" + attributes + ") \"/\" " + imapwire.Quote(mailbox.ID) + "\r\n"
			}
			_, _ = io.WriteString(connection, rows+tag+" OK listed\r\n")
		case strings.Contains(command, " SELECT "):
			_, _ = io.WriteString(connection, "* OK [UIDVALIDITY "+strconv.FormatUint(uint64(options.uidValidity), 10)+"] stable\r\n"+tag+" OK selected\r\n")
		case strings.Contains(command, "UID SEARCH ALL"):
			// The semantic mailbox holds UIDs 1 to 3, all the same message.
			_, _ = io.WriteString(connection, "* SEARCH 1 2 3\r\n"+tag+" OK searched\r\n")
		case strings.Contains(command, "UID SEARCH UID "):
			_, _ = io.WriteString(connection, "* SEARCH "+semanticUIDsFrom(command)+"\r\n"+tag+" OK searched\r\n")
		case strings.Contains(command, "BODYSTRUCTURE") || options.oversizedLabelsLiteral && strings.Contains(command, "X-GM-LABELS"):
			if options.disconnectFetch {
				return
			}
			if options.oversizedLabelsLiteral && strings.Contains(command, "X-GM-MSGID") {
				// The named shared case must cross the real Gmail metadata path:
				// an X-GM-LABELS literal is deliberately one byte beyond the
				// wire aggregate cap, so Command observes ErrResourceLimit before
				// a parser can manufacture labels from fixture output.
				const oversizedLiteralBytes = (8 << 20) + 1
				prefix := "* 1 FETCH (UID 1 FLAGS (\\Seen) INTERNALDATE \"10-Aug-2026 12:34:56 +0000\" X-GM-MSGID 111 X-GM-THRID 222 X-GM-LABELS ({" + strconv.Itoa(oversizedLiteralBytes) + "}\r\n"
				_, _ = io.WriteString(connection, prefix)
				_, _ = io.WriteString(connection, strings.Repeat("L", oversizedLiteralBytes))
				_, _ = io.WriteString(connection, ") BODYSTRUCTURE NIL)\r\n"+tag+" OK fetched metadata\r\n")
				continue
			}
			uid := semanticRequestedUID(command)
			metadata := "* 1 FETCH (UID " + uid + " FLAGS (\\Seen) INTERNALDATE \"10-Aug-2026 12:34:56 +0000\" BODYSTRUCTURE ((\"TEXT\" \"PLAIN\" (\"CHARSET\" \"utf-8\") NIL NIL \"8BIT\" 3 1 NIL NIL NIL) (\"APPLICATION\" \"OCTET-STREAM\" (\"NAME\" \"file.bin\") NIL NIL \"BASE64\" 8 NIL (\"ATTACHMENT\" (\"FILENAME\" \"file.bin\")) NIL NIL) \"MIXED\" (\"BOUNDARY\" \"fixture\") NIL NIL))\r\n"
			if strings.Contains(command, "X-GM-MSGID") {
				metadata = "* 1 FETCH (UID " + uid + " FLAGS (\\Seen) INTERNALDATE \"10-Aug-2026 12:34:56 +0000\" X-GM-MSGID 111 X-GM-THRID 222 X-GM-LABELS (\\Inbox Work) BODYSTRUCTURE ((\"TEXT\" \"PLAIN\" (\"CHARSET\" \"utf-8\") NIL NIL \"8BIT\" 3 1 NIL NIL NIL) (\"APPLICATION\" \"OCTET-STREAM\" (\"NAME\" \"file.bin\") NIL NIL \"BASE64\" 8 NIL (\"ATTACHMENT\" (\"FILENAME\" \"file.bin\")) NIL NIL) \"MIXED\" (\"BOUNDARY\" \"fixture\") NIL NIL))\r\n"
			}
			if options.strayExpunge {
				metadata += "* 3 EXPUNGE\r\n"
			}
			_, _ = io.WriteString(connection, metadata+tag+" OK fetched metadata\r\n")
		case strings.Contains(command, "BODY.PEEK[HEADER]"):
			// From is the first field, as in the Swift peer: the header literal's first field is the sender (the
			// apps' iOS parser once missed it, 2026-10-08).
			header := "From: Semantic <Live@Example.Invalid>\r\nMessage-ID: <semantic@example.invalid>\r\nSubject: semantic\r\nDate: Sun, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"
			_, _ = io.WriteString(connection, "* 1 FETCH (BODY[HEADER] {"+strconv.Itoa(len(header))+"}\r\n"+header+")\r\n"+tag+" OK fetched header\r\n")
		case strings.Contains(command, "(UID X-GM-LABELS)"):
			// A Gmail archive's read-back: the moved message is no longer in the source.
			_, _ = io.WriteString(connection, tag+" OK fetched\r\n")
		case strings.Contains(command, "UID FETCH") && strings.Contains(command, "(FLAGS)"):
			stray := ""
			if options.strayExpunge {
				stray = "* 3 EXPUNGE\r\n"
			}
			_, _ = io.WriteString(connection, "* 1 FETCH (FLAGS (\\Seen))\r\n"+stray+tag+" OK fetched flags\r\n")
		case strings.Contains(command, "FETCH"):
			if strings.Contains(command, "BODY.PEEK[2]") {
				_, _ = io.WriteString(connection, "* 1 FETCH (BODY[2] {8}\r\nSGVsbG8=)\r\n"+tag+" OK fetched\r\n")
			} else {
				_, _ = io.WriteString(connection, "* 1 FETCH (BODY[1] {3}\r\nabc)\r\n"+tag+" OK fetched\r\n")
			}
		case strings.Contains(command, " STORE ") || strings.Contains(command, " MOVE ") || strings.Contains(command, " COPY ") || strings.Contains(command, " EXPUNGE "):
			options.mutations.record(command)
			_, _ = io.WriteString(connection, tag+" OK applied\r\n")
		case strings.Contains(command, " APPEND "):
			_, _ = io.WriteString(connection, "+ literal\r\n")
			start, end := strings.LastIndex(command, "{"), strings.LastIndex(command, "}")
			if start < 0 || end <= start {
				return
			}
			size, err := strconv.Atoi(command[start+1 : end])
			if err != nil || size < 0 {
				return
			}
			if _, err := io.ReadFull(reader, make([]byte, size)); err != nil {
				return
			}
			if _, err := reader.ReadString('\n'); err != nil {
				return
			}
			response := "append_uid"
			if len(options.appendResponses) > 0 {
				response = options.appendResponses[0]
				options.appendResponses = options.appendResponses[1:]
			}
			if response == "append_uid" {
				_, _ = io.WriteString(connection, tag+" OK [APPENDUID "+strconv.FormatUint(uint64(options.uidValidity), 10)+" 1001] appended\r\n")
			} else {
				_, _ = io.WriteString(connection, tag+" OK appended\r\n")
			}
		case strings.Contains(command, " IDLE"):
			if options.idleProbe != nil {
				options.idleProbe.leases.Add(1)
				// A second IDLE after a clean DONE on one connection is the
				// renewal; nothing about it depends on how long anything took.
				if idleEnded {
					options.idleProbe.renewedOnce.Do(func() { close(options.idleProbe.renewed) })
				}
			}
			_, _ = io.WriteString(connection, "+ idling\r\n")
			if options.idleBehavior == "changed" {
				_, _ = io.WriteString(connection, "* 2 EXISTS\r\n")
			}
			if _, err := reader.ReadString('\n'); err != nil {
				return
			}
			idleEnded = true
			_, _ = io.WriteString(connection, tag+" OK idle complete\r\n")
		case strings.Contains(command, " STATUS "):
			_, _ = io.WriteString(connection, "* STATUS \"INBOX\" (UIDNEXT 3 MESSAGES 2)\r\n"+tag+" OK status\r\n")
		default:
			_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
		}
	}
}

// semanticRequestedUID is the UID a per-message FETCH names; a FETCH of a
// set is answered for UID 1, so the rest are fetched on their own.
func semanticRequestedUID(command string) string {
	fields := strings.Fields(command)
	for index := 0; index+2 < len(fields); index++ {
		if strings.EqualFold(fields[index], "UID") && strings.EqualFold(fields[index+1], "FETCH") {
			if _, err := strconv.ParseUint(fields[index+2], 10, 32); err == nil {
				return fields[index+2]
			}
		}
	}
	return "1"
}

// semanticUIDsFrom answers "UID SEARCH UID n:*" over UIDs 1 to 3; "*" is the
// highest UID, so n past it still names UID 3.
func semanticUIDsFrom(command string) string {
	_, criteria, _ := strings.Cut(command, "UID SEARCH UID ")
	low, _, _ := strings.Cut(strings.TrimSpace(criteria), ":")
	first, err := strconv.ParseUint(low, 10, 32)
	if err != nil || first > 3 {
		return "3"
	}
	var uids []string
	for uid := first; uid <= 3; uid++ {
		uids = append(uids, strconv.FormatUint(uid, 10))
	}
	return strings.Join(uids, " ")
}

func semanticIMAPMailboxAttributes(mailbox fixtureSemanticMailbox) string {
	attributes := make([]string, 0, 2)
	if !mailbox.Selectable {
		attributes = append(attributes, `\Noselect`)
	}
	switch SpecialUse(mailbox.SpecialUse) {
	case SpecialUseInbox:
		attributes = append(attributes, `\Inbox`)
	case SpecialUseSent:
		attributes = append(attributes, `\Sent`)
	case SpecialUseDrafts:
		attributes = append(attributes, `\Drafts`)
	case SpecialUseTrash:
		attributes = append(attributes, `\Trash`)
	case SpecialUseJunk:
		attributes = append(attributes, `\Junk`)
	case SpecialUseArchive:
		attributes = append(attributes, `\Archive`)
	case SpecialUseAll:
		attributes = append(attributes, `\All`)
	}
	return strings.Join(attributes, " ")
}

func semanticFixtureFlags(values []string) []MessageFlag {
	result := make([]MessageFlag, 0, len(values))
	for _, value := range values {
		result = append(result, MessageFlag(value))
	}
	return result
}

func semanticFixtureLabels(values []fixtureSemanticLabel) []ProviderLabel {
	result := make([]ProviderLabel, 0, len(values))
	for _, value := range values {
		result = append(result, ProviderLabel{ID: value.ID, DisplayName: value.DisplayName})
	}
	return result
}

func semanticFixtureMessage(messageID string) []byte {
	if messageID == "" {
		messageID = "<semantic@example.invalid>"
	}
	return []byte("Message-ID: " + messageID + "\r\nSubject: semantic\r\n\r\nbody")
}

func assertSemanticResult(t *testing.T, actual, expected fixtureSemanticResult) {
	t.Helper()
	if err := semanticResultMismatchError(actual, expected); err != nil {
		actualJSON, _ := json.Marshal(actual)
		expectedJSON, _ := json.Marshal(expected)
		t.Fatalf("%v: complete semantic result = %s, want %s", err, actualJSON, expectedJSON)
	}
}

func semanticResultMismatchError(actual, expected fixtureSemanticResult) error {
	if !reflect.DeepEqual(actual, expected) {
		return fmt.Errorf("complete semantic result differs")
	}
	return nil
}

func assertSemanticMutationResult(t *testing.T, outcomes []OperationOutcome, err error, expected fixtureSemanticResult) {
	t.Helper()
	if err != nil {
		assertSemanticResult(t, semanticErrorResult(err), expected)
		return
	}
	assertSemanticResult(t, fixtureSemanticResult{Kind: "mutation", Mutation: &fixtureSemanticMutation{Outcomes: semanticOutcomes(outcomes)}}, expected)
}

func semanticCatalogResult(catalog MailboxCatalog) *fixtureSemanticCatalog {
	mailboxes := make([]fixtureSemanticMailbox, 0, len(catalog.Mailboxes))
	for _, mailbox := range catalog.Mailboxes {
		mailboxes = append(mailboxes, fixtureSemanticMailbox{
			ID:          mailbox.ID,
			DisplayName: mailbox.DisplayName,
			Selectable:  mailbox.Selectable,
			SpecialUse:  string(mailbox.SpecialUse),
		})
	}
	return &fixtureSemanticCatalog{Mailboxes: mailboxes}
}

func semanticPageResult(t *testing.T, provider ProviderKind, page SyncPage) *fixtureSemanticPage {
	t.Helper()
	changes := make([]fixtureSemanticChange, 0, len(page.Changes))
	for _, change := range page.Changes {
		changes = append(changes, semanticChangeResult(change))
	}
	result := &fixtureSemanticPage{
		Mailbox:             semanticMailboxRef(page.Mailbox),
		Changes:             changes,
		HasMore:             page.HasMore,
		ObservedUIDValidity: page.ObservedUIDValidity,
		EpochReset:          page.EpochReset,
	}
	if page.NextCursor != "" {
		checkpoint, validity, err := parseCursorCheckpoint(page.NextCursor, provider, page.Mailbox)
		if err != nil {
			t.Fatalf("returned cursor is not self-describing: %v", err)
		}
		result.NextCursor = &fixtureSemanticCursor{
			Provider:    string(provider),
			MailboxID:   page.Mailbox.Provider.ID,
			Epoch:       page.Mailbox.Provider.Epoch,
			UIDValidity: validity,
			// lastUID is the highest UID read; scanUID how far the sweep in
			// progress has got (up from the bottom on a first sync, down from
			// the newest mail after it).
			LastUID: checkpoint.highestRead(),
			ScanUID: checkpoint.ScanUID,
		}
	}
	return result
}

func semanticChangeResult(change ProviderMessageChange) fixtureSemanticChange {
	result := fixtureSemanticChange{Kind: string(change.Kind), Ref: semanticMessageRef(change.Ref)}
	if change.Message != nil {
		result.Message = semanticMessageResult(*change.Message)
	}
	return result
}

func semanticMailboxRef(mailbox MailboxRef) fixtureSemanticMailboxRef {
	return fixtureSemanticMailboxRef{ID: mailbox.Provider.ID, Epoch: mailbox.Provider.Epoch}
}

func semanticMessageRef(ref ProviderMessageRef) fixtureSemanticMessageRef {
	return fixtureSemanticMessageRef{Mailbox: semanticMailboxRef(ref.Mailbox), RawID: ref.RawID}
}

func semanticMessageResult(message NormalizedMessage) *fixtureSemanticMessage {
	result := &fixtureSemanticMessage{
		RFCMessageID:     message.RFCMessageID,
		ProviderStableID: message.ProviderStableID,
		ProviderThreadID: message.ProviderThreadID,
		InReplyTo:        semanticStrings(message.InReplyTo),
		References:       semanticStrings(message.References),
		From:             semanticAddresses(message.From),
		ReplyTo:          semanticAddresses(message.ReplyTo),
		To:               semanticAddresses(message.To),
		CC:               semanticAddresses(message.CC),
		BCC:              semanticAddresses(message.BCC),
		Subject:          message.Subject,
		ReceivedAt:       message.ReceivedAt.UTC().Format(time.RFC3339Nano),
		Flags:            semanticFlags(message.Flags),
		Labels:           semanticLabels(message.Labels),
		TextBody:         fixtureSemanticBody{State: string(message.TextBody.State), Value: message.TextBody.Value},
		HTMLBody:         fixtureSemanticBody{State: string(message.HTMLBody.State), Value: message.HTMLBody.Value},
		Parts:            semanticPartDescriptors(message.Parts),
	}
	if message.Sender != nil {
		result.Sender = &fixtureSemanticAddress{DisplayName: message.Sender.DisplayName, Mailbox: message.Sender.Mailbox}
	}
	if message.SentAt != nil {
		value := message.SentAt.UTC().Format(time.RFC3339Nano)
		result.SentAt = &value
	}
	return result
}

func semanticAddresses(values []Address) []fixtureSemanticAddress {
	result := make([]fixtureSemanticAddress, 0, len(values))
	for _, value := range values {
		result = append(result, fixtureSemanticAddress{DisplayName: value.DisplayName, Mailbox: value.Mailbox})
	}
	return result
}

func semanticStrings(values []string) []string {
	result := make([]string, len(values))
	copy(result, values)
	return result
}

func semanticFlags(values []MessageFlag) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, string(value))
	}
	return result
}

func semanticLabels(values []ProviderLabel) []fixtureSemanticLabel {
	result := make([]fixtureSemanticLabel, 0, len(values))
	for _, value := range values {
		result = append(result, fixtureSemanticLabel{ID: value.ID, DisplayName: value.DisplayName})
	}
	return result
}

func semanticPartDescriptors(values []PartDescriptor) []fixtureSemanticPartDescriptor {
	result := make([]fixtureSemanticPartDescriptor, 0, len(values))
	for _, value := range values {
		result = append(result, fixtureSemanticPartDescriptor{
			Path:         value.Path,
			Filename:     value.Filename,
			MIMEType:     value.MIMEType,
			Disposition:  string(value.Disposition),
			ContentID:    value.ContentID,
			DeclaredSize: value.DeclaredSize,
		})
	}
	return result
}

func semanticPartResult(part FetchedPart, ref ProviderMessageRef) (*fixtureSemanticPart, error) {
	descriptor := part.Descriptor()
	value, readErr := io.ReadAll(part)
	closeErr := part.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	digest, complete := part.SHA256()
	return &fixtureSemanticPart{
		Ref:         semanticMessageRef(ref),
		Descriptor:  semanticPartDescriptors([]PartDescriptor{descriptor})[0],
		BytesBase64: base64.StdEncoding.EncodeToString(value),
		BytesRead:   part.BytesRead(),
		SHA256:      hex.EncodeToString(digest[:]),
		Complete:    complete,
	}, nil
}

func semanticWaitResult(signal ChangeSignal) *fixtureSemanticWait {
	return &fixtureSemanticWait{Mailbox: semanticMailboxRef(signal.Mailbox), Kind: string(signal.Kind)}
}

func semanticOutcomes(outcomes []OperationOutcome) []fixtureSemanticOperationOutcome {
	result := make([]fixtureSemanticOperationOutcome, 0, len(outcomes))
	for _, outcome := range outcomes {
		result = append(result, fixtureSemanticOperationOutcome{
			State:             string(outcome.State),
			Code:              string(outcome.Code),
			ProviderReference: outcome.ProviderReference,
			DestinationRawID:  outcome.DestinationRawID,
			SentCopy:          string(outcome.SentCopy),
		})
	}
	return result
}

func semanticErrorResult(err error) fixtureSemanticResult {
	result := fixtureSemanticResult{Kind: "error", Error: &fixtureSemanticError{Tag: string(TagUnavailable), Retry: string(RetrySafe)}}
	var providerErr *ProviderError
	if errors.As(err, &providerErr) {
		result.Error.Tag = string(providerErr.Tag)
		result.Error.Retry = string(providerErr.Retry)
	}
	if errors.Is(err, context.Canceled) {
		result.Error.Cause = "context_canceled"
	} else if errors.Is(err, context.DeadlineExceeded) {
		result.Error.Cause = "deadline_exceeded"
	}
	return result
}

func runSemanticCleartextRejection(t *testing.T, fixture fixtureSemanticOperation) {
	t.Helper()
	account, _ := identity.ParseAccountID("74747474-7474-4474-8474-747474747474")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x74}, 32))
	config := SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "mail.example.invalid", Port: 143, Security: TransportSecurity("plaintext")}, SMTP: Endpoint{Host: "smtp.example.invalid", Port: 587, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}
	opened, err := openProviderTestSession(context.Background(), config, &recordingSecretStore{value: []byte("semantic-password")})
	if opened != nil {
		_ = opened.Close()
	}
	if err == nil {
		t.Fatal("cleartext nonloopback Open unexpectedly succeeded")
	}
	assertSemanticResult(t, semanticErrorResult(err), fixture.Expected.Result)
}

func runSemanticCertificateRejection(t *testing.T, fixture fixtureSemanticOperation) {
	t.Helper()
	certificate, _ := localCertificate(t, "localhost")
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		// Complete the server side of TLS.  Closing an accepted TCP connection
		// before its handshake makes the client report a generic unavailable
		// socket; the semantic fixture is specifically proving certificate
		// validation, so its outcome must originate in the TLS verifier.
		if secured, ok := connection.(*tls.Conn); ok {
			_ = secured.Handshake()
		}
		_ = connection.Close()
	}()
	account, _ := identity.ParseAccountID("75757575-7575-4575-8575-757575757575")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x75}, 32))
	config, secret := semanticSessionConfig(ProviderGeneric, AuthenticationPassword, account, logical, uint16(listener.Addr().(*net.TCPAddr).Port))
	opened, err := openProviderTestSession(context.Background(), config, &recordingSecretStore{value: secret})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	_, err = opened.DiscoverMailboxes(context.Background())
	if err == nil {
		t.Fatal("invalid certificate DiscoverMailboxes unexpectedly succeeded")
	}
	assertSemanticResult(t, semanticErrorResult(err), fixture.Expected.Result)
}
