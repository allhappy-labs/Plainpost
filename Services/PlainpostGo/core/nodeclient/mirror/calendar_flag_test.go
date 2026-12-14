package mirror

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

// An invitation carried by an inline text/calendar leaf (Outlook's) lists no attachment: only the Node's delta mark
// (hasCalendarPart, for a client that asked with calendarFlags once a capability read listed
// mail_deltas_calendar.v1) names it as new calendar mail.
func TestCalendarMailNamesAnInlineInvitationTheNodeMarked(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetDeltaCalendar(true)
	s.add("old", rfc("<old@example.test>"), mb("INBOX", 7, 1))
	s.pass()
	// The loop's long-poll probe reads the capabilities once per session; the pass then asks for the marks.
	if _, err := s.mirror.SupportsChangeWait(s.ctx); err != nil {
		t.Fatal(err)
	}
	s.addSpec(nodetest.MessageSpec{ID: "inline", RFCMessageID: rfc("<inline@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 2)}, CalendarPart: true})
	s.add("plain", rfc("<plain@example.test>"), mb("INBOX", 7, 3))
	got := s.pass().CalendarMail
	if want := (CalendarMail{AccountID: s.accounts[0], MessageID: s.mustLinked(0, "inline")}); len(got) != 1 || got[0] != want {
		t.Fatalf("calendar mail %+v, want %+v", got, want)
	}
	if s.node.CalendarFlagRequests() == 0 {
		t.Fatal("the pass never asked for calendar flags")
	}
	// The flag on a re-commit (read elsewhere) is not new mail.
	s.node.SetMemberships("inline", []nodetest.Membership{mb("INBOX", 7, 2, "seen")}, true)
	if result := s.pass(); result.Committed == 0 || len(result.CalendarMail) != 0 {
		t.Fatalf("re-commit %+v", result)
	}
}

// An older Node (no mail_deltas_calendar.v1) is never sent calendarFlags: its attachment list still names an .ics
// invitation, and an inline one waits for its card to be opened.
func TestCalendarMailFromAnOlderNodeFallsBackToAttachments(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetDeltaWait(true)
	s.add("old", rfc("<old@example.test>"), mb("INBOX", 7, 1))
	s.pass()
	if _, err := s.mirror.SupportsChangeWait(s.ctx); err != nil {
		t.Fatal(err)
	}
	s.addSpec(nodetest.MessageSpec{ID: "inline", RFCMessageID: rfc("<inline@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 2)}, CalendarPart: true})
	s.addSpec(nodetest.MessageSpec{ID: "ics", RFCMessageID: rfc("<ics@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 3)},
		Attachments: []nodetest.StoredAttachment{aAttachment("a-ics", "BEGIN:VCALENDAR", "15", "attachment", "invite.ics", "text/calendar")}})
	got := s.pass().CalendarMail
	if want := (CalendarMail{AccountID: s.accounts[0], MessageID: s.mustLinked(0, "ics")}); len(got) != 1 || got[0] != want {
		t.Fatalf("calendar mail %+v, want %+v", got, want)
	}
	if n := s.node.CalendarFlagRequests(); n != 0 {
		t.Fatalf("an older Node was asked for calendar flags %d times", n)
	}
}

// A Node that lists the capability but refuses the member is broken: the read fails and is not asked again without
// the member (the capability check replaced that retry, the version handshake). The cursor stays, so nothing is lost.
func TestCalendarFlagsRefusedFailTheReadWithoutARetry(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetFeatures(nodetest.FeatureMailDeltasCalendar)
	s.add("old", rfc("<old@example.test>"), mb("INBOX", 7, 1))
	s.pass()
	if _, err := s.mirror.SupportsChangeWait(s.ctx); err != nil {
		t.Fatal(err)
	}
	before := s.mustCursor()
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	if _, err := s.mirror.Pass(s.ctx); !IsProblem(err, ProblemInvalidRequest) {
		t.Fatalf("pass error %v, want the Node's invalid_request", err)
	}
	if n := s.node.CalendarFlagRequests(); n != 1 || s.linked(0, "m2") != "" {
		t.Fatalf("calendar flag requests %d, m2 %q: want one refused read and nothing read without the member", n, s.linked(0, "m2"))
	}
	eq(t, s.mustCursor(), before, "cursor")
}

// The loop's own capability read turns the marks on: an inline invitation reaches Committed.
func TestLoopCommittedCarriesAnInlineInvitation(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetDeltaWait(true)
	s.node.SetDeltaCalendar(true)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	var mu sync.Mutex
	var mail []CalendarMail
	commits := 0
	loop := s.newLoop(loopOptions{changeWait: ChangeWaitMilliseconds * time.Millisecond,
		committed: func(_ string, _ []string, list []CalendarMail) {
			mu.Lock()
			defer mu.Unlock()
			commits++
			mail = append(mail, list...)
		}})
	loop.Start(context.Background())
	defer loop.Stop()
	waitUntil(t, func() bool { mu.Lock(); defer mu.Unlock(); return commits >= 1 })
	waitUntil(t, func() bool { return s.node.HeldDeltaReads() == 1 })
	s.addSpec(nodetest.MessageSpec{ID: "inline", RFCMessageID: rfc("<inline@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 2)}, CalendarPart: true})
	waitUntil(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(mail) > 0 })
	mu.Lock()
	defer mu.Unlock()
	if len(mail) != 1 || mail[0] != (CalendarMail{AccountID: s.accounts[0], MessageID: s.mustLinked(0, "inline")}) {
		t.Fatalf("calendar mail %+v", mail)
	}
}
