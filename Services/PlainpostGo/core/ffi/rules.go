package ffi

import (
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
)

// evaluateRules answers EvaluateRules with core/policy/rules, the Sync Node's evaluator: each
// record is validated as rules.DecodeRecord validates one (a record it rejects is named in
// rejectedRules and left out), then every message is evaluated against the rest.
func evaluateRules(request api.EvaluateRules) (api.EvaluateRulesResult, error) {
	if len(request.Messages) > api.EvaluateRulesMessagesMaxItems {
		return api.EvaluateRulesResult{}, fmt.Errorf("EvaluateRules takes at most %d messages, got %d", api.EvaluateRulesMessagesMaxItems, len(request.Messages))
	}
	if len(request.Rules) > api.EvaluateRulesRulesMaxItems {
		return api.EvaluateRulesResult{}, fmt.Errorf("EvaluateRules takes at most %d rules, got %d", api.EvaluateRulesRulesMaxItems, len(request.Rules))
	}
	result := api.EvaluateRulesResult{Results: make([]api.RuleOutcome, 0, len(request.Messages)), RejectedRules: []api.RejectedRule{}}
	valid := make([]rules.Rule, 0, len(request.Rules))
	for index, record := range request.Rules {
		rule, err := ruleFromRecord(record)
		if err != nil {
			result.RejectedRules = append(result.RejectedRules, api.RejectedRule{Index: int64(index), ID: record.ID})
			continue
		}
		valid = append(valid, rule)
	}
	for _, message := range request.Messages {
		outcome := rules.Evaluate(ruleMessage(message), message.AccountID, valid)
		actions := make([]api.MailRuleAction, 0, len(outcome.Actions))
		for _, action := range outcome.Actions {
			actions = append(actions, api.MailRuleAction(action))
		}
		matched := outcome.MatchedRuleIDs
		if matched == nil {
			matched = []string{}
		}
		result.Results = append(result.Results, api.RuleOutcome{ID: message.ID, Actions: actions, MatchedRuleIDs: matched})
	}
	return result, nil
}

// ruleFromRecord turns a decoded mail_rule.v1 record into a validated rule, with the checks
// rules.DecodeRecord makes on the wire form that a typed record has already been through
// (required members, the kind) left to the generated decoder.
func ruleFromRecord(record api.MailRuleRecord) (rules.Rule, error) {
	rule := rules.Rule{
		Kind: rules.RecordKind, ID: record.ID, Name: record.Name, IsEnabled: record.IsEnabled,
		Scope:     rules.Scope{Type: string(record.Scope.Type)},
		CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
	}
	if record.Scope.AccountID != nil {
		// As DecodeRecord: an all-accounts scope that names an account, even "", is invalid.
		if record.Scope.Type != api.MailRuleScopeTypeAccount {
			return rules.Rule{}, rules.ErrInvalidRecord
		}
		rule.Scope.AccountID = *record.Scope.AccountID
	}
	for _, condition := range record.Conditions {
		rule.Conditions = append(rule.Conditions, rules.Condition{
			ID: condition.ID, Field: string(condition.Field), Operator: string(condition.Operator), Value: condition.Value,
		})
	}
	for _, action := range record.Actions {
		rule.Actions = append(rule.Actions, rules.Action(action))
	}
	rule.LabelIDs = append(rule.LabelIDs, record.LabelIDs...)
	return rules.Validate(rule)
}

func ruleMessage(message api.RuleMessage) rules.Message {
	converted := rules.Message{
		From: message.From, To: message.To, CC: message.Cc, Subject: message.Subject,
		RFCMessageID: deref(message.RfcMessageID), References: message.References,
	}
	if message.InReplyTo != nil && *message.InReplyTo != "" {
		converted.InReplyTo = []string{*message.InReplyTo}
	}
	return converted
}
