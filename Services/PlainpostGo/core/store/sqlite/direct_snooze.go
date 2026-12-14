package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// A Direct account's snoozes and Remind Me on this device (phase 6 plan, decision 19; P6-d1g): the state behind the
// directSnooze and directRemind jobs core/engine/jobs runs. A snooze binds to its conversation (as the lists group it,
// conversationKeySQL) and holds the conversation's messages out of every Inbox list (directSnoozeExclusion, part of
// inboxRuleExclusion) until it ends: at its time (the job runs; a return record as a Node return writes), on a reply
// (DirectSnoozePass wakes it as the Node's wake hook does), when the user cancels it, or at a Direct→Node switch
// (handed over, or returned now). Each end deletes the snooze's rows in the transaction that ends it, and logs the
// messages it showed again (mailboxChanged) and the job (ChangeDirectSnoozes). Every time is the caller's.

// directSnoozeExclusion leaves out of a list the messages a live Direct snooze on this device holds.
const directSnoozeExclusion = `
        AND NOT EXISTS (SELECT 1 FROM core_direct_snoozed_messages dsm WHERE dsm.message_id = m.id)`

// ChangeDirectSnoozes is the core_changes kind of a local snooze that began, bound or ended; its ids are job IDs. A
// host that doesn't know it reloads everything.
const ChangeDirectSnoozes = "directSnoozesChanged"

// ErrSnoozeMessageNotFound is a new local snooze whose message (and conversation_key) the store doesn't have for the
// account.
var ErrSnoozeMessageNotFound = errors.New("core store: the snoozed message isn't stored for the account")

// ErrSnoozeTooLong is a conversation longer than snooze.MaxSnoozeRefs: refused, as the Node refuses it, rather than
// leaving part of it in the Inbox.
var ErrSnoozeTooLong = errors.New("core store: the conversation is too long to snooze")

// IsDirectSnoozeKind reports whether kind is a local snooze job's.
func IsDirectSnoozeKind(kind string) bool {
	return kind == JobKindDirectSnooze || kind == JobKindDirectRemind
}

// DirectSnooze is one live local snooze: its job and what the device holds for it.
type DirectSnooze struct {
	Job     Job
	Payload snooze.ReturnPayload
	// ConversationKey is the conversation it holds ("" until it binds).
	ConversationKey string
	OwnAddresses    []string
	EarlyWake       bool
	WakeReason      string
	SnoozedAt       time.Time
	// Refs are the messages it holds out of the Inbox, oldest first.
	Refs []snooze.SnoozeRef
}

// DirectSnoozeEnd is what ending a local snooze did.
type DirectSnoozeEnd struct {
	// Ended: the snooze (or a job of a snooze kind) was there and ended; else State is the job's state ("" none).
	Ended bool
	State string
	Job   Job
	// Payload is the job's payload as read (subject and sender for the reminder).
	Payload snooze.ReturnPayload
	// End is how it ended (a due run of a snooze a reply woke is LocalEndReply); Outcome the policy's decision for
	// it; Recorded says a return was written.
	End      snooze.LocalEnd
	Outcome  snooze.LocalEndOutcome
	Recorded bool
	// MarkedUnread is the message marked unread as the conversation came back ("" none): the newest of its messages
	// still stored in the Inbox, as the Node's return marks the newest it moves back (markNewestUnread). Its seen intent is
	// written in the end's transaction; the device engine queues its push (PendingSeenIntents).
	MarkedUnread string
	// Shown are the messages shown in the Inbox again; Seq the last change logged (0: none).
	Shown []string
	Seq   int64
}

