package postgres

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	schedulepolicy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Follow-up states (node_follow_ups.state): the mail core's (core/policy/schedule).
const (
	FollowUpPending   = schedulepolicy.FollowUpStatePending
	FollowUpSatisfied = schedulepolicy.FollowUpStateSatisfied
	FollowUpDue       = schedulepolicy.FollowUpStateDue
	FollowUpDismissed = schedulepolicy.FollowUpStateDismissed
)

// FollowUp is one node_follow_ups row: a reminder that fires when a sent message gets no reply.
type FollowUp struct {
	AccountID      identity.AccountID
	FollowUpID     string
	LogicalMailbox identity.LogicalMailboxID
	DraftID        mail.DraftID
	RFCMessageID   string
	ThreadID       string
	SentMessageID  string
	FromAddress    string
	Recipient      string
	Subject        string
	SentAt         *time.Time
	DueAt          time.Time
	Alerts         bool
	State          string
	JobID          string
}

// FollowUpReply is what the ingest hook knows about an inbound message. Only follow-ups of
// the message's own logical mailbox can match.
type FollowUpReply struct {
	LogicalMailbox identity.LogicalMailboxID
	RFCMessageID   string
	ThreadID       string
	References     []string // In-Reply-To and References together
}

const followUpColumns = `account_id::text,follow_up_id,logical_mailbox,draft_id,rfc_message_id,COALESCE(thread_id,''),
	COALESCE(sent_message_id,''),from_address,recipient,subject,sent_at,due_at,alerts,state,job_id`

func scanFollowUp(row pgx.Row) (FollowUp, error) {
	var result FollowUp
	var account, draft string
	var logical []byte
	err := row.Scan(&account, &result.FollowUpID, &logical, &draft, &result.RFCMessageID, &result.ThreadID,
		&result.SentMessageID, &result.FromAddress, &result.Recipient, &result.Subject, &result.SentAt,
		&result.DueAt, &result.Alerts, &result.State, &result.JobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return FollowUp{}, mail.ErrNotFound
	}
	if err != nil {
		return FollowUp{}, normalizeNodeError(err)
	}
	if result.AccountID, err = identity.ParseAccountID(account); err != nil {
		return FollowUp{}, mail.ErrConflict
	}
	if result.LogicalMailbox, err = identity.NewLogicalMailboxID(logical); err != nil {
		return FollowUp{}, mail.ErrConflict
	}
	result.DraftID = mail.DraftID(draft)
	result.DueAt = result.DueAt.UTC()
	if result.SentAt != nil {
		sentAt := result.SentAt.UTC()
		result.SentAt = &sentAt
	}
	return result, nil
}

