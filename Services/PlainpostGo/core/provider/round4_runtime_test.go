package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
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

// TestCloseIsIdempotentInterruptsWaitAndWipesOwnedCredentialBuffers catches
// releasing a mailbox SecretRef owner while a command is still unwinding. The
// production change that must make this fail is releasing the owner before the
// in-flight runtime call has completed.
func TestCloseIsIdempotentInterruptsWaitAndWipesOwnedCredentialBuffers(t *testing.T) {
	account, err := identity.ParseAccountID("b1111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0xb1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	key := sessionOwnerKey{account: account, logical: logical}
	sessionOwners.Lock()
	sessionOwners.refs[key] = struct{}{}
	sessionOwners.Unlock()
	t.Cleanup(func() { releaseOwner(key) })

	runtime := &drainingRuntime{entered: make(chan struct{}), release: make(chan struct{}), closeCalled: make(chan struct{})}
	secret := []byte("owned-credential-marker")
	session := &session{config: SessionConfig{Logical: logical}, owner: key, ownerRegistered: true, secret: secret, runtime: runtime}
	callDone := make(chan error, 1)
	go func() {
		_, err := session.DiscoverMailboxes(context.Background())
		callDone <- err
	}()
	<-runtime.entered

	closed := make(chan error, 1)
	go func() { closed <- session.Close() }()
	select {
	case <-runtime.closeCalled:
	case <-time.After(time.Second):
		t.Fatal("Close() did not interrupt the runtime")
	}
	for _, value := range secret {
		if value != 0 {
			t.Fatal("Close() left an owned credential byte intact")
		}
	}
	select {
	case err := <-closed:
		t.Fatalf("Close() = %v before the in-flight call drained", err)
	case <-time.After(30 * time.Millisecond):
	}
	if !ownerHeld(key) {
		t.Fatal("Close() released the SecretRef owner before the active call drained")
	}

	close(runtime.release)
	if err := <-callDone; err != nil {
		t.Fatalf("in-flight DiscoverMailboxes() = %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close() after drain = %v", err)
	}
	if ownerHeld(key) {
		t.Fatal("Close() retained the SecretRef owner after every call drained")
	}
	if err := session.Close(); err != nil {
		t.Fatalf("second Close() = %v", err)
	}
}

// TestReturnedFetchedPartKeepsSessionDrainOwned catches the returned-reader
// hole: FetchPart used to decrement the session in-flight group before its
// caller had consumed or closed the production stream, allowing Close to hand
// the credential owner to a replacement session while the literal was live.
func TestReturnedFetchedPartKeepsSessionDrainOwned(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0xb2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	reader := &closeSignalReader{Reader: bytes.NewReader([]byte("attachment")), closed: make(chan struct{})}
	runtime := &heldPartRuntime{part: newFetchedPart(reader, PartDescriptor{Path: "1", MIMEType: "text/plain", Disposition: DispositionAttachment}, 64, 10), closeCalled: make(chan struct{})}
	session := newSessionForRuntime(SessionConfig{Logical: logical, Provider: ProviderGeneric, Generic: &GenericProfile{
		Authentication: AuthenticationPassword,
		IMAP:           Endpoint{Host: "mail.example.invalid", Port: 993, Security: TransportImplicitTLS},
		SMTP:           Endpoint{Host: "smtp.example.invalid", Port: 587, Security: TransportSTARTTLS},
		SentPolicy:     SentDisabled,
	}}, runtime)

	part, err := session.FetchPart(context.Background(), PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: "1"})
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- session.Close() }()
	select {
	case <-runtime.closeCalled:
	case <-time.After(time.Second):
		t.Fatal("Close() did not interrupt the runtime while a part was open")
	}
	select {
	case err := <-closed:
		t.Fatalf("Close() = %v before the returned part drained", err)
	case <-time.After(30 * time.Millisecond):
	}
	if err := part.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reader.closed:
	case <-time.After(time.Second):
		t.Fatal("FetchedPart.Close() did not close its wrapped reader")
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close() after returned part close = %v", err)
	}
}

// TestIDLEAndPollingHonorCancellationRenewalAndAbsoluteLimits catches the
// polling fallback issuing a second STATUS immediately instead of honoring the
// frozen minimum interval. The second caller's deadline is deliberately much
// shorter than 30 seconds, so it must expire before any second STATUS command.
func TestIDLEAndPollingHonorCancellationRenewalAndAbsoluteLimits(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x72}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	cursor, err := NewCursor(ProviderGeneric, mailbox, 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	statuses := make(chan struct{}, 2)
	client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			switch {
			case strings.Contains(line, " SELECT "):
				_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 7] valid\r\n"+tag+" OK selected\r\n")
			case strings.Contains(line, " STATUS "):
				statuses <- struct{}{}
				_, _ = io.WriteString(connection, "* STATUS \\\"INBOX\\\" (UIDNEXT 2 MESSAGES 1)\r\n"+tag+" OK status\r\n")
			default:
				_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
			}
		}
	})
	defer closeClient()
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
	request := ChangeRequest{Mailbox: mailbox, Cursor: cursor, MaximumWait: time.Minute}
	if signal, err := runtime.WaitForChange(context.Background(), request); err != nil || signal.Kind != SignalPollDue {
		t.Fatalf("first poll = %#v, %v", signal, err)
	}
	select {
	case <-statuses:
	case <-time.After(time.Second):
		t.Fatal("first poll never issued STATUS")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := runtime.WaitForChange(ctx, request); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("second poll error = %v, want ErrUnavailable after its caller deadline", err)
	}
	select {
	case <-statuses:
		t.Fatal("poll fallback issued STATUS before the minimum interval elapsed")
	default:
	}

	t.Run("idle renews and completes DONE", func(t *testing.T) {
		// The caller ends the wait while the server holds the second lease's
		// DONE unanswered. No wall-clock deadline is involved, so load cannot
		// land the end of the wait inside an IDLE handshake.
		idleCtx, cancelIdle := context.WithCancel(context.Background())
		defer cancelIdle()
		dones := 0
		client, leases, finish := idleFixtureClient(t, func() bool {
			dones++
			if dones == 2 {
				cancelIdle()
			}
			return true
		})
		setIDLERenewal(t, 10*time.Millisecond)
		// The cancelled wait ends the last lease with a clean DONE: no change,
		// no error, and the connection stays for the next command.
		if changed, err := (&liveRuntime{}).idleUntilChangeOrDeadline(idleCtx, client); err != nil || changed {
			t.Fatalf("idleUntilChangeOrDeadline() = %t, %v; want the wait ended cleanly", changed, err)
		}
		if len(leases) < 2 {
			t.Fatalf("IDLE lease count = %d, want renewal", len(leases))
		}
		finish()
	})

	// Regression: the deadline's remaining time reads as zero a moment before
	// the context's timer closes Done. That window used to turn a deadline
	// reached after a clean renewal into ErrUnavailable.
	t.Run("deadline due before its timer fires ends cleanly", func(t *testing.T) {
		ctx := &lateDeadlineContext{}
		ctx.Context, ctx.cancel = context.WithCancel(context.Background())
		defer ctx.cancel()
		client, _, finish := idleFixtureClient(t, func() bool {
			ctx.late.Store(true) // the first renewal's DONE has been seen
			return true
		})
		setIDLERenewal(t, 5*time.Millisecond)
		if changed, err := (&liveRuntime{}).idleUntilChangeOrDeadline(ctx, client); err != nil || changed {
			t.Fatalf("idleUntilChangeOrDeadline() = %t, %v; want the deadline reached cleanly", changed, err)
		}
		finish()
	})
}

// lateDeadlineContext reports an hour-long deadline until late is set, then a
// deadline already in the past while Done stays open for a few milliseconds,
// which is the state a real timer-backed context passes through for an instant.
type lateDeadlineContext struct {
	context.Context
	cancel context.CancelFunc
	late   atomic.Bool
	armed  sync.Once
}

