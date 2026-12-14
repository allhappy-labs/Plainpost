package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
)

// The local job runner's table (phase 6 plan, decisions 10 and 13; P6-j): core_jobs, which core/engine/jobs runs.
// Every time here is the caller's (the runner's injected clock), never the wall clock's.

// Job kinds (core_jobs.kind).
const (
	JobKindUndoSend     = "undoSend"
	JobKindDirectSnooze = "directSnooze"
	JobKindDirectRemind = "directRemind"
	// JobKindDirectSendLater and JobKindDirectFollowUp are a Direct account's Send Later and follow-up reminder on a
	// device that declares it keeps jobs alive (Config.deviceJobs; core-account-registry design §3.1, CR-11).
	JobKindDirectSendLater = "directSendLater"
	JobKindDirectFollowUp  = "directFollowUp"
	// JobKindApprovedDelivery and JobKindDenySend are a send request's approval decision (core-account-registry
	// design §2.2, CR-4): Swift's approved-delivery and deny-send durable jobs, run by the core (delivery_jobs.go).
	JobKindApprovedDelivery = "approvedDelivery"
	JobKindDenySend         = "denySend"
)

// IsDeliveryKind reports whether kind is a send request's approval decision (approvedDelivery, denySend).
func IsDeliveryKind(kind string) bool {
	return kind == JobKindApprovedDelivery || kind == JobKindDenySend
}

// IsDirectSendKind reports whether kind is a job that sends a draft through the device outbox (ClaimUndoSend).
func IsDirectSendKind(kind string) bool {
	return kind == JobKindUndoSend || kind == JobKindDirectSendLater
}

// Job states (core_jobs.state).
const (
	JobScheduled = "scheduled"
	JobRunning   = "running"
	JobDone      = "done"
	JobFailed    = "failed"
)

// Job failure reasons (core_jobs.failure_reason), the JobFailed event's reason.
const (
	// JobFailedSourceChanged: the account's mail source moved (to a Node, P6-sw) after the job was decided. The
	// draft stays in Drafts.
	JobFailedSourceChanged = "sourceChanged"
	// JobFailedDraftMissing: the draft is gone and was not sent by this job.
	JobFailedDraftMissing = "draftMissing"
	// JobFailedDraftChanged: the stored draft is not the one the job was to send (another hash, another account).
	JobFailedDraftChanged = "draftChanged"
	// JobFailedSendUncertain: the send may have gone out; it is never sent again (DirectSendIntent uncertain).
	JobFailedSendUncertain = "sendUncertain"
	// JobFailedRefused: the provider or the core refused the send (credentials, an invalid message); a retry
	// wouldn't help.
	JobFailedRefused = "refused"
	// JobFailedSendFailed: the send failed before it reached the server on every attempt.
	JobFailedSendFailed = "sendFailed"
	// JobFailedUnsupportedKind: this build has no handler for the job's kind.
	JobFailedUnsupportedKind = "unsupportedKind"
	// JobFailedMissed: a directSendLater claimed schedule.MissedSendAfter or more after its due time (the device
	// was asleep or off). It is not sent; the draft stays in Drafts.
	JobFailedMissed = "missed"
	// JobFailedNotHandedOff: the account joined a Sync Node and the Node wouldn't take the directSendLater (a cap,
	// a refused draft). It is not sent; the draft stays in Drafts.
	JobFailedNotHandedOff = "notHandedOff"
)

// ErrJobConflict is a ScheduleJob whose job ID is already a different job's.
var ErrJobConflict = errors.New("core store: the job ID names another job")

// ErrJobNotFound is a job ID with no row.
var ErrJobNotFound = errors.New("core store: no such job")

// Job is one core_jobs row.
type Job struct {
	ID        string
	Kind      string
	AccountID string
	DueAt     time.Time
	RunAt     time.Time
	Payload   []byte
	State     string
	Attempts  int
	// ExpectedSourceGeneration is the source generation the job was decided under; nil: none.
	ExpectedSourceGeneration *int64
	CreatedAt                time.Time
	ClaimedAt                *time.Time
	FinishedAt               *time.Time
	FailureReason            string
	FailureMessage           string
}

