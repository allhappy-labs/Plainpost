package wire

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

func serveFetch(t *testing.T, response func(tag string) string) (*Client, <-chan string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	commands := make(chan string, 1)
	go func() {
		reader := bufio.NewReader(serverConn)
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		commands <- strings.TrimSuffix(line, "\r\n")
		_, _ = io.WriteString(serverConn, response(strings.Fields(line)[0]))
	}()
	return &Client{conn: clientConn, r: bufio.NewReaderSize(clientConn, readBufferBytes)}, commands
}

// One FETCH answers for many messages in one round trip; every literal is
// cut out of its line and returned beside it.
func TestFetchResponsesSeparatesLiteralsFromEveryMessage(t *testing.T) {
	client, commands := serveFetch(t, func(tag string) string {
		return "* 1 FETCH (UID 4 BODY[HEADER] {5}\r\nhead1 FLAGS (\\Seen))\r\n" +
			"* 2 FETCH (UID 5 BODY[1] {3}\r\nab) BODY[2] {2}\r\nxy)\r\n" +
			"* 3 EXPUNGE\r\n" +
			tag + " OK done\r\n"
	})
	responses, err := client.FetchResponses(context.Background(), "UID FETCH 4:5 (BODY.PEEK[HEADER])", 1024, 1<<20)
	if err != nil {
		t.Fatalf("FetchResponses() = %v", err)
	}
	if command := <-commands; !strings.HasSuffix(command, " UID FETCH 4:5 (BODY.PEEK[HEADER])") {
		t.Fatalf("command = %q", command)
	}
	if len(responses) != 3 {
		t.Fatalf("responses = %d, want 3", len(responses))
	}
	if got := responses[0].Line; got != "* 1 FETCH (UID 4 BODY[HEADER] {#0} FLAGS (\\Seen))" {
		t.Fatalf("first line = %q", got)
	}
	if string(responses[0].Literals[0]) != "head1" {
		t.Fatalf("first literal = %q", responses[0].Literals[0])
	}
	if got := responses[1].Line; got != "* 2 FETCH (UID 5 BODY[1] {#0} BODY[2] {#1})" {
		t.Fatalf("second line = %q", got)
	}
	if string(responses[1].Literals[0]) != "ab)" || string(responses[1].Literals[1]) != "xy" {
		t.Fatalf("second literals = %q", responses[1].Literals)
	}
	if responses[2].Line != "* 3 EXPUNGE" || len(responses[2].Literals) != 0 {
		t.Fatalf("third response = %+v", responses[2])
	}
}

// A literal past the per-literal bound is read past, not kept, and the rest
// of the batch still arrives on the same connection.
func TestFetchResponsesReadsPastAnOversizedLiteral(t *testing.T) {
	client, _ := serveFetch(t, func(tag string) string {
		return "* 1 FETCH (UID 1 BODY[HEADER] {12}\r\n0123456789ab)\r\n" +
			"* 2 FETCH (UID 2 BODY[HEADER] {2}\r\nok)\r\n" + tag + " OK done\r\n"
	})
	responses, err := client.FetchResponses(context.Background(), "UID FETCH 1:2 (BODY.PEEK[HEADER])", 4, 1<<20)
	if err != nil {
		t.Fatalf("FetchResponses() = %v", err)
	}
	if len(responses) != 2 || responses[0].Literals[0] != nil || string(responses[1].Literals[0]) != "ok" {
		t.Fatalf("responses = %+v", responses)
	}
}

func TestFetchResponsesBoundsTheWholeAnswer(t *testing.T) {
	client, _ := serveFetch(t, func(tag string) string {
		return "* 1 FETCH (UID 1 BODY[HEADER] {64}\r\n" + strings.Repeat("x", 64) + ")\r\n" + tag + " OK done\r\n"
	})
	if _, err := client.FetchResponses(context.Background(), "UID FETCH 1 (BODY.PEEK[HEADER])", 1024, 48); !errors.Is(err, ErrResourceLimit) {
		t.Fatalf("FetchResponses() = %v, want ErrResourceLimit", err)
	}
}

func TestFetchResponsesReturnsATaggedFailure(t *testing.T) {
	client, _ := serveFetch(t, func(tag string) string { return tag + " NO [LIMIT] slow down\r\n" })
	_, err := client.FetchResponses(context.Background(), "UID FETCH 1 (FLAGS)", 1024, 1<<20)
	var failure *TaggedFailure
	if !errors.As(err, &failure) {
		t.Fatalf("FetchResponses() = %v, want a tagged failure", err)
	}
}

func TestUIDSetUsesRangesForConsecutiveUIDs(t *testing.T) {
	for _, test := range []struct {
		uids []uint32
		want string
	}{
		{[]uint32{7}, "7"},
		{[]uint32{3, 4, 5, 6, 7, 9, 12, 13}, "3:7,9,12:13"},
		{[]uint32{13, 3, 12, 4}, "3:4,12:13"},
		{[]uint32{4294967294, 4294967295}, "4294967294:4294967295"},
	} {
		if got := UIDSet(test.uids); got != test.want {
			t.Fatalf("UIDSet(%v) = %q, want %q", test.uids, got, test.want)
		}
	}
}
