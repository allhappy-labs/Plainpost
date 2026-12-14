// Package safego contains panics on the core's own goroutines (FFI-1, ENG-5).
//
// The core is a c-archive inside the iPhone app and the Mac service: an unrecovered panic on any goroutine ends the
// whole process, and the FFI exports recover only their own. Every goroutine the core starts below the exports, and
// every unit of work a long-lived loop runs (one sync pass, one journal row, one IDLE session, one CalDAV connection),
// recovers here instead: the panic becomes a *PanicError that fails just that unit, and a Fault reports it (the core's
// CoreFault event), so a poison message or event fails alone instead of crash-looping the app.
//
// A panic that leaves a lock held or shared state half-written is not made safe by recovering it; the boundaries are
// placed where the unit's state is its own. A fatal runtime error (a stack overflow, a concurrent map write) can't be
// recovered at all: bounds in the parsers keep those away (PRV-1).
package safego

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"time"
)

// PanicError is a recovered panic: where it was contained, its value, and the panicking goroutine's stack.
type PanicError struct {
	Site  string
	Value any
	Stack []byte
}

func (e *PanicError) Error() string { return fmt.Sprintf("%s: panic: %v", e.Site, e.Value) }

// Fault hears a contained panic. It must not block; a panic inside it is dropped.
type Fault func(*PanicError)

// Recovered is the PanicError of value, a panic recovered at site; called from the deferred function that recovered
// it, its stack is the panicking one.
func Recovered(site string, value any) *PanicError {
	return &PanicError{Site: site, Value: value, Stack: debug.Stack()}
}

// As reports whether err is (or wraps) a contained panic.
func As(err error) (*PanicError, bool) {
	var panicErr *PanicError
	ok := errors.As(err, &panicErr)
	return panicErr, ok
}

// Run calls fn; a panic in it comes back as a *PanicError instead of unwinding further. The caller decides what the
// failed unit means and reports it (Report, or its own Fault).
func Run(site string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = Recovered(site, r)
		}
	}()
	return fn()
}

// Guard is Run that also hands a panic to fault (nil: the default report) before returning it.
func Guard(site string, fault Fault, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			panicErr := Recovered(site, r)
			Deliver(fault, panicErr)
			err = panicErr
		}
	}()
	return fn()
}

// Go runs fn on a new goroutine; a panic in fn ends only that goroutine and is handed to fault (nil: the default
// report, a log line).
func Go(site string, fault Fault, fn func()) {
	go func() {
		defer Recover(site, fault)
		fn()
	}()
}

// Recover, deferred directly (defer safego.Recover(site, fault)), contains a panic in the deferring function and
// hands it to fault (nil: the default report).
func Recover(site string, fault Fault) {
	if r := recover(); r != nil {
		Deliver(fault, Recovered(site, r))
	}
}

type faultKey struct{}

// WithFault is ctx carrying fault, for work deep below the core's wiring (a provider's per-message parse, a CalDAV
// connection's refresh) that reports a panic it contained through Report. A nil fault leaves ctx as it is.
func WithFault(ctx context.Context, fault Fault) context.Context {
	if fault == nil {
		return ctx
	}
	return context.WithValue(ctx, faultKey{}, fault)
}

// FaultFrom is the Fault ctx carries, nil when none.
func FaultFrom(ctx context.Context) Fault {
	if ctx == nil {
		return nil
	}
	fault, _ := ctx.Value(faultKey{}).(Fault)
	return fault
}

// Report hands a contained panic to ctx's Fault (the default report when it carries none).
func Report(ctx context.Context, panicErr *PanicError) { Deliver(FaultFrom(ctx), panicErr) }

// Deliver hands panicErr to fault, or to the default report (a log line with the stack) when fault is nil. A panic
// in fault itself is dropped: reporting must never take the process down.
func Deliver(fault Fault, panicErr *PanicError) {
	if panicErr == nil {
		return
	}
	defer func() { _ = recover() }()
	if fault == nil {
		log.Printf("plainpost core: contained a panic: %v\n%s", panicErr, panicErr.Stack)
		return
	}
	fault(panicErr)
}

// Backoff is how long a loop waits before it runs again after its n-th panic in a row (n ≥ 1): one second, doubling
// to five minutes, so a unit that panics every time never spins.
func Backoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	wait := time.Second
	for range min(n-1, 16) {
		wait *= 2
	}
	return min(wait, 5*time.Minute)
}
