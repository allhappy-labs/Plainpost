package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	snoozepolicy "github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The snooze model is the mail core's (core/policy/snooze); these aliases keep the store's names.

// Snooze states (node_snoozes.state).
const (
	SnoozeAwaitingFolder = snoozepolicy.SnoozeAwaitingFolder
	SnoozeActive         = snoozepolicy.SnoozeActive
	SnoozeReturning      = snoozepolicy.SnoozeReturning
	SnoozeReturned       = snoozepolicy.SnoozeReturned
	SnoozeCancelled      = snoozepolicy.SnoozeCancelled
	SnoozeFailed         = snoozepolicy.SnoozeFailed
)

// MaxSnoozeRefs is the most messages one snooze records (node_snoozes.message_refs).
const MaxSnoozeRefs = snoozepolicy.MaxSnoozeRefs

// ErrSnoozeTooLong refuses a conversation with more than MaxSnoozeRefs Inbox messages. Its
// text is the failed job's reason, shown verbatim.
var ErrSnoozeTooLong = errors.New("This conversation is too long for a reminder.")

// ErrSnoozeAlreadySnoozed refuses a second snooze of a conversation one already holds
// (awaiting its folder, active or returning). Until the first snooze's moves land, the
// conversation still shows in the Inbox, so a second device could otherwise snooze it too.
var ErrSnoozeAlreadySnoozed = errors.New("This conversation already has a reminder.")

// ErrSnoozeNoMessageID refuses, outside Gmail, a conversation with a message that has no
// Message-ID header. Generic IMAP gives a moved message a new Node ID, and without the header
// the return, the rescue and the sweep could never find it again in the folder: it would stay
// hidden for good. Gmail keeps a message's ID across moves.
var ErrSnoozeNoMessageID = errors.New("A reminder can't be set on this conversation.")

// liveSnoozeThreadIndex is the unique index that holds one live snooze per conversation.
const liveSnoozeThreadIndex = "node_snoozes_live_thread"

// Column bounds of node_snoozes: subject in bytes, sender in characters.
const (
	maxSnoozeSubjectBytes = 998
	maxSnoozeSenderRunes  = 400
)

// A snooze's mode (what a reply does) and its wake reason.
const (
	SnoozeModeStandard   = snoozepolicy.SnoozeModeStandard
	SnoozeModeIfNoReply  = snoozepolicy.SnoozeModeIfNoReply
	SnoozeModeRegardless = snoozepolicy.SnoozeModeRegardless
	SnoozeWakeReply      = snoozepolicy.SnoozeWakeReply
)

type (
	// SnoozeRef names one snoozed message by its Node message ID and its RFC Message-ID.
	SnoozeRef = snoozepolicy.SnoozeRef
	// Snooze is one node_snoozes row.
	Snooze = snoozepolicy.Snooze
)

// ThreadInbox is a conversation's Inbox messages, oldest first, with the newest one's
// subject and sender.
type ThreadInbox struct {
	LogicalMailbox identity.LogicalMailboxID
	ThreadID       string
	Subject        string
	Sender         string
	Refs           []SnoozeRef
}

const inboxMembershipJoin = `
	JOIN node_provider_mailboxes provider ON provider.account_id=membership.account_id
		AND provider.logical_mailbox=membership.logical_mailbox AND provider.provider_mailbox_id=membership.provider_mailbox_id
		AND provider.epoch=membership.epoch AND provider.active
	JOIN node_provider_mailbox_roles role ON role.account_id=provider.account_id AND role.logical_mailbox=provider.logical_mailbox
		AND role.provider_mailbox_id=provider.provider_mailbox_id AND role.provider_epoch=provider.epoch AND role.special_use='inbox'`

