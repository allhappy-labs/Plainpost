package clientapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A signed mutation runs to its end on the Node, not inside the request that carried it.
// A large draft's save files 35 MiB in the provider's Drafts and a large send submits as
// much: minutes under the provider's size-scaled windows, while a device gives up on a
// request after 20 seconds. Bound to the request, the work would stop when the device hung
// up (a send cut that way is possibly sent) or keep the device waiting past its timeout.
//
// So POST /v1/mutations answers within mutationAnswerWait: the outcome when the run has
// one by then, else "pending" (the client replays the same bytes later, and the journal
// answers once the run is done). An exact replay that arrives while the run is still going
// waits on that run instead of starting another. The run itself holds the runtime's
// mutation admission until it ends, so a blocked-recovery retry still waits for it.
const mutationAnswerWait = 4 * time.Second

// mutationRunLimit bounds one detached run: a claim lease, a wait for the mailbox lane
// behind another large call, and its own largest provider call (a submission of the largest
// draft with its Sent copy), plus a minute for the journal. The wire windows, not this,
// bound an ordinary mutation.
var mutationRunLimit = mail.OperationClaimLease + 2*mail.MaxProviderCallLease + time.Minute

type mutationRunKey struct {
	account identity.AccountID
	digest  [sha256.Size]byte
}

// mutationRun is one detached run. outcome and err are set before done closes.
type mutationRun struct {
	principal sessionauth.Principal
	done      chan struct{}
	outcome   provider.OperationOutcome
	err       error
}

// mutationRuns are the runs in flight, by account and exact canonical bytes, and the
// recorded-mutation driver's state. The zero value is ready.
type mutationRuns struct {
	mu   sync.Mutex
	runs map[mutationRunKey]*mutationRun
	// active counts every detached run, so a shutdown or a generation replacement can
	// wait for them (DrainMutationRuns); closed refuses new ones.
	active sync.WaitGroup
	closed bool
	// count is active's value, and paused refuses new runs like closed until
	// ResumeMutationRuns: a hand-over that has to give up stops refusing, and
	// the runs it waited for go on undisturbed.
	count  int
	paused bool
	// kick is the running driver's nudge (a run ended, runs resumed): it
	// passes at once. stop ends the driver (nil before StartRecordedDriver and
	// after DrainMutationRuns).
	kick duework.Signal
	stop context.CancelFunc
	// panics are the runs that panicked in a row, by the same key: one that reached the limit is not started
	// again in this process, so a mutation that panics every time is not driven in a loop.
	panics safego.Strikes[mutationRunKey]
}

// recordedMutationRunner is the mutation service's half of recorded runs
// (mutation.Service; test doubles may lack it).
type recordedMutationRunner interface {
	Recorded(context.Context, sessionauth.Principal, []byte) (bool, error)
	RunRecorded(context.Context, sessionauth.Principal, []byte) (provider.OperationOutcome, error)
	UnfinishedRecorded(context.Context) ([]mutation.RecordedMutation, error)
}

// errMutationRecorded is an unfinished run whose first child receipt is durable: the
// request answers "recorded", and the Node finishes it itself (driveRecordedMutations).
var errMutationRecorded = errors.New("mutation is recorded and running on the Node")

// recordedDriverInterval is how often the driver looks for recorded mutations nobody is
// running (after a restart, or a run that ended before its mailbox reached it) without a
// wake signal (single mode), and with one the least time between two passes the
// dispatcher's wakes start while a mailbox's head stays due.
const recordedDriverInterval = 30 * time.Second

func (service *Service) answerWait() time.Duration {
	if service.mutationAnswerWait > 0 {
		return service.mutationAnswerWait
	}
	return mutationAnswerWait
}

