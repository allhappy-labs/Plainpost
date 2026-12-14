package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const liveBlockRule = `{"kind":"mail_rule.v1","id":"block","name":"Blocked: sender@example.test","isEnabled":true,"scope":{"type":"allAccounts"},"conditions":[{"id":"c","field":"from","operator":"emailIs","value":"sender@example.test"}],"actions":["moveToJunk","suppressNotification"],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`

func TestLiveABlockedMessageIsNeverEligibleToNotify(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, true)
	change := mail.ProjectionChange{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, Kind: mail.ProjectionUpsert, MessageID: "message-blocked", ThreadID: "thread-blocked"}
	if _, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, change); err != nil || !eligible {
		t.Fatalf("before the rule: eligible=%v err=%v; want eligible", eligible, err)
	}
	insertRuleRows(t, repository, rules.ActionRow{Account: liveAccount, Logical: logical, MessageID: "message-blocked", Action: rules.ActionMoveToJunk, RuleIDs: []string{"block"}, State: rules.StatePending})
	if _, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, change); err != nil || eligible {
		t.Fatalf("after the rule: eligible=%v err=%v; want not eligible while the Junk move is still pending", eligible, err)
	}
}

func installLiveRulesHook(t *testing.T, repository *Repository, records ...string) {
	t.Helper()
	ctx := context.Background()
	for index, record := range records {
		decoded, err := rules.DecodeRecord([]byte(record))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_user_records(account_id,kind,record_id,revision,payload,deleted,updated_by_device) VALUES($1,'mail_rule.v1',$2,$3,$4,false,'00000000-0000-0000-0000-0000000000aa')`,
			liveAccount.String(), decoded.ID, index+1, []byte(record)); err != nil {
			t.Fatal(err)
		}
	}
	registry := ingest.NewRegistry()
	registry.Register(rules.Hook{Store: repository})
	repository.SetIngestRegistry(registry)
}

func ruleDecisionCount(t *testing.T, repository *Repository, messageID string) int {
	t.Helper()
	var count int
	if err := repository.pool.QueryRow(context.Background(), `SELECT count(*) FROM node_rule_message_actions WHERE account_id=$1 AND message_id=$2`, liveAccount.String(), messageID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// The hook runs inside the real commit: the decision and the notification
// suppression commit with the message, before publication can run.
func TestLiveRulesHookRunsInsideTheProjectionCommit(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, true)
	installLiveRulesHook(t, repository, liveBlockRule)

	next := testDelta(logical, 1, "message-new", "thread-new", "raw-2", "second", 1)
	next.ObservedUIDValidity = 7
	next.Messages[0].RFCMessageID = "<new@example.test>"
	committed, err := repository.CommitProjectionDelta(ctx, liveAccount, next)
	if err != nil {
		t.Fatal(err)
	}
	var pending, done int
	if err := repository.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE action='moveToJunk' AND state='pending'),count(*) FILTER (WHERE action='suppressNotification' AND state='done')
		FROM node_rule_message_actions WHERE message_id='message-new' AND rfc_message_id='<new@example.test>' AND rule_ids='["block"]'::jsonb`).Scan(&pending, &done); err != nil || pending != 1 || done != 1 {
		t.Fatalf("decisions for the new message: junk pending=%d suppressed=%d, %v; want 1 and 1", pending, done, err)
	}
	if len(committed.Changes) == 0 {
		t.Fatal("the page published no changes")
	}
	for _, change := range committed.Changes {
		if change.MessageID != "message-new" {
			continue
		}
		if _, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, change); err != nil || eligible {
			t.Fatalf("a blocked message is eligible to notify right after its commit: eligible=%v err=%v", eligible, err)
		}
	}
}

// committedChange commits delta and returns its upsert change for messageID.
func committedChange(t *testing.T, repository *Repository, delta mail.ProviderDelta, messageID string) mail.ProjectionChange {
	t.Helper()
	committed, err := repository.CommitProjectionDelta(context.Background(), liveAccount, delta)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range committed.Changes {
		if string(change.MessageID) == messageID && change.Kind == mail.ProjectionUpsert {
			return change
		}
	}
	t.Fatalf("no upsert change for %s in %#v", messageID, committed.Changes)
	return mail.ProjectionChange{}
}

