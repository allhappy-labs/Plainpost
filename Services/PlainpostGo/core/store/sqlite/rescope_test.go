//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

func scopedRuleRecord(id, accountID string) []byte {
	scope := `"scope":{"accountID":"` + accountID + `","type":"account"}`
	if accountID == "" {
		scope = `"scope":{"type":"allAccounts"}`
	}
	record := strings.Replace(blockRule, `"scope":{"type":"allAccounts"}`, scope, 1)
	return []byte(strings.Replace(record, `"id":"rule_1"`, `"id":"`+id+`"`, 1))
}

func ruleScopes(t *testing.T, db *DB) string {
	t.Helper()
	return strings.Join(strings.Fields(rowsText(t, db, `SELECT id || '=' || COALESCE(scope_account_id, '*') FROM core_mail_rules ORDER BY id`)), " ")
}

// O2 A (conversation-state design §5.4): the owner adds an account again after the account ID v2 release, and the
// rules the Node still scopes to its v1 ID move to its new ID and go back up as user records, whether they were pulled
// before the rescope ran or after.
func TestRescopeMovesRulesFromAnAccountsV1IDToItsNewOne(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	direct := rules.StableAccountID(rules.PersonalScope, "A.B@x.com")
	node := rules.StableAccountID(rules.PersonalScope, "pat@node.example")
	mailbox := strings.Repeat("A", 43)
	mustExec(t, db.db, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
        VALUES ('`+direct+`', 'direct', NULL, NULL, NULL, NULL, 1, 0),
               ('`+node+`', 'node_backed', 'node', '`+testURNode.ID+`', '`+mailbox+`', 'pat@node.example', 1, 0)`)
	pulled := []RemoteUserRecord{
		{RecordID: "rule_ab", Revision: 1, Payload: scopedRuleRecord("rule_ab", "acc_a_b_x_com")},
		{RecordID: "rule_pat", Revision: 2, Payload: scopedRuleRecord("rule_pat", "acc_pat_node_example")},
		{RecordID: "rule_gone", Revision: 3, Payload: scopedRuleRecord("rule_gone", "acc_someone_else_example")},
		{RecordID: "rule_all", Revision: 4, Payload: scopedRuleRecord("rule_all", "")},
	}
	if _, err := db.ApplyRemoteUserRecords(ctx, testURNode, rules.RecordKind, pulled); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_user_record_outbox`); n != 0 {
		t.Fatalf("a pull queued %d changes", n)
	}
	before, err := db.LastChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The registry has the Direct account's address; the Node-backed one's comes from its source.
	moved, err := db.RescopeV1MailRules(ctx, []AccountAddress{{AccountID: direct, Email: " A.B@x.com "}})
	if err != nil || !moved {
		t.Fatalf("rescope = %v, %v", moved, err)
	}
	want := "rule_ab=" + direct + " rule_all=* rule_gone=acc_someone_else_example rule_pat=" + node
	if got := ruleScopes(t, db); got != want {
		t.Fatalf("scopes = %s, want %s", got, want)
	}
	pending, err := db.UserRecordPendingChanges(ctx, testURNode, rules.RecordKind)
	if err != nil {
		t.Fatal(err)
	}
	queued := map[string]string{}
	for _, change := range pending {
		rule, err := rules.DecodeRecord(change.Payload)
		if err != nil {
			t.Fatal(err)
		}
		queued[change.RecordID] = rule.Scope.AccountID
	}
	if len(queued) != 2 || queued["rule_ab"] != direct || queued["rule_pat"] != node {
		t.Fatalf("queued uploads = %v", queued)
	}
	if after, _ := db.LastChangeSeq(ctx); after <= before {
		t.Fatalf("no definitions change logged")
	}
	// One-shot: nothing matches again.
	if moved, err := db.RescopeV1MailRules(ctx, []AccountAddress{{AccountID: direct, Email: "a.b@x.com"}}); err != nil || moved {
		t.Fatalf("second rescope = %v, %v", moved, err)
	}
	// A rule pulled later with the old scope (another device's upload of it, before the rescoped one reached the
	// Node) is rescoped by the next pass.
	if _, err := db.ApplyRemoteUserRecords(ctx, testURNode, rules.RecordKind, []RemoteUserRecord{
		{RecordID: "rule_late", Revision: 5, Payload: scopedRuleRecord("rule_late", "acc_a_b_x_com")},
	}); err != nil {
		t.Fatal(err)
	}
	if moved, err := db.RescopeV1MailRules(ctx, []AccountAddress{{AccountID: direct, Email: "a.b@x.com"}}); err != nil || !moved {
		t.Fatalf("late rescope = %v, %v", moved, err)
	}
	if !strings.Contains(ruleScopes(t, db), "rule_late="+direct) {
		t.Fatalf("late rule not moved: %s", ruleScopes(t, db))
	}
}

// A v1 ID two accounts here share (a.b@ and a_b@, the collision v2 ends) can't say which one a rule meant, and an
// account still here under its v1 ID keeps its rules: neither moves.
func TestRescopeLeavesAmbiguousAndStillPresentV1IDs(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	dot := rules.StableAccountID(rules.PersonalScope, "a.b@x.com")
	under := rules.StableAccountID(rules.PersonalScope, "a_b@x.com")
	kept := rules.StableAccountID(rules.PersonalScope, "kim@y.com")
	mustExec(t, db.db, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
        VALUES ('`+dot+`', 'direct', NULL, NULL, NULL, NULL, 1, 0), ('`+under+`', 'direct', NULL, NULL, NULL, NULL, 1, 0),
               ('`+kept+`', 'direct', NULL, NULL, NULL, NULL, 1, 0), ('acc_kim_y_com', 'direct', NULL, NULL, NULL, NULL, 1, 0)`)
	if _, err := db.ApplyRemoteUserRecords(ctx, testURNode, rules.RecordKind, []RemoteUserRecord{
		{RecordID: "rule_ab", Revision: 1, Payload: scopedRuleRecord("rule_ab", "acc_a_b_x_com")},
		{RecordID: "rule_kim", Revision: 2, Payload: scopedRuleRecord("rule_kim", "acc_kim_y_com")},
	}); err != nil {
		t.Fatal(err)
	}
	moved, err := db.RescopeV1MailRules(ctx, []AccountAddress{
		{AccountID: dot, Email: "a.b@x.com"}, {AccountID: under, Email: "a_b@x.com"}, {AccountID: kept, Email: "kim@y.com"},
	})
	if err != nil || moved {
		t.Fatalf("rescope = %v, %v", moved, err)
	}
	if got := ruleScopes(t, db); got != "rule_ab=acc_a_b_x_com rule_kim=acc_kim_y_com" {
		t.Fatalf("scopes = %s", got)
	}
}