func (c *lateDeadlineContext) Deadline() (time.Time, bool) {
	if !c.late.Load() {
		return time.Now().Add(time.Hour), true
	}
	c.armed.Do(func() { time.AfterFunc(5*time.Millisecond, c.cancel) })
	return time.Now().Add(-time.Millisecond), true
}

func setIDLERenewal(t *testing.T, renewal time.Duration) {
	t.Helper()
	previous := runtimeIDLERenewal
	runtimeIDLERenewal = renewal
	t.Cleanup(func() { runtimeIDLERenewal = previous })
}

// idleFixtureClient is an authenticated IDLE-capable fixture server. onDONE
// runs after each DONE and before the server's tagged OK; returning false ends
// the server.
func idleFixtureClient(t *testing.T, onDONE func() bool) (*imapwire.Client, chan string, func()) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	leases := make(chan string, 1024)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		defer serverConn.Close()
		reader := bufio.NewReader(serverConn)
		_, _ = io.WriteString(serverConn, "* OK fixture\r\n")
		for _, response := range []string{
			"* CAPABILITY IMAP4rev1 AUTH=PLAIN IDLE\r\n%s OK capability\r\n",
			"%s OK logged in\r\n",
			"* CAPABILITY IMAP4rev1 AUTH=PLAIN IDLE\r\n%s OK post-auth capability\r\n",
		} {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			_, _ = io.WriteString(serverConn, strings.ReplaceAll(response, "%s", strings.Fields(line)[0]))
		}
		for {
			idle, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			fields := strings.Fields(idle)
			if len(fields) != 2 || fields[1] != "IDLE" {
				return
			}
			leases <- idle
			_, _ = io.WriteString(serverConn, "+ idling\r\n")
			done, err := reader.ReadString('\n')
			if err != nil || done != "DONE\r\n" {
				return
			}
			if !onDONE() {
				return
			}
			_, _ = io.WriteString(serverConn, fields[0]+" OK idle complete\r\n")
		}
	}()
	client, err := imapwire.Authenticate(context.Background(), clientConn, "fixture-user", "fixture-secret", false)
	if err != nil {
		t.Fatal(err)
	}
	return client, leases, func() { _ = client.Close(); <-serverDone }
}

// TestPollingBudgetIncludesThePollSlot catches deriving MaximumWait only
// after sleeping for a prior poll cadence.  The request budget is absolute:
// waiting for the next eligible STATUS may consume it, but may not extend it.
func TestPollingBudgetIncludesThePollSlot(t *testing.T) {
	runtime := &liveRuntime{
		s:            &session{},
		lastPoll:     time.Now(),
		pollInterval: 200 * time.Millisecond,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	started := time.Now()
	signal, err := runtime.WaitForChange(ctx, ChangeRequest{MaximumWait: 25 * time.Millisecond})
	elapsed := time.Since(started)
	if err != nil || signal.Kind != SignalPollDue {
		t.Fatalf("WaitForChange() = %#v, %v; want PollDue at its request bound", signal, err)
	}
	if elapsed > 60*time.Millisecond {
		t.Fatalf("WaitForChange() took %s; MaximumWait did not bound poll-slot waiting", elapsed)
	}
}

// TestIMAPPartialAndOversizedResponsesFailWithoutPartialPage catches an
// invalid UID embedded in an otherwise successful SEARCH reply becoming a
// deceptively empty/cursor-advancing page.
func TestIMAPPartialAndOversizedResponsesFailWithoutPartialPage(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x73}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			switch {
			case strings.Contains(line, " SELECT "):
				_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 7] valid\r\n"+tag+" OK selected\r\n")
			case strings.Contains(line, "UID SEARCH"):
				_, _ = io.WriteString(connection, "* SEARCH 1 4294967296\r\n"+tag+" OK search\r\n")
			default:
				_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
			}
		}
	})
	defer closeClient()
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
	page, err := runtime.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
	if !errors.Is(err, ErrProtocol) || page.NextCursor != "" || len(page.Changes) != 0 {
		t.Fatalf("Synchronize() = %#v, %v; want no partial page and ErrProtocol", page, err)
	}
}

// TestApplySetFlagsExecutesBothDeltas catches a semantic set-flags operation
// being reduced to only its add side. The expected IMAP commands are observed
// from the production runtime, not from an operation-to-wire test helper.
func TestApplySetFlagsExecutesBothDeltas(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x75}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	commands := make(chan string, 3)
	client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			commands <- line
			if strings.Contains(line, " SELECT ") {
				_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 17] selected\r\n"+tag+" OK selected\r\n")
				continue
			}
			_, _ = io.WriteString(connection, tag+" OK applied\r\n")
		}
	})
	defer closeClient()
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
	outcome, err := runtime.Apply(context.Background(), Operation{ID: "set-both", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{
		Ref:    ProviderMessageRef{Mailbox: mailbox, RawID: "1"},
		Add:    []MessageFlag{FlagSeen},
		Remove: []MessageFlag{FlagFlagged},
	}})
	if err != nil || outcome.State != OutcomeApplied {
		t.Fatalf("Apply(set flags) = %#v, %v", outcome, err)
	}
	for _, wanted := range []string{"+FLAGS.SILENT (\\Seen)", "-FLAGS.SILENT (\\Flagged)"} {
		select {
		case command := <-commands:
			if !strings.Contains(command, wanted) && !strings.Contains(command, "SELECT") {
				t.Fatalf("command = %q, want %q", command, wanted)
			}
			if strings.Contains(command, "SELECT") {
				select {
				case command = <-commands:
				case <-time.After(time.Second):
					t.Fatalf("missing mutation command %q", wanted)
				}
				if !strings.Contains(command, wanted) {
					t.Fatalf("command = %q, want %q", command, wanted)
				}
			}
		case <-time.After(time.Second):
			t.Fatalf("missing mutation command %q", wanted)
		}
	}
}

// TestConditionalSetFlagsUsesOneReplaceStore makes a two-delta conditional
// mutation atomic at the provider boundary. Reusing UNCHANGEDSINCE for two
// STORE commands can conflict with the operation's own first command and
// report a partial update as success.
func TestConditionalSetFlagsUsesOneReplaceStore(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x79}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	serverResult := make(chan error, 1)
	client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
		selectLine, err := reader.ReadString('\n')
		if err != nil {
			serverResult <- err
			return
		}
		_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 17] selected\r\n"+strings.Fields(selectLine)[0]+" OK selected\r\n")

		fetchLine, err := reader.ReadString('\n')
		if err != nil {
			serverResult <- err
			return
		}
		if !strings.Contains(fetchLine, "UID FETCH 1 (FLAGS)") {
			serverResult <- fmt.Errorf("first conditional mutation command = %q, want UID FETCH FLAGS", fetchLine)
			return
		}
		fetchTag := strings.Fields(fetchLine)[0]
		_, _ = io.WriteString(connection, "* 1 FETCH (FLAGS (\\Answered \\Flagged))\r\n"+fetchTag+" OK flags\r\n")

		storeLine, err := reader.ReadString('\n')
		if err != nil {
			serverResult <- err
			return
		}
		if !strings.Contains(storeLine, "UID STORE 1 (UNCHANGEDSINCE 9) FLAGS.SILENT (\\Answered \\Seen)") {
			serverResult <- fmt.Errorf("conditional STORE = %q", storeLine)
			return
		}
		_, _ = io.WriteString(connection, strings.Fields(storeLine)[0]+" OK applied\r\n")
		serverResult <- nil
	})
	defer closeClient()
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
	modseq := uint64(9)
	outcome, err := runtime.Apply(context.Background(), Operation{ID: "conditional-both", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{
		Ref:                 ProviderMessageRef{Mailbox: mailbox, RawID: "1"},
		Add:                 []MessageFlag{FlagSeen},
		Remove:              []MessageFlag{FlagFlagged},
		ExpectedModSequence: &modseq,
	}})
	if err != nil || outcome.State != OutcomeApplied {
		t.Fatalf("Apply(conditional flags) = %#v, %v", outcome, err)
	}
	select {
	case err := <-serverResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("conditional STORE fixture did not complete")
	}
}

