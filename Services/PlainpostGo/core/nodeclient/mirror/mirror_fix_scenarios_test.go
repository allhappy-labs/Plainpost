package mirror

// Ports of Tests/PlainpostNodeMailModeTests/NodeMailMirrorTests.swift, "Fix round 1" through "Fix round 3".

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func bAttachment(id, size, bytes, disposition, mime, filename string) nodetest.StoredAttachment {
	return nodetest.StoredAttachment{
		Metadata: nodetest.Attachment{Disposition: disposition, Filename: filename, ID: capability(id), MIME: mime, Size: size},
		Bytes:    []byte(bytes),
	}
}

// MARK: - Fix round 1

func TestSnapshotOfExactlyOnePageEndsOnTheEmptyCursorWithoutRefetching(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 2})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))

	result := s.pass()

	eq(t, result.HasMore, false, "hasMore")
	eq(t, s.count("POST /v1/mail/snapshot"), 1, "snapshot requests")
	eq(t, s.mustBootstrap(0).Complete, true, "complete")
	s.pass()
	eq(t, s.count("POST /v1/mail/snapshot"), 1, "a complete bootstrap is never refetched")
}

func TestSnapshotOfAnExactMultipleOfThePageSizeCompletes(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 2})
	s.flipToNode(0)
	for index, id := range []string{"m1", "m2", "m3", "m4"} {
		s.add(id, rfc("<"+id+"@example.test>"), mb("INBOX", 7, uint32(index+1)))
	}
	result := s.pass()
	eq(t, result.HasMore, false, "hasMore")
	eq(t, result.Complete, true, "complete")
	eq(t, s.count("POST /v1/mail/snapshot"), 2, "snapshot requests")
	eq(t, s.messageCount(), 4, "messages")
}

func TestByteTrimmedSnapshotPagesDoNotEndTheBootstrapEarly(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 3})
	s.flipToNode(0)
	for index, id := range []string{"m1", "m2", "m3"} {
		s.addSpec(nodetest.MessageSpec{ID: id, RFCMessageID: rfc("<" + id + "@example.test>"),
			Memberships: []nodetest.Membership{mb("INBOX", 7, uint32(index+1))}, Text: strings.Repeat("x", 10)})
	}
	s.node.SetSnapshotByteBudget(intPtr(15))

	s.pass()

	eq(t, s.count("POST /v1/mail/snapshot"), 3, "snapshot requests")
	eq(t, s.messageCount(), 3, "messages")
	eq(t, s.mustBootstrap(0).Complete, true, "complete")
}

func TestFallbackAccountIsNeverWrittenAndItsHydrationPauses(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.addSpec(nodetest.MessageSpec{ID: "m1", RFCMessageID: rfc("<m1@example.test>"),
		Memberships: []nodetest.Membership{mb("INBOX", 7, 1)}, OmitBodiesInPages: true})
	s.pass()
	s.setMode(0, "fallback")
	s.node.ClearRequests()
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))

	result := s.pass()
	hydrated := s.hydrate(5)

	eq(t, result.Committed, 0, "committed")
	eq(t, hydrated, 0, "hydrated")
	sameList(t, s.node.Requests(), nil, "no Node request for an account in fallback")
	eq(t, s.linked(0, "m2"), "", "m2 link")
	eq(t, len(s.pendingHydration(0, 5)), 1, "pending hydration")

	loop := s.newLoop(loopOptions{})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return loopOutcome(loop) == OutcomeIdle })
	loop.Stop()
}

func TestFlipToFallbackMidPageStopsTheWrites(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.pass()
	cursor := s.mustCursor()
	// Direct sync archives m1 during fallback; the Node still lists it in INBOX.
	s.node.Touch("m1")
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	gate := s.node.Hold("/v1/mail/mirror/coordinates")
	_, done := s.passAsync()
	waitGate(t, gate)
	s.setMode(0, "fallback")
	m1 := s.mustLinked(0, "m1")
	s.exec(`UPDATE mailbox_messages SET mailbox_path = 'Archive' WHERE message_id = ?`, m1)
	gate.Release()

	scopeChanged(t, receive(t, done))
	sameList(t, s.memberships(m1), []string{"Archive|7|1"}, "the mirror never puts back what direct sync archived")
	eq(t, s.linked(0, "m2"), "", "m2 link")
	eq(t, s.mustCursor(), cursor, "cursor")
}

