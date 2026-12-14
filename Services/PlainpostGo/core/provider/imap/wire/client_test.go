package wire

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestCommandTreatsTaggedOKModifiedAsPreconditionFailed protects the IMAP
// conditional-store result that RFC servers may return as tagged OK rather
// than NO. A successful status token must not erase the [MODIFIED] conflict.
func TestCommandTreatsTaggedOKModifiedAsPreconditionFailed(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	go func() {
		reader := bufio.NewReader(serverConn)
		line, err := reader.ReadString('\n')
		if err != nil || !strings.Contains(line, "UID STORE") {
			return
		}
		_, _ = serverConn.Write([]byte("A0001 OK [MODIFIED 1] condition changed\r\n"))
	}()
	client := &Client{conn: clientConn, r: bufio.NewReader(clientConn)}
	if _, err := client.command(context.Background(), "UID STORE 1 (UNCHANGEDSINCE 9) +FLAGS.SILENT (\\Seen)"); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("command error = %v, want ErrPreconditionFailed", err)
	}
}

// TestCommandReassemblesBoundedServerLiteral keeps a large BODYSTRUCTURE on
// the ordinary command path rather than forcing synchronization to fail at a
// physical line boundary before its semantic part-count limit is evaluated.
func TestCommandReassemblesBoundedServerLiteral(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	payload := "(\"TEXT\" \"PLAIN\" NIL NIL NIL \"8BIT\" 1 NIL NIL NIL)"
	done := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(serverConn)
		line, err := reader.ReadString('\n')
		if err != nil {
			done <- err
			return
		}
		tag := strings.Fields(line)[0]
		_, err = io.WriteString(serverConn, "* 1 FETCH (BODYSTRUCTURE {"+strconv.Itoa(len(payload))+"}\r\n"+payload+")\r\n"+tag+" OK fetched\r\n")
		done <- err
	}()
	client := &Client{conn: clientConn, r: bufio.NewReader(clientConn)}
	lines, err := client.command(context.Background(), "UID FETCH 1 (BODYSTRUCTURE)")
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], payload) {
		t.Fatalf("command lines = %#v, want one reassembled literal", lines)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestAuthenticateNegotiatesCapabilitiesBeforeAuthentication is a local IMAP
// protocol transcript. Gmail label commands are legal only after the server
// advertises X-GM-EXT-1; optional extensions stay unavailable when absent.
func TestAuthenticateNegotiatesCapabilitiesBeforeAuthentication(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	finished := make(chan struct{})
	go func() {
		defer serverConn.Close()
		reader := bufio.NewReader(serverConn)
		_, _ = serverConn.Write([]byte("* OK local\r\n"))
		capability, err := reader.ReadString('\n')
		if err != nil {
			t.Errorf("pre-auth capability read: %v", err)
			return
		}
		tag := strings.Fields(capability)[0]
		_, _ = serverConn.Write([]byte("* CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR UIDPLUS\r\n" + tag + " OK capability\r\n"))
		auth, err := reader.ReadString('\n')
		if err != nil {
			t.Errorf("auth read: %v", err)
			return
		}
		tag = strings.Fields(auth)[0]
		_, _ = serverConn.Write([]byte(tag + " OK authenticated\r\n"))
		postAuth, err := reader.ReadString('\n')
		if err != nil {
			t.Errorf("post-auth capability read: %v", err)
			return
		}
		tag = strings.Fields(postAuth)[0]
		_, _ = serverConn.Write([]byte("* CAPABILITY IMAP4rev1 AUTH=XOAUTH2 UIDPLUS X-GM-EXT-1 IDLE\r\n" + tag + " OK post-auth capability\r\n"))
		<-finished
	}()
	defer close(finished)

	client, err := Authenticate(context.Background(), clientConn, "user@example.invalid", "token", true)
	if err != nil {
		t.Fatalf("Authenticate() = %v", err)
	}
	defer client.Close()
	if got := client.Capabilities(); !got.XGMExt1 || !got.Idle || got.Move || got.Condstore || got.QResync || !got.UIDPlus {
		t.Fatalf("Capabilities() = %#v", got)
	}
}

// TestCommandCancellationClosesExactSocket proves a cancellation after the
// blocking read starts does not wait for the command deadline on a cached
// connection.
func TestCommandCancellationClosesExactSocket(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	commandStarted := make(chan struct{})
	closed := make(chan error, 1)
	go func() {
		defer serverConn.Close()
		reader := bufio.NewReader(serverConn)
		_, _ = serverConn.Write([]byte("* OK local\r\n"))
		for _, response := range []string{"* CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR\r\n%s OK capability\r\n", "%s OK authenticated\r\n", "* CAPABILITY IMAP4rev1 AUTH=XOAUTH2\r\n%s OK post-auth\r\n"} {
			line, err := reader.ReadString('\n')
			if err != nil {
				closed <- err
				return
			}
			_, _ = serverConn.Write([]byte(fmt.Sprintf(response, strings.Fields(line)[0])))
		}
		if _, err := reader.ReadString('\n'); err == nil {
			close(commandStarted)
		}
		_, err := reader.ReadString('\n')
		closed <- err
	}()
	client, err := Authenticate(context.Background(), clientConn, "user@example.invalid", "token", true)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { _, err := client.Command(ctx, "NOOP"); result <- err }()
	<-commandStarted
	cancel()
	if err := <-result; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Command() = %v, want ErrUnavailable", err)
	}
	if err := <-closed; err == nil {
		t.Fatal("server socket remained open after cancellation")
	}
}