// InboxThreadMembers lists the Inbox messages, in `logical`, of the conversation `message`
// belongs to, oldest first. The message itself may be elsewhere (an archived message of a
// conversation still in the Inbox); a conversation with nothing in the Inbox is ErrNotFound,
// one with more than MaxSnoozeRefs is ErrSnoozeTooLong, and one outside Gmail with a message
// that has no Message-ID is ErrSnoozeNoMessageID.
func (r *Repository) InboxThreadMembers(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, message mail.MessageID) (ThreadInbox, error) {
	if r == nil || r.pool == nil || account.IsZero() || message.Validate() != nil {
		return ThreadInbox{}, mail.ErrConflict
	}
	var thread string
	err := r.pool.QueryRow(ctx, `SELECT thread_id FROM node_messages WHERE account_id=$1 AND id=$2`, account.String(), string(message)).Scan(&thread)
	if errors.Is(err, pgx.ErrNoRows) {
		return ThreadInbox{}, mail.ErrNotFound
	}
	if err != nil {
		return ThreadInbox{}, normalizeNodeError(err)
	}
	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT msg.id, COALESCE(msg.rfc_message_id,''), msg.subject, msg.sender, msg.received_at
		FROM node_memberships membership`+inboxMembershipJoin+`
		JOIN node_messages msg ON msg.account_id=membership.account_id AND msg.id=membership.message_id
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND msg.thread_id=$3
		ORDER BY msg.received_at, msg.id
		LIMIT $4`, account.String(), logical.Bytes(), thread, MaxSnoozeRefs+1)
	if err != nil {
		return ThreadInbox{}, normalizeNodeError(err)
	}
	defer rows.Close()
	result := ThreadInbox{LogicalMailbox: logical, ThreadID: thread}
	for rows.Next() {
		var ref SnoozeRef
		var received time.Time
		if err := rows.Scan(&ref.MessageID, &ref.RFCMessageID, &result.Subject, &result.Sender, &received); err != nil {
			return ThreadInbox{}, normalizeNodeError(err)
		}
		result.Refs = append(result.Refs, ref)
	}
	if err := rows.Err(); err != nil {
		return ThreadInbox{}, normalizeNodeError(err)
	}
	if len(result.Refs) == 0 {
		return ThreadInbox{}, mail.ErrNotFound
	}
	if len(result.Refs) > MaxSnoozeRefs {
		return ThreadInbox{}, ErrSnoozeTooLong
	}
	for _, ref := range result.Refs {
		if ref.RFCMessageID != "" {
			continue
		}
		kind, _, err := r.sessionProviderKind(ctx, account, logical)
		if errors.Is(err, mail.ErrNotFound) {
			return ThreadInbox{}, ErrSnoozeNoMessageID
		}
		if err != nil {
			return ThreadInbox{}, err
		}
		if kind != string(provider.ProviderGmail) {
			return ThreadInbox{}, ErrSnoozeNoMessageID
		}
		break
	}
	return result, nil
}

// InsertSnooze records a new snooze in the caller's transaction (the scheduler job's). The
// subject and sender are display copies, cut to their column bounds without splitting a
// character; more than MaxSnoozeRefs refs is ErrSnoozeTooLong. A conversation a live snooze
// already holds is ErrSnoozeAlreadySnoozed (the unique index node_snoozes_live_thread).
func (r *Repository) InsertSnooze(ctx context.Context, tx pgx.Tx, s Snooze) error {
	if tx == nil || s.AccountID.IsZero() || s.JobID == "" || len(s.Refs) == 0 {
		return mail.ErrConflict
	}
	if len(s.Refs) > MaxSnoozeRefs {
		return ErrSnoozeTooLong
	}
	if s.Mode == "" {
		s.Mode = SnoozeModeStandard
	}
	s.Subject = truncateUTF8(s.Subject, maxSnoozeSubjectBytes)
	s.Sender = truncateRunes(s.Sender, maxSnoozeSenderRunes)
	refs, err := json.Marshal(s.Refs)
	if err != nil {
		return mail.ErrConflict
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO node_snoozes(account_id,job_id,logical_mailbox,thread_id,folder_path,wake_at,message_refs,subject,sender,state,mode)
		VALUES($1,$2,$3,$4,$5,$6,$7::jsonb,$8,$9,$10,$11)`,
		s.AccountID.String(), s.JobID, s.LogicalMailbox.Bytes(), s.ThreadID, s.FolderPath, s.WakeAt, refs, s.Subject, s.Sender, s.State, s.Mode)
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "23505" && pgError.ConstraintName == liveSnoozeThreadIndex {
		return ErrSnoozeAlreadySnoozed
	}
	return normalizeNodeError(err)
}

