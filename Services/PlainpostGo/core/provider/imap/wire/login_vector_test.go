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

// TestVectorIMAPLoginRefusals is the Go reader of
// Protocol/provider-failure-v1/fixtures/imap-login-refusals.json: a local peer
// refuses a password LOGIN with the case's tagged answer and the sign-in's
// error is compared with the case's.
func TestVectorIMAPLoginRefusals(t *testing.T) {
	result := contracttest.Run(t, "provider-failure-v1", "imap-login-refusals.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			Response string `json:"response"`
		}
		var want struct {
			Core  string `json:"core"`
			Swift string `json:"swift"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &want)
		err := refusedLogin(t, input.Response)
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
		t.Fatal("no imap-login-refusals case ran")
	}
}

func refusedLogin(t *testing.T, response string) error {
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
		if _, err := serverConn.Write([]byte("* CAPABILITY IMAP4rev1 AUTH=PLAIN\r\n" + tag + " OK capability\r\n")); err != nil {
			return
		}
		line, err = reader.ReadString('\n')
		if err != nil || !strings.Contains(line, " LOGIN ") {
			return
		}
		_, _ = serverConn.Write([]byte(strings.Fields(line)[0] + " " + response + "\r\n"))
	}()
	client := &Client{conn: clientConn, r: bufio.NewReader(clientConn)}
	return client.authenticate(context.Background(), "ada@example.test", "synthetic-password", false)
}
