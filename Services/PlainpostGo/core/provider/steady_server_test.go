package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// steadyServer is a small IMAP server over TLS for steady-state sync tests.
// go-imap's in-memory server has no CONDSTORE, so this one keeps a modseq per
// message and answers SELECT (CONDSTORE), HIGHESTMODSEQ, UIDNEXT, EXISTS,
// UID SEARCH, UID FETCH with CHANGEDSINCE, and IDLE. It counts every command,
// LOGIN, header and body read, and byte it sends.
type steadyServer struct {
	mu        sync.Mutex
	condstore bool
	idle      bool
	// strayExpunge ends every flags-only UID FETCH answer with an untagged
	// EXPUNGE of sequence 1, as a server may while another client expunges.
	strayExpunge bool
	// refuseCondstoreSelect answers SELECT ... (CONDSTORE) with BAD while
	// still advertising CONDSTORE.
	refuseCondstoreSelect bool
	// qresync advertises QRESYNC: after ENABLE QRESYNC a UID FETCH with (CHANGEDSINCE n VANISHED) also names
	// the UIDs of its range expunged after n.
	qresync bool
	// forgetful makes that answer name every UID of the range that is not in the mailbox, as a server that no
	// longer remembers when each one went may.
	forgetful bool
	// vanished is the modseq at which each expunged UID left; expungeUnrecorded leaves a UID out of it.
	vanished map[uint32]uint64
	validity uint32
	nextUID  uint32
	highest  uint64
	messages []*steadyMessage
	wake     chan struct{}

	logins      int
	dones       int
	commands    []string
	sent        int64
	bodyReads   map[uint32]int
	headerReads map[uint32]int

	listener net.Listener
}

type steadyMessage struct {
	uid    uint32
	flags  []string
	modseq uint64
	header string
	body   string
}

func newSteadyServer(t *testing.T, condstore, idle bool) *steadyServer {
	t.Helper()
	server := &steadyServer{condstore: condstore, idle: idle, validity: 9, nextUID: 1, highest: 1, wake: make(chan struct{}), bodyReads: map[uint32]int{}, headerReads: map[uint32]int{}}
	certificate, roots := localCertificate(t, "localhost")
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server.listener = tls.NewListener(raw, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	go func() {
		for {
			conn, err := server.listener.Accept()
			if err != nil {
				return
			}
			go server.serve(conn)
		}
	}()
	t.Cleanup(func() { _ = server.listener.Close() })
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	return server
}

// open starts a generic session on the server's INBOX.
func (server *steadyServer) open(t *testing.T) (ProviderSession, MailboxRef) {
	t.Helper()
	account, _ := identity.ParseAccountID("75757575-7575-4575-8575-757575757575")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x75}, 32))
	port := uint16(server.listener.Addr().(*net.TCPAddr).Port)
	config := SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "localhost", Port: port, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}
	opened, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return opened, MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: server.validity}
}

// add delivers count messages, each with a body of about bodyBytes.
func (server *steadyServer) add(count, bodyBytes int) {
	server.mu.Lock()
	defer server.mu.Unlock()
	for range count {
		uid := server.nextUID
		server.nextUID++
		server.highest++
		header := fmt.Sprintf("Message-ID: <m%d@example.invalid>\r\nDate: Tue, 01 Sep 2026 10:00:00 +0000\r\nFrom: Sender <sender@example.invalid>\r\nSubject: message %d\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n", uid, uid)
		body := fmt.Sprintf("body %d ", uid) + strings.Repeat("x", bodyBytes) + "\r\n"
		server.messages = append(server.messages, &steadyMessage{uid: uid, modseq: server.highest, header: header, body: body})
	}
	server.wakeLocked()
}

func (server *steadyServer) setFlags(uid uint32, flags ...string) {
	server.mu.Lock()
	defer server.mu.Unlock()
	for _, message := range server.messages {
		if message.uid == uid {
			server.highest++
			message.modseq, message.flags = server.highest, flags
		}
	}
	server.wakeLocked()
}

