package mirror

import (
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

// messageReads counts the whole-message reads the scripted Node served.
func (s *scenario) messageReads() int {
	return s.count("POST /v1/mail/messages/read") + s.count("GET /v1/mail/messages")
}

// MR-P1: a removal that names its message is answered by re-coordinating that one message. It used to name none,
// and the device audited every message it had linked: one coordinates read per batch of the whole account.
func TestANamedRemovalReCoordinatesOnlyItsMessage(t *testing.T) {
	// Two coordinates to a read: an audit of the six linked messages would take three reads.
	limits := DefaultLimits()
	limits.CoordinateBatch = 2
	s := newScenario(t, scenarioOptions{limits: &limits})
	s.flipToNode(0)
	for _, id := range []string{"m1", "m2", "m3", "m4", "m5"} {
		s.add(id, nil, mb("INBOX", 7, uint32(len(id))+uint32(id[1]-'0')))
	}
	s.add("m6", nil, mb("INBOX", 7, 60), mb("Archive", 9, 6))
	s.pass()
	eq(t, s.messageCount(), 6, "messages")
	kept := s.mustLinked(0, "m6")
	before := len(s.node.Requests())

	// m1 leaves its only mailbox; m6 leaves INBOX and stays in Archive.
	s.node.RemoveMembershipNamed("m1", "INBOX")
	s.node.RemoveMembershipNamed("m6", "INBOX")
	result := s.pass()

	eq(t, result.Removed, 1, "removed")
	eq(t, s.linked(0, "m1"), "", "m1")
	sameList(t, s.memberships(kept), []string{"Archive|9|6"}, "m6 keeps the mailbox it is still in")
	eq(t, s.mustBootstrap(0).ReconcileState, "none", "no audit of the account")
	// One coordinates read, for the two messages the removals name.
	var coordinates []string
	for _, request := range s.node.Requests()[before:] {
		if strings.Contains(request, "coordinates") {
			coordinates = append(coordinates, request)
		}
	}
	eq(t, len(coordinates), 1, "coordinates reads")
}

// A removal that names no message, as a Node's older change rows do, still asks for the account's audit.
func TestAnUnnamedRemovalStillAuditsTheAccount(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", nil, mb("INBOX", 7, 1))
	s.add("m2", nil, mb("INBOX", 7, 2))
	s.pass()

	s.node.RemoveMembership("m1", "INBOX")
	result := s.pass()

	eq(t, result.Removed, 1, "removed")
	eq(t, s.linked(0, "m1"), "", "m1")
	if s.linked(0, "m2") == "" {
		t.Fatal("the audit removed a message that is still in its mailbox")
	}
}

// MR-P3: an upsert that says it changed flags alone is answered from the message's coordinates. The device used to
// read the whole message again for every flag change.
func TestAFlagsOnlyChangeReadsCoordinatesNotTheMessage(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", nil, mb("INBOX", 7, 1))
	s.add("m2", nil, mb("INBOX", 7, 2))
	s.pass()
	m1, m2 := s.mustLinked(0, "m1"), s.mustLinked(0, "m2")
	if s.seen(m1) || s.seen(m2) {
		t.Fatal("the messages arrived read")
	}
	reads := s.messageReads()

	s.node.SetFlags("m1", "INBOX", "seen")
	s.node.SetFlags("m2", "INBOX", "seen")
	s.pass()

	if !s.seen(m1) || !s.seen(m2) {
		t.Fatalf("seen after the flag change: m1 %t, m2 %t", s.seen(m1), s.seen(m2))
	}
	eq(t, s.messageReads(), reads, "whole-message reads")
	eq(t, s.messageCount(), 2, "messages")
}

// A flag change of a message the device has not linked has nothing to set flags on: the message is read whole.
func TestAFlagsOnlyChangeOfAnUnlinkedMessageReadsItWhole(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", nil, mb("INBOX", 7, 1))
	s.pass()
	// m2 exists on the Node and never reached the device: its only change is a flag change.
	s.node.AddMessage(nodetest.MessageSpec{ID: "m2", Memberships: []nodetest.Membership{mb("INBOX", 7, 2)}, Unpublished: true})
	s.node.SetFlags("m2", "INBOX", "seen")

	s.pass()

	linked := s.mustLinked(0, "m2")
	if !s.seen(linked) {
		t.Fatal("m2 was mirrored without its flag")
	}
	eq(t, s.messageCount(), 2, "messages")
}

// A flag change and a content change of one message in the same page: the message is read whole, once.
func TestAFlagsOnlyChangeBesideAContentChangeReadsTheMessage(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", nil, mb("INBOX", 7, 1))
	s.pass()
	m1 := s.mustLinked(0, "m1")
	reads := s.messageReads()

	s.node.SetFlags("m1", "INBOX", "seen")
	s.node.Touch("m1")
	s.pass()

	if !s.seen(m1) {
		t.Fatal("m1 is not seen")
	}
	eq(t, s.messageReads(), reads+1, "whole-message reads")
}
