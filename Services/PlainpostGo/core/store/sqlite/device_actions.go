package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The Direct mailbox actions' store side (phase 4, P4-d2; core/engine/device actions.go). Each method is the
// SQLiteMailStore write it replaces, with the same SQL effect, plus the core_changes entry Swift replays
// (decision 10). Swift's audit rows stay in the app DB and aren't written here.

// Change kinds the mutation and outbox paths write (besides store.ChangeMailboxChanged and ChangeSoftDeleted).
const (
	// ChangeDraftSaved: drafts saved (ids are draft ids); Swift posts ComposeDraftEvents.saved.
	ChangeDraftSaved = "draftSaved"
	// ChangeDraftDeleted: drafts deleted or sent (draft ids); Swift posts ComposeDraftEvents.ended.
	ChangeDraftDeleted = "draftDeleted"
	// ChangeSendRequests: send_requests rows changed (request ids).
	ChangeSendRequests = "sendRequestsChanged"
)

// ActionRefusal is PlainpostError.validationFailed from a mailbox action, a draft or a send: Message is Swift's
// text, shown to the user as is.
type ActionRefusal struct{ Message string }

func (e *ActionRefusal) Error() string { return e.Message }

// Refused returns an *ActionRefusal.
func Refused(message string) error { return &ActionRefusal{Message: message} }

// ErrSourceChanged is ConfirmedMailboxActionConflict.sourceChanged / NodeMailModeStoreError.generationConflict:
// the account's mail source isn't Direct (or its generation moved on).
var ErrSourceChanged = errors.New("core store: the account's mail source changed")

// ErrMembershipChanged is ConfirmedMailboxActionConflict.membershipChanged.
var ErrMembershipChanged = errors.New("core store: the message's mailbox copy changed")

// Membership is one mailbox_messages row (MailboxMessageMembership).
type Membership struct {
	AccountID   string
	MailboxPath string
	UIDValidity int64
	UID         int64
	MessageID   string
}

// CachedMailbox is one cached mailboxes row of an account.
type CachedMailbox struct {
	Path       string
	Name       string
	SpecialUse string
	Selectable bool
}

