package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
)

// AccountAddress is a device account and its address, as the host registers it.
type AccountAddress struct {
	AccountID, Email string
}

// RescopeV1MailRules is the account ID v2 cutover's one-shot rescope for rules (conversation-state design §5.4, owner
// decision O2 A). The owner removes each account and adds it again after the release, so it takes its v2 ID
// (rules.StableAccountID); the rules scoped to it still name its v1 ID, on the Node and, once pulled again, here. A
// rule whose scope account is no account here but is the v1 ID (rules.StableAccountIDv1) of the address of one that is
// moves to that account, and its record is queued for the Node, so every device and the Node's evaluator see the new
// scope. The accounts are addresses (the host's registered accounts, which hold every account's address) and the
// Node-backed sources' provider identities. Once the Node has the rescoped records nothing matches again. True when
// a rule moved.
func (d *DB) RescopeV1MailRules(ctx context.Context, addresses []AccountAddress) (bool, error) {
	var changed bool
	err := d.Update(ctx, func(tx *sql.Tx) error {
		changed = false
		moved, err := rescopeV1MailRules(ctx, tx, addresses)
		if err != nil || !moved {
			return err
		}
		changed = true
		_, err = logDefinitions(ctx, tx, map[string]bool{DefinitionMailRules: true})
		return err
	})
	return changed, err
}

func rescopeV1MailRules(ctx context.Context, tx *sql.Tx, addresses []AccountAddress) (bool, error) {
	known := map[string]bool{}
	if err := eachRow(ctx, tx, `SELECT account_id FROM account_mail_sources`, nil, func(rows *sql.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		known[id] = true
		return nil
	}); err != nil {
		return false, err
	}
	all := append([]AccountAddress(nil), addresses...)
	if err := eachRow(ctx, tx, `SELECT account_id, provider_identity FROM account_mail_sources
        WHERE kind = 'node_backed' AND provider_identity IS NOT NULL`, nil, func(rows *sql.Rows) error {
		var a AccountAddress
		if err := rows.Scan(&a.AccountID, &a.Email); err != nil {
			return err
		}
		all = append(all, a)
		return nil
	}); err != nil {
		return false, err
	}
	// v1 ID → the account here that now holds its address. Two accounts with one v1 ID (the collision v2 ends)
	// leave it alone: which one the rule meant can't be told.
	heirs := map[string]string{}
	ambiguous := map[string]bool{}
	for _, a := range all {
		if a.AccountID == "" || a.Email == "" {
			continue
		}
		old := rules.StableAccountIDv1(a.Email)
		if old == a.AccountID || known[old] {
			continue
		}
		if heir, ok := heirs[old]; ok && heir != a.AccountID {
			ambiguous[old] = true
		}
		heirs[old] = a.AccountID
	}
	olds := make([]string, 0, len(heirs))
	for old := range heirs {
		if !ambiguous[old] {
			olds = append(olds, old)
		}
	}
	if len(olds) == 0 {
		return false, nil
	}
	sort.Strings(olds)
	b := &binder{}
	type stored struct{ id, record string }
	var found []stored
	if err := eachRow(ctx, tx, `SELECT id, record_json FROM core_mail_rules WHERE scope_account_id IN (`+b.list(olds)+`) ORDER BY id`,
		b.args, func(rows *sql.Rows) error {
			var s stored
			if err := rows.Scan(&s.id, &s.record); err != nil {
				return err
			}
			found = append(found, s)
			return nil
		}); err != nil {
		return false, err
	}
	moved := false
	for _, s := range found {
		rule, err := rules.DecodeRecord([]byte(s.record))
		if err != nil {
			continue // a stored rule this build can't read stays as it is
		}
		heir, ok := heirs[rule.Scope.AccountID]
		if rule.Scope.Type != "account" || !ok {
			continue
		}
		rule.Scope.AccountID = heir
		did, err := putRule(ctx, tx, rule)
		if err != nil {
			return false, fmt.Errorf("core store: rescope rule %s: %w", rule.ID, err)
		}
		if !did {
			continue
		}
		record, err := rules.EncodeRecord(rule)
		if err != nil {
			return false, err
		}
		node, err := localRecordNode(ctx, tx, rules.RecordKind, rule.ID, record)
		if err != nil {
			return false, err
		}
		if err := queueUserRecordChange(ctx, tx, rules.RecordKind, rule.ID, "", node, record); err != nil {
			return false, err
		}
		moved = true
	}
	return moved, nil
}