func TestSeedWhileDirectThenFlipBootstrapsOnTheFirstPass(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))

	s.seed(0)
	seeded := s.mustCursor()
	eq(t, s.mustBootstrap(0).Complete, false, "complete after seeding")
	eq(t, s.messageCount(), 0, "seeding writes no mail")
	s.flipToNode(0)
	// m2 is published after the snapshot's last page: only the replay from the seeded cursor delivers it.
	var added atomic.Int32
	s.node.OnAfterSnapshot(func(_ identity.LogicalMailboxID, next string) {
		if next != "" || !added.CompareAndSwap(0, 1) {
			return
		}
		s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	})

	result := s.pass()

	eq(t, result.Bootstrapped, true, "bootstrapped")
	s.mustLinked(0, "m1")
	s.mustLinked(0, "m2")
	eq(t, s.served("m2"), 0, "m2 served by a snapshot")
	if s.mustCursor().DeltaCursor == seeded.DeltaCursor {
		t.Fatal("the replay advanced from the seeded cursor")
	}
}

func TestRemovalBeforeAStaleCursorStillLandsAfterTheReset(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 1, limits: limitsWith(func(l *Limits) { l.MaximumPagesPerPass = 2 })})
	s.flipToNode(0)
	for index, id := range []string{"a1", "a2", "a3"} {
		s.add(id, rfc("<"+id+"@example.test>"), mb("INBOX", 7, uint32(index+1)))
	}
	s.add("z1", rfc("<z1@example.test>"), mb("Archive", 7, 9), mb("INBOX", 7, 4))
	for range 4 {
		s.pass()
	}
	z1 := s.mustLinked(0, "z1")
	sameList(t, s.memberships(z1), []string{"Archive|7|9", "INBOX|7|4"}, "z1 memberships")

	// Delta page 1 carries the removal; page 2 is stale.
	s.node.RemoveMembership("z1", "INBOX")
	s.node.Touch("a1")
	s.node.FailDeltaWithStaleCursorOnContinuedRequest(2)
	s.pass()

	// The re-snapshot has not reached z1 yet, but the audit survived the reset.
	eq(t, s.mustBootstrap(0).Complete, false, "complete")
	sameList(t, s.memberships(z1), []string{"Archive|7|9"}, "z1 memberships after the reset")
}

func TestMessageRemovedInTheUndeliveredWindowIsSweptAfterTheReBootstrap(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	s.pass()
	m2 := s.mustLinked(0, "m2")
	// m2 loses its last membership, but the cursor goes stale before the change is delivered.
	s.node.RemoveMembership("m2", "INBOX")
	s.node.FailNextDeltaWithStaleCursor()

	result := s.pass()

	eq(t, result.Removed, 1, "removed")
	eq(t, s.linked(0, "m2"), "", "m2 link")
	eq(t, s.deleted(m2), true, "m2 deleted")
	s.mustLinked(0, "m1")
	eq(t, s.mustBootstrap(0).SweepPending, false, "sweepPending")
}

func TestSweepKeepsALinkTheFreshSnapshotListedButCouldNotCommit(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	s.pass()
	// m2 still exists, but its coordinates are omitted during the re-snapshot.
	s.node.HideCoordinates("m2", true)
	s.node.FailNextDeltaWithStaleCursor()

	result := s.pass()

	eq(t, result.Removed, 0, "removed")
	s.mustLinked(0, "m2")
	eq(t, s.mustBootstrap(0).SweepPending, false, "sweepPending")
}

