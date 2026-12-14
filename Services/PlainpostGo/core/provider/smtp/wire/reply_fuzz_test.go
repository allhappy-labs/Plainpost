package wire

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"reflect"
	"testing"
	"time"
)

// replyConn is a connection that only takes deadlines: response reads from the client's reader, never the conn.
type replyConn struct{ net.Conn }

func (replyConn) SetDeadline(time.Time) error { return nil }
func (replyConn) Close() error                { return nil }

func readReply(data []byte) (int, []string, error) {
	c := &client{conn: replyConn{}, r: bufio.NewReader(bytes.NewReader(data))}
	return c.response(context.Background())
}

// TestSMTPReplyParsing covers the reply grammar (RFC 5321 §4.2): a bare "NNN" line is a last line with no text, and
// a code that isn't three ASCII digits is a protocol error. Before PRV-2 a 5-byte "220\r\n" sliced line[4:3] and
// panicked, so a plaintext greeting on a STARTTLS port could end the process.
func TestSMTPReplyParsing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply string
		code  int
		lines []string
		err   error
	}{
		{name: "bare greeting", reply: "220\r\n", code: 220, lines: []string{""}},
		{name: "bare zero code", reply: "000\r\n", code: 0, lines: []string{""}},
		{name: "bare accept after a continuation", reply: "250-mx.example\r\n250\r\n", code: 250, lines: []string{"mx.example", ""}},
		{name: "empty text", reply: "250 \r\n", code: 250, lines: []string{""}},
		{name: "text", reply: "250 OK queued\r\n", code: 250, lines: []string{"OK queued"}},
		{name: "multiline", reply: "250-mx.example\r\n250-PIPELINING\r\n250 SMTPUTF8\r\n", code: 250, lines: []string{"mx.example", "PIPELINING", "SMTPUTF8"}},
		{name: "signed code", reply: "+25 x\r\n", err: ErrProtocol},
		{name: "negative code", reply: "-25 x\r\n", err: ErrProtocol},
		{name: "letters", reply: "2x0 x\r\n", err: ErrProtocol},
		{name: "bad separator", reply: "250_x\r\n", err: ErrProtocol},
		{name: "short line", reply: "25\r\n", err: ErrUnavailable},
		{name: "no CRLF", reply: "250\n", err: ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, lines, err := readReply([]byte(tc.reply))
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("response(%q) error = %v, want %v", tc.reply, err, tc.err)
				}
				return
			}
			if err != nil || code != tc.code || !reflect.DeepEqual(lines, tc.lines) {
				t.Fatalf("response(%q) = %d %q %v, want %d %q", tc.reply, code, lines, err, tc.code, tc.lines)
			}
		})
	}
}

// FuzzSMTPResponse feeds arbitrary server bytes to the reply parser (PRV-2): it must never panic, and a reply it
// accepts has a three-digit code and at least one line.
func FuzzSMTPResponse(f *testing.F) {
	for _, seed := range []string{
		"220\r\n",
		"000\r\n",
		"250\r\n",
		"250 \r\n",
		"220 mx.example ESMTP\r\n",
		"250-mx.example\r\n250-STARTTLS\r\n250 SMTPUTF8\r\n",
		"250-mx.example\r\n250\r\n",
		"354 go ahead\r\n",
		"+25 x\r\n",
		"2x0 x\r\n",
		"250_x\r\n",
		"25\r\n",
		"250\n",
		"\r\n",
		"",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		code, lines, err := readReply(data)
		if err != nil {
			return
		}
		if code < 0 || code > 999 {
			t.Fatalf("response(%q) code = %d, outside 000-999", data, code)
		}
		if len(lines) == 0 {
			t.Fatalf("response(%q) accepted a reply with no line", data)
		}
	})
}
