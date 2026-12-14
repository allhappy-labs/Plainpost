package provider

import (
	"context"
	"strconv"

	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
)

// MaxMoveManyRefs bounds one MoveManyOperation, so its UID set stays a short command.
const MaxMoveManyRefs = 100

// MoveManyOperation moves several messages of one provider mailbox to one destination, as
// one provider command (a bulk mail job's batch). Archive is MoveOperation.Archive.
type MoveManyOperation struct {
	ID          string
	Refs        []ProviderMessageRef // all of one provider mailbox; 1..MaxMoveManyRefs
	Destination MailboxRef
	Archive     bool
}

// BatchMover is implemented by sessions that can move many messages with one command. It is
// optional: a caller type-asserts the session, and moves one message at a time (Apply) when
// it is missing or answers anything but applied. Its outcome and errors follow Apply's for a
// move: a lost reply is RetryReconcileFirst, since part of the set may have moved.
type BatchMover interface {
	MoveMany(ctx context.Context, move MoveManyOperation) (OperationOutcome, error)
}

func (s *session) MoveMany(ctx context.Context, move MoveManyOperation) (OperationOutcome, error) {
	if err := s.validateMoveMany(move); err != nil {
		return OperationOutcome{}, err
	}
	move.Refs = append([]ProviderMessageRef(nil), move.Refs...)
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (OperationOutcome, error) {
		mover, ok := runtime.(BatchMover)
		if !ok {
			return OperationOutcome{}, NewError(TagUnsupported, RetryNever, 0, nil)
		}
		outcome, err := mover.MoveMany(ctx, move)
		if err != nil {
			return OperationOutcome{}, err
		}
		if err := outcome.ValidateForOperation(OperationMove); err != nil {
			return OperationOutcome{}, err
		}
		return outcome, nil
	})
}

var _ BatchMover = (*session)(nil)

func (s *session) validateMoveMany(move MoveManyOperation) error {
	if !bounded(move.ID, maxOperationIDBytes, true) || len(move.Refs) == 0 || len(move.Refs) > MaxMoveManyRefs {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	source := move.Refs[0].Mailbox
	for _, ref := range move.Refs {
		if ref.Mailbox != source || !validProviderMessageRef(ref) {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	}
	if err := s.validateMailbox(source); err != nil {
		return err
	}
	return s.validateMailbox(move.Destination)
}

// MoveMany is Apply's move for a whole UID set: it SELECTs the destination (its UIDVALIDITY),
// then the source right before one UID command (moveUIDs) for every ref.
func (r *liveRuntime) MoveMany(ctx context.Context, move MoveManyOperation) (OperationOutcome, error) {
	source := move.Refs[0].Mailbox
	if source.Provider == move.Destination.Provider && !(r.s.config.Provider == ProviderGmail && move.Archive) {
		// Already in its destination, as Apply answers for one message.
		return OperationOutcome{State: OutcomeApplied, Code: CodeApplied, SentCopy: SentCopyNotApplicable}, nil
	}
	uids := make([]uint32, 0, len(move.Refs))
	for _, ref := range move.Refs {
		uid, err := strconv.ParseUint(ref.RawID, 10, 32)
		if err != nil {
			return OperationOutcome{}, NewError(TagInvalid, RetryNever, 0, nil)
		}
		uids = append(uids, uint32(uid))
	}
	started := false
	err := r.imap(ctx, func(c *imapwire.Client) error {
		if err := selectMutationMailbox(ctx, c, move.Destination); err != nil {
			return err
		}
		if err := selectMutationMailbox(ctx, c, source); err != nil {
			return err
		}
		started = true
		_, err := r.moveUIDs(ctx, c, imapwire.UIDSet(uids), source, move.Destination, move.Archive)
		return err
	})
	outcome, err := imapMutationOutcome(OperationMove, err)
	return outcome, unsentRetry(err, started)
}