// UpsertFollowUp creates a follow-up, or re-arms an existing one: state pending, the new job,
// due time and alert choice, and the current display text (from, recipient, subject), so a
// re-arm never keeps stale text. sent_at, thread_id and sent_message_id are kept.
func (r *Repository) UpsertFollowUp(ctx context.Context, tx pgx.Tx, f FollowUp) error {
	if tx == nil || f.AccountID.IsZero() || f.FollowUpID == "" || f.JobID == "" || f.RFCMessageID == "" ||
		f.LogicalMailbox == (identity.LogicalMailboxID{}) || f.DraftID.Validate() != nil {
		return mail.ErrConflict
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO node_follow_ups(account_id,follow_up_id,logical_mailbox,draft_id,rfc_message_id,
			from_address,recipient,subject,sent_at,due_at,alerts,state,job_id)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'pending',$12)
		ON CONFLICT (tenant_id,account_id,follow_up_id) DO UPDATE SET
			due_at=EXCLUDED.due_at, alerts=EXCLUDED.alerts, job_id=EXCLUDED.job_id, state='pending',
			from_address=EXCLUDED.from_address, recipient=EXCLUDED.recipient, subject=EXCLUDED.subject,
			sent_at=COALESCE(node_follow_ups.sent_at, EXCLUDED.sent_at), updated_at=clock_timestamp()`,
		f.AccountID.String(), f.FollowUpID, f.LogicalMailbox.Bytes(), string(f.DraftID), f.RFCMessageID,
		f.FromAddress, f.Recipient, f.Subject, f.SentAt, f.DueAt.UTC(), f.Alerts, f.JobID)
	return normalizeNodeError(err)
}

func (r *Repository) FollowUpByID(ctx context.Context, account identity.AccountID, followUpID string) (FollowUp, error) {
	if r == nil || r.pool == nil || account.IsZero() || followUpID == "" {
		return FollowUp{}, mail.ErrConflict
	}
	return scanFollowUp(r.pool.QueryRow(ctx, `SELECT `+followUpColumns+` FROM node_follow_ups WHERE account_id=$1 AND follow_up_id=$2`, account.String(), followUpID))
}

// SetFollowUpJob points a follow-up at the job now standing for it.
func (r *Repository) SetFollowUpJob(ctx context.Context, tx pgx.Tx, account identity.AccountID, followUpID, jobID string, dueAt time.Time, alerts bool) error {
	if tx == nil || account.IsZero() || followUpID == "" || jobID == "" {
		return mail.ErrConflict
	}
	_, err := tx.Exec(ctx, `UPDATE node_follow_ups SET job_id=$3, due_at=$4, alerts=$5, updated_at=clock_timestamp() WHERE account_id=$1 AND follow_up_id=$2`,
		account.String(), followUpID, jobID, dueAt.UTC(), alerts)
	return normalizeNodeError(err)
}

// TransitionFollowUp moves a follow-up to `to` only from one of `from`, and reports whether it moved.
func (r *Repository) TransitionFollowUp(ctx context.Context, tx pgx.Tx, account identity.AccountID, followUpID, to string, from ...string) (bool, error) {
	if tx == nil || account.IsZero() || followUpID == "" || len(from) == 0 {
		return false, mail.ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE node_follow_ups SET state=$3, updated_at=clock_timestamp()
		WHERE account_id=$1 AND follow_up_id=$2 AND state = ANY($4::text[])`, account.String(), followUpID, to, from)
	if err != nil {
		return false, normalizeNodeError(err)
	}
	return tag.RowsAffected() == 1, nil
}

// MarkFollowUpsSent starts the clock of every follow-up on a draft of that mailbox that was
// just sent. The first send time sticks, so a re-run of the sender does not move it.
func (r *Repository) MarkFollowUpsSent(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, draft mail.DraftID, sentAt time.Time) error {
	if r == nil || r.pool == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || draft.Validate() != nil {
		return mail.ErrConflict
	}
	_, err := r.pool.Exec(ctx, `UPDATE node_follow_ups SET sent_at=$4, updated_at=clock_timestamp()
		WHERE account_id=$1 AND logical_mailbox=$2 AND draft_id=$3 AND sent_at IS NULL`, account.String(), logical.Bytes(), string(draft), sentAt.UTC())
	return normalizeNodeError(err)
}

// PendingFollowUpJobs lists the jobs of a draft's follow-ups that have not come due yet.
func (r *Repository) PendingFollowUpJobs(ctx context.Context, tx pgx.Tx, account identity.AccountID, draft mail.DraftID) ([]string, error) {
	if tx == nil || account.IsZero() || draft.Validate() != nil {
		return nil, mail.ErrConflict
	}
	rows, err := tx.Query(ctx, `SELECT job_id FROM node_follow_ups WHERE account_id=$1 AND draft_id=$2 AND state='pending' ORDER BY job_id`, account.String(), string(draft))
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	jobs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return jobs, normalizeNodeError(err)
}

