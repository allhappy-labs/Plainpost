package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// scriptedCommander answers IMAP commands from a table; unknown commands fail like a NO.
type scriptedCommander struct {
	folders      map[string]bool
	delimiter    string // "" means NIL
	refuse       map[string]bool
	listErr      error // when set, every mailbox LIST fails with it
	createErr    error // when set, every CREATE fails with it
	subscribeErr error // when set, every SUBSCRIBE fails with it
	subscribed   []string
	commands     []string
}

func (s *scriptedCommander) Command(_ context.Context, command string) ([]string, error) {
	s.commands = append(s.commands, command)
	delimiter := `"` + s.delimiter + `"`
	if s.delimiter == "" {
		delimiter = "NIL"
	}
	switch {
	case command == `LIST "" ""`:
		return []string{`* LIST (\Noselect) ` + delimiter + ` ""`}, nil
	case strings.HasPrefix(command, `LIST "" `):
		if s.listErr != nil {
			return nil, s.listErr
		}
		name := strings.Trim(strings.TrimPrefix(command, `LIST "" `), `"`)
		if s.folders[name] {
			return []string{`* LIST () ` + delimiter + ` "` + name + `"`}, nil
		}
		return nil, nil
	case strings.HasPrefix(command, "CREATE "):
		name := strings.Trim(strings.TrimPrefix(command, "CREATE "), `"`)
		if s.createErr != nil {
			return nil, s.createErr
		}
		if s.refuse[name] {
			return nil, errors.New("NO")
		}
		s.folders[name] = true
		return nil, nil
	case strings.HasPrefix(command, "SUBSCRIBE "):
		if s.subscribeErr != nil {
			return nil, s.subscribeErr
		}
		s.subscribed = append(s.subscribed, strings.Trim(strings.TrimPrefix(command, "SUBSCRIBE "), `"`))
		return nil, nil
	}
	return nil, errors.New("BAD")
}

func (s *scriptedCommander) created() []string {
	var names []string
	for _, command := range s.commands {
		if name, ok := strings.CutPrefix(command, "CREATE "); ok {
			names = append(names, name)
		}
	}
	return names
}

func TestEnsureIMAPMailboxUsesTheDelimiterAndFallsBackUnderINBOX(t *testing.T) {
	slash := &scriptedCommander{folders: map[string]bool{}, delimiter: "/"}
	if name, err := ensureIMAPMailbox(context.Background(), slash, []string{"Plainpost", "Snoozed"}, true); err != nil || name != "Plainpost/Snoozed" {
		t.Fatalf("slash = %q, %v", name, err)
	}
	dot := &scriptedCommander{folders: map[string]bool{}, delimiter: ".", refuse: map[string]bool{"Plainpost.Snoozed": true}}
	if name, err := ensureIMAPMailbox(context.Background(), dot, []string{"Plainpost", "Snoozed"}, true); err != nil || name != "INBOX.Plainpost.Snoozed" {
		t.Fatalf("dot under INBOX = %q, %v", name, err)
	}
	existing := &scriptedCommander{folders: map[string]bool{"Plainpost/Snoozed": true}, delimiter: "/"}
	if name, err := ensureIMAPMailbox(context.Background(), existing, []string{"Plainpost", "Snoozed"}, true); err != nil || name != "Plainpost/Snoozed" {
		t.Fatalf("existing = %q, %v", name, err)
	}
	if created := existing.created(); len(created) != 0 {
		t.Fatalf("an existing folder is never re-created: %q", existing.commands)
	}
	flat := &scriptedCommander{folders: map[string]bool{}, delimiter: ""}
	if name, err := ensureIMAPMailbox(context.Background(), flat, []string{"Plainpost", "Snoozed"}, true); err != nil || name != "Plainpost-Snoozed" {
		t.Fatalf("flat namespace = %q, %v", name, err)
	}
}

// A folder an earlier run created under INBOX is found before anything is created, so a
// server that now also accepts top-level folders never gets a second Snoozed folder.
func TestEnsureIMAPMailboxFindsEveryCandidateBeforeCreatingOne(t *testing.T) {
	underINBOX := &scriptedCommander{folders: map[string]bool{"INBOX.Plainpost.Snoozed": true}, delimiter: "."}
	if name, err := ensureIMAPMailbox(context.Background(), underINBOX, []string{"Plainpost", "Snoozed"}, true); err != nil || name != "INBOX.Plainpost.Snoozed" {
		t.Fatalf("existing under INBOX = %q, %v", name, err)
	}
	if created := underINBOX.created(); len(created) != 0 {
		t.Fatalf("created %q although the folder exists under INBOX", created)
	}
}

