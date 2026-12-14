package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// A pure Direct account's changes on the router (client-runtime design §2.2-§2.5, slice A2): the journal row, its
// early presentation and its undo entry are written in one transaction before any provider call; the provider's answer
// settles the row and its presentation in one more (SettleDirectMailIntent), or withdraws it (CancelMailIntent inside
// the undo window, WithdrawGoneMailIntent when the message is gone everywhere, the router's refusals otherwise).

// The undo stack's bounds (O1 b): at most UndoStackDepth entries per scope, each open UndoEntryLifetimeSeconds.
const (
	UndoStackDepth           = 20
	UndoEntryLifetimeSeconds = 600.0
)

// RefusalNotCancellable: the change has begun leaving (or ended) and can't be cancelled; undo journals its inverse.
const RefusalNotCancellable Refusal = "notCancellable"

func init() {
	RegisterOp(FamilyDirect, "JournalDirectMailIntent", Op(journalDirectMailIntent))
	RegisterOp(FamilyDirect, "CancelMailIntent", Op(cancelMailIntent))
	RegisterOp(FamilyDirect, "SettleDirectMailIntent", Op(settleDirectMailIntent))
	RegisterOp(FamilyDirect, "WithdrawGoneMailIntent", Op(withdrawGoneMailIntent))
	RegisterOp(FamilyDirect, "MarkUndoEntryUndone", Op(markUndoEntryUndone))
	RegisterOp(FamilyDirect, "RecordUndoEntry", Op(recordUndoEntryOp))
}

// DirectUndoRequest asks JournalDirectMailIntent for an undo entry covering the change.
type DirectUndoRequest struct {
	EntryID   string  `json:"entryID"`
	Scope     string  `json:"scope"`
	Title     string  `json:"title"`
	ExpiresAt float64 `json:"expiresAt"`
}

// JournalDirectMailIntentOp journals a Direct account's message change and, for a placement or a star, shows it
// (ShowQueuedMailChange), with its undo entry when Undo asks for one, in one transaction.
type JournalDirectMailIntentOp struct {
	OperationID string             `json:"operationID"`
	AccountID   string             `json:"accountID"`
	Kind        MailIntentKind     `json:"intentKind"`
	MessageID   string             `json:"messageID"`
	Folder      *string            `json:"folder,omitempty"`
	NotBefore   *float64           `json:"notBefore,omitempty"`
	Actor       *string            `json:"actor,omitempty"`
	Undo        *DirectUndoRequest `json:"undo,omitempty"`
	Now         float64            `json:"now"`
}

// JournalDirectMailIntentResult is the journaled row, whether it was shown, and its undo entry ("" for none).
type JournalDirectMailIntentResult struct {
	Kind        string           `json:"kind"`
	Record      MailIntentRecord `json:"record"`
	Shown       bool             `json:"shown"`
	UndoEntryID string           `json:"undoEntryID,omitempty"`
}

func journalDirectMailIntent(o *OpTx, in JournalDirectMailIntentOp) (any, error) {
	existing, err := fetchMailIntent(o, in.OperationID)
	if err != nil {
		return nil, err
	}
	messageID := in.MessageID
	if _, err := journalMailIntent(o, JournalMailIntentOp{OperationID: in.OperationID, AccountID: in.AccountID, Kind: in.Kind,
		MessageID: &messageID, ArchiveMailbox: in.Folder, NotBefore: in.NotBefore, Actor: in.Actor, Now: in.Now}); err != nil {
		return nil, err
	}
	result := JournalDirectMailIntentResult{Kind: "JournalDirectMailIntentResult"}
	if existing == nil {
		if confirmedChangeKinds[string(in.Kind)] {
			shown, err := showQueuedMailChangeOp(o, ShowQueuedMailChangeOp{OperationID: in.OperationID, Kind: string(in.Kind),
				MessageID: in.MessageID, Folder: in.Folder, Now: in.Now})
			if err != nil {
				return nil, err
			}
			result.Shown = shown.(ShowQueuedMailChangeResult).Shown
		}
		if in.Undo != nil {
			if err := recordUndoEntry(o, *in.Undo, in, in.Now); err != nil {
				return nil, err
			}
			result.UndoEntryID = in.Undo.EntryID
		}
	}
	record, err := requireMailIntent(o, in.OperationID)
	if err != nil {
		return nil, err
	}
	changedIntents(o, record)
	result.Record = record
	return result, nil
}

