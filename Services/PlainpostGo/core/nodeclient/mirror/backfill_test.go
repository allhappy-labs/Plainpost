package mirror

import (
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// #105: Keep on this device raised on a windowed (iPhone) Node account fetches the older mail. The vectors
// (mirror-pass-v1 window-*) pin the requests; these cover what a vector can't script.

// addSeries adds count Node messages b000 (newest) … b<count-1>, an hour apart.
func addSeries(s *scenario, count int) []string {
	ids := make([]string, count)
	for index := range count {
		ids[index] = fmt.Sprintf("b%03d", index)
		s.addSpec(nodetest.MessageSpec{ID: ids[index], RFCMessageID: rfc("<" + ids[index] + "@example.test>"),
			Memberships: []nodetest.Membership{mb("INBOX", 7, uint32(count-index))},
			ReceivedAt:  scenarioStart.Add(-time.Duration(index) * time.Hour)})
	}
	return ids
}

// observeCommits rebuilds the scenario's mirror so it counts each Node message's commits.
func observeCommits(s *scenario) map[string]int {
	commits := map[string]int{}
	s.config.Observe = func(c Commit) { commits[c.NodeMessageID]++ }
	s.mirror = New(s.config)
	return commits
}

// untilCaughtUp runs passes until one neither stops at its page budget nor fails; it returns how many ran.
func (s *scenario) untilCaughtUp() int {
	s.t.Helper()
	for passes := 1; passes <= 20; passes++ {
		if !s.pass().HasMore {
			return passes
		}
	}
	s.t.Fatal("the mirror never caught up")
	return 0
}

func (s *scenario) backfillPosition(index int) *sqlite.NodeMirrorBackfill {
	s.t.Helper()
	position, err := s.db.NodeMirrorBackfill(s.ctx, s.accounts[index])
	if err != nil {
		s.t.Fatal(err)
	}
	return position
}

// The issue's numbers: 261 messages on the Node, a window of 100 raised to 500. The backfill reads on from the
// snapshot's stopping point, so every message is served and committed exactly once, and neither the delta cursor
// nor the account's bootstrap generation moves.
func TestARaisedWindowFetchesTheOlderMailOnce(t *testing.T) {
	s := newScenario(t, scenarioOptions{window: intPtr(100)})
	commits := observeCommits(s)
	ids := addSeries(s, 261)
	s.flipToNode(0)
	s.untilBootstrapped(0)
	eq(t, s.messageCount(), 100, "messages in the window")
	before, cursor := s.mustBootstrap(0), s.mustCursor()

	s.setWindow(intPtr(500))
	s.untilCaughtUp()

	eq(t, s.messageCount(), 261, "messages after the backfill")
	for _, id := range ids {
		if s.linked(0, id) == "" {
			t.Fatalf("%s isn't mirrored", id)
		}
		eq(t, s.served(id), 1, id+" served")
		eq(t, commits[id], 1, id+" commits")
	}
	// 100 in two pages of 50, then 161 in four.
	eq(t, s.count("POST /v1/mail/snapshot"), 6, "snapshot pages")
	after := s.mustBootstrap(0)
	eq(t, after.SnapshotGeneration, before.SnapshotGeneration, "bootstrap generation")
	eq(t, after.SweepPending, before.SweepPending, "sweep pending")
	eq(t, after.Complete, true, "bootstrap complete")
	eq(t, s.mustCursor().DeltaCursor, cursor.DeltaCursor, "delta cursor")
	eq(t, s.backfillPosition(0).Exhausted, true, "the Node has nothing older")

	// Nothing more to fetch: an idle pass reads only the deltas.
	s.node.ClearRequests()
	s.pass()
	eq(t, s.count("POST /v1/mail/snapshot"), 0, "idle snapshot pages")
}

// Changes on the Node between two pages of one backfill pass: the continuation goes stale (the scripted Node binds it
// to the account's head), the backfill reads from the newest again and skips what is held, and the deltas read after
// it apply the changes. A message deleted mid-backfill never appears, a held one marked seen is seen, and new mail
// arrives.
func TestChangesBetweenBackfillPagesAreApplied(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 2, window: intPtr(2)})
	commits := observeCommits(s)
	ids := addSeries(s, 12)
	s.flipToNode(0)
	s.untilBootstrapped(0)
	eq(t, s.messageCount(), 2, "messages in the window")

	s.setWindow(intPtr(20))
	changed := false
	s.node.OnAfterSnapshot(func(_ identity.LogicalMailboxID, _ string) {
		if changed {
			return
		}
		changed = true
		s.node.Tombstone(ids[9])
		s.node.SetMemberships(ids[0], []nodetest.Membership{mb("INBOX", 7, 12, "seen")}, true)
		s.addSpec(nodetest.MessageSpec{ID: "new", RFCMessageID: rfc("<new@example.test>"),
			Memberships: []nodetest.Membership{mb("INBOX", 7, 13)}, ReceivedAt: scenarioStart.Add(time.Minute)})
	})
	s.untilCaughtUp()

	eq(t, s.linked(0, ids[9]), "", "the deleted message")
	eq(t, s.messageCount(), 12, "messages: eleven of the series and the new one")
	for index, id := range ids {
		if index != 9 && s.linked(0, id) == "" {
			t.Fatalf("%s isn't mirrored", id)
		}
	}
	eq(t, s.seen(s.linked(0, ids[0])), true, "the held message marked seen")
	if s.linked(0, "new") == "" {
		t.Fatal("the new message isn't mirrored")
	}
	// The backfill never commits what the device holds again: the held message nothing changed is committed once.
	// (The one marked seen is committed again by its delta.)
	eq(t, commits[ids[1]], 1, ids[1]+" (held) commits")
	eq(t, s.mustBootstrap(0).Complete, true, "bootstrap complete")
}