// ThreadHasLiveSnooze reports whether a live snooze (awaiting its folder, active or returning)
// already holds the conversation, read in the caller's transaction.
func (r *Repository) ThreadHasLiveSnooze(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, threadID string) (bool, error) {
	if tx == nil || account.IsZero() || threadID == "" {
		return false, mail.ErrConflict
	}
	var live bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM node_snoozes WHERE account_id=$1 AND logical_mailbox=$2 AND thread_id=$3
		AND state IN ('awaiting_folder','active','returning'))`, account.String(), logical.Bytes(), threadID).Scan(&live)
	return live, normalizeNodeError(err)
}

// SetSnoozeState moves a snooze to `to` only from one of the `from` states, and reports
// whether it moved.
func (r *Repository) SetSnoozeState(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID, to string, from ...string) (bool, error) {
	if tx == nil || account.IsZero() || jobID == "" || len(from) == 0 {
		return false, mail.ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE node_snoozes SET state=$3, updated_at=clock_timestamp()
		WHERE account_id=$1 AND job_id=$2 AND state = ANY($4::text[])`, account.String(), jobID, to, from)
	if err != nil {
		return false, normalizeNodeError(err)
	}
	return tag.RowsAffected() == 1, nil
}

// SetSnoozeFolder records the folder an awaiting snooze moves into, when the folder worker
// enqueues its moves.
func (r *Repository) SetSnoozeFolder(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID, folder string) error {
	if tx == nil || account.IsZero() || jobID == "" || folder == "" {
		return mail.ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE node_snoozes SET folder_path=$3, updated_at=clock_timestamp() WHERE account_id=$1 AND job_id=$2`, account.String(), jobID, folder)
	return snoozeRowUpdated(tag.RowsAffected(), err)
}

// snoozeRowUpdated is ErrNotFound when an update touched no snooze.
func snoozeRowUpdated(affected int64, err error) error {
	if err != nil {
		return normalizeNodeError(err)
	}
	if affected == 0 {
		return mail.ErrNotFound
	}
	return nil
}

// truncateRunes cuts s to at most max characters.
func truncateRunes(s string, max int) string {
	count := 0
	for index := range s {
		if count == max {
			return s[:index]
		}
		count++
	}
	return s
}

// SetSnoozeWake changes when a snooze returns and what a reply does (Change Time).
func (r *Repository) SetSnoozeWake(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string, wakeAt time.Time, mode string) error {
	if tx == nil || account.IsZero() || jobID == "" {
		return mail.ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE node_snoozes SET wake_at=$3, mode=$4, updated_at=clock_timestamp() WHERE account_id=$1 AND job_id=$2`, account.String(), jobID, wakeAt, mode)
	return snoozeRowUpdated(tag.RowsAffected(), err)
}

const snoozeColumns = `account_id,job_id,logical_mailbox,thread_id,folder_path,wake_at,message_refs,subject,sender,state,early_wake,mode,COALESCE(wake_reason,''),updated_at`

func scanSnooze(row pgx.Row) (Snooze, error) {
	var s Snooze
	var account string
	var logical, refs []byte
	err := row.Scan(&account, &s.JobID, &logical, &s.ThreadID, &s.FolderPath, &s.WakeAt, &refs, &s.Subject, &s.Sender, &s.State, &s.EarlyWake, &s.Mode, &s.WakeReason, &s.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Snooze{}, mail.ErrNotFound
	}
	if err != nil {
		return Snooze{}, normalizeNodeError(err)
	}
	if s.AccountID, err = identity.ParseAccountID(account); err != nil {
		return Snooze{}, mail.ErrConflict
	}
	if s.LogicalMailbox, err = identity.NewLogicalMailboxID(logical); err != nil {
		return Snooze{}, mail.ErrConflict
	}
	if err := json.Unmarshal(refs, &s.Refs); err != nil {
		return Snooze{}, mail.ErrConflict
	}
	return s, nil
}

func scanSnoozes(rows pgx.Rows, err error) ([]Snooze, error) {
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var result []Snooze
	for rows.Next() {
		snooze, err := scanSnooze(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, snooze)
	}
	return result, normalizeNodeError(rows.Err())
}

func (r *Repository) SnoozeByJob(ctx context.Context, account identity.AccountID, jobID string) (Snooze, error) {
	if r == nil || r.pool == nil || account.IsZero() || jobID == "" {
		return Snooze{}, mail.ErrConflict
	}
	return scanSnooze(r.pool.QueryRow(ctx, `SELECT `+snoozeColumns+` FROM node_snoozes WHERE account_id=$1 AND job_id=$2`, account.String(), jobID))
}

