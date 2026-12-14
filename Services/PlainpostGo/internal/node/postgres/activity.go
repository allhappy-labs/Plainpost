package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/activity"
	wire "github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

// activityAppendLimit bounds one append: an operation names at most 200 messages, and
// set_labels may record two actions for each.
const activityAppendLimit = 512

var _ activity.Log = (*Repository)(nil)

// AppendActivity appends records to account's activity log (node_activity, 0124) in one
// transaction. A record whose (operation, action, target) the log already holds is
// skipped, so a replay or a retry after a failure appends nothing twice.
func (r *Repository) AppendActivity(ctx context.Context, account identity.AccountID, records []activity.Record) error {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || len(records) > activityAppendLimit {
		return errors.New("node activity append is unavailable")
	}
	if len(records) == 0 {
		return nil
	}
	var statement strings.Builder
	statement.WriteString(`INSERT INTO node_activity(account_id,at,principal_kind,principal_id,person_id,origin,run_id,grant_id,surface,action,target_kind,target_id,logical_mailbox,conversation_key,result,operation_id) VALUES`)
	arguments := make([]any, 0, len(records)*16)
	for index, record := range records {
		if err := record.Validate(); err != nil {
			return fmt.Errorf("node activity append: %w", err)
		}
		if index > 0 {
			statement.WriteByte(',')
		}
		base := len(arguments)
		statement.WriteByte('(')
		for column := 1; column <= 16; column++ {
			if column > 1 {
				statement.WriteByte(',')
			}
			fmt.Fprintf(&statement, "$%d", base+column)
		}
		statement.WriteByte(')')
		actor, target := record.Actor, record.Target
		var logical []byte
		if target.LogicalMailboxID != (identity.LogicalMailboxID{}) {
			logical = target.LogicalMailboxID.Bytes()
		}
		arguments = append(arguments, account.String(), activity.Second(record.At), string(actor.Principal), actor.PrincipalID.String(), optionalActivityUUID(actor.PersonID),
			string(actor.Origin), optionalActivityText(actor.RunID), optionalActivityUUID(actor.GrantID), optionalActivityText(actor.Surface),
			record.Action, target.Kind, target.ID, logical, optionalActivityText(target.ConversationKey), string(record.Result), optionalActivityText(record.OperationID))
	}
	statement.WriteString(` ON CONFLICT (tenant_id,account_id,operation_id,action,target_kind,target_id) WHERE operation_id IS NOT NULL DO NOTHING`)
	if _, err := r.pool.Exec(ctx, statement.String(), arguments...); err != nil {
		return fmt.Errorf("node activity append: %w", normalizeNodeError(err))
	}
	return nil
}

// ReadActivity reads account's entries after seq, oldest first, at most limit.
func (r *Repository) ReadActivity(ctx context.Context, account identity.AccountID, after uint64, limit int) ([]wire.Entry, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || limit < 1 || limit > 1000 || after > 1<<63-1 {
		return nil, errors.New("node activity read is unavailable")
	}
	rows, err := r.pool.Query(ctx, `SELECT seq,at,principal_kind,principal_id::text,coalesce(person_id::text,''),origin,coalesce(run_id,''),coalesce(grant_id::text,''),coalesce(surface,''),
  action,target_kind,target_id,logical_mailbox,coalesce(conversation_key,''),result,coalesce(operation_id,'')
FROM node_activity WHERE account_id=$1 AND seq>$2 ORDER BY seq LIMIT $3`, account.String(), int64(after), limit)
	if err != nil {
		return nil, fmt.Errorf("node activity read: %w", normalizeNodeError(err))
	}
	defer rows.Close()
	var entries []wire.Entry
	for rows.Next() {
		var (
			seq                                                int64
			at                                                 time.Time
			principal, principalID, person, origin, run, grant string
			surface, action, kind, id, conversation, result    string
			operation                                          string
			logical                                            []byte
		)
		if err := rows.Scan(&seq, &at, &principal, &principalID, &person, &origin, &run, &grant, &surface, &action, &kind, &id, &logical, &conversation, &result, &operation); err != nil {
			return nil, fmt.Errorf("node activity read: %w", err)
		}
		device, err := identity.ParseDeviceID(principalID)
		if err != nil {
			return nil, fmt.Errorf("node activity read: principal: %w", err)
		}
		entry := wire.Entry{Seq: uint64(seq), At: activity.Second(at), Action: action, Result: wire.Result(result), OperationID: operation,
			Actor:  wire.Actor{Principal: wire.Principal(principal), PrincipalID: device, Origin: wire.Origin(origin), RunID: run, Surface: surface},
			Target: wire.Target{Kind: kind, ID: id, ConversationKey: conversation}}
		if entry.Actor.PersonID, err = parseActivityUUID(person); err != nil {
			return nil, err
		}
		if entry.Actor.GrantID, err = parseActivityUUID(grant); err != nil {
			return nil, err
		}
		if logical != nil {
			if entry.Target.LogicalMailboxID, err = identity.NewLogicalMailboxID(logical); err != nil {
				return nil, fmt.Errorf("node activity read: mailbox: %w", err)
			}
		}
		if err := entry.Validate(); err != nil {
			return nil, fmt.Errorf("node activity read: %w", err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("node activity read: %w", normalizeNodeError(err))
	}
	return entries, nil
}

// ExpireActivity is the retention purge: it deletes the tenant's entries older than
// before, at most limit, and answers how many. It is one of the two deletes the
// append-only trigger lets through (plainpost.activity_purge), tenant erase the other.
func (r *Repository) ExpireActivity(ctx context.Context, before time.Time, limit int) (int64, error) {
	if r == nil || r.pool == nil || ctx == nil || before.IsZero() || limit < 1 {
		return 0, errors.New("node activity expiry is unavailable")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("node activity expiry: %w", normalizeNodeError(err))
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET LOCAL plainpost.activity_purge = 'on'"); err != nil {
		return 0, fmt.Errorf("node activity expiry: %w", normalizeNodeError(err))
	}
	tag, err := tx.Exec(ctx, `DELETE FROM node_activity AS target USING (
  SELECT tenant_id,account_id,seq FROM node_activity WHERE at < $1 ORDER BY at LIMIT $2) AS expired
WHERE target.tenant_id=expired.tenant_id AND target.account_id=expired.account_id AND target.seq=expired.seq`, before.UTC(), limit)
	if err != nil {
		return 0, fmt.Errorf("node activity expiry: %w", normalizeNodeError(err))
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("node activity expiry: %w", normalizeNodeError(err))
	}
	return tag.RowsAffected(), nil
}

func optionalActivityUUID(value [16]byte) any {
	if value == [16]byte{} {
		return nil
	}
	return uuid.UUID(value).String()
}

func optionalActivityText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func parseActivityUUID(value string) ([16]byte, error) {
	if value == "" {
		return [16]byte{}, nil
	}
	parsed, err := uuid.Parse(value)
	if err != nil {
		return [16]byte{}, fmt.Errorf("node activity read: id: %w", err)
	}
	return [16]byte(parsed), nil
}