// CachedMailboxes are an account's cached mailboxes, by path.
func (d *DB) CachedMailboxes(ctx context.Context, accountID string) ([]CachedMailbox, error) {
	rows, err := d.query(ctx, `SELECT path, name, COALESCE(special_use, ''), is_selectable FROM mailboxes WHERE account_id = ? ORDER BY path`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CachedMailbox
	for rows.Next() {
		var m CachedMailbox
		if err := rows.Scan(&m.Path, &m.Name, &m.SpecialUse, &m.Selectable); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MessageOwner is a message's account, its committed mailbox and whether it is deleted; found false when there
// is no such message.
func (d *DB) MessageOwner(ctx context.Context, messageID string) (accountID, mailboxPath string, deleted, found bool, err error) {
	var account sql.NullString
	err = d.queryRow(ctx, `SELECT account_id, mailbox_path, is_deleted FROM messages WHERE id = ? AND `+visible(""), messageID).Scan(&account, &mailboxPath, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, false, nil
	}
	return account.String, mailboxPath, deleted, err == nil, err
}

func scanMembership(row *sql.Row) (Membership, bool, error) {
	var m Membership
	err := row.Scan(&m.AccountID, &m.MailboxPath, &m.UIDValidity, &m.UID, &m.MessageID)
	if errors.Is(err, sql.ErrNoRows) {
		return Membership{}, false, nil
	}
	return m, err == nil, err
}

// ActionMembership is actionMembership(for:shownIn:uid:): the copy an archive, delete, move or flag acts on.
func (d *DB) ActionMembership(ctx context.Context, messageID, shownIn string, uid *int64) (Membership, error) {
	if shownIn != "" {
		isInbox := strings.EqualFold(shownIn, "INBOX")
		query := `SELECT account_id, mailbox_path, uid_validity, uid, message_id FROM mailbox_messages WHERE message_id = ? AND ` +
			visible("") + ` AND `
		args := []any{messageID}
		if isInbox {
			query += `mailbox_path = 'INBOX' COLLATE NOCASE`
		} else {
			query += `mailbox_path = ?`
			args = append(args, shownIn)
		}
		if uid != nil {
			query += ` AND uid = ?`
			args = append(args, *uid)
		}
		query += ` ORDER BY CASE WHEN uid_validity = 0 THEN 1 ELSE 0 END, uid LIMIT 1`
		m, ok, err := scanMembership(d.queryRow(ctx, query, args...))
		if err != nil {
			return Membership{}, err
		}
		if !ok {
			return Membership{}, Refused("This message is no longer in " + shownIn + ". Refresh, then try again.")
		}
		return m, nil
	}
	m, ok, err := scanMembership(d.queryRow(ctx, `SELECT mm.account_id, mm.mailbox_path, mm.uid_validity, mm.uid, mm.message_id
        FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
        WHERE mm.message_id = ? AND (mm.mailbox_path = 'INBOX' COLLATE NOCASE OR mm.mailbox_path = m.mailbox_path)
          AND `+visible("m")+` AND `+visible("mm")+`
        ORDER BY CASE WHEN mm.mailbox_path = 'INBOX' COLLATE NOCASE THEN 0 ELSE 1 END,
                 CASE WHEN mm.uid_validity = 0 THEN 1 ELSE 0 END, mm.uid
        LIMIT 1`, messageID))
	if err != nil {
		return Membership{}, err
	}
	if !ok {
		return Membership{}, Refused("This message changed. Sync, then try again.")
	}
	return m, nil
}

// SeenMembership is membership(for:): the INBOX copy first, then by mailbox path and UID.
func (d *DB) SeenMembership(ctx context.Context, messageID string) (Membership, bool, error) {
	return scanMembership(d.queryRow(ctx, `SELECT account_id, mailbox_path, uid_validity, uid, message_id FROM mailbox_messages
        WHERE message_id = ? AND `+visible("")+`
        ORDER BY CASE WHEN mailbox_path = 'INBOX' THEN 0 ELSE 1 END, mailbox_path, uid LIMIT 1`, messageID))
}

// MembershipExists reports whether exactly that copy is still stored.
func (d *DB) MembershipExists(ctx context.Context, m Membership) (bool, error) {
	var exists bool
	err := d.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE message_id = ? AND account_id = ? AND mailbox_path = ?
        AND uid_validity = ? AND uid = ? AND `+visible("")+`)`, m.MessageID, m.AccountID, m.MailboxPath, m.UIDValidity, m.UID).Scan(&exists)
	return exists, err
}

// DuplicateUIDs is duplicateCopyUIDs(of:): the message's other server UIDs in the same mailbox and UIDVALIDITY
// (Purelymail's double delivery).
func (d *DB) DuplicateUIDs(ctx context.Context, m Membership) ([]int64, error) {
	rows, err := d.query(ctx, `SELECT uid FROM mailbox_messages
        WHERE account_id = ? AND message_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid > 0 AND uid <> ?
          AND `+visible("")+`
        ORDER BY uid`, m.AccountID, m.MessageID, m.MailboxPath, m.UIDValidity, m.UID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		out = append(out, uid)
	}
	return out, rows.Err()
}

// CanonicalSeenMemberships are the server copies a read/unread job stores \Seen on: every server copy of the
// message, in every folder. Read state is the message's (message_copy_state.go), so the copies must agree: storing
// only on the copies in messages.mailbox_path, the folder synced last, left the Inbox copy unread on the server
// when that folder was another one (DS-4). Swift required exactly one copy and refused Purelymail duplicates.
func (d *DB) CanonicalSeenMemberships(ctx context.Context, messageID string) ([]Membership, error) {
	rows, err := d.query(ctx, `SELECT mm.account_id, mm.mailbox_path, mm.uid_validity, mm.uid, mm.message_id
        FROM mailbox_messages mm
        WHERE mm.message_id = ? AND mm.uid_validity > 0 AND mm.uid > 0 AND `+visible("mm")+`
        ORDER BY (mm.mailbox_path = 'INBOX' COLLATE NOCASE) DESC, CAST(mm.mailbox_path AS BLOB), mm.uid_validity, mm.uid`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Membership
	for rows.Next() {
		var m Membership
		if err := rows.Scan(&m.AccountID, &m.MailboxPath, &m.UIDValidity, &m.UID, &m.MessageID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// PlaceholderMemberships are the message's local placeholder copies (UIDVALIDITY 0): where a change put it when the
// server named no copy (no COPYUID, or a rule's move). A folder the device doesn't sync (Gmail's All Mail on an
// iPhone) never replaces them.
func (d *DB) PlaceholderMemberships(ctx context.Context, messageID string) ([]Membership, error) {
	rows, err := d.query(ctx, `SELECT mm.account_id, mm.mailbox_path, mm.uid_validity, mm.uid, mm.message_id
        FROM mailbox_messages mm
        WHERE mm.message_id = ? AND mm.uid_validity = 0 AND `+visible("mm")+`
        ORDER BY CAST(mm.mailbox_path AS BLOB), mm.uid`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Membership
	for rows.Next() {
		var m Membership
		if err := rows.Scan(&m.AccountID, &m.MailboxPath, &m.UIDValidity, &m.UID, &m.MessageID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ResolvePlaceholderCopy records the server's copy (validity, uid) of messageID in path in place of its local
// placeholder there, as a settle with a COPYUID does. Nothing changes when the placeholder has gone meanwhile.
func (d *DB) ResolvePlaceholderCopy(ctx context.Context, accountID, messageID, path string, validity, uid int64) (int64, error) {
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		replaced, err := replacePlaceholderCopy(ctx, tx, accountID, messageID, path, validity, uid)
		if err != nil || !replaced {
			return err
		}
		if err := refreshSearchIfIndexable(ctx, tx, messageID); err != nil {
			return err
		}
		seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{messageID})
		return err
	})
	return seq, err
}

// replacePlaceholderCopy swaps the message's placeholder in path for the server's copy, keeping its flags and
// INTERNALDATE; false when there is no placeholder there.
func replacePlaceholderCopy(ctx context.Context, tx sqlTx, accountID, messageID, path string, validity, uid int64) (bool, error) {
	var flags sql.NullString
	var internalDate sql.NullFloat64
	err := tx.QueryRowContext(ctx, `SELECT flags, internal_date FROM mailbox_messages WHERE message_id = ? AND account_id = ? AND mailbox_path = ? AND uid_validity = 0
		ORDER BY uid LIMIT 1`, messageID, accountID, path).Scan(&flags, &internalDate)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mailbox_messages WHERE message_id = ? AND account_id = ? AND mailbox_path = ? AND uid_validity = 0`,
		messageID, accountID, path); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags, internal_date)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, accountID, path, validity, uid, messageID, flags.String, internalDate); err != nil {
		return false, err
	}
	return true, nil
}

