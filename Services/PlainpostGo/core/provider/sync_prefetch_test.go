package provider

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// commandCounter counts the client's tagged IMAP commands by name, read off
// the plaintext side of each TLS connection the fixture server accepts.
type commandCounter struct {
	mu       sync.Mutex
	commands []string
	lines    []string
	sent     int64
}

func (counter *commandCounter) record(line string) {
	fields := strings.Fields(line)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "A") {
		return
	}
	name := strings.ToUpper(fields[1])
	if name == "UID" && len(fields) > 2 {
		name += " " + strings.ToUpper(fields[2])
	}
	counter.mu.Lock()
	counter.commands = append(counter.commands, name)
	counter.lines = append(counter.lines, strings.Join(fields[1:], " "))
	counter.mu.Unlock()
}

func (counter *commandCounter) reset() {
	counter.mu.Lock()
	counter.commands, counter.lines, counter.sent = nil, nil, 0
	counter.mu.Unlock()
}

// matching returns the commands that contain substring.
func (counter *commandCounter) matching(substring string) []string {
	counter.mu.Lock()
	defer counter.mu.Unlock()
	var result []string
	for _, line := range counter.lines {
		if strings.Contains(line, substring) {
			result = append(result, line)
		}
	}
	return result
}

// bytes is how many bytes the server sent.
func (counter *commandCounter) bytes() int64 {
	counter.mu.Lock()
	defer counter.mu.Unlock()
	return counter.sent
}

func (counter *commandCounter) count(name string) int {
	counter.mu.Lock()
	defer counter.mu.Unlock()
	total := 0
	for _, command := range counter.commands {
		if name == "" || command == name {
			total++
		}
	}
	return total
}

type countingConn struct {
	net.Conn
	counter *commandCounter
	partial []byte
}

func (conn *countingConn) Write(buffer []byte) (int, error) {
	n, err := conn.Conn.Write(buffer)
	conn.counter.mu.Lock()
	conn.counter.sent += int64(n)
	conn.counter.mu.Unlock()
	return n, err
}

func (conn *countingConn) Read(buffer []byte) (int, error) {
	n, err := conn.Conn.Read(buffer)
	conn.partial = append(conn.partial, buffer[:n]...)
	for {
		end := bytes.IndexByte(conn.partial, '\n')
		if end < 0 {
			break
		}
		conn.counter.record(string(conn.partial[:end]))
		conn.partial = conn.partial[end+1:]
	}
	return n, err
}

type countingListener struct {
	net.Listener
	config  *tls.Config
	counter *commandCounter
}

func (listener countingListener) Accept() (net.Conn, error) {
	raw, err := listener.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &countingConn{Conn: tls.Server(raw, listener.config), counter: listener.counter}, nil
}

type literalBytes struct{ *bytes.Reader }

func (literal literalBytes) Size() int64 { return literal.Reader.Size() }