// UndoInverse is the change that undoes one operation once it has left (journaled as its own intent).
type UndoInverse struct {
	OperationID string         `json:"operationID"`
	Kind        MailIntentKind `json:"intentKind"`
	MessageID   string         `json:"messageID"`
	Folder      *string        `json:"folder,omitempty"`
}

// inverseOf is the change that undoes in once it has left, from what its presentation recorded: a placement moves the
// message back to the folder it was taken from (INBOX first); a star puts the old star back; read and unread swap.
// nil when nothing would change (a star already as asked, a placement that took no provider copy out).
func inverseOf(o *OpTx, in JournalDirectMailIntentOp) (*UndoInverse, error) {
	inverse := &UndoInverse{OperationID: in.OperationID, MessageID: in.MessageID}
	switch in.Kind {
	case MailIntentMarkRead:
		inverse.Kind = MailIntentMarkUnread
		return inverse, nil
	case MailIntentMarkUnread:
		inverse.Kind = MailIntentMarkRead
		return inverse, nil
	}
	var removed string
	var wasFlagged bool
	err := o.QueryRow(`SELECT removed_keys, was_flagged FROM mail_queued_changes WHERE operation_id = ?`, in.OperationID).Scan(&removed, &wasFlagged)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	switch in.Kind {
	case MailIntentFlag, MailIntentUnflag:
		if wasFlagged == (in.Kind == MailIntentFlag) {
			return nil, nil
		}
		inverse.Kind = MailIntentFlag
		if in.Kind == MailIntentFlag {
			inverse.Kind = MailIntentUnflag
		}
		return inverse, nil
	}
	keys := decodeQueuedRows(removed, in.AccountID)
	memberships := make([]MirroredMembership, len(keys))
	for index, key := range keys {
		memberships[index] = MirroredMembership{Key: key.Key, Flags: []string{}}
	}
	ordered := inboxFirstMemberships(memberships)
	if len(ordered) == 0 {
		return nil, nil
	}
	folder := ordered[0].Key.MailboxPath
	inverse.Kind, inverse.Folder = MailIntentMove, &folder
	return inverse, nil
}

