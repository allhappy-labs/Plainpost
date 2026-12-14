package sqlite

import (
	"fmt"
	"slices"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Rule actions (core/policy/rules), as the sync records them.
const (
	ruleActionMarkAsRead           = "markAsRead"
	ruleActionSkipInbox            = "skipInbox"
	ruleActionMoveToJunk           = "moveToJunk"
	ruleActionSuppressNotification = "suppressNotification"
)

// applyRules is the new-mail rule pass for one new Inbox message of a device-routed account (once Swift's
// MailRuleProcessor.processNewMessages, deleted in CR-9), inside the sync's transaction:
// enqueueMailRuleActions (one mail_rule_message_actions row per action, the first time only; Mark as Read sets
// is_seen and the seen intent; Move to Junk without a Junk folder is dropped; Junk wins over Skip Inbox), then
// replaceRuleLabels for every matching rule. It reports whether a rule silenced the message's alert.
//
// The provider side of an action (Skip Inbox's archive, Move to Junk's move, Mark as Read's flag) is what the
// recorded row asks for: the row holds the message out of the Inbox until the move completes. The core's mutation
// runner (phase 4, P4-d2) carries it out; until then a held row stays held, as a queued Swift job did while the
// worker was paused.
func (w *pageWriter) applyRules(messageID string, outcome store.RuleOutcome) (bool, error) {
	if len(outcome.MatchedRuleIDs) == 0 {
		// Nothing to record here (no match, or the account's rules run on its Node): only the alert's silencing.
		return outcome.Silence, nil
	}
	actions := slices.Clone(outcome.Actions)
	if slices.Contains(actions, ruleActionMoveToJunk) {
		actions = slices.DeleteFunc(actions, func(a string) bool { return a == ruleActionSkipInbox })
	}
	slices.Sort(actions)
	sources := swiftJSONStrings(uniqueSorted(outcome.MatchedRuleIDs))
	now := nowSeconds()
	for _, action := range actions {
		result, err := w.exec(`INSERT OR IGNORE INTO mail_rule_message_actions (
                message_id, account_id, action, source_rule_ids_json, created_at
            ) VALUES (?, ?, ?, ?, ?)`, messageID, w.commit.AccountID, action, sources, now)
		if err != nil {
			return false, err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			continue
		}
		switch action {
		case ruleActionMarkAsRead:
			if _, err := w.exec(`UPDATE messages SET is_seen = 1 WHERE id = ? AND is_deleted = 0`, messageID); err != nil {
				return false, err
			}
			if _, err := w.exec(`INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES (?, 1, ?)
                ON CONFLICT(message_id) DO UPDATE SET desired_seen = 1, updated_at = excluded.updated_at`, messageID, now); err != nil {
				return false, err
			}
		case ruleActionMoveToJunk:
			if !w.commit.JunkAvailable {
				if _, err := w.exec(`DELETE FROM mail_rule_message_actions WHERE message_id = ? AND action = ? AND released_at IS NULL`,
					messageID, ruleActionMoveToJunk); err != nil {
					return false, err
				}
			}
		}
	}
	for _, rule := range w.commit.Rules {
		if !slices.Contains(outcome.MatchedRuleIDs, rule.ID) {
			continue
		}
		if err := w.replaceRuleLabels(strings.TrimSpace(rule.ID), rule.LabelIDs, messageID); err != nil {
			return false, err
		}
	}
	w.changed[messageID] = true
	if err := refreshSearchIfIndexable(w.ctx, w.tx, messageID); err != nil {
		return false, err
	}
	return outcome.Silence || slices.Contains(actions, ruleActionSuppressNotification), nil
}

// replaceRuleLabels is Swift's replaceRuleLabels (replaceRuleLabelsTx) for the commit's account, then the
// message's labels_json is rebuilt from every assignment.
func (w *pageWriter) replaceRuleLabels(ruleID string, labelIDs []string, messageID string) error {
	if ruleID == "" {
		return nil
	}
	if err := replaceRuleLabelsTx(w.ctx, w.tx, ruleID, labelIDs, messageID, w.commit.AccountID); err != nil {
		return fmt.Errorf("core store: sync write: %w", err)
	}
	titles, err := scanStringsQuery(w.ctx, w.tx, `SELECT DISTINCT labels.title FROM message_label_assignments assignments
        JOIN mail_labels labels ON labels.id = assignments.label_id
        WHERE assignments.message_id = ? ORDER BY labels.normalized_title ASC, labels.id ASC`, messageID)
	if err != nil {
		return err
	}
	_, err = w.exec(`UPDATE messages SET labels_json = ? WHERE id = ?`, swiftJSONStrings(titles), messageID)
	return err
}
