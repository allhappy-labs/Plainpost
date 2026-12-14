// Package nosigpipe keeps the core's sockets from raising SIGPIPE. Inside an
// app (the core is a c-archive), a write to a connection the peer reset raises
// SIGPIPE on the writing thread, and with the default disposition that kills
// the app or PlainpostService. Darwin has no MSG_NOSIGNAL, so each socket
// carries SO_NOSIGPIPE and the write fails with EPIPE instead, which the
// provider code already classifies. Elsewhere (the Node on Linux, where Go
// handles SIGPIPE itself) it does nothing.
package nosigpipe

import "net"

// Dialer is d with every socket it opens marked SO_NOSIGPIPE.
func Dialer(d net.Dialer) *net.Dialer {
	d.Control = control
	return &d
}
