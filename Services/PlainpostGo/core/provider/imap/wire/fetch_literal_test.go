package wire

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// fetchLiteralServer answers the client's one FETCH with script, the tag substituted for "{tag}", and reports what
// it read after the command (nothing, unless the client sends another).
func fetchLiteralServer(t *testing.T, script string) (*Client, *deadlineRecordingConn, func()) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	recording := &deadlineRecordingConn{Conn: clientConn}
	client := &Client{conn: recording, r: bufio.NewReaderSize(recording, readBufferBytes)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		line, err := bufio.NewReader(serverConn).ReadString('\n')
		if err != nil {
			return
		}
		tag := strings.Fields(line)[0]
		_, _ = io.WriteString(serverConn, strings.ReplaceAll(script, "{tag}", tag))
	}()
	return client, recording, func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
		<-done
	}
}

func fetchPart(t *testing.T, script, command string) (string, error) {
	t.Helper()
	client, _, stop := fetchLiteralServer(t, script)
	defer stop()
	stream, size, err := client.FetchLiteral(context.Background(), command, 1<<20)
	if err != nil {
		return "", err
	}
	defer stream.Close()
	body, err := io.ReadAll(stream)
	if err == nil && uint64(len(body)) != size {
		t.Fatalf("read %d bytes of a %d-byte literal", len(body), size)
	}
	return string(body), err
}

