package device

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// setRules replaces db's mail rules with list (the core's own definitions, which the sync pass reads; CR-9 retired
// the host's SetMailRules push).
func setRules(t *testing.T, db *sqlite.DB, list []rules.Rule) {
	t.Helper()
	ctx := context.Background()
	stored, err := db.ReadDefinitions(ctx, []string{sqlite.DefinitionMailRules})
	if err != nil {
		t.Fatal(err)
	}
	var ops []sqlite.DefinitionOp
	for _, rule := range stored.MailRules {
		ops = append(ops, sqlite.DefinitionOp{DeleteRule: rule.ID})
	}
	for _, rule := range list {
		if rule.CreatedAt == "" {
			rule.CreatedAt = "2026-11-01T10:00:00Z"
		}
		if rule.UpdatedAt == "" {
			rule.UpdatedAt = rule.CreatedAt
		}
		if rule.LabelIDs == nil {
			rule.LabelIDs = []string{}
		}
		validated, err := rules.Validate(rule)
		if err != nil {
			t.Fatalf("rule %s: %v", rule.ID, err)
		}
		ops = append(ops, sqlite.DefinitionOp{PutRule: &validated})
	}
	if len(ops) == 0 {
		return
	}
	if _, _, err := db.ApplyDefinitionOps(ctx, ops); err != nil {
		t.Fatal(err)
	}
}