// LiveSnoozes lists the account's snoozes that have not ended (awaiting
// their folder, active or returning: every state before returned or
// cancelled), oldest wake first. The erase saga returns their mail.
func (r *Repository) LiveSnoozes(ctx context.Context, account identity.AccountID) ([]Snooze, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT `+snoozeColumns+` FROM node_snoozes WHERE account_id=$1 AND state IN ('awaiting_folder','active','returning') ORDER BY wake_at,job_id`, account.String())
	return scanSnoozes(rows, err)
}

// CancelPendingSnoozeInMovesInTx ends every not-yet-claimed move into a
// Snoozed folder of the account (source snooze, ref <job>:in), whatever its
// snooze's state: a tenant's erase returns the mail, so none may go in.
func (r *Repository) CancelPendingSnoozeInMovesInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID) (int, error) {
	if tx == nil || account.IsZero() {
		return 0, mail.ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE node_ingest_actions SET state='failed', last_error='cancelled by tenant erase', completed_at=clock_timestamp()
		WHERE account_id=$1 AND source='snooze' AND source_ref LIKE '%:in' AND state='pending'`, account.String())
	if err != nil {
		return 0, normalizeNodeError(err)
	}
	return int(tag.RowsAffected()), nil
}

// UnfinishedIngestActions counts the account's queued Node actions not yet
// ended (pending, deferred or running), of source when it is not empty.
func (r *Repository) UnfinishedIngestActions(ctx context.Context, account identity.AccountID, source string) (int, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return 0, mail.ErrConflict
	}
	var count int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM node_ingest_actions WHERE account_id=$1 AND state IN ('pending','running') AND ($2='' OR source=$2)`,
		account.String(), source).Scan(&count); err != nil {
		return 0, normalizeNodeError(err)
	}
	return count, nil
}

// SnoozeFolderPaths lists, per logical mailbox, every Snoozed folder the
// account has used: its registered folder and any a snooze recorded.
func (r *Repository) SnoozeFolderPaths(ctx context.Context, account identity.AccountID) (map[identity.LogicalMailboxID][]string, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT logical_mailbox, folder_path FROM node_snooze_folders WHERE account_id=$1
		UNION SELECT logical_mailbox, folder_path FROM node_snoozes WHERE account_id=$1 AND folder_path<>'' ORDER BY 1, 2`, account.String())
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	folders := map[identity.LogicalMailboxID][]string{}
	for rows.Next() {
		var raw []byte
		var path string
		if err := rows.Scan(&raw, &path); err != nil {
			return nil, normalizeNodeError(err)
		}
		logical, err := identity.NewLogicalMailboxID(raw)
		if err != nil {
			return nil, mail.ErrConflict
		}
		folders[logical] = append(folders[logical], path)
	}
	return folders, normalizeNodeError(rows.Err())
}

// CancelledSnoozesHolding counts the account's cancelled snoozes that
// recorded a message with one of rfcIDs (its Message-ID header).
func (r *Repository) CancelledSnoozesHolding(ctx context.Context, account identity.AccountID, rfcIDs []string) (int, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return 0, mail.ErrConflict
	}
	if len(rfcIDs) == 0 {
		return 0, nil
	}
	var count int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM node_snoozes s WHERE s.account_id=$1 AND s.state='cancelled'
		AND EXISTS (SELECT 1 FROM jsonb_array_elements(s.message_refs) ref WHERE ref->>'rfc_message_id' = ANY($2))`, account.String(), rfcIDs).Scan(&count); err != nil {
		return 0, normalizeNodeError(err)
	}
	return count, nil
}

// AwaitingFolderSnoozes lists first snoozes waiting for their account's Snoozed folder,
// longest-waiting first.
func (r *Repository) AwaitingFolderSnoozes(ctx context.Context, limit int) ([]Snooze, error) {
	if r == nil || r.pool == nil || limit <= 0 {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT `+snoozeColumns+` FROM node_snoozes WHERE state='awaiting_folder' ORDER BY updated_at LIMIT $1`, limit)
	return scanSnoozes(rows, err)
}

// snoozeRefKeys splits refs into their non-empty Message-IDs and their Node message IDs.
func snoozeRefKeys(refs []SnoozeRef) (rfcIDs, messageIDs []string) {
	rfcIDs, messageIDs = []string{}, []string{}
	for _, ref := range refs {
		if ref.RFCMessageID != "" {
			rfcIDs = append(rfcIDs, ref.RFCMessageID)
		}
		if ref.MessageID != "" {
			messageIDs = append(messageIDs, ref.MessageID)
		}
	}
	return rfcIDs, messageIDs
}