// AttachFollowUpThread records the thread and Node message of a follow-up's Sent copy, a
// member of that logical mailbox's Sent (any other message is ignored), on an open follow-up. The first Sent copy seen wins. Its received
// time starts the follow-up's clock if nothing has (a send whose outcome was uncertain, whose
// Sent copy proves it went out); a zero receivedAt leaves the clock as it is.
func (r *Repository) AttachFollowUpThread(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, rfcMessageID, threadID, messageID string, receivedAt time.Time) error {
	if tx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || rfcMessageID == "" || threadID == "" || messageID == "" {
		return nil
	}
	var sentAt *time.Time
	if !receivedAt.IsZero() {
		at := receivedAt.UTC()
		sentAt = &at
	}
	// Only a copy in the mailbox's Sent is the Sent copy: the provider's Drafts copy of the
	// same message shares its Message-ID, and must never start the clock of a message that
	// has not gone out.
	_, err := tx.Exec(ctx, `UPDATE node_follow_ups SET thread_id=$4, sent_message_id=$5, sent_at=COALESCE(sent_at, $6), updated_at=clock_timestamp()
		WHERE account_id=$1 AND logical_mailbox=$2 AND rfc_message_id=$3 AND state IN ('pending','due') AND thread_id IS NULL
		  AND EXISTS(SELECT 1 FROM node_messages m WHERE m.account_id=$1 AND m.id=$5 AND m.rfc_message_id=$3 AND `+membershipWithRole("sent")+`)`,
		account.String(), logical.Bytes(), rfcMessageID, threadID, messageID, sentAt)
	return normalizeNodeError(err)
}

// SentCopy is an ingested copy of a message the user sent.
type SentCopy struct {
	ThreadID   string
	MessageID  string
	ReceivedAt time.Time
}

// sentCopyQuery ($1 account, $2 logical mailbox, $3 Message-ID) finds the earliest message
// with the Message-ID that is in the mailbox's Sent: never the provider's Drafts copy, which
// shares the Message-ID. Served by node_messages_rfc_message_id (0053).
var sentCopyQuery = `SELECT m.thread_id, m.id, m.received_at FROM node_messages m
		WHERE m.account_id=$1 AND m.rfc_message_id=$3 AND ` + membershipWithRole("sent") + `
		ORDER BY m.received_at, m.id LIMIT 1`

// IngestedSentCopy finds a message's ingested Sent copy (sentCopyQuery): a follow-up created
// after its Sent copy arrived attaches it here.
func (r *Repository) IngestedSentCopy(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, rfcMessageID string) (SentCopy, bool, error) {
	if tx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || rfcMessageID == "" {
		return SentCopy{}, false, mail.ErrConflict
	}
	var sent SentCopy
	err := tx.QueryRow(ctx, sentCopyQuery, account.String(), logical.Bytes(), rfcMessageID).Scan(&sent.ThreadID, &sent.MessageID, &sent.ReceivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return SentCopy{}, false, nil
	}
	if err != nil {
		return SentCopy{}, false, normalizeNodeError(err)
	}
	sent.ReceivedAt = sent.ReceivedAt.UTC()
	return sent, true, nil
}

// followUpOwnAddresses ($1 account, $2 logical mailbox) are the addresses the mailbox's user
// sends as, besides a follow-up's own From: the imported provider identity and an SMTP login
// that is an address. Messages from them are never replies. Lower-cased.
const followUpOwnAddresses = `
	SELECT provider_identity_normalized FROM node_provider_imports WHERE account_id=$1 AND logical_mailbox=$2
	UNION SELECT lower(smtp_username) FROM node_provider_session_configs
		WHERE account_id=$1 AND logical_mailbox=$2 AND smtp_username LIKE '_%@_%'`

// FollowUpOwnAddresses lists the mailbox's own addresses (see followUpOwnAddresses).
func (r *Repository) FollowUpOwnAddresses(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) ([]string, error) {
	if tx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) {
		return nil, mail.ErrConflict
	}
	rows, err := tx.Query(ctx, followUpOwnAddresses, account.String(), logical.Bytes())
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	addresses, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return addresses, normalizeNodeError(err)
}

