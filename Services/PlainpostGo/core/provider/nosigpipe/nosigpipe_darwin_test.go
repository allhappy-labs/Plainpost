package nosigpipe

import (
	"context"
	"net"
	"syscall"
	"testing"
)

// On Darwin the dialed socket carries SO_NOSIGPIPE.
func TestDialedSocketCarriesNoSIGPIPE(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		if conn, err := listener.Accept(); err == nil {
			defer conn.Close()
			buffer := make([]byte, 1)
			_, _ = conn.Read(buffer)
		}
	}()
	conn, err := Dialer(net.Dialer{}).DialContext(context.Background(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	value := 0
	var getErr error
	_ = raw.Control(func(fd uintptr) {
		value, getErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_NOSIGPIPE)
	})
	if getErr != nil || value == 0 {
		t.Fatalf("SO_NOSIGPIPE = %d (%v), want set", value, getErr)
	}
}
