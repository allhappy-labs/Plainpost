package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
)

// A Direct account's follow-up reminder on this device (core-account-registry design §3.1, CR-11): a
// directFollowUp job watches the conversation of the message its draft was sent as, and needs no table of its own.
// Every fact is read from the store when it is needed:
//   - the sent message is the account's message whose Message-ID is the draft's ("<draft ID@plainpost.local>", as
//     compose renders every draft), so it is found whether the device sent it directly, the Node sent it and its
//     copy was mirrored, or the Sent folder synced it;
//   - the message went out when the draft's direct send intent is sent, or that sent copy is stored
//     (schedule.FollowUpClockStart reads when);
//   - a send still holds the draft while an undoSend or directSendLater of it is scheduled or running;
//   - a reply is a message of the sent message's conversation (or one in reply to it) that completes the follow-up
//     (schedule.DeviceFollowUpCompletes: the Node's ReplyTransition).
//
// It ends done: a reply completes it (AnswerDirectFollowUps, from the device sync pass and the runner's pass), or its
// due time comes quietly (answered, or never sent). One that comes due with nobody replying alerts and is parked, as
// the Node parks its due follow-up (#96): it stays scheduled, its payload marked due and its run time FollowUpParkedRunAt
// (never run again), so ScheduledMail lists it in Follow-ups until Dismiss (CancelJob), a reply (AnswerDirectFollowUps
// still watches it) or Remind Again (RescheduleJob makes it a pending reminder again). Every time is the caller's.

// FollowUpPayload is a directFollowUp job's payload: the draft whose message it watches, and the alert's facts.
type FollowUpPayload struct {
	DraftID string `json:"draftID"`
	// From is the address the message goes from; OwnAddresses are the others the account sends as (a message from
	// any of them is the user's own, never a reply).
	From         string   `json:"from,omitempty"`
	OwnAddresses []string `json:"ownAddresses,omitempty"`
	To           []string `json:"to,omitempty"`
	Subject      string   `json:"subject,omitempty"`
	// Alerts: Alert Me (the alert fires at the due time when nobody replied).
	Alerts bool `json:"alerts"`
	// Due: it came due with nobody replying and is parked (StepDirectFollowUp); only the store writes it.
	Due bool `json:"due,omitempty"`
}

// FollowUpParkedRunAt is a parked follow-up's run time, so far off that no pass runs it again (the start of 2200:
// within what a time.Duration from now and the store's seconds both hold).
var FollowUpParkedRunAt = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)

// DecodeFollowUpPayload reads a directFollowUp payload; a payload naming no draft is refused.
func DecodeFollowUpPayload(raw []byte) (FollowUpPayload, error) {
	var p FollowUpPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.DraftID == "" {
		return FollowUpPayload{}, errors.New("core store: a follow-up's payload names no draft")
	}
	return p, nil
}

// SentRFCMessageID is the Message-ID a draft is sent with (core/mail/compose renders it from the draft ID).
func SentRFCMessageID(draftID string) string { return "<" + draftID + "@plainpost.local>" }

// FollowUpFacts are what a device follow-up's decisions read.
type FollowUpFacts struct {
	// Sent: its message went out; SentAt is when its clock started (nil while not sent).
	Sent   bool
	SentAt *time.Time
	// SentMessageID is the stored sent message ("" when none is stored).
	SentMessageID string
	// HeldBySend: an undoSend or directSendLater of the draft is scheduled or running; SendRunAt is the earliest
	// one's run time.
	HeldBySend bool
	SendRunAt  time.Time
	// Answered: a stored message completes it.
	Answered bool
	// DraftStored: the draft is still in Drafts.
	DraftStored bool
}

// DirectFollowUpFacts reads a follow-up's facts for draftID of account at now.
func (d *DB) DirectFollowUpFacts(ctx context.Context, accountID string, p FollowUpPayload, now time.Time) (FollowUpFacts, error) {
	return followUpFacts(ctx, d.db, accountID, p, now)
}