// ScheduleDirectSnooze writes a directSnooze or directRemind job and its snooze in one transaction (ScheduleJob's
// replay and fence rules). The snooze binds to the conversation of the payload's message, else of its
// conversation_key; unbound refuses with ErrSnoozeMessageNotFound unless allowUnbound (a job pulled back from a Node,
// whose mail arrives later: DirectSnoozePass binds it then). seq is the change logged (0 for a replay).
func (d *DB) ScheduleDirectSnooze(ctx context.Context, job Job, ownAddresses []string, allowUnbound bool, now time.Time) (stored Job, created bool, seq int64, err error) {
	if !IsDirectSnoozeKind(job.Kind) {
		return Job{}, false, 0, fmt.Errorf("core store: %s isn't a snooze kind", job.Kind)
	}
	payload, err := snooze.DecodeReturnPayload(job.Payload)
	if err != nil {
		return Job{}, false, 0, err
	}
	own, err := marshalUnescaped(normalizedAddresses(ownAddresses))
	if err != nil {
		return Job{}, false, 0, err
	}
	err = d.Update(ctx, func(tx *sql.Tx) error {
		seq = 0
		stored, created, err = scheduleJob(ctx, tx, job, now)
		if err != nil || !created {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO core_direct_snoozes (job_id, account_id, own_addresses_json, snoozed_at)
            VALUES (?, ?, ?, ?)`, job.ID, job.AccountID, own, TimeSeconds(now)); err != nil {
			return err
		}
		bound, shown, err := bindDirectSnooze(ctx, tx, job.ID, job.AccountID, payload.MessageID, snooze.ConversationKeyOf(job.Payload))
		switch {
		case err != nil:
			return err
		case !bound && !allowUnbound:
			return ErrSnoozeMessageNotFound
		}
		seq, err = logSnoozeChange(ctx, tx, job.ID, shown)
		return err
	})
	if err != nil {
		return Job{}, false, 0, err
	}
	return stored, created, seq, nil
}

func normalizedAddresses(addresses []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, address := range addresses {
		if a := snooze.NormalizedAddress(address); a != "" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

// bindDirectSnooze binds an unbound snooze to its conversation: the message's (in the account, not deleted), else the
// conversation_key's when it names some of the account's messages. The conversation's live messages, oldest first,
// become its refs (held out of the Inbox). bound false: neither is stored yet.
func bindDirectSnooze(ctx context.Context, tx sqlTx, jobID, accountID, messageID, conversationKey string) (bound bool, held []string, err error) {
	var key string
	switch err := tx.QueryRowContext(ctx, `SELECT `+conversationKeySQL+` FROM messages m
        WHERE m.id = ? AND m.account_id = ? AND m.is_deleted = 0`, messageID, accountID).Scan(&key); {
	case errors.Is(err, sql.ErrNoRows):
		key = conversationKey
	case err != nil:
		return false, nil, err
	}
	if key == "" {
		return false, nil, nil
	}
	refs, err := conversationRefs(ctx, tx, accountID, key)
	if err != nil || len(refs) == 0 {
		return false, nil, err
	}
	if len(refs) > snooze.MaxSnoozeRefs {
		return false, nil, ErrSnoozeTooLong
	}
	if _, err := tx.ExecContext(ctx, `UPDATE core_direct_snoozes SET conversation_key = ? WHERE job_id = ?`, key, jobID); err != nil {
		return false, nil, err
	}
	for i, ref := range refs {
		var rfc any
		if ref.RFCMessageID != "" {
			rfc = ref.RFCMessageID
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO core_direct_snoozed_messages (job_id, message_id, rfc_message_id, position)
            VALUES (?, ?, ?, ?)`, jobID, ref.MessageID, rfc, i); err != nil {
			return false, nil, err
		}
		held = append(held, ref.MessageID)
	}
	return true, held, nil
}

// conversationMessagesSQL selects the account's live messages of conversation key ?2 (account ?1), narrowed first by
// the thread or the message the key names so the account's other messages aren't all keyed.
const conversationMessagesSQL = `FROM messages m
        WHERE m.account_id = ?1 AND m.is_deleted = 0
          AND (m.thread_id = ?2 OR ('message_' || m.id = ?2 AND m.thread_id IS NULL) OR m.thread_id LIKE 'thr\_uid\_%' ESCAPE '\')
          AND ` + conversationKeySQL + ` = ?2`

// conversationRefs are the conversation's live messages, oldest first (at most one more than snooze.MaxSnoozeRefs).
func conversationRefs(ctx context.Context, tx sqlTx, accountID, key string) ([]snooze.SnoozeRef, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.id, COALESCE(m.rfc_message_id, '') `+conversationMessagesSQL+`
        ORDER BY COALESCE(m.sent_at, 0), m.id LIMIT ?3`, accountID, key, snooze.MaxSnoozeRefs+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []snooze.SnoozeRef
	for rows.Next() {
		var ref snooze.SnoozeRef
		if err := rows.Scan(&ref.MessageID, &ref.RFCMessageID); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

// logSnoozeChange logs a snooze that began, bound or ended: the messages whose Inbox placement changed, then the job.
func logSnoozeChange(ctx context.Context, tx sqlTx, jobID string, messages []string) (int64, error) {
	if len(messages) > 0 {
		if _, err := AppendChange(ctx, tx, store.ChangeMailboxChanged, messages); err != nil {
			return 0, err
		}
	}
	return AppendChange(ctx, tx, ChangeDirectSnoozes, []string{jobID})
}

// loadDirectSnooze reads a snooze's row and refs (found false: no row).
func loadDirectSnooze(ctx context.Context, tx sqlTx, job Job) (DirectSnooze, bool, error) {
	s := DirectSnooze{Job: job}
	s.Payload, _ = snooze.DecodeReturnPayload(job.Payload)
	var key, reason sql.NullString
	var own string
	var early bool
	var snoozedAt float64
	switch err := tx.QueryRowContext(ctx, `SELECT conversation_key, own_addresses_json, early_wake, wake_reason, snoozed_at
        FROM core_direct_snoozes WHERE job_id = ?`, job.ID).Scan(&key, &own, &early, &reason, &snoozedAt); {
	case errors.Is(err, sql.ErrNoRows):
		return s, false, nil
	case err != nil:
		return s, false, err
	}
	s.ConversationKey, s.EarlyWake, s.WakeReason, s.SnoozedAt = key.String, early, reason.String, secondsTime(snoozedAt)
	_ = json.Unmarshal([]byte(own), &s.OwnAddresses)
	rows, err := tx.QueryContext(ctx, `SELECT message_id, COALESCE(rfc_message_id, '') FROM core_direct_snoozed_messages
        WHERE job_id = ? ORDER BY position, message_id`, job.ID)
	if err != nil {
		return s, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref snooze.SnoozeRef
		if err := rows.Scan(&ref.MessageID, &ref.RFCMessageID); err != nil {
			return s, false, err
		}
		s.Refs = append(s.Refs, ref)
	}
	return s, true, rows.Err()
}

// EndDirectSnooze ends a local snooze in one transaction, as end says (snooze.DecideLocalEnd):
//   - LocalEndDue (the runner's run): the job must be scheduled or running; it is done. A reply's wake is a due run
//     of a woken snooze.
//   - LocalEndCancel (CancelJob): only a scheduled job (a claimed one is ending already); the job is deleted.
//   - LocalEndHandedOff, LocalEndReturnedNow (a switch): a scheduled or running job is deleted. With no job,
//     returnedNow still records payload's return (a Node job due at a pull-back), from fallback.
//
// The messages it held show in the Inbox again; a return is recorded as the Node's reminder_return.v1 would be
// (snooze.ReminderReturnPayload's Message-IDs, returnedAt to the second) when the outcome says so and the
// conversation has a Message-ID. A job of another kind, or not in a state the end takes, answers Ended false with its
// state.
func (d *DB) EndDirectSnooze(ctx context.Context, jobID string, end snooze.LocalEnd, fallback *Job, now time.Time) (DirectSnoozeEnd, error) {
	var out DirectSnoozeEnd
	err := d.Update(ctx, func(tx *sql.Tx) error {
		out = DirectSnoozeEnd{}
		job, found, err := loadJob(ctx, tx, jobID)
		if err != nil {
			return err
		}
		switch {
		case !found && fallback != nil && end == snooze.LocalEndReturnedNow:
			job = *fallback
		case !found:
			return nil
		case !IsDirectSnoozeKind(job.Kind):
			out.State = job.State
			return nil
		case end == snooze.LocalEndCancel && job.State != JobScheduled,
			job.State != JobScheduled && job.State != JobRunning:
			out.State = job.State
			return nil
		}
		s, _, err := loadDirectSnooze(ctx, tx, job)
		if err != nil {
			return err
		}
		out.Ended, out.Job, out.Payload = true, job, s.Payload
		if s.ConversationKey == "" && end != snooze.LocalEndCancel && end != snooze.LocalEndHandedOff {
			// Never bound (pulled back, its mail not here yet): its conversation, if it arrived, for the record.
			key := snooze.ConversationKeyOf(job.Payload)
			var stored string
			if err := tx.QueryRowContext(ctx, `SELECT `+conversationKeySQL+` FROM messages m WHERE m.id = ? AND m.account_id = ? AND m.is_deleted = 0`,
				s.Payload.MessageID, job.AccountID).Scan(&stored); err == nil {
				key = stored
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if key != "" {
				if s.Refs, err = conversationRefs(ctx, tx, job.AccountID, key); err != nil {
					return err
				}
			}
		}
		policy := snooze.Snooze{State: snooze.SnoozeActive, EarlyWake: s.EarlyWake, WakeReason: s.WakeReason}
		out.End = end
		if end == snooze.LocalEndDue && s.WakeReason == snooze.SnoozeWakeReply {
			out.End = snooze.LocalEndReply
		}
		if out.Outcome = snooze.DecideLocalEnd(end, policy, false); out.Outcome.Record || out.Outcome.Notify {
			gone, silenced, err := returnFacts(ctx, tx, job.AccountID, s, out.Outcome.Notify)
			switch {
			case err != nil:
				return err
			case gone:
				out.Outcome = snooze.LocalEndOutcome{}
			default:
				out.Outcome = snooze.DecideLocalEnd(end, policy, silenced)
			}
		}
		if out.Outcome.Record {
			returnedAt := now.UTC().Truncate(time.Second)
			ids := snooze.ReturnRecordMessageIDs(snooze.Snooze{JobID: job.ID, Refs: s.Refs, Subject: s.Payload.Subject,
				Sender: s.Payload.Sender, ThreadID: s.ConversationKey}, returnedAt)
			if len(ids) > 0 {
				if _, err := putReturn(ctx, tx, StoredReminderReturn{JobID: job.ID, AccountID: job.AccountID, RFCMessageIDs: ids,
					Subject: s.Payload.Subject, Sender: s.Payload.Sender, ReturnedAt: TimeSeconds(returnedAt)}, false); err != nil {
					return err
				}
				out.Recorded = true
				if _, err := AppendChange(ctx, tx, ChangeDefinitionsChanged, []string{DefinitionReminderReturns}); err != nil {
					return err
				}
			}
		}
		if snooze.LocalEndMarksUnread(out.End) {
			if out.MarkedUnread, err = markNewestUnread(ctx, tx, job.AccountID, s.Refs, now); err != nil {
				return err
			}
		}
		if out.Shown, err = heldMessages(ctx, tx, job.ID); err != nil {
			return err
		}
		if out.MarkedUnread != "" && !slices.Contains(out.Shown, out.MarkedUnread) {
			out.Shown = append(out.Shown, out.MarkedUnread)
		}
		if err := deleteDirectSnooze(ctx, tx, job.ID); err != nil {
			return err
		}
		if found {
			if end == snooze.LocalEndDue {
				err = finishJob(ctx, tx, job.ID, JobDone, "", "", now)
			} else {
				_, err = tx.ExecContext(ctx, `DELETE FROM core_jobs WHERE id = ? AND state IN ('scheduled', 'running')`, job.ID)
			}
			if err != nil {
				return err
			}
		}
		out.Seq, err = logSnoozeChange(ctx, tx, job.ID, out.Shown)
		return err
	})
	return out, err
}

// newestStoredRef is the newest of refs (oldest first) still stored and not deleted ("" none).
func newestStoredRef(ctx context.Context, tx sqlTx, accountID string, refs []snooze.SnoozeRef) (string, error) {
	for i := len(refs) - 1; i >= 0; i-- {
		var live bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE id = ? AND account_id = ? AND is_deleted = 0)`,
			refs[i].MessageID, accountID).Scan(&live); err != nil {
			return "", err
		}
		if live {
			return refs[i].MessageID, nil
		}
	}
	return "", nil
}

