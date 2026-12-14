package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

func TestLiveEventsAreIdempotentOrderedAndMarked(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	event := notification.Event{ID: "follow-up:f1:due", Kind: protocolnotification.KindFollowUpDue, MailboxID: identity.EncodeLogicalMailboxID(logical), ThreadID: "t1", MessageID: "m1", Sender: "No reply from Ada yet", Subject: "Lunch?"}
	for range 2 {
		if err := repository.Transact(ctx, func(tx notification.EventTx) error {
			return notification.EventPublisher{Sealer: repository.ContentSealer()}.PublishEvent(ctx, tx, liveAccount.String(), event)
		}); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := repository.PendingNotificationEvents(ctx, liveAccount, 10)
	if err != nil || len(pending) != 1 || pending[0].Sequence != 1 || pending[0].Kind != protocolnotification.KindFollowUpDue || pending[0].LogicalMailbox != logical {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	if err := repository.MarkNotificationEvent(ctx, liveAccount, event.ID, "published"); err != nil {
		t.Fatal(err)
	}
	if after, _ := repository.PendingNotificationEvents(ctx, liveAccount, 10); len(after) != 0 {
		t.Fatalf("still pending: %#v", after)
	}
}

// publishInReadCommitted uses a plain read-committed transaction, the weakest
// isolation a caller may bring: Transact's serializable retry would hide the race.
func publishInReadCommitted(ctx context.Context, repository *Repository, event notification.Event) error {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := (notification.EventPublisher{Sealer: repository.ContentSealer()}).PublishEvent(ctx, tx, liveAccount.String(), event); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func TestLiveConcurrentPublishOfOneEventIDIsANoOpForTheLoser(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	event := notification.Event{ID: "scheduled-send:j1:sent", Kind: protocolnotification.KindScheduledSendSent, MailboxID: identity.EncodeLogicalMailboxID(logical), ThreadID: "t1", MessageID: "m1", Sender: "Sent to Ada", Subject: "Lunch?"}
	// An earlier event creates the account's head row; the first publish for an
	// account would otherwise serialize the writers on that insert.
	earlier := event
	earlier.ID = "scheduled-send:j0:sent"
	if err := publishInReadCommitted(ctx, repository, earlier); err != nil {
		t.Fatal(err)
	}
	// Winner: publishes the ID and holds its transaction open.
	winner, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = winner.Rollback(ctx) }()
	if err := (notification.EventPublisher{Sealer: repository.ContentSealer()}).PublishEvent(ctx, winner, liveAccount.String(), event); err != nil {
		t.Fatal(err)
	}
	// Loser: starts while the winner is uncommitted and must wait on the account's
	// head row the winner holds. Once the winner commits, the loser has to find
	// the event already there and do nothing, not fail the caller's transaction.
	loser := make(chan error, 1)
	go func() { loser <- publishInReadCommitted(ctx, repository, event) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting bool
		if err := repository.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE wait_event_type='Lock' AND query LIKE '%node_notification_event_heads%')").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second publisher never reached the head row lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := winner.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-loser; err != nil {
		t.Fatalf("a concurrent publish of the same ID failed: %v", err)
	}
	var rows int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_notification_events WHERE account_id=$1 AND event_id=$2", liveAccount.String(), event.ID).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("event rows = %d, %v", rows, err)
	}
}

func TestLiveEventPreviewIsStoredAsPlainText(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	event := notification.Event{ID: "e-preview", Kind: protocolnotification.KindSnoozeReturned, MailboxID: identity.EncodeLogicalMailboxID(logical), ThreadID: "t1", MessageID: "m1", Sender: "Back from snooze", Subject: "Lunch?", Preview: "<p>See you <b>soon</b></p>\n> quoted"}
	if err := repository.Transact(ctx, func(tx notification.EventTx) error {
		return notification.EventPublisher{Sealer: repository.ContentSealer()}.PublishEvent(ctx, tx, liveAccount.String(), event)
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := repository.PendingNotificationEvents(ctx, liveAccount, 10)
	if err != nil || len(pending) != 1 || pending[0].Preview != "See you soon" {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
}
