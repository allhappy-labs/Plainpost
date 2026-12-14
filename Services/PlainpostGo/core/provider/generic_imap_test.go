package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// purelymailCapabilities is exactly what Purelymail's IMAP server advertises
// (read live, without logging in): no LIST-EXTENDED and no SPECIAL-USE.
const purelymailCapabilities = "IMAP4rev1 LITERAL+ CHILDREN I18NLEVEL=1 NAMESPACE IDLE ENABLE CONDSTORE QRESYNC ANNOTATION AUTH=PLAIN SASL-IR RIGHTS= WITHIN ESEARCH ESORT SEARCHRES SORT MOVE UIDPLUS UNSELECT COMPRESS=DEFLATE"

// purelymailListResponse is a plain LIST "" "*" answer without special-use
// flags, with one name sent as a literal and one in modified UTF-7.
const purelymailListResponse = "* LIST (\\HasNoChildren) \"/\" \"INBOX\"\r\n" +
	"* LIST (\\HasNoChildren) \"/\" \"Sent\"\r\n" +
	"* LIST (\\HasNoChildren) \"/\" \"Drafts\"\r\n" +
	"* LIST (\\HasNoChildren) \"/\" \"Trash\"\r\n" +
	"* LIST (\\HasNoChildren) \"/\" \"Archive\"\r\n" +
	"* LIST (\\HasNoChildren) \"/\" \"Spam\"\r\n" +
	"* LIST (\\HasNoChildren) \"/\" {13}\r\nTravel \"2026\"\r\n" +
	"* LIST (\\HasNoChildren) \"/\" \"&AMk-t&AOk-\"\r\n"

// purelymailServer is a loopback IMAP peer shaped like Purelymail: it BADs
// syntax it does not know (LIST ... RETURN), then hangs up with BYE.
type purelymailServer struct {
	t            *testing.T
	listener     net.Listener
	roots        *x509.CertPool
	certificate  tls.Certificate
	capabilities string
	startTLS     bool
	list         string
	messages     int
	// byeEveryLogin, when nonzero, hangs up on every Nth LOGIN.
	byeEveryLogin int
	// selectAnswer, when set, is the tagged answer to every SELECT.
	selectAnswer string
	// oversizedUID, when set, has a display body over the sync body limit.
	oversizedUID string

	mu       sync.Mutex
	logins   int
	commands []string
	clients  sync.WaitGroup
}

func startPurelymailServer(t *testing.T, configure func(*purelymailServer)) *purelymailServer {
	t.Helper()
	certificate, roots := localCertificate(t, "localhost")
	server := &purelymailServer{t: t, roots: roots, certificate: certificate, capabilities: purelymailCapabilities, list: purelymailListResponse, messages: 3}
	if configure != nil {
		configure(server)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server.listener = listener
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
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
		runtimeTLSConfig = previousTLS
	})
	return server
}

func (server *purelymailServer) port() uint16 {
	return uint16(server.listener.Addr().(*net.TCPAddr).Port)
}

func (server *purelymailServer) loginCount() int {
	server.mu.Lock()
	defer server.mu.Unlock()
	return server.logins
}

func (server *purelymailServer) seen() []string {
	server.mu.Lock()
	defer server.mu.Unlock()
	return append([]string(nil), server.commands...)
}

