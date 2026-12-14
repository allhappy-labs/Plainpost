package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/policy/features"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
)

// The core's own reads for its new-mail rule pass and the rule routes (core-account-registry design §3, CR-9): the
// rules are the core's definitions (core_mail_rules), so the host no longer pushes them (SetMailRules is gone), and
// where they run follows the account's source and its Node's capabilities, as FeatureAvailability reads them.

// SyncRules are the enabled rules that run for accountID's new mail, each with the labels this device applies: those
// it has (mail_labels) that fit the rule's scope (an every-account rule takes only every-account labels; an
// account's rule also that account's). It is Swift's mailRules(effectiveFor:) as the sync applied it. A record this
// version can't read is left out (it can be deleted, not run).
func (d *DB) SyncRules(ctx context.Context, accountID string) ([]rules.Rule, error) {
	tx, err := d.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("core store: sync rules: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var out []rules.Rule
	err = eachRow(ctx, tx, `SELECT record_json FROM core_mail_rules ORDER BY id`, nil, func(rows *sql.Rows) error {
		var record string
		if err := rows.Scan(&record); err != nil {
			return err
		}
		rule, err := rules.DecodeRecord([]byte(record))
		if err != nil || !rule.IsEnabled || !rules.ScopeIncludes(rule, accountID) {
			return nil
		}
		out = append(out, rule)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("core store: sync rules: %w", err)
	}
	scopes := map[string]*string{}
	err = eachRow(ctx, tx, `SELECT id, scope_account_id FROM mail_labels`, nil, func(rows *sql.Rows) error {
		var id string
		var scope sql.NullString
		if err := rows.Scan(&id, &scope); err != nil {
			return err
		}
		if scope.Valid {
			scopes[id] = &scope.String
		} else {
			scopes[id] = nil
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("core store: sync rules: %w", err)
	}
	for i := range out {
		kept := make([]string, 0, len(out[i].LabelIDs))
		for _, id := range out[i].LabelIDs {
			scope, here := scopes[id]
			if !here {
				continue
			}
			if scope == nil || (out[i].Scope.Type == "account" && *scope == out[i].Scope.AccountID) {
				kept = append(kept, id)
			}
		}
		out[i].LabelIDs = kept
	}
	return out, nil
}

// FeatureInputsOf is features.Inputs for source and its Node's read capabilities (nil: not read); membership none
// (it changes only the copy, never a route).
func FeatureInputsOf(source AccountMailSource, nodeFeatures []string, deviceJobs []string) features.Inputs {
	in := features.Inputs{Source: features.SourceDirect, Membership: features.MembershipNone}
	for _, job := range deviceJobs {
		in.DeviceJobs = append(in.DeviceJobs, features.DeviceJob(job))
	}
	if source.IsNodeBacked() {
		in.Source, in.Mode, in.NodeCapabilities = features.SourceNodeBacked, features.ModeNode, nodeFeatures
		if !source.IsNodeMode() {
			in.Mode = features.ModeFallback
		}
	}
	return in
}

// FeatureInputs is features.Inputs for account as the store holds them (FeatureAvailability's, the router's and the
// rule routes' inputs): its source and its Node's last read capabilities; an unreadable source is SourceUnknown.
// source is the row read (zero when it couldn't be).
func (d *DB) FeatureInputs(ctx context.Context, account string, deviceJobs []string, membership features.Membership) (features.Inputs, AccountMailSource) {
	source, err := d.AccountMailSourceOf(ctx, account)
	if err != nil {
		return features.Inputs{Source: features.SourceUnknown, Membership: membership}, AccountMailSource{}
	}
	var nodeFeatures []string
	if source.IsNodeBacked() && source.NodeID != nil {
		if listed, ok, err := d.NodeFeatures(ctx, *source.NodeID); err == nil && ok {
			nodeFeatures = listed
		}
	}
	in := FeatureInputsOf(source, nodeFeatures, deviceJobs)
	in.Membership = membership
	return in, source
}

// MailRuleRoute is where accountID's rules run for pass (rules.Route over FeatureInputs), with the account's source.
func (d *DB) MailRuleRoute(ctx context.Context, accountID string, pass rules.Pass) (rules.Routing, AccountMailSource) {
	in, source := d.FeatureInputs(ctx, accountID, nil, features.MembershipNone)
	return rules.Route(in, pass), source
}