func scanSnoozeRefs(rows pgx.Rows, err error) ([]SnoozeRef, error) {
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var refs []SnoozeRef
	for rows.Next() {
		var ref SnoozeRef
		var received time.Time
		if err := rows.Scan(&ref.MessageID, &ref.RFCMessageID, &received); err != nil {
			return nil, normalizeNodeError(err)
		}
		refs = append(refs, ref)
	}
	return refs, normalizeNodeError(rows.Err())
}

// RefsStillInFolder returns the snoozed messages still in the folder, under their current
// Node IDs, oldest first. A message deleted or moved away in another app is simply absent.
func (r *Repository) RefsStillInFolder(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, folder string, refs []SnoozeRef) ([]SnoozeRef, error) {
	if r == nil || r.pool == nil || account.IsZero() || folder == "" {
		return nil, mail.ErrConflict
	}
	rfcIDs, messageIDs := snoozeRefKeys(refs)
	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT msg.id, COALESCE(msg.rfc_message_id,''), msg.received_at
		FROM node_memberships membership
		JOIN node_provider_mailboxes provider ON provider.account_id=membership.account_id
			AND provider.logical_mailbox=membership.logical_mailbox AND provider.provider_mailbox_id=membership.provider_mailbox_id
			AND provider.epoch=membership.epoch AND provider.active AND provider.provider_mailbox_id=$3
		JOIN node_messages msg ON msg.account_id=membership.account_id AND msg.id=membership.message_id
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2
		  AND (msg.rfc_message_id = ANY($4::text[]) OR msg.id = ANY($5::text[]))
		ORDER BY msg.received_at, msg.id`, account.String(), logical.Bytes(), folder, rfcIDs, messageIDs)
	return scanSnoozeRefs(rows, err)
}

// RefsInInbox finds snoozed messages again in the Inbox, by Message-ID (generic IMAP gives a
// moved message a new Node ID), oldest first.
func (r *Repository) RefsInInbox(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, refs []SnoozeRef) ([]SnoozeRef, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return nil, mail.ErrConflict
	}
	rfcIDs, messageIDs := snoozeRefKeys(refs)
	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT msg.id, COALESCE(msg.rfc_message_id,''), msg.received_at
		FROM node_memberships membership`+inboxMembershipJoin+`
		JOIN node_messages msg ON msg.account_id=membership.account_id AND msg.id=membership.message_id
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2
		  AND (msg.rfc_message_id = ANY($3::text[]) OR msg.id = ANY($4::text[]))
		ORDER BY msg.received_at, msg.id`, account.String(), logical.Bytes(), rfcIDs, messageIDs)
	return scanSnoozeRefs(rows, err)
}

// WakeableSnoozes lists active snoozes a new message belongs to: same thread, or its
// References/In-Reply-To name a snoozed message.
func (r *Repository) WakeableSnoozes(ctx context.Context, tx pgx.Tx, account identity.AccountID, threadID string, references []string) ([]Snooze, error) {
	if tx == nil || account.IsZero() {
		return nil, mail.ErrConflict
	}
	if references == nil {
		references = []string{}
	}
	rows, err := tx.Query(ctx, `SELECT `+snoozeColumns+` FROM node_snoozes s
		WHERE account_id=$1 AND state='active'
		  AND (($2 <> '' AND thread_id=$2)
		       OR EXISTS (SELECT 1 FROM jsonb_array_elements(s.message_refs) ref WHERE ref->>'rfc_message_id' = ANY($3::text[])))
		ORDER BY job_id`, account.String(), threadID, references)
	return scanSnoozes(rows, err)
}

// MarkEarlyWake records that an active snooze's return sends no push because a block rule
// silences the conversation (a reply's wake is MarkReplyWake). A snooze that isn't active (or doesn't exist) is ErrNotFound.
func (r *Repository) MarkEarlyWake(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) error {
	if tx == nil || account.IsZero() || jobID == "" {
		return mail.ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE node_snoozes SET early_wake=true, updated_at=clock_timestamp() WHERE account_id=$1 AND job_id=$2 AND state='active'`, account.String(), jobID)
	return snoozeRowUpdated(tag.RowsAffected(), err)
}

// MarkReplyWake records that a reply woke an active snooze: MarkEarlyWake, with the reason that
// keeps a return record from being written. A snooze that isn't active is ErrNotFound.
func (r *Repository) MarkReplyWake(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) error {
	if tx == nil || account.IsZero() || jobID == "" {
		return mail.ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE node_snoozes SET early_wake=true, wake_reason=$3, updated_at=clock_timestamp() WHERE account_id=$1 AND job_id=$2 AND state='active'`, account.String(), jobID, SnoozeWakeReply)
	return snoozeRowUpdated(tag.RowsAffected(), err)
}