// A bootstrap an earlier build finished has no backfill position: a raised window reads from the newest message and
// commits only what the device doesn't hold.
func TestAnEarlierBuildsFinishedBootstrapBackfillsFromTheNewest(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 2, window: intPtr(3)})
	commits := observeCommits(s)
	ids := addSeries(s, 8)
	s.flipToNode(0)
	s.untilBootstrapped(0)
	if err := s.db.SaveNodeMirrorBackfill(s.ctx, s.accounts[0], nil); err != nil {
		t.Fatal(err)
	}

	s.setWindow(intPtr(6))
	s.untilCaughtUp()

	eq(t, s.messageCount(), 6, "messages")
	for index, id := range ids {
		want := 0
		if index < 6 {
			want = 1
		}
		eq(t, commits[id], want, id+" commits")
	}
	position := s.backfillPosition(0)
	if position == nil || position.Exhausted || position.Cursor == "" {
		t.Fatalf("position %+v", position)
	}
}

// A re-seed (the account came back to node mode) snapshots again from the newest message under a new generation: the
// old position isn't used, and the new snapshot leaves its own.
func TestAReseedLeavesItsOwnBackfillPosition(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 2, window: intPtr(3)})
	addSeries(s, 8)
	s.flipToNode(0)
	s.untilBootstrapped(0)
	first := s.backfillPosition(0)

	s.seed(0)
	s.untilBootstrapped(0)

	row := s.mustBootstrap(0)
	position := s.backfillPosition(0)
	if position == nil || !position.Belongs(row) || position.SnapshotGeneration == first.SnapshotGeneration {
		t.Fatalf("position %+v after %+v, row %+v", position, first, row)
	}
	eq(t, s.messageCount(), 3, "messages")

	s.setWindow(intPtr(8))
	s.untilCaughtUp()
	eq(t, s.messageCount(), 8, "messages after the backfill")
}

// The Mac keeps every account whole: its bootstrap reads the whole history, and it keeps no backfill position.
func TestADeviceWithoutAWindowNeverBackfills(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 2})
	addSeries(s, 5)
	s.flipToNode(0)
	s.untilBootstrapped(0)
	eq(t, s.messageCount(), 5, "messages")
	if position := s.backfillPosition(0); position != nil {
		t.Fatalf("position %+v", position)
	}
	s.node.ClearRequests()
	s.pass()
	eq(t, s.count("POST /v1/mail/snapshot"), 0, "idle snapshot pages")
}
