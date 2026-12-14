package wire

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorIMAPXOAUTH2Refusals is the Go reader of
// Protocol/provider-failure-v1/fixtures/imap-xoauth2-refusals.json: a local
// peer refuses AUTHENTICATE XOAUTH2 (after the SASL error challenge when the
// case says so) and the sign-in's error is compared with the case's.
func TestVectorIMAPXOAUTH2Refusals(t *testing.T) {
	result := contracttest.Run(t, "provider-failure-v1", "imap-xoauth2-refusals.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			Challenged bool   `json:"challenged"`
			Response   string `json:"response"`
		}
		var want struct {
			Core  string `json:"core"`
			Swift string `json:"swift"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &want)
		err := refusedXOAUTH2SignIn(t, input.Challenged, input.Response)
		got := ""
		switch {
		case errors.Is(err, ErrAuthentication):
			got = "authentication"
		case errors.Is(err, ErrUnavailable):
			got = "unavailable"
		}
		if got != want.Core {
			t.Fatalf("sign-in error = %v (%q), want %q", err, got, want.Core)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no imap-xoauth2-refusals case ran")
	}
}

func refusedXOAUTH2SignIn(t *testing.T, challenged bool, response string) error {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	go func() {
		reader := bufio.NewReader(serverConn)
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		tag := strings.Fields(line)[0]
		if _, err := serverConn.Write([]byte("* CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR\r\n" + tag + " OK capability\r\n")); err != nil {
			return
		}
		line, err = reader.ReadString('\n')
		if err != nil || !strings.Contains(line, "AUTHENTICATE XOAUTH2 ") {
			return
		}
		tag = strings.Fields(line)[0]
		if challenged {
			// Google's SASL error challenge; the client answers with an empty line.
			if _, err := serverConn.Write([]byte("+ eyJzdGF0dXMiOiI0MDAiLCJzY2hlbWVzIjoiQmVhcmVyIiwic2NvcGUiOiJodHRwczovL21haWwuZ29vZ2xlLmNvbS8ifQ==\r\n")); err != nil {
				return
			}
			if _, err := reader.ReadString('\n'); err != nil {
				return
			}
		}
		_, _ = serverConn.Write([]byte(tag + " " + response + "\r\n"))
	}()
	client := &Client{conn: clientConn, r: bufio.NewReader(clientConn)}
	return client.authenticate(context.Background(), "ada@example.test", "synthetic-token", true)
}