// DirectSource is the account's account_mail_sources row as a Direct action reads it: present false when the
// account has none (an implicit Direct account).
type DirectSource struct {
	Present    bool
	Kind       string
	Mode       string
	Generation int64
}

// Eligible reports whether Direct mail actions and sends may run: a direct source, a Node-backed source in
// fallback when allowNodeFallback, or no row (implicit Direct).
func (s DirectSource) Eligible(allowNodeFallback bool) bool {
	if !s.Present {
		return true
	}
	return s.Kind == "direct" || (allowNodeFallback && s.Kind == "node_backed" && s.Mode == "fallback")
}

// AccountDirectSource reads the account's mail source.
func (d *DB) AccountDirectSource(ctx context.Context, accountID string) (DirectSource, error) {
	return accountDirectSource(ctx, d.db, accountID)
}

func accountDirectSource(ctx context.Context, q sqlTx, accountID string) (DirectSource, error) {
	var s DirectSource
	var mode sql.NullString
	err := q.QueryRowContext(ctx, `SELECT kind, mode, generation FROM account_mail_sources WHERE account_id = ?`, accountID).Scan(&s.Kind, &mode, &s.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return DirectSource{}, nil
	}
	if err != nil {
		return DirectSource{}, err
	}
	s.Present, s.Mode = true, mode.String
	return s, nil
}

// checkSource is requireUnchangedDirectSource inside a write: the source must still be eligible and, when the
// action pinned one, at the same generation.
func checkSource(ctx context.Context, tx sqlTx, accountID string, expected *int64) error {
	source, err := accountDirectSource(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if !source.Eligible(true) {
		return ErrSourceChanged
	}
	if expected != nil && (!source.Present || source.Generation != *expected) {
		return ErrSourceChanged
	}
	return nil
}

// PersistDesiredSeen is persistHumanDesiredSeen (and the rule's Mark as Read): is_seen, the durable seen intent
// and the search row, in one transaction with its change entry. It returns the change seq.
func (d *DB) PersistDesiredSeen(ctx context.Context, messageID string, seen bool, expectedSource *int64) (int64, error) {
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var accountID sql.NullString
		var deleted bool
		err := tx.QueryRowContext(ctx, `SELECT account_id, is_deleted FROM messages WHERE id = ?`, messageID).Scan(&accountID, &deleted)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && deleted) {
			return Refused("Message was not found.")
		}
		if err != nil {
			return err
		}
		if err := checkSource(ctx, tx, accountID.String, expectedSource); err != nil {
			return err
		}
		if err := writeDesiredSeen(ctx, tx, messageID, seen, nowSeconds()); err != nil {
			return err
		}
		seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{messageID})
		return err
	})
	return seq, err
}

// writeDesiredSeen writes is_seen, the durable seen intent (at now) and the search row; the caller logs the change.
func writeDesiredSeen(ctx context.Context, tx sqlTx, messageID string, seen bool, now float64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET is_seen = ? WHERE id = ?`, boolInt(seen), messageID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES (?, ?, ?)
        ON CONFLICT(message_id) DO UPDATE SET desired_seen = excluded.desired_seen, updated_at = excluded.updated_at`,
		messageID, boolInt(seen), now); err != nil {
		return err
	}
	return refreshSearchIfIndexable(ctx, tx, messageID)
}