func TestOneAccountsRepeatedStaleSnapshotDoesNotStopTheOthersOrTheDeltas(t *testing.T) {
	s := newScenario(t, scenarioOptions{accounts: 2, pageSize: 1})
	s.flipToNode(0)
	s.flipToNode(1)
	s.add("a1", rfc("<a1@example.test>"), mb("INBOX", 7, 1))
	s.add("a2", rfc("<a2@example.test>"), mb("INBOX", 7, 2))
	s.addOn(1, "b1", rfc("<b1@example.test>"), mb("INBOX", 3, 1))
	s.addOn(1, "b2", rfc("<b2@example.test>"), mb("INBOX", 3, 2))
	s.node.FailSnapshotsWithStaleCursor(nodetest.AccountB, 2)
	// After B's second stale answer, a B message arrives that no snapshot page serves: only the deltas of this same
	// pass can deliver it.
	s.node.OnStaleSnapshot(func(logical identity.LogicalMailboxID, remaining int) {
		if logical != nodetest.AccountB || remaining != 0 {
			return
		}
		s.addOn(1, "b0", rfc("<b0@example.test>"), mb("INBOX", 3, 5))
	})

	result := s.pass()

	eq(t, s.mustBootstrap(0).Complete, true, "A complete")
	eq(t, s.mustBootstrap(1).Complete, false, "B complete")
	if s.linked(1, "b0") == "" {
		t.Fatal("deltas still ran")
	}
	eq(t, s.served("b0"), 0, "b0 served by a snapshot")
	if !s.anyRequest(func(r string) bool { return strings.HasPrefix(r, "GET /v1/mail/messages/") }) {
		t.Fatal("b0 came through a delta upsert")
	}
	eq(t, result.Complete, false, "complete")
}

func TestAnAuditIDThatKeepsConflictingIsRetriedSlowlyNotEveryPass(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("Archive", 7, 9), mb("INBOX", 7, 1))
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	s.pass()
	s.node.SetConflicting("m2")
	s.node.RemoveMembership("m1", "INBOX")

	s.pass()

	eq(t, s.mustBootstrap(0).ReconcileState, "none", "reconcileState")
	m1 := s.mustLinked(0, "m1")
	sameList(t, s.memberships(m1), []string{"Archive|7|9"}, "m1 memberships")
	s.node.ClearRequests()
	s.pass()
	eq(t, s.count("POST /v1/mail/mirror/coordinates"), 0, "no retry before its time")

	// The conflict clears and m2 was removed meanwhile; the retry lands after an hour.
	s.node.SetConflicting()
	s.node.SetMemberships("m2", nil, false)
	s.clock.Advance(3601 * time.Second)
	s.pass()
	eq(t, s.linked(0, "m2"), "", "m2 link")
}

func TestAConflictingUpsertIsSkippedWithoutWedgingTheDeltas(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.pass()
	cursor := s.mustCursor()
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	s.node.FailRoute("/v1/mail/messages/", nodetest.ProblemAnswer(nodetest.ProblemConflict, ""), 1)

	result := s.pass()

	eq(t, result.Skipped, 1, "skipped")
	s.mustLinked(0, "m2")
	if s.mustCursor().DeltaCursor == cursor.DeltaCursor {
		t.Fatal("the delta cursor did not move")
	}
}

func TestFailedHydrationWaitsForItsBackoffAndAttachmentCountIsCapped(t *testing.T) {
	s := newScenario(t, scenarioOptions{limits: limitsWith(func(l *Limits) { l.AttachmentCount = 2 })})
	s.flipToNode(0)
	var attachments []nodetest.StoredAttachment
	for _, id := range []string{"a1", "a2", "a3"} {
		attachments = append(attachments, bAttachment(id, "1", "x", "attachment", "text/plain", id+".txt"))
	}
	s.addSpec(nodetest.MessageSpec{ID: "m1", RFCMessageID: rfc("<m1@example.test>"),
		Memberships: []nodetest.Membership{mb("INBOX", 7, 1)}, Attachments: attachments})
	s.pass()
	s.node.FailRoute("/v1/mail/messages/", nodetest.ProblemAnswer(nodetest.ProblemInvalidRequest, ""), 1)
	eq(t, s.hydrate(5), 0, "failed")
	s.node.ClearRequests()
	eq(t, s.hydrate(5), 0, "early")
	sameList(t, s.node.Requests(), nil, "a failed message is not refetched before its backoff")

	s.clock.Advance(61 * time.Second)
	eq(t, s.hydrate(5), 1, "retried")
	messageID := s.mustLinked(0, "m1")
	filenames, _ := s.attachments(messageID)
	sameList(t, filenames, []string{"a1.txt", "a2.txt"}, "attachments")
	if s.anyRequest(func(r string) bool { return strings.HasSuffix(r, "/"+capability("a3")) }) {
		t.Fatal("a3 was downloaded")
	}
}