func assertNoPush(t *testing.T, repository *Repository, change mail.ProjectionChange) {
	t.Helper()
	if _, eligible, err := repository.NotificationContentEvidence(context.Background(), liveAccount, change); err != nil || eligible {
		t.Fatalf("%s is eligible to notify: eligible=%v err=%v", change.MessageID, eligible, err)
	}
}

// liveJunkedArrival commits the blocked sender's message A (UID 2, Message-ID H) on the
// first page hooks see.
func liveJunkedArrival(t *testing.T, repository *Repository) identity.LogicalMailboxID {
	t.Helper()
	logical := seedRuleMailbox(t, repository, true)
	installLiveRulesHook(t, repository, liveBlockRule)
	first := testDelta(logical, 1, "message-a", "thread-a", "2", "second", 1)
	first.ObservedUIDValidity = 7
	first.Messages[0].RFCMessageID = "<h@example.test>"
	if err := repository.CommitProviderDelta(context.Background(), liveAccount, first); err != nil {
		t.Fatal(err)
	}
	return logical
}

// liveMoveOutOfInbox records that the worker's move took A (UID 2) out of the Inbox.
func liveMoveOutOfInbox(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, expected uint64) {
	t.Helper()
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_rule_message_actions SET state='done' WHERE action='moveToJunk'`); err != nil {
		t.Fatal(err)
	}
	moved := mail.ProviderDelta{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, ExpectedRevision: expected, Revision: expected + 1, ExpectedCursor: cursorFor(expected), Cursor: cursorFor(expected + 1),
		MembershipRemovals: []mail.MembershipRemoval{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "2"}}}
	if err := repository.CommitProviderDelta(context.Background(), liveAccount, moved); err != nil {
		t.Fatal(err)
	}
}

// Gmail: the user moves the junked message back; it returns under the same message ID.
// The rule never acts on it again and it does not notify.
func TestLiveAGmailRescueIsNeverJunkedAgainNorPushed(t *testing.T) {
	repository, _ := liveRepository(t)
	logical := liveJunkedArrival(t, repository)
	liveMoveOutOfInbox(t, repository, logical, 2)
	back := testDelta(logical, 1, "message-a", "thread-a", "3", "second", 3)
	back.Messages[0].RFCMessageID = "<h@example.test>"
	change := committedChange(t, repository, back, "message-a")
	if state, _, _ := ruleActionState(t, repository, "message-a", rules.ActionMoveToJunk); state != "done" || ruleDecisionCount(t, repository, "message-a") != 2 {
		t.Fatalf("Gmail rescue re-armed the Junk move: state=%q rows=%d", state, ruleDecisionCount(t, repository, "message-a"))
	}
	assertNoPush(t, repository, change)
}

// Generic IMAP: once A has left the Inbox, a copy with the same Message-ID is the same
// message back under a new ID (the user rescued it, or a late duplicate). It stays in
// the Inbox, and it does not notify; the sender's next message is junked as usual.
func TestLiveAGenericRescueStaysInTheInboxAndIsNotPushed(t *testing.T) {
	repository, _ := liveRepository(t)
	logical := liveJunkedArrival(t, repository)
	liveMoveOutOfInbox(t, repository, logical, 2)
	rescued := testDelta(logical, 1, "message-a-new-uid", "thread-a-new-uid", "4", "second", 3)
	rescued.Messages[0].RFCMessageID = "<h@example.test>"
	change := committedChange(t, repository, rescued, "message-a-new-uid")
	if count := ruleDecisionCount(t, repository, "message-a-new-uid"); count != 0 {
		t.Fatalf("a rescued copy was junked again: %d decisions", count)
	}
	assertNoPush(t, repository, change)
	next := testDelta(logical, 1, "message-later", "thread-later", "5", "third", 4)
	next.Messages[0].RFCMessageID = "<later@example.test>"
	if err := repository.CommitProviderDelta(context.Background(), liveAccount, next); err != nil {
		t.Fatal(err)
	}
	if count := ruleDecisionCount(t, repository, "message-later"); count != 2 {
		t.Fatalf("the sender's next message: %d decisions, want Junk and silence", count)
	}
}

// Generic IMAP sees a moved message leave the Inbox only at its next reconcile. A
// rescue inside that window (A's move is done but sync still lists A in the Inbox)
// is still the same message back: not junked again, not pushed.
func TestLiveAQuickGenericRescueBeforeTheReconcileIsNotJunkedAgain(t *testing.T) {
	repository, _ := liveRepository(t)
	logical := liveJunkedArrival(t, repository)
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_rule_message_actions SET state='done' WHERE action='moveToJunk'`); err != nil {
		t.Fatal(err)
	}
	rescued := testDelta(logical, 1, "message-a-new-uid", "thread-a-new-uid", "4", "second", 2)
	rescued.Messages[0].RFCMessageID = "<h@example.test>"
	change := committedChange(t, repository, rescued, "message-a-new-uid")
	var stillListed bool
	if err := repository.pool.QueryRow(context.Background(), `SELECT EXISTS(SELECT 1 FROM node_memberships WHERE account_id=$1 AND message_id='message-a')`, liveAccount.String()).Scan(&stillListed); err != nil || !stillListed {
		t.Fatalf("fixture: A should still be listed in the Inbox: %v %v", stillListed, err)
	}
	if count := ruleDecisionCount(t, repository, "message-a-new-uid"); count != 0 {
		t.Fatalf("a quick rescue was junked again: %d decisions", count)
	}
	assertNoPush(t, repository, change)
}

