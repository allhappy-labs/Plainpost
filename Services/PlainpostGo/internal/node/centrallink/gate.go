package centrallink

import "sync"

// Gate fences the Central link of a Node that is being erased. Every
// manager of the process passes through it for each pass, route call and
// Central call; the erase closes it before it deletes the link at Central,
// which waits for the pass in flight, so nothing maps, resumes or relinks
// in the window before the purge. The durable side is Config.Erasing (the
// erase journal), which also holds across processes and restarts.
type Gate struct {
	mu     sync.RWMutex
	closed bool
}

// NewGate is an open gate.
func NewGate() *Gate { return &Gate{} }

// Enter reports whether the caller may go on; when it does, it calls Leave
// once done.
func (gate *Gate) Enter() bool {
	if gate == nil {
		return true
	}
	gate.mu.RLock()
	if gate.closed {
		gate.mu.RUnlock()
		return false
	}
	return true
}

// Leave ends an Enter that returned true.
func (gate *Gate) Leave() {
	if gate != nil {
		gate.mu.RUnlock()
	}
}

// Close shuts the gate for good, after the passes in flight are done.
func (gate *Gate) Close() {
	if gate == nil {
		return
	}
	gate.mu.Lock()
	gate.closed = true
	gate.mu.Unlock()
}

// Closed reports whether Close ran.
func (gate *Gate) Closed() bool {
	if gate == nil {
		return false
	}
	gate.mu.RLock()
	defer gate.mu.RUnlock()
	return gate.closed
}
