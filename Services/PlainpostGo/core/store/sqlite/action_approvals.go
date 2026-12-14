package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// The approval queue (agent-actions #71; schema 26: action_approvals). core/actions holds a change a PerformAction's
// queue verdict gave (HoldActionApproval), lists the queue for the apps (ActionApprovals), and moves a held change on
// a person's answer or its expiry (AnswerActionApproval, ExpireActionApprovals, RecordActionApprovalResult). Every
// write logs an approvalChanged change with the approvals it touched, in its transaction, so both apps' queues follow
// the change log without polling. The rules of what may be held and answered are core/actions'; the store keeps the
// rows and the transitions that need them (one hold per key, the bounds, waiting → answered once).

// ChangeApprovalChanged is the core_changes kind of an approval queue write: its ids are approval IDs. It names no
// message, draft, label, account or operation; the apps reload their approval queue on it.
const ChangeApprovalChanged = "approvalChanged"

// The approval states (actionApprovalState).
const (
	ApprovalWaiting  = "waiting"
	ApprovalApproved = "approved"
	ApprovalDenied   = "denied"
	ApprovalExpired  = "expired"
	ApprovalRefused  = "refused"
)

// ApprovalRetention is how long an answered or expired approval stays listed (seconds): it is dropped at the next hold
// after that.
const ApprovalRetention = 30 * 24 * 60 * 60

var (
	// ErrApprovalKeyReused: the approval ID (its request's idempotency key) held another action or actor.
	ErrApprovalKeyReused = errors.New("core store: the idempotency key already held another action")
	// ErrApprovalQueueFull: as many changes as allowed are waiting, for the owner or in all.
	ErrApprovalQueueFull = errors.New("core store: the approval queue is full")
	// ErrApprovalNotFound: no approval has the ID.
	ErrApprovalNotFound = errors.New("core store: no approval has this ID")
	// ErrApprovalNotWaiting: the approval was answered, or expired, before this answer.
	ErrApprovalNotWaiting = errors.New("core store: the approval isn't waiting for an answer")
	// ErrApprovalResultKept: the approved run's result was kept already (another run of it answered first).
	ErrApprovalResultKept = errors.New("core store: the approved run's result is kept already")
)

// ActionApprovalRecord is one action_approvals row. Action, Actor, Context, Card, ExpectedSources, AnsweredBy and
// Result are JSON as the core wrote them; Selection nil is every proposed target. Times are seconds since 1970.
type ActionApprovalRecord struct {
	ApprovalID      string
	Fingerprint     string
	ActionID        string
	Action          string
	Actor           string
	Owner           string
	GrantLabel      *string
	Reason          *string
	Context         string
	Card            string
	AccountIDs      []string
	ExpectedSources *string
	UndoTitle       *string
	UndoWindowMs    *int64
	CreatedAt       float64
	ExpiresAt       float64
	State           string
	AnsweredAt      *float64
	AnsweredBy      *string
	Selection       []string
	Result          *string
	Refusal         *string
	// RunKey is the idempotency key the approved run takes (written with the approval; the core's, never listed).
	RunKey *string
}

// StateAt is the record's state at now: a waiting one past its expiry reads expired.
func (r ActionApprovalRecord) StateAt(now float64) string {
	if r.State == ApprovalWaiting && r.ExpiresAt <= now {
		return ApprovalExpired
	}
	return r.State
}

// ApprovalHold is HoldActionApproval's write: the record, the most waiting per owner and in all, and now.
type ApprovalHold struct {
	Record      ActionApprovalRecord
	MaxPerOwner int
	MaxWaiting  int
	Now         float64
}

const actionApprovalColumns = `approval_id, fingerprint, action_id, action, actor, owner, grant_label, reason, context, card,
	account_ids, expected_sources, undo_title, undo_window_ms, created_at, expires_at, state, answered_at, answered_by,
	selection, result, refusal, run_key`