// SeenIntent is one message_seen_intents row.
type SeenIntent struct {
	MessageID string
	AccountID string
	Desired   bool
	UpdatedAt float64
}

// PendingSeenIntents are the seen intents a sync hasn't observed yet (each one's push to the server is a seen
// job in the journal).
func (d *DB) PendingSeenIntents(ctx context.Context) ([]SeenIntent, error) {
	// Only accounts whose read state the device itself pushes: a Direct account, or a Node-backed one in fallback.
	// A Node account's intent is the router's to send; queueing a device job for it failed every time (SW-2).
	rows, err := d.query(ctx, `SELECT i.message_id, COALESCE(m.account_id, ''), i.desired_seen, i.updated_at
        FROM message_seen_intents i JOIN messages m ON m.id = i.message_id
        LEFT JOIN account_mail_sources s ON s.account_id = m.account_id
        WHERE (s.account_id IS NULL OR s.kind = 'direct' OR s.mode = 'fallback') AND `+visible("m")+`
        ORDER BY i.updated_at, i.message_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SeenIntent
	for rows.Next() {
		var s SeenIntent
		if err := rows.Scan(&s.MessageID, &s.AccountID, &s.Desired, &s.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// DesiredSeen is the message's current seen intent, if any.
func (d *DB) DesiredSeen(ctx context.Context, messageID string) (desired, ok bool, err error) {
	err = d.queryRow(ctx, `SELECT desired_seen FROM message_seen_intents WHERE message_id = ?`, messageID).Scan(&desired)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return desired, err == nil, err
}

// ConfirmedKind is ConfirmedMailboxCacheAction.
type ConfirmedKind int

const (
	ConfirmedFlag ConfirmedKind = iota
	// ConfirmedMove is .archive(to:): archive and move (holds released when it lands in the Inbox).
	ConfirmedMove
	// ConfirmedTrash is .trash(to:).
	ConfirmedTrash
	// ConfirmedErase is .delete: Delete Permanently.
	ConfirmedErase
	// ConfirmedGmailArchive is a Gmail archive under decision 14: the server dropped \Inbox, so the INBOX copies
	// go and an All Mail copy stays (or is added under a local key); other label copies stay.
	ConfirmedGmailArchive
)

// ConfirmedAction is one provider-confirmed action to write (applyConfirmedMailboxAction).
type ConfirmedAction struct {
	Kind       ConfirmedKind
	Membership Membership
	Flagged    bool
	// Destination is the move's mailbox; DestinationKey a provider key (COPYUID) when known.
	Destination    string
	DestinationKey *[2]int64
	DuplicateUIDs  []int64
	ExpectedSource *int64
	// JournalID, when set, is completed in the same transaction.
	JournalID string
}

// ApplyConfirmedAction writes a provider-confirmed action. It returns the message's mailbox afterwards, whether
// it is now deleted, and the change seq.
func (d *DB) ApplyConfirmedAction(ctx context.Context, action ConfirmedAction) (mailboxPath string, deleted bool, seq int64, err error) {
	m := action.Membership
	err = d.Update(ctx, func(tx *sql.Tx) error {
		if err := checkSource(ctx, tx, m.AccountID, action.ExpectedSource); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE message_id = ? AND account_id = ?
            AND mailbox_path = ? AND uid_validity = ? AND uid = ?)`, m.MessageID, m.AccountID, m.MailboxPath, m.UIDValidity, m.UID).Scan(&exists); err != nil {
			return err
		}
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT mailbox_path, is_deleted FROM messages WHERE id = ?`, m.MessageID).Scan(&current, &deleted); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrMembershipChanged
			}
			return err
		}
		if deleted {
			return ErrMembershipChanged
		}
		kinds := []string{store.ChangeMailboxChanged}
		if !exists {
			reflected, err := alreadyReflected(ctx, tx, action)
			if err != nil {
				return err
			}
			mailboxPath, deleted = reflected.mailbox, reflected.deleted
			if mailboxPath == "" {
				mailboxPath = current
			}
		} else {
			switch action.Kind {
			case ConfirmedFlag:
				var stored string
				if err := tx.QueryRowContext(ctx, `SELECT flags FROM mailbox_messages WHERE message_id = ? AND account_id = ? AND mailbox_path = ?
                    AND uid_validity = ? AND uid = ?`, m.MessageID, m.AccountID, m.MailboxPath, m.UIDValidity, m.UID).Scan(&stored); err != nil {
					return err
				}
				flags := map[string]bool{}
				for _, f := range strings.Fields(stored) {
					f = strings.ToLower(f)
					if !action.Flagged && strings.HasSuffix(f, "flagged") {
						continue
					}
					flags[f] = true
				}
				if action.Flagged {
					flags[`\flagged`] = true
				}
				if _, err := tx.ExecContext(ctx, `UPDATE mailbox_messages SET flags = ? WHERE message_id = ? AND account_id = ? AND mailbox_path = ?
                    AND uid_validity = ? AND uid = ?`, strings.Join(sortedKeys(flags), " "), m.MessageID, m.AccountID, m.MailboxPath, m.UIDValidity, m.UID); err != nil {
					return err
				}
				mailboxPath = current
			case ConfirmedMove, ConfirmedTrash:
				if err := moveConfirmedMembership(ctx, tx, m, action.Destination, action.DestinationKey, action.DuplicateUIDs); err != nil {
					return err
				}
				if action.Kind == ConfirmedMove {
					if err := releaseRuleHoldsIfMovedToInbox(ctx, tx, m.MessageID, action.Destination); err != nil {
						return err
					}
				}
				mailboxPath = action.Destination
			case ConfirmedGmailArchive:
				if isInboxPath(m.MailboxPath) {
					if err := moveConfirmedMembership(ctx, tx, m, action.Destination, action.DestinationKey, action.DuplicateUIDs); err != nil {
						return err
					}
					mailboxPath = action.Destination
				} else {
					// Archived from a label: the label copy stays; only the INBOX copies go.
					if _, err := tx.ExecContext(ctx, `DELETE FROM mailbox_messages WHERE account_id = ? AND message_id = ? AND mailbox_path = 'INBOX' COLLATE NOCASE`,
						m.AccountID, m.MessageID); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `UPDATE messages SET mailbox_path = ? WHERE id = ? AND mailbox_path = 'INBOX' COLLATE NOCASE`, m.MailboxPath, m.MessageID); err != nil {
						return err
					}
					mailboxPath = m.MailboxPath
				}
			case ConfirmedErase:
				uids := append([]int64{m.UID}, action.DuplicateUIDs...)
				marks := strings.TrimSuffix(strings.Repeat("?,", len(uids)), ",")
				erased := `account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid IN (` + marks + `)`
				erasedArgs := []any{m.AccountID, m.MailboxPath, m.UIDValidity}
				for _, uid := range uids {
					erasedArgs = append(erasedArgs, uid)
				}
				var other sql.NullString
				err := tx.QueryRowContext(ctx, `SELECT mailbox_path FROM mailbox_messages WHERE message_id = ? AND NOT (`+erased+`)
                    ORDER BY CASE WHEN mailbox_path = 'INBOX' COLLATE NOCASE THEN 0 ELSE 1 END, mailbox_path LIMIT 1`,
					append([]any{m.MessageID}, erasedArgs...)...).Scan(&other)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if other.Valid {
					if _, err := tx.ExecContext(ctx, `DELETE FROM mailbox_messages WHERE message_id = ? AND `+erased, append([]any{m.MessageID}, erasedArgs...)...); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `UPDATE messages SET mailbox_path = ? WHERE id = ? AND mailbox_path = ?`, other.String, m.MessageID, m.MailboxPath); err != nil {
						return err
					}
					mailboxPath = current
					if current == m.MailboxPath {
						mailboxPath = other.String
					}
				} else {
					if _, err := tx.ExecContext(ctx, `UPDATE messages SET is_deleted = 1 WHERE id = ?`, m.MessageID); err != nil {
						return err
					}
					mailboxPath, deleted = current, true
					kinds = append(kinds, store.ChangeSoftDeleted)
				}
			}
		}
		if action.Kind != ConfirmedFlag && (isInboxPath(m.MailboxPath) || action.Kind == ConfirmedGmailArchive) {
			// It left this device's Inbox on this device: Auto Done never takes it again (decision 5's leftInbox; the
			// sync that follows won't find the Inbox copy to see it go).
			if err := noteAutoDoneLeftInbox(ctx, tx, m.MessageID); err != nil {
				return err
			}
		}
		if err := refreshSearchIfIndexable(ctx, tx, m.MessageID); err != nil {
			return err
		}
		if action.JournalID != "" {
			if err := finishMutation(ctx, tx, action.JournalID, MutationCompleted, ""); err != nil {
				return err
			}
		}
		for _, kind := range kinds {
			if seq, err = AppendChange(ctx, tx, kind, []string{m.MessageID}); err != nil {
				return err
			}
		}
		return nil
	})
	return mailboxPath, deleted, seq, err
}

type reflectedResult struct {
	mailbox string
	deleted bool
}

// alreadyReflected is alreadyReflectedConfirmedAction: the targeted copy is gone (a sync removed it first).
func alreadyReflected(ctx context.Context, tx *sql.Tx, action ConfirmedAction) (reflectedResult, error) {
	m := action.Membership
	var inSource bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE account_id = ? AND message_id = ? AND mailbox_path = ?)`,
		m.AccountID, m.MessageID, m.MailboxPath).Scan(&inSource); err != nil {
		return reflectedResult{}, err
	}
	if inSource || action.Kind == ConfirmedFlag {
		return reflectedResult{}, ErrMembershipChanged
	}
	switch action.Kind {
	case ConfirmedErase:
		return reflectedResult{deleted: true}, nil
	default:
		if key := action.DestinationKey; key != nil {
			var occupied bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ?
                AND (message_id = ? OR (uid_validity = ? AND uid = ?)))`, m.AccountID, action.Destination, m.MessageID, key[0], key[1]).Scan(&occupied); err != nil {
				return reflectedResult{}, err
			}
			if !occupied {
				if _, err := tx.ExecContext(ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags)
                    VALUES (?, ?, ?, ?, ?, '')`, m.AccountID, action.Destination, key[0], key[1], m.MessageID); err != nil {
					return reflectedResult{}, err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET mailbox_path = ?, is_deleted = 0 WHERE id = ?`, action.Destination, m.MessageID); err != nil {
			return reflectedResult{}, err
		}
		if action.Kind == ConfirmedMove {
			if err := releaseRuleHoldsIfMovedToInbox(ctx, tx, m.MessageID, action.Destination); err != nil {
				return reflectedResult{}, err
			}
		}
		return reflectedResult{mailbox: action.Destination}, nil
	}
}

// moveConfirmedMembership is SQLiteMailStore.moveConfirmedMembership.
func moveConfirmedMembership(ctx context.Context, tx *sql.Tx, m Membership, destination string, providerKey *[2]int64, duplicates []int64) error {
	var flags sql.NullString
	var internalDate sql.NullFloat64
	var byteSize sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT flags, internal_date, byte_size FROM mailbox_messages
        WHERE account_id = ? AND message_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
		m.AccountID, m.MessageID, m.MailboxPath, m.UIDValidity, m.UID).Scan(&flags, &internalDate, &byteSize)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMembershipChanged
	}
	if err != nil {
		return err
	}
	var destinationHas bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE account_id = ? AND message_id = ? AND mailbox_path = ?)`,
		m.AccountID, m.MessageID, destination).Scan(&destinationHas); err != nil {
		return err
	}
	if !destinationHas {
		key := providerKey
		if key != nil {
			var occupied bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?)`,
				m.AccountID, destination, key[0], key[1]).Scan(&occupied); err != nil {
				return err
			}
			if occupied {
				key = nil
			}
		}
		var validity, uid int64
		if key != nil {
			validity, uid = key[0], key[1]
		} else if uid, err = allocateLocalMailboxUID(ctx, tx, m.AccountID, destination); err != nil {
			return err
		}
		var kept []string
		for _, f := range strings.Fields(flags.String) {
			if !strings.EqualFold(f, `\Deleted`) {
				kept = append(kept, f)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags, internal_date, byte_size)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, m.AccountID, destination, validity, uid, m.MessageID, strings.Join(kept, " "), internalDate, byteSize); err != nil {
			return err
		}
	}
	uids := append([]int64{m.UID}, duplicates...)
	args := []any{m.AccountID, m.MessageID, m.MailboxPath, m.UIDValidity}
	for _, uid := range uids {
		args = append(args, uid)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mailbox_messages WHERE account_id = ? AND message_id = ? AND mailbox_path = ?
        AND ((uid_validity = ? AND uid IN (`+strings.TrimSuffix(strings.Repeat("?,", len(uids)), ",")+`)) OR uid_validity = 0)`, args...); err != nil {
		return err
	}
	var sourceKeeps bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE account_id = ? AND message_id = ? AND mailbox_path = ?)`,
		m.AccountID, m.MessageID, m.MailboxPath).Scan(&sourceKeeps); err != nil {
		return err
	}
	if sourceKeeps {
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE messages SET mailbox_path = ?, account_id = ? WHERE id = ? AND mailbox_path = ?`,
		destination, m.AccountID, m.MessageID, m.MailboxPath)
	return err
}