// membershipWithRole ($2 logical mailbox) is a membership of message m in a provider mailbox
// of that logical mailbox holding the given special use.
func membershipWithRole(role string) string {
	return `EXISTS (SELECT 1 FROM node_memberships mb
		JOIN node_provider_mailboxes p ON p.account_id=mb.account_id AND p.logical_mailbox=mb.logical_mailbox AND p.provider_mailbox_id=mb.provider_mailbox_id AND p.epoch=mb.epoch AND p.active
		JOIN node_provider_mailbox_roles r ON r.account_id=p.account_id AND r.logical_mailbox=p.logical_mailbox AND r.provider_mailbox_id=p.provider_mailbox_id AND r.provider_epoch=p.epoch AND r.special_use='` + role + `'
		WHERE mb.account_id=m.account_id AND mb.logical_mailbox=$2 AND mb.message_id=m.id)`
}

// followUpReplyInProjectionQuery ($1 account, $2 logical mailbox, $3 sent_at, $4 the sent
// Message-ID, $5 its thread, $6 the follow-up's From) is served by the 0053 indexes.
var followUpReplyInProjectionQuery = `WITH own(address) AS (` + followUpOwnAddresses + ` UNION SELECT lower($6::text) WHERE $6 <> ''),
	candidate(id) AS (
		-- One indexed branch per way a reply names the sent message.
		SELECT id FROM node_messages WHERE account_id=$1 AND in_reply_to @> jsonb_build_array($4::text)
		UNION SELECT id FROM node_messages WHERE account_id=$1 AND message_references @> jsonb_build_array($4::text)
		UNION SELECT id FROM node_messages WHERE account_id=$1 AND $5 <> '' AND thread_id=$5
	)
	SELECT EXISTS(SELECT 1 FROM candidate c JOIN node_messages m ON m.account_id=$1 AND m.id=c.id
		WHERE m.received_at > $3 AND m.rfc_message_id IS DISTINCT FROM $4 AND NOT m.auto_submitted
		  AND lower(COALESCE(NULLIF(m.from_addresses->0->>'mailbox',''), m.sender, '')) NOT IN (SELECT address FROM own)
		  AND EXISTS(SELECT 1 FROM node_memberships mb WHERE mb.account_id=m.account_id AND mb.logical_mailbox=$2 AND mb.message_id=m.id)
		  AND NOT ` + membershipWithRole("sent") + `)`

// FollowUpAnsweredInProjection reports whether a reply to a sent follow-up is already in the
// projection: a message of its logical mailbox, received after the send, that names the sent
// message in In-Reply-To or References or is on its thread, and that is not the Sent copy,
// not in Sent, not auto-submitted (an out-of-office reply, CAL-7) and not from one of the
// user's own addresses. A follow-up coming due asks this
// first, so a reply the ingest hook could not record (it arrived before the reminder existed,
// or the hook failed) still counts. A follow-up not yet sent has no reply.
func (r *Repository) FollowUpAnsweredInProjection(ctx context.Context, tx pgx.Tx, followUp FollowUp) (bool, error) {
	if tx == nil || followUp.AccountID.IsZero() || followUp.LogicalMailbox == (identity.LogicalMailboxID{}) || followUp.RFCMessageID == "" {
		return false, mail.ErrConflict
	}
	if followUp.SentAt == nil {
		return false, nil
	}
	var answered bool
	err := tx.QueryRow(ctx, followUpReplyInProjectionQuery,
		followUp.AccountID.String(), followUp.LogicalMailbox.Bytes(), followUp.SentAt.UTC(), followUp.RFCMessageID, followUp.ThreadID,
		strings.TrimSpace(followUp.FromAddress)).Scan(&answered)
	return answered, normalizeNodeError(err)
}

