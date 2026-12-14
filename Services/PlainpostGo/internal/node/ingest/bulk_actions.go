package ingest

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	// bulkClaimLimit is how many bulk mail moves one pass claims; they go to the provider in
	// batches of provider.MaxMoveManyRefs.
	bulkClaimLimit = 200
	// bulkActionLease outlasts a pass: its batches wait on the lane's background class, behind
	// every other command, and a failed batch falls back to one move per message.
	bulkActionLease = 15 * time.Minute
)

// BulkActionWorker runs the bulk mail jobs' moves (BulkMailActions), apart from the
// ActionWorker, so a sweep of thousands never delays a rule's or a snooze's move. Lane is the
// mailbox lane's background class. Each pass groups its claims by (logical mailbox, source
// mailbox, destination) and moves each group, a hundred at a time, with one provider
// MoveMany. Resolution and outcomes are the ActionWorker's: a batch that fails, or a session
// without provider.BatchMover, moves each message alone, so failures stay per message.
type BulkActionWorker struct {
	Store    ActionStore
	Resolver ActionResolver
	Lane     MailboxLane
	Owner    string
	Now      func() time.Time
	Log      func(source, code string)
	// Wake, in multi mode, is the tenant's bulk action wake from the due-work
	// dispatcher (see ActionWorker.Wake). Nil: a pass every actionTick.
	Wake *duework.Signal
}

// Run is Start that returns once the worker stopped.
func (w *BulkActionWorker) Run(ctx context.Context) error {
	<-w.Start(ctx)
	return nil
}

// Start runs the worker's passes (duework.Loop) until ctx ends; the channel is
// closed once it stopped. No goroutine waits between passes.
func (w *BulkActionWorker) Start(ctx context.Context) <-chan struct{} {
	return duework.Loop{Wake: w.Wake, Gap: actionTick}.Start(ctx, safego.Pass(safego.BulkActions, func(ctx context.Context) time.Duration {
		claimed, err := w.runOnce(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("node bulk action worker", "error_class", "run_failed")
		}
		if claimed == bulkClaimLimit && err == nil {
			return time.Nanosecond // more are due: a sweep drains without waiting a tick per pass
		}
		return 0
	}))
}

func (w *BulkActionWorker) RunOnce(ctx context.Context) error {
	_, err := w.runOnce(ctx)
	return err
}

// single is the per-message path, with the same store, resolver and lane.
func (w *BulkActionWorker) single() *ActionWorker {
	return &ActionWorker{Store: w.Store, Resolver: w.Resolver, Lane: w.Lane, Owner: w.Owner, Class: BulkMailActions, Now: w.Now, Log: w.Log}
}

type bulkMoveKey struct {
	account     identity.AccountID
	mailbox     identity.LogicalMailboxID
	source      provider.MailboxRef
	destination provider.MailboxRef
	archive     bool
}

type bulkMoveGroup struct {
	key    bulkMoveKey
	claims []ClaimedAction
	moves  []provider.Operation
}

func (w *BulkActionWorker) runOnce(ctx context.Context) (int, error) {
	if w == nil || w.Store == nil || w.Resolver == nil || w.Lane == nil || w.Owner == "" {
		return 0, errors.New("node bulk action worker is not configured")
	}
	single := w.single()
	claims, err := w.Store.ClaimIngestActions(ctx, w.Owner, single.now(), bulkActionLease, bulkClaimLimit, BulkMailActions)
	if err != nil {
		return 0, err
	}
	var joined error
	var groups []*bulkMoveGroup
	byKey := map[bulkMoveKey]*bulkMoveGroup{}
	for _, claim := range claims {
		op, err := single.resolve(ctx, claim)
		if err != nil {
			joined = errors.Join(joined, single.finish(ctx, claim, performResult{err: err}))
			continue
		}
		if op.Kind != provider.OperationMove || len(op.Move.Duplicates) > 0 {
			// A move with duplicate copies keeps them in its own command.
			joined = errors.Join(joined, single.finish(ctx, claim, single.run(ctx, claim, op)))
			continue
		}
		key := bulkMoveKey{account: claim.Account, mailbox: claim.Mailbox, source: op.Move.Ref.Mailbox, destination: op.Move.Destination, archive: op.Move.Archive}
		group := byKey[key]
		if group == nil {
			group = &bulkMoveGroup{key: key}
			byKey[key] = group
			groups = append(groups, group)
		}
		group.claims, group.moves = append(group.claims, claim), append(group.moves, op)
	}
	for _, group := range groups {
		for start := 0; start < len(group.claims); start += provider.MaxMoveManyRefs {
			end := min(start+provider.MaxMoveManyRefs, len(group.claims))
			joined = errors.Join(joined, w.moveBatch(ctx, single, group.key, group.claims[start:end], group.moves[start:end]))
		}
	}
	return len(claims), joined
}

// moveBatch moves claims (resolved to moves) with one MoveMany on the lane. Applied: all are
// done. A lane that never ran defers each; an error retries each after its backoff. A refusal
// (or a session without MoveMany) moves each one alone.
func (w *BulkActionWorker) moveBatch(ctx context.Context, single *ActionWorker, key bulkMoveKey, claims []ClaimedAction, moves []provider.Operation) error {
	var joined error
	alone := func() {
		for index, claim := range claims {
			joined = errors.Join(joined, single.finish(ctx, claim, single.run(ctx, claim, moves[index])))
		}
	}
	if len(claims) == 1 {
		alone()
		return joined
	}
	move := provider.MoveManyOperation{ID: "node-bulk-" + claims[0].ID, Destination: key.destination, Archive: key.archive}
	for _, op := range moves {
		move.Refs = append(move.Refs, op.Move.Ref)
	}
	batched := false
	var outcome provider.OperationOutcome
	// A panic (the provider's reply) fails the batch like an error after it began: each
	// claim waits its backoff, on the attempt its claim took (OPS-2).
	err := safego.Call(safego.BulkActions, func() error {
		return w.Lane(ctx, key.account, key.mailbox, func(session provider.ProviderSession) error {
			mover, ok := session.(provider.BatchMover)
			if !ok {
				return nil
			}
			batched = true
			var err error
			outcome, err = mover.MoveMany(ctx, move)
			return err
		})
	})
	switch {
	case err == nil && batched && outcome.State == provider.OutcomeApplied:
		for _, claim := range claims {
			joined = errors.Join(joined, single.finish(ctx, claim, performResult{outcome: outcome}))
		}
	case errors.Is(err, ErrMailboxUnavailable):
		// The lane never ran the batch (MailboxLane's contract): each waits, no attempt used.
		for _, claim := range claims {
			joined = errors.Join(joined, single.finish(ctx, claim, performResult{err: err}))
		}
	case err != nil && batched && !errors.Is(err, mail.ErrNotFound):
		// The batch ended in an error, a lost reply among them, so part of the set may have
		// moved (RetryReconcileFirst). Replaying each message at once could copy a moved one
		// again on a server without MOVE: each waits its backoff and is resolved afresh.
		for _, claim := range claims {
			joined = errors.Join(joined, single.finish(ctx, claim, performResult{err: err}))
		}
	default:
		// No batch move on this session, a definitive answer (refused), or a message gone:
		// each message goes on its own, with the single move's outcome rules.
		alone()
	}
	return joined
}