func (server *steadyServer) expunge(uid uint32) { server.remove(uid, true) }

// expungeUnrecorded expunges uid and never names it as vanished, as a server with a fault would.
func (server *steadyServer) expungeUnrecorded(uid uint32) { server.remove(uid, false) }

func (server *steadyServer) remove(uid uint32, recorded bool) {
	server.mu.Lock()
	defer server.mu.Unlock()
	for index, message := range server.messages {
		if message.uid == uid {
			server.messages = append(server.messages[:index], server.messages[index+1:]...)
			server.highest++
			if recorded {
				if server.vanished == nil {
					server.vanished = map[uint32]uint64{}
				}
				server.vanished[uid] = server.highest
			}
			break
		}
	}
	server.wakeLocked()
}

func (server *steadyServer) wakeLocked() {
	close(server.wake)
	server.wake = make(chan struct{})
}

func (server *steadyServer) reset() {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.commands, server.sent, server.logins, server.dones = nil, 0, 0, 0
	server.bodyReads, server.headerReads = map[uint32]int{}, map[uint32]int{}
}

func (server *steadyServer) stats() (commands []string, sent int64, logins int, bodies, headers map[uint32]int) {
	server.mu.Lock()
	defer server.mu.Unlock()
	bodies, headers = map[uint32]int{}, map[uint32]int{}
	for uid, count := range server.bodyReads {
		bodies[uid] = count
	}
	for uid, count := range server.headerReads {
		headers[uid] = count
	}
	return append([]string(nil), server.commands...), server.sent, server.logins, bodies, headers
}

func (server *steadyServer) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	write := func(value string) bool {
		server.mu.Lock()
		server.sent += int64(len(value))
		server.mu.Unlock()
		_, err := io.WriteString(conn, value)
		return err == nil
	}
	if !write("* OK steady fixture ready\r\n") {
		return
	}
	condstoreEnabled, qresyncEnabled, selected := false, false, false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		tag, rest, _ := strings.Cut(line, " ")
		upper := strings.ToUpper(rest)
		server.mu.Lock()
		server.commands = append(server.commands, rest)
		server.mu.Unlock()
		switch {
		case upper == "CAPABILITY":
			capabilities := "IMAP4rev1 AUTH=PLAIN UIDPLUS"
			if server.idle {
				capabilities += " IDLE"
			}
			if server.condstore {
				capabilities += " CONDSTORE"
			}
			if server.condstore && server.qresync {
				capabilities += " ENABLE QRESYNC"
			}
			write("* CAPABILITY " + capabilities + "\r\n" + tag + " OK capability\r\n")
		case strings.HasPrefix(upper, "LOGIN "):
			server.mu.Lock()
			server.logins++
			server.mu.Unlock()
			write(tag + " OK logged in\r\n")
		case strings.HasPrefix(upper, "SELECT ") && server.refuseCondstoreSelect && strings.Contains(upper, "(CONDSTORE)"):
			write(tag + " BAD unknown select parameter\r\n")
		case strings.HasPrefix(upper, "SELECT ") || strings.HasPrefix(upper, "EXAMINE "):
			if server.condstore && strings.Contains(upper, "(CONDSTORE)") {
				condstoreEnabled = true
			}
			selected = true
			write(server.selectResponse(condstoreEnabled) + tag + " OK [READ-WRITE] selected\r\n")
		case strings.HasPrefix(upper, "STATUS "):
			server.mu.Lock()
			response := fmt.Sprintf("* STATUS \"INBOX\" (UIDNEXT %d MESSAGES %d)\r\n", server.nextUID, len(server.messages))
			server.mu.Unlock()
			write(response + tag + " OK status\r\n")
		case strings.HasPrefix(upper, "UID SEARCH "):
			write(server.search(rest[len("UID SEARCH "):]) + tag + " OK searched\r\n")
		case strings.HasPrefix(upper, "UID FETCH "):
			if strings.Contains(upper, "CHANGEDSINCE") {
				condstoreEnabled = true
			}
			stray := ""
			server.mu.Lock()
			if server.strayExpunge && strings.Contains(upper, "(UID FLAGS") {
				stray = "* 1 EXPUNGE\r\n"
			}
			server.mu.Unlock()
			if strings.Contains(upper, " VANISHED)") && !qresyncEnabled {
				write(tag + " BAD VANISHED needs ENABLE QRESYNC\r\n")
				continue
			}
			write(server.fetch(rest[len("UID FETCH "):], condstoreEnabled) + stray + tag + " OK fetched\r\n")
		case upper == "IDLE" && server.idle:
			if !server.serveIdle(reader, write, tag) {
				return
			}
		case upper == "ENABLE QRESYNC" && server.condstore && server.qresync:
			if selected {
				write(tag + " BAD ENABLE needs the authenticated state\r\n")
				continue
			}
			condstoreEnabled, qresyncEnabled = true, true
			write("* ENABLED QRESYNC\r\n" + tag + " OK enabled\r\n")
		case upper == "NOOP" || strings.HasPrefix(upper, "ENABLE"):
			write(tag + " OK\r\n")
		case upper == "LOGOUT":
			write("* BYE\r\n" + tag + " OK\r\n")
			return
		default:
			write(tag + " BAD unexpected\r\n")
		}
	}
}

