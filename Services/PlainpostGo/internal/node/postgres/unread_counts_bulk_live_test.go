package postgres

import (
	"context"
	"fmt"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
)

// A message whose bulk mail move is still queued or running is about to leave its mailbox:
// the device already hides it, so the unread counts and the badge leave it out too. A
// finished bulk move, or another feature's queued move, changes nothing.
func TestMailModeLiveMailboxUnreadCountsLeaveOutPendingBulkMoves(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	var messages []string
	for uid := uint32(1); uid <= 5; uid++ {
		messages = append(messages, string(seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{Mailbox: "INBOX", UIDValidity: 7, UID: uid})))
	}
	// The queued message is filed in a folder too: it leaves every count.
	seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{MessageID: mail.MessageID(messages[0]), Mailbox: "Receipts", UIDValidity: 3, UID: 9})
	markLiveInbox(t, repository, logical, "INBOX")

	enqueueLiveAction(t, repository, logical, ingest.BulkMailSource, "job-1", messages[0]) // pending
	running := enqueueLiveAction(t, repository, logical, ingest.BulkMailSource, "job-1", messages[1])
	if _, err := repository.pool.Exec(ctx, "UPDATE node_ingest_actions SET state='running',lease_owner='bulk',lease_until=clock_timestamp()+interval '1 minute' WHERE account_id=$1 AND id=$2", liveAccount.String(), running); err != nil {
		t.Fatal(err)
	}
	done := enqueueLiveAction(t, repository, logical, ingest.BulkMailSource, "job-0", messages[2])
	failed := enqueueLiveAction(t, repository, logical, ingest.BulkMailSource, "job-0", messages[2])
	if _, err := repository.pool.Exec(ctx, "UPDATE node_ingest_actions SET state=CASE WHEN id=$2 THEN 'done' ELSE 'failed' END,completed_at=clock_timestamp() WHERE account_id=$1 AND id IN ($2,$3)", liveAccount.String(), done, failed); err != nil {
		t.Fatal(err)
	}
	enqueueLiveAction(t, repository, logical, "rules", "rule-1", messages[3])

	rows, err := repository.MailboxUnreadCounts(ctx, liveAccount)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("[{%v INBOX inbox=true 3} {%v Receipts inbox=false 0}]", logical, logical)
	if got := liveUnreadCountsString(rows); got != want {
		t.Fatalf("unread counts = %s, want %s", got, want)
	}
	if badge, err := repository.NotificationBadge(ctx, liveAccount); err != nil || badge != 3 {
		t.Fatalf("badge = %d, %v; want 3 without the two queued bulk moves", badge, err)
	}
}
