package postgres

import (
	"context"
	"errors"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A departed member's data (0125; crypto-ops hygiene design §2.6, owner decision O5 A; issue
// #41). When a trust head drops a person's last record, the head's own transaction (the trust
// store's person effects) takes the person's private data with it:
//   - their owner-only conversation objects (pins, snoozes, reminders) are deleted outright, with
//     no tombstone: only the person's own devices ever read them, and those are gone;
//   - the member records whose revision their devices wrote are tombstoned under new revisions of
//     the account, so every other device that pulled them drops them too;
//   - their conversation-object operation rows go, so a later re-admission starts clean.
// Scope-visible objects they authored (comments, read indicators, assignments they set) stay,
// owner and writer unchanged: the apps show an owner or writer that no record of the trust head
// carries as a former member.

// DepartureResult counts what one ApplyPersonChange removed.
type DepartureResult struct {
	Objects    int
	Operations int
	Records    int
}

// ApplyPersonChange applies a trust head's person change in tx, the head's transaction: every
// person of present leaves the departed list (a re-admission), and every person of departed
// joins it and loses their private data. Persons are principal IDs (convobject.Person). It is
// idempotent: a departure applied again removes nothing more.
//
// tx is the secret store's, which names no tenant in single mode, so these statements key on the
// account (which determines the tenant, 0096) and leave the tenant to the row-level policy, as
// the trust head's other membership effects do.
func (r *Repository) ApplyPersonChange(ctx context.Context, tx pgx.Tx, account identity.AccountID, present, departed []string) (DepartureResult, error) {
	if r == nil || tx == nil || account.IsZero() {
		return DepartureResult{}, errors.New("node person change is unavailable")
	}
	if len(present) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM node_departed_persons WHERE account_id=$1 AND person=ANY($2::text[])`,
			account.String(), present); err != nil {
			return DepartureResult{}, err
		}
	}
	kept := make(map[string]struct{}, len(present))
	for _, person := range present {
		kept[person] = struct{}{}
	}
	persons := make([]string, 0, len(departed))
	for _, person := range departed {
		if _, ok := kept[person]; !ok && person != "" {
			persons = append(persons, person)
		}
	}
	sort.Strings(persons)
	var total DepartureResult
	for i, person := range persons {
		if i > 0 && persons[i-1] == person {
			continue
		}
		result, err := r.eraseDepartedPerson(ctx, tx, account, person)
		if err != nil {
			return DepartureResult{}, err
		}
		total.Objects += result.Objects
		total.Operations += result.Operations
		total.Records += result.Records
	}
	return total, nil
}

func (r *Repository) eraseDepartedPerson(ctx context.Context, tx pgx.Tx, account identity.AccountID, person string) (DepartureResult, error) {
	if len(person) > 64 {
		return DepartureResult{}, errors.New("node person change is invalid")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_departed_persons(account_id,person) VALUES($1,$2) ON CONFLICT DO NOTHING`, account.String(), person); err != nil {
		return DepartureResult{}, err
	}
	var result DepartureResult
	objects, err := tx.Exec(ctx, `DELETE FROM node_conversation_objects WHERE account_id=$1 AND owner=$2 AND visibility='owner'`,
		account.String(), person)
	if err != nil {
		return DepartureResult{}, err
	}
	result.Objects = int(objects.RowsAffected())
	operations, err := tx.Exec(ctx, `DELETE FROM node_conversation_object_operations WHERE account_id=$1 AND writer=$2`,
		account.String(), person)
	if err != nil {
		return DepartureResult{}, err
	}
	result.Operations = int(operations.RowsAffected())
	records, err := r.tombstoneDepartedRecords(ctx, tx, account, person)
	if err != nil {
		return DepartureResult{}, err
	}
	result.Records = records
	return result, nil
}

// tombstoneDepartedRecords tombstones every live member record whose revision person's devices
// wrote, each under the next revision of the account, in the order they were written. The
// head row lock orders it with every member-record write.
func (r *Repository) tombstoneDepartedRecords(ctx context.Context, tx pgx.Tx, account identity.AccountID, person string) (int, error) {
	// An account without a head row has never stored a member record.
	var head int64
	err := tx.QueryRow(ctx, "SELECT revision FROM node_user_record_heads WHERE account_id=$1 FOR UPDATE", account.String()).Scan(&head)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	rows, err := tx.Query(ctx, `SELECT kind,record_id FROM node_user_records
		WHERE account_id=$1 AND updated_by_person=$2 AND NOT deleted ORDER BY revision`, account.String(), person)
	if err != nil {
		return 0, err
	}
	type key struct{ kind, recordID string }
	var targets []key
	for rows.Next() {
		var target key
		if err := rows.Scan(&target.kind, &target.recordID); err != nil {
			rows.Close()
			return 0, err
		}
		targets = append(targets, target)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(targets) == 0 {
		return 0, nil
	}
	for _, target := range targets {
		head++
		if _, err := tx.Exec(ctx, `UPDATE node_user_records SET revision=$4,payload=NULL,payload_sealed=NULL,deleted=TRUE,updated_at=clock_timestamp(),updated_by_person=NULL
			WHERE account_id=$1 AND kind=$2 AND record_id=$3`, account.String(), target.kind, target.recordID, head); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE node_user_record_heads SET revision=$2 WHERE account_id=$1", account.String(), head); err != nil {
		return 0, err
	}
	return len(targets), nil
}

// refuseDepartedWriter answers refusal when person (a principal ID; empty is the Node) is on the
// account's departed list: a request admitted against the head before the person's departure
// must not leave new data of theirs behind it. The two transactions are SERIALIZABLE, so when
// they overlap one is retried and sees the other.
func (r *Repository) refuseDepartedWriter(ctx context.Context, tx pgx.Tx, account identity.AccountID, person string, refusal error) error {
	if person == "" {
		return nil
	}
	var departed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_departed_persons WHERE tenant_id=plainpost_current_tenant() AND account_id=$1 AND person=$2)`,
		account.String(), person).Scan(&departed); err != nil {
		return err
	}
	if departed {
		return refusal
	}
	return nil
}