// TestIdleCancellationSendsDONEWithFreshCleanupDeadline catches binding the
// protocol-cleanup command to the already-expired IDLE handshake context. A
// valid lease cancellation must write DONE and consume the tagged completion
// before the socket is closed.
func TestIdleCancellationSendsDONEWithFreshCleanupDeadline(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	client := &Client{conn: clientConn, r: bufio.NewReader(clientConn), caps: Capabilities{Idle: true}}
	doneSeen := make(chan string, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		reader := bufio.NewReader(serverConn)
		idle, err := reader.ReadString('\n')
		if err != nil {
			doneSeen <- "idle read failed: " + err.Error()
			return
		}
		tag := strings.Fields(idle)[0]
		if _, err := io.WriteString(serverConn, "+ idling\r\n"); err != nil {
			doneSeen <- "continuation write failed: " + err.Error()
			return
		}
		done, err := reader.ReadString('\n')
		if err != nil {
			doneSeen <- "DONE read failed: " + err.Error()
			return
		}
		doneSeen <- done
		_, _ = io.WriteString(serverConn, tag+" OK idle done\r\n")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := client.Idle(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Idle() = %v, want ErrUnavailable for canceled lease", err)
	}
	select {
	case line := <-doneSeen:
		if line != "DONE\r\n" {
			t.Fatalf("IDLE cleanup wire = %q, want DONE", line)
		}
	case <-time.After(time.Second):
		t.Fatal("IDLE cancellation did not send DONE")
	}
	<-serverDone
}

// TestIdleHandshakeDeadlineRemainsUnavailable keeps a lease timeout during
// the IDLE continuation distinct from a malformed server response. A slow
// peer must allow the runtime to retry the bounded lease rather than publish
// a permanent protocol failure.
func TestIdleHandshakeDeadlineRemainsUnavailable(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		reader := bufio.NewReader(serverConn)
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(serverConn, "+ idling\r\n")
	}()
	client := &Client{conn: clientConn, r: bufio.NewReader(clientConn), caps: Capabilities{Idle: true}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
	defer cancel()
	if _, err := client.IdleUntilChange(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("IdleUntilChange() = %v, want ErrUnavailable for continuation deadline", err)
	}
	_ = client.Close()
	<-serverDone
}

type deadlineRecordingConn struct {
	net.Conn
	mu        sync.Mutex
	deadlines []time.Time
}

func (c *deadlineRecordingConn) SetDeadline(deadline time.Time) error {
	c.mu.Lock()
	c.deadlines = append(c.deadlines, deadline)
	c.mu.Unlock()
	return c.Conn.SetDeadline(deadline)
}

func (c *deadlineRecordingConn) lastDeadline() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.deadlines) == 0 {
		return time.Time{}
	}
	return c.deadlines[len(c.deadlines)-1]
}

// unquoteIMAP decodes an RFC 3501 quoted string: only `\"` and `\\` are
// escapes, and an unescaped quote or backslash is invalid inside the quotes.
func unquoteIMAP(t *testing.T, quoted string) string {
	t.Helper()
	if len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
		t.Fatalf("%q is not a quoted string", quoted)
	}
	var out strings.Builder
	body := quoted[1 : len(quoted)-1]
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '\\':
			if i+1 >= len(body) || (body[i+1] != '\\' && body[i+1] != '"') {
				t.Fatalf("%q has an invalid escape at byte %d", quoted, i+1)
			}
			i++
			out.WriteByte(body[i])
		case '"':
			t.Fatalf("%q has an unescaped quote at byte %d", quoted, i+1)
		default:
			out.WriteByte(body[i])
		}
	}
	return out.String()
}

func TestQuoteProducesIMAPQuotedString(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{value: "INBOX", want: `"INBOX"`},
		{value: "[Gmail]/Sent Mail", want: `"[Gmail]/Sent Mail"`},
		{value: `Old\Sent`, want: `"Old\\Sent"`},
		{value: `dir\`, want: `"dir\\"`},
		{value: `\\server`, want: `"\\\\server"`},
		{value: `say "hi"`, want: `"say \"hi\""`},
		{value: `mixed \"both\\ and "quotes`, want: `"mixed \\\"both\\\\ and \"quotes"`},
		{value: "<id.with spaces@example.test>", want: `"<id.with spaces@example.test>"`},
		{value: "", want: `""`},
	} {
		got := Quote(tc.value)
		if got != tc.want {
			t.Errorf("Quote(%q) = %s, want %s", tc.value, got, tc.want)
			continue
		}
		if decoded := unquoteIMAP(t, got); decoded != tc.value {
			t.Errorf("Quote(%q) decodes to %q", tc.value, decoded)
		}
	}
}

// CR, LF and NUL cannot appear in a quoted string (or anywhere in a command
// line), so a command carrying them is refused before any byte is written.
func TestCommandRejectsLineBreaksAndNULBeforeWriting(t *testing.T) {
	for _, name := range []string{"bad\rname", "bad\nname", "bad\x00name"} {
		clientConn, serverConn := net.Pipe()
		received := make(chan int, 1)
		go func() {
			bytes, _ := io.Copy(io.Discard, serverConn)
			received <- int(bytes)
		}()
		client := &Client{conn: clientConn, r: bufio.NewReader(clientConn)}
		if _, err := client.Command(context.Background(), "SELECT "+Quote(name)); !errors.Is(err, ErrProtocol) {
			t.Errorf("Command(SELECT %q) = %v, want ErrProtocol", name, err)
		}
		if _, _, err := client.FetchLiteral(context.Background(), "UID SEARCH HEADER Message-ID "+Quote(name), 1); !errors.Is(err, ErrProtocol) {
			t.Errorf("FetchLiteral(%q) = %v, want ErrProtocol", name, err)
		}
		clientConn.Close()
		if bytes := <-received; bytes != 0 {
			t.Errorf("command with %q wrote %d bytes", name, bytes)
		}
		serverConn.Close()
	}
}