// TestSyncMetadataCommandRequiresNegotiatedGmailExtension ensures fixed Gmail
// profile selection alone cannot cause extension atoms to be sent before the
// authenticated CAPABILITY response has advertised X-GM-EXT-1.
func TestSyncMetadataCommandRequiresNegotiatedGmailExtension(t *testing.T) {
	if command := syncMetadataCommand("1", false); strings.Contains(command, "X-GM-") {
		t.Fatalf("unnegotiated metadata command = %q", command)
	}
	if command := syncMetadataCommand("1", true); !strings.Contains(command, "X-GM-MSGID X-GM-THRID X-GM-LABELS") {
		t.Fatalf("negotiated Gmail metadata command = %q", command)
	}
}

// TestConditionalStoreConflictMapsSemanticOutcome catches a server MODIFIED
// response leaking as a generic protocol error. Conditional mutation has a
// provider decision: callers must receive the frozen conflicted/precondition
// outcome and must not blindly retry it.
func TestConditionalStoreConflictMapsSemanticOutcome(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x76}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			if strings.Contains(line, " SELECT ") {
				_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 17] selected\r\n"+tag+" OK selected\r\n")
				continue
			}
			if strings.Contains(line, "UNCHANGEDSINCE") {
				_, _ = io.WriteString(connection, tag+" NO [MODIFIED 1] precondition changed\r\n")
				continue
			}
			_, _ = io.WriteString(connection, tag+" OK complete\r\n")
		}
	})
	defer closeClient()
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
	modseq := uint64(9)
	outcome, err := runtime.Apply(context.Background(), Operation{ID: "conditional", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{
		Ref:                 ProviderMessageRef{Mailbox: mailbox, RawID: "1"},
		Add:                 []MessageFlag{FlagSeen},
		ExpectedModSequence: &modseq,
	}})
	if err != nil || outcome != (OperationOutcome{State: OutcomeConflicted, Code: CodePreconditionFailed, SentCopy: SentCopyNotApplicable}) {
		t.Fatalf("Apply(conditional flags) = %#v, %v", outcome, err)
	}
}

// TestApplyAppendPreservesFlagsAndAPPENDUIDOutcome drives the production
// append path through the IMAP continuation, rather than asserting a helper's
// command string. The destination UID is meaningful only when the server
// returns APPENDUID, so it must survive as the operation result.
// A UID the server names under another UIDVALIDITY than the one selected isn't a coordinate in it: none is reported.
func TestApplyAppendPreservesFlagsAndAPPENDUIDOutcome(t *testing.T) {
	for validity, want := range map[string]string{"17": "42", "77": ""} {
		t.Run(validity, func(t *testing.T) { applyAppendNamingUID(t, validity, want) })
	}
}

func applyAppendNamingUID(t *testing.T, appendUIDValidity, wantUID string) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x77}, 32))
	if err != nil {
		t.Fatal(err)
	}
	destination := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 17}
	client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
		selectLine, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		selectTag := strings.Fields(selectLine)[0]
		if !strings.Contains(selectLine, " SELECT ") {
			t.Errorf("SELECT command = %q, want Archive selection", selectLine)
			return
		}
		_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 17] selected\r\n"+selectTag+" OK selected\r\n")
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		if !strings.Contains(line, " APPEND \"Archive\" (\\Flagged \\Seen) {") {
			t.Errorf("APPEND command = %q, want requested IMAP flags", line)
			return
		}
		tag := strings.Fields(line)[0]
		if _, err := io.WriteString(connection, "+ send literal\r\n"); err != nil {
			return
		}
		literal, err := reader.ReadString('\n')
		if err != nil || !strings.Contains(literal, "Message-ID: <append@example.invalid>") {
			t.Errorf("APPEND literal = %q, %v", literal, err)
			return
		}
		_, _ = io.WriteString(connection, tag+" OK [APPENDUID "+appendUIDValidity+" 42] appended\r\n")
	})
	defer closeClient()
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
	outcome, err := runtime.Apply(context.Background(), Operation{ID: "append", Kind: OperationAppend, Append: &AppendOperation{
		Destination: destination,
		Flags:       []MessageFlag{FlagFlagged, FlagSeen},
		MessageID:   "<append@example.invalid>",
		Message:     []byte("Message-ID: <append@example.invalid>\r\nSubject: local\r\n\r\nbody"),
		Purpose:     AppendDraft,
	}})
	if err != nil || outcome != (OperationOutcome{State: OutcomeApplied, Code: CodeApplied, DestinationRawID: wantUID, SentCopy: SentCopyNotApplicable}) {
		t.Fatalf("Apply(append) = %#v, %v", outcome, err)
	}
}

// Provider mailbox epoch and IMAP UIDVALIDITY are distinct coordinates. The
// resolver supplies the latter privately for a mutation; this live boundary
// must reject a changed UID namespace before any UID command or APPEND can
// target a newly recycled raw UID.
func TestMutationApplyFencesExpectedUIDValidityBeforeIMAPMutation(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x7a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	operationFor := func(name string) Operation {
		source := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 3}, ExpectedUIDValidity: 17}
		switch name {
		case "source UID mutation":
			return Operation{ID: "uidvalidity-source", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{Ref: ProviderMessageRef{Mailbox: source, RawID: "1"}, Add: []MessageFlag{FlagSeen}}}
		case "move destination":
			destination := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 5}, ExpectedUIDValidity: 17}
			return Operation{ID: "uidvalidity-move", Kind: OperationMove, Move: &MoveOperation{Ref: ProviderMessageRef{Mailbox: source, RawID: "1"}, Destination: destination}}
		case "append destination":
			destination := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Drafts", Epoch: 7}, ExpectedUIDValidity: 17}
			return Operation{ID: "uidvalidity-append", Kind: OperationAppend, Append: &AppendOperation{Destination: destination, MessageID: "<uidvalidity@example.invalid>", Message: []byte("Message-ID: <uidvalidity@example.invalid>\r\nSubject: local\r\n\r\nbody"), Purpose: AppendDraft}}
		default:
			t.Fatalf("unknown operation %q", name)
			return Operation{}
		}
	}
	for _, test := range []struct {
		name      string
		operation Operation
		validity  []uint32
	}{
		{name: "source UID mutation", operation: operationFor("source UID mutation"), validity: []uint32{18}},
		// Move must fence both independent provider mailbox generations. The
		// source SELECT may still match; a target rollover must stop before the
		// source is reselected for the UID command.
		{name: "move destination", operation: operationFor("move destination"), validity: []uint32{17, 18}},
		{name: "append destination", operation: operationFor("append destination"), validity: []uint32{18}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var commands []string
			client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
				for selectIndex := 0; ; {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					commands = append(commands, line)
					if strings.Contains(line, " SELECT ") {
						if selectIndex >= len(test.validity) {
							t.Errorf("unexpected SELECT %q", line)
							return
						}
						tag := strings.Fields(line)[0]
						_, _ = io.WriteString(connection, "* OK [UIDVALIDITY "+strconv.FormatUint(uint64(test.validity[selectIndex]), 10)+"] selected\r\n"+tag+" OK selected\r\n")
						selectIndex++
						continue
					}
					if strings.Contains(line, "UID STORE") || strings.Contains(line, "UID MOVE") || strings.Contains(line, "UID COPY") || strings.Contains(line, "UID EXPUNGE") || strings.Contains(line, " APPEND ") {
						t.Errorf("UIDVALIDITY mismatch reached mutating command %q", line)
					}
					return
				}
			})
			runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
			outcome, err := runtime.Apply(context.Background(), test.operation)
			closeClient()
			var providerErr *ProviderError
			if outcome != (OperationOutcome{}) || !errors.As(err, &providerErr) || providerErr.Tag != TagConflict || providerErr.Retry != RetrySafe {
				t.Fatalf("Apply() = %#v, %v; want RetrySafe UIDVALIDITY conflict before mutation", outcome, err)
			}
			for _, command := range commands {
				if strings.Contains(command, "UID STORE") || strings.Contains(command, "UID MOVE") || strings.Contains(command, "UID COPY") || strings.Contains(command, "UID EXPUNGE") || strings.Contains(command, " APPEND ") {
					t.Fatalf("UIDVALIDITY mismatch emitted mutating command %q", command)
				}
			}
		})
	}
}

