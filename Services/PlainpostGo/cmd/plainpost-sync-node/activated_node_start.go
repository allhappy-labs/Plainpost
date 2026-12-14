package main

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
)

type activatedNodeStart struct {
	readinessToClose restoreReadiness
	runtimeStopped   <-chan struct{}
}

type activatedNodeDependencies struct {
	Resources         nodeResources
	Config            config.Config
	RestoreGate       restoreReadinessFactory
	ConfigureAuth     bool
	ClientAuth        *deferredClientAuth
	DeferredAPI       *deferredNodeClientAPI
	BaseAdmission     *startupReadiness
	Startup           *startupReadiness
	RuntimeCtx        context.Context
	PrepareClientAuth func(context.Context, nodeResources, config.Config) (preparedClientAuth, error)
	// RestartRequired receives a Runtime stop that only a new process can
	// repair, such as a lost process lock.
	RestartRequired processRestartSignal
	// RuntimeStopped, when set, is told once runtimeStopped closed, on the
	// goroutine that ran the runtime (a tenant node's watch of its runtime).
	RuntimeStopped func()
}

func initializeActivatedNode(ctx context.Context, dependencies activatedNodeDependencies) (start activatedNodeStart, err error) {
	if ctx == nil || dependencies.Startup == nil || dependencies.RestoreGate == nil {
		return activatedNodeStart{}, errors.New("node activation dependencies are unavailable")
	}
	if err := ctx.Err(); err != nil {
		return activatedNodeStart{}, err
	}
	gate := dependencies.RestoreGate(ctx, dependencies.Resources)
	if gate == nil {
		return activatedNodeStart{}, errors.New("restore gate is unavailable")
	}
	published := false
	defer func() {
		if published {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if closeErr := closeRestoreReadiness(cleanupCtx, gate); closeErr != nil {
			start.readinessToClose = gate
			err = errors.Join(err, closeErr)
		}
	}()
	if err := ctx.Err(); err != nil {
		return activatedNodeStart{}, err
	}
	if err := gate.Ready(ctx); err != nil {
		logStartupDiagnostic("restore-gate-ready", err)
		return activatedNodeStart{}, activationStageError{stage: "restore-gate-ready", err: err}
	}
	if err := ctx.Err(); err != nil {
		return activatedNodeStart{}, err
	}
	if dependencies.Resources.runtime == nil || dependencies.RuntimeCtx == nil {
		return activatedNodeStart{}, errors.New("sync runtime is unavailable")
	}

	var prepared preparedClientAuth
	if dependencies.ConfigureAuth {
		prepare := dependencies.PrepareClientAuth
		if prepare == nil {
			prepare = prepareClientAuth
		}
		prepared, err = prepare(ctx, dependencies.Resources, dependencies.Config)
		if err != nil {
			logStartupDiagnostic("client-auth-prepare", err)
			return activatedNodeStart{}, activationStageError{stage: "client-auth-prepare", err: err}
		}
		if err := ctx.Err(); err != nil {
			return activatedNodeStart{}, err
		}
		if dependencies.ClientAuth == nil || dependencies.DeferredAPI == nil || dependencies.BaseAdmission == nil || dependencies.Resources.clientAPI == nil || dependencies.Resources.repository == nil || dependencies.Resources.secretStore == nil || !prepared.valid() {
			return activatedNodeStart{}, errors.New("node client API assembly is unavailable")
		}
	}
	if err := ctx.Err(); err != nil {
		return activatedNodeStart{}, err
	}

	if dependencies.ConfigureAuth {
		prepared.Publish(dependencies.ClientAuth, dependencies.Resources.clientAPI)
		dependencies.Resources.clientAPI.SetMutationAuthority(prepared.mutationAuthority)
		dependencies.DeferredAPI.Configure(dependencies.Resources.clientAPI)
		dependencies.BaseAdmission.Set(newNodeClientBaseAdmission(dependencies.Resources.repository, dependencies.Resources.secretStore))
		dependencies.ClientAuth.runFollow(dependencies.RuntimeCtx, prepared.follow)
	}
	// Single mode's content backfill runs beside the runtime, on its context
	// (multi mode starts one per tenant node, P0-4 Task 10), and so does the
	// conversation key backfill.
	backfillDone := allDone(dependencies.Resources.contentBackfill.start(dependencies.RuntimeCtx),
		startConversationKeyBackfill(dependencies.RuntimeCtx, dependencies.Resources.repository))
	stopped := make(chan struct{})
	dependencies.Startup.Set(readinessFunc(aggregateReadiness(
		labeledReadiness{name: "repository", check: dependencies.Resources.repository},
		labeledReadiness{name: "secret-store", check: dependencies.Resources.secretStore},
		// The Node is ready while its runtime runs and serves clients. A
		// blocked, retrying or still-baselining mailbox degrades only its own
		// account and shows in the admin readiness detail; /readyz stays 200.
		labeledReadiness{name: "runtime", check: readinessFunc(dependencies.Resources.runtime.ServingReady)},
		labeledReadiness{name: "attachments", check: dependencies.Resources.attachments},
	)))
	// The runtime runs on this goroutine, which then reports its stop: no
	// other goroutine waits for it.
	runtime, runtimeCtx, onStopped := dependencies.Resources.runtime, dependencies.RuntimeCtx, dependencies.RuntimeStopped
	go func() {
		// Run recovers its own panic into its error (OPS-2): it then fails like
		// any runtime failure, and the restart below is controlled.
		if runtimeErr := runtime.Run(runtimeCtx); runtimeErr != nil && !errors.Is(runtimeErr, context.Canceled) {
			logStartupDiagnostic("runtime-run", runtimeErr)
			dependencies.Startup.Set(startupFailure{err: runtimeErr})
			dependencies.RestartRequired.report(runtimeErr)
		}
		// Stopped means nothing of this activation still runs.
		<-backfillDone
		close(stopped)
		if onStopped != nil {
			onStopped()
		}
	}()
	published = true
	return activatedNodeStart{readinessToClose: gate, runtimeStopped: stopped}, nil
}

// contentBackfillJob is single mode's one content backfill (P0-4 Task 8).
// initializeNode builds it, the backup quiescer group holds its Backfill,
// and the first successful activation starts it on the runtime context.
type contentBackfillJob struct {
	backfill *contentseal.Backfill
	once     sync.Once
	done     chan struct{}
}

func newContentBackfillJob(store contentseal.BackfillStore, sealer *contentseal.Sealer) *contentBackfillJob {
	return &contentBackfillJob{backfill: &contentseal.Backfill{Store: store, Sealer: sealer}}
}

var finishedContentBackfill = func() chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}()