func (server *purelymailServer) serve(raw net.Conn) {
	defer raw.Close()
	var connection net.Conn = raw
	if server.startTLS {
		_, _ = io.WriteString(raw, "* OK PM IMAP ready\r\n")
		reader := bufio.NewReader(raw)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				return
			}
			if strings.EqualFold(fields[1], "CAPABILITY") {
				_, _ = io.WriteString(raw, "* CAPABILITY "+server.capabilities+" STARTTLS\r\n"+fields[0]+" OK CAPABILITY completed.\r\n")
				continue
			}
			if !strings.EqualFold(fields[1], "STARTTLS") {
				_, _ = io.WriteString(raw, fields[0]+" BAD TLS required\r\n* BYE Unknown command.\r\n")
				return
			}
			_, _ = io.WriteString(raw, fields[0]+" OK Begin TLS negotiation now.\r\n")
			break
		}
		secured := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{server.certificate}, MinVersion: tls.VersionTLS12})
		if err := secured.Handshake(); err != nil {
			return
		}
		connection = secured
	} else {
		secured := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{server.certificate}, MinVersion: tls.VersionTLS12})
		if err := secured.Handshake(); err != nil {
			return
		}
		connection = secured
		_, _ = io.WriteString(connection, "* OK PM IMAP ready\r\n")
	}
	reader := bufio.NewReader(connection)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return
		}
		tag, verb := fields[0], strings.ToUpper(fields[1])
		server.mu.Lock()
		server.commands = append(server.commands, strings.TrimPrefix(line, tag+" "))
		server.mu.Unlock()
		write := func(value string) { _, _ = io.WriteString(connection, value) }
		switch {
		case verb == "CAPABILITY":
			write("* CAPABILITY " + server.capabilities + "\r\n" + tag + " OK CAPABILITY completed.\r\n")
		case verb == "ENABLE":
			write("* ENABLED QRESYNC\r\n" + tag + " OK ENABLE completed.\r\n")
		case verb == "LOGIN":
			server.mu.Lock()
			server.logins++
			bye := server.byeEveryLogin > 0 && server.logins%server.byeEveryLogin == 0
			server.mu.Unlock()
			if bye {
				write("* BYE Too many connections, try again later.\r\n")
				return
			}
			write(tag + " OK Logged in.\r\n")
		case verb == "LIST" && strings.Contains(strings.ToUpper(line), "RETURN"):
			write(tag + " BAD Error in IMAP command LIST: Unknown argument\r\n* BYE Unknown command.\r\n")
			return
		case verb == "LIST":
			write(server.list + tag + " OK LIST completed.\r\n")
		case verb == "SELECT":
			if server.selectAnswer != "" {
				write(tag + " " + server.selectAnswer + "\r\n")
				continue
			}
			write("* FLAGS (\\Answered \\Flagged \\Deleted \\Seen \\Draft)\r\n* " + strconv.Itoa(server.messages) + " EXISTS\r\n* OK [UIDVALIDITY 7] UIDs valid\r\n* OK [UIDNEXT " + strconv.Itoa(server.messages+1) + "] Predicted next UID\r\n" + tag + " OK [READ-WRITE] Select completed.\r\n")
		case verb == "UID" && len(fields) > 2 && strings.EqualFold(fields[2], "SEARCH"):
			uids := make([]string, 0, server.messages)
			for uid := 1; uid <= server.messages; uid++ {
				uids = append(uids, strconv.Itoa(uid))
			}
			write("* SEARCH " + strings.Join(uids, " ") + "\r\n" + tag + " OK Search completed.\r\n")
		case verb == "UID" && len(fields) > 3 && strings.EqualFold(fields[2], "FETCH"):
			uid := fields[3]
			upper := strings.ToUpper(line)
			switch {
			case strings.Contains(upper, "BODYSTRUCTURE"):
				write("* " + uid + " FETCH (UID " + uid + " FLAGS (\\Seen) INTERNALDATE \"10-Aug-2026 12:34:56 +0000\" BODYSTRUCTURE (\"TEXT\" \"PLAIN\" (\"CHARSET\" \"utf-8\") NIL NIL \"7BIT\" 5 1 NIL NIL NIL NIL))\r\n" + tag + " OK Fetch completed.\r\n")
			case strings.Contains(upper, "BODY.PEEK[HEADER]"):
				header := "From: Ada <ada@example.test>\r\nTo: Bob <bob@example.test>\r\nSubject: Message " + uid + "\r\nMessage-ID: <" + uid + "@example.test>\r\nDate: Mon, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"
				write("* " + uid + " FETCH (UID " + uid + " BODY[HEADER] {" + strconv.Itoa(len(header)) + "}\r\n" + header + ")\r\n" + tag + " OK Fetch completed.\r\n")
			case strings.Contains(upper, "BODY.PEEK[1]") && uid == server.oversizedUID:
				body := strings.Repeat("a", 2*maxTextBytes+8192)
				write("* " + uid + " FETCH (UID " + uid + " BODY[1] {" + strconv.Itoa(len(body)) + "}\r\n" + body + ")\r\n" + tag + " OK Fetch completed.\r\n")
			case strings.Contains(upper, "BODY.PEEK[1]"):
				write("* " + uid + " FETCH (UID " + uid + " BODY[1] {5}\r\nhello)\r\n" + tag + " OK Fetch completed.\r\n")
			default:
				write(tag + " BAD Unknown FETCH\r\n* BYE Unknown command.\r\n")
				return
			}
		case verb == "LOGOUT":
			write("* BYE Logging out\r\n" + tag + " OK Logout completed.\r\n")
			return
		case verb == "NOOP":
			write(tag + " OK NOOP completed.\r\n")
		default:
			write(tag + " BAD Unknown command.\r\n* BYE Unknown command.\r\n")
			return
		}
	}
}