// allocateLocalMailboxUID: local keys are uid_validity 0 with negative UIDs, -1, -2, …
func allocateLocalMailboxUID(ctx context.Context, tx sqlTx, accountID, mailboxPath string) (int64, error) {
	var minimum sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MIN(uid) FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
        AND uid_validity = 0 AND uid < 0`, accountID, mailboxPath).Scan(&minimum); err != nil {
		return 0, err
	}
	return minimum.Int64 - 1, nil
}

// releaseRuleHoldsIfMovedToInbox: a move into the Inbox releases the message's Skip Inbox / Move to Junk holds
// and cancels their queued rule moves.
func releaseRuleHoldsIfMovedToInbox(ctx context.Context, tx sqlTx, messageID, destination string) error {
	var isInbox bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailboxes mb
            WHERE mb.account_id IN (SELECT account_id FROM mailbox_messages WHERE message_id = ?)
              AND mb.path = ? COLLATE NOCASE AND mb.special_use = '\Inbox' COLLATE NOCASE) OR ? = 'INBOX' COLLATE NOCASE`,
		messageID, destination, destination).Scan(&isInbox); err != nil {
		return err
	}
	if !isInbox {
		return nil
	}
	now := nowSeconds()
	if _, err := tx.ExecContext(ctx, `UPDATE core_mutations SET state = 'cancelled', updated_at = ?
        WHERE kind = 'ruleMove' AND message_id = ? AND state = 'queued'`, now, messageID); err != nil {
		return err
	}
	return releaseRuleHolds(ctx, tx, messageID)
}

