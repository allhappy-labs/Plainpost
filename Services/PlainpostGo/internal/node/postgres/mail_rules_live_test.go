package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// seedRuleMailbox commits one Inbox message and gives the account Inbox and (optionally)
// Junk roles with observed UID validities, as a provider sync would. The first page
// completes the Inbox baseline, so the next page is the first one hooks see.
func seedRuleMailbox(t *testing.T, repository *Repository, withJunk bool) identity.LogicalMailboxID {
	t.Helper()
	logicalID := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logicalID, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	delta := testDelta(logicalID, 1, "message-blocked", "thread-blocked", "raw-1", "blocked", 0)
	delta.ObservedUIDValidity = 7
	delta.BaselineComplete = true
	if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logicalID, "inbox", 1, provider.SpecialUseInbox); err != nil {
		t.Fatal(err)
	}
	if withJunk {
		addRuleRoleMailbox(t, repository, logicalID, "junk", provider.SpecialUseJunk, 9)
	}
	return logicalID
}

// addRuleRoleMailbox adds an active provider mailbox with a role. validity 0 leaves it
// unobserved (never synced yet).
func addRuleRoleMailbox(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, id string, role provider.SpecialUse, validity uint32) {
	t.Helper()
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, id, 1); err != nil {
		t.Fatal(err)
	}
	if validity != 0 {
		if _, err := repository.pool.Exec(ctx, `UPDATE node_provider_mailboxes SET observed_uid_validity=$4 WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3`, liveAccount.String(), logical.Bytes(), id, int64(validity)); err != nil {
			t.Fatal(err)
		}
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, id, 1, role); err != nil {
		t.Fatal(err)
	}
}

func insertRuleRows(t *testing.T, repository *Repository, rows ...rules.ActionRow) {
	t.Helper()
	ctx := context.Background()
	if err := repository.transact(ctx, func(tx pgx.Tx) error { return repository.InsertRuleActionsTx(ctx, tx, rows) }); err != nil {
		t.Fatal(err)
	}
}

func ruleActionState(t *testing.T, repository *Repository, messageID string, action rules.Action) (state, lastError string, attempts int) {
	t.Helper()
	if err := repository.pool.QueryRow(context.Background(), `SELECT state,COALESCE(last_error,''),attempts FROM node_rule_message_actions WHERE account_id=$1 AND message_id=$2 AND action=$3`, liveAccount.String(), messageID, string(action)).Scan(&state, &lastError, &attempts); err != nil {
		t.Fatal(err)
	}
	return state, lastError, attempts
}

func TestLiveRuleActionsAreIdempotentClaimableAndResolveTheirTargets(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, true)
	rows := []rules.ActionRow{
		{Account: liveAccount, Logical: logical, MessageID: "message-blocked", Action: rules.ActionMoveToJunk, RuleIDs: []string{"r1"}, State: rules.StatePending},
		{Account: liveAccount, Logical: logical, MessageID: "message-blocked", Action: rules.ActionSuppressNotification, RuleIDs: []string{"r1"}, State: rules.StateDone},
	}
	for range 2 { // a retried commit transaction inserts the same decisions again
		insertRuleRows(t, repository, rows...)
	}
	var count int
	if err := repository.pool.QueryRow(ctx, `SELECT count(*) FROM node_rule_message_actions`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("rows = %d, %v; want 2", count, err)
	}
	now := time.Now().UTC()
	claimed, err := repository.ClaimRuleActions(ctx, liveAccount, "owner-a", now, time.Minute, 10)
	if err != nil || len(claimed) != 1 || claimed[0].Action != rules.ActionMoveToJunk || claimed[0].Attempts != 1 || claimed[0].RuleIDs[0] != "r1" || !claimed[0].DeferredSince.IsZero() {
		t.Fatalf("ClaimRuleActions() = %#v, %v; want the one pending Junk move", claimed, err)
	}
	if again, _ := repository.ClaimRuleActions(ctx, liveAccount, "owner-b", now, time.Minute, 10); len(again) != 0 {
		t.Fatalf("a leased action was claimed twice: %#v", again)
	}
	ref, destination, err := repository.RuleActionTarget(ctx, liveAccount, logical, "message-blocked", provider.SpecialUseJunk)
	if err != nil || ref.RawID != "raw-1" || ref.Mailbox.Provider.ID != "inbox" || ref.Mailbox.ExpectedUIDValidity != 7 || destination.Provider.ID != "junk" || destination.ExpectedUIDValidity != 9 {
		t.Fatalf("RuleActionTarget() = %#v, %#v, %v", ref, destination, err)
	}
	if err := repository.FinishRuleAction(ctx, liveAccount, claimed[0], "owner-b", rules.StateDone, ""); err == nil {
		t.Fatal("another owner finished a leased action")
	}
	if err := repository.FinishRuleAction(ctx, liveAccount, claimed[0], "owner-a", rules.StateDone, ""); err != nil {
		t.Fatal(err)
	}
	if state, _, _ := ruleActionState(t, repository, "message-blocked", rules.ActionMoveToJunk); state != "done" {
		t.Fatalf("state = %q, want done", state)
	}
	// A replayed ingest never re-arms a finished decision.
	insertRuleRows(t, repository, rows...)
	if state, _, _ := ruleActionState(t, repository, "message-blocked", rules.ActionMoveToJunk); state != "done" {
		t.Fatalf("a replayed ingest re-armed the move: %q", state)
	}
	// Nor does an existing-mail run: a decision is final, so a message the user moved
	// back to the Inbox stays there.
	insertRuleRows(t, repository, rules.ActionRow{Account: liveAccount, Logical: logical, MessageID: "message-blocked", Action: rules.ActionMoveToJunk, RuleIDs: []string{"r1"}, RunID: "run-1", State: rules.StatePending})
	if state, _, attempts := ruleActionState(t, repository, "message-blocked", rules.ActionMoveToJunk); state != "done" || attempts != 1 {
		t.Fatalf("existing-mail run: state=%q attempts=%d, want the finished move left alone", state, attempts)
	}
}