func purelymailSessionConfig(t *testing.T, server *purelymailServer, logicalByte byte) SessionConfig {
	t.Helper()
	security := TransportImplicitTLS
	if server.startTLS {
		security = TransportSTARTTLS
	}
	account, _ := identity.ParseAccountID("93939393-9393-4393-8393-939393939393")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{logicalByte}, 32))
	return SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "ada@example.test", SMTPUsername: "ada@example.test", Generic: &GenericProfile{
		Authentication: AuthenticationPassword, IMAP: Endpoint{Host: "localhost", Port: server.port(), Security: security}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportImplicitTLS},
		SentPolicy: SentAppendRequired, Overrides: MailboxOverrides{SentID: "Sent", TrashID: "Trash"}, ProviderIdentity: "ada@example.test",
	}}
}

// The import discovers a Purelymail account through the real temporary session:
// a plain LIST (the server has no LIST-EXTENDED or SPECIAL-USE), roles from the
// paths the app sent, and a Junk folder found by name.
func TestImportIMAPDiscoversAPurelymailAccount(t *testing.T) {
	server := startPurelymailServer(t, nil)
	opener, err := NewOpener(GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	repository := newRecordingImportRepository()
	importer := newTestProviderImport(t, newRecordingSecretStore(), repository, &fakeGoogle{})
	importer.discoverGeneric = func(ctx context.Context, config SessionConfig, password []byte) (MailboxCatalog, error) {
		return discoverGenericMailboxCatalog(ctx, config, password, opener)
	}
	request := testIMAPImport(t)
	request.Profile.IMAP = Endpoint{Host: "localhost", Port: server.port(), Security: TransportImplicitTLS}
	request.Profile.Overrides = MailboxOverrides{SentID: "Sent", TrashID: "Trash"}
	request.Roles = map[SpecialUse]string{SpecialUseInbox: "INBOX", SpecialUseSent: "Sent", SpecialUseDrafts: "Drafts", SpecialUseTrash: "Trash", SpecialUseArchive: "Archive"}
	outcome, err := importer.ImportIMAP(context.Background(), testAccount(t), request)
	if err != nil {
		t.Fatalf("ImportIMAP() = %v; commands %q", err, server.seen())
	}
	roles := map[SpecialUse]string{}
	for _, mailbox := range repository.records[testLogical(t)].Catalog.Mailboxes {
		roles[mailbox.SpecialUse] = mailbox.ID
	}
	want := map[SpecialUse]string{SpecialUseInbox: "INBOX", SpecialUseSent: "Sent", SpecialUseDrafts: "Drafts", SpecialUseTrash: "Trash", SpecialUseArchive: "Archive", SpecialUseJunk: "Spam"}
	if outcome.State != ImportStateCreated || !reflect.DeepEqual(roles, want) {
		t.Fatalf("outcome = %+v roles %v; want %v", outcome, roles, want)
	}
	for _, command := range server.seen() {
		if strings.Contains(strings.ToUpper(command), "RETURN") {
			t.Fatalf("sent %q to a server without LIST-EXTENDED", command)
		}
	}
}

// A server that advertises SPECIAL-USE and LIST-EXTENDED after login is asked for
// the special-use flags; one that does not is sent a plain LIST.
func TestDiscoverMailboxesAsksForSpecialUseOnlyWhenAdvertised(t *testing.T) {
	for _, test := range []struct {
		capabilities string
		want         string
	}{
		{purelymailCapabilities, `LIST "" "*"`},
		{purelymailCapabilities + " SPECIAL-USE", `LIST "" "*"`},
		{purelymailCapabilities + " LIST-EXTENDED SPECIAL-USE", `LIST "" "*" RETURN (SPECIAL-USE)`},
	} {
		var command string
		client, closeClient := authenticatedFixtureIMAPWithCapabilities(t, test.capabilities, func(reader *bufio.Reader, connection net.Conn) {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			fields := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 2)
			command = fields[1]
			_, _ = io.WriteString(connection, "* LIST (\\HasNoChildren) \"/\" INBOX\r\n"+fields[0]+" OK listed\r\n")
			_, _ = reader.ReadString('\n')
		})
		runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}, imapSession: client}
		if _, err := runtime.DiscoverMailboxes(context.Background()); err != nil {
			t.Fatal(err)
		}
		closeClient()
		if command != test.want {
			t.Fatalf("capabilities %q: sent %q, want %q", test.capabilities, command, test.want)
		}
	}
}