func releaseRuleHolds(ctx context.Context, tx sqlTx, messageID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE mail_rule_message_actions SET released_at = ?
        WHERE message_id = ? AND action IN ('skipInbox', 'moveToJunk') AND released_at IS NULL`, nowSeconds(), messageID)
	return err
}

// PendingRuleMove is one held Skip Inbox / Move to Junk rule row whose server move hasn't run.
type PendingRuleMove struct {
	MessageID string
	AccountID string
	Action    string
}

// PendingRuleMoves are the account's held rule rows with no completed move (released_at and moved_uid NULL).
func (d *DB) PendingRuleMoves(ctx context.Context, accountID string) ([]PendingRuleMove, error) {
	rows, err := d.query(ctx, `SELECT message_id, account_id, action FROM mail_rule_message_actions
        WHERE account_id = ? AND action IN ('skipInbox', 'moveToJunk') AND released_at IS NULL AND moved_uid IS NULL
        ORDER BY created_at, message_id`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingRuleMove
	for rows.Next() {
		var p PendingRuleMove
		if err := rows.Scan(&p.MessageID, &p.AccountID, &p.Action); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// InboxMembership is the message's INBOX (or \Inbox-flagged mailbox) copy, a rule move's source.
func (d *DB) InboxMembership(ctx context.Context, messageID string) (Membership, bool, error) {
	return scanMembership(d.queryRow(ctx, `SELECT mm.account_id, mm.mailbox_path, mm.uid_validity, mm.uid, mm.message_id
        FROM mailbox_messages mm
        WHERE mm.message_id = ? AND (mm.mailbox_path = 'INBOX' COLLATE NOCASE OR EXISTS(SELECT 1 FROM mailboxes mb
            WHERE mb.account_id = mm.account_id AND mb.path = mm.mailbox_path AND mb.special_use = '\Inbox' COLLATE NOCASE))
          AND `+visible("mm")+`
        ORDER BY CASE WHEN mm.uid_validity = 0 THEN 1 ELSE 0 END, mm.uid LIMIT 1`, messageID))
}

// CompleteRuleMove is completeMailboxArchive: the source copy goes, the message's mailbox is the destination,
// and the rule rows remember the moved key; the destination copy comes with the next sync. A remaining INBOX copy
// under another key releases the holds.
func (d *DB) CompleteRuleMove(ctx context.Context, m Membership, destination, journalID string) (int64, error) {
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM mailbox_messages WHERE message_id = ? AND account_id = ? AND mailbox_path = ? COLLATE NOCASE
            AND uid_validity = ? AND uid = ?`, m.MessageID, m.AccountID, m.MailboxPath, m.UIDValidity, m.UID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET mailbox_path = ? WHERE id = ?`, destination, m.MessageID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mail_rule_message_actions SET moved_uid_validity = ?, moved_uid = ?
            WHERE message_id = ? AND action IN ('skipInbox', 'moveToJunk') AND moved_uid IS NULL AND released_at IS NULL`,
			m.UIDValidity, m.UID, m.MessageID); err != nil {
			return err
		}
		var inboxCopy bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX' COLLATE NOCASE
            AND NOT (uid_validity = ? AND uid = ?))`, m.MessageID, m.UIDValidity, m.UID).Scan(&inboxCopy); err != nil {
			return err
		}
		if inboxCopy {
			if err := releaseRuleHolds(ctx, tx, m.MessageID); err != nil {
				return err
			}
		}
		if err := refreshSearchIfIndexable(ctx, tx, m.MessageID); err != nil {
			return err
		}
		if journalID != "" {
			if err := finishMutation(ctx, tx, journalID, MutationCompleted, ""); err != nil {
				return err
			}
		}
		var err error
		seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{m.MessageID})
		return err
	})
	return seq, err
}

// ReleaseRuleHold releases a message's held rule rows (a rule move that ended without moving, or Junk missing:
// abandonMailRuleJunkMove) and finishes its journal row in the same transaction.
func (d *DB) ReleaseRuleHold(ctx context.Context, messageID, journalID, journalState, message string) (int64, error) {
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		if err := releaseRuleHolds(ctx, tx, messageID); err != nil {
			return err
		}
		if journalID != "" {
			if err := finishMutation(ctx, tx, journalID, journalState, message); err != nil {
				return err
			}
		}
		var err error
		seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{messageID})
		return err
	})
	return seq, err
}

// SetUserLabel is establishUserLabel (add) / removeUserOrSmartInboxLabel (remove) for a Direct account: local
// only, as in Swift (no X-GM-LABELS). The label must exist and be in the message's account's scope.
func (d *DB) SetUserLabel(ctx context.Context, messageID, labelID string, add bool) (int64, error) {
	return d.SetUserLabelFenced(ctx, messageID, labelID, add, nil)
}

// SetUserLabelFenced is SetUserLabel under a source fence (P6-e): written only while fence's account is at its
// generation, checked in the write's transaction (ErrSourceChanged otherwise, nothing written). A nil fence is none.
func (d *DB) SetUserLabelFenced(ctx context.Context, messageID, labelID string, add bool, fence *SourceFence) (int64, error) {
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		if err := fence.check(ctx, tx); err != nil {
			return err
		}
		var accountID sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT account_id FROM messages WHERE id = ? AND is_deleted = 0`, messageID).Scan(&accountID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Refused("Message was not found.")
			}
			return err
		}
		var scope sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT scope_account_id FROM mail_labels WHERE id = ?`, labelID).Scan(&scope); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Refused("Label was not found.")
			}
			return err
		}
		if scope.Valid && scope.String != accountID.String {
			return Refused("Label was not found.")
		}
		now := nowSeconds()
		if add {
			if _, err := tx.ExecContext(ctx, `DELETE FROM message_label_assignments WHERE message_id = ? AND label_id = ? AND source_kind = 'smartInbox'`, messageID, labelID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM message_label_exclusions WHERE message_id = ? AND label_id = ?`, messageID, labelID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at)
                VALUES (?, ?, 'user', '', ?)`, messageID, labelID, now); err != nil {
				return err
			}
		} else {
			var smart bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM message_label_assignments WHERE message_id = ? AND label_id = ? AND source_kind = 'smartInbox')`,
				messageID, labelID).Scan(&smart); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM message_label_assignments WHERE message_id = ? AND label_id = ? AND source_kind IN ('user', 'smartInbox')`, messageID, labelID); err != nil {
				return err
			}
			if smart {
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO message_label_exclusions (message_id, label_id, created_at) VALUES (?, ?, ?)`, messageID, labelID, now); err != nil {
					return err
				}
			}
		}
		if err := rebuildLabelProjection(ctx, tx, messageID); err != nil {
			return err
		}
		var err error
		seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{messageID})
		return err
	})
	return seq, err
}

