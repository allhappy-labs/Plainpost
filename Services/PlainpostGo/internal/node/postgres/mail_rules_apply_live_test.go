package postgres

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func liveDevice(t *testing.T) identity.DeviceID {
	t.Helper()
	device, err := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	if err != nil {
		t.Fatal(err)
	}
	return device
}

// putLiveApplyRequest stores a device's mail_rule_apply.v1 record as the client API would.
func putLiveApplyRequest(t *testing.T, repository *Repository, runID string, payload []byte) {
	t.Helper()
	// installLiveRulesHook writes its rule records directly: move the revision head past them.
	if _, err := repository.pool.Exec(context.Background(), `INSERT INTO node_user_record_heads(account_id,revision)
		SELECT $1,COALESCE(max(revision),0) FROM node_user_records WHERE account_id=$1
		ON CONFLICT(tenant_id,account_id) DO UPDATE SET revision=GREATEST(node_user_record_heads.revision,EXCLUDED.revision)`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyUserRecordWrite(context.Background(), liveAccount, userrecord.Write{
		OperationID: "op-" + runID + "-" + time.Now().Format("150405.000000000"), Kind: userrecord.KindMailRuleApply, RecordID: runID, Payload: payload, Device: liveDevice(t),
	}); err != nil {
		t.Fatal(err)
	}
}

// configureLiveGmail gives the logical mailbox the provider configuration a rule's
// account ID is derived from.
func configureLiveGmail(t *testing.T, repository *Repository, logical identity.LogicalMailboxID) {
	t.Helper()
	if _, err := repository.pool.Exec(context.Background(), `INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username) VALUES($1,$2,'gmail','me@work.example','me@work.example')`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
}

func liveApplyPayload(runID string) []byte {
	return []byte(`{"kind":"mail_rule_apply.v1","requestedAt":"2026-10-16T12:00:00Z","ruleID":"block","runID":"` + runID + `"}`)
}

func liveRuleRun(t *testing.T, repository *Repository, runID string) (ruleID string, matched int, found bool) {
	t.Helper()
	err := repository.pool.QueryRow(context.Background(), `SELECT rule_id,matched FROM node_rule_runs WHERE account_id=$1 AND run_id=$2`, liveAccount.String(), runID).Scan(&ruleID, &matched)
	if err != nil {
		return "", 0, false
	}
	return ruleID, matched, true
}

// "Also move existing messages": the Node waits out the grace, then queues a Junk move
// for the blocked sender's Inbox mail it has not decided on, once. A message the user
// already rescued from Junk (Gmail: the same message ID; generic IMAP: a new ID with
// the same Message-ID header) is never moved again.
func TestLiveAnExistingMailRequestJunksInboxMailOnceButNeverARescuedMessage(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := liveJunkedArrival(t, repository) // message-blocked (baseline, undecided) and message-a (junked by the hook)
	configureLiveGmail(t, repository, logical)
	liveMoveOutOfInbox(t, repository, logical, 2)
	gmailBack := testDelta(logical, 1, "message-a", "thread-a", "3", "second", 3)
	gmailBack.Messages[0].RFCMessageID = "<h@example.test>"
	if err := repository.CommitProviderDelta(ctx, liveAccount, gmailBack); err != nil {
		t.Fatal(err)
	}
	genericBack := testDelta(logical, 1, "message-a-new-uid", "thread-a-new-uid", "4", "third", 4)
	genericBack.Messages[0].RFCMessageID = "<h@example.test>"
	if err := repository.CommitProviderDelta(ctx, liveAccount, genericBack); err != nil {
		t.Fatal(err)
	}
	envelopes, err := repository.InboxEnvelopes(ctx, liveAccount, logical, rules.MaxApplyMessages)
	if err != nil {
		t.Fatal(err)
	}
	var inInbox []string
	for _, envelope := range envelopes {
		inInbox = append(inInbox, envelope.MessageID)
		if envelope.Message.From != "sender@example.test" || len(envelope.Message.To) != 0 || len(envelope.Message.CC) != 0 {
			t.Errorf("envelope %#v; want the sender as From", envelope)
		}
	}
	slices.Sort(inInbox)
	if !slices.Equal(inInbox, []string{"message-a", "message-a-new-uid", "message-blocked"}) {
		t.Fatalf("Inbox envelopes = %v", inInbox)
	}

	putLiveApplyRequest(t, repository, "run-1", liveApplyPayload("run-1"))
	if err := rules.ProcessApplyRequests(ctx, liveAccount, repository, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, found := liveRuleRun(t, repository, "run-1"); found {
		t.Fatal("the request ran inside its grace window, before a late Undo could withdraw it")
	}
	later := time.Now().Add(rules.ApplyGrace + time.Second)
	for range 2 { // a second pass finds the request closed
		if err := rules.ProcessApplyRequests(ctx, liveAccount, repository, later); err != nil {
			t.Fatal(err)
		}
	}
	if ruleID, matched, found := liveRuleRun(t, repository, "run-1"); !found || ruleID != "block" || matched != 1 {
		t.Fatalf("run = %q matched=%d found=%v; want one message for the block rule", ruleID, matched, found)
	}
	var runID string
	if err := repository.pool.QueryRow(ctx, `SELECT COALESCE(run_id,'') FROM node_rule_message_actions WHERE message_id='message-blocked' AND action='moveToJunk' AND state='pending'`).Scan(&runID); err != nil || runID != "run-1" {
		t.Fatalf("message-blocked: run=%q err=%v; want a pending Junk move of run-1", runID, err)
	}
	if count := ruleDecisionCount(t, repository, "message-blocked"); count != 1 {
		t.Fatalf("message-blocked has %d decisions; want only the Junk move (no notification row for existing mail)", count)
	}
	if state, _, _ := ruleActionState(t, repository, "message-a", rules.ActionMoveToJunk); state != "done" {
		t.Fatalf("the Gmail rescue was moved again: state %q", state)
	}
	if count := ruleDecisionCount(t, repository, "message-a-new-uid"); count != 0 {
		t.Fatalf("the generic IMAP rescue was moved again: %d decisions", count)
	}
}

// Undo that reached the Node in time: a deleted request is never run. One whose delete
// lands while the run is being recorded queues nothing either.
func TestLiveAWithdrawnExistingMailRequestMovesNothing(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, true)
	installLiveRulesHook(t, repository, liveBlockRule)
	configureLiveGmail(t, repository, logical)
	putLiveApplyRequest(t, repository, "run-1", liveApplyPayload("run-1"))
	putLiveApplyRequest(t, repository, "run-1", nil)
	later := time.Now().Add(rules.ApplyGrace + time.Second)
	if err := rules.ProcessApplyRequests(ctx, liveAccount, repository, later); err != nil {
		t.Fatal(err)
	}
	if _, _, found := liveRuleRun(t, repository, "run-1"); found {
		t.Fatal("a withdrawn request was processed")
	}
	if count := ruleDecisionCount(t, repository, "message-blocked"); count != 0 {
		t.Fatalf("a withdrawn request moved mail: %d decisions", count)
	}

	// The delete arrives between the pending read and the run's record.
	row := rules.ActionRow{Account: liveAccount, Logical: logical, MessageID: "message-blocked", Action: rules.ActionMoveToJunk, RuleIDs: []string{"block"}, RunID: "run-1", State: rules.StatePending}
	if err := repository.RecordRuleRun(ctx, liveAccount, "run-1", "block", []rules.ActionRow{row}); err != nil {
		t.Fatal(err)
	}
	if _, matched, found := liveRuleRun(t, repository, "run-1"); !found || matched != 0 {
		t.Fatalf("late-withdrawn run: matched=%d found=%v; want closed with nothing queued", matched, found)
	}
	if count := ruleDecisionCount(t, repository, "message-blocked"); count != 0 {
		t.Fatalf("a late-withdrawn request moved mail: %d decisions", count)
	}
}

// A request for a rule the Node doesn't have waits MissingRuleWait from its arrival
// (the rule may still come), then is closed with nothing to do, so it is not read
// again every pass.
func TestLiveAnExistingMailRequestForAMissingRuleIsClosed(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	seedRuleMailbox(t, repository, true)
	putLiveApplyRequest(t, repository, "run-2", liveApplyPayload("run-2"))
	if err := rules.ProcessApplyRequests(ctx, liveAccount, repository, time.Now().Add(rules.ApplyGrace+time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, found := liveRuleRun(t, repository, "run-2"); found {
		t.Fatal("a request whose rule may still arrive was closed")
	}
	later := time.Now().Add(rules.MissingRuleWait + time.Second)
	if err := rules.ProcessApplyRequests(ctx, liveAccount, repository, later); err != nil {
		t.Fatal(err)
	}
	if ruleID, matched, found := liveRuleRun(t, repository, "run-2"); !found || ruleID != "block" || matched != 0 {
		t.Fatalf("run = %q matched=%d found=%v; want closed", ruleID, matched, found)
	}
	pending, err := repository.PendingApplyRequests(ctx, liveAccount, later, 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after the run = %#v, %v", pending, err)
	}
}