func TestLiveRuleActionRetriesDeferralsAndExhaustedLeases(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, true)
	insertRuleRows(t, repository, rules.ActionRow{Account: liveAccount, Logical: logical, MessageID: "message-blocked", Action: rules.ActionMarkAsRead, RuleIDs: []string{"r1"}, State: rules.StatePending})
	now := time.Now().UTC()
	first, err := repository.ClaimRuleActions(ctx, liveAccount, "w", now, time.Minute, 10)
	if err != nil || len(first) != 1 {
		t.Fatalf("claim = %#v, %v", first, err)
	}
	retryAt := now.Add(time.Hour)
	if err := repository.RetryRuleAction(ctx, liveAccount, first[0], "w", retryAt, "connection reset"); err != nil {
		t.Fatal(err)
	}
	if early, _ := repository.ClaimRuleActions(ctx, liveAccount, "w", now.Add(time.Minute), time.Minute, 10); len(early) != 0 {
		t.Fatalf("retried before available_at: %#v", early)
	}
	second, err := repository.ClaimRuleActions(ctx, liveAccount, "w", retryAt, time.Minute, 10)
	if err != nil || len(second) != 1 || second[0].Attempts != 2 {
		t.Fatalf("due retry = %#v, %v", second, err)
	}
	// The lane was unavailable: nothing ran, so the attempt is given back.
	if err := repository.DeferRuleAction(ctx, liveAccount, second[0], "w", retryAt, "mailbox session lane is unavailable"); err != nil {
		t.Fatal(err)
	}
	if state, lastError, attempts := ruleActionState(t, repository, "message-blocked", rules.ActionMarkAsRead); state != "pending" || attempts != 1 || lastError == "" {
		t.Fatalf("deferred: state=%q attempts=%d error=%q", state, attempts, lastError)
	}
	third, err := repository.ClaimRuleActions(ctx, liveAccount, "w", retryAt, time.Minute, 10)
	if err != nil || len(third) != 1 || third[0].DeferredSince.IsZero() {
		t.Fatalf("a deferred action's claim = %#v, %v; want it to say since when it waits", third, err)
	}
	// A real try ends the wait: the next deferral starts a new one.
	if err := repository.RetryRuleAction(ctx, liveAccount, third[0], "w", retryAt, "connection reset"); err != nil {
		t.Fatal(err)
	}
	if fourth, err := repository.ClaimRuleActions(ctx, liveAccount, "w", retryAt, time.Minute, 10); err != nil || len(fourth) != 1 || !fourth[0].DeferredSince.IsZero() {
		t.Fatalf("after a real try = %#v, %v", fourth, err)
	}
	// A worker that died on the last attempt never runs it again.
	if _, err := repository.pool.Exec(ctx, `UPDATE node_rule_message_actions SET state='running',attempts=$2,lease_owner='dead',lease_until=$3 WHERE account_id=$1`, liveAccount.String(), rules.MaxAttempts, now); err != nil {
		t.Fatal(err)
	}
	if claims, err := repository.ClaimRuleActions(ctx, liveAccount, "w", now.Add(time.Second), time.Minute, 10); err != nil || len(claims) != 0 {
		t.Fatalf("an exhausted action was claimed: %#v, %v", claims, err)
	}
	if state, lastError, _ := ruleActionState(t, repository, "message-blocked", rules.ActionMarkAsRead); state != "failed" || lastError != "lease_expired_attempts_exhausted" {
		t.Fatalf("exhausted: state=%q error=%q", state, lastError)
	}
}