// A CREATE that answers NO because the folder already exists (another worker, or a reply
// lost to the connection) still succeeds: only LIST decides.
func TestEnsureIMAPMailboxTreatsAlreadyExistsAsSuccess(t *testing.T) {
	racing := &racingCommander{scriptedCommander: scriptedCommander{folders: map[string]bool{}, delimiter: "/"}}
	if name, err := ensureIMAPMailbox(context.Background(), racing, []string{"Plainpost", "Snoozed"}, true); err != nil || name != "Plainpost/Snoozed" {
		t.Fatalf("already exists = %q, %v", name, err)
	}
	if created := racing.created(); len(created) != 1 {
		t.Fatalf("CREATE attempts = %q; want exactly one", created)
	}
}

// racingCommander creates the folder itself, then answers the CREATE with NO, as a server
// does when another client created it first.
type racingCommander struct{ scriptedCommander }

func (r *racingCommander) Command(ctx context.Context, command string) ([]string, error) {
	if name, ok := strings.CutPrefix(command, "CREATE "); ok {
		r.commands = append(r.commands, command)
		r.folders[strings.Trim(name, `"`)] = true
		return nil, errors.New("NO [ALREADYEXISTS]")
	}
	return r.scriptedCommander.Command(ctx, command)
}

func TestEnsureIMAPMailboxRefusesWhenNothingCanBeCreated(t *testing.T) {
	refused := &scriptedCommander{folders: map[string]bool{}, delimiter: "/", refuse: map[string]bool{"Plainpost/Snoozed": true, "INBOX/Plainpost/Snoozed": true}}
	_, err := ensureIMAPMailbox(context.Background(), refused, []string{"Plainpost", "Snoozed"}, true)
	var providerError *ProviderError
	if !errors.As(err, &providerError) || providerError.Tag != TagPermission || providerError.Retry != RetryNever {
		t.Fatalf("err = %v; want a permanent permission refusal", err)
	}
}

// A lost connection is provider trouble to retry, never a refusal that fails the snooze.
func TestEnsureIMAPMailboxReportsATransportFailureAsIs(t *testing.T) {
	broken := &scriptedCommander{folders: map[string]bool{}, delimiter: "/", listErr: imapwire.ErrUnavailable}
	_, err := ensureIMAPMailbox(context.Background(), broken, []string{"Plainpost", "Snoozed"}, true)
	if !errors.Is(err, imapwire.ErrUnavailable) {
		t.Fatalf("err = %v; want the transport failure", err)
	}
	if created := broken.created(); len(created) != 0 {
		t.Fatalf("created %q without a successful LIST", created)
	}
	lost := &scriptedCommander{folders: map[string]bool{}, delimiter: "/", createErr: imapwire.ErrUnavailable}
	if _, err := ensureIMAPMailbox(context.Background(), lost, []string{"Plainpost", "Snoozed"}, true); !errors.Is(err, imapwire.ErrUnavailable) {
		t.Fatalf("CREATE lost = %v; want the transport failure", err)
	}
	if created := lost.created(); len(created) != 1 {
		t.Fatalf("CREATE attempts after a lost connection = %q; want one", created)
	}
}

func TestEnsureIMAPMailboxRejectsUnsafeSegments(t *testing.T) {
	for _, segments := range [][]string{nil, {""}, {"a\r\nb"}, {"a/b"}, {"a.b"}, {"a*"}, {"a%"}, {`a"b`}, {`a\b`}, {"a&b"}, {"Zurückgestellt"}, {"a\tb"}} {
		commander := &scriptedCommander{folders: map[string]bool{}, delimiter: "/"}
		if _, err := ensureIMAPMailbox(context.Background(), commander, segments, true); err == nil {
			t.Fatalf("segments %q were accepted", segments)
		}
		if len(commander.commands) != 0 {
			t.Fatalf("segments %q reached the server: %q", segments, commander.commands)
		}
	}
	// A segment holding the server's own delimiter would name a different hierarchy.
	colon := &scriptedCommander{folders: map[string]bool{}, delimiter: ":"}
	if _, err := ensureIMAPMailbox(context.Background(), colon, []string{"a:b"}, true); err == nil || len(colon.created()) != 0 {
		t.Fatalf("a segment holding the delimiter was accepted: %v %q", err, colon.commands)
	}
}

// Gmail labels have no INBOX namespace: a refused label is a refusal, never an INBOX/ label.
func TestEnsureIMAPMailboxSkipsTheINBOXFallbackForGmail(t *testing.T) {
	gmail := &scriptedCommander{folders: map[string]bool{}, delimiter: "/", refuse: map[string]bool{"Plainpost/Snoozed": true}}
	_, err := ensureIMAPMailbox(context.Background(), gmail, []string{"Plainpost", "Snoozed"}, false)
	var providerError *ProviderError
	if !errors.As(err, &providerError) || providerError.Tag != TagPermission {
		t.Fatalf("err = %v; want a refusal", err)
	}
	if created := gmail.created(); len(created) != 1 || created[0] != `"Plainpost/Snoozed"` {
		t.Fatalf("CREATE attempts = %q; want only the top-level label", created)
	}
	for _, command := range gmail.commands {
		if strings.Contains(command, "INBOX") {
			t.Fatalf("Gmail was asked about an INBOX folder: %q", gmail.commands)
		}
	}
}