// prefetchCorpus is one page of the kinds of message a real mailbox holds:
// plain, alternative, mixed with an attachment, HTML only, a body past the
// display bound, an unknown charset, and plenty of ordinary mail.
func prefetchCorpus() [][]byte {
	var corpus [][]byte
	add := func(format string, arguments ...any) {
		corpus = append(corpus, []byte(strings.ReplaceAll(fmt.Sprintf(format, arguments...), "\n", "\r\n")))
	}
	head := "Message-ID: <m%d@example.invalid>\nDate: Tue, 01 Sep 2026 10:00:00 +0000\nFrom: Sender <sender@example.invalid>\nTo: <user@example.invalid>\nSubject: message %d\nMIME-Version: 1.0\n"
	add(head+"Content-Type: text/plain; charset=utf-8\n\nplain body\n", 1, 1)
	add(head+"Content-Type: multipart/alternative; boundary=\"a\"\n\n--a\nContent-Type: text/plain; charset=utf-8\n\ntext part\n--a\nContent-Type: text/html; charset=utf-8\n\n<p>html part</p>\n--a--\n", 2, 2)
	add(head+"Content-Type: multipart/mixed; boundary=\"m\"\n\n--m\nContent-Type: multipart/alternative; boundary=\"a\"\n\n--a\nContent-Type: text/plain\n\nnested text\n--a\nContent-Type: text/html\n\n<b>nested html</b>\n--a--\n--m\nContent-Type: application/pdf; name=\"a b.pdf\"\nContent-Disposition: attachment; filename=\"a b.pdf\"\nContent-Transfer-Encoding: base64\n\nJVBERi0xLjQK\n--m--\n", 3, 3)
	add(head+"Content-Type: text/html; charset=utf-8\n\n<html><body>only html</body></html>\n", 4, 4)
	add(head+"Content-Type: text/plain; charset=utf-8\n\n%s\n", 5, 5, strings.Repeat("o", syncDisplayLiteralBytes+10))
	add(head+"Content-Type: text/plain; charset=x-unknown-charset\nContent-Transfer-Encoding: x-unknown\n\nodd body\n", 6, 6)
	for index := 7; index <= 24; index++ {
		add(head+"Content-Type: text/plain; charset=utf-8\n\nordinary body %d\n", index, index, index)
	}
	return corpus
}

func openPrefetchFixture(t *testing.T) (ProviderSession, MailboxRef, *commandCounter) {
	t.Helper()
	session, mailbox, counter, _ := openMemoryIMAPFixture(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}})
	return session, mailbox, counter
}

// openMemoryIMAPFixture serves prefetchCorpus in "Archive" from a real
// in-memory IMAP server over TLS, counting the client's commands.
func openMemoryIMAPFixture(t *testing.T, caps imap.CapSet) (ProviderSession, MailboxRef, *commandCounter, *imapmemserver.User) {
	t.Helper()
	user := imapmemserver.NewUser("user", "synthetic-password")
	if err := user.Create("Archive", nil); err != nil {
		t.Fatal(err)
	}
	for _, raw := range prefetchCorpus() {
		if _, err := user.Append("Archive", literalBytes{bytes.NewReader(raw)}, &imap.AppendOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	memory := imapmemserver.New()
	memory.AddUser(user)
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return memory.NewSession(), nil, nil
		},
		Caps:         caps,
		InsecureAuth: true,
		// The per-message path drops a connection past an oversized body.
		Logger: log.New(io.Discard, "", 0),
	})
	certificate, roots := localCertificate(t, "localhost")
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	counter := &commandCounter{}
	go func() {
		_ = server.Serve(countingListener{Listener: raw, config: &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}, counter: counter})
	}()
	t.Cleanup(func() { _ = server.Close() })
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, _ := identity.ParseAccountID("74747474-7474-4474-8474-747474747474")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x74}, 32))
	config := SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "localhost", Port: uint16(raw.Addr().(*net.TCPAddr).Port), Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}
	opened, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return opened, MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 1}, counter, user
}