func TestLiveRuleTargetsWithoutTheRoleOrTheMessage(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, false)
	if _, _, err := repository.RuleActionTarget(ctx, liveAccount, logical, "message-blocked", provider.SpecialUseJunk); !errors.Is(err, rules.ErrNoDestination) {
		t.Fatalf("no Junk role: %v, want rules.ErrNoDestination", err)
	}
	if _, _, err := repository.RuleActionTarget(ctx, liveAccount, logical, "message-missing", provider.SpecialUseJunk); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("missing message: %v, want mail.ErrNotFound", err)
	}
	// A Junk folder discovered but not synced yet is not "no Junk folder": retry later.
	addRuleRoleMailbox(t, repository, logical, "junk", provider.SpecialUseJunk, 0)
	if _, _, err := repository.RuleActionTarget(ctx, liveAccount, logical, "message-blocked", provider.SpecialUseJunk); !errors.Is(err, rules.ErrTargetNotReady) {
		t.Fatalf("unsynced Junk: %v, want rules.ErrTargetNotReady", err)
	}
	// Mark as Read needs no destination and acts on the Inbox copy.
	ref, destination, err := repository.RuleActionTarget(ctx, liveAccount, logical, "message-blocked", provider.SpecialUseNone)
	if err != nil || ref.Mailbox.Provider.ID != "inbox" || ref.RawID != "raw-1" || destination != (provider.MailboxRef{}) {
		t.Fatalf("mark read target = %#v, %#v, %v", ref, destination, err)
	}
	// Archive goes to the All Mail role, like the client archive mutation.
	addRuleRoleMailbox(t, repository, logical, "all", provider.SpecialUseAll, 11)
	if _, destination, err := repository.RuleActionTarget(ctx, liveAccount, logical, "message-blocked", provider.SpecialUseAll); err != nil || destination.Provider.ID != "all" || destination.ExpectedUIDValidity != 11 {
		t.Fatalf("archive target = %#v, %v", destination, err)
	}
}