func followUpFacts(ctx context.Context, q sqlTx, accountID string, p FollowUpPayload, now time.Time) (FollowUpFacts, error) {
	var facts FollowUpFacts
	var intentSentAt sql.NullFloat64
	if err := q.QueryRowContext(ctx, `SELECT min(updated_at) FROM direct_send_intents WHERE draft_id = ? AND account_id = ? AND state = 'sent'`,
		p.DraftID, accountID).Scan(&intentSentAt); err != nil {
		return facts, err
	}
	var sentRow, conversation string
	var sentCopyAt sql.NullFloat64
	switch err := q.QueryRowContext(ctx, `SELECT m.id, `+conversationKeySQL+`, m.sent_at FROM messages m
        WHERE m.account_id = ? AND m.rfc_message_id = ? AND m.is_deleted = 0 ORDER BY COALESCE(m.sent_at, 0), m.id LIMIT 1`,
		accountID, SentRFCMessageID(p.DraftID)).Scan(&sentRow, &conversation, &sentCopyAt); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return facts, err
	}
	var draftSentAt, copyAt *time.Time
	if intentSentAt.Valid {
		at := secondsTime(intentSentAt.Float64)
		draftSentAt = &at
	}
	if sentRow != "" && sentCopyAt.Valid {
		at := secondsTime(sentCopyAt.Float64)
		copyAt = &at
	}
	facts.SentMessageID = sentRow
	facts.SentAt = schedule.FollowUpClockStart(intentSentAt.Valid, now, draftSentAt, copyAt)
	if facts.SentAt == nil && sentRow != "" {
		// A sent copy without a Date (sent_at NULL) still shows it went out; its clock starts now.
		at := now
		facts.SentAt = &at
	}
	facts.Sent = facts.SentAt != nil
	var runAt sql.NullFloat64
	if err := q.QueryRowContext(ctx, `SELECT min(run_at) FROM core_jobs WHERE account_id = ? AND kind IN ('undoSend', 'directSendLater')
        AND state IN ('scheduled', 'running') AND json_extract(payload_json, '$.draftID') = ?`, accountID, p.DraftID).Scan(&runAt); err != nil {
		return facts, err
	}
	if runAt.Valid {
		facts.HeldBySend, facts.SendRunAt = true, secondsTime(runAt.Float64)
	}
	_, found, err := loadDraft(ctx, q, p.DraftID)
	if err != nil {
		return facts, err
	}
	facts.DraftStored = found
	if facts.Sent && sentRow != "" {
		answered, err := followUpAnswered(ctx, q, accountID, p, sentRow, conversation, *facts.SentAt)
		if err != nil {
			return facts, err
		}
		facts.Answered = answered
	}
	return facts, nil
}