func TestMutationApplyAllowsMatchingExpectedUIDValidity(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x7b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 3}, ExpectedUIDValidity: 17}
	mutated := false
	client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
		selectLine, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		selectTag := strings.Fields(selectLine)[0]
		_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 17] selected\r\n"+selectTag+" OK selected\r\n")
		mutationLine, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		if !strings.Contains(mutationLine, "UID STORE 1 +FLAGS.SILENT (\\Seen)") {
			t.Errorf("matching UIDVALIDITY command = %q; want UID STORE", mutationLine)
			return
		}
		mutated = true
		_, _ = io.WriteString(connection, strings.Fields(mutationLine)[0]+" OK applied\r\n")
	})
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
	outcome, err := runtime.Apply(context.Background(), Operation{ID: "uidvalidity-match", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []MessageFlag{FlagSeen}}})
	closeClient()
	if err != nil || outcome.State != OutcomeApplied || !mutated {
		t.Fatalf("Apply(matching UIDVALIDITY) = %#v, %v; mutated=%t", outcome, err, mutated)
	}
}

func TestMutationApplyAllowsMatchingExpectedUIDValidityForMoveAndAppend(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x7c}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		operation Operation
		commands  []string
	}{
		{
			name: "move validates target then reselects source",
			operation: Operation{ID: "uidvalidity-move-match", Kind: OperationMove, Move: &MoveOperation{
				Ref:         ProviderMessageRef{Mailbox: MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 3}, ExpectedUIDValidity: 17}, RawID: "1"},
				Destination: MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 5}, ExpectedUIDValidity: 17},
			}},
			commands: []string{"SELECT \"INBOX\"", "SELECT \"Archive\"", "SELECT \"INBOX\"", "UID MOVE 1 \"Archive\""},
		},
		{
			name: "append validates destination",
			operation: Operation{ID: "uidvalidity-append-match", Kind: OperationAppend, Append: &AppendOperation{
				Destination: MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Drafts", Epoch: 7}, ExpectedUIDValidity: 17},
				MessageID:   "<uidvalidity-append@example.invalid>",
				Message:     []byte("Message-ID: <uidvalidity-append@example.invalid>\r\nSubject: local\r\n\r\nbody"),
				Purpose:     AppendDraft,
			}},
			commands: []string{"SELECT \"Drafts\"", "APPEND \"Drafts\""},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var observed []string
			client, closeClient := authenticatedFixtureIMAPWithCapabilities(t, "IMAP4rev1 AUTH=XOAUTH2 UIDPLUS MOVE", func(reader *bufio.Reader, connection net.Conn) {
				for index, expected := range test.commands {
					line, err := reader.ReadString('\n')
					if err != nil {
						t.Errorf("command %d read = %v", index, err)
						return
					}
					observed = append(observed, line)
					if !strings.Contains(line, expected) {
						t.Errorf("command %d = %q; want %q", index, line, expected)
						return
					}
					tag := strings.Fields(line)[0]
					if strings.Contains(line, " SELECT ") {
						if _, err := io.WriteString(connection, "* OK [UIDVALIDITY 17] selected\r\n"+tag+" OK selected\r\n"); err != nil {
							t.Errorf("SELECT response = %v", err)
						}
						continue
					}
					if strings.Contains(line, " APPEND ") {
						start, end := strings.LastIndex(line, "{"), strings.LastIndex(line, "}")
						if start < 0 || end <= start {
							t.Errorf("APPEND literal = %q", line)
							return
						}
						size, err := strconv.Atoi(line[start+1 : end])
						if err != nil {
							t.Errorf("APPEND literal size = %v", err)
							return
						}
						if _, err := io.WriteString(connection, "+ literal\r\n"); err != nil {
							t.Errorf("APPEND continuation = %v", err)
							return
						}
						literal := make([]byte, size)
						if _, err := io.ReadFull(reader, literal); err != nil {
							t.Errorf("APPEND literal read = %v", err)
							return
						}
						if _, err := reader.ReadString('\n'); err != nil {
							t.Errorf("APPEND terminator read = %v", err)
							return
						}
					}
					_, _ = io.WriteString(connection, tag+" OK applied\r\n")
				}
			})
			runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
			outcome, err := runtime.Apply(context.Background(), test.operation)
			closeClient()
			if err != nil || outcome.State != OutcomeApplied || len(observed) != len(test.commands) {
				t.Fatalf("Apply() = %#v, %v; commands=%q want exact matching mutation", outcome, err, observed)
			}
		})
	}
}

// A move whose resolved source mailbox is already its destination (a re-sent
// archive of a message a refused batch already archived, or a move to the folder
// it is in) is applied without any IMAP command: a generic server may refuse
// UID MOVE Archive->Archive, which would report a done message as failed.
func TestMutationApplyMoveToItsOwnMailboxIsAppliedWithoutProviderCommand(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x7d}, 32))
	if err != nil {
		t.Fatal(err)
	}
	archive := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 5}, ExpectedUIDValidity: 17}
	receipts := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Receipts", Epoch: 2}, ExpectedUIDValidity: 21}
	for _, test := range []struct {
		name      string
		operation Operation
	}{
		{name: "archive", operation: Operation{ID: "same-mailbox-archive", Kind: OperationMove, Move: &MoveOperation{Ref: ProviderMessageRef{Mailbox: archive, RawID: "4"}, Destination: archive, Archive: true}}},
		{name: "move", operation: Operation{ID: "same-mailbox-move", Kind: OperationMove, Move: &MoveOperation{Ref: ProviderMessageRef{Mailbox: receipts, RawID: "9"}, Destination: receipts}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var commands []string
			client, closeClient := authenticatedFixtureIMAPWithCapabilities(t, "IMAP4rev1 AUTH=XOAUTH2 UIDPLUS MOVE", func(reader *bufio.Reader, connection net.Conn) {
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					commands = append(commands, line)
					_, _ = io.WriteString(connection, strings.Fields(line)[0]+" NO [CANNOT] same mailbox\r\n")
				}
			})
			runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
			outcome, err := runtime.Apply(context.Background(), test.operation)
			closeClient()
			if err != nil || outcome != (OperationOutcome{State: OutcomeApplied, Code: CodeApplied, SentCopy: SentCopyNotApplicable}) || len(commands) != 0 {
				t.Fatalf("Apply(same mailbox) = %#v, %v; commands=%q want applied with no provider command", outcome, err, commands)
			}
		})
	}
}