// A CREATE the server refuses for now (RFC 5530 UNAVAILABLE, INUSE, LIMIT) is retried,
// never the permanent refusal that fails the snooze.
func TestEnsureIMAPMailboxRetriesACreateRefusedForNow(t *testing.T) {
	for _, code := range []string{"UNAVAILABLE", "INUSE", "LIMIT"} {
		busy := &scriptedCommander{folders: map[string]bool{}, delimiter: "/", createErr: &imapwire.TaggedFailure{Code: code}}
		_, err := ensureIMAPMailbox(context.Background(), busy, []string{"Plainpost", "Snoozed"}, true)
		var providerError *ProviderError
		if !errors.As(err, &providerError) || providerError.Tag != TagUnavailable || providerError.Retry != RetrySafe {
			t.Fatalf("%s: err = %v; want a retryable unavailability", code, err)
		}
		if created := busy.created(); len(created) != 1 {
			t.Fatalf("%s: CREATE attempts = %q; want one", code, created)
		}
	}
	// Any other NO still falls through to LIST and the next candidate.
	other := &scriptedCommander{folders: map[string]bool{}, delimiter: "/", createErr: &imapwire.TaggedFailure{Code: "CANNOT"}}
	_, err := ensureIMAPMailbox(context.Background(), other, []string{"Plainpost", "Snoozed"}, true)
	var providerError *ProviderError
	if !errors.As(err, &providerError) || providerError.Tag != TagPermission || len(other.created()) != 2 {
		t.Fatalf("CANNOT: err = %v, created %q; want a refusal after both candidates", err, other.created())
	}
}

func TestSessionCreateMailboxIsUnsupportedWithoutAnIMAPRuntime(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	session := newSessionForRuntime(SessionConfig{Logical: logical, Provider: ProviderGeneric, Generic: &GenericProfile{Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "mail.example.invalid", Port: 993, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "smtp.example.invalid", Port: 587, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, &recordingSessionRuntime{})
	_, err = session.CreateMailbox(context.Background(), []string{"Plainpost", "Snoozed"})
	var providerError *ProviderError
	if !errors.As(err, &providerError) || providerError.Tag != TagUnsupported {
		t.Fatalf("err = %v; want unsupported", err)
	}
}

// TestSessionCreateMailboxCreatesUnderINBOXOverTheWire drives an opened session against a
// loopback TLS server shaped like Dovecot with an INBOX. namespace: "." delimiter, and a
// top-level CREATE refused.
func TestSessionCreateMailboxCreatesUnderINBOXOverTheWire(t *testing.T) {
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
	server := &folderIMAPServer{folders: map[string]bool{"INBOX": true}}
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go server.serve(connection.(*tls.Conn))
		}
	}()
	account, _ := identity.ParseAccountID("77777777-7777-4777-8777-777777777777")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x77}, 32))
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	opened, err := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	creator, ok := opened.(MailboxCreator)
	if !ok {
		t.Fatal("an opened session is not a MailboxCreator")
	}
	for attempt := range 2 {
		name, err := creator.CreateMailbox(context.Background(), []string{"Plainpost", "Snoozed"})
		if err != nil || name != "INBOX.Plainpost.Snoozed" {
			t.Fatalf("attempt %d: CreateMailbox = %q, %v", attempt, name, err)
		}
	}
	if created := server.createdNames(); len(created) != 2 || created[0] != "Plainpost.Snoozed" || created[1] != "INBOX.Plainpost.Snoozed" {
		t.Fatalf("CREATE commands = %q; want one refused top-level attempt, then INBOX., and none on the second call", created)
	}
	// Subscribed once, after it was created, so subscribed-only clients show it.
	if subscribed := server.subscribedNames(); len(subscribed) != 1 || subscribed[0] != "INBOX.Plainpost.Snoozed" {
		t.Fatalf("SUBSCRIBE commands = %q; want the created folder, once", subscribed)
	}
}