// sameJob reports whether a and b are the same schedule (a replay of ScheduleJob).
func sameJob(a, b Job) bool {
	generation := func(g *int64) int64 {
		if g == nil {
			return -1
		}
		return *g
	}
	return a.Kind == b.Kind && a.AccountID == b.AccountID && math.Abs(TimeSeconds(a.DueAt)-TimeSeconds(b.DueAt)) < 1e-3 &&
		generation(a.ExpectedSourceGeneration) == generation(b.ExpectedSourceGeneration) && jsonEqual(a.Payload, b.Payload)
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ax, _ := json.Marshal(x)
	by, _ := json.Marshal(y)
	return string(ax) == string(by)
}

const jobColumns = `id, kind, account_id, due_at, run_at, payload_json, state, attempts, expected_source_generation, created_at,
    claimed_at, finished_at, failure_reason, failure_message`

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var j Job
	var due, run, created float64
	var payload string
	var generation sql.NullInt64
	var claimed, finished sql.NullFloat64
	var reason, message sql.NullString
	if err := row.Scan(&j.ID, &j.Kind, &j.AccountID, &due, &run, &payload, &j.State, &j.Attempts, &generation, &created,
		&claimed, &finished, &reason, &message); err != nil {
		return Job{}, err
	}
	j.DueAt, j.RunAt, j.CreatedAt, j.Payload = secondsTime(due), secondsTime(run), secondsTime(created), []byte(payload)
	if generation.Valid {
		g := generation.Int64
		j.ExpectedSourceGeneration = &g
	}
	if claimed.Valid {
		t := secondsTime(claimed.Float64)
		j.ClaimedAt = &t
	}
	if finished.Valid {
		t := secondsTime(finished.Float64)
		j.FinishedAt = &t
	}
	j.FailureReason, j.FailureMessage = reason.String, message.String
	return j, nil
}

func loadJob(ctx context.Context, q sqlTx, id string) (Job, bool, error) {
	job, err := scanJob(q.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM core_jobs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	return job, err == nil, err
}

// ScheduleJob writes job as scheduled (run at its due time) at now, after checking its fence: with an expected
// generation, the account's source row must be at it (ErrSourceChanged otherwise), so a job is never decided under a
// source that already moved. A job ID already scheduled with the same kind, account, due time, generation and
// payload is a replay: created is false and stored is the row as it is (whatever its state). Another job under the
// ID is ErrJobConflict.
func (d *DB) ScheduleJob(ctx context.Context, job Job, now time.Time) (stored Job, created bool, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		stored, created, err = scheduleJob(ctx, tx, job, now)
		return err
	})
	return stored, created, err
}

// ScheduleUnfencedJob is ScheduleJob without the fence check: the job keeps its expected generation, which its
// claim checks. A Node→Direct pull-back writes its Send Later this way before the release writes the generation it
// is fenced on (a release that never comes leaves a job whose claim fails sourceChanged, the draft kept).
func (d *DB) ScheduleUnfencedJob(ctx context.Context, job Job, now time.Time) (stored Job, created bool, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		stored, created, err = scheduleJobFenced(ctx, tx, job, now, false)
		return err
	})
	return stored, created, err
}

// scheduleJob is ScheduleJob in tx.
func scheduleJob(ctx context.Context, tx sqlTx, job Job, now time.Time) (stored Job, created bool, err error) {
	return scheduleJobFenced(ctx, tx, job, now, true)
}