// RecentlyFinishedSnoozes lists snoozes that ended (returned, cancelled or failed) since
// `since`, newest first, for the folder worker's rescue sweep: with more than `limit` in the
// window, the ones that ended last are swept (an oldest-first page would starve them). A provider move reaches the
// projection only when the Node syncs the folder, so mail can land in the folder after its
// snooze ended (a move into the folder that was still running, a return or rescue that saw a
// stale folder); the sweep moves it out again.
func (r *Repository) RecentlyFinishedSnoozes(ctx context.Context, since time.Time, limit int) ([]Snooze, error) {
	if r == nil || r.pool == nil || limit <= 0 {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT `+snoozeColumns+` FROM node_snoozes WHERE state IN ('returned','cancelled','failed') AND updated_at >= $1 ORDER BY updated_at DESC, job_id LIMIT $2`, since, limit)
	return scanSnoozes(rows, err)
}

// SnoozeCursor is where the slow sweep's walk over StrandedSnoozes stopped: the last snooze it
// read. The zero cursor starts from the newest.
type SnoozeCursor struct {
	UpdatedAt time.Time
	AccountID identity.AccountID
	JobID     string
}

// StrandedSnoozes lists ended snoozes (returned, cancelled, failed) that last changed before
// endedBefore, past the rescue sweep's window, of which the projection still shows a message
// in the snooze's folder, newest first, after the cursor. The folder worker's slow sweep walks
// them a batch at a time, so no snooze's mail stays hidden for good, however old it is.
func (r *Repository) StrandedSnoozes(ctx context.Context, endedBefore time.Time, after SnoozeCursor, limit int) ([]Snooze, error) {
	if r == nil || r.pool == nil || limit <= 0 {
		return nil, mail.ErrConflict
	}
	from, account := endedBefore, ""
	if !after.UpdatedAt.IsZero() && after.UpdatedAt.Before(endedBefore) {
		from, account = after.UpdatedAt, after.AccountID.String()
	}
	rows, err := r.pool.Query(ctx, `SELECT `+snoozeColumns+` FROM node_snoozes s
		WHERE s.state IN ('returned','cancelled','failed')
		  AND (s.updated_at < $1 OR (s.updated_at = $1 AND (s.account_id::text, s.job_id) > ($2, $3)))
		  AND `+snoozeMailInFolder+`
		ORDER BY s.updated_at DESC, s.account_id::text, s.job_id LIMIT $4`, from, account, after.JobID, limit)
	return scanSnoozes(rows, err)
}

// TouchEndedSnoozeInTx marks an ended snooze as just changed, in the caller's transaction:
// the slow sweep's rescue of old mail puts the snooze back in the rescue window, so the rules
// leave that mail alone, it isn't pushed as new mail, and the regular sweep follows it up.
func (r *Repository) TouchEndedSnoozeInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) error {
	if tx == nil || account.IsZero() || jobID == "" {
		return mail.ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE node_snoozes SET updated_at=clock_timestamp() WHERE account_id=$1 AND job_id=$2 AND state IN ('returned','cancelled','failed')`, account.String(), jobID)
	return snoozeRowUpdated(tag.RowsAffected(), err)
}

// LiveSnoozeRefKeys returns the Message-IDs and Node message IDs of the messages that the
// mailbox's live snoozes (awaiting_folder, active, returning) other than exceptJobID hold,
// so a rescue of an ended snooze never pulls a newer snooze's mail out of the folder.
func (r *Repository) LiveSnoozeRefKeys(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, exceptJobID string) (map[string]bool, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `
		SELECT COALESCE(ref->>'rfc_message_id',''), COALESCE(ref->>'message_id','') FROM node_snoozes s, jsonb_array_elements(s.message_refs) ref
		WHERE s.account_id=$1 AND s.logical_mailbox=$2 AND s.job_id<>$3 AND s.state IN ('awaiting_folder','active','returning')`,
		account.String(), logical.Bytes(), exceptJobID)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	held := map[string]bool{}
	for rows.Next() {
		var rfc, id string
		if err := rows.Scan(&rfc, &id); err != nil {
			return nil, normalizeNodeError(err)
		}
		if rfc != "" {
			held[rfc] = true
		}
		if id != "" {
			held[id] = true
		}
	}
	return held, normalizeNodeError(rows.Err())
}