// TestLostMutationRepliesRequireOperationAwareReconciliation makes a real
// IMAP connection disappear after each semantic mutation has been issued.
// Retrying desired-state updates is safe; replaying move/delete/append could
// duplicate a committed action and therefore requires reconciliation first.
func TestLostMutationRepliesRequireOperationAwareReconciliation(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x78}, 32))
	if err != nil {
		t.Fatal(err)
	}
	inbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	archive := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 17}
	message := []byte("Message-ID: <retry@example.invalid>\r\nSubject: retry\r\n\r\nbody")
	for _, test := range []struct {
		name  string
		op    Operation
		retry RetryDisposition
	}{
		{
			name: "set_flags_is_safe",
			op: Operation{ID: "flags", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{
				Ref: ProviderMessageRef{Mailbox: inbox, RawID: "1"}, Add: []MessageFlag{FlagSeen},
			}},
			retry: RetrySafe,
		},
		{
			name: "move_requires_reconciliation",
			op: Operation{ID: "move", Kind: OperationMove, Move: &MoveOperation{
				Ref: ProviderMessageRef{Mailbox: inbox, RawID: "1"}, Destination: archive,
			}},
			retry: RetryReconcileFirst,
		},
		{
			name:  "delete_requires_reconciliation",
			op:    Operation{ID: "delete", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ProviderMessageRef{Mailbox: inbox, RawID: "1"}}},
			retry: RetryReconcileFirst,
		},
		{
			name: "append_requires_reconciliation",
			op: Operation{ID: "append", Kind: OperationAppend, Append: &AppendOperation{
				Destination: archive, Message: message, MessageID: "<retry@example.invalid>", Purpose: AppendDraft,
			}},
			retry: RetryReconcileFirst,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, closeClient := authenticatedFixtureIMAPWithCapabilities(t, "IMAP4rev1 AUTH=XOAUTH2 CONDSTORE UIDPLUS MOVE", func(reader *bufio.Reader, connection net.Conn) {
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if strings.Contains(line, " SELECT ") {
						tag := strings.Fields(line)[0]
						_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 17] selected\r\n"+tag+" OK selected\r\n")
						continue
					}
					// A lost final response leaves the server-side commit unknown.
					return
				}
			})
			defer closeClient()
			runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric, Generic: &GenericProfile{Overrides: MailboxOverrides{TrashID: "Trash"}}}}, imapSession: client}
			_, err := runtime.Apply(context.Background(), test.op)
			var providerErr *ProviderError
			if !errors.As(err, &providerErr) || providerErr.Tag != TagUnavailable || providerErr.Retry != test.retry {
				t.Fatalf("Apply(%s) error = %#v, want unavailable/%s", test.op.Kind, err, test.retry)
			}
		})
	}
}

// NS-2: a move or delete whose connection dies before its own command is written changed nothing at the provider:
// it is a safe retry. Only a reply lost after the command (the test above) needs reconciling first. Reconcile-first
// for both held the Node's mailbox for five minutes and then ended a move that was never sent as conflicted.
func TestApplyKeepsAMoveOrDeleteThatWasNeverSentASafeRetry(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x7a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	inbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	archive := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 17}
	for _, test := range []struct {
		name string
		op   Operation
	}{
		{"move", Operation{ID: "move", Kind: OperationMove, Move: &MoveOperation{Ref: ProviderMessageRef{Mailbox: inbox, RawID: "1"}, Destination: archive}}},
		{"delete", Operation{ID: "delete", Kind: OperationDelete, Delete: &DeleteOperation{Ref: ProviderMessageRef{Mailbox: inbox, RawID: "1"}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, closeClient := authenticatedFixtureIMAPWithCapabilities(t, "IMAP4rev1 AUTH=XOAUTH2 CONDSTORE UIDPLUS MOVE", func(reader *bufio.Reader, connection net.Conn) {
				// The socket dies on the first SELECT: the cached connection of a Node that sat idle.
				_, _ = reader.ReadString('\n')
			})
			defer closeClient()
			runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric, Generic: &GenericProfile{Overrides: MailboxOverrides{TrashID: "Trash"}}}}, imapSession: client}
			_, err := runtime.Apply(context.Background(), test.op)
			var providerErr *ProviderError
			if !errors.As(err, &providerErr) || providerErr.Tag != TagUnavailable || providerErr.Retry != RetrySafe {
				t.Fatalf("Apply(%s) error = %#v, want unavailable/%s", test.op.Kind, err, RetrySafe)
			}
		})
	}
}

// TestApplyReopensStaleIMAPBeforeRetrySafeMutation catches the restart gap:
// the sync owner can retain a provider socket that became unusable while the
// Node was being restarted. A retry-safe desired-state mutation must reopen
// the authenticated IMAP session before returning provider unavailable.
func TestApplyReopensStaleIMAPBeforeRetrySafeMutation(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x79}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}

	certificate, roots := localCertificate(t, "localhost")
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	previousTLS, previousDial := runtimeTLSConfig, runtimeDialContext
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	runtimeDialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
	}
	serverDone := make(chan struct{})
	serverConnection := make(chan net.Conn, 1)
	var runtime *liveRuntime
	go func() {
		defer close(serverDone)
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer connection.Close()
		serverConnection <- connection
		tlsConnection := connection.(*tls.Conn)
		reader := bufio.NewReader(tlsConnection)
		_, _ = io.WriteString(tlsConnection, "* OK fixture\r\n")
		for _, response := range []string{
			"* CAPABILITY IMAP4rev1 AUTH=PLAIN CONDSTORE UIDPLUS\r\n%s OK capability\r\n",
			"%s OK logged in\r\n",
			"* CAPABILITY IMAP4rev1 AUTH=PLAIN CONDSTORE UIDPLUS\r\n%s OK post-auth capability\r\n",
		} {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			_, _ = io.WriteString(tlsConnection, strings.ReplaceAll(response, "%s", tag))
		}
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			switch {
			case strings.Contains(line, " SELECT "):
				_, _ = io.WriteString(tlsConnection, "* OK [UIDVALIDITY 17] selected\r\n"+tag+" OK selected\r\n")
			case strings.Contains(line, "UID STORE"):
				_, _ = io.WriteString(tlsConnection, tag+" OK applied\r\n")
			default:
				_, _ = io.WriteString(tlsConnection, tag+" BAD unexpected\r\n")
			}
		}
	}()
	t.Cleanup(func() {
		runtimeTLSConfig, runtimeDialContext = previousTLS, previousDial
		if runtime != nil {
			_ = runtime.Close()
		}
		_ = listener.Close()
		select {
		case connection := <-serverConnection:
			_ = connection.Close()
		default:
		}
		select {
		case <-serverDone:
		case <-time.After(time.Second):
			t.Error("stale IMAP server did not stop during cleanup")
		}
	})

	staleReady := make(chan struct{})
	staleClient, closeStale := authenticatedFixtureIMAP(t, func(_ *bufio.Reader, _ net.Conn) {
		<-staleReady
	})
	defer closeStale()
	_ = staleClient.Close()
	close(staleReady)
	runtime = &liveRuntime{
		s: &session{config: SessionConfig{
			Provider: ProviderGeneric, IMAPUsername: "fixture-user",
			Generic: &GenericProfile{
				Authentication: AuthenticationPassword,
				IMAP:           Endpoint{Host: "localhost", Port: uint16(listener.Addr().(*net.TCPAddr).Port), Security: TransportImplicitTLS},
			},
		}, secret: []byte("fixture-secret")},
		imapSession: staleClient,
	}
	outcome, err := runtime.Apply(context.Background(), Operation{ID: "stale-reopen", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{
		Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []MessageFlag{FlagSeen},
	}})
	if err != nil || outcome.State != OutcomeApplied {
		t.Fatalf("Apply() = %#v, %v; want applied after reopening stale IMAP", outcome, err)
	}
}