// LIST names arrive quoted, as atoms, as literals and in modified UTF-7. The ID
// stays the raw name every command needs; the display name is decoded. A line
// the parser cannot read, a duplicate, and an over-long name are each skipped
// alone, extended data after a name is ignored, and of two mailboxes flagged
// with the same special use the first keeps it.
func TestDiscoverMailboxesReadsLiteralAndModifiedUTF7Names(t *testing.T) {
	long := strings.Repeat("x", maxIdentifierBytes+1)
	response := "* LIST (\\HasNoChildren) \"/\" \"INBOX\"\r\n" +
		"* LIST (\\HasNoChildren) \"/\" {13}\r\nTravel \"2026\"\r\n" +
		"* LIST (\\HasNoChildren) \"/\" \"&AMk-t&AOk-\"\r\n" +
		"* LIST (\\HasNoChildren) \"/\" \"Projects/&ZeVnLIqe-\"\r\n" +
		"* LIST (\\HasNoChildren) \"/\" \"Tom &- Jerry\"\r\n" +
		"* LIST (\\HasNoChildren \\Sent) \"/\" \"Sent\" (\"CHILDINFO\" (\"SUBSCRIBED\"))\r\n" +
		"* LIST (\\HasNoChildren \\Sent) \"/\" \"Sent Messages\"\r\n" +
		"* LIST (\\HasNoChildren) \"/\" \"Broken\\qEscape\"\r\n" +
		"* LIST (\\HasNoChildren) \"/\" \"INBOX\"\r\n" +
		"* LIST (\\HasNoChildren) \"/\" \"" + long + "\"\r\n" +
		"* LIST (\\HasNoChildren) \"/\" \"Bad &Jjo\"\r\n"
	catalog, err := discoverFixtureMailboxes(t, response)
	if err != nil {
		t.Fatal(err)
	}
	want := []ProviderMailboxDescriptor{
		{ID: "INBOX", DisplayName: "INBOX", Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: `Travel "2026"`, DisplayName: `Travel "2026"`, Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: "&AMk-t&AOk-", DisplayName: "Été", Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: "Projects/&ZeVnLIqe-", DisplayName: "Projects/日本語", Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: "Tom &- Jerry", DisplayName: "Tom & Jerry", Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: "Sent", DisplayName: "Sent", Selectable: true, SpecialUse: SpecialUseSent, Delimiter: "/"},
		{ID: "Sent Messages", DisplayName: "Sent Messages", Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: "Bad &Jjo", DisplayName: "Bad &Jjo", Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
	}
	if !reflect.DeepEqual(catalog.Mailboxes, want) {
		t.Fatalf("catalog = %#v\nwant %#v", catalog.Mailboxes, want)
	}
}

// A provider with more mailboxes than the catalog holds keeps the first ones
// instead of failing discovery.
func TestDiscoverMailboxesKeepsTheFirstMailboxesOfAnOverlongList(t *testing.T) {
	var response strings.Builder
	for index := range maxCatalogRows + 10 {
		response.WriteString("* LIST (\\HasNoChildren) \"/\" \"Folder " + strconv.Itoa(index) + "\"\r\n")
	}
	catalog, err := discoverFixtureMailboxes(t, response.String())
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Mailboxes) != maxCatalogRows || catalog.Mailboxes[0].ID != "Folder 0" {
		t.Fatalf("catalog has %d mailboxes, first %q", len(catalog.Mailboxes), catalog.Mailboxes[0].ID)
	}
}