// markNewestUnread is the Node's markNewestUnread on this device: the newest of the snooze's messages still stored in
// the Inbox (the Node snoozes the Inbox's members, so never the user's own reply in Sent) is marked unread (is_seen, the durable seen intent the journal pushes, the search row), whether or not the return
// alerts. None stored (all deleted): nothing. An account whose mail isn't Direct here any more (switched to a Node)
// is left alone: its Node owns the flags.
func markNewestUnread(ctx context.Context, tx sqlTx, accountID string, refs []snooze.SnoozeRef, now time.Time) (string, error) {
	newest := ""
	for i := len(refs) - 1; i >= 0 && newest == ""; i-- {
		var inbox bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m WHERE m.id = ? AND m.account_id = ? AND m.is_deleted = 0
            AND EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id AND mm.mailbox_path = 'INBOX' COLLATE NOCASE))`,
			refs[i].MessageID, accountID).Scan(&inbox); err != nil {
			return "", err
		}
		if inbox {
			newest = refs[i].MessageID
		}
	}
	if newest == "" {
		return "", nil
	}
	if err := checkSource(ctx, tx, accountID, nil); errors.Is(err, ErrSourceChanged) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if err := writeDesiredSeen(ctx, tx, newest, false, TimeSeconds(now)); err != nil {
		return "", err
	}
	return newest, nil
}

// returnFacts reads a return's facts on the mail as it is now, as the Node's return does: gone, a bound snooze none of
// whose messages is stored any more (it ends silently with no record: the Node's folder holding none of them), and,
// when the return would alert (asked), silenced, a rule that silences or junks the conversation's newest message (the
// newest of the snooze's, or the newest in the Inbox; a Block Sender's run records its action on the mail it
// matches): snooze.DecideLocalEnd's silenced fact.
func returnFacts(ctx context.Context, tx sqlTx, accountID string, s DirectSnooze, asked bool) (gone, silenced bool, err error) {
	newest, err := newestStoredRef(ctx, tx, accountID, s.Refs)
	if err != nil {
		return false, false, err
	}
	if newest == "" {
		// Never bound: the Node holds what this device never stored, so nothing is gone.
		return s.ConversationKey != "", false, nil
	}
	if !asked {
		return false, false, nil
	}
	candidates := []any{newest}
	if s.ConversationKey != "" {
		var inbox string
		err := tx.QueryRowContext(ctx, `SELECT m.id `+conversationMessagesSQL+`
          AND EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id AND mm.mailbox_path = 'INBOX' COLLATE NOCASE)
        ORDER BY COALESCE(m.sent_at, 0) DESC, m.id DESC LIMIT 1`, accountID, s.ConversationKey).Scan(&inbox)
		switch {
		case err == nil:
			candidates = append(candidates, inbox)
		case !errors.Is(err, sql.ErrNoRows):
			return false, false, err
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mail_rule_message_actions
        WHERE message_id IN (`+placeholders(len(candidates))+`) AND action IN ('suppressNotification', 'moveToJunk') AND released_at IS NULL)`,
		candidates...).Scan(&silenced); err != nil {
		return false, false, err
	}
	return false, silenced, nil
}

