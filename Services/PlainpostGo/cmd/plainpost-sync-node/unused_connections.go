package main

import (
	"net"
	"net/http"
	"sync"
)

// closeUnusedConnectionsOnShutdown makes server's Shutdown close the
// connections that never sent a request. http.Server.Shutdown waits for every
// connection that is not idle, and it counts one still in StateNew (accepted,
// or mid TLS handshake, with no request read) as busy until it is 5 seconds
// old. A TCP health check, a port scanner or a client's speculative dial thus
// held every Node shutdown for up to 5 s, which also broke the start-up tests'
// 2 s bound under -race. Such a connection carries no request to finish, so
// closing it loses nothing; requests in flight and idle keep-alive connections
// are left to Shutdown, as before.
func closeUnusedConnectionsOnShutdown(server *http.Server) {
	connections := &unusedConnections{open: map[net.Conn]struct{}{}}
	previous := server.ConnState
	server.ConnState = func(conn net.Conn, state http.ConnState) {
		connections.track(conn, state)
		if previous != nil {
			previous(conn, state)
		}
	}
	// Shutdown closes the listeners before it starts the OnShutdown hooks.
	server.RegisterOnShutdown(connections.closeAll)
}

// unusedConnections are a server's connections in StateNew.
type unusedConnections struct {
	mu   sync.Mutex
	open map[net.Conn]struct{}
	// shut is set once Shutdown began: a connection the accept loop hands
	// over after that is closed at once.
	shut bool
}

func (connections *unusedConnections) track(conn net.Conn, state http.ConnState) {
	connections.mu.Lock()
	defer connections.mu.Unlock()
	if state != http.StateNew {
		delete(connections.open, conn)
		return
	}
	if connections.shut {
		_ = conn.Close()
		return
	}
	connections.open[conn] = struct{}{}
}

func (connections *unusedConnections) closeAll() {
	connections.mu.Lock()
	defer connections.mu.Unlock()
	connections.shut = true
	for conn := range connections.open {
		_ = conn.Close()
	}
	clear(connections.open)
}
