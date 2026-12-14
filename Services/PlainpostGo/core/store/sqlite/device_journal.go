package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// The device engine's mutation journal (core_mutations, P4-d2): the core's half of Swift's durable_jobs, for the
// mail kinds (mailbox-flag → seen, mailbox-archive → ruleMove, approved-delivery → approvedDelivery) and for
// interactive mailbox actions while they run (action). A row is queued, claimed (running), and finished in the
// transaction of its local write; a row left running by a crash is handed back on the next open (RecoverRunning).

// Mutation kinds.
const (
	MutationAction           = "action"
	MutationSeen             = "seen"
	MutationRuleMove         = "ruleMove"
	MutationApprovedDelivery = "approvedDelivery"
	// MutationServerDraftErase erases a draft's server copy (P4-d3, device_server_drafts.go).
	MutationServerDraftErase = "serverDraftErase"
	// MutationCalendarMail is a calendar iMIP message in the device outbox (phase 7 P7-e1, core/engine/device
	// SubmitPreparedMIME): keyed "calendar-mail:<submission ID>", due at once, never replaced once ended.
	MutationCalendarMail = "calendarMail"
	// MutationSentCopy APPENDs a sent message's exact bytes to Sent after the APPEND right after the send failed
	// (core/engine/device sentCopy): keyed "sent-copy:<message ID>", enqueued with the local Sent copy (RecordSent).
	MutationSentCopy = "sentCopyAppend"
)

// Mutation states.
const (
	MutationQueued    = "queued"
	MutationRunning   = "running"
	MutationCompleted = "completed"
	MutationFailed    = "failed"
	MutationUncertain = "uncertain"
	MutationCancelled = "cancelled"
)

// Mutation is one core_mutations row.
type Mutation struct {
	ID             string
	Kind           string
	AccountID      string
	MessageID      string
	IdempotencyKey string
	PayloadJSON    string
	State          string
	Attempt        int
	MaxAttempts    int
	AvailableAt    float64
	LastError      string
}

// EnqueueMutation inserts a queued row unless one with its idempotency key exists (then that row is returned).
// A terminal row with the key is replaced when replaceTerminal (Swift's replaceTerminalDuplicate).
func (d *DB) EnqueueMutation(ctx context.Context, m Mutation, replaceTerminal bool) (Mutation, bool, error) {
	var out Mutation
	var inserted bool
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var err error
		out, inserted, err = enqueueMutation(ctx, tx, m, replaceTerminal)
		return err
	})
	return out, inserted, err
}

// EnqueueMutationRetryingFailed is EnqueueMutation that puts a failed row with the key back in the queue (attempts
// from zero; no other terminal state): a seen push that ran out of attempts while the device was offline is tried
// again at the next pass, instead of its intent overriding the server's \Seen for good (R4 go-core 3). The row is
// reused, not retired, so a long time offline doesn't pile rows up. A completed row stays: the push reached the
// server, and the next sync observes it.
func (d *DB) EnqueueMutationRetryingFailed(ctx context.Context, m Mutation) (Mutation, bool, error) {
	var out Mutation
	var inserted bool
	err := d.Update(ctx, func(tx *sql.Tx) error {
		existing, found, err := mutationByKey(ctx, tx, m.IdempotencyKey)
		if err != nil {
			return err
		}
		if found && existing.State == MutationFailed {
			now := nowSeconds()
			if _, err := tx.ExecContext(ctx, `UPDATE core_mutations SET state = 'queued', attempt = 0, available_at = ?, updated_at = ? WHERE id = ?`,
				now, now, existing.ID); err != nil {
				return err
			}
			existing.State, existing.Attempt, existing.AvailableAt = MutationQueued, 0, now
			out, inserted = existing, true
			return nil
		}
		out, inserted, err = enqueueMutation(ctx, tx, m, false)
		return err
	})
	return out, inserted, err
}

