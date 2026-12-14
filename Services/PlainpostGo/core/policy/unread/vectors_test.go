package unread_test

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/unread"
	"github.com/allhappy-labs/plainpost/services/core/policy/unread/unreadtest"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The pure count over the Protocol/unread-v1 vectors. TestVectorLiveUnreadCounts (internal/node/postgres) checks
// the SQL against the same cases; the Swift twin is Tests/PlainpostDBTests/UnreadVectorTests.swift.
func TestVectorUnreadCounts(t *testing.T) {
	result := contracttest.Run(t, "unread-v1", "unread-v1.json", func(t *testing.T, c contracttest.Case) {
		var in unreadtest.Input
		var want unreadtest.Expect
		c.DecodeInput(t, &in)
		c.DecodeExpect(t, &want)
		mailboxes, memberships, err := in.Rows()
		if err != nil {
			t.Fatalf("[%s] %v", c.ID, err)
		}
		counts := unread.Counts(mailboxes, memberships)
		if got := unreadtest.CountMap(counts); !unreadtest.SameCounts(got, want.Unread) {
			t.Fatalf("[%s] unread = %v, want %v", c.ID, got, want.Unread)
		}
		if want.Conversations == nil {
			t.Fatalf("[%s] expect lists no conversations", c.ID)
		}
		if got := unreadtest.ConversationMap(counts); !unreadtest.SameCounts(got, want.Conversations) {
			t.Fatalf("[%s] conversations = %v, want %v", c.ID, got, want.Conversations)
		}
		if badge := unread.Badge(counts); badge != want.Badge {
			t.Fatalf("[%s] badge = %d, want %d", c.ID, badge, want.Badge)
		}
	})
	if result.Ran == 0 || result.Skipped != 0 {
		t.Fatalf("ran %d, skipped %d", result.Ran, result.Skipped)
	}
}

// A Direct account's rule holds are app-only state (the device's own rule engine); the Node has none, so there is
// nothing here to check them against. The file still has to load.
func TestVectorUnreadDirectRuleHold(t *testing.T) {
	vectors, err := contracttest.Load("unread-v1", "direct-rule-hold.json")
	if err != nil {
		t.Fatal(err)
	}
	t.Skipf("%s: %d app-only case(s); the Node has no rule holds (a Node account's rules run on the Node)", vectors.Location, len(vectors.Cases))
}

func TestCountsTowardUnreadLeavesOutOnlyBulkMovesUnderWay(t *testing.T) {
	for _, test := range []struct {
		move unread.Move
		want bool
	}{
		{unread.Move{Source: unread.BulkMoveSource, State: "pending"}, false},
		{unread.Move{Source: unread.BulkMoveSource, State: "running"}, false},
		{unread.Move{Source: unread.BulkMoveSource, State: "done"}, true},
		{unread.Move{Source: unread.BulkMoveSource, State: "failed"}, true},
		{unread.Move{Source: "rules", State: "pending"}, true},
		{unread.Move{Source: "snooze", State: "running"}, true},
	} {
		if got := unread.CountsTowardUnread(unread.Membership{MessageID: "m", Mailbox: "INBOX", Epoch: 1, Moves: []unread.Move{test.move}}); got != test.want {
			t.Errorf("%+v counts = %v, want %v", test.move, got, test.want)
		}
	}
}
