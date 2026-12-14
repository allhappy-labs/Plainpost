package sync

import (
	"context"
	"sync"
)

// maintenanceGate is a cancellation-aware admission gate around provider and
// writer work. It never holds its mutex while a provider command, backup, or
// drain wait is running.
type maintenanceGate struct {
	mu       sync.Mutex
	quiesced bool
	active   map[uint64]context.CancelFunc
	next     uint64
	drained  chan struct{}
	resumed  chan struct{}
}

func newMaintenanceGate() *maintenanceGate {
	return &maintenanceGate{active: make(map[uint64]context.CancelFunc), drained: closedMaintenanceChannel(), resumed: closedMaintenanceChannel()}
}

// Quiesce is the Runtime's narrow backup maintenance interface. It refuses
// new provider work before cancelling and draining work that already holds an
// admission lease; callers must invoke the returned release exactly once.
func (runtime *Runtime) Quiesce(ctx context.Context) (func(), error) {
	if runtime == nil || runtime.maintenance == nil {
		return nil, ErrRuntimeQuiesced
	}
	runtime.mu.Lock()
	ready := runtime.running && !runtime.stopping && runtime.recovered && runtime.runCtx != nil && runtime.runCtx.Err() == nil
	runtime.mu.Unlock()
	if !ready {
		return nil, ErrRuntimeQuiesced
	}
	return runtime.maintenance.Quiesce(ctx)
}

func (gate *maintenanceGate) admit(parent context.Context) (context.Context, func(), error) {
	if gate == nil || parent == nil {
		return nil, nil, ErrRuntimeQuiesced
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.quiesced {
		return nil, nil, ErrRuntimeQuiesced
	}
	ctx, cancel := context.WithCancel(parent)
	gate.next++
	id := gate.next
	if len(gate.active) == 0 {
		gate.drained = make(chan struct{})
	}
	gate.active[id] = cancel
	var once sync.Once
	return ctx, func() { once.Do(func() { gate.leave(id) }) }, nil
}

func (gate *maintenanceGate) leave(id uint64) {
	gate.mu.Lock()
	cancel, found := gate.active[id]
	if found {
		delete(gate.active, id)
		cancel()
		if len(gate.active) == 0 {
			close(gate.drained)
		}
	}
	gate.mu.Unlock()
}

// Quiesce refuses new work before canceling and draining every active command.
// The returned release is exactly-once and restores admission on all callers'
// error and cancellation paths.
func (gate *maintenanceGate) Quiesce(ctx context.Context) (func(), error) {
	if gate == nil || ctx == nil {
		return nil, ErrRuntimeQuiesced
	}
	gate.mu.Lock()
	if gate.quiesced {
		gate.mu.Unlock()
		return nil, ErrRuntimeQuiesced
	}
	gate.quiesced = true
	gate.resumed = make(chan struct{})
	cancels := make([]context.CancelFunc, 0, len(gate.active))
	for _, cancel := range gate.active {
		cancels = append(cancels, cancel)
	}
	drained := gate.drained
	gate.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	select {
	case <-ctx.Done():
		gate.resume()
		return nil, ctx.Err()
	case <-drained:
	}
	var once sync.Once
	return func() { once.Do(gate.resume) }, nil
}

func (gate *maintenanceGate) resume() {
	gate.mu.Lock()
	if gate.quiesced {
		gate.quiesced = false
		close(gate.resumed)
	}
	gate.mu.Unlock()
}

func (gate *maintenanceGate) wait(ctx context.Context) error {
	gate.mu.Lock()
	resumed := gate.resumed
	quiesced := gate.quiesced
	gate.mu.Unlock()
	if !quiesced {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-resumed:
		return nil
	}
}

func (gate *maintenanceGate) quiescing() bool {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.quiesced
}
func closedMaintenanceChannel() chan struct{} {
	channel := make(chan struct{})
	close(channel)
	return channel
}