// A duplicate delivery of H while A is still in the Inbox (its Junk move pending) is a
// second copy, not a rescue: it is junked too, and neither pushes.
func TestLiveADuplicateBesideTheJunkedCopyIsJunkedToo(t *testing.T) {
	repository, _ := liveRepository(t)
	logical := liveJunkedArrival(t, repository)
	duplicate := testDelta(logical, 1, "message-duplicate", "thread-duplicate", "3", "second", 2)
	duplicate.Messages[0].RFCMessageID = "<h@example.test>"
	change := committedChange(t, repository, duplicate, "message-duplicate")
	if state, _, _ := ruleActionState(t, repository, "message-duplicate", rules.ActionMoveToJunk); state != "pending" {
		t.Fatalf("duplicate Junk move state = %q, want pending", state)
	}
	assertNoPush(t, repository, change)
}

func failingRulesRegistry(repository *Repository) *ingest.Registry {
	registry := ingest.NewRegistry()
	registry.Register(rules.Hook{Store: failingDecisionStore{repository}})
	return registry
}

// failingDecisionStore makes the rules hook fail inside the commit.
type failingDecisionStore struct{ *Repository }

func (failingDecisionStore) InsertRuleActionsTx(context.Context, pgx.Tx, []rules.ActionRow) error {
	return errors.New("decision store is down")
}

// The rules hook failing (its savepoint rolled back, the commit going on) never lets a
// blocked sender's message notify: eligibility evaluates the rules itself. Mail no rule
// silences still notifies.
func TestLiveAFailedRulesHookStillNeverPushesABlockedMessage(t *testing.T) {
	repository, _ := liveRepository(t)
	logical := seedRuleMailbox(t, repository, true)
	installLiveRulesHook(t, repository, liveBlockRule)
	repository.SetIngestRegistry(failingRulesRegistry(repository))
	blocked := testDelta(logical, 1, "message-blocked-2", "thread-blocked-2", "2", "second", 1)
	change := committedChange(t, repository, blocked, "message-blocked-2")
	if count := ruleDecisionCount(t, repository, "message-blocked-2"); count != 0 {
		t.Fatalf("the failed hook left %d decisions", count)
	}
	assertNoPush(t, repository, change)

	friend := testDelta(logical, 1, "message-friend", "thread-friend", "3", "third", 2)
	friend.Messages[0].From = []mail.Address{{Mailbox: "friend@example.test"}}
	friend.Messages[0].Sender = "friend@example.test"
	friendChange := committedChange(t, repository, friend, "message-friend")
	if _, eligible, err := repository.NotificationContentEvidence(context.Background(), liveAccount, friendChange); err != nil || !eligible {
		t.Fatalf("mail no rule silences must still notify: eligible=%v err=%v", eligible, err)
	}
}

