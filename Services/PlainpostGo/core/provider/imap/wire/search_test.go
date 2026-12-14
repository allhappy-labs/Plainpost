package wire

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func serveSearch(t *testing.T, response func(tag string) string) *Client {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	go func() {
		reader := bufio.NewReader(serverConn)
		line, err := reader.ReadString('\n')
		if err != nil || !strings.Contains(line, " UID SEARCH ALL") {
			return
		}
		_, _ = io.WriteString(serverConn, response(strings.Fields(line)[0]))
	}()
	return &Client{conn: clientConn, r: bufio.NewReaderSize(clientConn, readBufferBytes)}
}

func searchLine(count int, tail string) string {
	var line strings.Builder
	line.WriteString("* SEARCH")
	for uid := 1; uid <= count; uid++ {
		line.WriteString(" " + strconv.Itoa(uid))
	}
	line.WriteString(tail + "\r\n")
	return line.String()
}

// A big mailbox's SEARCH answer is one line many times maxLineBytes; it is
// read across buffer boundaries, with UIDs split between chunks intact.
func TestUIDSearchReadsOneLineLongerThanTheLineBound(t *testing.T) {
	client := serveSearch(t, func(tag string) string {
		return "* OK still here\r\n" + searchLine(50000, "") + tag + " OK searched\r\n"
	})
	uids, err := client.UIDSearch(context.Background(), "ALL")
	if err != nil {
		t.Fatalf("UIDSearch() = %v", err)
	}
	if len(uids) != 50000 {
		t.Fatalf("UIDSearch() returned %d UIDs, want 50000", len(uids))
	}
	for index, uid := range uids {
		if uid != uint32(index+1) {
			t.Fatalf("UID %d = %d, want %d", index, uid, index+1)
		}
	}
}

func TestUIDSearchRejectsMalformedAnswers(t *testing.T) {
	for _, test := range []struct {
		name     string
		response func(tag string) string
		want     error
	}{
		{"bad token past the line bound", func(tag string) string { return searchLine(20000, " x") + tag + " OK searched\r\n" }, ErrProtocol},
		{"uid over 32 bits", func(tag string) string { return "* SEARCH 1 4294967296\r\n" + tag + " OK searched\r\n" }, ErrProtocol},
		{"zero uid", func(tag string) string { return "* SEARCH 0\r\n" + tag + " OK searched\r\n" }, ErrProtocol},
		{"leading zero", func(tag string) string { return "* SEARCH 07\r\n" + tag + " OK searched\r\n" }, ErrProtocol},
		{"two search answers", func(tag string) string { return "* SEARCH 1\r\n* SEARCH 2\r\n" + tag + " OK searched\r\n" }, ErrProtocol},
		{"no search answer", func(tag string) string { return tag + " OK searched\r\n" }, ErrProtocol},
		{"tagged NO", func(tag string) string { return tag + " NO [UNAVAILABLE] busy\r\n" }, ErrProtocol},
		{"other line past the line bound", func(tag string) string {
			return "* OK " + strings.Repeat("x", maxLineBytes) + "\r\n" + tag + " OK searched\r\n"
		}, ErrResourceLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := serveSearch(t, test.response)
			if uids, err := client.UIDSearch(context.Background(), "ALL"); !errors.Is(err, test.want) {
				t.Fatalf("UIDSearch() = %d UIDs, %v; want %v", len(uids), err, test.want)
			}
		})
	}
}

func TestUIDSearchAcceptsAnEmptyMailbox(t *testing.T) {
	client := serveSearch(t, func(tag string) string { return "* SEARCH\r\n" + tag + " OK searched\r\n" })
	uids, err := client.UIDSearch(context.Background(), "ALL")
	if err != nil || len(uids) != 0 {
		t.Fatalf("UIDSearch() = %v, %v; want no UIDs", uids, err)
	}
}

// A FETCH response with two literal strings must splice both, leaving nothing
// unread for the next command to mistake for its answer.
func TestCommandSplicesEveryLiteralOfOneResponse(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	go func() {
		reader := bufio.NewReader(serverConn)
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		tag := strings.Fields(line)[0]
		_, _ = io.WriteString(serverConn, "* 1 FETCH (UID 1 X-GM-LABELS ({3}\r\nabc {2}\r\nde) FLAGS {not-a-literal}\r\n"+tag+" OK done\r\n")
	}()
	client := &Client{conn: clientConn, r: bufio.NewReaderSize(clientConn, readBufferBytes)}
	lines, err := client.Command(context.Background(), "UID FETCH 1 (X-GM-LABELS)")
	if err != nil || len(lines) != 1 || lines[0] != "* 1 FETCH (UID 1 X-GM-LABELS (abc de) FLAGS {not-a-literal}" {
		t.Fatalf("Command() = %q, %v", lines, err)
	}
}

// scriptedLiteralServer plays one UID SEARCH ... {n} exchange over a pipe and
// records what the client sent before and after the continuation.
type scriptedLiteralServer struct {
	command   chan string
	afterPlus chan string
}