// start runs the backfill once, until it completes, reports skipped rows or
// ctx ends. Every call returns the one run's done channel; a nil job's is
// already closed.
func (job *contentBackfillJob) start(ctx context.Context) <-chan struct{} {
	if job == nil || job.backfill == nil {
		return finishedContentBackfill
	}
	job.once.Do(func() {
		job.done = make(chan struct{})
		go func() {
			defer close(job.done)
			runContentBackfillLoop(ctx, job.backfill.Run, sleepContentBackfill, job.backfill.Skipped)
		}()
	})
	return job.done
}

// contentBackfillRetryDelay is the wait after a backfill run failed for a
// reason other than the key (which Backfill waits out itself).
const contentBackfillRetryDelay = time.Minute

// maxContentBackfillPanics is how many runs in a row may panic before the
// backfill stops, as it does for rows it could not seal: operations status
// keeps counting what it left as pending, and the next start tries again.
const maxContentBackfillPanics = 3

// runContentBackfillLoop runs the backfill until it completes. A failure
// (the database unreachable) is retried after contentBackfillRetryDelay.
// Rows it could not seal stop it: they are logged by family and count only,
// and operations status keeps counting them as pending. A run that panicked
// is a failure; after maxContentBackfillPanics in a row the backfill stops,
// so a poison row never loops (OPS-2).
func runContentBackfillLoop(ctx context.Context, run func(context.Context) error, sleep func(context.Context, time.Duration) error, skipped func() []contentseal.SkippedRow) {
	panics := 0
	for {
		err := safego.Call(safego.ContentBackfill, func() error { return run(ctx) })
		if safego.IsPanic(err) {
			panics++
		} else {
			panics = 0
		}
		switch {
		case panics >= maxContentBackfillPanics && ctx.Err() == nil:
			slog.Warn("content sealing stopped after its runs kept panicking; operations status counts what it left as pending", "panics", panics)
			return
		case err == nil:
			slog.Info("content sealing complete")
			return
		case ctx.Err() != nil:
			return
		case errors.Is(err, contentseal.ErrRowsSkipped):
			var rows []contentseal.SkippedRow
			if skipped != nil {
				rows = skipped()
			}
			byFamily := map[contentseal.Family]int{}
			for _, row := range rows {
				byFamily[row.Family]++
			}
			families := make([]string, 0, len(byFamily))
			for family := range byFamily {
				families = append(families, string(family))
			}
			sort.Strings(families)
			slog.Warn("content sealing left rows it could not open or update; operations status counts them as pending", "rows", len(rows), "families", families)
			return
		default:
			slog.Warn("content sealing paused; it retries in a minute", "error_class", classifyStartupError(err))
			if sleep(ctx, contentBackfillRetryDelay) != nil {
				return
			}
		}
	}
}

func sleepContentBackfill(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// activationStageError names the activation step that failed, for the retry
// log. It keeps the underlying message and identity (errors.Is/As).
type activationStageError struct {
	stage string
	err   error
}

func (failure activationStageError) Error() string { return failure.err.Error() }
func (failure activationStageError) Unwrap() error { return failure.err }

func activationFailureStage(err error) string {
	var failure activationStageError
	if errors.As(err, &failure) {
		return failure.stage
	}
	return "activation"
}