// An account-scoped rule for an account this Node does not hold (a Direct account on a
// device) never acts on Node mail. The scopes are the v2 IDs of me@home.example and the
// Node's me@work.example, personal scope (core/policy/rules StableAccountID).
func TestLiveAnAccountScopedRuleRunsOnlyOnItsOwnNodeMailbox(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, true)
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username) VALUES($1,$2,'gmail','me@work.example','me@work.example')`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	direct := `{"kind":"mail_rule.v1","id":"direct","name":"direct","isEnabled":true,"scope":{"type":"account","accountID":"acc2_d1b9736ed07d28d09d0e22a7eda63131"},"conditions":[{"id":"c","field":"from","operator":"emailIs","value":"sender@example.test"}],"actions":["moveToJunk"],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`
	own := `{"kind":"mail_rule.v1","id":"own","name":"own","isEnabled":true,"scope":{"type":"account","accountID":"acc2_53a6bf8e3b928c568fb67a835c484ed6"},"conditions":[{"id":"c","field":"from","operator":"emailIs","value":"sender@example.test"}],"actions":["markAsRead"],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`
	installLiveRulesHook(t, repository, direct, own)
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "message-new", "thread-new", "raw-2", "second", 1)); err != nil {
		t.Fatal(err)
	}
	var actions []string
	rows, err := repository.pool.Query(ctx, `SELECT action FROM node_rule_message_actions WHERE message_id='message-new' ORDER BY action`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, action)
	}
	if len(actions) != 1 || actions[0] != "markAsRead" {
		t.Fatalf("actions = %v, want only the Node account's own rule", actions)
	}
}

// Rules that can't be read for a message (here a damaged provider configuration)
// keep that message silent without failing the account's publication.
func TestLiveUnreadableRulesKeepOnlyThatMessageSilent(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, true)
	installLiveRulesHook(t, repository, liveBlockRule)
	repository.SetIngestRegistry(nil) // no decisions: eligibility evaluates the rules itself
	// A generic profile the Node can't decode.
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,generic_profile) VALUES($1,$2,'generic','x','x','{"IMAP":5}'::jsonb)`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	change := mail.ProjectionChange{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, Kind: mail.ProjectionUpsert, MessageID: "message-blocked", ThreadID: "thread-blocked"}
	if _, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, change); err != nil || eligible {
		t.Fatalf("unreadable rules: eligible=%v err=%v; want not eligible and no batch error", eligible, err)
	}
}

// Mail a snooze is bringing back is a new Inbox membership, but rules don't run on it (snooze
// spec §4.4): through the real commit, the block rule leaves the returning conversation alone
// and still junks the sender's new mail.
func TestLiveTheRulesHookLeavesMailThatSnoozeReturnsAlone(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, true)
	installLiveRulesHook(t, repository, liveBlockRule)
	registry := ingest.NewRegistry()
	registry.Register(rules.Hook{Store: repository, Snoozed: repository})
	repository.SetIngestRegistry(registry)
	if err := repository.Transact(ctx, func(tx pgx.Tx) error {
		return repository.InsertSnooze(ctx, tx, Snooze{AccountID: liveAccount, JobID: "sjob-1", LogicalMailbox: logical, ThreadID: "thread-back",
			FolderPath: "Plainpost/Snoozed", WakeAt: time.Now(), Refs: []SnoozeRef{{MessageID: "message-snoozed", RFCMessageID: "<back@example.test>"}}, State: SnoozeReturning})
	}); err != nil {
		t.Fatal(err)
	}
	back := testDelta(logical, 1, "message-back", "thread-back", "raw-2", "second", 1)
	back.ObservedUIDValidity = 7
	back.Messages[0].RFCMessageID = "<back@example.test>"
	if err := repository.CommitProviderDelta(ctx, liveAccount, back); err != nil {
		t.Fatal(err)
	}
	if count := ruleDecisionCount(t, repository, "message-back"); count != 0 {
		t.Fatalf("mail coming back from snooze got %d rule decisions", count)
	}
	next := testDelta(logical, 1, "message-new", "thread-new", "raw-3", "third", 2)
	next.Messages[0].RFCMessageID = "<new@example.test>"
	if err := repository.CommitProviderDelta(ctx, liveAccount, next); err != nil {
		t.Fatal(err)
	}
	if count := ruleDecisionCount(t, repository, "message-new"); count != 2 {
		t.Fatalf("the sender's new mail: %d decisions, want Junk and silence", count)
	}
}
