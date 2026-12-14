package provider

import (
	"net"
	"sync/atomic"
)

// meteredConn counts the bytes read from one provider connection.
type meteredConn struct {
	net.Conn
	read *atomic.Uint64
}

func (conn *meteredConn) Read(buffer []byte) (int, error) {
	n, err := conn.Conn.Read(buffer)
	if n > 0 {
		conn.read.Add(uint64(n))
	}
	return n, err
}