// A created folder is subscribed; one that was already there is left as the user has it, and
// a refused SUBSCRIBE doesn't fail the folder, which works unsubscribed.
func TestEnsureIMAPMailboxSubscribesToTheFolderItCreated(t *testing.T) {
	created := &scriptedCommander{folders: map[string]bool{}, delimiter: "/"}
	if name, err := ensureIMAPMailbox(context.Background(), created, []string{"Plainpost", "Snoozed"}, true); err != nil || name != "Plainpost/Snoozed" {
		t.Fatalf("created = %q, %v", name, err)
	}
	if len(created.subscribed) != 1 || created.subscribed[0] != "Plainpost/Snoozed" {
		t.Fatalf("subscribed = %q", created.subscribed)
	}
	existing := &scriptedCommander{folders: map[string]bool{"Plainpost/Snoozed": true}, delimiter: "/"}
	if _, err := ensureIMAPMailbox(context.Background(), existing, []string{"Plainpost", "Snoozed"}, true); err != nil || len(existing.subscribed) != 0 {
		t.Fatalf("existing: %v, subscribed %q", err, existing.subscribed)
	}
	refused := &scriptedCommander{folders: map[string]bool{}, delimiter: "/", subscribeErr: &imapwire.TaggedFailure{Code: "CANNOT"}}
	if name, err := ensureIMAPMailbox(context.Background(), refused, []string{"Plainpost", "Snoozed"}, true); err != nil || name != "Plainpost/Snoozed" {
		t.Fatalf("a refused SUBSCRIBE = %q, %v; want the folder anyway", name, err)
	}
	lost := &scriptedCommander{folders: map[string]bool{}, delimiter: "/", subscribeErr: imapwire.ErrUnavailable}
	if name, err := ensureIMAPMailbox(context.Background(), lost, []string{"Plainpost", "Snoozed"}, true); err != nil || name != "Plainpost/Snoozed" {
		t.Fatalf("a SUBSCRIBE lost to the connection = %q, %v; want the folder anyway", name, err)
	}
}

type folderIMAPServer struct {
	mu         sync.Mutex
	folders    map[string]bool
	created    []string
	subscribed []string
}

func (s *folderIMAPServer) subscribedNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.subscribed...)
}

func (s *folderIMAPServer) createdNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.created...)
}

func (s *folderIMAPServer) serve(connection *tls.Conn) {
	defer connection.Close()
	_ = connection.Handshake()
	reader := bufio.NewReader(connection)
	_, _ = io.WriteString(connection, "* OK local\r\n")
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 3)
		if len(fields) < 2 {
			return
		}
		tag, verb, rest := fields[0], strings.ToUpper(fields[1]), ""
		if len(fields) == 3 {
			rest = fields[2]
		}
		switch verb {
		case "CAPABILITY":
			_, _ = io.WriteString(connection, "* CAPABILITY IMAP4rev1 MOVE UIDPLUS\r\n"+tag+" OK capability\r\n")
		case "LOGIN", "AUTHENTICATE":
			_, _ = io.WriteString(connection, tag+" OK authenticated\r\n")
		case "LIST":
			reference, remainder, ok := parseIMAPQuoted(rest)
			if !ok || reference != "" {
				_, _ = io.WriteString(connection, tag+" BAD list\r\n")
				continue
			}
			name, _, ok := parseIMAPQuoted(strings.TrimPrefix(remainder, " "))
			if !ok {
				_, _ = io.WriteString(connection, tag+" BAD list\r\n")
				continue
			}
			s.mu.Lock()
			exists := s.folders[name]
			s.mu.Unlock()
			switch {
			case name == "":
				_, _ = io.WriteString(connection, "* LIST (\\Noselect) \".\" \"\"\r\n")
			case exists:
				_, _ = io.WriteString(connection, "* LIST (\\HasNoChildren) \".\" "+imapwire.Quote(name)+"\r\n")
			}
			_, _ = io.WriteString(connection, tag+" OK listed\r\n")
		case "CREATE":
			name, _, ok := parseIMAPQuoted(rest)
			s.mu.Lock()
			s.created = append(s.created, name)
			allowed := ok && strings.HasPrefix(name, "INBOX.")
			if allowed {
				s.folders[name] = true
			}
			s.mu.Unlock()
			if allowed {
				_, _ = io.WriteString(connection, tag+" OK created\r\n")
			} else {
				_, _ = io.WriteString(connection, tag+" NO [CANNOT] Namespace not found\r\n")
			}
		case "SUBSCRIBE":
			name, _, ok := parseIMAPQuoted(rest)
			s.mu.Lock()
			exists := ok && s.folders[name]
			if exists {
				s.subscribed = append(s.subscribed, name)
			}
			s.mu.Unlock()
			if exists {
				_, _ = io.WriteString(connection, tag+" OK subscribed\r\n")
			} else {
				_, _ = io.WriteString(connection, tag+" NO [NONEXISTENT] no such mailbox\r\n")
			}
		case "LOGOUT":
			_, _ = io.WriteString(connection, "* BYE\r\n"+tag+" OK logout\r\n")
			return
		default:
			_, _ = io.WriteString(connection, tag+" BAD unknown\r\n")
		}
	}
}
