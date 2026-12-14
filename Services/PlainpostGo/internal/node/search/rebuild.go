package search

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	// rebuildInterval is the pause between batches while a rebuild remains.
	rebuildInterval = 2 * time.Second
	// rebuildIdleInterval is the pause while nothing is queued without a
	// wake signal (single mode), and after a database fault; a settings
	// change wakes the worker sooner. With a wake signal it is the least time
	// between a pass and the next one a dispatcher wake starts.
	rebuildIdleInterval = 30 * time.Second
	rebuildBatch        = 500
)

var errRebuilderUnavailable = errors.New("search rebuilder is unavailable")

// Rebuilder rewrites an account's search documents after its body index
// setting changed (postgres.RebuildSearchBatch), one batch at a time. It runs
// in the tenant runtime, on the runtime's context, so it stops with it.
type Rebuilder struct {
	Repository *postgres.Repository
	Account    identity.AccountID
	// Interval is the pause between batches while work remains (0: 2 s).
	Interval time.Duration
	// Batch is the rows a batch rewrites at most (0: 500).
	Batch int
	// Wait, when set, sees each pause the Rebuilder chose and returns the one
	// it takes (tests fast-forward); a settings change ends a pause early.
	Wait func(time.Duration) time.Duration
	// Log records a fixed failure code; nil logs it at Warn. It never
	// carries a tenant, account, message or query.
	Log func(code string)
	// Wake, when set (multi mode), is the dispatcher's signal for a queued
	// rebuild (duework.SearchRebuild): a rebuild a sync write queued
	// (noteSearchScopeMismatch) is found that way, so an idle Rebuilder waits
	// for it, and for duework.DefaultSafety (jittered), instead of looking
	// every rebuildIdleInterval.
	Wake *duework.Signal
}

// Run reconciles the account's mailboxes with their effective settings
// (postgres.ReconcileSearchScopes), then runs rebuild batches until ctx ends.
// It reconciles again whenever PutSearchSettings wakes it. A key outage
// (tenantkeys.ErrUnavailable) waits scheduler.KeyRetryDelay and keeps the
// queued rebuild; it is never a failure. Run returns ctx's error.
func (b *Rebuilder) Run(ctx context.Context) error {
	done, err := b.Start(ctx)
	if err != nil {
		return err
	}
	<-done
	return ctx.Err()
}

// Start is Run on a duework.Task: between batches, and while idle, no
// goroutine waits (a pause is a timer, a settings change a callback). The
// channel is closed once ctx ended and no batch runs.
func (b *Rebuilder) Start(ctx context.Context) (<-chan struct{}, error) {
	if b == nil || b.Repository == nil || b.Account.IsZero() || ctx == nil {
		return nil, errRebuilderUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// reconcile is owed at start and after every settings change.
	var reconcile atomic.Bool
	reconcile.Store(true)
	// notBefore is the earliest a dispatcher wake may start the next pass
	// (Unix ns): the idle gap after the last pass started, or the end of the
	// pause a fault or a key outage chose.
	var notBefore atomic.Int64
	task := duework.NewTask(ctx, func(ctx context.Context) time.Time {
		started := time.Now()
		delay, idle := b.pass(ctx, &reconcile)
		if idle && b.Wake != nil {
			delay = duework.Jitter(duework.DefaultSafety)
		}
		if b.Wait != nil {
			delay = b.Wait(delay)
		}
		now := time.Now()
		if idle {
			notBefore.Store(started.Add(rebuildIdleInterval).UnixNano())
		} else {
			notBefore.Store(now.Add(delay).UnixNano())
		}
		return now.Add(delay)
	})
	release := b.Repository.SearchRebuildWake(ctx, b.Account, func() {
		reconcile.Store(true)
		task.Wake()
	})
	context.AfterFunc(ctx, release)
	if b.Wake != nil {
		context.AfterFunc(ctx, b.Wake.Listen(func() {
			task.DueBy(time.Unix(0, notBefore.Load()))
		}))
	}
	task.Start()
	return task.Done(), nil
}

// pass reconciles if owed, rewrites one batch, and returns the pause before
// the next, and whether nothing is queued.
func (b *Rebuilder) pass(ctx context.Context, reconcile *atomic.Bool) (time.Duration, bool) {
	delay := b.interval()
	if reconcile.Swap(false) {
		if _, err := b.Repository.ReconcileSearchScopes(ctx, b.Account); err != nil {
			reconcile.Store(true)
			if ctx.Err() != nil {
				return 0, false
			}
			b.log("reconcile_failed")
		}
	}
	_, remaining, err := b.Repository.RebuildSearchBatch(ctx, b.Account, b.batch())
	switch {
	case ctx.Err() != nil:
	case errors.Is(err, tenantkeys.ErrUnavailable):
		b.log("key_unavailable")
		delay = scheduler.KeyRetryDelay
	case err != nil:
		// A database fault: back off as when idle, so an outage logs
		// once every 30 s rather than every batch interval.
		b.log("rebuild_failed")
		delay = rebuildIdleInterval
	case !remaining && !reconcile.Load():
		return rebuildIdleInterval, true
	case !remaining:
		// The reconcile failed: it is owed, and retried after the idle
		// interval, not at the next wake.
		delay = rebuildIdleInterval
	}
	return delay, false
}

func (b *Rebuilder) interval() time.Duration {
	if b.Interval > 0 {
		return b.Interval
	}
	return rebuildInterval
}

func (b *Rebuilder) batch() int {
	if b.Batch > 0 {
		return b.Batch
	}
	return rebuildBatch
}

func (b *Rebuilder) log(code string) {
	if b.Log != nil {
		b.Log(code)
		return
	}
	slog.Warn("node search rebuild", "code", code)
}