// MARK: - Fix round 2

func TestContinuedSnapshotAfterTheAccountHeadMovedRestartsAndCompletes(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 1})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	s.node.OnSnapshot(func(call int) {
		if call == 2 {
			s.node.SetMemberships("m1", []nodetest.Membership{mb("INBOX", 7, 1, "seen")}, false)
		}
	})

	s.pass()

	eq(t, s.count("POST /v1/mail/snapshot"), 4, "page, stale, restart, last page")
	eq(t, s.mustBootstrap(0).Complete, true, "complete")
	eq(t, s.seen(s.mustLinked(0, "m1")), true, "m1 seen")
}

func TestALoneOversizedMessageIsServedWithoutBodiesAndHydratedLater(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetSnapshotByteBudget(intPtr(10))
	s.addSpec(nodetest.MessageSpec{ID: "big", RFCMessageID: rfc("<big@example.test>"),
		Memberships: []nodetest.Membership{mb("INBOX", 7, 1)}, Text: strings.Repeat("y", 40)})
	s.pass()
	big := s.mustLinked(0, "big")
	eq(t, s.body(big), "", "body before hydration")
	eq(t, s.hydrate(5), 1, "hydrated")
	eq(t, s.body(big), strings.Repeat("y", 40), "body")
}

func TestSnapshotConflictSkipsTheAccountRetriesSlowlyAndKeepsTheOthersAndTheDeltas(t *testing.T) {
	s := newScenario(t, scenarioOptions{accounts: 2})
	s.flipToNode(0)
	s.flipToNode(1)
	s.add("a1", rfc("<a1@example.test>"), mb("INBOX", 7, 1))
	s.addOn(1, "b1", rfc("<b1@example.test>"), mb("INBOX", 3, 1))
	s.node.MakeUnfittable("b1", true)
	// A change only this pass's deltas deliver.
	s.node.OnAfterSnapshot(func(logical identity.LogicalMailboxID, next string) {
		if logical != nodetest.AccountA || next != "" {
			return
		}
		s.add("a2", rfc("<a2@example.test>"), mb("INBOX", 7, 2))
	})

	result := s.pass()

	if result.Skipped < 1 {
		t.Fatalf("skipped %d, want ≥ 1", result.Skipped)
	}
	eq(t, s.mustBootstrap(0).Complete, true, "A complete")
	eq(t, s.mustBootstrap(1).Complete, false, "B complete")
	if s.linked(0, "a2") == "" {
		t.Fatal("deltas still ran")
	}
	s.node.OnAfterSnapshot(nil)

	s.node.ClearRequests()
	s.pass()
	eq(t, s.count("POST /v1/mail/snapshot"), 0, "the refused account waits for its retry")

	s.node.MakeUnfittable("b1", false)
	s.clock.Advance(3601 * time.Second)
	s.pass()
	eq(t, s.mustBootstrap(1).Complete, true, "B complete after the retry")
	s.mustLinked(1, "b1")
}