// runMutation starts canonical's run, or joins the one already in flight for the same
// account and bytes, and waits for it up to answerWait (or until ctx ends). An unfinished
// run is errMutationRecorded once its receipt is durable (the Node finishes it), else
// mutation.ErrInProgress (nothing is promised: the device replays). A replay from another
// principal never joins; it reads the journal the same way.
func (service *Service) runMutation(ctx context.Context, principal sessionauth.Principal, canonical []byte) (provider.OperationOutcome, error) {
	run, err := service.startMutationRun(ctx, principal, canonical, false)
	if err != nil {
		return provider.OperationOutcome{}, err
	}
	if run != nil {
		timer := time.NewTimer(service.answerWait())
		defer timer.Stop()
		select {
		case <-run.done:
			// A run that ended before its receipt finished (another head came first) is
			// recorded like one still running: the driver takes it from here.
			if !errors.Is(run.err, mutation.ErrInProgress) {
				return run.outcome, run.err
			}
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	if runner, ok := service.mutations.(recordedMutationRunner); ok {
		if recorded, err := runner.Recorded(context.WithoutCancel(ctx), principal, canonical); err == nil && recorded {
			return provider.OperationOutcome{}, errMutationRecorded
		}
	}
	return provider.OperationOutcome{}, mutation.ErrInProgress
}

// startMutationRun starts (or joins) the detached run of canonical for principal; nil
// when another principal's run of the same bytes is in flight. recorded runs a recorded
// mutation without its signature (mutation.Service.RunRecorded).
func (service *Service) startMutationRun(ctx context.Context, principal sessionauth.Principal, canonical []byte, recorded bool) (*mutationRun, error) {
	key := mutationRunKey{account: principal.AccountID, digest: sha256.Sum256(canonical)}
	service.mutationRuns.mu.Lock()
	defer service.mutationRuns.mu.Unlock()
	if run, running := service.mutationRuns.runs[key]; running {
		if run.principal != principal {
			return nil, nil
		}
		return run, nil
	}
	if service.mutationRuns.closed || service.mutationRuns.paused || service.mutationRuns.panics.Out(key) {
		return nil, serviceProblem(ProblemUnavailable)
	}
	release := func() {}
	if service.beginMutation != nil {
		// The counted runtime admission: the mutation is in flight until its run
		// ends, so a blocked-recovery retry that closed admission meanwhile waits for
		// it instead of running beside it.
		admitted, err := service.beginMutation(ctx)
		if err != nil {
			return nil, serviceProblem(ProblemUnavailable)
		}
		release = admitted
	}
	run := &mutationRun{principal: principal, done: make(chan struct{})}
	if service.mutationRuns.runs == nil {
		service.mutationRuns.runs = make(map[mutationRunKey]*mutationRun)
	}
	service.mutationRuns.runs[key] = run
	service.mutationRuns.active.Add(1)
	service.mutationRuns.count++
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), mutationRunLimit)
	bytes := append([]byte(nil), canonical...)
	go func() {
		defer service.mutationRuns.active.Done()
		defer close(run.done)
		defer func() {
			service.mutationRuns.mu.Lock()
			delete(service.mutationRuns.runs, key)
			service.mutationRuns.count--
			service.mutationRuns.mu.Unlock()
			// A mailbox head just finished: a recorded mutation queued behind it can run.
			// A driven run that ended without an outcome ("not yet": its receipt waits out
			// a retry backoff or another head is first; or an error) changed nothing:
			// waking the driver for it would only start it again at once. The head's end,
			// or the interval, drives it.
			if !recorded || run.err == nil {
				service.kickRecordedDriver()
			}
		}()
		defer func() {
			if service.wakeRecovery != nil {
				service.wakeRecovery()
			}
		}()
		defer release()
		defer cancel()
		// This goroutine is not a request's: net/http recovers nothing here, and the run parses what the mail
		// server answers. A panic used to end the process, and with it every tenant on it; the receipt, still
		// pending, was then driven again right after the restart (NS-5). It is the run's failure now. Before the
		// provider call the receipt stays pending and is tried again, up to the strike limit; after it the
		// journal's reconciliation window settles it, as for any run that ended without an answer.
		run.err = safego.Call(safego.Mutations, func() error {
			var err error
			if recorded {
				runner, _ := service.mutations.(recordedMutationRunner)
				run.outcome, err = runner.RunRecorded(detached, principal, bytes)
				return err
			}
			run.outcome, err = service.mutations.Apply(detached, principal, bytes)
			return err
		})
		if service.mutationRuns.panics.Record(key, run.err) {
			slog.Error("node client mutation parked after repeated panics", "worker", safego.Mutations)
		}
		if safego.IsPanic(run.err) {
			run.outcome, run.err = provider.OperationOutcome{}, mutation.ErrProviderUnavailable
		}
	}()
	return run, nil
}

