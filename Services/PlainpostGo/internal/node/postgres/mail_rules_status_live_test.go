package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func setRuleActionResult(t *testing.T, repository *Repository, messageID string, action rules.Action, state rules.ActionState, lastError string) {
	t.Helper()
	var reason any
	if lastError != "" {
		reason = lastError
	}
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_rule_message_actions SET state=$3,last_error=$4,updated_at=clock_timestamp() WHERE account_id=$1 AND message_id=$2 AND action=$5`,
		liveAccount.String(), messageID, string(state), reason, string(action)); err != nil {
		t.Fatal(err)
	}
}

func liveStatusRecords(t *testing.T, repository *Repository) []userrecord.Record {
	t.Helper()
	page, err := repository.UserRecordChanges(context.Background(), liveAccount, 0, userrecord.MaxPageSize)
	if err != nil {
		t.Fatal(err)
	}
	var statuses []userrecord.Record
	for _, record := range page.Records {
		if record.Kind == userrecord.KindMailRuleStatus {
			statuses = append(statuses, record)
		}
	}
	return statuses
}

// The Node counts each rule's results in messages, leaves out moves that found the
// message already gone, names mailboxes still without a Junk folder, and publishes it
// as a mail_rule_status.v1 record devices pull, once per change.
func TestLiveRuleStatusCountsMessagesAndReachesDevices(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, false) // no Junk folder
	configureLiveGmail(t, repository, logical)
	row := func(messageID string, action rules.Action, ruleIDs ...string) rules.ActionRow {
		return rules.ActionRow{Account: liveAccount, Logical: logical, MessageID: messageID, Action: action, RuleIDs: ruleIDs, State: rules.StatePending}
	}
	insertRuleRows(t, repository,
		row("moved", rules.ActionMoveToJunk, "block"), row("moved", rules.ActionSuppressNotification, "block"),
		row("gone-already", rules.ActionMoveToJunk, "block"),
		row("missing", rules.ActionMoveToJunk, "block"),
		row("timed-out", rules.ActionMoveToJunk, "block"),
		row("no-junk", rules.ActionMoveToJunk, "block"),
		row("read-and-archived", rules.ActionMarkAsRead, "news"), row("read-and-archived", rules.ActionSkipInbox, "news"),
	)
	setRuleActionResult(t, repository, "moved", rules.ActionMoveToJunk, rules.StateDone, "")
	setRuleActionResult(t, repository, "moved", rules.ActionSuppressNotification, rules.StateDone, "")
	setRuleActionResult(t, repository, "gone-already", rules.ActionMoveToJunk, rules.StateDone, "not_in_inbox")
	setRuleActionResult(t, repository, "missing", rules.ActionMoveToJunk, rules.StateDone, "not_found")
	setRuleActionResult(t, repository, "timed-out", rules.ActionMoveToJunk, rules.StateFailed, "timeout")
	setRuleActionResult(t, repository, "no-junk", rules.ActionMoveToJunk, rules.StateSkipped, "no_junk_mailbox")
	setRuleActionResult(t, repository, "read-and-archived", rules.ActionMarkAsRead, rules.StateDone, "")
	setRuleActionResult(t, repository, "read-and-archived", rules.ActionSkipInbox, rules.StateDone, "")

	counts, err := repository.RuleActionCounts(ctx, liveAccount, []string{"block", "news", "unknown"})
	if err != nil || len(counts) != 2 {
		t.Fatalf("RuleActionCounts() = %#v, %v", counts, err)
	}
	block, news := counts[0], counts[1]
	if block.RuleID != "block" || block.Applied != 1 || block.Failed != 1 || block.Skipped != 1 || block.LastError != "timeout" ||
		len(block.NoJunkLogical) != 1 || block.NoJunkLogical[0] != logical {
		t.Fatalf("block = %#v; want 1 applied (not the moves that found the message gone), 1 failed, 1 skipped without Junk", block)
	}
	if news.RuleID != "news" || news.Applied != 1 || news.Failed != 0 {
		t.Fatalf("news = %#v; want one message, read and archived, counted once", news)
	}

	node, err := identity.ParseDeviceID("30000000-0000-4000-8000-000000000803")
	if err != nil {
		t.Fatal(err)
	}
	writer := repository.RuleStatusWriter(node)
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	for range 2 { // the second pass has nothing new to say
		if err := rules.WriteStatus(ctx, liveAccount, repository, writer, []string{"block", "news"}, now); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	statuses := liveStatusRecords(t, repository)
	if len(statuses) != 2 {
		t.Fatalf("status records = %#v; want one per rule, written once", statuses)
	}
	var status struct {
		Kind      string   `json:"kind"`
		RuleID    string   `json:"ruleID"`
		Applied   int      `json:"applied"`
		Failed    int      `json:"failed"`
		NoJunk    []string `json:"noJunkFolderAccountIDs"`
		UpdatedAt string   `json:"updatedAt"`
	}
	if statuses[0].RecordID != "block" || json.Unmarshal(statuses[0].Payload, &status) != nil || status.Kind != "mail_rule_status.v1" ||
		status.Applied != 1 || status.Failed != 1 || len(status.NoJunk) != 1 || status.NoJunk[0] != "acc2_53a6bf8e3b928c568fb67a835c484ed6" || status.UpdatedAt != "2026-10-16T12:00:00Z" {
		t.Fatalf("block status = %s (%#v)", statuses[0].Payload, status)
	}

	if requeued, err := repository.RequeueRuleMovesAwaitingJunk(ctx, liveAccount); err != nil || requeued != 0 {
		t.Fatalf("requeue without a Junk folder = %d, %v; want nothing", requeued, err)
	}

	// The account gains a Junk folder: the warning goes, devices hear it, and the
	// move that waited for it runs.
	addRuleRoleMailbox(t, repository, logical, "junk", provider.SpecialUseJunk, 9)
	if err := rules.WriteStatus(ctx, liveAccount, repository, writer, []string{"block"}, now); err != nil {
		t.Fatal(err)
	}
	statuses = liveStatusRecords(t, repository)
	for _, record := range statuses {
		if record.RecordID != "block" {
			continue
		}
		if json.Unmarshal(record.Payload, &status) != nil || len(status.NoJunk) != 0 {
			t.Fatalf("block status after Junk appeared = %s", record.Payload)
		}
	}
	if requeued, err := repository.RequeueRuleMovesAwaitingJunk(ctx, liveAccount); err != nil || requeued != 1 {
		t.Fatalf("requeue once Junk exists = %d, %v; want the one skipped move", requeued, err)
	}
	if state, lastError, attempts := ruleActionState(t, repository, "no-junk", rules.ActionMoveToJunk); state != "pending" || lastError != "" || attempts != 0 {
		t.Fatalf("no-junk move: state=%q error=%q attempts=%d; want a fresh pending move", state, lastError, attempts)
	}
	if state, _, _ := ruleActionState(t, repository, "timed-out", rules.ActionMoveToJunk); state != "failed" {
		t.Fatalf("a failed move was requeued: %q", state)
	}
}
