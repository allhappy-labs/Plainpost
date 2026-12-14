package wire

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// xoauth2Transcript plays a server without SASL-IR: it answers AUTHENTICATE
// XOAUTH2 with a bare continuation, then follows script, recording every line
// the client sends after CAPABILITY.
func xoauth2Transcript(t *testing.T, script func(tag string, reader *bufio.Reader, conn net.Conn, record func(string))) (error, []string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	var sent []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer serverConn.Close()
		reader := bufio.NewReader(serverConn)
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = serverConn.Write([]byte("* CAPABILITY IMAP4rev1 AUTH=XOAUTH2\r\n" + strings.Fields(line)[0] + " OK capability\r\n"))
		line, err = reader.ReadString('\n')
		if err != nil {
			return
		}
		sent = append(sent, strings.TrimRight(line, "\r\n"))
		script(strings.Fields(line)[0], reader, serverConn, func(line string) { sent = append(sent, strings.TrimRight(line, "\r\n")) })
		// Hold this end open until the client closes its own: net.Pipe's
		// SetDeadline fails once the peer has closed, even with the answer
		// already in the client's read buffer, which a TCP peer's close
		// would not do.
		_, _ = io.Copy(io.Discard, reader)
	}()
	client := &Client{conn: clientConn, r: bufio.NewReader(clientConn)}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := client.authenticate(ctx, "ada@example.test", "synthetic-token", true)
	_ = clientConn.Close()
	<-done
	return err, sent
}

func xoauth2Payload() string {
	return base64.StdEncoding.EncodeToString([]byte("user=ada@example.test\x01auth=Bearer synthetic-token\x01\x01"))
}

// Without SASL-IR the command carries no initial response: the token follows
// the server's "+" continuation (RFC 4959 absent; IMAPClient.authenticateXOAUTH2).
func TestXOAUTH2WithoutSASLIRSendsTheTokenAfterTheContinuation(t *testing.T) {
	err, sent := xoauth2Transcript(t, func(tag string, reader *bufio.Reader, conn net.Conn, record func(string)) {
		_, _ = conn.Write([]byte("+ \r\n"))
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		record(line)
		_, _ = conn.Write([]byte(tag + " OK authenticated\r\n"))
		line, err = reader.ReadString('\n')
		if err != nil {
			return
		}
		record(line)
		_, _ = conn.Write([]byte("* CAPABILITY IMAP4rev1 IDLE\r\n" + strings.Fields(line)[0] + " OK post-auth\r\n"))
	})
	if err != nil {
		t.Fatalf("authenticate() = %v", err)
	}
	want := []string{"A0002 AUTHENTICATE XOAUTH2", xoauth2Payload(), "A0003 CAPABILITY"}
	if strings.Join(sent, "|") != strings.Join(want, "|") {
		t.Fatalf("client sent %q, want %q", sent, want)
	}
}

// After the token, a second continuation is the SASL error challenge: the
// client answers with an empty line and the tagged NO that follows is a
// credential refusal.
func TestXOAUTH2WithoutSASLIRAnswersTheErrorChallenge(t *testing.T) {
	err, sent := xoauth2Transcript(t, func(tag string, reader *bufio.Reader, conn net.Conn, record func(string)) {
		_, _ = conn.Write([]byte("+ \r\n"))
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		record(line)
		_, _ = conn.Write([]byte("+ eyJzdGF0dXMiOiI0MDEiLCJzY2hlbWVzIjoiYmVhcmVyIn0=\r\n"))
		line, err = reader.ReadString('\n')
		if err != nil {
			return
		}
		record(line)
		_, _ = conn.Write([]byte(tag + " NO [AUTHENTICATIONFAILED] Invalid credentials (Failure)\r\n"))
	})
	if !errors.Is(err, ErrAuthentication) {
		t.Fatalf("authenticate() = %v, want ErrAuthentication", err)
	}
	want := []string{"A0002 AUTHENTICATE XOAUTH2", xoauth2Payload(), ""}
	if strings.Join(sent, "|") != strings.Join(want, "|") {
		t.Fatalf("client sent %q, want %q", sent, want)
	}
}

// A refusal without the challenge keeps the no-challenge classification: Gmail's
// load refusal stays temporary even when the token followed a continuation.
func TestXOAUTH2WithoutSASLIRRefusalWithoutChallengeIsTemporary(t *testing.T) {
	err, _ := xoauth2Transcript(t, func(tag string, reader *bufio.Reader, conn net.Conn, record func(string)) {
		_, _ = conn.Write([]byte("+ \r\n"))
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
		_, _ = conn.Write([]byte(tag + " NO [ALERT] Too many simultaneous connections. (Failure)\r\n"))
	})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("authenticate() = %v, want ErrUnavailable", err)
	}
}

// A continuation after the challenge was answered is a protocol failure, not
// another empty answer.
func TestXOAUTH2ThirdContinuationIsAProtocolFailure(t *testing.T) {
	err, _ := xoauth2Transcript(t, func(tag string, reader *bufio.Reader, conn net.Conn, record func(string)) {
		for range 2 {
			_, _ = conn.Write([]byte("+ \r\n"))
			if _, err := reader.ReadString('\n'); err != nil {
				return
			}
		}
		_, _ = conn.Write([]byte("+ \r\n"))
		_, _ = reader.ReadString('\n')
	})
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("authenticate() = %v, want ErrProtocol", err)
	}
}
