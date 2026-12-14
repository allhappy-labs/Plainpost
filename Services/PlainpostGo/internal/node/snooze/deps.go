// Package snooze runs snooze on the Sync Node: the snooze_return scheduler handler, the
// early-wake ingest hook, the Snoozed folder and the worker that creates it.
package snooze

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TxRunner is the repository's Transact.
type TxRunner interface {
	Transact(ctx context.Context, fn func(pgx.Tx) error) error
}

// EventPublisher publishes a typed notification in the caller's transaction.
type EventPublisher interface {
	PublishEvent(ctx context.Context, tx notification.EventTx, accountID string, ev notification.Event) error
}

// Actions is ingest.ActionQueue's Enqueue (durable, in the caller's transaction).
type Actions interface {
	Enqueue(ctx context.Context, tx ingest.Tx, action ingest.Action) (string, error)
}

// FeatureJobs is the Send Later plan's feature_jobs.go.
type FeatureJobs interface {
	MakeScheduledJobDueInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string, now time.Time) (bool, error)
	FailScheduledJobInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID, reason string) (bool, error)
}

// FolderStore is where the Node keeps each account's Snoozed folder and its provider views.
type FolderStore interface {
	SnoozeFolder(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (string, bool, bool, error)
	SaveSnoozeFolder(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, path string) (string, error)
	ReplaceSnoozeFolder(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, from, to string) (string, error)
	EnsureProviderMailbox(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, provider string, epoch uint64) error
}

// SnoozeStore is the repository's snoozes.go.
type SnoozeStore interface {
	InboxThreadMembers(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, message mail.MessageID) (postgres.ThreadInbox, error)
	InsertSnooze(ctx context.Context, tx pgx.Tx, s postgres.Snooze) error
	ThreadHasLiveSnooze(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, threadID string) (bool, error)
	SnoozeByJob(ctx context.Context, account identity.AccountID, jobID string) (postgres.Snooze, error)
	SetSnoozeState(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID, to string, from ...string) (bool, error)
	SetSnoozeFolder(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID, folder string) error
	SetSnoozeWake(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string, wakeAt time.Time, mode string) error
	AwaitingFolderSnoozes(ctx context.Context, limit int) ([]postgres.Snooze, error)
	RefsStillInFolder(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, folder string, refs []postgres.SnoozeRef) ([]postgres.SnoozeRef, error)
	RefsInInbox(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, refs []postgres.SnoozeRef) ([]postgres.SnoozeRef, error)
	WakeableSnoozes(ctx context.Context, tx pgx.Tx, account identity.AccountID, threadID string, references []string) ([]postgres.Snooze, error)
	MarkEarlyWake(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) error
	MarkReplyWake(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) error
	RecentlyFinishedSnoozes(ctx context.Context, since time.Time, limit int) ([]postgres.Snooze, error)
	StrandedSnoozes(ctx context.Context, endedBefore time.Time, after postgres.SnoozeCursor, limit int) ([]postgres.Snooze, error)
	TouchEndedSnoozeInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) error
	LiveSnoozeRefKeys(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, exceptJobID string) (map[string]bool, error)
	CancelPendingIngestActionsInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, source, sourceRef string) (int, error)
}

// ReturnRecords is (*postgres.Repository).WriteReminderReturn: the return's reminder_return.v1
// record, in the caller's transaction.
type ReturnRecords interface {
	WriteReminderReturn(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string, payload []byte, node identity.DeviceID) error
}

// ActionStatus is (*postgres.Repository).IngestActionStatus (platform plan 3).
type ActionStatus interface {
	IngestActionStatus(ctx context.Context, account identity.AccountID, source, sourceRef string) ([]postgres.IngestActionState, error)
}

// ProviderSync is the sync runtime's RequestProviderSync: it wakes every provider view of the
// account and returns once each has finished a reconcile pass begun after the call, so the
// projection then holds what the provider held. A move the action worker reports done reaches
// the projection only through such a sync.
type ProviderSync interface {
	RequestProviderSync(ctx context.Context, account identity.AccountID) error
}

// MailboxSync is the runtime's RequestMailboxSync, which a ProviderSync may also be: the same fence for one
// logical mailbox's named folders, so a return waits only on the views it has a question for (NS-P2).
type MailboxSync interface {
	RequestMailboxSync(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, folders []string) error
}

// ReturnSilencer is (*postgres.Repository).SnoozeReturnSilenced: whether a block rule keeps a
// snooze_returned push silent. The push is published here, not through the new-mail path that
// asks the rules itself.
type ReturnSilencer interface {
	SnoozeReturnSilenced(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, threadID, messageID string) (bool, error)
}

// SenderChecks is what the wake hook reads in the projection commit to tell a reply apart
// from the user's own message (the follow-up hook's own-address set) or a blocked sender's
// (the account's mail rules, as the rules hook reads them).
type SenderChecks interface {
	FollowUpOwnAddresses(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) ([]string, error)
	RuleRecordsTx(ctx context.Context, tx pgx.Tx, account identity.AccountID) ([][]byte, error)
	ProviderIdentityTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) (string, error)
}

var (
	_ ActionStatus   = (*postgres.Repository)(nil)
	_ ReturnSilencer = (*postgres.Repository)(nil)
	_ SenderChecks   = (*postgres.Repository)(nil)
	_ FolderStore    = (*postgres.Repository)(nil)
	_ SnoozeStore    = (*postgres.Repository)(nil)
	_ FeatureJobs    = (*postgres.Repository)(nil)
	_ TxRunner       = (*postgres.Repository)(nil)
	_ Actions        = ingest.ActionQueue{}
)
