package postgres

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/provider"
)

func setMembershipFlags(t *testing.T, repository *Repository, messageID, flags string) {
	t.Helper()
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_memberships SET flags=$3::jsonb WHERE account_id=$1 AND message_id=$2`, liveAccount.String(), messageID, flags); err != nil {
		t.Fatal(err)
	}
}

func TestLiveBulkMailSweepSelectsOldInboxConversations(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	cutoff := time.Unix(1000, 0).UTC()
	old := time.Unix(100, 0)
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, []seedMessage{
		{ID: "a1", Thread: "A", RFC: "<a1@x>", Received: old}, {ID: "a2", Thread: "A", RFC: "<a2@x>", Received: old.Add(time.Second)},
		{ID: "b1", Thread: "B", RFC: "<b1@x>", Received: old}, {ID: "b2", Thread: "B", RFC: "<b2@x>", Received: cutoff.Add(time.Second)},
		{ID: "c1", Thread: "C", RFC: "<c1@x>", Received: old},
		{ID: "d1", Thread: "D", RFC: "<d1@x>", Received: old},
		{ID: "t1", Thread: "T", RFC: "<t1@x>", Received: old},
	})
	seedThread(t, repository, logical, "Archive", provider.SpecialUseArchive, []seedMessage{
		{ID: "e1", Thread: "E", RFC: "<e1@x>", Received: old},
	})
	for _, id := range []string{"a1", "a2", "b1", "b2", "t1"} {
		setMembershipFlags(t, repository, id, `["seen"]`)
	}
	setMembershipFlags(t, repository, "d1", `["seen","flagged"]`)
	// c1 is unread.
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_tombstones(account_id,message_id,purge_at,provider_confirmed,retained_until) VALUES($1,'t1',now(),false,now()+interval '24 hours')`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	sweep := func(keepUnread, keepStarred bool) []string {
		var ids []string
		err := repository.Transact(ctx, func(tx pgx.Tx) error {
			var err error
			ids, err = repository.BulkMailSweepMessageIDs(ctx, tx, liveAccount, logical, cutoff, keepUnread, keepStarred)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if got := sweep(true, true); !reflect.DeepEqual(got, []string{"a1", "a2"}) {
		t.Fatalf("keep both = %v", got)
	}
	if got := sweep(false, true); !reflect.DeepEqual(got, []string{"a1", "a2", "c1"}) {
		t.Fatalf("keep starred = %v", got)
	}
	if got := sweep(false, false); !reflect.DeepEqual(got, []string{"a1", "a2", "c1", "d1"}) {
		t.Fatalf("keep none = %v", got)
	}
}

func TestLiveBulkMailOwnedMessageIDsListsOnlyKnownMessagesOfTheMailbox(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, []seedMessage{
		{ID: "m1", Thread: "M", RFC: "<m1@x>", Received: time.Unix(10, 0)},
	})
	seedThread(t, repository, logical, "Work", provider.SpecialUseNone, []seedMessage{
		{ID: "w1", Thread: "W", RFC: "<w1@x>", Received: time.Unix(10, 0)},
	})
	var ids []string
	err := repository.Transact(ctx, func(tx pgx.Tx) error {
		var err error
		ids, err = repository.BulkMailOwnedMessageIDs(ctx, tx, liveAccount, logical, []string{"w1", "missing", "m1"})
		return err
	})
	if err != nil || !reflect.DeepEqual(ids, []string{"m1", "w1"}) {
		t.Fatalf("ids = %v, err %v", ids, err)
	}
}
