package sqlite

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"
)

// The mail intent journal's writes (P4-e2, family journal): the ports of SQLiteMailStore+NodeMailMode.swift's
// "Mail intent journal" section. Every user mail change on a Node-backed account is journaled before it is
// dispatched, and the journal is the admitted-work guard: once work may have left toward the Node it can never
// be dispatched directly or resent.
//
// Swift probes the journal table (`requireMailIntentJournal`, `requireBatchOperations`, the
// `mailIntentJournalStatus() == .available` early returns); the core always has it, so those probes are gone.
//
// Swift retries deferDirectMailIntent and failDeferredDirectMailIntent once on SQLITE_BUSY/SQLITE_LOCKED
// (`retryingOnceWhenBusy`), so a provably pre-effect deferral isn't stranded in `dispatching(direct)` by a busy
// database. The core has one writer connection whose busy timeout (BusyTimeout) already waits for the lock, so
// the ops don't retry; a Swift wrapper may still retry the whole op once on a storage error.
//
// Change log: the Swift journal writes post no signal of their own; MailIntentRouter posts `.mailbox` after
// them (the "Waiting for Sync Node" badges and Not-sent marks read the journal). So every op here that changes
// a row's state, route, key or deferral logs ChangeMailbox with the rows' message IDs (an entry without IDs when
// the rows name no message: drafts, credential pushes). Pure bookkeeping (batch bytes pruned, `reported`) logs
// nothing.

// MailIntentKind is Swift's MailIntentKind raw value.
type MailIntentKind string

const (
	MailIntentMarkRead       MailIntentKind = "mark_read"
	MailIntentMarkUnread     MailIntentKind = "mark_unread"
	MailIntentArchive        MailIntentKind = "archive"
	MailIntentDelete         MailIntentKind = "delete"
	MailIntentFlag           MailIntentKind = "flag"
	MailIntentUnflag         MailIntentKind = "unflag"
	MailIntentMove           MailIntentKind = "move"
	MailIntentSaveDraft      MailIntentKind = "save_draft"
	MailIntentSend           MailIntentKind = "send"
	MailIntentCredentialPush MailIntentKind = "credential_push"
)

func (k MailIntentKind) valid() bool {
	switch k {
	case MailIntentMarkRead, MailIntentMarkUnread, MailIntentArchive, MailIntentDelete, MailIntentFlag,
		MailIntentUnflag, MailIntentMove, MailIntentSaveDraft, MailIntentSend, MailIntentCredentialPush:
		return true
	}
	return false
}

// targetsMessage is Swift's MailIntentKind.targetsMessage.
func (k MailIntentKind) targetsMessage() bool {
	switch k {
	case MailIntentMarkRead, MailIntentMarkUnread, MailIntentArchive, MailIntentDelete, MailIntentFlag,
		MailIntentUnflag, MailIntentMove:
		return true
	}
	return false
}

// targetsDraft is Swift's MailIntentKind.targetsDraft.
func (k MailIntentKind) targetsDraft() bool { return k == MailIntentSaveDraft || k == MailIntentSend }

// MailIntentRoute is Swift's MailIntentRoute raw value.
type MailIntentRoute string

const (
	MailIntentRouteNode   MailIntentRoute = "node"
	MailIntentRouteDirect MailIntentRoute = "direct"
)

func (r MailIntentRoute) valid() bool { return r == MailIntentRouteNode || r == MailIntentRouteDirect }

// MailIntentState is Swift's MailIntentState raw value.
type MailIntentState string

const (
	MailIntentPending                 MailIntentState = "pending"
	MailIntentDispatching             MailIntentState = "dispatching"
	MailIntentAdmitted                MailIntentState = "admitted"
	MailIntentConfirmed               MailIntentState = "confirmed"
	MailIntentUncertain               MailIntentState = "uncertain"
	MailIntentFailed                  MailIntentState = "failed"
	MailIntentUnconfirmedAfterRemoval MailIntentState = "unconfirmed_after_removal"
	MailIntentUnconfirmed             MailIntentState = "unconfirmed"
)

func (s MailIntentState) valid() bool {
	switch s {
	case MailIntentPending, MailIntentDispatching, MailIntentAdmitted, MailIntentConfirmed, MailIntentUncertain,
		MailIntentFailed, MailIntentUnconfirmedAfterRemoval, MailIntentUnconfirmed:
		return true
	}
	return false
}

// DirectDeferralReason is Swift's DirectDeferralReason raw value.
type DirectDeferralReason string

const (
	DeferralMailServerUnreachable DirectDeferralReason = "mail_server_unreachable"
	DeferralSignInRefusedForNow   DirectDeferralReason = "sign_in_refused_for_now"
	DeferralGoogleUnreachable     DirectDeferralReason = "google_unreachable"
)

