package wire

import (
	"bufio"
	"context"
	"errors"
	"net"
	"testing"
)

// A tagged NO keeps its response code, and is still ErrProtocol to every other caller.
func TestCommandKeepsTheTaggedNOResponseCode(t *testing.T) {
	for answer, want := range map[string]string{
		"A0001 NO [UNAVAILABLE] try later\r\n": "UNAVAILABLE",
		"A0001 NO [alreadyexists] exists\r\n":  "ALREADYEXISTS",
		"A0001 BAD [LIMIT] too many\r\n":       "LIMIT",
		"A0001 NO no code here\r\n":            "",
		"A0001 NO [UNTERMINATED code\r\n":      "",
	} {
		clientConn, serverConn := net.Pipe()
		go func() {
			reader := bufio.NewReader(serverConn)
			if _, err := reader.ReadString('\n'); err != nil {
				return
			}
			_, _ = serverConn.Write([]byte(answer))
		}()
		client := &Client{conn: clientConn, r: bufio.NewReader(clientConn)}
		_, err := client.command(context.Background(), `CREATE "x"`)
		if !errors.Is(err, ErrProtocol) || ResponseCode(err) != want {
			t.Fatalf("%q: err = %v code = %q; want ErrProtocol with %q", answer, err, ResponseCode(err), want)
		}
		_ = clientConn.Close()
		_ = serverConn.Close()
	}
	if ResponseCode(ErrUnavailable) != "" || ResponseCode(nil) != "" {
		t.Fatal("a non-tagged error has a response code")
	}
}