// TestDiscoverMailboxesReopensStaleIMAPAfterProviderRestart catches the
// post-acceptance recovery gap: an IMAP restart invalidates the cached socket,
// but read-only Sent/Drafts discovery must establish one fresh authenticated
// session before reporting the provider unavailable.
func TestDiscoverMailboxesReopensStaleIMAPAfterProviderRestart(t *testing.T) {
	certificate, roots := localCertificate(t, "localhost")
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	previousTLS, previousDial := runtimeTLSConfig, runtimeDialContext
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	runtimeDialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
	}
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		tlsConnection := connection.(*tls.Conn)
		reader := bufio.NewReader(tlsConnection)
		_, _ = io.WriteString(tlsConnection, "* OK fixture\r\n")
		for _, response := range []string{
			"* CAPABILITY IMAP4rev1 AUTH=PLAIN\r\n%s OK capability\r\n",
			"%s OK logged in\r\n",
			"* CAPABILITY IMAP4rev1 AUTH=PLAIN\r\n%s OK post-auth capability\r\n",
		} {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				return
			}
			tag := strings.Fields(line)[0]
			_, _ = io.WriteString(tlsConnection, strings.ReplaceAll(response, "%s", tag))
		}
		line, readErr := reader.ReadString('\n')
		if readErr != nil {
			return
		}
		tag := strings.Fields(line)[0]
		_, _ = io.WriteString(tlsConnection, "* LIST (\\HasNoChildren \\Sent) \"/\" \"Sent\"\r\n"+tag+" OK listed\r\n")
	}()
	t.Cleanup(func() {
		runtimeTLSConfig, runtimeDialContext = previousTLS, previousDial
		_ = listener.Close()
		select {
		case <-serverDone:
		case <-time.After(time.Second):
			t.Error("fresh IMAP server did not stop during cleanup")
		}
	})

	staleServerReady := make(chan net.Conn, 1)
	staleServerRelease := make(chan struct{})
	staleClient, closeStale := authenticatedFixtureIMAP(t, func(_ *bufio.Reader, connection net.Conn) {
		staleServerReady <- connection
		<-staleServerRelease
	})
	staleServer := <-staleServerReady
	// Authenticate has completed before the callback can publish the server
	// connection. Close that side explicitly to leave a genuinely stale client
	// cached in the runtime, then release the fixture goroutine.
	_ = staleServer.Close()
	close(staleServerRelease)
	defer closeStale()
	runtime := &liveRuntime{s: &session{config: SessionConfig{
		Provider: ProviderGeneric, IMAPUsername: "fixture-user",
		Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: uint16(listener.Addr().(*net.TCPAddr).Port), Security: TransportImplicitTLS}},
	}, secret: []byte("fixture-secret")}, imapSession: staleClient}
	defer runtime.Close()
	catalog, err := runtime.DiscoverMailboxes(context.Background())
	if err != nil || len(catalog.Mailboxes) != 1 || catalog.Mailboxes[0].ID != "Sent" {
		t.Fatalf("DiscoverMailboxes() = %#v, %v; want fresh post-restart Sent catalog", catalog, err)
	}
}

func TestRetrySafeIMAPMutationRestrictsReconnectToUnconditionalDesiredState(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x7c}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	unavailable := NewError(TagUnavailable, RetrySafe, 0, nil)
	canceled := NewError(TagUnavailable, RetryNever, 0, context.Canceled)
	modseq := uint64(9)
	for _, test := range []struct {
		name      string
		operation Operation
		err       error
		want      bool
	}{
		{
			name: "set flags desired state",
			operation: Operation{Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{
				Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []MessageFlag{FlagSeen},
			}}, err: unavailable, want: true,
		},
		{
			name: "conditional flags retain reconciliation",
			operation: Operation{Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{
				Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []MessageFlag{FlagSeen}, ExpectedModSequence: &modseq,
			}}, err: unavailable, want: false,
		},
		{
			name: "labels desired state",
			operation: Operation{Kind: OperationSetLabels, SetLabels: &SetLabelsOperation{
				Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Add: []ProviderLabel{{ID: "FLAGGED"}},
			}}, err: unavailable, want: true,
		},
		{name: "move keeps reconciliation", operation: Operation{Kind: OperationMove}, err: unavailable, want: false},
		{name: "delete keeps reconciliation", operation: Operation{Kind: OperationDelete}, err: unavailable, want: false},
		{name: "append keeps reconciliation", operation: Operation{Kind: OperationAppend}, err: unavailable, want: false},
		{name: "submit keeps reconciliation", operation: Operation{Kind: OperationSubmit}, err: unavailable, want: false},
		{name: "cancellation is never retried", operation: Operation{Kind: OperationSetFlags}, err: canceled, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := retrySafeIMAPMutation(test.operation, test.err); got != test.want {
				t.Fatalf("retrySafeIMAPMutation() = %v, want %v", got, test.want)
			}
		})
	}
}

// TestUIDValidityResetNeverReturnsOldEpochChangesOrCursor drives SELECT and
// SEARCH through the live IMAP runtime with a cursor from a prior UIDVALIDITY.
// A reset is a silent generation boundary, never a page containing old cursor
// data or a mixture of old and new UIDs.
func TestUIDValidityResetNeverReturnsOldEpochChangesOrCursor(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x74}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	cursor, err := NewCursor(ProviderGeneric, mailbox, 7, 41)
	if err != nil {
		t.Fatal(err)
	}
	client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			switch {
			case strings.Contains(line, " SELECT "):
				_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 8] new generation\r\n"+tag+" OK selected\r\n")
			case strings.Contains(line, "UID SEARCH"):
				_, _ = io.WriteString(connection, "* SEARCH 1 2 3\r\n"+tag+" OK searched\r\n")
			default:
				_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
			}
		}
	})
	defer closeClient()
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
	page, err := runtime.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Cursor: cursor, Mode: SyncIncremental, PageSize: 10})
	if err != nil || !page.EpochReset || page.ObservedUIDValidity != 8 || page.NextCursor != "" || page.HasMore || len(page.Changes) != 0 {
		t.Fatalf("Synchronize() = %#v, %v", page, err)
	}
}

// TestMailboxCatalogSkipsTruncationDuplicateRolesAndOverLimit makes every
// catalog outcome arise from actual LIST response bytes on the production
// runtime rather than constructing a catalog directly in a test fixture. A bad
// row, a repeated special use or rows past the limit never fail discovery: the
// row is skipped (or loses its role) and the rest of the catalog is kept.
func TestMailboxCatalogSkipsTruncationDuplicateRolesAndOverLimit(t *testing.T) {
	run := func(t *testing.T, response string) (MailboxCatalog, error) {
		t.Helper()
		client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			_, _ = io.WriteString(connection, response+tag+" OK listed\r\n")
			// Keep the socket alive until the client has consumed its complete
			// tagged response; a net.Pipe close can otherwise turn a valid
			// catalog validation failure into a transport failure.
			_, _ = reader.ReadString('\n')
		})
		defer closeClient()
		runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
		return runtime.DiscoverMailboxes(context.Background())
	}
	t.Run("truncated list row", func(t *testing.T) {
		catalog, err := run(t, "* LIST (\\Sent) \"/\"\r\n* LIST () \"/\" \"Kept\"\r\n")
		if err != nil || len(catalog.Mailboxes) != 1 || catalog.Mailboxes[0].ID != "Kept" {
			t.Fatalf("DiscoverMailboxes() = %#v, %v; want the truncated row skipped", catalog, err)
		}
	})
	t.Run("duplicate special use", func(t *testing.T) {
		response := "* LIST (\\Sent) \"/\" \"Sent One\"\r\n* LIST (\\Sent) \"/\" \"Sent Two\"\r\n"
		catalog, err := run(t, response)
		if err != nil || len(catalog.Mailboxes) != 2 || catalog.Mailboxes[0].SpecialUse != SpecialUseSent || catalog.Mailboxes[1].SpecialUse != SpecialUseNone {
			t.Fatalf("DiscoverMailboxes() = %#v, %v; want the first Sent to keep the role", catalog, err)
		}
	})
	t.Run("row limit", func(t *testing.T) {
		var response strings.Builder
		for index := 0; index <= maxCatalogRows; index++ {
			response.WriteString("* LIST () \"/\" \"Folder")
			response.WriteString(strconv.Itoa(index))
			response.WriteString("\"\r\n")
		}
		catalog, err := run(t, response.String())
		if err != nil || len(catalog.Mailboxes) != maxCatalogRows {
			t.Fatalf("DiscoverMailboxes() = %d mailboxes, %v; want the first %d", len(catalog.Mailboxes), err, maxCatalogRows)
		}
	})
}