func scheduleJobFenced(ctx context.Context, tx sqlTx, job Job, now time.Time, fenced bool) (stored Job, created bool, err error) {
	err = func() error {
		existing, found, err := loadJob(ctx, tx, job.ID)
		if err != nil {
			return err
		}
		if found {
			if !sameJob(existing, job) {
				return ErrJobConflict
			}
			stored = existing
			return nil
		}
		if job.ExpectedSourceGeneration != nil && fenced {
			fence := &SourceFence{AccountID: job.AccountID, Generation: *job.ExpectedSourceGeneration}
			if err := fence.check(ctx, tx); err != nil {
				return err
			}
		}
		var generation any
		if job.ExpectedSourceGeneration != nil {
			generation = *job.ExpectedSourceGeneration
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO core_jobs (id, kind, account_id, due_at, run_at, payload_json, state, attempts,
                expected_source_generation, created_at) VALUES (?, ?, ?, ?, ?, ?, 'scheduled', 0, ?, ?)`,
			job.ID, job.Kind, job.AccountID, TimeSeconds(job.DueAt), TimeSeconds(job.DueAt), string(job.Payload), generation,
			TimeSeconds(now)); err != nil {
			return err
		}
		stored, _, err = loadJob(ctx, tx, job.ID)
		created = true
		return err
	}()
	return stored, created, err
}

// CancelJob deletes a job that no claim has taken yet (state scheduled; a retry waiting is scheduled again). It
// answers whether it deleted one, and otherwise the job's state ("" when there is no such job).
func (d *DB) CancelJob(ctx context.Context, id string) (cancelled bool, state string, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		job, found, err := loadJob(ctx, tx, id)
		if err != nil || !found {
			return err
		}
		if job.State != JobScheduled {
			state = job.State
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM core_jobs WHERE id = ? AND state = 'scheduled'`, id); err != nil {
			return err
		}
		cancelled = true
		if IsDirectSnoozeKind(job.Kind) {
			// A local snooze's rows go with its job (EndDirectSnooze is the runner's way, with the end's outcome).
			return cancelDirectSnoozeRows(ctx, tx, id)
		}
		return nil
	})
	return cancelled, state, err
}

// LoadJob reads one job.
func (d *DB) LoadJob(ctx context.Context, id string) (Job, bool, error) {
	return loadJob(ctx, d.db, id)
}