// CancelPendingIngestActionsInTx ends a phase's not-yet-claimed Node actions
// (node_ingest_actions), so a snooze-in move still in backoff never runs after a rescue. A
// claimed ('running') action finishes; the rescue sweep catches what it moves.
func (r *Repository) CancelPendingIngestActionsInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, source, sourceRef string) (int, error) {
	if tx == nil || account.IsZero() || source == "" || sourceRef == "" {
		return 0, mail.ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE node_ingest_actions SET state='failed', last_error='cancelled by snooze rescue', completed_at=clock_timestamp()
		WHERE account_id=$1 AND source=$2 AND source_ref=$3 AND state='pending'`, account.String(), source, sourceRef)
	if err != nil {
		return 0, normalizeNodeError(err)
	}
	return int(tag.RowsAffected()), nil
}

// snoozeReturnedMessageQuery matches ($1 account, $2 Node message ID) a message a snooze is
// bringing back to the Inbox or did in the last day, the window ReturnedBySnooze and the
// rescue sweep use: one of the snooze's messages, by its Node ID (stable on Gmail) or by its
// Message-ID (a moved copy on generic IMAP has a new Node ID).
const snoozeReturnedMessageQuery = `SELECT 1 FROM node_snoozes s, jsonb_array_elements(s.message_refs) ref, node_messages msg
	WHERE s.account_id=$1 AND msg.account_id=$1 AND msg.id=$2
	  AND (s.state='returning' OR (s.state IN ('returned','cancelled','failed') AND s.updated_at > clock_timestamp() - interval '1 day'))
	  AND (ref->>'message_id' = msg.id OR (COALESCE(msg.rfc_message_id,'') <> '' AND ref->>'rfc_message_id' = msg.rfc_message_id))`

// ReturnedBySnooze reports which of these Message-IDs a snooze is returning to the Inbox, or
// ended in the last day, so the rules hook leaves them alone (snooze spec §4.4). The day is the
// folder worker's rescue sweep window: a returned, cancelled or failed snooze's mail can still
// be moved back to the Inbox in it.
func (r *Repository) ReturnedBySnooze(ctx context.Context, tx pgx.Tx, account identity.AccountID, rfcMessageIDs []string) (map[string]bool, error) {
	if tx == nil || account.IsZero() {
		return nil, mail.ErrConflict
	}
	if len(rfcMessageIDs) == 0 {
		return map[string]bool{}, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT ref->>'rfc_message_id' FROM node_snoozes s, jsonb_array_elements(s.message_refs) ref
		WHERE s.account_id=$1 AND (s.state='returning'
			OR (s.state IN ('returned','cancelled','failed') AND s.updated_at > clock_timestamp() - interval '1 day'))
		  AND ref->>'rfc_message_id' = ANY($2::text[])`, account.String(), rfcMessageIDs)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	result := make(map[string]bool, len(ids))
	for _, id := range ids {
		result[id] = true
	}
	return result, nil
}

// SnoozeReturnSilenced reports whether a snooze_returned push about a conversation must stay
// silent because the account's mail rules silence or junk its sender (Block Sender). The push
// is published by the snooze handler, not through NotificationContentEvidence, so it asks here,
// about two messages: the one the push names (messageID), and the conversation's newest Inbox
// message (one that arrived while it was snoozed, from a sender a rule silences, didn't wake it).
//
// It fails closed: a message that can't be read, or rules that can't be read for a reason
// retrying won't fix, keep the push silent. Database and context errors are returned, so the
// caller retries with nothing done.
func (r *Repository) SnoozeReturnSilenced(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, threadID, messageID string) (bool, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return false, mail.ErrConflict
	}
	if mail.MessageID(messageID).Validate() != nil {
		return true, nil
	}
	candidates := []string{messageID}
	if threadID != "" {
		var newest string
		err := r.pool.QueryRow(ctx, `
			SELECT msg.id FROM node_memberships membership`+inboxMembershipJoin+`
			JOIN node_messages msg ON msg.account_id=membership.account_id AND msg.id=membership.message_id
			WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND msg.thread_id=$3
			ORDER BY msg.received_at DESC, msg.id DESC LIMIT 1`, account.String(), logical.Bytes(), threadID).Scan(&newest)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, normalizeNodeError(err)
		}
		if newest != "" && newest != messageID {
			candidates = append(candidates, newest)
		}
	}
	for _, candidate := range candidates {
		message, err := r.snoozeRuleMessage(ctx, account, candidate)
		if errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrConflict) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		silenced, err := r.ruleSilencesNotification(ctx, account, logical, message)
		if err != nil {
			if !persistentRuleReadError(err) {
				return false, err
			}
			slog.Warn("node snooze return rules unreadable; return not pushed", "error_class", "rules_unreadable")
			return true, nil
		}
		if silenced {
			return true, nil
		}
	}
	return false, nil
}

