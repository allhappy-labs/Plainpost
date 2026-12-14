package jobs

import "github.com/allhappy-labs/plainpost/services/core/store/sqlite"

// directRemind (decision 19; P6-d1g): a Direct account's reply-aware Remind Me on this device: the payload's mode is
// if_no_reply (a reply ends it early, with no alert, as the Node's wake hook does) or regardless (a reply shows in the
// Inbox; the conversation comes back at its time). It is snooze.go's job in every other way: the conversation leaves
// the Inbox here until its time, and returns with a recorded reminder_return.v1 and JobDue. A pulled-back Node job
// whose mode isn't standard is one (switcher.localKind).

func init() {
	register(sqlite.JobKindDirectRemind, snoozeHandler(sqlite.JobKindDirectRemind))
}