// RunnableJobs answers up to limit jobs the runner takes now, by run time then ID: the scheduled ones whose run time
// has come, and every running one (a claim that a crash or a stop interrupted; the runner's passes never overlap,
// so a running row at a pass's start is never another pass's).
func (d *DB) RunnableJobs(ctx context.Context, now time.Time, limit int) ([]Job, error) {
	rows, err := d.query(ctx, `SELECT `+jobColumns+` FROM core_jobs
        WHERE state = 'running' OR (state = 'scheduled' AND run_at <= ?) ORDER BY run_at, id LIMIT ?`, TimeSeconds(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

// NextJobRun answers the earliest run time of a scheduled job (ok false: none), and whether a job is running: a
// claim that a crash or a stop interrupted, or one whose outcome the store failed to record. A running job is
// runnable at once, so the runner waits for it on a floor of its own rather than by its run time.
func (d *DB) NextJobRun(ctx context.Context) (at time.Time, ok bool, running bool, err error) {
	var seconds sql.NullFloat64
	var runningCount int64
	err = d.queryRow(ctx, `SELECT min(CASE WHEN state = 'scheduled' THEN run_at END),
        count(CASE WHEN state = 'running' THEN 1 END) FROM core_jobs`).Scan(&seconds, &runningCount)
	if err != nil {
		return time.Time{}, false, false, err
	}
	if !seconds.Valid {
		return time.Time{}, false, runningCount > 0, nil
	}
	return secondsTime(seconds.Float64), true, runningCount > 0, nil
}

// JobFilter selects Jobs' rows: by account and by state (empty: any).
type JobFilter struct {
	AccountID string
	States    []string
	Limit     int
}

// Jobs answers the jobs filter selects, by due time then ID.
func (d *DB) Jobs(ctx context.Context, filter JobFilter) ([]Job, error) {
	var where []string
	var args []any
	if filter.AccountID != "" {
		where = append(where, `account_id = ?`)
		args = append(args, filter.AccountID)
	}
	if len(filter.States) > 0 {
		where = append(where, `state IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(filter.States)), ", ")+`)`)
		for _, s := range filter.States {
			args = append(args, s)
		}
	}
	query := `SELECT ` + jobColumns + ` FROM core_jobs`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY due_at, id`
	if filter.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, filter.Limit)
	}
	rows, err := d.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

// claimJob takes a scheduled or interrupted job in tx: running, one more attempt, claimed_at kept from the first
// claim. Any other state (done, failed, gone) answers ok false.
func claimJob(ctx context.Context, tx sqlTx, id string, now time.Time) (Job, bool, error) {
	job, found, err := loadJob(ctx, tx, id)
	if err != nil || !found || (job.State != JobScheduled && job.State != JobRunning) {
		return Job{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE core_jobs SET state = 'running', attempts = attempts + 1,
            claimed_at = coalesce(claimed_at, ?) WHERE id = ?`, TimeSeconds(now), id); err != nil {
		return Job{}, false, err
	}
	job, _, err = loadJob(ctx, tx, id)
	return job, err == nil, err
}

func finishJob(ctx context.Context, tx sqlTx, id, state, reason, message string, now time.Time) error {
	var reasonArg, messageArg any
	if state == JobFailed {
		reasonArg = reason
		if message != "" {
			messageArg = message
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE core_jobs SET state = ?, finished_at = ?, failure_reason = ?, failure_message = ?
        WHERE id = ? AND state IN ('scheduled', 'running')`, state, TimeSeconds(now), reasonArg, messageArg, id)
	return err
}

// FinishJob ends a claimed job: done, or failed with reason (a JobFailed* constant) and message.
func (d *DB) FinishJob(ctx context.Context, id, state, reason, message string, now time.Time) error {
	if state != JobDone && state != JobFailed {
		return errors.New("core store: a job finishes done or failed")
	}
	return d.Update(ctx, func(tx *sql.Tx) error { return finishJob(ctx, tx, id, state, reason, message, now) })
}

// RetryJob puts a job that is to run (claimed, or one whose claim failed and rolled back) back to wait until runAt
// (its due time stays).
func (d *DB) RetryJob(ctx context.Context, id string, runAt time.Time) error {
	_, err := d.db.ExecContext(ctx, `UPDATE core_jobs SET state = 'scheduled', run_at = ? WHERE id = ? AND state IN ('scheduled', 'running')`,
		TimeSeconds(runAt), id)
	return err
}

// ReopenJob puts a claimed job back to wait until runAt without counting its claim as an attempt (its due time
// stays): a run that had to wait for something outside the job (a keychain that can't be read, a Node that can't be
// asked) isn't a failed attempt. The next claim counts the attempt it makes.
func (d *DB) ReopenJob(ctx context.Context, id string, runAt time.Time) error {
	_, err := d.db.ExecContext(ctx, `UPDATE core_jobs SET state = 'scheduled', run_at = ?, claimed_at = NULL, attempts = max(attempts - 1, 0)
        WHERE id = ? AND state = 'running'`, TimeSeconds(runAt), id)
	return err
}

// TrimFinishedJobs deletes the done and failed jobs that finished before before, except an approvedDelivery that
// failed sendUncertain: it may have sent, so it keeps holding a mail source switch and a new request for the draft
// (delivery_jobs.go), as Swift's delivery-uncertain durable job did.
func (d *DB) TrimFinishedJobs(ctx context.Context, before time.Time) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM core_jobs WHERE state IN ('done', 'failed') AND finished_at < ?
        AND NOT (kind = 'approvedDelivery' AND failure_reason = 'sendUncertain')`, TimeSeconds(before))
	return err
}

// UndoSendPayload is an undoSend or directSendLater job's payload: the draft to send, at the hash the user sent
// (scheduled), and the account's Sent folder (absent: the cached \Sent folder, else Sent).
type UndoSendPayload struct {
	DraftID      string `json:"draftID"`
	ExpectedHash string `json:"expectedHash"`
	SentMailbox  string `json:"sentMailbox,omitempty"`
}

// UndoSendClaim is what ClaimUndoSend decided.
type UndoSendClaim struct {
	Job     Job
	Payload UndoSendPayload
	// Claimed: the job is running and its send intent reserved: hand the draft to the outbox (SendDraft with the
	// job's generation).
	Claimed bool
	// AlreadySent: an earlier claim's send went out (the intent is sent); the job is done.
	AlreadySent bool
	// FailedReason, when set, is the failure the claim wrote (the job is failed).
	FailedReason  string
	FailedMessage string
	// SourceChanged: a directSendLater's source fence stopped it (the account moved to a Node). The job is still
	// running, nothing is reserved and the draft is kept; the caller ends it: handed over when the Node holds it, else
	// failed sourceChanged (FinishJob), or released to ask again (ReopenJob).
	SourceChanged bool
}

// ReleasePendingWait is how long past its due time a pulled-back Send Later waits for its account's release from
// the Node to land (SW-6); after it the job fails with sourceChanged as any other whose source moved.
const ReleasePendingWait = 10 * time.Minute

const releasePendingRetry = 30 * time.Second

// releasePending is whether account is still Node-backed one generation before expected: a release that pulled its
// jobs back and has not written its source yet.
func releasePending(ctx context.Context, tx sqlTx, account string, expected int64) (bool, error) {
	var kind string
	var generation int64
	err := tx.QueryRowContext(ctx, `SELECT kind, generation FROM account_mail_sources WHERE account_id = ?`, account).Scan(&kind, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && kind == "node_backed" && generation+1 == expected, err
}

// ClaimUndoSend is an undoSend or directSendLater job's due-time step (decision 13; CR-11), in one transaction: claim the job, compare the
// account's source generation with the job's, and reserve the (draft, hash) direct send intent with that expected
// generation (no implicit or Node-fallback allowance). The caller then hands the draft to the device outbox
// (SendDraft with ExpectedSourceGeneration), whose DirectSendIntent states make a crash after this commit send at
// most once: a reserved intent is sent by the next claim, a submitting or uncertain one never again.
//
// A moved generation fails the job (sourceChanged) in the same transaction and leaves the draft as it is. An intent
// already sent (the crash came after the send) makes the job done. A job not scheduled or running answers neither
// Claimed nor AlreadySent nor a failure (nothing to do).
//
// A directSendLater claimed schedule.MissedSendAfter or more after its due time is missed (schedule.DeviceSendDue):
// the job fails with JobFailedMissed, an earlier claim's reservation goes, and the draft stays. The rule reads each
// claim's now, so a send a crash interrupted is not resumed a day late either; a send that may have gone out is
// still sendUncertain, and one that went out still done.
//
// The claim commits durably (synchronous=FULL, STO-4): the send follows it.
func (d *DB) ClaimUndoSend(ctx context.Context, id string, now time.Time) (UndoSendClaim, error) {
	var claim UndoSendClaim
	err := d.durableUpdate(ctx, func(tx *sql.Tx) error {
		claim = UndoSendClaim{}
		job, ok, err := claimJob(ctx, tx, id, now)
		if err != nil || !ok {
			return err
		}
		claim.Job = job
		fail := func(reason, message string) error {
			claim.FailedReason, claim.FailedMessage = reason, message
			return finishJob(ctx, tx, id, JobFailed, reason, message, now)
		}
		if !IsDirectSendKind(job.Kind) {
			return fail(JobFailedUnsupportedKind, "not a send job")
		}
		if err := json.Unmarshal(job.Payload, &claim.Payload); err != nil || claim.Payload.DraftID == "" || claim.Payload.ExpectedHash == "" {
			return fail(JobFailedDraftMissing, "the job's payload names no draft")
		}
		p := claim.Payload
		var intentState string
		err = tx.QueryRowContext(ctx, `SELECT state FROM direct_send_intents WHERE draft_id = ? AND content_hash = ?`, p.DraftID, p.ExpectedHash).Scan(&intentState)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		switch intentState {
		case SendSent:
			claim.AlreadySent = true
			return finishJob(ctx, tx, id, JobDone, "", "", now)
		case SendSubmitting, SendUncertain:
			return fail(JobFailedSendUncertain, "the send may have gone out; it won't be sent again")
		}
		if send, _, _ := schedule.DeviceSendDue(job.DueAt, now); job.Kind == JobKindDirectSendLater && !send {
			if _, err := tx.ExecContext(ctx, `DELETE FROM direct_send_intents WHERE draft_id = ? AND content_hash = ? AND state = 'reserved'`,
				p.DraftID, p.ExpectedHash); err != nil {
				return err
			}
			return fail(JobFailedMissed, "the device was off at the send time; the draft is kept")
		}
		if job.ExpectedSourceGeneration == nil {
			return fail(JobFailedSourceChanged, "the job carries no source generation")
		}
		// sourceMoved ends a claim the source fence stopped: the reservation goes with the job (the kept draft stays
		// sendable). A directSendLater is left running and flagged (SourceChanged) instead of failed: the Node may
		// hold its hand-off (the switcher's scheduled_send under the job's ID), and then the job is handed over, not
		// failed; the caller ends it either way.
		sourceMoved := func() error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM direct_send_intents WHERE draft_id = ? AND content_hash = ? AND state = 'reserved'`,
				p.DraftID, p.ExpectedHash); err != nil {
				return err
			}
			if job.Kind == JobKindDirectSendLater {
				claim.SourceChanged = true
				return nil
			}
			return fail(JobFailedSourceChanged, "the account's mail source changed")
		}
		fence := &SourceFence{AccountID: job.AccountID, Generation: *job.ExpectedSourceGeneration}
		state, err := reserveDirectSend(ctx, tx, p.DraftID, p.ExpectedHash, job.AccountID, false, false, fence)
		switch {
		case errors.Is(err, ErrSourceChanged) && job.Kind == JobKindDirectSendLater && now.Before(job.DueAt.Add(ReleasePendingWait)):
			// SW-6: a Send Later pulled back from a Node is fenced at the release's generation. A release that
			// failed after the pull-back (it runs again on the switcher's next pass) leaves the source one
			// generation behind, still Node-backed: the job waits for it instead of failing while nothing holds it.
			pending, err := releasePending(ctx, tx, job.AccountID, *job.ExpectedSourceGeneration)
			if err != nil {
				return err
			}
			if pending {
				claim.Job = Job{}
				_, err := tx.ExecContext(ctx, `UPDATE core_jobs SET state = 'scheduled', run_at = ?, claimed_at = NULL, attempts = max(attempts - 1, 0)
                    WHERE id = ?`, TimeSeconds(now.Add(releasePendingRetry)), id)
				return err
			}
			return sourceMoved()
		case errors.Is(err, ErrSourceChanged):
			// An earlier claim's reservation (a crash, then the flip) goes too: the kept draft stays sendable.
			return sourceMoved()
		case errors.Is(err, ErrDraftMismatch):
			_, found, loadErr := loadDraft(ctx, tx, p.DraftID)
			if loadErr != nil {
				return loadErr
			}
			if !found {
				return fail(JobFailedDraftMissing, "the draft is gone")
			}
			return fail(JobFailedDraftChanged, "the draft changed since it was sent")
		case err != nil:
			return err
		case state != SendReserved:
			return fail(JobFailedSendUncertain, "the send was already submitted ("+state+")")
		}
		claim.Claimed = true
		return nil
	})
	return claim, err
}
