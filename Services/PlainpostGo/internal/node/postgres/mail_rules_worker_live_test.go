package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// liveBlockedArrival commits a message from the blocked sender (IMAP UID 42) on the
// first page the rules hook sees.
func liveBlockedArrival(t *testing.T, repository *Repository, withJunk bool) identity.LogicalMailboxID {
	t.Helper()
	logical := seedRuleMailbox(t, repository, withJunk)
	installLiveRulesHook(t, repository, liveBlockRule)
	next := testDelta(logical, 1, "message-new", "thread-new", "42", "second", 1)
	next.ObservedUIDValidity = 7
	if err := repository.CommitProviderDelta(context.Background(), liveAccount, next); err != nil {
		t.Fatal(err)
	}
	return logical
}

type recordingRunner struct{ ops []provider.Operation }

func (r *recordingRunner) Run(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, op provider.Operation) (provider.OperationOutcome, error) {
	r.ops = append(r.ops, op)
	return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, nil
}

// With every device off, the Node moves a blocked sender's new mail to Junk.
func TestLiveTheRulesWorkerMovesBlockedMailToJunk(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	liveBlockedArrival(t, repository, true)
	runner := &recordingRunner{}
	worker := &rules.Worker{Account: liveAccount, Store: repository, Runner: runner, Owner: "rules-test", Now: time.Now}
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(runner.ops) != 1 {
		t.Fatalf("provider operations = %#v, want one move", runner.ops)
	}
	move := runner.ops[0].Move
	if runner.ops[0].Kind != provider.OperationMove || move == nil || move.Archive || move.Ref.RawID != "42" || move.Ref.Mailbox.Provider.ID != "inbox" || move.Destination.Provider.ID != "junk" || move.Destination.ExpectedUIDValidity != 9 {
		t.Fatalf("move = %#v", runner.ops[0])
	}
	if state, _, _ := ruleActionState(t, repository, "message-new", rules.ActionMoveToJunk); state != "done" {
		t.Fatalf("Junk move state = %q", state)
	}
	if err := worker.RunOnce(ctx); err != nil || len(runner.ops) != 1 {
		t.Fatalf("a second pass ran %d operations, %v", len(runner.ops), err)
	}
}

// A worker that died after the provider applied the move: once the lease expires and
// sync has seen the message leave the Inbox, the action ends as done without moving
// anything again.
func TestLiveAnExpiredLeaseAfterTheMoveDoesNotMoveAgain(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := liveBlockedArrival(t, repository, true)
	now := time.Now().UTC()
	if claims, err := repository.ClaimRuleActions(ctx, liveAccount, "dead-worker", now, time.Minute, 10); err != nil || len(claims) != 1 {
		t.Fatalf("claim = %#v, %v", claims, err)
	}
	moved := mail.ProviderDelta{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, ExpectedRevision: 2, Revision: 3, ExpectedCursor: cursorFor(2), Cursor: cursorFor(3),
		MembershipRemovals: []mail.MembershipRemoval{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "42"}}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, moved); err != nil {
		t.Fatal(err)
	}
	runner := &recordingRunner{}
	worker := &rules.Worker{Account: liveAccount, Store: repository, Runner: runner, Owner: "rules-restarted", Now: func() time.Time { return now.Add(2 * time.Minute) }}
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if state, reason, attempts := ruleActionState(t, repository, "message-new", rules.ActionMoveToJunk); len(runner.ops) != 0 || state != "done" || reason != "not_in_inbox" || attempts != 2 {
		t.Fatalf("after restart: ops=%d state=%q reason=%q attempts=%d", len(runner.ops), state, reason, attempts)
	}
}

// No Junk folder: the move ends as skipped, nothing reaches the provider, and the
// message stays listed in the Inbox.
func TestLiveAJunkMoveWithoutAJunkFolderEndsAndLeavesTheMessageInTheInbox(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	liveBlockedArrival(t, repository, false)
	runner := &recordingRunner{}
	worker := &rules.Worker{Account: liveAccount, Store: repository, Runner: runner, Owner: "rules-test", Now: time.Now}
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if state, reason, _ := ruleActionState(t, repository, "message-new", rules.ActionMoveToJunk); len(runner.ops) != 0 || state != "skipped" || reason != "no_junk_mailbox" {
		t.Fatalf("no Junk: ops=%d state=%q reason=%q", len(runner.ops), state, reason)
	}
	var inInbox bool
	if err := repository.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_memberships WHERE account_id=$1 AND message_id='message-new' AND provider_mailbox_id='inbox')`, liveAccount.String()).Scan(&inInbox); err != nil || !inInbox {
		t.Fatalf("the message left the Inbox projection: %v %v", inInbox, err)
	}
	if claims, _ := repository.ClaimRuleActions(ctx, liveAccount, "later", time.Now().Add(time.Hour), time.Minute, 10); len(claims) != 0 {
		t.Fatalf("a skipped move was claimed again: %#v", claims)
	}
}
