package sqlite

import (
	"context"
	"database/sql"
	"strings"
)

// ActionTargetState is one stored message as the action contract's executor (core/actions, agent-actions slice 5)
// reads it before it changes anything: its account, the folder its copy is shown in, its read and flag state and the
// labels it carries (an assignment of any source the message isn't excluded from). The inverse of the change is
// computed from it (actionpolicy.Inverse).
type ActionTargetState struct {
	ID        string
	AccountID string
	Mailbox   string
	Seen      bool
	Flagged   bool
	LabelIDs  []string
}

// actionTargetChunk keeps each IN list under SQLite's bound-parameter limit.
const actionTargetChunk = 500

// ActionTargetStates are the stored messages among ids, in ids' order (an ID named twice once): those not deleted, and
// those a queued change hides until it settles (the journal shows a removal by marking its message deleted, keeping
// its folder), so a re-submit of the change, or its inverse inside the undo window, still finds them. An ID no such
// message has is left out, as is a message of an account whose purge is pending. Labels are sorted.
func (d *DB) ActionTargetStates(ctx context.Context, ids []string) ([]ActionTargetState, error) {
	found := map[string]*ActionTargetState{}
	for start := 0; start < len(ids); start += actionTargetChunk {
		chunk := ids[start:min(start+actionTargetChunk, len(ids))]
		marks := strings.TrimSuffix(strings.Repeat("?, ", len(chunk)), ", ")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if err := d.scanActionTargets(ctx, found, `SELECT id, COALESCE(account_id, ''), mailbox_path, is_seen, is_flagged
			FROM messages WHERE id IN (`+marks+`) AND `+visible("")+` AND (is_deleted = 0
				OR EXISTS (SELECT 1 FROM mail_queued_changes q WHERE q.message_id = messages.id))`, args); err != nil {
			return nil, err
		}
		rows, err := d.query(ctx, `SELECT DISTINCT a.message_id, a.label_id FROM message_label_assignments a
			WHERE a.message_id IN (`+marks+`) AND NOT EXISTS (SELECT 1 FROM message_label_exclusions e
				WHERE e.message_id = a.message_id AND e.label_id = a.label_id)
			ORDER BY a.message_id, a.label_id`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var messageID, labelID string
			if err := rows.Scan(&messageID, &labelID); err != nil {
				rows.Close()
				return nil, err
			}
			if state := found[messageID]; state != nil {
				state.LabelIDs = append(state.LabelIDs, labelID)
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]ActionTargetState, 0, len(found))
	for _, id := range ids {
		if state := found[id]; state != nil {
			out = append(out, *state)
			delete(found, id)
		}
	}
	return out, nil
}

func (d *DB) scanActionTargets(ctx context.Context, found map[string]*ActionTargetState, query string, args []any) error {
	rows, err := d.query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var state ActionTargetState
		var seen, flagged sql.NullBool
		if err := rows.Scan(&state.ID, &state.AccountID, &state.Mailbox, &seen, &flagged); err != nil {
			return err
		}
		state.Seen, state.Flagged = seen.Bool, flagged.Bool
		found[state.ID] = &state
	}
	return rows.Err()
}
