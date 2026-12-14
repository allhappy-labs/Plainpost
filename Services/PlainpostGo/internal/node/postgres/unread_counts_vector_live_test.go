package postgres

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/policy/unread"
	"github.com/allhappy-labs/plainpost/services/core/policy/unread/unreadtest"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The SQL behind the folder counts and the badge (mailboxUnreadCountsSQL) gives what its pure twin
// unread.Counts gives, and what the Protocol/unread-v1 vectors expect, over the same rows in a real database.
// Each case gets its own logical mailbox of one schema; the folders the case lists are its provider mailboxes.
// It skips without TEST_POSTGRES_URL, and fails instead with PLAINPOST_REQUIRE_LIVE_POSTGRES=1 (liveSchema).
func TestVectorLiveUnreadCounts(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	contracttest.Run(t, "unread-v1", "unread-v1.json", func(t *testing.T, c contracttest.Case) {
		var in unreadtest.Input
		var want unreadtest.Expect
		c.DecodeInput(t, &in)
		c.DecodeExpect(t, &want)
		mailboxes, memberships, err := in.Rows()
		if err != nil {
			t.Fatalf("[%s] %v", c.ID, err)
		}
		logical := seedUnreadVectorCase(t, repository, c.ID, in)

		rows, err := repository.MailboxUnreadCounts(ctx, liveAccount)
		if err != nil {
			t.Fatal(err)
		}
		var sqlCounts []unread.Count
		for _, row := range rows {
			if row.LogicalMailbox == logical {
				sqlCounts = append(sqlCounts, unread.Count{Mailbox: row.MailboxPath, Inbox: row.Inbox, Unread: row.Unread,
					Conversations: row.UnreadConversations})
			}
		}
		pure := unread.Counts(mailboxes, memberships)
		if got, predicate := unreadtest.CountMap(sqlCounts), unreadtest.CountMap(pure); !unreadtest.SameCounts(got, predicate) {
			t.Fatalf("[%s] SQL counts %v, unread.Counts %v", c.ID, got, predicate)
		}
		if got := unreadtest.CountMap(sqlCounts); !unreadtest.SameCounts(got, want.Unread) {
			t.Fatalf("[%s] SQL counts %v, want %v", c.ID, got, want.Unread)
		}
		if got, predicate := unreadtest.ConversationMap(sqlCounts), unreadtest.ConversationMap(pure); !unreadtest.SameCounts(got, predicate) ||
			!unreadtest.SameCounts(got, want.Conversations) {
			t.Fatalf("[%s] SQL conversations %v, unread.Counts %v, want %v", c.ID, got, predicate, want.Conversations)
		}
		if badge, predicate := unread.Badge(sqlCounts), unread.Badge(pure); badge != predicate || badge != want.Badge {
			t.Fatalf("[%s] SQL badge %d, unread.Badge %d, want %d", c.ID, badge, predicate, want.Badge)
		}
		// The push badge's own SQL (NotificationBadge) over the case's logical mailbox alone.
		var pushed int64
		if err := repository.pool.QueryRow(ctx, inboxUnreadConversationsSQL+" AND provider.logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&pushed); err != nil {
			t.Fatal(err)
		}
		if uint64(pushed) != want.Badge {
			t.Fatalf("[%s] NotificationBadge's count %d, want %d", c.ID, pushed, want.Badge)
		}
		for _, row := range sqlCounts {
			if want := pureInbox(pure, row.Mailbox); row.Inbox != want {
				t.Fatalf("[%s] SQL marks %s inbox=%v, unread.Counts %v", c.ID, row.Mailbox, row.Inbox, want)
			}
		}
	})
}

func pureInbox(counts []unread.Count, mailbox string) bool {
	for _, count := range counts {
		if count.Mailbox == mailbox {
			return count.Inbox
		}
	}
	return false
}