// followUpAnswered reads the messages of the sent message's conversation (and those in reply to it) and asks the
// policy whether one completes the follow-up. A message's received time is its earliest INTERNALDATE, else its Date.
func followUpAnswered(ctx context.Context, q sqlTx, accountID string, p FollowUpPayload, sentRow, conversation string, sentAt time.Time) (bool, error) {
	rfc := SentRFCMessageID(p.DraftID)
	rows, err := q.QueryContext(ctx, `SELECT m.from_email, m.auto_submitted,
            COALESCE((SELECT min(mm.internal_date) FROM mailbox_messages mm WHERE mm.message_id = m.id), m.sent_at, 0),
            EXISTS (SELECT 1 FROM mailbox_messages mm JOIN mailboxes b ON b.account_id = mm.account_id AND b.path = mm.mailbox_path
                WHERE mm.message_id = m.id AND lower(COALESCE(b.special_use, '')) LIKE '%sent%')
        FROM messages m
        WHERE m.account_id = ?1 AND m.is_deleted = 0 AND m.id != ?3 AND COALESCE(m.rfc_message_id, '') != ?4
          AND ((`+conversationKeySQL+` = ?2) OR m.in_reply_to = ?4)
        ORDER BY COALESCE(m.sent_at, 0), m.id`, accountID, conversation, sentRow, rfc)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	own := map[string]bool{}
	for _, address := range p.OwnAddresses {
		own[schedule.NormalizedAddress(address)] = true
	}
	for rows.Next() {
		var from string
		var auto bool
		var received float64
		var inSent bool
		if err := rows.Scan(&from, &auto, &received, &inSent); err != nil {
			return false, err
		}
		at := sentAt
		if schedule.DeviceFollowUpCompletes(schedule.ReplyFacts{SentAt: &at, FollowUpFrom: p.From, ReceivedAt: secondsTime(received),
			InSent: inSent, From: strings.TrimSpace(from), OwnAddresses: own, AutoSubmitted: auto}) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// directFollowUps are the scheduled directFollowUp jobs (of account; "" any), by due time then ID.
func directFollowUps(ctx context.Context, q sqlTx, accountID string) ([]Job, error) {
	query := `SELECT ` + jobColumns + ` FROM core_jobs WHERE kind = 'directFollowUp' AND state = 'scheduled'`
	var args []any
	if accountID != "" {
		query += ` AND account_id = ?`
		args = append(args, accountID)
	}
	rows, err := q.QueryContext(ctx, query+` ORDER BY due_at, id`, args...)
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

// AnsweredFollowUp is a follow-up a reply completed.
type AnsweredFollowUp struct {
	Job           Job
	Payload       FollowUpPayload
	SentMessageID string
}

// AnswerDirectFollowUps completes, in one transaction, the scheduled follow-ups of account ("" every account) whose
// message went out and that a stored message answers: done, before their due time, so no alert fires for them. It
// answers those it completed.
func (d *DB) AnswerDirectFollowUps(ctx context.Context, accountID string, now time.Time) ([]AnsweredFollowUp, error) {
	var some bool
	if err := d.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM core_jobs WHERE kind = 'directFollowUp' AND state = 'scheduled')`).Scan(&some); err != nil || !some {
		return nil, err
	}
	var answered []AnsweredFollowUp
	err := d.Update(ctx, func(tx *sql.Tx) error {
		answered = nil
		jobs, err := directFollowUps(ctx, tx, accountID)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			p, err := DecodeFollowUpPayload(job.Payload)
			if err != nil {
				continue // the due run fails it
			}
			facts, err := followUpFacts(ctx, tx, job.AccountID, p, now)
			if err != nil {
				return err
			}
			if !facts.Sent || !facts.Answered {
				continue
			}
			if err := finishJob(ctx, tx, job.ID, JobDone, "", "", now); err != nil {
				return err
			}
			answered = append(answered, AnsweredFollowUp{Job: job, Payload: p, SentMessageID: facts.SentMessageID})
		}
		return nil
	})
	return answered, err
}

// FollowUpStep is what StepDirectFollowUp did.
type FollowUpStep struct {
	// Ran: the job was scheduled or running and this step decided it; else nothing was done.
	Ran     bool
	Job     Job
	Payload FollowUpPayload
	// Action is the decision (schedule.DeviceFollowUpDue): wait (run_at moved to RetryAt), or the job is done
	// (due, satisfy, dismiss). Notify and Preview are the alert's.
	Action        schedule.FollowUpRunAction
	Notify        bool
	Preview       string
	RetryAt       time.Time
	SentMessageID string
	// FailedReason, when set, failed the job (an unreadable payload).
	FailedReason string
	// Parked: it came due (Action FollowUpComeDue) and stays scheduled, marked due, for Follow-ups.
	Parked bool
}

// FollowUpWait is how long a follow-up whose message a send still holds waits past that send's run time.
const FollowUpWait = time.Minute

// StepDirectFollowUp is a directFollowUp's due-time step, in one transaction: read its facts, decide
// (schedule.DeviceFollowUpDue) and write the outcome. A reply stored before this commit is seen, so a follow-up a
// reply answered never alerts.
func (d *DB) StepDirectFollowUp(ctx context.Context, id string, now time.Time) (FollowUpStep, error) {
	var step FollowUpStep
	err := d.Update(ctx, func(tx *sql.Tx) error {
		step = FollowUpStep{}
		job, found, err := loadJob(ctx, tx, id)
		if err != nil || !found || job.Kind != JobKindDirectFollowUp || (job.State != JobScheduled && job.State != JobRunning) {
			return err
		}
		step.Ran, step.Job = true, job
		p, err := DecodeFollowUpPayload(job.Payload)
		if err != nil {
			step.FailedReason = JobFailedDraftMissing
			return finishJob(ctx, tx, id, JobFailed, JobFailedDraftMissing, err.Error(), now)
		}
		step.Payload = p
		facts, err := followUpFacts(ctx, tx, job.AccountID, p, now)
		if err != nil {
			return err
		}
		step.SentMessageID = facts.SentMessageID
		recipient := ""
		if len(p.To) > 0 {
			recipient = p.To[0]
		}
		step.Action, step.Notify, step.Preview = schedule.DeviceFollowUpDue(facts.Sent, facts.HeldBySend, facts.Answered, p.Alerts, recipient)
		if step.Action == schedule.FollowUpWait {
			step.RetryAt = facts.SendRunAt.Add(FollowUpWait)
			if floor := now.Add(FollowUpWait); step.RetryAt.Before(floor) {
				step.RetryAt = floor
			}
			_, err := tx.ExecContext(ctx, `UPDATE core_jobs SET state = 'scheduled', run_at = ? WHERE id = ? AND state IN ('scheduled', 'running')`,
				TimeSeconds(step.RetryAt), id)
			return err
		}
		if step.Action == schedule.FollowUpComeDue {
			parked := p
			parked.Due = true
			raw, err := json.Marshal(parked)
			if err != nil {
				return err
			}
			step.Parked = true
			_, err = tx.ExecContext(ctx, `UPDATE core_jobs SET state = 'scheduled', run_at = ?, payload_json = ? WHERE id = ? AND state IN ('scheduled', 'running')`,
				TimeSeconds(FollowUpParkedRunAt), string(raw), id)
			return err
		}
		return finishJob(ctx, tx, id, JobDone, "", "", now)
	})
	return step, err
}

// DeviceJobFilter selects DeviceJobs' rows: an account's ("" any).
type DeviceJobFilter struct {
	AccountID string
}

// DeviceJobs are the scheduled directSendLater and directFollowUp jobs (not yet claimed), by due time then ID: what
// a Direct→Node switch hands over.
func (d *DB) DeviceJobs(ctx context.Context, filter DeviceJobFilter) ([]Job, error) {
	query := `SELECT ` + jobColumns + ` FROM core_jobs WHERE kind IN ('directSendLater', 'directFollowUp') AND state = 'scheduled'`
	var args []any
	if filter.AccountID != "" {
		query += ` AND account_id = ?`
		args = append(args, filter.AccountID)
	}
	rows, err := d.query(ctx, query+` ORDER BY due_at, id`, args...)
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

// EndDeviceJob ends a scheduled device job outside its run: done (handed to a Node, or ended by the user), or failed
// with reason (JobFailedNotHandedOff). It answers whether it ended one (a claimed or finished job is left alone).
func (d *DB) EndDeviceJob(ctx context.Context, id, state, reason, message string, now time.Time) (bool, error) {
	if state != JobDone && state != JobFailed {
		return false, errors.New("core store: a job finishes done or failed")
	}
	ended := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE core_jobs SET state = ?, finished_at = ?, failure_reason = ?, failure_message = ?
            WHERE id = ? AND state = 'scheduled' AND kind IN ('directSendLater', 'directFollowUp')`, state, TimeSeconds(now),
			nullIfEmpty(reason, state == JobFailed), nullIfEmpty(message, state == JobFailed), id)
		if err != nil {
			return err
		}
		n, _ := result.RowsAffected()
		ended = n == 1
		return nil
	})
	return ended, err
}

func nullIfEmpty(value string, keep bool) any {
	if !keep || value == "" {
		return nil
	}
	return value
}

// DraftJobs are the scheduled or running jobs of account whose payload names draftID (an undoSend, a
// directSendLater, a directFollowUp), by due time then ID.
func (d *DB) DraftJobs(ctx context.Context, accountID, draftID string) ([]Job, error) {
	rows, err := d.query(ctx, `SELECT `+jobColumns+` FROM core_jobs WHERE account_id = ? AND state IN ('scheduled', 'running')
        AND kind IN ('undoSend', 'directSendLater', 'directFollowUp') AND json_extract(payload_json, '$.draftID') = ?
        ORDER BY due_at, id`, accountID, draftID)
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