// cancelDirectSnoozeRows ends a cancelled job's snooze rows and logs the messages shown again.
func cancelDirectSnoozeRows(ctx context.Context, tx sqlTx, jobID string) error {
	shown, err := heldMessages(ctx, tx, jobID)
	if err != nil {
		return err
	}
	if err := deleteDirectSnooze(ctx, tx, jobID); err != nil {
		return err
	}
	_, err = logSnoozeChange(ctx, tx, jobID, shown)
	return err
}

// heldMessages are the messages a snooze holds out of the Inbox.
func heldMessages(ctx context.Context, tx sqlTx, jobID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT message_id FROM core_direct_snoozed_messages WHERE job_id = ? ORDER BY position, message_id`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func deleteDirectSnooze(ctx context.Context, tx sqlTx, jobID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM core_direct_snoozed_messages WHERE job_id = ?`, jobID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM core_direct_snoozes WHERE job_id = ?`, jobID)
	return err
}

// DirectSnoozeFilter narrows DirectSnoozes: an account's ("" any), and only the scheduled or running jobs.
type DirectSnoozeFilter struct {
	AccountID string
}

// DirectSnoozes are the live local snoozes (their job scheduled or running), by due time then job ID.
func (d *DB) DirectSnoozes(ctx context.Context, filter DirectSnoozeFilter) ([]DirectSnooze, error) {
	return directSnoozes(ctx, d.db, filter)
}

func directSnoozes(ctx context.Context, q sqlTx, filter DirectSnoozeFilter) ([]DirectSnooze, error) {
	where := `kind IN ('directSnooze', 'directRemind') AND state IN ('scheduled', 'running')`
	var args []any
	if filter.AccountID != "" {
		where += ` AND account_id = ?`
		args = append(args, filter.AccountID)
	}
	rows, err := q.QueryContext(ctx, `SELECT `+jobColumns+` FROM core_jobs WHERE `+where+` ORDER BY due_at, id`, args...)
	if err != nil {
		return nil, err
	}
	var jobs []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := []DirectSnooze{}
	for _, job := range jobs {
		s, _, err := loadDirectSnooze(ctx, q, job)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// DirectSnoozePass is the runner's look at the live local snoozes before it runs the due jobs:
//   - an unbound snooze binds once its message (or conversation) is stored, and its messages leave the Inbox;
//   - a reply wakes a bound one as the Node's wake hook does (snooze.DecideReplyWake): a message of its conversation
//     that isn't one of its own (by ID or Message-ID), shows in the Inbox (an Inbox membership no rule holds: a
//     Block Sender's Move to Junk or a Skip Inbox silences it), isn't in Sent and isn't from one of the account's own
//     addresses, nor auto-submitted (an out-of-office reply, a bounce: messages.auto_submitted), while its mode wakes
//     on a reply. A woken snooze is marked (early_wake, wake_reason reply) and its
//     job made due now, so the pass runs it at once.
//
// It answers the jobs it woke, the accounts whose snoozes bound, and the last change logged (0: none).
func (d *DB) DirectSnoozePass(ctx context.Context, now time.Time) (woken, bound []string, seq int64, err error) {
	var some bool
	if err := d.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM core_direct_snoozes)`).Scan(&some); err != nil || !some {
		return nil, nil, 0, err
	}
	err = d.Update(ctx, func(tx *sql.Tx) error {
		woken, bound, seq = nil, nil, 0
		live, err := directSnoozes(ctx, tx, DirectSnoozeFilter{})
		if err != nil {
			return err
		}
		for _, s := range live {
			if s.ConversationKey == "" {
				ok, held, err := bindDirectSnooze(ctx, tx, s.Job.ID, s.Job.AccountID, s.Payload.MessageID, snooze.ConversationKeyOf(s.Job.Payload))
				if errors.Is(err, ErrSnoozeTooLong) {
					continue // stays unbound: the conversation stays in the Inbox, and comes back with its reminder
				}
				if err != nil {
					return err
				}
				if ok {
					if seq, err = logSnoozeChange(ctx, tx, s.Job.ID, held); err != nil {
						return err
					}
					bound = append(bound, s.Job.AccountID)
				}
				continue
			}
			if s.Job.State != JobScheduled || s.EarlyWake || !snooze.WakesOnReply(s.Payload.Mode) {
				continue
			}
			wakes, err := replyWakes(ctx, tx, s)
			if err != nil {
				return err
			}
			if !wakes {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE core_direct_snoozes SET early_wake = 1, wake_reason = 'reply' WHERE job_id = ?`, s.Job.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE core_jobs SET run_at = ? WHERE id = ? AND state = 'scheduled'`, TimeSeconds(now), s.Job.ID); err != nil {
				return err
			}
			woken = append(woken, s.Job.ID)
		}
		return nil
	})
	return woken, bound, seq, err
}