// seedUnreadVectorCase writes one case as the Node stores it: each folder a provider mailbox at its epoch (a role
// row for its special use, inactive when retired), each membership a projected membership with the message's flags,
// each removal a tombstone and each move a queued ingest action in its state. Epochs go in ascending order, each
// with its memberships, because opening a path's next epoch retires the current one (EnsureProviderMailbox, a
// UIDVALIDITY change) and carries its role over.
func seedUnreadVectorCase(t *testing.T, repository *Repository, caseID string, in unreadtest.Input) identity.LogicalMailboxID {
	t.Helper()
	ctx := context.Background()
	digest := sha256.Sum256([]byte("unread-v1/" + caseID))
	logical := logicalMailboxID(t, digest[:])
	var epochs []uint64
	for _, folder := range in.Folders {
		if !slices.Contains(epochs, folder.EpochNumber()) {
			epochs = append(epochs, folder.EpochNumber())
		}
	}
	slices.Sort(epochs)
	ids := map[string]mail.MessageID{}
	for _, message := range in.Messages {
		ids[message.ID] = mail.MessageID(uuid.NewString())
	}
	roleSeeded := map[string]bool{}
	uid := uint32(0)
	for _, epoch := range epochs {
		for _, folder := range in.Folders {
			if folder.EpochNumber() != epoch {
				continue
			}
			if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, folder.Path, epoch); err != nil {
				t.Fatal(err)
			}
			if roleSeeded[folder.Path] {
				continue
			}
			roleSeeded[folder.Path] = true
			switch folder.Role {
			case "inbox", "archive", "all", "sent", "drafts", "trash", "junk":
				if _, err := repository.pool.Exec(ctx, "INSERT INTO node_provider_mailbox_roles(account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use) VALUES($1,$2,$3,$4,$5)", liveAccount.String(), logical.Bytes(), folder.Path, epoch, folder.Role); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, message := range in.Messages {
			var flags []mail.MessageFlag
			for _, flag := range message.Flags() {
				flags = append(flags, mail.MessageFlag(flag))
			}
			places, err := in.Memberships(message)
			if err != nil {
				t.Fatal(err)
			}
			for _, place := range places {
				if place.Epoch != epoch {
					continue
				}
				uid++
				seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{MessageID: ids[message.ID], Mailbox: place.Path, UIDValidity: 6 + uint32(epoch), UID: uid, Flags: flags})
			}
			// The case's conversation as a conversation key of the case's own, or none: the message counts alone.
			var key *string
			if message.Conversation != "" {
				sum := sha256.Sum256([]byte("unread-v1/" + caseID + "/" + message.Conversation))
				value := fmt.Sprintf("cv1_%x", sum[:20])
				key = &value
			}
			if _, err := repository.pool.Exec(ctx, "UPDATE node_messages SET conversation_key=$3 WHERE account_id=$1 AND id=$2", liveAccount.String(), string(ids[message.ID]), key); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, message := range in.Messages {
		id := ids[message.ID]
		switch message.Removal {
		case "requested", "confirmed":
			confirmed := message.Removal == "confirmed"
			if _, err := repository.pool.Exec(ctx, "INSERT INTO node_tombstones(account_id,message_id,purge_at,provider_confirmed,retained_until,confirmed_at) VALUES($1,$2,$3,$4,$5,CASE WHEN $4 THEN clock_timestamp() ELSE NULL END)", liveAccount.String(), string(id), time.Now().Add(time.Hour), confirmed, time.Now().Add(2*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		for index, move := range message.Moves {
			action := enqueueLiveAction(t, repository, logical, move.Source, caseID+"/"+message.ID+"/"+string(rune('a'+index)), string(id))
			var err error
			switch move.State {
			case "pending":
			case "running":
				_, err = repository.pool.Exec(ctx, "UPDATE node_ingest_actions SET state='running',lease_owner='vector',lease_until=clock_timestamp()+interval '1 minute' WHERE account_id=$1 AND id=$2", liveAccount.String(), action)
			case "done", "failed":
				_, err = repository.pool.Exec(ctx, "UPDATE node_ingest_actions SET state=$3,completed_at=clock_timestamp() WHERE account_id=$1 AND id=$2", liveAccount.String(), action, move.State)
			default:
				t.Fatalf("unknown move state %q", move.State)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, folder := range in.Folders {
		if !folder.IsActive() {
			if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET active=false WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4", liveAccount.String(), logical.Bytes(), folder.Path, folder.EpochNumber()); err != nil {
				t.Fatal(err)
			}
		}
	}
	return logical
}