func (server *steadyServer) selectResponse(condstore bool) string {
	server.mu.Lock()
	defer server.mu.Unlock()
	response := fmt.Sprintf("* %d EXISTS\r\n* OK [UIDVALIDITY %d] stable\r\n* OK [UIDNEXT %d] next\r\n", len(server.messages), server.validity, server.nextUID)
	if condstore {
		response += fmt.Sprintf("* OK [HIGHESTMODSEQ %d] modseq\r\n", server.highest)
	}
	return response
}

func (server *steadyServer) serveIdle(reader *bufio.Reader, write func(string) bool, tag string) bool {
	server.mu.Lock()
	wake := server.wake
	count := len(server.messages)
	server.mu.Unlock()
	if !write("+ idling\r\n") {
		return false
	}
	lines := make(chan string, 1)
	go func() {
		line, err := reader.ReadString('\n')
		if err != nil {
			close(lines)
			return
		}
		lines <- line
	}()
	for {
		select {
		case <-wake:
			server.mu.Lock()
			wake, count = server.wake, len(server.messages)
			server.mu.Unlock()
			if !write(fmt.Sprintf("* %d EXISTS\r\n", count)) {
				return false
			}
		case line, ok := <-lines:
			if !ok || !strings.EqualFold(strings.TrimSpace(line), "DONE") {
				return false
			}
			server.mu.Lock()
			server.dones++
			server.mu.Unlock()
			return write(tag + " OK idle done\r\n")
		}
	}
}

// uidSet reads an IMAP UID set; "*" is the highest UID.
func (server *steadyServer) uidSet(value string) func(uint32) bool {
	server.mu.Lock()
	highest := uint32(0)
	for _, message := range server.messages {
		highest = max(highest, message.uid)
	}
	server.mu.Unlock()
	type span struct{ low, high uint32 }
	var spans []span
	bound := func(text string) uint32 {
		if text == "*" {
			return highest
		}
		parsed, _ := strconv.ParseUint(text, 10, 32)
		return uint32(parsed)
	}
	for _, part := range strings.Split(value, ",") {
		low, high, isRange := strings.Cut(part, ":")
		first, last := bound(low), bound(low)
		if isRange {
			last = bound(high)
		}
		if first > last {
			first, last = last, first
		}
		spans = append(spans, span{first, last})
	}
	return func(uid uint32) bool {
		for _, s := range spans {
			if uid >= s.low && uid <= s.high {
				return true
			}
		}
		return false
	}
}