func scanActionApproval(row rowScanner) (ActionApprovalRecord, error) {
	var r ActionApprovalRecord
	var accounts string
	var grantLabel, reason, expected, undoTitle, answeredBy, selection, result, refusal, runKey sql.NullString
	var undoWindow sql.NullInt64
	var answeredAt sql.NullFloat64
	if err := row.Scan(&r.ApprovalID, &r.Fingerprint, &r.ActionID, &r.Action, &r.Actor, &r.Owner, &grantLabel, &reason,
		&r.Context, &r.Card, &accounts, &expected, &undoTitle, &undoWindow, &r.CreatedAt, &r.ExpiresAt, &r.State,
		&answeredAt, &answeredBy, &selection, &result, &refusal, &runKey); err != nil {
		return r, err
	}
	if err := json.Unmarshal([]byte(accounts), &r.AccountIDs); err != nil {
		return r, fmt.Errorf("core store: approval account_ids: %w", err)
	}
	if r.AccountIDs == nil {
		r.AccountIDs = []string{}
	}
	if selection.Valid {
		if err := json.Unmarshal([]byte(selection.String), &r.Selection); err != nil {
			return r, fmt.Errorf("core store: approval selection: %w", err)
		}
	}
	text := func(v sql.NullString) *string {
		if !v.Valid {
			return nil
		}
		s := v.String
		return &s
	}
	r.GrantLabel, r.Reason, r.ExpectedSources, r.UndoTitle = text(grantLabel), text(reason), text(expected), text(undoTitle)
	r.AnsweredBy, r.Result, r.Refusal, r.RunKey = text(answeredBy), text(result), text(refusal), text(runKey)
	if undoWindow.Valid {
		v := undoWindow.Int64
		r.UndoWindowMs = &v
	}
	if answeredAt.Valid {
		v := answeredAt.Float64
		r.AnsweredAt = &v
	}
	return r, nil
}

func approvalByID(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (*ActionApprovalRecord, error) {
	r, err := scanActionApproval(q.QueryRowContext(ctx, `SELECT `+actionApprovalColumns+` FROM action_approvals WHERE approval_id = ?`, id))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("core store: approval: %w", err)
	}
	return &r, nil
}

// expireWaiting moves every waiting approval past its expiry to expired in tx, logging one change for them.
func expireWaiting(ctx context.Context, tx *sql.Tx, now float64) (int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT approval_id FROM action_approvals WHERE state = 'waiting' AND expires_at <= ?
        ORDER BY approval_id`, now)
	if err != nil {
		return 0, fmt.Errorf("core store: expire approvals: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(ids) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE action_approvals SET state = 'expired' WHERE state = 'waiting' AND expires_at <= ?`, now); err != nil {
			return 0, fmt.Errorf("core store: expire approvals: %w", err)
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	return AppendChange(ctx, tx, ChangeApprovalChanged, ids)
}