func TestReconnectOneAccountAtATimeStillMirrorsWhatChangedDuringFallback(t *testing.T) {
	s := newScenario(t, scenarioOptions{accounts: 2})
	s.flipToNode(0)
	s.flipToNode(1)
	s.add("a1", rfc("<a1@example.test>"), mb("INBOX", 7, 1))
	s.addOn(1, "b1", rfc("<b1@example.test>"), mb("INBOX", 3, 1))
	s.addOn(1, "b2", rfc("<b2@example.test>"), mb("INBOX", 3, 2))
	s.pass()
	b2 := s.mustLinked(1, "b2")

	s.setMode(0, "fallback")
	s.setMode(1, "fallback")
	// During fallback B gains b3 and loses b2 on the provider. Direct sync sees both: it commits b3 locally (and
	// notifies it once) and marks b2 deleted, as reconcileMailboxState does.
	s.addOn(1, "b3", rfc("<b3@example.test>"), mb("INBOX", 3, 3))
	s.node.RemoveMembership("b2", "INBOX")
	directB3 := s.commitDirect(1, rfc("<b3@example.test>"), "INBOX", 3, 3, true, nil)
	s.exec(`DELETE FROM mailbox_messages WHERE message_id = ?`, b2)
	s.exec(`UPDATE messages SET is_deleted = 1 WHERE id = ?`, b2)
	sameList(t, s.newMailEvents(1), []string{directB3}, "direct new-mail events")
	messageCount := s.messageCount()

	// A reconnects first; a pass moves the shared cursor past B's changes.
	s.setMode(0, "node")
	s.pass()
	eq(t, s.linked(1, "b3"), "", "b3 link while B is in fallback")
	s.setMode(1, "node")
	s.pass()

	eq(t, s.linked(1, "b3"), directB3, "linked to the direct row")
	eq(t, s.messageCount(), messageCount, "not duplicated")
	sameList(t, s.newMailEvents(1), []string{directB3}, "not re-notified")
	eq(t, s.linked(1, "b2"), "", "b2 link")
	eq(t, s.deleted(b2), true, "b2 deleted")
	eq(t, s.mustBootstrap(1).NeedsReseed, false, "needsReseed")

	s.node.Tombstone("b3")
	s.pass()
	eq(t, s.linked(1, "b3"), "", "b3 link after its tombstone")
}

func TestSweepKeepsALinkADeltaUpsertNamedEvenWhenItsCommitWasSkipped(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	s.pass()
	// m1 is briefly unaddressable, so the fresh snapshot after a stale cursor does not list it; it comes back right
	// after, but its delta upsert cannot be committed (its coordinates conflict).
	s.node.SetMemberships("m1", nil, false)
	s.node.FailNextDeltaWithStaleCursor()
	var restored atomic.Int32
	s.node.OnAfterSnapshot(func(_ identity.LogicalMailboxID, next string) {
		if next != "" || !restored.CompareAndSwap(0, 1) {
			return
		}
		s.node.SetMemberships("m1", []nodetest.Membership{mb("INBOX", 7, 1)}, true)
		s.node.SetConflicting("m1")
	})

	s.pass()

	if s.linked(0, "m1") == "" {
		t.Fatal("a message a delta upsert named still exists on the Node")
	}
	eq(t, s.mustBootstrap(0).SweepPending, false, "sweepPending")
}

func TestAFailedHydrationLinkStaysFailedOnAFlagChange(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.addSpec(nodetest.MessageSpec{ID: "m1", RFCMessageID: rfc("<m1@example.test>"),
		Memberships: []nodetest.Membership{mb("INBOX", 7, 1)}, OmitBodiesInPages: true})
	s.pass()
	s.node.FailRoute("/v1/mail/messages/", nodetest.ProblemAnswer(nodetest.ProblemInvalidRequest, ""), 1)
	s.hydrate(5)
	// A flag change re-commits the message from a page that omits its body.
	s.node.SetMemberships("m1", []nodetest.Membership{mb("INBOX", 7, 1, "seen")}, true)
	s.node.FailNextDeltaWithStaleCursor()
	s.pass()
	s.node.ClearRequests()
	eq(t, s.hydrate(5), 0, "early")
	sameList(t, s.node.Requests(), nil, "no re-download before the backoff")
}

// MARK: - Fix round 3