func recordUndoEntry(o *OpTx, undo DirectUndoRequest, in JournalDirectMailIntentOp, now float64) error {
	if undo.EntryID == "" || undo.ExpiresAt <= now {
		return Refuse(RefusalInvalidMailIntent, "undo entry")
	}
	inverses := []UndoInverse{}
	inverse, err := inverseOf(o, in)
	if err != nil {
		return err
	}
	if inverse != nil {
		inverses = append(inverses, *inverse)
	}
	// An entry that already has the ID is one action's entry over several changes (PerformAction, agent-actions
	// slice 5): the change joins it, once (a re-submit of the same idempotency key journals nothing twice). Only a
	// change by the entry's own actor joins; another actor's change under the ID is refused (core/actions binds each
	// key to one action first, so this is the store's own guard).
	var storedOperations, storedInverse string
	var storedActor sql.NullString
	switch err := o.QueryRow(`SELECT operations, inverse, actor FROM undo_entries WHERE id = ?`, undo.EntryID).Scan(&storedOperations, &storedInverse, &storedActor); {
	case err == nil:
		if storedActor.Valid != (in.Actor != nil) || (in.Actor != nil && storedActor.String != *in.Actor) {
			return Refuse(RefusalInvalidMailIntent, "undo entry ", undo.EntryID, " is another actor's")
		}
		var ops []string
		var stored []UndoInverse
		if err := json.Unmarshal([]byte(storedOperations), &ops); err != nil {
			return fmt.Errorf("core store: undo entry %s operations: %w", undo.EntryID, err)
		}
		if err := json.Unmarshal([]byte(storedInverse), &stored); err != nil {
			return fmt.Errorf("core store: undo entry %s inverse: %w", undo.EntryID, err)
		}
		if slices.Contains(ops, in.OperationID) {
			return nil
		}
		operations, _ := json.Marshal(append(ops, in.OperationID))
		inverseJSON, _ := json.Marshal(append(stored, inverses...))
		_, err := o.Exec(`UPDATE undo_entries SET operations = ?, inverse = ? WHERE id = ?`, string(operations), string(inverseJSON), undo.EntryID)
		return err
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	operations, _ := json.Marshal([]string{in.OperationID})
	inverseJSON, _ := json.Marshal(inverses)
	if _, err := o.Exec(`INSERT INTO undo_entries (id, scope, title, actor, created_at, expires_at, state, operations, inverse)
		VALUES (?, ?, ?, ?, ?, ?, 'open', ?, ?)`, undo.EntryID, undo.Scope, undo.Title, in.Actor, now, undo.ExpiresAt,
		string(operations), string(inverseJSON)); err != nil {
		return err
	}
	_, err = o.Exec(`DELETE FROM undo_entries WHERE scope = ? AND id NOT IN (
		SELECT id FROM undo_entries WHERE scope = ? ORDER BY created_at DESC, rowid DESC LIMIT ?)`, undo.Scope, undo.Scope, UndoStackDepth)
	return err
}

// RecordUndoEntryOp makes the undo entry of a change already journaled and shown (a Node-backed account's, whose
// journal and presentation are their own writes).
type RecordUndoEntryOp struct {
	Undo        DirectUndoRequest `json:"undo"`
	OperationID string            `json:"operationID"`
	AccountID   string            `json:"accountID"`
	Kind        MailIntentKind    `json:"intentKind"`
	MessageID   string            `json:"messageID"`
	Actor       *string           `json:"actor,omitempty"`
	Now         float64           `json:"now"`
}

func recordUndoEntryOp(o *OpTx, in RecordUndoEntryOp) (any, error) {
	if err := recordUndoEntry(o, in.Undo, JournalDirectMailIntentOp{OperationID: in.OperationID, AccountID: in.AccountID, Kind: in.Kind,
		MessageID: in.MessageID, Actor: in.Actor}, in.Now); err != nil {
		return nil, err
	}
	return queuedKindResult{Kind: "RecordUndoEntryResult"}, nil
}

// CancelMailIntentOp cancels a change that hasn't begun leaving: `pending` with no route → `failed` (withdrawal
// cancelled), and its presentation is put back exactly (WithdrawQueuedMailChange), in one transaction.
type CancelMailIntentOp struct {
	OperationID string  `json:"operationID"`
	Now         float64 `json:"now"`
}

func cancelMailIntent(o *OpTx, in CancelMailIntentOp) (any, error) {
	current, err := requireMailIntent(o, in.OperationID)
	if err != nil {
		return nil, err
	}
	if current.State != MailIntentPending || current.Route != nil || current.MessageID == nil {
		return nil, Refuse(RefusalNotCancellable)
	}
	if err := journalExecOne(o, `UPDATE mail_intent_journal SET state = 'failed', withdrawal = 'cancelled', updated_at = ?,
			next_attempt_at = NULL
		WHERE operation_id = ? AND state = 'pending' AND route IS NULL`, in.Now, in.OperationID); err != nil {
		return nil, err
	}
	if _, err := withdrawQueuedMailChange(o, in.OperationID, in.Now); err != nil {
		return nil, err
	}
	return mailIntentResult("CancelMailIntentResult", o, in.OperationID)
}

// SettleDirectMailIntentOp records a Direct account's change the provider confirmed: `dispatching(direct)` →
// `confirmed`, its presentation settled (the queued row goes; the hold against Direct sync stays, direct_holds.go),
// and, when the provider named the new copy (COPYUID), that coordinate replaces the local placeholder in Destination's
// folder, in one transaction.
type SettleDirectMailIntentOp struct {
	OperationID string            `json:"operationID"`
	Destination *StableMessageKey `json:"destination,omitempty"`
	Now         float64           `json:"now"`
}

func settleDirectMailIntent(o *OpTx, in SettleDirectMailIntentOp) (any, error) {
	current, err := requireMailIntent(o, in.OperationID)
	if err != nil {
		return nil, err
	}
	if current.Route == nil || *current.Route != MailIntentRouteDirect || !mayRecordOutcome(current.State, MailIntentConfirmed, current.Route) {
		return nil, Refuse(RefusalGenerationConflict)
	}
	if err := journalExecOne(o, `UPDATE mail_intent_journal SET state = 'confirmed', updated_at = ?
		WHERE operation_id = ? AND state = 'dispatching' AND route = 'direct'`, in.Now, in.OperationID); err != nil {
		return nil, err
	}
	if err := clearDirectDeferrals(o, in.OperationID); err != nil {
		return nil, err
	}
	if d := in.Destination; d != nil && current.MessageID != nil && d.UIDValidity > 0 && d.UID > 0 {
		replaced, err := replacePlaceholderCopy(o.Ctx, o.Tx, current.AccountID, *current.MessageID, d.MailboxPath, d.UIDValidity, d.UID)
		if err != nil {
			return nil, err
		}
		if replaced {
			if err := projectSearchRefresh(o, *current.MessageID); err != nil {
				return nil, err
			}
			o.Changed(ChangeMailbox, *current.MessageID)
		}
	}
	if err := settleQueuedMailChange(o, in.OperationID); err != nil {
		return nil, err
	}
	return mailIntentResult("SettleDirectMailIntentResult", o, in.OperationID)
}

// WithdrawGoneMailIntentOp ends a change whose message a provider read found nowhere: `pending` or
// `dispatching(direct)` → `failed` (withdrawal message_gone). Nothing is put back: the message's local copies and
// holds go and it is marked deleted, as the next sync would find it.
type WithdrawGoneMailIntentOp struct {
	OperationID string  `json:"operationID"`
	Now         float64 `json:"now"`
}

func withdrawGoneMailIntent(o *OpTx, in WithdrawGoneMailIntentOp) (any, error) {
	current, err := requireMailIntent(o, in.OperationID)
	if err != nil {
		return nil, err
	}
	begun := current.State == MailIntentDispatching && current.Route != nil && *current.Route == MailIntentRouteDirect
	if !(begun || (current.State == MailIntentPending && current.Route == nil)) || current.MessageID == nil {
		return nil, Refuse(RefusalGenerationConflict)
	}
	if err := journalExecOne(o, `UPDATE mail_intent_journal SET state = 'failed', withdrawal = 'message_gone', updated_at = ?,
			next_attempt_at = NULL
		WHERE operation_id = ? AND state IN ('pending', 'dispatching')`, in.Now, in.OperationID); err != nil {
		return nil, err
	}
	messageID := *current.MessageID
	if _, err := o.Exec(`DELETE FROM mail_queued_changes WHERE operation_id = ?`, in.OperationID); err != nil {
		return nil, err
	}
	if err := forgetConfirmedChange(o, messageID); err != nil {
		return nil, err
	}
	if _, err := o.Exec(`DELETE FROM mailbox_messages WHERE message_id = ?`, messageID); err != nil {
		return nil, err
	}
	if _, err := o.Exec(`UPDATE messages SET is_deleted = 1 WHERE id = ?`, messageID); err != nil {
		return nil, err
	}
	if err := projectSearchRefresh(o, messageID); err != nil {
		return nil, err
	}
	o.Changed(ChangeMailbox, messageID)
	o.Changed(store.ChangeSoftDeleted, messageID)
	return mailIntentResult("WithdrawGoneMailIntentResult", o, in.OperationID)
}

// MarkUndoEntryUndoneOp marks an open entry undone (its undo ran).
type MarkUndoEntryUndoneOp struct {
	EntryID string  `json:"entryID"`
	Now     float64 `json:"now"`
}

func markUndoEntryUndone(o *OpTx, in MarkUndoEntryUndoneOp) (any, error) {
	if _, err := o.Exec(`UPDATE undo_entries SET state = 'undone' WHERE id = ? AND state = 'open'`, in.EntryID); err != nil {
		return nil, err
	}
	return queuedKindResult{Kind: "MarkUndoEntryUndoneResult"}, nil
}

// UndoEntry is one entry of the undo stack.
type UndoEntry struct {
	ID         string
	Scope      string
	Title      string
	Actor      *string
	CreatedAt  float64
	ExpiresAt  float64
	Undone     bool
	Operations []string
	Inverse    []UndoInverse
}

// Expired: the entry is past its lifetime at now.
func (e UndoEntry) Expired(now float64) bool { return e.ExpiresAt <= now }

const undoEntryColumns = `id, scope, title, actor, created_at, expires_at, state, operations, inverse`

func scanUndoEntry(row journalScanner) (UndoEntry, error) {
	var e UndoEntry
	var actor sql.NullString
	var state, operations, inverse string
	if err := row.Scan(&e.ID, &e.Scope, &e.Title, &actor, &e.CreatedAt, &e.ExpiresAt, &state, &operations, &inverse); err != nil {
		return UndoEntry{}, err
	}
	e.Actor, e.Undone = journalString(actor), state == "undone"
	if err := json.Unmarshal([]byte(operations), &e.Operations); err != nil {
		return UndoEntry{}, fmt.Errorf("core store: undo entry %s operations: %w", e.ID, err)
	}
	if err := json.Unmarshal([]byte(inverse), &e.Inverse); err != nil {
		return UndoEntry{}, fmt.Errorf("core store: undo entry %s inverse: %w", e.ID, err)
	}
	return e, nil
}

// UndoEntries are scope's undo entries, newest first.
func (d *DB) UndoEntries(ctx context.Context, scope string) ([]UndoEntry, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+undoEntryColumns+` FROM undo_entries WHERE scope = ? ORDER BY created_at DESC, rowid DESC`, scope)
	if err != nil {
		return nil, fmt.Errorf("core store: undo entries: %w", err)
	}
	defer rows.Close()
	var out []UndoEntry
	for rows.Next() {
		entry, err := scanUndoEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// UndoEntryByID is one undo entry, nil when there is none.
func (d *DB) UndoEntryByID(ctx context.Context, id string) (*UndoEntry, error) {
	entry, err := scanUndoEntry(d.db.QueryRowContext(ctx, `SELECT `+undoEntryColumns+` FROM undo_entries WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &entry, nil
}

// QueuedCopies are the provider copies a shown change took out (mail_queued_changes.removed_keys): the coordinates a
// Direct account's dispatch acts on. ok is false when the change has no queued row (never shown, settled or
// withdrawn).
func (d *DB) QueuedCopies(ctx context.Context, operationID string) (copies []StableMessageKey, ok bool, err error) {
	var messageID, removed string
	err = d.db.QueryRowContext(ctx, `SELECT message_id, removed_keys FROM mail_queued_changes WHERE operation_id = ?`, operationID).Scan(&messageID, &removed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var account sql.NullString
	if err := d.db.QueryRowContext(ctx, `SELECT account_id FROM messages WHERE id = ?`, messageID).Scan(&account); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	for _, membership := range decodeQueuedRows(removed, account.String) {
		copies = append(copies, membership.Key)
	}
	return copies, true, nil
}

// HasSpecialUseFolder: the account's cached folder list has one with use (`\Trash`, `\Junk`, `\Archive`).
func (d *DB) HasSpecialUseFolder(ctx context.Context, accountID, use string) (bool, error) {
	var exists bool
	err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailboxes WHERE account_id = ? AND special_use = ? COLLATE NOCASE)`,
		accountID, use).Scan(&exists)
	return exists, err
}

// AccountsWithDirectWork are the accounts with a pending or Direct-dispatching message change, with the earliest time
// one is due (its not_before or next attempt; 0 for now): what a router resumes after a restart.
func (d *DB) AccountsWithDirectWork(ctx context.Context) (map[string]float64, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT account_id, MIN(COALESCE(MAX(COALESCE(not_before, 0), COALESCE(next_attempt_at, 0)), 0))
		FROM mail_intent_journal
		WHERE message_id IS NOT NULL AND (state = 'pending' OR (state = 'dispatching' AND route = 'direct'))
		GROUP BY account_id`)
	if err != nil {
		return nil, fmt.Errorf("core store: accounts with direct work: %w", err)
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var account string
		var due float64
		if err := rows.Scan(&account, &due); err != nil {
			return nil, err
		}
		out[account] = due
	}
	return out, rows.Err()
}

// MessageRFCMessageID is a message's Message-ID header ("" when it has none, or no message has the ID): what a
// verification read searches the provider by.
func (d *DB) MessageRFCMessageID(ctx context.Context, messageID string) (string, error) {
	var rfc sql.NullString
	err := d.queryRow(ctx, `SELECT rfc_message_id FROM messages WHERE id = ? AND `+visible(""), messageID).Scan(&rfc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return rfc.String, err
}