func enqueueMutation(ctx context.Context, tx sqlTx, m Mutation, replaceTerminal bool) (Mutation, bool, error) {
	existing, found, err := mutationByKey(ctx, tx, m.IdempotencyKey)
	if err != nil {
		return Mutation{}, false, err
	}
	if found {
		terminal := existing.State != MutationQueued && existing.State != MutationRunning
		if !(replaceTerminal && terminal) {
			return existing, false, nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE core_mutations SET idempotency_key = 'retired:' || id || ':' || idempotency_key WHERE id = ?`, existing.ID); err != nil {
			return Mutation{}, false, err
		}
	}
	if m.ID == "" {
		m.ID = "mut_" + uuid.NewString()
	}
	if m.MaxAttempts <= 0 {
		m.MaxAttempts = 5
	}
	if m.State == "" {
		m.State = MutationQueued
	}
	now := nowSeconds()
	if m.AvailableAt == 0 {
		m.AvailableAt = now
	}
	var message any
	if m.MessageID != "" {
		message = m.MessageID
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO core_mutations (id, kind, account_id, message_id, idempotency_key, payload_json, state,
            attempt, max_attempts, available_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Kind, m.AccountID, message, m.IdempotencyKey, m.PayloadJSON, m.State, m.Attempt, m.MaxAttempts, m.AvailableAt, now, now); err != nil {
		return Mutation{}, false, err
	}
	return m, true, nil
}

const mutationColumns = `id, kind, account_id, COALESCE(message_id, ''), idempotency_key, payload_json, state, attempt, max_attempts, available_at, COALESCE(last_error, '')`

func scanMutation(scan func(...any) error) (Mutation, error) {
	var m Mutation
	err := scan(&m.ID, &m.Kind, &m.AccountID, &m.MessageID, &m.IdempotencyKey, &m.PayloadJSON, &m.State, &m.Attempt, &m.MaxAttempts, &m.AvailableAt, &m.LastError)
	return m, err
}

func mutationByKey(ctx context.Context, tx sqlTx, key string) (Mutation, bool, error) {
	m, err := scanMutation(tx.QueryRowContext(ctx, `SELECT `+mutationColumns+` FROM core_mutations WHERE idempotency_key = ?`, key).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Mutation{}, false, nil
	}
	return m, err == nil, err
}

// MutationByKey reads the row with an idempotency key (a calendar message's, core/engine/device).
func (d *DB) MutationByKey(ctx context.Context, key string) (Mutation, bool, error) {
	m, err := scanMutation(d.queryRow(ctx, `SELECT `+mutationColumns+` FROM core_mutations WHERE idempotency_key = ?`, key).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Mutation{}, false, nil
	}
	return m, err == nil, err
}

// MutationByID reads one row.
func (d *DB) MutationByID(ctx context.Context, id string) (Mutation, bool, error) {
	m, err := scanMutation(d.queryRow(ctx, `SELECT `+mutationColumns+` FROM core_mutations WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Mutation{}, false, nil
	}
	return m, err == nil, err
}

// Mutations lists rows in a state ("" = all), oldest first (tests and diagnostics).
func (d *DB) Mutations(ctx context.Context, state string) ([]Mutation, error) {
	rows, err := d.query(ctx, `SELECT `+mutationColumns+` FROM core_mutations WHERE (? = '' OR state = ?) ORDER BY created_at, id`, state, state)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Mutation
	for rows.Next() {
		m, err := scanMutation(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ClaimDueMutation claims the oldest queued row available by now: running, attempt + 1.
func (d *DB) ClaimDueMutation(ctx context.Context, now time.Time) (Mutation, bool, error) {
	var out Mutation
	var found bool
	err := d.Update(ctx, func(tx *sql.Tx) error {
		m, err := scanMutation(tx.QueryRowContext(ctx, `SELECT `+mutationColumns+` FROM core_mutations
            WHERE state = 'queued' AND available_at <= ? ORDER BY available_at, created_at, id LIMIT 1`, TimeSeconds(now)).Scan)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE core_mutations SET state = 'running', attempt = attempt + 1, updated_at = ? WHERE id = ?`, nowSeconds(), m.ID); err != nil {
			return err
		}
		m.State, m.Attempt = MutationRunning, m.Attempt+1
		out, found = m, true
		return nil
	})
	return out, found, err
}

// NextMutationDue is when the next queued row becomes available (ok false when none is queued).
func (d *DB) NextMutationDue(ctx context.Context) (time.Time, bool, error) {
	var at sql.NullFloat64
	if err := d.queryRow(ctx, `SELECT MIN(available_at) FROM core_mutations WHERE state = 'queued'`).Scan(&at); err != nil {
		return time.Time{}, false, err
	}
	if !at.Valid {
		return time.Time{}, false, nil
	}
	return time.Unix(0, int64(at.Float64*1e9)), true, nil
}

// FinishMutation sets a terminal state.
func (d *DB) FinishMutation(ctx context.Context, id, state, message string) error {
	return d.Update(ctx, func(tx *sql.Tx) error { return finishMutation(ctx, tx, id, state, message) })
}

func finishMutation(ctx context.Context, tx sqlTx, id, state, message string) error {
	var last any
	if message != "" {
		last = message
	}
	_, err := tx.ExecContext(ctx, `UPDATE core_mutations SET state = ?, last_error = COALESCE(?, last_error), updated_at = ? WHERE id = ?`, state, last, nowSeconds(), id)
	return err
}

// RetryMutation puts a running row back in the queue at at, with its error.
func (d *DB) RetryMutation(ctx context.Context, id string, at time.Time, message string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE core_mutations SET state = 'queued', available_at = ?, last_error = ?, updated_at = ? WHERE id = ? AND state = 'running'`,
		TimeSeconds(at), message, nowSeconds(), id)
	return err
}

// DeferMutation puts a running row back in the queue at at, with its error, and gives back the attempt its claim took
// (the run never got to try: a pre-send check that can't answer yet).
func (d *DB) DeferMutation(ctx context.Context, id string, at time.Time, message string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE core_mutations SET state = 'queued', attempt = max(attempt - 1, 0), available_at = ?, last_error = ?, updated_at = ? WHERE id = ? AND state = 'running'`,
		TimeSeconds(at), message, nowSeconds(), id)
	return err
}

// RecoverRunning hands back the rows a crash left running (at open, before the runner starts). Interactive
// actions, seen pushes and rule moves are queued again (each re-checks its state first, and a retried
// move whose copy is gone is a no-op the next sync reconciles). An approved delivery that was running may have
// crossed the SMTP acceptance boundary: it becomes uncertain, its request delivery_uncertain (Swift's
// markExpiredApprovedDeliveriesUncertain), never resent.
func (d *DB) RecoverRunning(ctx context.Context) (requeued int, uncertain []Mutation, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+mutationColumns+` FROM core_mutations WHERE state = 'running'`)
		if err != nil {
			return err
		}
		var running []Mutation
		for rows.Next() {
			m, err := scanMutation(rows.Scan)
			if err != nil {
				rows.Close()
				return err
			}
			running = append(running, m)
		}
		rows.Close()
		now := nowSeconds()
		for _, m := range running {
			if m.Kind == MutationApprovedDelivery || m.Kind == MutationCalendarMail {
				if _, err := tx.ExecContext(ctx, `UPDATE core_mutations SET state = 'uncertain', last_error = ?, updated_at = ? WHERE id = ?`,
					"Delivery may have crossed the SMTP acceptance boundary before restart.", now, m.ID); err != nil {
					return err
				}
				uncertain = append(uncertain, m)
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE core_mutations SET state = 'queued', available_at = ?, updated_at = ? WHERE id = ?`, now, now, m.ID); err != nil {
				return err
			}
			requeued++
		}
		return nil
	})
	return requeued, uncertain, err
}
