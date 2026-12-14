package wire

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// serveLines plays a greeting-less server that writes script once the client
// sends its first command, and returns a client with the production read
// buffer, so lines and literals cross real buffer boundaries.
func serveLines(t *testing.T, script func(tag string) string) *Client {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	go func() {
		reader := bufio.NewReader(serverConn)
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = io.WriteString(serverConn, script(strings.Fields(line)[0]))
		_, _ = io.Copy(io.Discard, reader)
	}()
	return &Client{conn: clientConn, r: bufio.NewReaderSize(clientConn, readBufferBytes)}
}

// untaggedLine is one "* OK ..." line of exactly size bytes, CRLF included,
// whose body cycles through the alphabet so a dropped or repeated buffer shows.
func untaggedLine(size int) string {
	var body strings.Builder
	for i := 0; body.Len() < size-len("* OK ")-2; i++ {
		body.WriteByte('a' + byte(i%26))
	}
	return "* OK " + body.String() + "\r\n"
}

func TestReadLineGathersALineUpToTheLineBound(t *testing.T) {
	for _, size := range []int{readBufferBytes, readBufferBytes + 1, 10*readBufferBytes + 7, maxLineBytes} {
		long := untaggedLine(size)
		client := serveLines(t, func(tag string) string { return long + "* OK short\r\n" + tag + " OK done\r\n" })
		lines, err := client.Command(context.Background(), "NOOP")
		if err != nil {
			t.Fatalf("size %d: Command() = %v", size, err)
		}
		if len(lines) != 2 || lines[0] != strings.TrimSuffix(long, "\r\n") || lines[1] != "* OK short" {
			t.Fatalf("size %d: lines were not read intact (%d lines)", size, len(lines))
		}
	}
}

func TestReadLineRefusesALinePastTheLineBound(t *testing.T) {
	long := untaggedLine(maxLineBytes + 1)
	client := serveLines(t, func(tag string) string { return long + tag + " OK done\r\n" })
	if _, err := client.Command(context.Background(), "NOOP"); !errors.Is(err, ErrResourceLimit) {
		t.Fatalf("Command() = %v, want ErrResourceLimit", err)
	}
}

// A line cut off by a hangup after more than one buffer is an outage, not a
// resource limit.
func TestReadLineReportsAHangupInsideALongLine(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	go func() {
		defer serverConn.Close()
		if _, err := bufio.NewReader(serverConn).ReadString('\n'); err != nil {
			return
		}
		_, _ = io.WriteString(serverConn, untaggedLine(3 * readBufferBytes)[:2*readBufferBytes+5])
	}()
	client := &Client{conn: clientConn, r: bufio.NewReaderSize(clientConn, readBufferBytes)}
	if _, err := client.Command(context.Background(), "NOOP"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Command() = %v, want ErrUnavailable", err)
	}
}

// Another untagged line longer than the read buffer, inside a SEARCH answer,
// keeps the ordinary line bound rather than the SEARCH streaming.
func TestUIDSearchGathersAnotherLongLineUnderTheLineBound(t *testing.T) {
	long := untaggedLine(maxLineBytes)
	client := serveSearch(t, func(tag string) string { return long + searchLine(3, "") + tag + " OK searched\r\n" })
	uids, err := client.UIDSearch(context.Background(), "ALL")
	if err != nil || len(uids) != 3 {
		t.Fatalf("UIDSearch() = %v, %v; want three UIDs", uids, err)
	}
	client = serveSearch(t, func(tag string) string {
		return untaggedLine(maxLineBytes+1) + searchLine(3, "") + tag + " OK searched\r\n"
	})
	if _, err := client.UIDSearch(context.Background(), "ALL"); !errors.Is(err, ErrResourceLimit) {
		t.Fatalf("UIDSearch() = %v, want ErrResourceLimit", err)
	}
}

// A literal many times the read buffer streams through intact, and the
// connection is left at the next command's answer.
func TestFetchLiteralStreamsALiteralLargerThanTheReadBuffer(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef\r\n"), 64<<10/18*16)
	client := serveLines(t, func(tag string) string {
		return "* 1 FETCH (UID 7 BODY[] {" + strconv.Itoa(len(payload)) + "}\r\n" + string(payload) + ")\r\n" + tag + " OK done\r\n"
	})
	reader, size, err := client.FetchLiteral(context.Background(), "UID FETCH 7 (BODY.PEEK[])", int64(len(payload)))
	if err != nil || size != uint64(len(payload)) {
		t.Fatalf("FetchLiteral() = %d, %v", size, err)
	}
	got, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("literal = %d bytes, %v; want %d intact bytes", len(got), err, len(payload))
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
}

// An idle connection holds one read buffer of readBufferBytes, and reading a
// long line does not grow what it keeps.
func TestAnIdleClientKeepsOnlyItsReadBuffer(t *testing.T) {
	long := untaggedLine(maxLineBytes)
	client := serveLines(t, func(tag string) string { return long + tag + " OK done\r\n" })
	if _, err := client.Command(context.Background(), "NOOP"); err != nil {
		t.Fatalf("Command() = %v", err)
	}
	if size := client.r.Size(); size != readBufferBytes {
		t.Fatalf("read buffer = %d bytes, want %d", size, readBufferBytes)
	}
}

// BenchmarkReadShortLine pins the common path: a line that fits the read
// buffer costs only its string.
func BenchmarkReadShortLine(b *testing.B) {
	line := []byte("* 12 FETCH (UID 345 FLAGS (\\Seen \\Answered) MODSEQ (98765))\r\n")
	source := &repeatingReader{line: line}
	client := &Client{conn: nopConn{}, r: bufio.NewReaderSize(source, readBufferBytes)}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := client.readLine(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

type repeatingReader struct {
	line   []byte
	offset int
}

func (r *repeatingReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		copied := copy(p[n:], r.line[r.offset:])
		n += copied
		r.offset = (r.offset + copied) % len(r.line)
	}
	return n, nil
}

type nopConn struct{ net.Conn }

func (nopConn) SetDeadline(time.Time) error { return nil }
