// Package rules decodes and evaluates Plainpost mail rules (mail_rule.v1), as pure
// functions of the message and the rules. It is the mail core's rule policy: the Sync
// Node's ingest hook and worker (internal/node/rules) call it. Its semantics match the
// Swift MailRuleEvaluator exactly; Protocol/mail-rules-v1/fixtures/rules-v1.json
// pins both.
package rules

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

const (
	RecordKind       = "mail_rule.v1" // equals userrecord.KindMailRule (platform plan 2)
	ApplyRecordKind  = "mail_rule_apply.v1"
	StatusRecordKind = "mail_rule_status.v1"
)

type Action string

const (
	ActionSkipInbox            Action = "skipInbox"
	ActionMarkAsRead           Action = "markAsRead"
	ActionSuppressNotification Action = "suppressNotification"
	ActionMoveToJunk           Action = "moveToJunk"
)

var ErrInvalidRecord = errors.New("rules: invalid record")

type Scope struct {
	Type      string `json:"type"`
	AccountID string `json:"accountID,omitempty"`
}

type Condition struct {
	ID       string `json:"id"`
	Field    string `json:"field"`
	Operator string `json:"operator"`
	Value    string `json:"value"`
}

type Rule struct {
	Kind       string      `json:"kind"`
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	IsEnabled  bool        `json:"isEnabled"`
	Scope      Scope       `json:"scope"`
	Conditions []Condition `json:"conditions"`
	Actions    []Action    `json:"actions"`
	LabelIDs   []string    `json:"labelIDs"`
	CreatedAt  string      `json:"createdAt"`
	UpdatedAt  string      `json:"updatedAt"`
}

// DecodeRecord decodes and validates one mail_rule.v1 payload exactly as Swift's
// MailRuleRecordV1.decode does, and normalizes condition values the same way.
// Unknown keys are ignored (at every level); unknown enum values, missing or null
// required keys, and wrongly typed values are invalid. Keys are case-sensitive.
func DecodeRecord(raw []byte) (Rule, error) {
	top, ok := object(raw)
	if !ok {
		return Rule{}, ErrInvalidRecord
	}
	var rule Rule
	var actions []*string
	var labelIDs []*string
	var conditions []json.RawMessage
	var scope map[string]json.RawMessage
	if !(require(top, "kind", &rule.Kind) && require(top, "id", &rule.ID) && require(top, "name", &rule.Name) &&
		require(top, "isEnabled", &rule.IsEnabled) && require(top, "conditions", &conditions) &&
		require(top, "actions", &actions) && require(top, "labelIDs", &labelIDs) &&
		require(top, "createdAt", &rule.CreatedAt) && require(top, "updatedAt", &rule.UpdatedAt)) {
		return Rule{}, ErrInvalidRecord
	}
	if !present(top, "scope") {
		return Rule{}, ErrInvalidRecord
	}
	if scope, ok = object(top["scope"]); !ok || !require(scope, "type", &rule.Scope.Type) {
		return Rule{}, ErrInvalidRecord
	}
	if present(scope, "accountID") {
		// Swift reads only ("allAccounts", nil) and ("account", non-empty): an
		// all-accounts scope that names an account, even "", is invalid.
		if rule.Scope.Type != "account" || json.Unmarshal(scope["accountID"], &rule.Scope.AccountID) != nil {
			return Rule{}, ErrInvalidRecord
		}
	}
	for _, element := range conditions {
		fields, ok := object(element)
		var condition Condition
		if !ok || !(require(fields, "id", &condition.ID) && require(fields, "field", &condition.Field) &&
			require(fields, "operator", &condition.Operator) && require(fields, "value", &condition.Value)) {
			return Rule{}, ErrInvalidRecord
		}
		rule.Conditions = append(rule.Conditions, condition)
	}
	for _, action := range actions {
		if action == nil {
			return Rule{}, ErrInvalidRecord
		}
		rule.Actions = append(rule.Actions, Action(*action))
	}
	for _, label := range labelIDs {
		if label == nil {
			return Rule{}, ErrInvalidRecord
		}
		rule.LabelIDs = append(rule.LabelIDs, *label)
	}
	return validate(rule)
}

