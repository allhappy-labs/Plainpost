package mirror

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

// H4 + M2: A time-windowed Node mirror splits on arrival time (ReceivedAt), so a spam message with a 1970
// Date: header near the top of the mailbox never stops bootstrap early; and once bootstrap/backfill stops at
// the cutoff, subsequent passes make zero redundant snapshot requests until the user widens the time window.
func TestTimeWindowMirrorIgnoresBadSentDateAndDoesNotReReadCutoffPage(t *testing.T) {
	days := 30
	s := newScenario(t, scenarioOptions{})
	s.config.WindowDays = func(string) (int, bool) { return days, true }
	s.mirror = New(s.config)

	badSent := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	// Newest message arrived 1 day ago with a broken 1970 Date: header.
	s.addSpec(nodetest.MessageSpec{
		ID: "bad-date", RFCMessageID: rfc("<bad@example.test>"),
		Memberships: []nodetest.Membership{mb("INBOX", 7, 4)},
		ReceivedAt:  scenarioStart.Add(-24 * time.Hour),
		SentAt:      &badSent,
	})
	// Second message arrived 5 days ago (in window).
	inWindowSent := scenarioStart.Add(-5 * 24 * time.Hour)
	s.addSpec(nodetest.MessageSpec{
		ID: "in-window", RFCMessageID: rfc("<in@example.test>"),
		Memberships: []nodetest.Membership{mb("INBOX", 7, 3)},
		ReceivedAt:  inWindowSent,
		SentAt:      &inWindowSent,
	})
	// Third message arrived 60 days ago (outside 30d window, inside 90d window).
	sixtyDaysAgo := scenarioStart.Add(-60 * 24 * time.Hour)
	s.addSpec(nodetest.MessageSpec{
		ID: "sixty-days", RFCMessageID: rfc("<60d@example.test>"),
		Memberships: []nodetest.Membership{mb("INBOX", 7, 2)},
		ReceivedAt:  sixtyDaysAgo,
		SentAt:      &sixtyDaysAgo,
	})
	// Fourth message arrived 120 days ago (outside 90d window).
	oldDaysAgo := scenarioStart.Add(-120 * 24 * time.Hour)
	s.addSpec(nodetest.MessageSpec{
		ID: "old-days", RFCMessageID: rfc("<120d@example.test>"),
		Memberships: []nodetest.Membership{mb("INBOX", 7, 1)},
		ReceivedAt:  oldDaysAgo,
		SentAt:      &oldDaysAgo,
	})

	s.flipToNode(0)
	s.untilBootstrapped(0)

	// H4: Both bad-date and in-window must be mirrored despite bad-date's 1970 SentAt.
	if s.linked(0, "bad-date") == "" || s.linked(0, "in-window") == "" {
		t.Fatalf("expected both bad-date and in-window to be mirrored, count=%d", s.messageCount())
	}
	if s.linked(0, "sixty-days") != "" || s.linked(0, "old-days") != "" {
		t.Fatalf("expected messages outside 30d cutoff not to be mirrored yet")
	}

	// M2: Next pass at the same 30-day window must make ZERO snapshot requests.
	s.node.ClearRequests()
	s.pass()
	if n := s.count("POST /v1/mail/snapshot"); n != 0 {
		t.Fatalf("M2: idle pass after cutoff made %d snapshot requests, want 0", n)
	}

	// Widening to 90 days fetches sixty-days, then stops again without re-reading on the following pass.
	days = 90
	s.node.ClearRequests()
	s.untilCaughtUp()
	if s.linked(0, "sixty-days") == "" {
		t.Fatalf("expected sixty-days to backfill after widening window to 90d")
	}
	if s.linked(0, "old-days") != "" {
		t.Fatalf("expected old-days (120d) to stay outside 90d window")
	}

	s.node.ClearRequests()
	s.pass()
	if n := s.count("POST /v1/mail/snapshot"); n != 0 {
		t.Fatalf("M2: idle pass after 90d widening made %d snapshot requests, want 0", n)
	}
}
