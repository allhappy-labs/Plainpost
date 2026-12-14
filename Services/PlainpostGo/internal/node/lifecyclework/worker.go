// Package lifecyclework runs the work a tenant's lifecycle change owes, in the
// tenant's own runtime, beside the action and folder workers (which are not
// gated by the lifecycle). Its passes are idempotent, so a repeated pause or a
// lease takeover continues the work.
package lifecyclework

import (
	"context"
	"log/slog"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
)

const defaultEvery = 30 * time.Second

type Worker struct {
	// Active says the tenant is not paused or suspended. Nil is single mode:
	// no lifecycle ever changes, and Run returns at once.
	Active func(context.Context) (bool, error)
	// Return runs on each pass while the tenant is not active.
	Return func(context.Context) (returned int, err error)
	// Settle runs on every pass: what a resume left owing, after it.
	Settle func(context.Context) error
	// Every is the pause between passes; zero is 30 s. With Wake it is the
	// least time between two passes a wake starts.
	Every time.Duration
	// Wake, when set (multi mode), is the dispatcher's signal for a failure
	// notice owed or a held-back tenant's live snoozes (duework.Lifecycle):
	// the worker passes on it, and at the safety interval, instead of every
	// Every.
	Wake *duework.Signal
}

// Run passes once at start and then on its tick (or wake), until ctx ends.
func (w *Worker) Run(ctx context.Context) error {
	if w == nil || w.Active == nil {
		return nil
	}
	<-w.Start(ctx)
	return ctx.Err()
}

// Start is Run on a duework.Loop: between passes no goroutine waits. The
// channel is closed once ctx ended and no pass runs (at once in single mode).
func (w *Worker) Start(ctx context.Context) <-chan struct{} {
	if w == nil || w.Active == nil {
		done := make(chan struct{})
		close(done)
		return done
	}
	every := w.Every
	if every <= 0 {
		every = defaultEvery
	}
	return duework.Loop{Wake: w.Wake, Gap: every}.Start(ctx, safego.Pass(safego.Lifecycle, func(ctx context.Context) time.Duration {
		w.pass(ctx)
		return 0
	}))
}

// pass logs its failures by class and leaves them to the next pass. Each step recovers
// its own panic, so a panicking settle never holds back the snoozes' return (OPS-2).
func (w *Worker) pass(ctx context.Context) {
	if w.Settle != nil {
		if err := safego.Call(safego.Lifecycle, func() error { return w.Settle(ctx) }); err != nil && ctx.Err() == nil {
			slog.Warn("node lifecycle work", "error_class", "settle_failed")
		}
	}
	var active bool
	err := safego.Call(safego.Lifecycle, func() error {
		var err error
		active, err = w.Active(ctx)
		return err
	})
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("node lifecycle work", "error_class", "lifecycle_read_failed")
		}
		return
	}
	if active || w.Return == nil {
		return
	}
	if err := safego.Call(safego.Lifecycle, func() error { _, err := w.Return(ctx); return err }); err != nil && ctx.Err() == nil {
		slog.Warn("node lifecycle work", "error_class", "return_failed")
	}
}