func (server *steadyServer) search(criteria string) string {
	tokens := searchTokens(criteria)
	var tests []func(*steadyMessage) bool
	for index := 0; index < len(tokens); {
		test, next := server.searchKey(tokens, index)
		if test == nil {
			return "* SEARCH\r\n"
		}
		tests = append(tests, test)
		index = next
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	var found []string
	for _, message := range server.messages {
		if !slices.ContainsFunc(tests, func(test func(*steadyMessage) bool) bool { return !test(message) }) {
			found = append(found, strconv.FormatUint(uint64(message.uid), 10))
		}
	}
	return "* SEARCH " + strings.Join(found, " ") + "\r\n"
}

// searchKey is the test of the search key at tokens[index] (ALL, UID <set>, FLAGGED, UNSEEN, HEADER <field> <value>,
// OR <key> <key>) and the index after it; nil for a key it doesn't know.
func (server *steadyServer) searchKey(tokens []string, index int) (func(*steadyMessage) bool, int) {
	switch strings.ToUpper(tokens[index]) {
	case "ALL":
		return func(*steadyMessage) bool { return true }, index + 1
	case "UID":
		if index+1 >= len(tokens) {
			return nil, 0
		}
		selected := server.uidSet(tokens[index+1])
		return func(message *steadyMessage) bool { return selected(message.uid) }, index + 2
	case "FLAGGED":
		return func(message *steadyMessage) bool { return slices.Contains(message.flags, `\Flagged`) }, index + 1
	case "UNSEEN":
		return func(message *steadyMessage) bool { return !slices.Contains(message.flags, `\Seen`) }, index + 1
	case "HEADER":
		if index+2 >= len(tokens) {
			return nil, 0
		}
		field, value := strings.ToLower(tokens[index+1])+":", strings.ToLower(tokens[index+2])
		return func(message *steadyMessage) bool {
			for _, line := range strings.Split(message.header, "\r\n") {
				if name, rest, ok := strings.Cut(strings.ToLower(line), " "); ok && name == field && strings.Contains(rest, value) {
					return true
				}
			}
			return false
		}, index + 3
	case "OR":
		if index+1 >= len(tokens) {
			return nil, 0
		}
		left, next := server.searchKey(tokens, index+1)
		if left == nil || next >= len(tokens) {
			return nil, 0
		}
		right, after := server.searchKey(tokens, next)
		if right == nil {
			return nil, 0
		}
		return func(message *steadyMessage) bool { return left(message) || right(message) }, after
	}
	return nil, 0
}

// searchTokens splits UID SEARCH criteria at spaces, a quoted string being one token without its quotes.
func searchTokens(criteria string) []string {
	var tokens []string
	for index := 0; index < len(criteria); {
		switch {
		case criteria[index] == ' ':
			index++
		case criteria[index] == '"':
			end := strings.IndexByte(criteria[index+1:], '"')
			if end < 0 {
				return append(tokens, criteria[index+1:])
			}
			tokens = append(tokens, criteria[index+1:index+1+end])
			index += end + 2
		default:
			end := strings.IndexByte(criteria[index:], ' ')
			if end < 0 {
				return append(tokens, criteria[index:])
			}
			tokens = append(tokens, criteria[index:index+end])
			index += end
		}
	}
	return tokens
}

// setHeader adds a header line ("In-Reply-To: <…>") to the message uid.
func (server *steadyServer) setHeader(uid uint32, line string) {
	server.mu.Lock()
	defer server.mu.Unlock()
	for _, message := range server.messages {
		if message.uid == uid {
			message.header = line + "\r\n" + message.header
		}
	}
}

func (server *steadyServer) fetch(arguments string, condstore bool) string {
	set, rest, _ := strings.Cut(arguments, " ")
	selected := server.uidSet(set)
	open := strings.Index(rest, "(")
	closing := strings.Index(rest, ")")
	if open < 0 || closing < open {
		return ""
	}
	items := strings.Fields(strings.ToUpper(rest[open+1 : closing]))
	var since uint64
	vanished := false
	if index := strings.Index(strings.ToUpper(rest), "CHANGEDSINCE "); index >= 0 {
		value := strings.TrimRight(rest[index+len("CHANGEDSINCE "):], ") ")
		if before, found := strings.CutSuffix(strings.ToUpper(value), " VANISHED"); found {
			value, vanished = before, true
		}
		since, _ = strconv.ParseUint(value, 10, 64)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	var out strings.Builder
	if vanished {
		present := map[uint32]bool{}
		for _, message := range server.messages {
			present[message.uid] = true
		}
		var gone []string
		for uid := uint32(1); uid < server.nextUID; uid++ {
			if present[uid] || !selected(uid) {
				continue
			}
			if at, recorded := server.vanished[uid]; server.forgetful || recorded && at > since {
				gone = append(gone, strconv.FormatUint(uint64(uid), 10))
			}
		}
		if len(gone) != 0 {
			out.WriteString("* VANISHED (EARLIER) " + strings.Join(gone, ",") + "\r\n")
		}
	}
	for sequence, message := range server.messages {
		if !selected(message.uid) || since != 0 && message.modseq <= since {
			continue
		}
		var plain, literal []string
		for _, item := range items {
			switch {
			case item == "UID":
				plain = append(plain, fmt.Sprintf("UID %d", message.uid))
			case item == "FLAGS":
				plain = append(plain, "FLAGS ("+strings.Join(message.flags, " ")+")")
			case item == "INTERNALDATE":
				plain = append(plain, `INTERNALDATE "01-Sep-2026 10:00:00 +0000"`)
			case item == "BODYSTRUCTURE":
				plain = append(plain, fmt.Sprintf(`BODYSTRUCTURE ("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" %d 1 NIL NIL NIL)`, len(message.body)))
			case item == "BODY.PEEK[HEADER]":
				server.headerReads[message.uid]++
				literal = append(literal, fmt.Sprintf("BODY[HEADER] {%d}\r\n%s", len(message.header), message.header))
			case strings.HasPrefix(item, "BODY.PEEK[") || strings.HasPrefix(item, "BODY["):
				section := item[strings.Index(item, "[")+1 : strings.Index(item, "]")]
				server.bodyReads[message.uid]++
				literal = append(literal, fmt.Sprintf("BODY[%s] {%d}\r\n%s", section, len(message.body), message.body))
			}
		}
		if condstore {
			plain = append(plain, fmt.Sprintf("MODSEQ (%d)", message.modseq))
		}
		fmt.Fprintf(&out, "* %d FETCH (%s)\r\n", sequence+1, strings.Join(append(plain, literal...), " "))
	}
	return out.String()
}

// commandsNamed counts the commands that start with prefix.
func commandsNamed(commands []string, prefix string) int {
	total := 0
	for _, command := range commands {
		if strings.HasPrefix(strings.ToUpper(command), prefix) {
			total++
		}
	}
	return total
}

func sortedKeys(values map[uint32]int) []uint32 {
	keys := make([]uint32, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

// syncToEnd runs pages until the sync has no more, returning the last cursor
// and every change.
func syncToEnd(t *testing.T, session ProviderSession, request SyncRequest) (ProviderCursor, []ProviderMessageChange) {
	t.Helper()
	var changes []ProviderMessageChange
	for range 1000 {
		page, err := session.Synchronize(context.Background(), request)
		if err != nil {
			t.Fatalf("Synchronize(%s) = %v", request.Mode, err)
		}
		changes = append(changes, page.Changes...)
		if !page.HasMore {
			return page.NextCursor, changes
		}
		request.Cursor = page.NextCursor
		if request.Mode == SyncBaseline {
			continue
		}
	}
	t.Fatal("sync never finished")
	return "", nil
}