// TestAppendUniqueSentReconcilesStaleSessionBeforeRetryingSentCopy proves an
// accepted SMTP delivery can recover a provider restart that occurs after the
// Sent search but before the one allowed Sent APPEND. The replacement search
// is the reconciliation fence; the APPEND is never retried blindly.
func TestAppendUniqueSentReconcilesStaleSessionBeforeRetryingSentCopy(t *testing.T) {
	outcome, err := runStaleSentAppendScenario(t, false, false)
	if err != nil || outcome != (OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyAppended}) {
		t.Fatalf("appendUniqueSent() = %#v, %v; want reconciliation after stale Sent session", outcome, err)
	}
}

func TestAppendUniqueSentKeepsUncertaintyWhenReconciledAppendFails(t *testing.T) {
	outcome, err := runStaleSentAppendScenario(t, false, true)
	if err != nil || outcome != (OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyUnknown}) {
		t.Fatalf("appendUniqueSent() = %#v, %v; want unknown after failed reconciled APPEND", outcome, err)
	}
}

func TestAppendUniqueSentUsesReplacementObservationWithoutSecondAppend(t *testing.T) {
	outcome, err := runStaleSentAppendScenario(t, true, false)
	if err != nil || outcome != (OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyObserved}) {
		t.Fatalf("appendUniqueSent() = %#v, %v; want replacement observation", outcome, err)
	}
}

func runStaleSentAppendScenario(t *testing.T, replacementHasCopy, replacementAppendFails bool) (OperationOutcome, error) {
	t.Helper()
	certificate, roots := localCertificate(t, "localhost")
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	previousTLS, previousDial := runtimeTLSConfig, runtimeDialContext
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	runtimeDialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
	}
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		secured := connection.(*tls.Conn)
		reader := bufio.NewReader(secured)
		_, _ = io.WriteString(secured, "* OK replacement fixture\r\n")
		for _, response := range []string{
			"* CAPABILITY IMAP4rev1 AUTH=PLAIN UIDPLUS\r\n%s OK capability\r\n",
			"%s OK logged in\r\n",
			"* CAPABILITY IMAP4rev1 AUTH=PLAIN UIDPLUS\r\n%s OK post-auth capability\r\n",
		} {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				return
			}
			tag := strings.Fields(line)[0]
			_, _ = io.WriteString(secured, strings.ReplaceAll(response, "%s", tag))
		}
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				return
			}
			fields := strings.Fields(line)
			if len(fields) == 0 {
				return
			}
			tag := fields[0]
			switch {
			case strings.Contains(line, " SELECT "):
				_, _ = io.WriteString(secured, "* OK [UIDVALIDITY 7] selected\r\n"+tag+" OK selected\r\n")
			case strings.Contains(line, "UID SEARCH HEADER Message-ID"):
				if replacementHasCopy {
					_, _ = io.WriteString(secured, "* SEARCH 4\r\n")
				}
				_, _ = io.WriteString(secured, tag+" OK searched\r\n")
				if replacementHasCopy {
					return
				}
			case strings.Contains(line, " APPEND "):
				marker := strings.LastIndex(line, "{")
				if marker < 0 || !strings.HasSuffix(strings.TrimSpace(line), "}") {
					return
				}
				length, parseErr := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(line[marker+1:]), "}"))
				if parseErr != nil || length <= 0 {
					return
				}
				_, _ = io.WriteString(secured, "+ ready\r\n")
				payload := make([]byte, length+2)
				if _, readErr := io.ReadFull(reader, payload); readErr != nil {
					return
				}
				if replacementAppendFails {
					_, _ = io.WriteString(secured, tag+" BAD append failed\r\n")
					return
				}
				_, _ = io.WriteString(secured, tag+" OK [APPENDUID 7 4] appended\r\n")
				return
			default:
				_, _ = io.WriteString(secured, tag+" BAD unexpected\r\n")
			}
		}
	}()
	t.Cleanup(func() {
		runtimeTLSConfig, runtimeDialContext = previousTLS, previousDial
		_ = listener.Close()
		select {
		case <-serverDone:
		case <-time.After(time.Second):
			t.Error("replacement IMAP server did not stop during cleanup")
		}
	})

	staleReady := make(chan struct{})
	staleClient, closeStale := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				return
			}
			fields := strings.Fields(line)
			if len(fields) == 0 {
				return
			}
			tag := fields[0]
			switch {
			case strings.Contains(line, " LIST "):
				_, _ = io.WriteString(connection, "* LIST (\\Sent) \"/\" Sent\r\n"+tag+" OK listed\r\n")
			case strings.Contains(line, " SELECT "):
				_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 7] selected\r\n"+tag+" OK selected\r\n")
			case strings.Contains(line, "UID SEARCH HEADER Message-ID"):
				_, _ = io.WriteString(connection, tag+" OK searched\r\n")
				close(staleReady)
				_ = connection.Close()
				return
			default:
				_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
			}
		}
	})
	defer closeStale()
	runtime := &liveRuntime{s: &session{config: SessionConfig{
		Provider: ProviderGeneric, IMAPUsername: "fixture-user",
		Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: uint16(listener.Addr().(*net.TCPAddr).Port), Security: TransportImplicitTLS}, SentPolicy: SentAppendRequired},
	}, secret: []byte("fixture-secret")}, imapSession: staleClient}
	defer runtime.Close()
	submission := SubmitOperation{MessageID: "<stale-sent-copy@example.invalid>", Message: []byte("Message-ID: <stale-sent-copy@example.invalid>\r\n\r\nbody\r\n"), EnvelopeFrom: "from@example.invalid", Recipients: []string{"to@example.invalid"}}
	done := make(chan struct{})
	go func() {
		<-staleReady
		close(done)
	}()
	outcome, err := runtime.appendUniqueSent(context.Background(), submission)
	<-done
	return outcome, err
}

// TestSentObservationFailureNeverAppends catches the one unsafe branch where
// an inconclusive Message-ID search could be mistaken for proof that Sent is
// absent and cause a duplicate APPEND.
func TestAcceptedSubmissionCannotBeDowngradedByQuitOrSentCopyFailure(t *testing.T) {
	if row, ok := parseList("* LIST (\\Sent) \"/\" SentStore"); !ok || row.SpecialUse != SpecialUseSent {
		t.Fatalf("sent LIST parse = %#v, %t", row, ok)
	}
	appendSeen := make(chan struct{}, 1)
	client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			switch {
			case strings.Contains(line, " LIST "):
				_, _ = io.WriteString(connection, "* LIST (\\Sent) \"/\" SentStore\r\n"+tag+" OK list\r\n")
			case strings.Contains(line, " SELECT "):
				_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 7] valid\r\n"+tag+" OK selected\r\n")
			case strings.Contains(line, "UID SEARCH HEADER Message-ID"):
				_, _ = io.WriteString(connection, tag+" BAD search unavailable\r\n")
			case strings.Contains(line, " APPEND "):
				appendSeen <- struct{}{}
				_, _ = io.WriteString(connection, tag+" BAD append must not happen\r\n")
			default:
				_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
			}
		}
	})
	defer closeClient()
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
	submission := SubmitOperation{MessageID: "<sent-observation@example.invalid>", Message: []byte("Message-ID: <sent-observation@example.invalid>\r\n\r\nbody")}
	outcome, err := runtime.appendUniqueSent(context.Background(), submission)
	if err != nil || outcome != (OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyUnknown}) {
		t.Fatalf("appendUniqueSent() = %#v, %v", outcome, err)
	}
	select {
	case <-appendSeen:
		t.Fatal("Sent observation failure fell through to APPEND")
	default:
	}
}