// snoozeRuleMessage reads what a rule sees of a stored message (ruleMessage): its sender,
// From, To, Cc and subject. A message that is gone is ErrNotFound.
func (r *Repository) snoozeRuleMessage(ctx context.Context, account identity.AccountID, id string) (mail.Message, error) {
	var message mail.Message
	var from, to, cc string
	err := r.pool.QueryRow(ctx, `SELECT sender, subject, from_addresses::text, to_addresses::text, cc_addresses::text FROM node_messages WHERE account_id=$1 AND id=$2`,
		account.String(), id).Scan(&message.Sender, &message.Subject, &from, &to, &cc)
	if errors.Is(err, pgx.ErrNoRows) {
		return mail.Message{}, mail.ErrNotFound
	}
	if err != nil {
		return mail.Message{}, normalizeNodeError(err)
	}
	for _, value := range []struct {
		encoded string
		target  *[]mail.Address
	}{{from, &message.From}, {to, &message.To}, {cc, &message.CC}} {
		if err := decodeProjectionJSON(value.encoded, value.target); err != nil {
			return mail.Message{}, mail.ErrConflict
		}
	}
	return message, nil
}

// SnoozeFolder returns the account's Snoozed folder path, whether it's known, and whether the
// Node has synced it (an active provider mailbox with an observed UIDVALIDITY, which moves
// into it need).
func (r *Repository) SnoozeFolder(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (string, bool, bool, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return "", false, false, mail.ErrConflict
	}
	var path string
	var synced bool
	err := r.pool.QueryRow(ctx, `
		SELECT folder.folder_path, EXISTS (SELECT 1 FROM node_provider_mailboxes provider
			WHERE provider.account_id=folder.account_id AND provider.logical_mailbox=folder.logical_mailbox
			  AND provider.provider_mailbox_id=folder.folder_path AND provider.active
			  AND provider.observed_uid_validity IS NOT NULL AND provider.observed_uid_validity > 0)
		FROM node_snooze_folders folder WHERE folder.account_id=$1 AND folder.logical_mailbox=$2`,
		account.String(), logical.Bytes()).Scan(&path, &synced)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, normalizeNodeError(err)
	}
	return path, true, synced, nil
}

// SaveSnoozeFolder records the provider path of the account's Snoozed folder unless one is
// already recorded, and returns the recorded path: the first save wins, so two workers
// never disagree about the folder.
func (r *Repository) SaveSnoozeFolder(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, path string) (string, error) {
	if r == nil || r.pool == nil || account.IsZero() || path == "" {
		return "", mail.ErrConflict
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO node_snooze_folders(account_id,logical_mailbox,folder_path) VALUES($1,$2,$3)
		ON CONFLICT (tenant_id,account_id,logical_mailbox) DO NOTHING`, account.String(), logical.Bytes(), path); err != nil {
		return "", normalizeNodeError(err)
	}
	return r.storedSnoozeFolder(ctx, account, logical)
}

// ReplaceSnoozeFolder moves the recorded folder from `from` to `to`, only while `from` is
// still the recorded one, and returns the recorded path. The folder ensurer uses it when the
// provider's folder is now found under another name (the recorded one was deleted there).
func (r *Repository) ReplaceSnoozeFolder(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, from, to string) (string, error) {
	if r == nil || r.pool == nil || account.IsZero() || from == "" || to == "" {
		return "", mail.ErrConflict
	}
	if _, err := r.pool.Exec(ctx, `UPDATE node_snooze_folders SET folder_path=$4 WHERE account_id=$1 AND logical_mailbox=$2 AND folder_path=$3`,
		account.String(), logical.Bytes(), from, to); err != nil {
		return "", normalizeNodeError(err)
	}
	return r.storedSnoozeFolder(ctx, account, logical)
}

func (r *Repository) storedSnoozeFolder(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (string, error) {
	var stored string
	err := r.pool.QueryRow(ctx, `SELECT folder_path FROM node_snooze_folders WHERE account_id=$1 AND logical_mailbox=$2`, account.String(), logical.Bytes()).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", mail.ErrNotFound
	}
	return stored, normalizeNodeError(err)
}