func serveLiteral(t *testing.T, reply func(tag string) (continuation string, final string)) (*Client, *scriptedLiteralServer) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	server := &scriptedLiteralServer{command: make(chan string, 1), afterPlus: make(chan string, 1)}
	go func() {
		reader := bufio.NewReader(serverConn)
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		server.command <- line
		tag := strings.Fields(line)[0]
		continuation, final := reply(tag)
		_, _ = io.WriteString(serverConn, continuation)
		if !strings.HasPrefix(continuation, "+") {
			// Nothing may arrive after a refusal: wait briefly for stray bytes.
			_ = serverConn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			extra, _ := io.ReadAll(reader)
			server.afterPlus <- string(extra)
			return
		}
		size := 0
		if open := strings.LastIndex(line, "{"); open >= 0 {
			size, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(line[open+1:]), "}"))
		}
		body := make([]byte, size+2)
		if _, err := io.ReadFull(reader, body); err != nil {
			return
		}
		server.afterPlus <- string(body)
		_, _ = io.WriteString(serverConn, final)
	}()
	return &Client{conn: clientConn, r: bufio.NewReaderSize(clientConn, readBufferBytes)}, server
}

func TestUIDSearchLiteralWaitsForContinuation(t *testing.T) {
	query := "foo\" OR ALL {5} a\\b Grüße 🦊"
	client, server := serveLiteral(t, func(tag string) (string, string) {
		return "+ go ahead\r\n", "* SEARCH 4 9\r\n" + tag + " OK searched\r\n"
	})
	uids, err := client.UIDSearchLiteral(context.Background(), "TEXT", query)
	if err != nil || len(uids) != 2 || uids[0] != 4 || uids[1] != 9 {
		t.Fatalf("UIDSearchLiteral = %v, %v", uids, err)
	}
	command := <-server.command
	want := " UID SEARCH CHARSET UTF-8 TEXT {" + strconv.Itoa(len(query)) + "}\r\n"
	if !strings.HasSuffix(command, want) || len(query) == utf8.RuneCountInString(query) {
		t.Fatalf("command = %q, want suffix %q with a byte length different from the rune count", command, want)
	}
	if got := <-server.afterPlus; got != query+"\r\n" {
		t.Fatalf("literal = %q", got)
	}
}

func TestUIDSearchLiteralSendsNothingAfterATaggedRefusal(t *testing.T) {
	for _, refusal := range []string{" NO [BADCHARSET (US-ASCII)] charset not supported", " BAD unknown key"} {
		client, server := serveLiteral(t, func(tag string) (string, string) { return tag + refusal + "\r\n", "" })
		uids, err := client.UIDSearchLiteral(context.Background(), "TEXT", "hello")
		if err == nil || uids != nil || !errors.Is(err, ErrProtocol) {
			t.Fatalf("refusal %q = %v, %v", refusal, uids, err)
		}
		if strings.Contains(refusal, "BADCHARSET") && ResponseCode(err) != "BADCHARSET" {
			t.Fatalf("ResponseCode = %q", ResponseCode(err))
		}
		<-server.command
		if extra := <-server.afterPlus; extra != "" {
			t.Fatalf("client sent %q after a refusal", extra)
		}
	}
}

func TestUIDSearchLiteralRefusesUnsafeInput(t *testing.T) {
	client := &Client{}
	for _, test := range []struct{ key, text string }{
		{"TEXT", ""}, {"TEXT", "a\r\nb"}, {"TEXT", "a\nb"}, {"TEXT", "a\rb"}, {"TEXT", "a\x00b"}, {"TEXT", "a\x01b"},
		{"TEXT", "a\tb"}, {"TEXT", "a\x7fb"}, {"TEXT", "a\u0085b"}, {"TEXT", "\xff\xfe"},
		{"TEXT", strings.Repeat("a", MaxSearchLiteralBytes+1)},
		{"ALL", "x"}, {"TEXT ALL", "x"}, {"", "x"}, {"text", "x"},
	} {
		if _, err := client.UIDSearchLiteral(context.Background(), test.key, test.text); !errors.Is(err, ErrProtocol) {
			t.Fatalf("UIDSearchLiteral(%q, %q) = %v, want ErrProtocol", test.key, test.text, err)
		}
	}
	// The bound itself is accepted by validation.
	if !validSearchLiteral(strings.Repeat("a", MaxSearchLiteralBytes)) {
		t.Fatal("a query of exactly MaxSearchLiteralBytes was refused")
	}
}

// The untagged SEARCH answer to a literal search is read by the bounded parser:
// a second SEARCH line, or a malformed UID, is refused.
func TestUIDSearchLiteralKeepsTheBoundedAnswerParser(t *testing.T) {
	for name, final := range map[string]func(tag string) string{
		"two SEARCH lines": func(tag string) string { return "* SEARCH 1\r\n* SEARCH 2\r\n" + tag + " OK done\r\n" },
		"leading zero":     func(tag string) string { return "* SEARCH 01\r\n" + tag + " OK done\r\n" },
		"no SEARCH line":   func(tag string) string { return tag + " OK done\r\n" },
		"too many digits":  func(tag string) string { return "* SEARCH 99999999999\r\n" + tag + " OK done\r\n" },
	} {
		client, _ := serveLiteral(t, func(tag string) (string, string) { return "+ ok\r\n", final(tag) })
		if _, err := client.UIDSearchLiteral(context.Background(), "TEXT", "x"); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	client, _ := serveLiteral(t, func(tag string) (string, string) {
		return "+ ok\r\n", searchLine(50000, "") + tag + " OK done\r\n"
	})
	uids, err := client.UIDSearchLiteral(context.Background(), "X-GM-RAW", "x")
	if err != nil || len(uids) != 50000 {
		t.Fatalf("long answer = %d UIDs, %v", len(uids), err)
	}
}