// TestLazyPartDescriptorsRetainSynchronizedMetadata catches treating inline
// Content-ID parts as disposable and dropping their identity before Task 6 can
// hydrate them lazily.
func TestLazyPartDescriptorsRetainSynchronizedMetadata(t *testing.T) {
	message, err := NormalizeMIMEMessage(strings.NewReader("Content-Type: multipart/related; boundary=parts\r\n\r\n--parts\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<img src=\\\"cid:logo@example.invalid\\\">\r\n--parts\r\nContent-Type: image/png\r\nContent-Disposition: inline\r\nContent-ID: <logo@example.invalid>\r\n\r\nPNG\r\n--parts--\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(message.Parts) != 1 || message.Parts[0] != (PartDescriptor{Path: "2", Filename: "Attachment", MIMEType: "image/png", Disposition: DispositionInline, ContentID: "<logo@example.invalid>"}) {
		t.Fatalf("Parts = %#v", message.Parts)
	}
}

// TestMalformedMIMEPartDoesNotBlockLaterUIDsOrReturnEncodedBytes ensures a
// bad lazy attachment fails only when it is hydrated, and that another
// synchronized message still exposes decoded transfer bytes rather than the
// wire's base64 representation.
func TestMalformedMIMEPartDoesNotBlockLaterUIDsOrReturnEncodedBytes(t *testing.T) {
	bad, err := NormalizeMIMEMessage(strings.NewReader("Content-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: application/octet-stream; name=bad.bin\r\nContent-Disposition: attachment; filename=bad.bin\r\nContent-Transfer-Encoding: base64\r\n\r\n%%%\r\n--x--\r\n"))
	if err != nil || len(bad.Parts) != 1 {
		t.Fatalf("malformed synchronization = %#v, %v", bad, err)
	}
	badPart := newDecodedFetchedPart(strings.NewReader("%%%"), bad.Parts[0], 1024, nil, bad.partTransferEncoding("1"))
	if _, err := io.ReadAll(badPart); !errors.Is(err, ErrProtocol) {
		t.Fatalf("malformed attachment error = %v, want ErrProtocol", err)
	}

	good, err := NormalizeMIMEMessage(strings.NewReader("Content-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: application/octet-stream; name=good.bin\r\nContent-Disposition: attachment; filename=good.bin\r\nContent-Transfer-Encoding: base64\r\n\r\nSGVsbG8=\r\n--x--\r\n"))
	if err != nil || len(good.Parts) != 1 {
		t.Fatalf("later synchronization = %#v, %v", good, err)
	}
	goodPart := newDecodedFetchedPart(strings.NewReader("SGVsbG8="), good.Parts[0], 1024, nil, good.partTransferEncoding("1"))
	decoded, err := io.ReadAll(goodPart)
	if err != nil || string(decoded) != "Hello" {
		t.Fatalf("decoded attachment = %q, %v", decoded, err)
	}
}

// TestDependencyPinsRemainExactAndThirdPartyTypesDoNotEscape keeps the four
// provider transport/parser dependencies pinned to the accepted direct module
// versions and verifies the exported session seam contains only local types.
func TestDependencyPinsRemainExactAndThirdPartyTypesDoNotEscape(t *testing.T) {
	module, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for _, pin := range []string{
		"github.com/emersion/go-imap/v2 v2.0.0-beta.8",
		"github.com/emersion/go-message v0.18.2",
		"github.com/emersion/go-sasl v0.0.0-20241020182733-b788ff22d5a6",
		"github.com/emersion/go-smtp v0.24.0",
	} {
		if !bytes.Contains(module, []byte(pin)) {
			t.Fatalf("go.mod does not retain exact provider pin %q", pin)
		}
	}
	seam := reflect.TypeOf((*ProviderSession)(nil)).Elem()
	for index := 0; index < seam.NumMethod(); index++ {
		if strings.Contains(seam.Method(index).Type.String(), "github.com/") {
			t.Fatalf("ProviderSession method %s leaks a third-party type: %s", seam.Method(index).Name, seam.Method(index).Type)
		}
	}
}

func authenticatedFixtureIMAP(t *testing.T, afterAuth func(*bufio.Reader, net.Conn)) (*imapwire.Client, func()) {
	return authenticatedFixtureIMAPWithCapabilities(t, "IMAP4rev1 AUTH=XOAUTH2 CONDSTORE UIDPLUS", afterAuth)
}

func authenticatedFixtureIMAPWithCapabilities(t *testing.T, capabilities string, afterAuth func(*bufio.Reader, net.Conn)) (*imapwire.Client, func()) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer serverConn.Close()
		reader := bufio.NewReader(serverConn)
		_, _ = io.WriteString(serverConn, "* OK fixture\r\n")
		for _, response := range []string{
			"* CAPABILITY " + capabilities + "\r\n%s OK capability\r\n",
			"%s OK logged in\r\n",
			"* CAPABILITY " + capabilities + "\r\n%s OK post-auth capability\r\n",
		} {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			_, _ = io.WriteString(serverConn, strings.ReplaceAll(response, "%s", tag))
		}
		afterAuth(reader, serverConn)
	}()
	client, err := imapwire.Authenticate(context.Background(), clientConn, "fixture-user", "fixture-secret", false)
	if err != nil {
		_ = clientConn.Close()
		t.Fatal(err)
	}
	return client, func() {
		_ = client.Close()
		<-done
	}
}

func ownerHeld(key sessionOwnerKey) bool {
	sessionOwners.Lock()
	defer sessionOwners.Unlock()
	_, held := sessionOwners.refs[key]
	return held
}

type drainingRuntime struct {
	entered     chan struct{}
	release     chan struct{}
	closeCalled chan struct{}
	closeOnce   sync.Once
}

func (r *drainingRuntime) DiscoverMailboxes(context.Context) (MailboxCatalog, error) {
	close(r.entered)
	<-r.release
	return MailboxCatalog{}, nil
}
func (*drainingRuntime) Synchronize(context.Context, SyncRequest) (SyncPage, error) {
	return SyncPage{}, nil
}
func (*drainingRuntime) FetchPart(context.Context, PartRequest) (FetchedPart, error) { return nil, nil }
func (*drainingRuntime) Apply(context.Context, Operation) (OperationOutcome, error) {
	return OperationOutcome{}, nil
}
func (*drainingRuntime) WaitForChange(context.Context, ChangeRequest) (ChangeSignal, error) {
	return ChangeSignal{}, nil
}
func (r *drainingRuntime) Close() error {
	r.closeOnce.Do(func() { close(r.closeCalled) })
	return nil
}

type closeSignalReader struct {
	io.Reader
	closed chan struct{}
	once   sync.Once
}

func (r *closeSignalReader) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

type heldPartRuntime struct {
	part        FetchedPart
	closeCalled chan struct{}
	once        sync.Once
}

func (*heldPartRuntime) DiscoverMailboxes(context.Context) (MailboxCatalog, error) {
	return MailboxCatalog{}, nil
}
func (*heldPartRuntime) Synchronize(context.Context, SyncRequest) (SyncPage, error) {
	return SyncPage{}, nil
}
func (r *heldPartRuntime) FetchPart(context.Context, PartRequest) (FetchedPart, error) {
	return r.part, nil
}
func (*heldPartRuntime) Apply(context.Context, Operation) (OperationOutcome, error) {
	return OperationOutcome{}, nil
}
func (*heldPartRuntime) WaitForChange(context.Context, ChangeRequest) (ChangeSignal, error) {
	return ChangeSignal{}, nil
}
func (r *heldPartRuntime) Close() error {
	r.once.Do(func() { close(r.closeCalled) })
	return nil
}