// replyWakes reads the conversation's messages that came after s bound and asks the policy whether one wakes it.
func replyWakes(ctx context.Context, tx sqlTx, s DirectSnooze) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.id, COALESCE(m.rfc_message_id, ''), m.from_email, m.auto_submitted,
            EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id AND mm.mailbox_path = 'INBOX' COLLATE NOCASE)
                AND NOT EXISTS (SELECT 1 FROM mail_rule_message_actions ra
                    WHERE ra.message_id = m.id AND ra.action IN ('skipInbox', 'moveToJunk') AND ra.released_at IS NULL),
            EXISTS (SELECT 1 FROM mailbox_messages mm JOIN mailboxes b ON b.account_id = mm.account_id AND b.path = mm.mailbox_path
                WHERE mm.message_id = m.id AND lower(COALESCE(b.special_use, '')) LIKE '%sent%')
        `+conversationMessagesSQL+`
          AND NOT EXISTS (SELECT 1 FROM core_direct_snoozed_messages dsm WHERE dsm.job_id = ?3 AND dsm.message_id = m.id)
        ORDER BY COALESCE(m.sent_at, 0), m.id`, s.Job.AccountID, s.ConversationKey, s.Job.ID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	policy := snooze.Snooze{State: snooze.SnoozeActive, Mode: s.Payload.Mode, EarlyWake: s.EarlyWake, Refs: s.Refs}
	own := snooze.OwnAddressSet(s.OwnAddresses)
	for rows.Next() {
		var m snooze.ReplyMessage
		if err := rows.Scan(&m.MessageID, &m.RFCMessageID, &m.From, &m.AutoSubmitted, &m.InInbox, &m.InSent); err != nil {
			return false, err
		}
		m.RFCMessageID = strings.TrimSpace(m.RFCMessageID)
		// A device's snooze has one mailbox: the account's (the Node's logical mailbox stays zero on both sides).
		if snooze.DecideReplyWake(snooze.ReplyWake{Snooze: policy, Message: m, Own: own}) {
			return true, nil
		}
	}
	return false, rows.Err()
}