// A page costs a handful of round trips, not three or four per message: a
// provider that takes a second to answer each command (Gmail) otherwise needs
// minutes per page. The batched page is the very page the per-message path
// builds, message for message.
func TestSynchronizeBatchesAPageIntoAFewFetches(t *testing.T) {
	opened, mailbox, counter := openPrefetchFixture(t)
	request := SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100}
	// A finished baseline stamps its cursor with the verification time in
	// seconds; a fixed clock keeps the two pages' cursors equal when the
	// passes straddle a second boundary.
	runtime := opened.(*session).runtime.(*liveRuntime)
	fixed := time.Now()
	runtime.mu.Lock()
	runtime.now = func() time.Time { return fixed }
	runtime.mu.Unlock()

	counter.reset()
	batched, err := opened.Synchronize(context.Background(), request)
	if err != nil {
		t.Fatalf("Synchronize() = %v", err)
	}
	batchedFetches := counter.count("UID FETCH")

	previous := syncPrefetchMinimum
	syncPrefetchMinimum = 1 << 30
	t.Cleanup(func() { syncPrefetchMinimum = previous })
	counter.reset()
	single, err := opened.Synchronize(context.Background(), request)
	if err != nil {
		t.Fatalf("Synchronize() without batching = %v", err)
	}
	singleFetches := counter.count("UID FETCH")

	t.Logf("UID FETCH commands for 24 messages: batched %d, per message %d", batchedFetches, singleFetches)
	if len(batched.Changes) != 24 || batched.HasMore {
		t.Fatalf("batched page = %d changes more=%t, want all 24", len(batched.Changes), batched.HasMore)
	}
	// Metadata and headers in one FETCH, one per body layout (text, text and
	// HTML at 1/2 and at 1.1/1.2, HTML alone), and the oversized body alone.
	if batchedFetches > 8 {
		t.Fatalf("batched page used %d UID FETCH commands, want at most 8", batchedFetches)
	}
	if singleFetches < 3*24 {
		t.Fatalf("per-message page used %d UID FETCH commands, want at least %d", singleFetches, 3*24)
	}
	if !reflect.DeepEqual(batched, single) {
		for index := range batched.Changes {
			if !reflect.DeepEqual(batched.Changes[index], single.Changes[index]) {
				t.Fatalf("change %d differs:\nbatched %#v\nsingle  %#v", index, batched.Changes[index].Message, single.Changes[index].Message)
			}
		}
		t.Fatalf("batched page differs from the per-message page")
	}
	byUID := map[string]*NormalizedMessage{}
	for _, change := range batched.Changes {
		byUID[change.Ref.RawID] = change.Message
	}
	if message := byUID["3"]; message.TextBody.Value != "nested text" || message.HTMLBody.State != BodyComplete || len(message.Parts) != 1 || message.Parts[0].Filename != "a b.pdf" {
		t.Fatalf("mixed message = text %#v html %#v parts %#v", message.TextBody, message.HTMLBody, message.Parts)
	}
	if message := byUID["5"]; message.TextBody.State != BodyOmittedOversized {
		t.Fatalf("oversized body = %#v, want omitted_oversized", message.TextBody)
	}
}

// A check between another folder's first-sync pages is one SELECT, whose UIDNEXT says whether mail arrived, and
// no IDLE, which would hold the connection and then drop it at its deadline.
func TestWaitForChangeChecksBrieflyWithoutIdle(t *testing.T) {
	session, mailbox, counter, user := openMemoryIMAPFixture(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}, imap.CapIdle: {}})
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	if err != nil || page.HasMore {
		t.Fatalf("baseline = more %t, %v", page.HasMore, err)
	}
	check := ChangeRequest{Mailbox: mailbox, Cursor: page.NextCursor, MaximumWait: 3 * time.Second, Check: true}
	counter.reset()
	started := time.Now()
	signal, err := session.WaitForChange(context.Background(), check)
	if err != nil || signal.Kind != SignalPollDue {
		t.Fatalf("check without new mail = %#v, %v; want poll_due", signal, err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("check without new mail took %v, want one round trip", elapsed)
	}
	if idles := counter.count("IDLE"); idles != 0 || counter.count("SELECT") != 1 {
		t.Fatalf("check used %d IDLE and %d SELECT, want SELECT alone", idles, counter.count("SELECT"))
	}
	raw := []byte("Message-ID: <new@example.invalid>\r\nSubject: new\r\n\r\nnew mail\r\n")
	if _, err := user.Append("Archive", literalBytes{bytes.NewReader(raw)}, &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	if signal, err := session.WaitForChange(context.Background(), check); err != nil || signal.Kind != SignalProviderChange {
		t.Fatalf("check after new mail = %#v, %v; want provider_change", signal, err)
	}
}