// StartRecordedDriver starts the loop that finishes recorded mutations nobody runs: at
// once (a restart's), whenever a run ends, and every recordedDriverInterval, or, with
// the service's recorded wake (multi mode), whenever the dispatcher finds a mailbox
// whose head the driver would start (a retry's backoff passed, a head ended outside
// this service) and at the safety interval. The Node starts it on the generation it
// publishes; DrainMutationRuns stops it. The loop runs on context.WithoutCancel(ctx):
// the driver outlives ctx but keeps its tenant.
func (service *Service) StartRecordedDriver(ctx context.Context) {
	if service == nil || ctx == nil {
		return
	}
	if _, ok := service.mutations.(recordedMutationRunner); !ok {
		return
	}
	service.mutationRuns.mu.Lock()
	if service.mutationRuns.stop != nil || service.mutationRuns.closed {
		service.mutationRuns.mu.Unlock()
		return
	}
	// Between passes the driver is a timer, not a goroutine (duework.Loop). A
	// pass drives on base, so stopping the driver never cancels one under way.
	base := context.WithoutCancel(ctx)
	running, stop := context.WithCancel(base)
	duework.Loop{Wake: service.recordedWake, Nudge: &service.mutationRuns.kick, Gap: recordedDriverInterval}.Start(running, func(context.Context) time.Duration {
		service.driveRecordedMutations(base)
		return 0
	})
	service.mutationRuns.stop = stop
	service.mutationRuns.mu.Unlock()
}

// kickRecordedDriver asks the running driver for a pass at once; none runs
// before StartRecordedDriver or after DrainMutationRuns.
func (service *Service) kickRecordedDriver() {
	service.mutationRuns.kick.Notify()
}

// driveRecordedMutations starts a run for every recorded, unfinished mutation not already
// running. Runs of one mailbox queue on its lane in journal order; a run reaching a
// receipt that isn't its mailbox's head yet ends, and the head's end drives it again.
func (service *Service) driveRecordedMutations(ctx context.Context) {
	runner, ok := service.mutations.(recordedMutationRunner)
	if !ok {
		return
	}
	recorded, err := runner.UnfinishedRecorded(ctx)
	if err != nil {
		return
	}
	for _, entry := range recorded {
		operation, err := DecodeOperationV2(entry.Canonical)
		if err != nil {
			continue
		}
		principal, ok := recordedPrincipal(operation, entry)
		if !ok {
			continue
		}
		if _, err := service.startMutationRun(ctx, principal, entry.Canonical, true); err != nil {
			return
		}
	}
}

// recordedPrincipal is the signer's principal for a recorded mutation, from its signed
// fields and its receipt.
func recordedPrincipal(operation Operation, entry mutation.RecordedMutation) (sessionauth.Principal, bool) {
	accountID, err := identity.ParseAccountID(operation.Unsigned.AccountID)
	if err != nil {
		return sessionauth.Principal{}, false
	}
	clientID, err := identity.ParseDeviceID(operation.Unsigned.ClientID)
	if err != nil || clientID != entry.SignerDeviceID {
		return sessionauth.Principal{}, false
	}
	nodeID, err := identity.ParseDeviceID(operation.Unsigned.NodeID)
	if err != nil {
		return sessionauth.Principal{}, false
	}
	principal := sessionauth.Principal{AccountID: accountID, ClientID: clientID, NodeID: nodeID, TrustEpoch: entry.SignerTrustEpoch}
	if !validMutationPrincipal(principal) {
		return sessionauth.Principal{}, false
	}
	return principal, true
}

// PauseMutationRuns refuses new detached runs, the driver's included, and leaves
// the ones in flight alone. Unlike DrainMutationRuns it can be undone
// (ResumeMutationRuns).
func (service *Service) PauseMutationRuns() {
	if service == nil {
		return
	}
	service.mutationRuns.mu.Lock()
	service.mutationRuns.paused = true
	service.mutationRuns.mu.Unlock()
}

// ResumeMutationRuns ends PauseMutationRuns and wakes the driver for whatever it
// refused meanwhile.
func (service *Service) ResumeMutationRuns() {
	if service == nil {
		return
	}
	service.mutationRuns.mu.Lock()
	service.mutationRuns.paused = false
	service.mutationRuns.mu.Unlock()
	service.kickRecordedDriver()
}

// ActiveMutationRuns counts the detached runs in flight.
func (service *Service) ActiveMutationRuns() int {
	if service == nil {
		return 0
	}
	service.mutationRuns.mu.Lock()
	defer service.mutationRuns.mu.Unlock()
	return service.mutationRuns.count
}

// DrainMutationRuns stops admitting detached runs and the driver, then waits for the runs
// in flight until ctx ends: a shutdown or generation replacement must not tear provider
// sessions down under a send. Recorded mutations left unfinished are driven again by the
// next generation or process.
func (service *Service) DrainMutationRuns(ctx context.Context) error {
	if service == nil {
		return nil
	}
	service.mutationRuns.mu.Lock()
	service.mutationRuns.closed = true
	if service.mutationRuns.stop != nil {
		service.mutationRuns.stop()
		service.mutationRuns.stop = nil
	}
	service.mutationRuns.mu.Unlock()
	drained := make(chan struct{})
	go func() {
		service.mutationRuns.active.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
