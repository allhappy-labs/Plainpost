//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
)

// CR-9 with several memberships (#76): each account's rules follow its own Node's capabilities, never another
// membership's. Node A runs rules (rules.v1); Node B is older (no rules.v1), so its fallback account's new mail stays
// the device's and its existing mail nobody's.
func TestMailRuleRoutesFollowEachAccountsOwnNode(t *testing.T) {
	db := fenceStore(t)
	ctx := context.Background()
	nodeA, nodeB := "40000000-0000-4000-8000-00000000000a", "40000000-0000-4000-8000-00000000000b"
	for _, row := range []struct{ account, node, fill string }{{"acct-a", nodeA, "a"}, {"acct-b", nodeB, "b"}} {
		if err := db.ExecForTest(ctx, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
			provider_identity, generation, mode_changed_at) VALUES (?, 'node_backed', 'fallback', ?, ?, 'imap:me', 1, 0)`,
			row.account, row.node, strings.Repeat(row.fill, 43)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SetNodeFeatures(ctx, nodeA, []string{"mail.v1", "rules.v1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetNodeFeatures(ctx, nodeB, []string{"mail.v1"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		account string
		pass    rules.Pass
		want    rules.RouteKind
		node    string
	}{
		{"acct-a", rules.PassNewMail, rules.RouteNode, nodeA},
		{"acct-a", rules.PassExistingMail, rules.RouteNode, nodeA},
		{"acct-b", rules.PassNewMail, rules.RouteDevice, nodeB},
		{"acct-b", rules.PassExistingMail, rules.RouteNone, nodeB},
	} {
		routing, source := db.MailRuleRoute(ctx, c.account, c.pass)
		if routing.Route != c.want || source.NodeID == nil || *source.NodeID != c.node {
			t.Errorf("%s %s = %+v on %v, want %s on %s", c.account, c.pass, routing, source.NodeID, c.want, c.node)
		}
	}
}
