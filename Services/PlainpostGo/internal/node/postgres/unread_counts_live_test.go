package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func markLiveInbox(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, mailbox string) {
	t.Helper()
	if _, err := repository.pool.Exec(context.Background(), "INSERT INTO node_provider_mailbox_roles(account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use) VALUES($1,$2,$3,1,'inbox')", liveAccount.String(), logical.Bytes(), mailbox); err != nil {
		t.Fatal(err)
	}
}

func liveUnreadCountsString(rows []MailboxUnreadCountRow) string {
	parts := make([]string, 0, len(rows))
	for _, row := range rows {
		parts = append(parts, fmt.Sprintf("{%v %s inbox=%v %d}", row.LogicalMailbox, row.MailboxPath, row.Inbox, row.Unread))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// Every active provider mailbox of every provider account is counted: unseen,
// undeleted messages, each once however many times the provider lists it,
// without messages whose removal the provider confirmed. The badge is the sum
// of the inbox rows, so it always equals what the apps are told.
func TestMailModeLiveMailboxUnreadCountsAreTheBadgesCount(t *testing.T) {
	repository, logical := liveRepository(t)
	second := logicalMailboxID(t, []byte("unread-second-logical-mailbox-01"))
	ctx := context.Background()

	if badge, err := repository.NotificationBadge(ctx, liveAccount); err != nil || badge != 0 {
		t.Fatalf("empty badge = %d, %v", badge, err)
	}

	unread := seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{Mailbox: "INBOX", UIDValidity: 7, UID: 1})
	// The provider lists the same unread message twice in the inbox.
	seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{MessageID: unread, Mailbox: "INBOX", UIDValidity: 7, UID: 2})
	seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{Mailbox: "INBOX", UIDValidity: 7, UID: 3})
	seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{Mailbox: "INBOX", UIDValidity: 7, UID: 4, Flags: []mail.MessageFlag{mail.FlagSeen}})
	seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{Mailbox: "INBOX", UIDValidity: 7, UID: 5, Flags: []mail.MessageFlag{mail.FlagDeleted}})
	tombstoned := seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{Mailbox: "INBOX", UIDValidity: 7, UID: 6})
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_tombstones(account_id,message_id,purge_at,provider_confirmed,retained_until,confirmed_at) VALUES($1,$2,$3,true,$4,clock_timestamp())", liveAccount.String(), string(tombstoned), time.Now().Add(time.Hour), time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The same unread message filed in a folder counts there too.
	seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{MessageID: unread, Mailbox: "Receipts", UIDValidity: 3, UID: 9})
	seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{Mailbox: "Read", UIDValidity: 4, UID: 1, Flags: []mail.MessageFlag{mail.FlagSeen}})
	markLiveInbox(t, repository, logical, "INBOX")
	for uid := uint32(1); uid <= 3; uid++ {
		seedLiveProjectedMessage(t, repository, liveAccount, second, liveProjectedMessage{Mailbox: "INBOX", UIDValidity: 5, UID: uid})
	}
	markLiveInbox(t, repository, second, "INBOX")

	rows, err := repository.MailboxUnreadCounts(ctx, liveAccount)
	if err != nil {
		t.Fatal(err)
	}
	first := fmt.Sprintf("{%v INBOX inbox=true 2} {%v Read inbox=false 0} {%v Receipts inbox=false 1}", logical, logical, logical)
	other := fmt.Sprintf("{%v INBOX inbox=true 3}", second)
	want := "[" + first + " " + other + "]"
	if logicalBytesLess(second, logical) {
		want = "[" + other + " " + first + "]"
	}
	if got := liveUnreadCountsString(rows); got != want {
		t.Fatalf("unread counts = %s, want %s", got, want)
	}
	if badge, err := repository.NotificationBadge(ctx, liveAccount); err != nil || badge != 5 {
		t.Fatalf("badge = %d, %v; want the inbox rows' sum 5", badge, err)
	}

	foreign, err := repository.MailboxUnreadCounts(ctx, freshLiveAccount(t, repository))
	if err != nil || len(foreign) != 0 {
		t.Fatalf("another account's counts = %+v, %v", foreign, err)
	}
}

// A retired provider mailbox epoch (a UIDVALIDITY change) counts nothing.
func TestMailModeLiveMailboxUnreadCountsSkipRetiredEpochs(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{Mailbox: "Old", UIDValidity: 2, UID: 1})
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET active=false WHERE account_id=$1 AND provider_mailbox_id='Old'", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	rows, err := repository.MailboxUnreadCounts(ctx, liveAccount)
	if err != nil || len(rows) != 0 {
		t.Fatalf("retired epoch counts = %s, %v", liveUnreadCountsString(rows), err)
	}
}

// NA-8: the counts and the badge read the index of unread memberships, and the badge is the sum of the inbox
// rows of the counts, as before.
func TestLiveUnreadCountsReadTheUnreadIndex(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	var predicate string
	if err := repository.pool.QueryRow(ctx, "SELECT pg_get_expr(indpred, indrelid) FROM pg_index WHERE indexrelid = to_regclass('node_memberships_unread') AND indisvalid").Scan(&predicate); err != nil {
		t.Fatalf("the unread index is not there, or not valid: %v", err)
	}
	for name, query := range map[string]string{"counts": mailboxUnreadCountsSQL, "badge": inboxUnreadConversationsSQL} {
		tx, err := repository.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// An empty table would be read sequentially; the question is whether the index may be used at all,
		// which needs the query's condition to be the index's.
		if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan=off; SET LOCAL enable_bitmapscan=off"); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(ctx, "EXPLAIN "+query, liveAccount.String())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var plan []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, line)
		}
		rows.Close()
		_ = tx.Rollback(ctx)
		if text := strings.Join(plan, "\n"); !strings.Contains(text, "node_memberships_unread") {
			t.Errorf("%s does not read the unread index (its predicate is %s):\n%s", name, predicate, text)
		}
	}
}