// A generic account's Sent and Trash are the paths it was imported with, even on
// a server that flags none (Purelymail) or flags another mailbox.
func TestGenericDiscoveryTakesSentAndTrashFromTheImportedRoles(t *testing.T) {
	response := "* LIST (\\HasNoChildren) \"/\" \"INBOX\"\r\n" +
		"* LIST (\\HasNoChildren \\Sent) \"/\" \"Old Sent\"\r\n" +
		"* LIST (\\HasNoChildren) \"/\" \"Sent\"\r\n" +
		"* LIST (\\HasNoChildren) \"/\" \"Trash\"\r\n"
	client, closeClient := authenticatedFixtureIMAPWithCapabilities(t, purelymailCapabilities, func(reader *bufio.Reader, connection net.Conn) {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = io.WriteString(connection, response+strings.Fields(line)[0]+" OK listed\r\n")
		_, _ = reader.ReadString('\n')
	})
	defer closeClient()
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric, Generic: &GenericProfile{Overrides: MailboxOverrides{SentID: "Sent", TrashID: "Trash"}}}}, imapSession: client}
	catalog, err := runtime.DiscoverMailboxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]SpecialUse{}
	for _, mailbox := range catalog.Mailboxes {
		roles[mailbox.ID] = mailbox.SpecialUse
	}
	want := map[string]SpecialUse{"INBOX": SpecialUseInbox, "Old Sent": SpecialUseNone, "Sent": SpecialUseSent, "Trash": SpecialUseTrash}
	if !reflect.DeepEqual(roles, want) {
		t.Fatalf("roles = %v, want %v", roles, want)
	}
}

// One sync page logs in once, however many messages it fetches, so a provider
// that hangs up on every second login still syncs the page.
func TestSynchronizePageLogsInOnce(t *testing.T) {
	server := startPurelymailServer(t, func(server *purelymailServer) { server.byeEveryLogin = 2 })
	config := purelymailSessionConfig(t, server, 0x93)
	opened, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	mailbox := MailboxRef{Logical: config.Logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 3})
	if err != nil {
		t.Fatalf("Synchronize() = %v; commands %q", err, server.seen())
	}
	if len(page.Changes) != 3 || page.Changes[2].Message == nil || page.Changes[2].Message.TextBody.Value != "hello" {
		t.Fatalf("page = %+v", page)
	}
	if logins := server.loginCount(); logins != 1 {
		t.Fatalf("logins for one page = %d, want 1", logins)
	}
}

// A body too large to sync is skipped without reading it, so the page goes on
// on one fresh connection rather than reading that body's bytes as the next
// answer.
func TestSynchronizePageContinuesPastAnOversizedBody(t *testing.T) {
	server := startPurelymailServer(t, func(server *purelymailServer) { server.oversizedUID = "2" })
	config := purelymailSessionConfig(t, server, 0x98)
	opened, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	mailbox := MailboxRef{Logical: config.Logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 3})
	if err != nil || len(page.Changes) != 3 {
		t.Fatalf("Synchronize() = %+v, %v", page, err)
	}
	if body := page.Changes[1].Message.TextBody; body.State != BodyOmittedOversized {
		t.Fatalf("oversized body = %+v", body)
	}
	if body := page.Changes[2].Message.TextBody; body.Value != "hello" || page.Changes[2].Message.Subject != "Message 3" {
		t.Fatalf("message after the oversized body = %+v", page.Changes[2].Message)
	}
	if logins := server.loginCount(); logins != 2 {
		t.Fatalf("logins = %d; want the page's one plus one after the skipped body", logins)
	}
}

// A provider that hangs up at login is an outage the sync worker retries, never
// a wrong password that blocks the account.
func TestLoginHangUpIsARetryNotABlock(t *testing.T) {
	server := startPurelymailServer(t, func(server *purelymailServer) { server.byeEveryLogin = 1 })
	config := purelymailSessionConfig(t, server, 0x94)
	opened, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	mailbox := MailboxRef{Logical: config.Logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	_, err = opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 3})
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || providerErr.Tag != TagUnavailable || providerErr.Retry != RetrySafe {
		t.Fatalf("Synchronize() after a BYE at login = %v; want unavailable, retry safe", err)
	}
}

