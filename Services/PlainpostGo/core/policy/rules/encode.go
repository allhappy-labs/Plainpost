package rules

import (
	"bytes"
	"encoding/json"
	"slices"
)

// EncodeRecord is Swift's MailRuleRecordV1.encode for a validated rule: the canonical mail_rule.v1 form the Sync Node
// carries (sorted keys, no slash or HTML escaping, actions sorted, label IDs a sorted set, an all-accounts scope
// without accountID). The mail core stores rules in this form (P6-u2).
func EncodeRecord(rule Rule) ([]byte, error) {
	conditions := make([]map[string]string, len(rule.Conditions))
	for i, c := range rule.Conditions {
		conditions[i] = map[string]string{"id": c.ID, "field": c.Field, "operator": c.Operator, "value": c.Value}
	}
	actions := make([]string, len(rule.Actions))
	for i, a := range rule.Actions {
		actions[i] = string(a)
	}
	slices.Sort(actions)
	labels := slices.Clone(rule.LabelIDs)
	slices.Sort(labels)
	labels = slices.Compact(labels)
	if labels == nil {
		labels = []string{}
	}
	scope := map[string]string{"type": rule.Scope.Type}
	if rule.Scope.Type == "account" {
		scope["accountID"] = rule.Scope.AccountID
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(map[string]any{
		"kind": RecordKind, "id": rule.ID, "name": rule.Name, "isEnabled": rule.IsEnabled, "scope": scope,
		"conditions": conditions, "actions": actions, "labelIDs": labels,
		"createdAt": rule.CreatedAt, "updatedAt": rule.UpdatedAt,
	})
	if err != nil {
		return nil, err
	}
	return bytes.TrimRight(out.Bytes(), "\n"), nil
}