// DismissFollowUpsOfDraft ends every pending, not yet sent follow-up of a draft whose message
// will not be sent by its scheduled send (the send was cancelled, or the draft was sent or deleted
// another way): the rows become dismissed and their scheduled jobs cancelled, together, so no
// follow-up stays open without a job. It returns how many follow-ups it ended.
func (r *Repository) DismissFollowUpsOfDraft(ctx context.Context, tx pgx.Tx, account identity.AccountID, draft mail.DraftID) (int, error) {
	if tx == nil || account.IsZero() || draft.Validate() != nil {
		return 0, mail.ErrConflict
	}
	var dismissed int
	err := tx.QueryRow(ctx, `WITH dismissed AS (
			UPDATE node_follow_ups SET state='dismissed', updated_at=clock_timestamp()
			WHERE account_id=$1 AND draft_id=$2 AND state='pending' AND sent_at IS NULL RETURNING job_id
		), cancelled AS (
			UPDATE node_scheduled_jobs SET state='cancelled', updated_at=clock_timestamp()
			WHERE account_id=$1 AND kind='follow_up' AND state='scheduled' AND id IN (SELECT job_id FROM dismissed)
			RETURNING id
		)
		SELECT count(*) FROM dismissed`, account.String(), string(draft)).Scan(&dismissed)
	return dismissed, normalizeNodeError(err)
}

// EarliestUnsentFollowUpDue is the earliest due time of a draft's pending follow-ups that
// still wait for its scheduled send.
func (r *Repository) EarliestUnsentFollowUpDue(ctx context.Context, tx pgx.Tx, account identity.AccountID, draft mail.DraftID) (time.Time, bool, error) {
	if tx == nil || account.IsZero() || draft.Validate() != nil {
		return time.Time{}, false, mail.ErrConflict
	}
	var due *time.Time
	err := tx.QueryRow(ctx, `SELECT min(due_at) FROM node_follow_ups WHERE account_id=$1 AND draft_id=$2 AND state='pending' AND sent_at IS NULL`,
		account.String(), string(draft)).Scan(&due)
	if err != nil {
		return time.Time{}, false, normalizeNodeError(err)
	}
	if due == nil {
		return time.Time{}, false, nil
	}
	return due.UTC(), true, nil
}

// OpenFollowUpsExist reports whether any follow-up of the mailbox is still waiting for a
// reply (pending or due). The reply hook asks it first, so a page costs one query for a
// mailbox with no reminders.
func (r *Repository) OpenFollowUpsExist(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) (bool, error) {
	if tx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) {
		return false, mail.ErrConflict
	}
	var exists bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_follow_ups
		WHERE account_id=$1 AND logical_mailbox=$2 AND state IN ('pending','due'))`, account.String(), logical.Bytes()).Scan(&exists)
	return exists, normalizeNodeError(err)
}

// FollowUpsAnsweredBy lists the open follow-ups an inbound message belongs to: its
// References/In-Reply-To name the sent message, or it is on the sent message's thread. The
// Sent copy itself never matches.
func (r *Repository) FollowUpsAnsweredBy(ctx context.Context, tx pgx.Tx, account identity.AccountID, reply FollowUpReply) ([]FollowUp, error) {
	if tx == nil || account.IsZero() || reply.LogicalMailbox == (identity.LogicalMailboxID{}) {
		return nil, mail.ErrConflict
	}
	references := reply.References
	if references == nil {
		references = []string{}
	}
	rows, err := tx.Query(ctx, `SELECT `+followUpColumns+` FROM node_follow_ups
		WHERE account_id=$1 AND logical_mailbox=$2 AND state IN ('pending','due') AND rfc_message_id <> $3
		  AND (rfc_message_id = ANY($4::text[]) OR ($5 <> '' AND thread_id=$5))
		ORDER BY follow_up_id`, account.String(), reply.LogicalMailbox.Bytes(), reply.RFCMessageID, references, reply.ThreadID)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var result []FollowUp
	for rows.Next() {
		followUp, err := scanFollowUp(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, followUp)
	}
	return result, normalizeNodeError(rows.Err())
}