func (r DirectDeferralReason) valid() bool {
	return r == DeferralMailServerUnreachable || r == DeferralSignInRefusedForNow || r == DeferralGoogleUnreachable
}

// MailIntentRecord is Swift's MailIntentRecord as decodeMailIntent reads it from a mail_intent_journal row.
// IdempotencyKey is the stored key or, without one, the operation ID (Swift's init default). Dates are seconds
// since 1970.
type MailIntentRecord struct {
	OperationID              string                `json:"operationID"`
	AccountID                string                `json:"accountID"`
	Kind                     MailIntentKind        `json:"kind"`
	Route                    *MailIntentRoute      `json:"route,omitempty"`
	State                    MailIntentState       `json:"state"`
	MessageID                *string               `json:"messageID,omitempty"`
	DraftID                  *string               `json:"draftID,omitempty"`
	CreatedAt                float64               `json:"createdAt"`
	UpdatedAt                float64               `json:"updatedAt"`
	IdempotencyKey           string                `json:"idempotencyKey"`
	ContentHash              *string               `json:"contentHash,omitempty"`
	ArchiveMailbox           *string               `json:"archiveMailbox,omitempty"`
	SendRevision             *string               `json:"sendRevision,omitempty"`
	DeferralCount            int64                 `json:"deferralCount"`
	DeferralReason           *DirectDeferralReason `json:"deferralReason,omitempty"`
	FirstDeferredAt          *float64              `json:"firstDeferredAt,omitempty"`
	DeferralDueAt            *float64              `json:"deferralDueAt,omitempty"`
	NextAttemptAt            *float64              `json:"nextAttemptAt,omitempty"`
	SendLaterBaseRevision    *string               `json:"sendLaterBaseRevision,omitempty"`
	SendLaterCarriesMarkdown bool                  `json:"sendLaterCarriesMarkdown"`
	// NotBefore is when the change may leave (its undo window, O2); nil leaves at once.
	NotBefore *float64 `json:"notBefore,omitempty"`
	// Actor is who made the change (#24); nil until it is filled.
	Actor *string `json:"actor,omitempty"`
	// Withdrawal says how a failed row ended without effect when it wasn't refused (cancelled, message_gone).
	Withdrawal *MailIntentWithdrawal `json:"withdrawal,omitempty"`
}

// MailIntentWithdrawal is how a `failed` row ended without effect when nothing refused it.
type MailIntentWithdrawal string

const (
	// WithdrawalCancelled: undone inside its undo window; it never left and its presentation was put back exactly.
	WithdrawalCancelled MailIntentWithdrawal = "cancelled"
	// WithdrawalMessageGone: the message is gone everywhere; nothing was put back.
	WithdrawalMessageGone MailIntentWithdrawal = "message_gone"
)

func (w MailIntentWithdrawal) valid() bool {
	return w == WithdrawalCancelled || w == WithdrawalMessageGone
}

const mailIntentColumns = `operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at,
	idempotency_key, content_hash, archive_mailbox, send_revision, deferral_count, deferral_reason,
	first_deferred_at, deferral_due_at, next_attempt_at, send_later_base_revision, send_later_carries_markdown,
	not_before, actor, withdrawal`

type journalScanner interface{ Scan(dest ...any) error }