func TestFreshInboxMailDuringAReSnapshotAfterReconnectNotifies(t *testing.T) {
	s := newScenario(t, scenarioOptions{accounts: 2, pageSize: 1,
		limits: limitsWith(func(l *Limits) { l.MaximumPagesPerPass = 1 })})
	s.flipToNode(0)
	s.flipToNode(1)
	old := s.clock.Now().Add(-7200 * time.Second)
	for index, id := range []string{"b1", "b2", "b3"} {
		s.addSpec(nodetest.MessageSpec{ID: id, RFCMessageID: rfc("<" + id + "@example.test>"),
			Memberships: []nodetest.Membership{mb("INBOX", 3, uint32(index+1))}, Logical: logicalOf(1), ReceivedAt: old})
	}
	for range 4 {
		s.pass()
	}
	eq(t, s.mustBootstrap(1).Complete, true, "B complete")

	// B goes to fallback, a pass runs for A, and B comes back: a multi-pass re-snapshot starts.
	s.setMode(1, "fallback")
	s.pass()
	s.setMode(1, "node")
	s.pass()
	eq(t, s.mustBootstrap(1).Complete, false, "still re-snapshotting")

	// Fresh INBOX mail arrives mid-re-snapshot and comes through a delta.
	s.addOn(1, "b9", rfc("<b9@example.test>"), mb("INBOX", 3, 9))
	s.pass()

	b9 := s.mustLinked(1, "b9")
	eq(t, s.mustBootstrap(1).Complete, false, "B complete after the delta")
	sameList(t, s.newMailEvents(1), []string{b9}, "new-mail events")
}

func TestAMessageAlreadyPresentReListedByAReSnapshotDoesNotNotify(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	// Received just now, so only the store's guards keep them quiet: m1 is re-listed under its known key, m0 under a
	// new key (a new UIDVALIDITY), which leaves only the canonical-insert check.
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.add("m0", rfc("<m0@example.test>"), mb("INBOX", 7, 3))
	s.pass()
	eq(t, len(s.newMailEvents(0)), 0, "new-mail events after bootstrap")
	s.node.SetMemberships("m0", []nodetest.Membership{mb("INBOX", 8, 3)}, false)
	// A fresh message that the re-snapshot page (not a delta) carries.
	s.addSpec(nodetest.MessageSpec{ID: "m2", RFCMessageID: rfc("<m2@example.test>"),
		Memberships: []nodetest.Membership{mb("INBOX", 7, 2)}, Unpublished: true})

	s.seed(0)
	s.pass()

	if s.served("m1") < 2 {
		t.Fatal("m1 was not re-listed")
	}
	if s.served("m0") < 2 {
		t.Fatal("m0 was not re-listed")
	}
	m0 := s.mustLinked(0, "m0")
	sameList(t, s.memberships(m0), []string{"INBOX|8|3"}, "m0 memberships")
	if s.served("m2") == 0 {
		t.Fatal("m2 was not served by the re-snapshot")
	}
	m2 := s.mustLinked(0, "m2")
	sameList(t, s.newMailEvents(0), []string{m2}, "the re-listed m1 stays quiet; fresh m2 from the re-snapshot page notifies")
}

func TestFirstBootstrapNeverNotifiesEvenFreshMail(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.pass()
	eq(t, len(s.newMailEvents(0)), 0, "new-mail events")
}

// Swift NodeMailMirror.download: an attachment whose download states more bytes than the bounds left keeps only its
// metadata; the message's other attachments and its body are still hydrated.
func TestAnAttachmentLargerThanItsListingKeepsOnlyMetadataAndTheMessageHydrates(t *testing.T) {
	s := newScenario(t, scenarioOptions{limits: limitsWith(func(l *Limits) { l.AttachmentBytes = 10 })})
	s.flipToNode(0)
	attachments := []nodetest.StoredAttachment{
		bAttachment("big", "1", strings.Repeat("x", 20), "attachment", "text/plain", "big.txt"),
		bAttachment("small", "1", "y", "attachment", "text/plain", "small.txt"),
	}
	s.addSpec(nodetest.MessageSpec{ID: "m1", RFCMessageID: rfc("<m1@example.test>"),
		Memberships: []nodetest.Membership{mb("INBOX", 7, 1)}, Attachments: attachments})
	s.pass()
	eq(t, s.hydrate(5), 1, "hydrated")
	_, payloads := s.attachments(s.mustLinked(0, "m1"))
	sameList(t, payloads, []string{"y"}, "only the attachment within its bounds is downloaded")
}
