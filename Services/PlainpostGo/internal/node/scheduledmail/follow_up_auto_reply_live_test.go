package scheduledmail

import (
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
)

// CAL-7: an out-of-office reply answers no reminder, at ingest or at the due time (also when the hook missed it):
// the reminder still comes due and alerts.
func TestLiveAnAutoReplyNeverAnswersAReminder(t *testing.T) {
	for _, hookFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("hook fails %t", hookFails), func(t *testing.T) {
			l := newLiveFollowUps(t)
			l.seedDraft(t, "drf_a")
			due := l.clock.Add(time.Hour)
			l.scheduleFollowUp(t, "fjob-1", true, due)
			l.hook.fail = hookFails
			away := l.message("msg-away", "own-thread", "<away@ada>", "ada@example.test", l.clock.Add(time.Minute), "<drf_a@plainpost.local>")
			away.AutoSubmitted = true
			l.commit(t, "INBOX", false, []mail.Message{away})
			if l.followUp(t).State != postgres.FollowUpPending || l.jobState(t, "fjob-1") != "scheduled" {
				t.Fatalf("the auto-reply changed the follow-up: %s", l.followUp(t).State)
			}
			l.dueOnce(t, due)
			if pushes := l.pushes(t); l.followUp(t).State != postgres.FollowUpDue || len(pushes) != 1 || pushes[0] != "follow_up_due: No reply from Ada yet" {
				t.Fatalf("state=%s pushes=%q", l.followUp(t).State, pushes)
			}
		})
	}
}
