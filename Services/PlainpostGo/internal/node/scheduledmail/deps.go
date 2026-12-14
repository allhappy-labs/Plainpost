// Package scheduledmail runs Send Later and follow-up reminders on the Sync Node: the
// scheduled_send and follow_up scheduler handlers and the follow-up reply ingest hook.
package scheduledmail

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TxRunner is postgres.Repository.Transact.
type TxRunner interface {
	Transact(ctx context.Context, fn func(pgx.Tx) error) error
}

// EventPublisher is notification.EventPublisher{}: it records a typed push in the caller's
// transaction, and publishing the same event ID twice is a no-op.
type EventPublisher interface {
	PublishEvent(ctx context.Context, tx notification.EventTx, accountID string, ev notification.Event) error
}

type DraftReader interface {
	ReadDraft(ctx context.Context, account identity.AccountID, id mail.DraftID) (mail.Draft, error)
}

// ActionRunner is ingest.ActionQueue.Run: one provider operation on the mailbox session lane.
type ActionRunner interface {
	Run(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, op provider.Operation) (provider.OperationOutcome, error)
}

// ScheduledSendStore is node_scheduled_sends, the Send Later journal, and the draft
// transitions it makes (postgres/scheduled_sends.go).
type ScheduledSendStore interface {
	ScheduledSendRecordByJob(ctx context.Context, account identity.AccountID, jobID string) (postgres.ScheduledSendRecord, error)
	BeginScheduledSend(ctx context.Context, account identity.AccountID, jobID string, draft mail.Draft, now time.Time) (mail.Draft, error)
	FinishScheduledSend(ctx context.Context, account identity.AccountID, jobID string, outcome provider.OperationOutcome, reason string, now time.Time) error
	AbortScheduledSend(ctx context.Context, account identity.AccountID, jobID string, now time.Time) error
}

type ScheduledSendHolds interface {
	ScheduledSendHolder(ctx context.Context, account identity.AccountID, draft mail.DraftID) (string, bool, error)
	ScheduledSendHoldDue(ctx context.Context, account identity.AccountID, draft mail.DraftID) (string, time.Time, bool, error)
}

// FeatureJobs is postgres/feature_jobs.go.
type FeatureJobs interface {
	CancelScheduledJobInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) (bool, error)
	ParkScheduledJobInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, sourceJobID, parkedJobID string, payload []byte) error
}

// FollowUpStore is node_follow_ups (postgres/follow_ups.go).
type FollowUpStore interface {
	UpsertFollowUp(ctx context.Context, tx pgx.Tx, followUp postgres.FollowUp) error
	FollowUpByID(ctx context.Context, account identity.AccountID, followUpID string) (postgres.FollowUp, error)
	SetFollowUpJob(ctx context.Context, tx pgx.Tx, account identity.AccountID, followUpID, jobID string, dueAt time.Time, alerts bool) error
	TransitionFollowUp(ctx context.Context, tx pgx.Tx, account identity.AccountID, followUpID, to string, from ...string) (bool, error)
	MarkFollowUpsSent(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, draft mail.DraftID, sentAt time.Time) error
	DismissFollowUpsOfDraft(ctx context.Context, tx pgx.Tx, account identity.AccountID, draft mail.DraftID) (int, error)
	EarliestUnsentFollowUpDue(ctx context.Context, tx pgx.Tx, account identity.AccountID, draft mail.DraftID) (time.Time, bool, error)
	AttachFollowUpThread(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, rfcMessageID, threadID, messageID string, receivedAt time.Time) error
	IngestedSentCopy(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, rfcMessageID string) (postgres.SentCopy, bool, error)
	FollowUpsAnsweredBy(ctx context.Context, tx pgx.Tx, account identity.AccountID, reply postgres.FollowUpReply) ([]postgres.FollowUp, error)
	FollowUpAnsweredInProjection(ctx context.Context, tx pgx.Tx, followUp postgres.FollowUp) (bool, error)
	OpenFollowUpsExist(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) (bool, error)
	FollowUpOwnAddresses(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) ([]string, error)
}