// Validate checks and normalizes a rule built from an already decoded mail_rule.v1 record
// (the mail core's EvaluateRules request carries records as typed members), exactly as
// DecodeRecord does after its wire checks: an invalid rule is ErrInvalidRecord.
func Validate(rule Rule) (Rule, error) {
	rule.Conditions = slices.Clone(rule.Conditions)
	rule.Actions = slices.Clone(rule.Actions)
	rule.LabelIDs = slices.Clone(rule.LabelIDs)
	return validate(rule)
}

// validate applies Swift's MailRule.validated plus the strict wire checks.
func validate(rule Rule) (Rule, error) {
	if rule.Kind != RecordKind || rule.ID == "" || !wholeSecondUTC(rule.CreatedAt) || !wholeSecondUTC(rule.UpdatedAt) {
		return Rule{}, ErrInvalidRecord
	}
	switch {
	case rule.Scope.Type == "allAccounts" && rule.Scope.AccountID == "":
	case rule.Scope.Type == "account" && rule.Scope.AccountID != "":
	default:
		return Rule{}, ErrInvalidRecord
	}
	rule.Name = trim(rule.Name)
	if rule.Name == "" || len(rule.Conditions) == 0 {
		return Rule{}, ErrInvalidRecord
	}
	for index, condition := range rule.Conditions {
		value := trim(condition.Value)
		if value == "" {
			return Rule{}, ErrInvalidRecord
		}
		switch {
		case (condition.Field == "from" || condition.Field == "recipients") && condition.Operator == "emailIs":
			value = swiftLower(value)
		case (condition.Field == "from" || condition.Field == "recipients") && condition.Operator == "domainIs":
			// Every leading "@" goes ("@@x.com" is x.com), then the rest is trimmed
			// again; a value that was only at signs names no domain.
			value = trim(strings.TrimLeft(swiftLower(value), "@"))
			if value == "" {
				return Rule{}, ErrInvalidRecord
			}
		case condition.Field == "subject" && condition.Operator == "contains":
		case condition.Field == "thread" && condition.Operator == "threadIs":
			// The root's Message-ID, as normalizedMessageID keeps it.
			if value = normalizedMessageID(value); value == "" {
				return Rule{}, ErrInvalidRecord
			}
		default:
			return Rule{}, ErrInvalidRecord
		}
		rule.Conditions[index].Value = value
	}
	for _, action := range rule.Actions {
		switch action {
		case ActionSkipInbox, ActionMarkAsRead, ActionSuppressNotification, ActionMoveToJunk:
		default:
			return Rule{}, ErrInvalidRecord
		}
	}
	slices.Sort(rule.Actions)
	rule.Actions = slices.Compact(rule.Actions)
	slices.Sort(rule.LabelIDs)
	rule.LabelIDs = slices.Compact(rule.LabelIDs)
	if rule.IsEnabled && len(rule.Actions) == 0 && len(rule.LabelIDs) == 0 {
		return Rule{}, ErrInvalidRecord
	}
	return rule, nil
}

// wholeSecondUTC accepts only the canonical form Swift writes: YYYY-MM-DDTHH:MM:SSZ
// naming a real instant (no offsets, fractions or rolled-over dates).
func wholeSecondUTC(text string) bool {
	parsed, err := time.Parse(time.RFC3339, text)
	return err == nil && parsed.UTC().Format("2006-01-02T15:04:05Z") == text
}

func object(raw []byte) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, false
	}
	return fields, true
}

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

func present(fields map[string]json.RawMessage, key string) bool {
	value, has := fields[key]
	return has && !isNull(value)
}

// require decodes fields[key] into target; a missing or null key, or a value of the
// wrong type, fails (Swift's synthesized Decodable requires every key).
func require(fields map[string]json.RawMessage, key string, target any) bool {
	return present(fields, key) && json.Unmarshal(fields[key], target) == nil
}