// rebuildLabelProjection is rebuildEffectiveLabelProjection: labels_json from every assignment, then search.
func rebuildLabelProjection(ctx context.Context, tx sqlTx, messageID string) error {
	titles, err := scanStringsQuery(ctx, tx, `SELECT DISTINCT labels.title FROM message_label_assignments assignments
        JOIN mail_labels labels ON labels.id = assignments.label_id
        WHERE assignments.message_id = ? ORDER BY labels.normalized_title ASC, labels.id ASC`, messageID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET labels_json = ? WHERE id = ?`, swiftJSONStrings(titles), messageID); err != nil {
		return fmt.Errorf("core store: labels: %w", err)
	}
	return refreshSearchIfIndexable(ctx, tx, messageID)
}

// TrashNameRank is TrashMailbox.nameRank: the index of the mailbox's own name among the known Trash names, for an
// unmarked mailbox at the top level or directly under [Gmail]/, [Google Mail]/ or INBOX.
func TrashNameRank(path, specialUse string) (int, bool) {
	if specialUse != "" {
		return 0, false
	}
	name, ok := trashCandidateName(path)
	if !ok {
		return 0, false
	}
	lowered := strings.ToLower(name)
	for i, known := range trashNames {
		if known == lowered {
			return i, true
		}
	}
	return 0, false
}

// DecodeModifiedUTF7 is TrashMailbox.decodeModifiedUTF7.
func DecodeModifiedUTF7(value string) string { return decodeModifiedUTF7(value) }
