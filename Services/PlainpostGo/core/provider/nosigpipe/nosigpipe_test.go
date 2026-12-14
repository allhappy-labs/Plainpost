package nosigpipe

import (
	"context"
	"net"
	"testing"
)

// A socket the dialer opens connects normally (and, on Darwin, carries SO_NOSIGPIPE).
func TestDialerConnects(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		if conn, err := listener.Accept(); err == nil {
			conn.Close()
		}
	}()
	conn, err := Dialer(net.Dialer{}).DialContext(context.Background(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	conn.Close()
}
