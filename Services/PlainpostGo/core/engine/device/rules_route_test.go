package device

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

func quietRule(id, from string, actions ...rules.Action) rules.Rule {
	return rules.Rule{Kind: rules.RecordKind, ID: id, Name: id, IsEnabled: true, Scope: rules.Scope{Type: "allAccounts"},
		Conditions: []rules.Condition{{ID: "c-" + id, Field: "from", Operator: "emailIs", Value: from}}, Actions: actions}
}

// asFallback makes the fixture's account Node-backed in fallback (the device syncs it itself) on node-1, whose
// capabilities the core read as features (nil: none read yet).
func asFallback(t *testing.T, f *fixture, features []string) {
	t.Helper()
	ctx := context.Background()
	if err := f.store.ExecForTest(ctx, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
        provider_identity, generation, mode_changed_at) VALUES (?, 'node_backed', 'fallback', 'node-1', ?, 'imap:me', 1, 0)
        ON CONFLICT(account_id) DO UPDATE SET kind = 'node_backed', mode = 'fallback'`, testAccount, strings.Repeat("a", 43)); err != nil {
		t.Fatal(err)
	}
	if features != nil {
		if _, err := f.store.SetNodeFeatures(ctx, "node-1", features); err != nil {
			t.Fatal(err)
		}
	}
}

// CR-9: a Node account's new mail gets its rules from its Node, in fallback too (spec D8): the device's pass, which
// syncs a fallback account itself, records no action or label, so they never run twice. The alert is silenced
// exactly as before. An older Node that runs no rules (no rules.v1) leaves them to the device.
func TestNodeAccountsRulesRunOnceAndAlertsStaySilenced(t *testing.T) {
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<base@example.test>", "x@example.test", "Base", "b")}}, nil))
	f.sync(Request{})
	setRules(t, f.store, []rules.Rule{quietRule("quiet", "news@example.test", rules.ActionMarkAsRead, rules.ActionSuppressNotification)})
	asFallback(t, f, []string{"mail.v1", "rules.v1"})
	f.server.Deliver("INBOX", rawMessage("<n1@example.test>", "news@example.test", "Weekly", "n"))
	f.sync(Request{Trigger: TriggerChange})
	n1 := identity.CanonicalMessageID(testAccount, "<n1@example.test>")
	if n := f.count(`SELECT count(*) FROM mail_rule_message_actions WHERE message_id = ?`, n1); n != 0 {
		t.Fatalf("the device recorded %d rule actions on a Node account's mail: the Node runs them", n)
	}
	if got := f.rows(`SELECT is_seen FROM messages WHERE id = ?`, n1)[0]["is_seen"]; got != int64(0) {
		t.Fatalf("Mark as Read ran on the device: is_seen = %v", got)
	}
	f.events.mu.Lock()
	suppressed := slices.Clone(f.events.suppress)
	f.events.mu.Unlock()
	if len(suppressed) != 1 || !slices.Equal(suppressed[0], []string{n1}) {
		t.Fatalf("suppressed = %v, want the Node account's alert silenced as before", suppressed)
	}

	// An older Node runs none: the device does, as before Nodes ran rules.
	if _, err := f.store.SetNodeFeatures(context.Background(), "node-1", []string{"mail.v1"}); err != nil {
		t.Fatal(err)
	}
	f.server.Deliver("INBOX", rawMessage("<n2@example.test>", "news@example.test", "Weekly 2", "n"))
	f.sync(Request{Trigger: TriggerChange})
	n2 := identity.CanonicalMessageID(testAccount, "<n2@example.test>")
	if n := f.count(`SELECT count(*) FROM mail_rule_message_actions WHERE message_id = ?`, n2); n != 2 {
		t.Fatalf("rule actions on an older Node's account = %d, want 2", n)
	}
}

// Before the core read the Node's capabilities the device doesn't run the rules (the Node may), and still silences.
func TestNodeAccountRulesWaitForTheCapabilityRead(t *testing.T) {
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<base@example.test>", "x@example.test", "Base", "b")}}, nil))
	f.sync(Request{})
	setRules(t, f.store, []rules.Rule{quietRule("quiet", "news@example.test", rules.ActionSkipInbox, rules.ActionSuppressNotification)})
	asFallback(t, f, nil)
	f.server.Deliver("INBOX", rawMessage("<n1@example.test>", "news@example.test", "Weekly", "n"))
	f.sync(Request{Trigger: TriggerChange})
	n1 := identity.CanonicalMessageID(testAccount, "<n1@example.test>")
	if n := f.count(`SELECT count(*) FROM mail_rule_message_actions WHERE message_id = ?`, n1); n != 0 {
		t.Fatalf("recorded %d actions before the capability read", n)
	}
	f.events.mu.Lock()
	defer f.events.mu.Unlock()
	if len(f.events.suppress) != 1 || !slices.Equal(f.events.suppress[0], []string{n1}) {
		t.Fatalf("suppressed = %v", f.events.suppress)
	}
}

// The sync pass reads the core's own rules at each page: a rule saved after the engine started applies to the next
// pass with nothing pushed, and a disabled or other-account rule doesn't.
func TestSyncReadsTheCoresRules(t *testing.T) {
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<base@example.test>", "x@example.test", "Base", "b")}}, nil))
	f.sync(Request{})
	off := quietRule("off", "news@example.test", rules.ActionSkipInbox)
	off.IsEnabled = false
	other := quietRule("other", "news@example.test", rules.ActionMoveToJunk)
	other.Scope = rules.Scope{Type: "account", AccountID: "acc_someone_else"}
	setRules(t, f.store, []rules.Rule{quietRule("read", "news@example.test", rules.ActionMarkAsRead), off, other})
	f.server.Deliver("INBOX", rawMessage("<n1@example.test>", "news@example.test", "Weekly", "n"))
	f.sync(Request{Trigger: TriggerChange})
	n1 := identity.CanonicalMessageID(testAccount, "<n1@example.test>")
	actions := f.rows(`SELECT action FROM mail_rule_message_actions WHERE message_id = ? ORDER BY action`, n1)
	if len(actions) != 1 || actions[0]["action"] != "markAsRead" {
		t.Fatalf("actions = %v, want only the enabled rule of this account", actions)
	}
}

// A label-only rule applies on a Direct account (no action recorded, its labels on the message); an every-account
// rule takes only every-account labels (the device's labels that fit the rule's scope, as Swift resolved them).
func TestSyncAppliesLabelOnlyRulesWithFittingLabels(t *testing.T) {
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<base@example.test>", "x@example.test", "Base", "b")}}, nil))
	f.sync(Request{})
	ctx := context.Background()
	for _, label := range []struct{ id, title, scope string }{{"lbl_all", "Travel", ""}, {"lbl_acct", "Mine", testAccount}} {
		var scope any
		if label.scope != "" {
			scope = label.scope
		}
		if err := f.store.ExecForTest(ctx, `INSERT INTO mail_labels (id, title, normalized_title, scope_account_id, created_at, updated_at)
            VALUES (?, ?, lower(?), ?, 0, 0)`, label.id, label.title, label.title, scope); err != nil {
			t.Fatal(err)
		}
	}
	every := quietRule("every", "news@example.test")
	every.LabelIDs = []string{"lbl_all", "lbl_acct", "lbl_gone"}
	mine := quietRule("mine", "news@example.test")
	mine.Scope = rules.Scope{Type: "account", AccountID: testAccount}
	mine.LabelIDs = []string{"lbl_acct"}
	setRules(t, f.store, []rules.Rule{every, mine})
	f.server.Deliver("INBOX", rawMessage("<n1@example.test>", "news@example.test", "Weekly", "n"))
	f.sync(Request{Trigger: TriggerChange})
	n1 := identity.CanonicalMessageID(testAccount, "<n1@example.test>")
	if n := f.count(`SELECT count(*) FROM mail_rule_message_actions WHERE message_id = ?`, n1); n != 0 {
		t.Fatalf("a label-only rule recorded %d actions", n)
	}
	got := f.rows(`SELECT label_id, source_id FROM message_label_assignments WHERE message_id = ? AND source_kind = 'rule'
        ORDER BY label_id, source_id`, n1)
	want := []string{"lbl_acct/mine", "lbl_all/every"}
	if len(got) != len(want) {
		t.Fatalf("assignments = %v, want %v", got, want)
	}
	for i, row := range got {
		if row["label_id"].(string)+"/"+row["source_id"].(string) != want[i] {
			t.Fatalf("assignments = %v, want %v", got, want)
		}
	}
}

func TestPreviewRuleRoutesEachAccount(t *testing.T) {
	inbox := []providertest.Message{
		{Raw: rawMessage("<a@example.test>", "news@example.test", "A", "a")},
		{Raw: rawMessage("<b@example.test>", "news@example.test", "B", "b"), Flags: []string{`\Seen`}},
		{Raw: rawMessage("<c@example.test>", "other@example.test", "C", "c")},
	}
	f := newFixture(t, defaultMailboxes(inbox, nil))
	f.sync(Request{})
	ctx := context.Background()
	rule := quietRule("tidy", "news@example.test", rules.ActionSkipInbox, rules.ActionMarkAsRead, rules.ActionSuppressNotification)
	rule.LabelIDs = []string{"lbl"}
	preview, err := PreviewRule(ctx, f.store, rule, false)
	if err != nil {
		t.Fatal(err)
	}
	a, b := identity.CanonicalMessageID(testAccount, "<a@example.test>"), identity.CanonicalMessageID(testAccount, "<b@example.test>")
	byID := map[string]RuleMatch{}
	for _, m := range preview.Matches {
		byID[m.MessageID] = m
	}
	if len(preview.Matches) != 2 || !slices.Equal(byID[a].Actions, []rules.Action{rules.ActionMarkAsRead, rules.ActionSkipInbox}) ||
		!slices.Equal(byID[b].Actions, []rules.Action{rules.ActionSkipInbox}) || !slices.Equal(byID[a].LabelIDs, []string{"lbl"}) {
		t.Fatalf("matches = %+v", preview.Matches)
	}
	if len(preview.Counts) != 1 || preview.Counts[0] != (RuleCounts{AccountID: testAccount, Archive: 2, MarkRead: 1}) {
		t.Fatalf("counts = %+v", preview.Counts)
	}
	if len(preview.NodeAccountIDs) != 0 {
		t.Fatalf("node accounts = %v", preview.NodeAccountIDs)
	}
	// A rule already moved the message: Skip Inbox is done there.
	if err := f.store.ExecForTest(ctx, `INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at)
        VALUES (?, ?, 'skipInbox', '["tidy"]', 0)`, b, testAccount); err != nil {
		t.Fatal(err)
	}
	if preview, err = PreviewRule(ctx, f.store, rule, false); err != nil {
		t.Fatal(err)
	}
	for _, m := range preview.Matches {
		if m.MessageID == b && slices.Contains(m.Actions, rules.ActionSkipInbox) {
			t.Fatalf("Skip Inbox again on %s", b)
		}
	}

	// The account goes to a Node that runs rules: Apply to Existing leaves it out; Block's counts it for the Node,
	// without labels.
	asFallback(t, f, []string{"rules.v1"})
	if preview, err = PreviewRule(ctx, f.store, rule, false); err != nil || len(preview.Matches) != 0 || len(preview.NodeAccountIDs) != 0 {
		t.Fatalf("Apply to Existing on a Node account = %+v, %v", preview, err)
	}
	if preview, err = PreviewRule(ctx, f.store, rule, true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(preview.NodeAccountIDs, []string{testAccount}) || len(preview.Matches) == 0 {
		t.Fatalf("Block's preview = %+v", preview)
	}
	for _, m := range preview.Matches {
		if len(m.LabelIDs) != 0 {
			t.Fatalf("a Node account's match carries labels: %+v", m)
		}
	}
	// An older Node: nobody moves its existing mail.
	if _, err := f.store.SetNodeFeatures(ctx, "node-1", []string{"mail.v1"}); err != nil {
		t.Fatal(err)
	}
	if preview, err = PreviewRule(ctx, f.store, rule, true); err != nil || len(preview.Matches) != 0 || len(preview.NodeAccountIDs) != 0 {
		t.Fatalf("older Node's preview = %+v, %v", preview, err)
	}
}

// Move to Junk counts only where the device's account has one Junk folder.
func TestPreviewRuleJunkNeedsAFolder(t *testing.T) {
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<a@example.test>", "spam@example.test", "A", "a")}}, nil))
	f.sync(Request{})
	ctx := context.Background()
	rule := quietRule("junk", "spam@example.test", rules.ActionMoveToJunk, rules.ActionSkipInbox)
	preview, err := PreviewRule(ctx, f.store, rule, false)
	if err != nil {
		t.Fatal(err)
	}
	cached, _ := f.store.CachedMailboxes(ctx, testAccount)
	hasJunk := RolesFrom(cached).Junk != ""
	switch {
	case hasJunk && (len(preview.Matches) != 1 || !slices.Equal(preview.Matches[0].Actions, []rules.Action{rules.ActionMoveToJunk})):
		t.Fatalf("with a Junk folder: %+v", preview.Matches)
	case !hasJunk && len(preview.Matches) != 0:
		t.Fatalf("without a Junk folder: %+v", preview.Matches)
	}
	if err := f.store.ExecForTest(ctx, `DELETE FROM mailboxes WHERE account_id = ? AND (lower(special_use) = '\junk' OR lower(path) IN ('junk', 'spam'))`, testAccount); err != nil {
		t.Fatal(err)
	}
	if preview, err = PreviewRule(ctx, f.store, rule, false); err != nil || len(preview.Matches) != 0 {
		t.Fatalf("no Junk folder: %+v, %v", preview.Matches, err)
	}
}