func journalString(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func journalFloat(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

// scanMailIntent is Swift's decodeMailIntent: an unknown kind, state, route or deferral reason is
// invalidMailIntent.
func scanMailIntent(row journalScanner) (MailIntentRecord, error) {
	var (
		r                                                                              MailIntentRecord
		kind, state                                                                    string
		route, messageID, draftID, key, hash, archive, revision, reason, sendLaterBase sql.NullString
		actor, withdrawal                                                              sql.NullString
		firstDeferred, deferralDue, nextAttempt, notBefore                             sql.NullFloat64
		markdown                                                                       sql.NullInt64
	)
	if err := row.Scan(&r.OperationID, &r.AccountID, &kind, &route, &state, &messageID, &draftID, &r.CreatedAt,
		&r.UpdatedAt, &key, &hash, &archive, &revision, &r.DeferralCount, &reason, &firstDeferred, &deferralDue,
		&nextAttempt, &sendLaterBase, &markdown, &notBefore, &actor, &withdrawal); err != nil {
		return MailIntentRecord{}, err
	}
	r.Kind, r.State = MailIntentKind(kind), MailIntentState(state)
	if !r.Kind.valid() || !r.State.valid() {
		return MailIntentRecord{}, Refuse(RefusalInvalidMailIntent, "stored kind/state ", kind, "/", state)
	}
	if route.Valid {
		value := MailIntentRoute(route.String)
		if !value.valid() {
			return MailIntentRecord{}, Refuse(RefusalInvalidMailIntent, "stored route ", route.String)
		}
		r.Route = &value
	}
	if reason.Valid {
		value := DirectDeferralReason(reason.String)
		if !value.valid() {
			return MailIntentRecord{}, Refuse(RefusalInvalidMailIntent, "stored deferral reason ", reason.String)
		}
		r.DeferralReason = &value
	}
	r.MessageID, r.DraftID = journalString(messageID), journalString(draftID)
	r.IdempotencyKey = r.OperationID
	if key.Valid {
		r.IdempotencyKey = key.String
	}
	r.ContentHash, r.ArchiveMailbox, r.SendRevision = journalString(hash), journalString(archive), journalString(revision)
	r.FirstDeferredAt, r.DeferralDueAt, r.NextAttemptAt = journalFloat(firstDeferred), journalFloat(deferralDue), journalFloat(nextAttempt)
	r.SendLaterBaseRevision = journalString(sendLaterBase)
	r.SendLaterCarriesMarkdown = markdown.Valid && markdown.Int64 != 0
	r.NotBefore, r.Actor = journalFloat(notBefore), journalString(actor)
	if withdrawal.Valid {
		value := MailIntentWithdrawal(withdrawal.String)
		if !value.valid() {
			return MailIntentRecord{}, Refuse(RefusalInvalidMailIntent, "stored withdrawal ", withdrawal.String)
		}
		r.Withdrawal = &value
	}
	return r, nil
}

// fetchMailIntent is Swift's fetchMailIntent: nil when the operation was never journaled.
func fetchMailIntent(o *OpTx, operationID string) (*MailIntentRecord, error) {
	r, err := scanMailIntent(o.QueryRow(`SELECT `+mailIntentColumns+` FROM mail_intent_journal WHERE operation_id = ?`, operationID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// requireMailIntent is Swift's requireMailIntent.
func requireMailIntent(o *OpTx, operationID string) (MailIntentRecord, error) {
	r, err := fetchMailIntent(o, operationID)
	if err != nil {
		return MailIntentRecord{}, err
	}
	if r == nil {
		return MailIntentRecord{}, Refuse(RefusalMailIntentNotFound, operationID)
	}
	return *r, nil
}

func queryMailIntents(o *OpTx, where string, args ...any) ([]MailIntentRecord, error) {
	rows, err := o.Query(`SELECT `+mailIntentColumns+` FROM mail_intent_journal `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []MailIntentRecord{}
	for rows.Next() {
		r, err := scanMailIntent(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// changedIntents logs ChangeMailbox for records: their message IDs (an entry without IDs when none names one), and
// ChangeIntentChanged for their operation IDs (client-runtime B1).
func changedIntents(o *OpTx, records ...MailIntentRecord) {
	ids, operations := []string{}, make([]string, 0, len(records))
	for _, r := range records {
		if r.MessageID != nil {
			ids = append(ids, *r.MessageID)
		}
		operations = append(operations, r.OperationID)
	}
	o.Changed(ChangeMailbox, ids...)
	if len(operations) > 0 {
		o.Changed(ChangeIntentChanged, operations...)
	}
}

// changedIntentRows logs ChangeMailbox for the message IDs of the journal rows matching where (read before the
// UPDATE that changes them, in the same transaction), and ChangeIntentChanged for their operation IDs, when any
// row matches. It returns how many matched.
func changedIntentRows(o *OpTx, where string, args ...any) (int, error) {
	rows, err := o.Query(`SELECT operation_id, message_id FROM mail_intent_journal `+where, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	ids, operations := []string{}, []string{}
	for rows.Next() {
		var operation string
		var id sql.NullString
		if err := rows.Scan(&operation, &id); err != nil {
			return 0, err
		}
		operations = append(operations, operation)
		if id.Valid {
			ids = append(ids, id.String)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(operations) > 0 {
		o.Changed(ChangeMailbox, ids...)
		o.Changed(ChangeIntentChanged, operations...)
	}
	return len(operations), nil
}

// journalExecOne runs an UPDATE that must change exactly one row, else generationConflict (Swift's
// `guard database.changesCount == 1`).
func journalExecOne(o *OpTx, query string, args ...any) error {
	result, err := o.Exec(query, args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return Refuse(RefusalGenerationConflict)
	}
	return nil
}

var canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// isValidOperationID is Swift's MailIntentRecord.isValidOperationID: a canonical lower-case UUID.
func isValidOperationID(value string) bool { return canonicalUUID.MatchString(value) }

// journalIsUInt64 is Swift's `UInt64(value) != nil`: decimal digits with an optional leading `+`, within UInt64.
func journalIsUInt64(value string) bool {
	digits := strings.TrimPrefix(value, "+")
	if digits == "" {
		return false
	}
	var n uint64
	for _, c := range digits {
		if c < '0' || c > '9' {
			return false
		}
		d := uint64(c - '0')
		if n > (^uint64(0)-d)/10 {
			return false
		}
		n = n*10 + d
	}
	return true
}

// hasValidTarget is Swift's MailIntentRecord.hasValidTarget.
func hasValidTarget(kind MailIntentKind, messageID, draftID *string) bool {
	return (messageID != nil) == kind.targetsMessage() && (draftID != nil) == kind.targetsDraft()
}

// hasValidFolder is Swift's MailIntentRecord.hasValidFolder.
func hasValidFolder(kind MailIntentKind, folder *string) bool {
	switch kind {
	case MailIntentArchive:
		return true
	case MailIntentMove:
		return folder != nil && *folder != ""
	default:
		return folder == nil
	}
}

func journalEqualOptional(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func journalInvalidEnum(name string, value any) error {
	return &InvalidOpError{Message: fmt.Sprintf("unknown %s %v", name, value)}
}

// mayRecordOutcome is Swift's MailIntentTransition.mayRecordOutcome.
func mayRecordOutcome(from, to MailIntentState, route *MailIntentRoute) bool {
	if route == nil {
		return false
	}
	in := func(states ...MailIntentState) bool {
		for _, s := range states {
			if s == to {
				return true
			}
		}
		return false
	}
	switch {
	case *route == MailIntentRouteNode && from == MailIntentDispatching:
		return in(MailIntentAdmitted, MailIntentConfirmed, MailIntentUncertain, MailIntentFailed)
	case *route == MailIntentRouteDirect && from == MailIntentDispatching:
		return in(MailIntentConfirmed, MailIntentFailed)
	case *route == MailIntentRouteNode && from == MailIntentAdmitted:
		return in(MailIntentConfirmed, MailIntentUncertain, MailIntentFailed)
	case *route == MailIntentRouteNode && from == MailIntentUncertain:
		return in(MailIntentConfirmed, MailIntentFailed, MailIntentUnconfirmed)
	}
	return false
}

// mayDispatchDirect is Swift's MailIntentGuard.mayDispatchDirect.
func mayDispatchDirect(r MailIntentRecord) bool {
	return r.State == MailIntentPending && r.Route == nil && r.Kind != MailIntentCredentialPush
}

// clearDirectDeferrals is Swift's clearDirectDeferrals.
func clearDirectDeferrals(o *OpTx, operationID string) error {
	_, err := o.Exec(`UPDATE mail_intent_journal
		SET deferral_count = 0, deferral_reason = NULL, first_deferred_at = NULL,
			deferral_due_at = NULL, next_attempt_at = NULL
		WHERE operation_id = ?`, operationID)
	return err
}

// fetchOlderPendingIntent is Swift's fetchOlderPendingIntent(sharingTargetWith:): the oldest still-unrouted
// pending change (in drain order) older than record's that touches the same message or draft.
func fetchOlderPendingIntent(o *OpTx, record MailIntentRecord) (*MailIntentRecord, error) {
	if record.MessageID == nil && record.DraftID == nil {
		return nil, nil
	}
	found, err := queryMailIntents(o, `
		WHERE account_id = ? AND state = 'pending' AND route IS NULL AND kind != 'credential_push'
		  AND operation_id != ?
		  AND ((? IS NOT NULL AND message_id = ?) OR (? IS NOT NULL AND draft_id = ?))
		  AND (created_at < ? OR (created_at = ? AND operation_id < ?))
		ORDER BY created_at, operation_id
		LIMIT 1`,
		record.AccountID, record.OperationID,
		record.MessageID, record.MessageID, record.DraftID, record.DraftID,
		record.CreatedAt, record.CreatedAt, record.OperationID)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return &found[0], nil
}

// MailIntentResult is the result of the ops that return one journal row.
type MailIntentResult struct {
	Kind   string           `json:"kind"`
	Record MailIntentRecord `json:"record"`
}

// MailIntentsResult is the result of the ops that return journal rows.
type MailIntentsResult struct {
	Kind    string             `json:"kind"`
	Records []MailIntentRecord `json:"records"`
}

// MailIntentCountResult is the result of the account-level ops that return how many rows changed.
type MailIntentCountResult struct {
	Kind  string `json:"kind"`
	Count int64  `json:"count"`
}

// JournalVoidResult is the result of an op whose Swift method returns nothing.
type JournalVoidResult struct {
	Kind string `json:"kind"`
}