// SELECT's answer decides the failure: a mailbox that is gone is not found and
// retried (the account rediscovers its mailboxes), a busy server is an outage,
// a refused mailbox is permission, and only a BAD is a protocol failure.
func TestSynchronizeClassifiesTheSelectAnswer(t *testing.T) {
	for _, test := range []struct {
		answer string
		tag    ErrorTag
		retry  RetryDisposition
	}{
		{"NO [NONEXISTENT] Mailbox doesn't exist: Gone", TagNotFound, RetrySafe},
		{"NO Mailbox doesn't exist: Gone", TagNotFound, RetrySafe},
		{"NO [UNAVAILABLE] Try again later", TagUnavailable, RetrySafe},
		{"NO [INUSE] Mailbox is locked", TagUnavailable, RetrySafe},
		{"NO [LIMIT] Too many sessions", TagUnavailable, RetrySafe},
		{"NO [NOPERM] Permission denied", TagPermission, RetryNever},
		{"BAD Error in IMAP command SELECT", TagProtocol, RetryNever},
	} {
		server := startPurelymailServer(t, func(server *purelymailServer) { server.selectAnswer = test.answer })
		config := purelymailSessionConfig(t, server, 0x95)
		opened, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("synthetic-password")})
		if err != nil {
			t.Fatal(err)
		}
		mailbox := MailboxRef{Logical: config.Logical, Provider: mail.ProviderMailbox{ID: "Gone", Epoch: 1}}
		_, err = opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 3})
		_ = opened.Close()
		var providerErr *ProviderError
		if !errors.As(err, &providerErr) || providerErr.Tag != test.tag || providerErr.Retry != test.retry {
			t.Fatalf("SELECT %q: Synchronize() = %#v; want %s/%s", test.answer, providerErr, test.tag, test.retry)
		}
	}
}

// An account set up with IMAP STARTTLS on port 143, as the app allows, syncs.
func TestSynchronizeOverIMAPSTARTTLS(t *testing.T) {
	server := startPurelymailServer(t, func(server *purelymailServer) { server.startTLS = true })
	config := purelymailSessionConfig(t, server, 0x96)
	opened, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	catalog, err := opened.DiscoverMailboxes(context.Background())
	if err != nil || len(catalog.Mailboxes) != 8 {
		t.Fatalf("DiscoverMailboxes() over STARTTLS = %d mailboxes, %v", len(catalog.Mailboxes), err)
	}
	mailbox := MailboxRef{Logical: config.Logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	if page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 3}); err != nil || len(page.Changes) != 3 {
		t.Fatalf("Synchronize() over STARTTLS = %+v, %v", page, err)
	}
}

var _ = host.SecretKindProviderPassword

// A role path the app sent that the provider doesn't list fails the import as a
// conflict, and the log says which role (never the path). INBOX matches in any
// case, as RFC 3501 makes it case-insensitive.
func TestImportIMAPLogsWhichRolePathIsMissing(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	catalog := MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{
		{ID: "INBOX", DisplayName: "INBOX", Selectable: true, SpecialUse: SpecialUseNone},
		{ID: "Sent", DisplayName: "Sent", Selectable: true, SpecialUse: SpecialUseNone},
		{ID: "Drafts", DisplayName: "Drafts", Selectable: true, SpecialUse: SpecialUseNone},
		{ID: "Trash", DisplayName: "Trash", Selectable: true, SpecialUse: SpecialUseNone},
	}}
	roles := []ProviderMailboxDescriptor{
		{ID: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox},
		{ID: "Sent Items", Selectable: true, SpecialUse: SpecialUseSent},
	}
	if _, err := selectIMAPImportCatalog(catalog, roles); !errors.Is(err, ErrConflict) {
		t.Fatalf("selectIMAPImportCatalog() = %v; want conflict", err)
	}
	if text := logs.String(); !strings.Contains(text, "role=sent") || strings.Contains(text, "Sent Items") || strings.Contains(text, "role=inbox") {
		t.Fatalf("log = %q; want the missing role named, not its path, and INBOX matched", text)
	}
	selected, err := selectIMAPImportCatalog(catalog, roles[:1])
	if err != nil || selected.Mailboxes[0].ID != "INBOX" {
		t.Fatalf("selectIMAPImportCatalog(inbox) = %#v, %v; want the server's INBOX", selected, err)
	}
}
