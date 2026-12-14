package device

import (
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Action sessions (DS-P1). Every action and journal job opened its own IMAP session: a connection, a TLS
// handshake and a sign-in, about five commands before its own one or two. Marking twenty messages read was twenty
// sign-ins and a hundred commands, and a provider that counts sign-ins (Gmail) throttled the account for it.
//
// A session that finished its work cleanly is parked for its account instead of closed, and the next action or
// job of that account within ActionSessionIdle takes it. One session is parked per account; a second one
// finishing meanwhile replaces it. A session whose work failed in any way that may be the connection's is closed,
// never parked. A parked session that went stale (the network changed, the app slept) fails its next command
// before it is written, which the provider runtime answers by opening its connection again, and a job whose
// command may have been written is retried by the journal as it always was.
//
// Parked sessions are closed when their time is up, at a Checkpoint (the host is suspending the core) and at
// Close.

// DefaultActionSessionIdle is how long a session stays parked after its last use.
const DefaultActionSessionIdle = 20 * time.Second

type parkedSession struct {
	session provider.ProviderSession
	timer   *time.Timer
}

func (e *Engine) actionSessionIdle() time.Duration {
	if e.cfg.ActionSessionIdle != 0 {
		return e.cfg.ActionSessionIdle
	}
	return DefaultActionSessionIdle
}

// takeParked is the account's parked session, now the caller's (nil: none).
func (e *Engine) takeParked(accountID string) provider.ProviderSession {
	e.sessionMu.Lock()
	defer e.sessionMu.Unlock()
	parked := e.parked[accountID]
	if parked == nil {
		return nil
	}
	delete(e.parked, accountID)
	parked.timer.Stop()
	return parked.session
}

// park keeps session for the account's next action, or closes it when sessions are not kept (the engine is
// closing, or reuse is off).
func (e *Engine) park(accountID string, session provider.ProviderSession) {
	idle := e.actionSessionIdle()
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if idle < 0 || closed {
		_ = session.Close()
		return
	}
	e.sessionMu.Lock()
	previous := e.parked[accountID]
	if e.parked == nil {
		e.parked = map[string]*parkedSession{}
	}
	entry := &parkedSession{session: session}
	entry.timer = time.AfterFunc(idle, func() {
		e.sessionMu.Lock()
		current := e.parked[accountID] == entry
		if current {
			delete(e.parked, accountID)
		}
		e.sessionMu.Unlock()
		if current {
			_ = session.Close()
		}
	})
	e.parked[accountID] = entry
	e.sessionMu.Unlock()
	if previous != nil {
		previous.timer.Stop()
		_ = previous.session.Close()
	}
}

// closeParkedSessions closes every parked session (a Checkpoint, Close).
func (e *Engine) closeParkedSessions() {
	e.sessionMu.Lock()
	parked := e.parked
	e.parked = nil
	e.sessionMu.Unlock()
	for _, entry := range parked {
		entry.timer.Stop()
		_ = entry.session.Close()
	}
}

// reusable reports whether a session whose work ended with err may serve again: it finished, or the server
// answered and refused (a message that is gone, an action the store refuses). Anything else may be the
// connection's failure, and the session is closed.
func reusable(err error) bool {
	if err == nil {
		return true
	}
	var refusal *sqlite.ActionRefusal
	if errors.As(err, &refusal) {
		return true
	}
	var providerErr *provider.ProviderError
	return errors.As(err, &providerErr) && providerErr.Tag == provider.TagNotFound
}
