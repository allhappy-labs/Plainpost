package mirror

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
)

// A pass names the new mail it committed that carries a calendar part (decision 9's trigger for Node-backed accounts,
// P7-n1 risk c): a delta's fresh arrival with a text/calendar or application/ics attachment, by its own account. Mail
// without one, a bootstrap's old mail, and a re-commit (a flag change) of a message the store holds are never named.
func TestCalendarMailNamesOnlyNewMailWithCalendarParts(t *testing.T) {
	s := newScenario(t, scenarioOptions{accounts: 2})
	s.flipToNode(0)
	s.flipToNode(1)
	invite := func(id string) []nodetest.StoredAttachment {
		return []nodetest.StoredAttachment{aAttachment(id, "BEGIN:VCALENDAR", "15", "attachment", "invite.ics", "text/calendar; method=REQUEST")}
	}
	// Old calendar mail in the bootstrap: not new mail.
	s.addSpec(nodetest.MessageSpec{ID: "old", RFCMessageID: rfc("<old@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 1)},
		Attachments: invite("a-old")})
	if got := s.pass().CalendarMail; len(got) != 0 {
		t.Fatalf("bootstrap named %v", got)
	}

	// New mail: one invitation on each account (application/ics too), a plain message and a PDF on account 0.
	s.addSpec(nodetest.MessageSpec{ID: "invite", RFCMessageID: rfc("<invite@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 2)},
		Attachments: invite("a-invite")})
	s.add("plain", rfc("<plain@example.test>"), mb("INBOX", 7, 3))
	s.addSpec(nodetest.MessageSpec{ID: "pdf", RFCMessageID: rfc("<pdf@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 4)},
		Attachments: []nodetest.StoredAttachment{aAttachment("a-pdf", "%PDF", "4", "attachment", "a.pdf", "application/pdf")}})
	s.addSpec(nodetest.MessageSpec{ID: "gm2.ns.ics", Logical: logicalOf(1), RFCMessageID: rfc("<ics@example.test>"),
		Memberships: []nodetest.Membership{mb("Calendar", 7, 5)},
		Attachments: []nodetest.StoredAttachment{aAttachment("a-ics", "BEGIN:VCALENDAR", "15", "attachment", "invite.ics", " Application/ICS ")}})
	got := s.pass().CalendarMail
	want := []CalendarMail{{AccountID: s.accounts[0], MessageID: s.mustLinked(0, "invite")}, {AccountID: s.accounts[1], MessageID: s.mustLinked(1, "gm2.ns.ics")}}
	if len(got) != len(want) || !containsAll(got, want) {
		t.Fatalf("calendar mail %+v, want %+v", got, want)
	}

	// The invitation read on another client: a re-commit, not new mail. A pass with nothing new names nothing.
	s.node.SetMemberships("invite", []nodetest.Membership{mb("INBOX", 7, 2, "seen")}, true)
	if result := s.pass(); result.Committed == 0 || len(result.CalendarMail) != 0 {
		t.Fatalf("re-commit %+v", result)
	}
	if got := s.pass().CalendarMail; len(got) != 0 {
		t.Fatalf("idle pass named %v", got)
	}
}

func containsAll(got, want []CalendarMail) bool {
	for _, w := range want {
		found := false
		for _, g := range got {
			found = found || g == w
		}
		if !found {
			return false
		}
	}
	return true
}

// The loop hands each committing pass's calendar mail to Committed (the core's NodeMirrorCommitted and the Node
// calendar's MailArrived): none for the bootstrap or for plain mail, the invitation once it arrives.
func TestLoopCommittedCarriesTheCalendarMail(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetDeltaWait(true)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	var mu sync.Mutex
	var commits [][]CalendarMail
	loop := s.newLoop(loopOptions{changeWait: ChangeWaitMilliseconds * time.Millisecond,
		committed: func(_ string, _ []string, mail []CalendarMail) {
			mu.Lock()
			defer mu.Unlock()
			commits = append(commits, mail)
		}})
	loop.Start(context.Background())
	defer loop.Stop()
	calendarCommits := func() (all int, mail []CalendarMail) {
		mu.Lock()
		defer mu.Unlock()
		for _, list := range commits {
			mail = append(mail, list...)
		}
		return len(commits), mail
	}
	waitUntil(t, func() bool { n, _ := calendarCommits(); return n >= 1 })
	waitUntil(t, func() bool { return s.node.HeldDeltaReads() == 1 })
	s.add("plain", rfc("<plain@example.test>"), mb("INBOX", 7, 2))
	waitUntil(t, func() bool { return s.linked(0, "plain") != "" })
	s.addSpec(nodetest.MessageSpec{ID: "invite", RFCMessageID: rfc("<invite@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 3)},
		Attachments: []nodetest.StoredAttachment{aAttachment("a-invite", "BEGIN:VCALENDAR", "15", "attachment", "invite.ics", "text/calendar")}})
	waitUntil(t, func() bool { _, mail := calendarCommits(); return len(mail) > 0 })
	_, mail := calendarCommits()
	if len(mail) != 1 || mail[0] != (CalendarMail{AccountID: s.accounts[0], MessageID: s.mustLinked(0, "invite")}) {
		t.Fatalf("calendar mail %+v", mail)
	}
}

func TestCalendarMailSurvivesAPartiallyFailedPass(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 1})
	s.flipToNode(0)
	s.pass()
	s.addSpec(nodetest.MessageSpec{ID: "invite", RFCMessageID: rfc("<invite@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 1)}, Attachments: []nodetest.StoredAttachment{aAttachment("a-invite", "BEGIN:VCALENDAR", "15", "attachment", "invite.ics", "text/calendar")}})
	s.add("z-fails", rfc("<fails@example.test>"), mb("INBOX", 7, 2))
	path, _ := mailmode.MailMessagePath(logicalKey(nodetest.AccountA), "z-fails")
	s.node.FailRoute(path, nodetest.ProblemAnswer(ProblemUnavailable, ""), 10)
	result, err := s.mirror.Pass(s.ctx)
	if err == nil {
		t.Fatal("expected the later message read to fail")
	}
	id := s.mustLinked(0, "invite")
	if len(result.CalendarMail) != 1 || result.CalendarMail[0] != (CalendarMail{AccountID: s.accounts[0], MessageID: id}) {
		t.Fatalf("committed calendar mail lost on error: %+v", result)
	}
	s.node.StopFailing(path)
	if got := s.pass().CalendarMail; len(got) != 0 {
		t.Fatalf("retry re-announced calendar mail: %v", got)
	}
}

func TestLoopCommittedCarriesCalendarMailFromAPartiallyFailedPass(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 1})
	s.flipToNode(0)
	s.pass()
	s.addSpec(nodetest.MessageSpec{ID: "invite", RFCMessageID: rfc("<invite@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 1)}, Attachments: []nodetest.StoredAttachment{aAttachment("a-invite", "BEGIN:VCALENDAR", "15", "attachment", "invite.ics", "text/calendar")}})
	s.add("z-fails", rfc("<fails@example.test>"), mb("INBOX", 7, 2))
	path, _ := mailmode.MailMessagePath(logicalKey(nodetest.AccountA), "z-fails")
	s.node.FailRoute(path, nodetest.ProblemAnswer(ProblemUnavailable, ""), 10)
	var got []CalendarMail
	loop := s.newLoop(loopOptions{pageSize: 1, committed: func(_ string, _ []string, mail []CalendarMail) { got = append(got, mail...) }})
	if outcome := loop.cycle(s.ctx, false); outcome != OutcomeFailed {
		t.Fatalf("outcome %v, want failure", outcome)
	}
	if len(got) != 1 || got[0] != (CalendarMail{AccountID: s.accounts[0], MessageID: s.mustLinked(0, "invite")}) {
		t.Fatalf("commit hook lost mail on error: %+v", got)
	}
}
