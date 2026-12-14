package bulkmail

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/internal/node/archivefolder"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// FailureReason is a finished job's reason when some of its moves failed; ReadStateFailureReason when some of a
// mark read or mark unread job's changes failed (#46). They are user copy: devices show the job's reason once it
// failed.
const (
	FailureReason          = "Some mail couldn't be moved."
	ReadStateFailureReason = "Some mail couldn't be changed."
)

var (
	errMovesRunning = errors.New("bulk mail: moves are still running")
	errUnreadable   = errors.New("bulk mail: the job can't be read")
)

// Store selects a job's messages in the caller's transaction (postgres bulk_mail.go).
type Store interface {
	BulkMailSweepMessageIDs(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, cutoff time.Time, keepUnread, keepStarred bool) ([]string, error)
	BulkMailOwnedMessageIDs(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, ids []string) ([]string, error)
}

// Actions is ingest.ActionQueue's Enqueue (durable, in the caller's transaction).
type Actions interface {
	Enqueue(ctx context.Context, tx ingest.Tx, action ingest.Action) (string, error)
}

// ActionStatus is (*postgres.Repository).IngestActionStatus.
type ActionStatus interface {
	IngestActionStatus(ctx context.Context, account identity.AccountID, source, sourceRef string) ([]postgres.IngestActionState, error)
}

// TxRunner is the repository's Transact.
type TxRunner interface {
	Transact(ctx context.Context, fn func(pgx.Tx) error) error
}

// ProviderSync is the sync runtime's RequestProviderSync: a move the action worker reports
// done reaches the projection (and the devices' deltas) only through such a sync.
type ProviderSync interface {
	RequestProviderSync(ctx context.Context, account identity.AccountID) error
}

// MailboxSync is the runtime's RequestMailboxSync, which a ProviderSync may also be: the same fence for the
// job's own logical mailbox, not every mailbox of the account (NS-P2).
type MailboxSync interface {
	RequestMailboxSync(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, folders []string) error
}

// ArchiveEnsurer is archivefolder.Ensurer: a Done on an account without an Archive folder
// creates it first, as the client archive mutation and the rules do.
type ArchiveEnsurer interface {
	Ensure(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) error
}

// runLimit bounds a run: the first one queues a move per message of a large Inbox in one
// transaction.
const runLimit = 5 * time.Minute

// Handler runs bulk_mail jobs. The first run queues one action (a move, or a read-state change for
// mark read and mark unread) per selected message in one transaction; later runs wait, spending no
// attempt, until every action has ended, then sync the provider and finish: done when every one
// landed, failed with FailureReason (ReadStateFailureReason) otherwise. The
// action worker bounds each move's attempts, so the wait ends.
type Handler struct {
	Store   Store
	Actions Actions
	Status  ActionStatus
	Tx      TxRunner
	Sync    ProviderSync
	Archive ArchiveEnsurer // nil: no folder is created
}

func (h *Handler) RunLimit() time.Duration { return runLimit }

func (h *Handler) Kind() string { return Kind }

func (h *Handler) Run(ctx context.Context, job scheduler.Job, _ scheduler.Outcome) error {
	account, logical, payload, err := parseJob(job)
	if err != nil {
		return err
	}
	states, err := h.Status.IngestActionStatus(ctx, account, ActionSource, job.ID)
	if err != nil {
		return scheduler.Retryable(err)
	}
	moveStates := make([]string, len(states))
	for i, state := range states {
		moveStates[i] = state.State
	}
	step := policy.DecideBulkRun(moveStates)
	if step == policy.BulkStepQueue {
		if payload.Action == ActionArchive && h.Archive != nil {
			if err := h.Archive.Ensure(ctx, account, logical); err != nil &&
				!errors.Is(err, archivefolder.ErrRefused) && !errors.Is(err, archivefolder.ErrUnconfigured) {
				return scheduler.Retryable(err)
			}
		}
		queued, err := h.queue(ctx, account, logical, job, payload)
		if err != nil {
			return scheduler.Retryable(err)
		}
		if policy.BulkAfterQueue(queued) == policy.BulkStepDone {
			return nil
		}
		return scheduler.Deferred(errMovesRunning, scheduler.TickInterval)
	}
	if step == policy.BulkStepWait {
		return scheduler.Deferred(errMovesRunning, scheduler.TickInterval)
	}
	// The moves went between folders of the job's mailbox: its views show them, the account's others have
	// nothing to show.
	if scoped, ok := h.Sync.(MailboxSync); ok {
		err = scoped.RequestMailboxSync(ctx, account, logical, nil)
	} else {
		err = h.Sync.RequestProviderSync(ctx, account)
	}
	if err != nil {
		return scheduler.Retryable(err)
	}
	if step == policy.BulkStepFailed {
		if _, readState := policy.BulkMarksSeen(payload.Action); readState {
			return errors.New(ReadStateFailureReason)
		}
		return errors.New(FailureReason)
	}
	return nil
}

// queue selects the job's messages and queues their actions, all in one transaction, so a run
// cut off midway leaves nothing queued and the next run selects again: a move each, or for mark
// read and mark unread a read-state change each (set_seen, on the same bulk worker).
func (h *Handler) queue(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, job scheduler.Job, payload Payload) (int, error) {
	queued := 0
	err := h.Tx.Transact(ctx, func(tx pgx.Tx) error {
		queued = 0
		var ids []string
		var err error
		if payload.Sweep != nil {
			ids, err = h.Store.BulkMailSweepMessageIDs(ctx, tx, account, logical, payload.Sweep.Cutoff, payload.Sweep.KeepUnread, payload.Sweep.KeepStarred)
		} else {
			ids, err = h.Store.BulkMailOwnedMessageIDs(ctx, tx, account, logical, payload.MessageIDs)
		}
		if err != nil {
			return err
		}
		seen, readState := policy.BulkMarksSeen(payload.Action)
		for _, id := range ids {
			action := ingest.Action{AccountID: job.AccountID, MailboxID: job.MailboxID, MessageID: id, Kind: ingest.ActionMove, Source: ActionSource, SourceRef: job.ID}
			if readState {
				action.Kind, action.Seen = ingest.ActionSetSeen, seen
			} else {
				action.DestinationRole, action.DestinationPath = policy.BulkMoveDestination(payload.Action, payload.DestinationPath)
			}
			if _, err := h.Actions.Enqueue(ctx, tx, action); err != nil {
				return err
			}
			queued++
		}
		return nil
	})
	return queued, err
}

// OnScheduled refuses a job the handler can't run, so the device's schedule answers rejected.
func (h *Handler) OnScheduled(_ context.Context, _ scheduler.Tx, job scheduler.Job) error {
	_, _, _, err := parseJob(job)
	return err
}

func (h *Handler) OnUpdated(context.Context, scheduler.Tx, scheduler.Job) error   { return nil }
func (h *Handler) OnCancelled(context.Context, scheduler.Tx, scheduler.Job) error { return nil }

func parseJob(job scheduler.Job) (identity.AccountID, identity.LogicalMailboxID, Payload, error) {
	account, err := identity.ParseAccountID(job.AccountID)
	if err != nil {
		return identity.AccountID{}, identity.LogicalMailboxID{}, Payload{}, errUnreadable
	}
	logical, err := identity.ParseLogicalMailboxID(job.MailboxID)
	if err != nil {
		return identity.AccountID{}, identity.LogicalMailboxID{}, Payload{}, errUnreadable
	}
	payload, err := ParsePayload(job.Payload)
	if err != nil {
		return identity.AccountID{}, identity.LogicalMailboxID{}, Payload{}, errUnreadable
	}
	return account, logical, payload, nil
}
