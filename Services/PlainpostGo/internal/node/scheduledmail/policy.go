package scheduledmail

import (
	"time"

	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
)

// The deciders of Send Later and follow-up reminders are the mail core's (core/policy/schedule);
// the handlers here call them there. The daily scheduled-send cap's are re-exported for the
// client API's sending limits.

func DailySendCapApplies(limit int, operation, jobKind string) bool {
	return policy.DailySendCapApplies(limit, operation, jobKind)
}

func DailySendCapRefuses(limit int, jobExists bool, createdInWindow int) bool {
	return policy.DailySendCapRefuses(limit, jobExists, createdInWindow)
}

func DailySendCapWindowStart(now time.Time) time.Time { return policy.DailySendCapWindowStart(now) }