// HoldActionApproval holds hold.Record (state waiting) and answers it, with the seq of the change it logged (0 when
// nothing was written). In one transaction it first expires the waiting approvals past their expiry and drops those
// answered or expired more than ApprovalRetention ago. The same ID with the same fingerprint (a retry), as an approval
// or a repeated request's key, answers the stored record and writes nothing; with another fingerprint it is
// ErrApprovalKeyReused. A waiting approval of the same owner with the same action (an identical proposal) answers that
// one, the ID kept as its key (action_approval_keys). More than MaxPerOwner waiting for the record's owner, or
// MaxWaiting in all, is ErrApprovalQueueFull.
func (d *DB) HoldActionApproval(ctx context.Context, hold ApprovalHold) (ActionApprovalRecord, int64, error) {
	var out ActionApprovalRecord
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		expired, err := expireWaiting(ctx, tx, hold.Now)
		if err != nil {
			return err
		}
		seq = expired
		if _, err := tx.ExecContext(ctx, `DELETE FROM action_approvals WHERE state <> 'waiting'
            AND COALESCE(answered_at, expires_at) < ?`, hold.Now-ApprovalRetention); err != nil {
			return fmt.Errorf("core store: prune approvals: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM action_approval_keys
            WHERE approval_id NOT IN (SELECT approval_id FROM action_approvals)`); err != nil {
			return fmt.Errorf("core store: prune approval keys: %w", err)
		}
		existing, print, err := heldByKey(ctx, tx, hold.Record.ApprovalID)
		if err != nil {
			return err
		}
		if existing != nil {
			if print != hold.Record.Fingerprint {
				return ErrApprovalKeyReused
			}
			out = *existing
			return nil
		}
		// The same proposal from the same owner while one waits (an agent repeating its call) is that one: the key
		// answers it from here on.
		same, err := scanActionApproval(tx.QueryRowContext(ctx, `SELECT `+actionApprovalColumns+` FROM action_approvals
            WHERE state = 'waiting' AND expires_at > ? AND owner = ? AND action_id = ? AND action = ?
            ORDER BY created_at, approval_id LIMIT 1`, hold.Now, hold.Record.Owner, hold.Record.ActionID, hold.Record.Action))
		switch {
		case err == nil:
			if _, err := tx.ExecContext(ctx, `INSERT INTO action_approval_keys (approval_key, approval_id, fingerprint)
                VALUES (?, ?, ?)`, hold.Record.ApprovalID, same.ApprovalID, hold.Record.Fingerprint); err != nil {
				return fmt.Errorf("core store: approval key: %w", err)
			}
			out = same
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("core store: approval: %w", err)
		}
		var owned, waiting int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(owner = ?), 0), COUNT(*) FROM action_approvals
            WHERE state = 'waiting'`, hold.Record.Owner).Scan(&owned, &waiting); err != nil {
			return fmt.Errorf("core store: count approvals: %w", err)
		}
		if owned >= hold.MaxPerOwner || waiting >= hold.MaxWaiting {
			return ErrApprovalQueueFull
		}
		r := hold.Record
		r.State = ApprovalWaiting
		accounts, err := json.Marshal(approvalIDList(r.AccountIDs))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO action_approvals (approval_id, fingerprint, action_id, action, actor,
            owner, grant_label, reason, context, card, account_ids, expected_sources, undo_title, undo_window_ms, created_at,
            expires_at, state) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'waiting')`,
			r.ApprovalID, r.Fingerprint, r.ActionID, r.Action, r.Actor, r.Owner, r.GrantLabel, r.Reason, r.Context, r.Card,
			string(accounts), r.ExpectedSources, r.UndoTitle, r.UndoWindowMs, r.CreatedAt, r.ExpiresAt); err != nil {
			return fmt.Errorf("core store: hold approval: %w", err)
		}
		if seq, err = AppendChange(ctx, tx, ChangeApprovalChanged, []string{r.ApprovalID}); err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, seq, err
}

// heldByKey is the approval an approval ID (a request's key) holds: its own record, or the record a repeated
// request's key answers, with the fingerprint the key held (nil when the key holds none).
func heldByKey(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (*ActionApprovalRecord, string, error) {
	own, err := approvalByID(ctx, q, id)
	if err != nil || own != nil {
		if own == nil {
			return nil, "", err
		}
		return own, own.Fingerprint, nil
	}
	var target, print string
	switch err := q.QueryRowContext(ctx, `SELECT approval_id, fingerprint FROM action_approval_keys WHERE approval_key = ?`, id).
		Scan(&target, &print); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, "", nil
	case err != nil:
		return nil, "", fmt.Errorf("core store: approval key: %w", err)
	}
	r, err := approvalByID(ctx, q, target)
	if err != nil || r == nil {
		return nil, "", err
	}
	return r, print, nil
}

// HeldActionApproval is the approval the request whose approval ID is id holds (its own, or the one its identical
// proposal joined), with the fingerprint it held; nil when it holds none.
func (d *DB) HeldActionApproval(ctx context.Context, id string) (*ActionApprovalRecord, string, error) {
	var out *ActionApprovalRecord
	var print string
	err := d.readTx(ctx, func(q outboxQuerier) error {
		var err error
		out, print, err = heldByKey(ctx, q, id)
		return err
	})
	return out, print, err
}

func approvalIDList(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}

// ActionApproval is the approval with the ID, nil when there is none.
func (d *DB) ActionApproval(ctx context.Context, id string) (*ActionApprovalRecord, error) {
	var out *ActionApprovalRecord
	err := d.readTx(ctx, func(q outboxQuerier) error {
		r, err := approvalByID(ctx, q, id)
		out = r
		return err
	})
	return out, err
}

// ActionApprovals lists the approvals newest first, at most limit: those with ids alone when ids is given, and those
// whose state at now is in states when states is given.
func (d *DB) ActionApprovals(ctx context.Context, ids, states []string, limit int, now float64) ([]ActionApprovalRecord, error) {
	query := `SELECT ` + actionApprovalColumns + ` FROM action_approvals`
	var args []any
	if len(ids) > 0 {
		query += ` WHERE approval_id IN (SELECT value FROM json_each(?))`
		args = append(args, jsonList(ids))
	}
	query += ` ORDER BY created_at DESC, approval_id`
	out := []ActionApprovalRecord{}
	err := d.readTx(ctx, func(q outboxQuerier) error {
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() && len(out) < limit {
			r, err := scanActionApproval(rows)
			if err != nil {
				return err
			}
			if len(states) > 0 && !containsString(states, r.StateAt(now)) {
				continue
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("core store: approvals: %w", err)
	}
	return out, nil
}

// ApprovalAnswer moves one waiting approval: to State (approved, denied or refused) at AnsweredAt by AnsweredBy
// (actor JSON), keeping Selection, Refusal and an approval's RunKey. Now is seconds since 1970.
type ApprovalAnswer struct {
	ApprovalID string
	State      string
	AnsweredBy string
	Selection  []string
	Refusal    string
	RunKey     string
	Now        float64
}

// AnswerActionApproval moves a waiting, unexpired approval to answer.State, once: a second answer, or one to an
// approval past its expiry (which it marks expired), is ErrApprovalNotWaiting; an unknown ID ErrApprovalNotFound.
// Answers the record as written and the seq of the change it logged.
func (d *DB) AnswerActionApproval(ctx context.Context, answer ApprovalAnswer) (ActionApprovalRecord, int64, error) {
	var out ActionApprovalRecord
	var seq int64
	var notWaiting bool
	err := d.Update(ctx, func(tx *sql.Tx) error {
		expired, err := expireWaiting(ctx, tx, answer.Now)
		if err != nil {
			return err
		}
		seq = expired
		var selection, refusal any
		if answer.Selection != nil {
			text, err := json.Marshal(answer.Selection)
			if err != nil {
				return err
			}
			selection = string(text)
		}
		if answer.Refusal != "" {
			refusal = answer.Refusal
		}
		var runKey any
		if answer.RunKey != "" {
			runKey = answer.RunKey
		}
		result, err := tx.ExecContext(ctx, `UPDATE action_approvals SET state = ?, answered_at = ?, answered_by = ?,
            selection = ?, refusal = ?, run_key = ? WHERE approval_id = ? AND state = 'waiting' AND expires_at > ?`,
			answer.State, answer.Now, answer.AnsweredBy, selection, refusal, runKey, answer.ApprovalID, answer.Now)
		if err != nil {
			return fmt.Errorf("core store: answer approval: %w", err)
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 1 {
			if seq, err = AppendChange(ctx, tx, ChangeApprovalChanged, []string{answer.ApprovalID}); err != nil {
				return err
			}
		} else {
			notWaiting = true
		}
		r, err := approvalByID(ctx, tx, answer.ApprovalID)
		if err != nil {
			return err
		}
		if r == nil {
			return ErrApprovalNotFound
		}
		out = *r
		return nil
	})
	if err == nil && notWaiting {
		// The expiry (if any) is committed; the answer wasn't.
		return out, seq, ErrApprovalNotWaiting
	}
	return out, seq, err
}

// RecordActionApprovalResult keeps an approved run's ActionResult (JSON) on its approval, once, and logs the change:
// an approval whose result was kept already is ErrApprovalResultKept (the first run's stands), one not approved
// ErrApprovalNotWaiting.
func (d *DB) RecordActionApprovalResult(ctx context.Context, id, result string) (int64, error) {
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE action_approvals SET result = ? WHERE approval_id = ? AND state = 'approved'
            AND result IS NULL`, result, id)
		if err != nil {
			return fmt.Errorf("core store: approval result: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			if err != nil {
				return err
			}
			var kept bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM action_approvals WHERE approval_id = ?
                AND state = 'approved' AND result IS NOT NULL)`, id).Scan(&kept); err != nil {
				return err
			}
			if kept {
				return ErrApprovalResultKept
			}
			return ErrApprovalNotWaiting
		}
		seq, err = AppendChange(ctx, tx, ChangeApprovalChanged, []string{id})
		return err
	})
	return seq, err
}

// ExpireActionApprovals moves every waiting approval past its expiry at now to expired, logging the change (0: none).
func (d *DB) ExpireActionApprovals(ctx context.Context, now float64) (int64, error) {
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var err error
		seq, err = expireWaiting(ctx, tx, now)
		return err
	})
	return seq, err
}