func TestLiveRuleDecisionsAreFoundByMessageAndByMessageIDHeader(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, true)
	insertRuleRows(t, repository, rules.ActionRow{Account: liveAccount, Logical: logical, MessageID: "message-blocked", RFCMessageID: "<blocked@x.com>", Action: rules.ActionMoveToJunk, RuleIDs: []string{"r1"}, State: rules.StatePending})
	keys := []rules.DecisionKey{
		{MessageID: "message-blocked"},
		{MessageID: "message-rescued", RFCMessageID: "<blocked@x.com>"}, // the same message back under a new ID
		{MessageID: "message-new", RFCMessageID: "<new@x.com>"},
		{MessageID: "message-bare"},
	}
	var decided map[string]bool
	read := func(logical identity.LogicalMailboxID, keys []rules.DecisionKey) map[string]bool {
		t.Helper()
		if err := repository.transact(ctx, func(tx pgx.Tx) (err error) {
			decided, err = repository.DecidedRuleMessagesTx(ctx, tx, liveAccount, logical, keys)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return decided
	}
	// While message-blocked is still in the Inbox, another copy with its Message-ID is
	// a duplicate delivery, decided on its own.
	if decided := read(logical, keys); len(decided) != 1 || !decided["message-blocked"] {
		t.Fatalf("decided = %v, want message-blocked only", decided)
	}
	// Once it left the Inbox, that copy is the same message back under a new ID.
	if _, err := repository.pool.Exec(ctx, `DELETE FROM node_memberships WHERE account_id=$1 AND message_id='message-blocked'`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if decided := read(logical, keys); len(decided) != 2 || !decided["message-blocked"] || !decided["message-rescued"] {
		t.Fatalf("decided = %v, want message-blocked and message-rescued", decided)
	}
	other := logicalMailboxID(t, []byte("98765432109876543210987654321098"))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, other, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	if decided := read(other, keys[1:2]); len(decided) != 0 {
		t.Fatalf("another account's copy of the message = %v; want undecided", decided)
	}
}

func TestLiveRuleRecordsReadLiveMailRulesOnly(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	revision := 0
	for _, row := range []struct {
		kind, id, payload string
		deleted           bool
	}{
		{"mail_rule.v1", "r1", `{"kind":"mail_rule.v1","id":"r1"}`, false},
		{"mail_rule.v1", "r2", `{"kind":"mail_rule.v1","id":"r2"}`, true},
		{"template.v1", "t1", `{"kind":"template.v1"}`, false},
	} {
		var payload []byte
		if !row.deleted {
			payload = []byte(row.payload)
		}
		revision++
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_user_records(account_id,kind,record_id,revision,payload,deleted,updated_by_device) VALUES($1,$2,$3,$4,$5,$6,'00000000-0000-0000-0000-0000000000aa')`, liveAccount.String(), row.kind, row.id, revision, payload, row.deleted); err != nil {
			t.Fatal(err)
		}
	}
	var records [][]byte
	if err := repository.transact(ctx, func(tx pgx.Tx) (err error) {
		records, err = repository.RuleRecordsTx(ctx, tx, liveAccount)
		return err
	}); err != nil || len(records) != 1 || string(records[0]) != `{"kind":"mail_rule.v1","id":"r1"}` {
		t.Fatalf("RuleRecordsTx() = %q, %v; want r1 only", records, err)
	}
	if payload, found, err := repository.RuleRecord(ctx, liveAccount, "r1"); err != nil || !found || string(payload) != `{"kind":"mail_rule.v1","id":"r1"}` {
		t.Fatalf("RuleRecord(r1) = %q, %v, %v", payload, found, err)
	}
	if _, found, err := repository.RuleRecord(ctx, liveAccount, "r2"); err != nil || found {
		t.Fatalf("RuleRecord(deleted r2) found=%v err=%v", found, err)
	}
}

func TestLiveRuleProviderIdentityIsTheAddressDevicesDeriveTheAccountFrom(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, false)
	read := func() string {
		var value string
		if err := repository.transact(ctx, func(tx pgx.Tx) (err error) {
			value, err = repository.ProviderIdentityTx(ctx, tx, liveAccount, logical)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if got := read(); got != "" {
		t.Fatalf("no configuration: %q, want empty", got)
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username) VALUES($1,$2,'gmail','Me@Work.example','Me@Work.example')`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "Me@Work.example" || rules.StableAccountID(got) != "acc2_53a6bf8e3b928c568fb67a835c484ed6" {
		t.Fatalf("Gmail identity = %q", got)
	}
	identities, err := repository.MailboxIdentities(ctx, liveAccount)
	if err != nil || len(identities) != 1 || identities[0].Logical != logical || identities[0].ProviderIdentity != "Me@Work.example" {
		t.Fatalf("MailboxIdentities() = %#v, %v", identities, err)
	}
}

// One apply request whose payload no longer opens must not stall the
// account's rule queue: it is recorded as a failed run (so it is never
// returned again) and the next request is returned. A key outage fails the
// page and records nothing.
func TestPendingApplyRequestsSkipsACorruptRow(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	putLiveApplyRequest(t, repository, "r1", liveApplyPayload("r1"))
	putLiveApplyRequest(t, repository, "r2", liveApplyPayload("r2"))
	later := time.Now().Add(time.Hour)

	sealer := repository.ContentSealer()
	repository.SetContentSealer(nil)
	if _, err := repository.PendingApplyRequests(ctx, liveAccount, later, 10); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Fatalf("PendingApplyRequests during a key outage = %v, want ErrUnavailable", err)
	}
	repository.SetContentSealer(sealer)
	if _, _, found := liveRuleRun(t, repository, "r1"); found {
		t.Fatal("a key outage recorded a run")
	}

	// r1's payload is sealed for another row: it can never open.
	if _, err := repository.pool.Exec(ctx, `UPDATE node_user_records SET payload_sealed=(SELECT payload_sealed FROM node_user_records WHERE account_id=$1 AND record_id='r2' AND kind=$2)
		WHERE account_id=$1 AND record_id='r1' AND kind=$2`, liveAccount.String(), userrecord.KindMailRuleApply); err != nil {
		t.Fatal(err)
	}
	pending, err := repository.PendingApplyRequests(ctx, liveAccount, later, 10)
	if err != nil || len(pending) != 1 || pending[0].RunID != "r2" || string(pending[0].Payload) != string(liveApplyPayload("r2")) {
		t.Fatalf("PendingApplyRequests = %#v, %v; want only r2", pending, err)
	}
	if _, matched, found := liveRuleRun(t, repository, "r1"); !found || matched != 0 {
		t.Fatalf("r1 run = matched %d found %t; want recorded as a failed run", matched, found)
	}
	again, err := repository.PendingApplyRequests(ctx, liveAccount, later, 10)
	if err != nil || len(again) != 1 || again[0].RunID != "r2" {
		t.Fatalf("second page = %#v, %v; want r1 never returned again", again, err)
	}
}