// PRV-4: the three response shapes the audit reproduced over net.Pipe, plus their neighbours. Each failed with
// ErrProtocol or ErrResourceLimit before the fix.
func TestFetchLiteralAcceptsLegalResponseShapes(t *testing.T) {
	cases := []struct {
		name, script, want string
	}{
		{"exists-before-completion", "* 1 FETCH (UID 5 BODY[1] {3}\r\nabc)\r\n* 2 EXISTS\r\n{tag} OK done\r\n", "abc"},
		{"uid-after-literal", "* 1 FETCH (BODY[1] {3}\r\nabc UID 5)\r\n{tag} OK done\r\n", "abc"},
		{"brace-word-in-untagged-ok", "* OK [ALERT] maintenance {tonight}\r\n* 1 FETCH (UID 5 BODY[1] {3}\r\nabc)\r\n{tag} OK done\r\n", "abc"},
		{"recent-flags-and-expunge-after", "* 1 FETCH (UID 5 BODY[1] {3}\r\nabc FLAGS (\\Seen))\r\n* 3 RECENT\r\n* 2 FETCH (FLAGS (\\Seen))\r\n* 4 EXPUNGE\r\n{tag} OK done\r\n", "abc"},
		{"unrelated-literal-before", "* 7 FETCH (UID 9 BODY[1] {4}\r\nnope)\r\n* 1 FETCH (UID 5 BODY[1] {3}\r\nabc)\r\n{tag} OK done\r\n", "abc"},
		{"other-section-before", "* 1 FETCH (UID 5 BODY[HEADER] {4}\r\nhead)\r\n* 1 FETCH (UID 5 BODY[1] {3}\r\nabc)\r\n{tag} OK done\r\n", "abc"},
		{"untagged-literal-after", "* 1 FETCH (UID 5 BODY[1] {3}\r\nabc)\r\n* 2 FETCH (X-GM-LABELS ({5}\r\nInbox))\r\n{tag} OK done\r\n", "abc"},
		{"flags-before-body", "* 1 FETCH (FLAGS (\\Seen) UID 5 BODY[1] {3}\r\nabc)\r\n{tag} OK done\r\n", "abc"},
		{"lowercase-fetch", "* 1 fetch (uid 5 body[1] {3}\r\nabc)\r\n{tag} OK done\r\n", "abc"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := fetchPart(t, c.script, "UID FETCH 5 (BODY.PEEK[1])")
			if err != nil || got != c.want {
				t.Fatalf("FetchLiteral = %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

func TestFetchLiteralMatchesHeaderFieldsByFirstWord(t *testing.T) {
	script := "* 1 FETCH (UID 5 BODY[HEADER.FIELDS (\"FROM\" \"TO\")] {4}\r\nhead)\r\n{tag} OK done\r\n"
	got, err := fetchPart(t, script, "UID FETCH 5 (BODY.PEEK[HEADER.FIELDS (From To)])")
	if err != nil || got != "head" {
		t.Fatalf("FetchLiteral = %q, %v", got, err)
	}
}

func TestFetchLiteralRefusesAnotherMessagesBody(t *testing.T) {
	cases := []struct {
		name, script string
		want         error
	}{
		// Only another UID's body arrives: it is read past, and the command completes without the part.
		{"other-uid-only", "* 7 FETCH (UID 9 BODY[1] {4}\r\nnope)\r\n{tag} OK done\r\n", ErrMessageMissing},
		// The UID after the literal names another message.
		{"other-uid-after-literal", "* 1 FETCH (BODY[1] {3}\r\nabc UID 9)\r\n{tag} OK done\r\n", ErrProtocol},
		// A literal in a non-FETCH untagged response is not the part.
		{"untagged-ok-literal", "* OK [ALERT] {4}\r\nnope\r\n{tag} OK done\r\n", ErrMessageMissing},
		// After the literal the FETCH must continue or close.
		{"garbage-after-literal", "* 1 FETCH (UID 5 BODY[1] {3}\r\nabcX\r\n{tag} OK done\r\n", ErrProtocol},
		// Another command's tag is not this one's completion.
		{"foreign-tag", "* 1 FETCH (UID 5 BODY[1] {3}\r\nabc)\r\nZ999 OK done\r\n", ErrProtocol},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := fetchPart(t, c.script, "UID FETCH 5 (BODY.PEEK[1])")
			if !errors.Is(err, c.want) {
				t.Fatalf("FetchLiteral = %q, %v; want %v", got, err, c.want)
			}
		})
	}
}

func TestFetchLiteralBoundsSkippedLiterals(t *testing.T) {
	script := "* OK [ALERT] {9999999999}\r\n"
	client, _, stop := fetchLiteralServer(t, script)
	defer stop()
	if _, _, err := client.FetchLiteral(context.Background(), "UID FETCH 5 (BODY.PEEK[1])", 1<<20); !errors.Is(err, ErrResourceLimit) {
		t.Fatalf("FetchLiteral = %v, want ErrResourceLimit", err)
	}
}

// PRV-3: the window grows with the literal, and each literal read waits at most literalIdleLimit for progress.
func TestLiteralWindowScalesWithSize(t *testing.T) {
	if got := LiteralWindow(0); got != fetchLimit {
		t.Fatalf("LiteralWindow(0) = %s", got)
	}
	if got, want := LiteralWindow(34<<20), fetchLimit+544*time.Second; got != want {
		t.Fatalf("LiteralWindow(34 MiB) = %s, want %s", got, want)
	}
}

func TestFetchLiteralWindowScalesAndReadsUnderProgressDeadline(t *testing.T) {
	const size = 64 << 20 // announced; the test reads only the deadline, not the bytes
	client, recording, stop := fetchLiteralServer(t, "* 1 FETCH (UID 5 BODY[1] {67108864}\r\nabc")
	defer stop()
	started := time.Now()
	stream, _, err := client.FetchLiteral(context.Background(), "UID FETCH 5 (BODY.PEEK[1])", size)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	window, ok := stream.(*literal).ctx.Deadline()
	if !ok || window.Before(started.Add(fetchLimit+time.Duration(size/(64<<10))*time.Second-time.Second)) {
		t.Fatalf("literal window ends %s after the command; want about %s", window.Sub(started), LiteralWindow(size))
	}
	buffer := make([]byte, 3)
	if _, err := io.ReadFull(stream, buffer); err != nil {
		t.Fatal(err)
	}
	read := recording.lastDeadline()
	if read.After(time.Now().Add(literalIdleLimit)) || read.Before(started.Add(literalIdleLimit-5*time.Second)) {
		t.Fatalf("literal read deadline %s after the command; want about %s", read.Sub(started), literalIdleLimit)
	}
}
