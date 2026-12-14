package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The device sync engine's writes (store/sync.go). Each mirrors the Swift SQLiteMailStore method named in its
// comment, statement for statement where the rows can differ, so a message synced by the core is the row Swift's
// IMAPSyncService wrote for it (engine/device's parity test compares them).

func nowSeconds() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// CacheMailboxes is Swift's cacheMailboxes for one account's listed mailboxes: an identical row is left alone (a
// changed selectability alone is written), any other change rewrites the row and refreshes the search rows of the
// messages in that mailbox. It reports whether anything changed.
func (d *DB) CacheMailboxes(ctx context.Context, mailboxes []store.SyncMailbox) (bool, error) {
	if len(mailboxes) == 0 {
		return false, nil
	}
	changed := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		checked := map[string]bool{}
		for _, mailbox := range mailboxes {
			if !checked[mailbox.AccountID] {
				if err := requireDirectSync(ctx, tx, mailbox.AccountID); err != nil {
					return err
				}
				checked[mailbox.AccountID] = true
			}
			affected := map[string]bool{}
			var (
				accountID, name, mailboxPath string
				specialUse                   sql.NullString
				selectable                   sql.NullBool
			)
			err := tx.QueryRowContext(ctx, `SELECT account_id, name, path, special_use, is_selectable FROM mailboxes WHERE id = ?`,
				mailbox.ID).Scan(&accountID, &name, &mailboxPath, &specialUse, &selectable)
			switch {
			case err == nil:
				if accountID == mailbox.AccountID && mailboxPath == mailbox.Path && name == mailbox.Name &&
					nullableEqual(specialUse, mailbox.SpecialUse) {
					current := !selectable.Valid || selectable.Bool
					if current != mailbox.Selectable {
						if _, err := tx.ExecContext(ctx, `UPDATE mailboxes SET is_selectable = ? WHERE id = ?`,
							boolInt(mailbox.Selectable), mailbox.ID); err != nil {
							return err
						}
						changed = true
					}
					continue
				}
				ids, err := membershipMessageIDs(ctx, tx, accountID, mailboxPath)
				if err != nil {
					return err
				}
				for _, id := range ids {
					affected[id] = true
				}
			case errors.Is(err, sql.ErrNoRows):
			default:
				return fmt.Errorf("core store: mailbox %s: %w", mailbox.ID, err)
			}
			changed = true
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO mailboxes (id, account_id, name, path, special_use, is_selectable)
                VALUES (?, ?, ?, ?, ?, ?)`, mailbox.ID, mailbox.AccountID, mailbox.Name, mailbox.Path,
				mailbox.SpecialUse, boolInt(mailbox.Selectable)); err != nil {
				return fmt.Errorf("core store: cache mailbox: %w", err)
			}
			ids, err := membershipMessageIDs(ctx, tx, mailbox.AccountID, mailbox.Path)
			if err != nil {
				return err
			}
			for _, id := range ids {
				affected[id] = true
			}
			for _, id := range sortedKeys(affected) {
				if err := refreshSearchIfIndexable(ctx, tx, id); err != nil {
					return err
				}
			}
		}
		if changed {
			if _, err := AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{}); err != nil {
				return err
			}
		}
		return nil
	})
	return changed, err
}

func membershipMessageIDs(ctx context.Context, tx sqlTx, accountID, mailboxPath string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT message_id FROM mailbox_messages
        WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE`, accountID, mailboxPath)
	if err != nil {
		return nil, fmt.Errorf("core store: memberships: %w", err)
	}
	return scanStrings(rows)
}

// RecordMailboxGeneration is Swift's recordMailboxGeneration: unchanged when the mailbox's last UIDVALIDITY is this
// one and its baseline completed, initial when it has none, replaced otherwise. A changed UIDVALIDITY drops the
// mailbox's memberships (soft-deleting messages left without any; a change's local placeholder stays), the
// engine's cursor and the coordinates changes held in the old generation.
//
// It also answers the messages a replaced generation left erased (no other mailbox holds them).
func (d *DB) RecordMailboxGeneration(ctx context.Context, accountID, mailboxPath string, uidValidity uint32) (store.MailboxGeneration, []string, error) {
	var status store.MailboxGeneration
	var erased []string
	err := d.Update(ctx, func(tx *sql.Tx) error {
		erased = nil
		var previous sql.NullInt64
		var baselineComplete bool
		err := tx.QueryRowContext(ctx, `SELECT uid_validity, baseline_complete FROM mailbox_sync_state
            WHERE account_id = ? AND mailbox_path = ?`, accountID, mailboxPath).Scan(&previous, &baselineComplete)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("core store: generation: %w", err)
		}
		switch {
		case !previous.Valid:
			status = store.GenerationInitial
		case previous.Int64 == int64(uidValidity) && baselineComplete:
			status = store.GenerationUnchanged
		default:
			status = store.GenerationReplaced
		}
		if status == store.GenerationReplaced && previous.Int64 != int64(uidValidity) {
			// A change's local placeholder (UIDVALIDITY 0) isn't the old generation's: it stays until the provider's
			// copy arrives (direct_holds.go).
			ids, err := scanStringsQuery(ctx, tx, `SELECT message_id FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ?
                AND uid_validity != 0`, accountID, mailboxPath)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? AND uid_validity != 0`,
				accountID, mailboxPath); err != nil {
				return err
			}
			if err := endHoldsOfOtherGenerations(holdTx(ctx, tx, nowSeconds()), accountID, mailboxPath, uidValidity); err != nil {
				return err
			}
			var softDeleted []string
			for _, id := range ids {
				deleted, err := softDeleteIfOrphaned(ctx, tx, id)
				if err != nil {
					return err
				}
				if deleted {
					softDeleted = append(softDeleted, id)
				}
				if err := refreshSearchIfIndexable(ctx, tx, id); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM core_sync_cursors WHERE account_id = ? AND mailbox_path = ?`,
				accountID, mailboxPath); err != nil {
				return err
			}
			if err := appendChanges(ctx, tx, nil, store.ChangeRemoved, uniqueSorted(ids)); err != nil {
				return err
			}
			if err := appendChanges(ctx, tx, nil, store.ChangeSoftDeleted, uniqueSorted(softDeleted)); err != nil {
				return err
			}
			erased = uniqueSorted(softDeleted)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO mailbox_sync_state (
                account_id, mailbox_path, phase, uid_validity, baseline_complete, updated_at
            ) VALUES (?, ?, 'discovery', ?, 0, ?)
            ON CONFLICT(account_id, mailbox_path) DO UPDATE SET
                uid_validity = excluded.uid_validity,
                baseline_complete = CASE WHEN mailbox_sync_state.uid_validity IS NOT excluded.uid_validity
                    THEN 0 ELSE mailbox_sync_state.baseline_complete END,
                phase = CASE WHEN mailbox_sync_state.uid_validity IS NOT excluded.uid_validity
                    THEN 'discovery' ELSE mailbox_sync_state.phase END,
                updated_at = excluded.updated_at`, accountID, mailboxPath, int64(uidValidity), nowSeconds())
		return err
	})
	return status, erased, err
}

// PruneUnlistedMailboxes removes the account's cached mailboxes the server's LIST no longer returns (listed is the
// paths it did return): a folder deleted or renamed there. Each goes as a mailbox whose generation was replaced does
// (RecordMailboxGeneration): its provider copies are removed, messages left without any are soft-deleted, its cursor
// and sync state go. A change's local placeholder stays until its change settles. It reports whether anything was
// removed and the messages left erased.
//
// CacheMailboxes only ever added rows, so a deleted folder stayed in the folder list with its stale mail, a move to
// it was accepted and then never completed, and a sync preference for it failed every pass (DS-5, DS-2).
func (d *DB) PruneUnlistedMailboxes(ctx context.Context, accountID string, listed []string) (bool, []string, error) {
	if len(listed) == 0 {
		// A LIST that returned nothing is not a server without folders: never prune on it.
		return false, nil, nil
	}
	keep := map[string]bool{}
	for _, mailboxPath := range listed {
		keep[mailboxPath] = true
	}
	changed := false
	var erased []string
	err := d.Update(ctx, func(tx *sql.Tx) error {
		changed, erased = false, nil
		if err := requireDirectSync(ctx, tx, accountID); err != nil {
			return err
		}
		paths, err := scanStringsQuery(ctx, tx, `SELECT path FROM mailboxes WHERE account_id = ? ORDER BY path`, accountID)
		if err != nil {
			return err
		}
		var removed, softDeleted []string
		for _, mailboxPath := range paths {
			if keep[mailboxPath] {
				continue
			}
			changed = true
			ids, err := scanStringsQuery(ctx, tx, `SELECT message_id FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ?
                AND uid_validity != 0`, accountID, mailboxPath)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? AND uid_validity != 0`,
				accountID, mailboxPath); err != nil {
				return err
			}
			// No generation of a folder that is gone lists a held coordinate again.
			if err := endHoldsOfOtherGenerations(holdTx(ctx, tx, nowSeconds()), accountID, mailboxPath, math.MaxUint32); err != nil {
				return err
			}
			for _, id := range ids {
				deleted, err := softDeleteIfOrphaned(ctx, tx, id)
				if err != nil {
					return err
				}
				if deleted {
					softDeleted = append(softDeleted, id)
				}
				if err := refreshSearchIfIndexable(ctx, tx, id); err != nil {
					return err
				}
			}
			removed = append(removed, ids...)
			for _, statement := range []string{
				`DELETE FROM core_sync_cursors WHERE account_id = ? AND mailbox_path = ?`,
				`DELETE FROM mailbox_sync_state WHERE account_id = ? AND mailbox_path = ?`,
				`DELETE FROM mailboxes WHERE account_id = ? AND path = ?`,
			} {
				if _, err := tx.ExecContext(ctx, statement, accountID, mailboxPath); err != nil {
					return err
				}
			}
		}
		if !changed {
			return nil
		}
		if err := appendChanges(ctx, tx, nil, store.ChangeRemoved, uniqueSorted(removed)); err != nil {
			return err
		}
		if err := appendChanges(ctx, tx, nil, store.ChangeSoftDeleted, uniqueSorted(softDeleted)); err != nil {
			return err
		}
		if _, err := AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{}); err != nil {
			return err
		}
		erased = uniqueSorted(softDeleted)
		return nil
	})
	return changed, erased, err
}

// SyncCursor is the engine's saved cursor for one account mailbox (ok false when there is none).
func (d *DB) SyncCursor(ctx context.Context, accountID, mailboxPath string) (store.MailboxSyncCursor, bool, error) {
	var c store.MailboxSyncCursor
	var validity, floor int64
	err := d.db.QueryRowContext(ctx, `SELECT uid_validity, cursor, floor, history_complete, baseline FROM core_sync_cursors
        WHERE account_id = ? AND mailbox_path = ?`, accountID, mailboxPath).Scan(&validity, &c.Cursor, &floor, &c.HistoryComplete, &c.Baseline)
	if errors.Is(err, sql.ErrNoRows) {
		return store.MailboxSyncCursor{}, false, nil
	}
	if err != nil {
		return store.MailboxSyncCursor{}, false, fmt.Errorf("core store: sync cursor: %w", err)
	}
	c.UIDValidity, c.Floor = uint32(validity), uint32(floor)
	return c, true, nil
}

// SetHistoryFloor lowers a mailbox's floor for a historical sync (0 reads all of it).
func (d *DB) SetHistoryFloor(ctx context.Context, accountID, mailboxPath string, floor uint32) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE core_sync_cursors SET floor = ?, history_complete = 0
            WHERE account_id = ? AND mailbox_path = ?`, int64(floor), accountID, mailboxPath)
		return err
	})
}

// MembershipUIDs are the mailbox generation's server UIDs the store holds, with the UIDs its cursor skipped
// (SyncPageCommit.Skipped) and the coordinates a change holds (direct_holds.go), ascending, as provider raw IDs (a
// reconcile's SyncRequest.Membership).
func (d *DB) MembershipUIDs(ctx context.Context, accountID, mailboxPath string, uidValidity uint32) ([]string, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT DISTINCT uid FROM mailbox_messages
        WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid > 0 ORDER BY uid`,
		accountID, mailboxPath, int64(uidValidity))
	if err != nil {
		return nil, fmt.Errorf("core store: membership uids: %w", err)
	}
	defer rows.Close()
	var uids []int64
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		uids = append(uids, uid)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	skipped, err := skippedUIDs(ctx, d.db, accountID, mailboxPath, uidValidity)
	if err != nil {
		return nil, err
	}
	for _, uid := range skipped {
		uids = append(uids, int64(uid))
	}
	// A held coordinate counts as held here too (direct_holds.go): a reconcile then neither reads it again as
	// missing nor misses its expunge, which ends the hold.
	held, err := heldUIDs(ctx, d.db, accountID, mailboxPath, uidValidity)
	if err != nil {
		return nil, err
	}
	uids = append(uids, held...)
	slices.Sort(uids)
	uids = slices.Compact(uids)
	out := make([]string, 0, len(uids))
	for _, uid := range uids {
		out = append(out, strconv.FormatInt(uid, 10))
	}
	return out, nil
}

// maxSkippedUIDs bounds a cursor's skipped UIDs (the newest are kept): verification mail is rare, and one left
// out is only read again.
const maxSkippedUIDs = 256

// skippedUIDs are the UIDs one mailbox's cursor skipped in generation uidValidity.
func skippedUIDs(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, accountID, mailboxPath string, uidValidity uint32) ([]uint32, error) {
	var value string
	err := q.QueryRowContext(ctx, `SELECT skipped_uids FROM core_sync_cursors WHERE account_id = ? AND mailbox_path = ?
        AND uid_validity = ?`, accountID, mailboxPath, int64(uidValidity)).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: skipped uids: %w", err)
	}
	var out []uint32
	for _, field := range strings.Fields(value) {
		if uid, err := strconv.ParseUint(field, 10, 32); err == nil && uid > 0 {
			out = append(out, uint32(uid))
		}
	}
	return out, nil
}

// SyncPreferences is Swift's syncPreferences: download_complete_history and recent_message_limit (100 and false
// without a row; the limit clamped to 1…10000).
func (d *DB) SyncPreferences(ctx context.Context, accountID string) (downloadComplete bool, recentLimit int, err error) {
	err = d.db.QueryRowContext(ctx, `SELECT download_complete_history, recent_message_limit FROM sync_preferences
        WHERE account_id = ?`, accountID).Scan(&downloadComplete, &recentLimit)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 100, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("core store: sync preferences: %w", err)
	}
	return downloadComplete, min(max(recentLimit, 1), 10_000), nil
}

// SyncKeepDays returns the account's time-based "Keep on this device" window in days, or nil when no time-based
// window is stored (count-based recentMessageLimit or runtime DefaultSyncKeepDays applies instead).
func (d *DB) SyncKeepDays(ctx context.Context, accountID string) (*int, error) {
	return readSyncKeepDays(ctx, d.db, accountID)
}

func readSyncKeepDays(ctx context.Context, q searchQuerier, accountID string) (*int, error) {
	for _, prefix := range []string{syncKeepDaysMetaPrefix, legacySyncKeepDaysMetaPrefix} {
		var raw string
		err := q.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, prefix+accountID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("core store: sync keep days: %w", err)
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || parsed <= 0 {
			return nil, nil
		}
		clamped := min(max(parsed, 1), 3650)
		return &clamped, nil
	}
	return nil, nil
}

// RealTimeMonitoring is the account's sync_preferences.real_time_monitoring_enabled (Swift's
// MailSyncPreferences.realTimeMonitoringEnabled; true without a row): whether its INBOX is watched with IDLE.
func (d *DB) RealTimeMonitoring(ctx context.Context, accountID string) (bool, error) {
	var on bool
	err := d.db.QueryRowContext(ctx, `SELECT real_time_monitoring_enabled FROM sync_preferences WHERE account_id = ?`, accountID).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("core store: real-time monitoring: %w", err)
	}
	return on, nil
}

// MailboxSyncPreferences are an account's explicit per-mailbox modes (off, recent, complete) by path.
func (d *DB) MailboxSyncPreferences(ctx context.Context, accountID string) (map[string]string, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT mailbox_path, mode FROM mailbox_sync_preferences WHERE account_id = ?
        ORDER BY mailbox_path`, accountID)
	if err != nil {
		return nil, fmt.Errorf("core store: mailbox sync preferences: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p, mode string
		if err := rows.Scan(&p, &mode); err != nil {
			return nil, err
		}
		out[p] = mode
	}
	return out, rows.Err()
}

// HasJunkMailbox reports whether the account lists a selectable \Junk mailbox (a moveToJunk rule needs one).
func (d *DB) HasJunkMailbox(ctx context.Context, accountID string) (bool, error) {
	var exists bool
	err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailboxes WHERE account_id = ?
        AND lower(special_use) = '\junk' AND is_selectable = 1)`, accountID).Scan(&exists)
	return exists, err
}

// RecordSyncProgress is Swift's recordMailboxSyncProgress (a failure leaves the counts and records lastError).
func (d *DB) RecordSyncProgress(ctx context.Context, accountID, mailboxPath, phase string, downloaded, estimatedTotal int, complete bool, lastError *string) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		return recordSyncProgress(ctx, tx, accountID, mailboxPath, phase, downloaded, estimatedTotal, complete, lastError)
	})
}

func recordSyncProgress(ctx context.Context, tx sqlTx, accountID, mailboxPath, phase string, downloaded, estimatedTotal int, complete bool, lastError *string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO mailbox_sync_state (
            account_id, mailbox_path, phase, downloaded_count, estimated_total, complete, last_error, updated_at
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(account_id, mailbox_path) DO UPDATE SET
            phase = excluded.phase, downloaded_count = excluded.downloaded_count,
            estimated_total = excluded.estimated_total, complete = excluded.complete,
            last_error = excluded.last_error, updated_at = excluded.updated_at`,
		accountID, mailboxPath, phase, downloaded, estimatedTotal, boolInt(complete), lastError, nowSeconds())
	if err != nil {
		return fmt.Errorf("core store: sync progress: %w", err)
	}
	return nil
}

// MailboxMessageCount is how many memberships one mailbox generation holds (progress's downloaded count).
func (d *DB) MailboxMessageCount(ctx context.Context, accountID, mailboxPath string, uidValidity uint32) (int, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT count(*) FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ?
        AND uid_validity = ?`, accountID, mailboxPath, int64(uidValidity)).Scan(&n)
	return n, err
}

// requireDirectSync refuses a sync write (ErrSourceChanged) for an account whose source no longer runs Direct sync:
// it joined its Sync Node (or a Node account left fallback) while a pass was running. Checked inside the write's
// transaction, so a source written by ReplaceMailSource before it is seen, and the pass stops before writing a
// Direct page into a Node-backed account (R4 swift-parity M5; the Swift sync job the Node join used to cancel is
// gone).
func requireDirectSync(ctx context.Context, tx sqlTx, accountID string) error {
	source, err := accountDirectSource(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if !source.Eligible(true) {
		return ErrSourceChanged
	}
	return nil
}

// CommitSyncPage writes one provider page in one transaction: each message as Swift's IMAPSyncService
// .downloadMessage stores it (cacheThread, then commitIncomingMessage, then applyMessageStates with the server's
// flags), the flag changes (applyMessageStates), the expunges (reconcileMailboxState's removals), the rules for
// the page's new Inbox messages (MailRuleProcessor.processNewMessages), the new-mail candidates
// (applyLocalNotificationState's window), the cursor and progress, and the change log.
func (d *DB) CommitSyncPage(ctx context.Context, commit store.SyncPageCommit, evaluate store.RuleEvaluator) (store.SyncPageResult, error) {
	var result store.SyncPageResult
	err := d.Update(ctx, func(tx *sql.Tx) error {
		if err := requireDirectSync(ctx, tx, commit.AccountID); err != nil {
			return err
		}
		st := newStmtTx(ctx, tx)
		// The changes held for the account (direct_holds.go): a held coordinate or an unsettled change's message
		// stays out of this page, a held star shows, and a mailbox's other generations hold nothing.
		pageNow := commit.Now
		if pageNow <= 0 {
			pageNow = nowSeconds()
		}
		holdOps := holdTx(ctx, tx, pageNow)
		// An older page brings unread mail the server's unseen count already holds: its folder's count stays.
		var unreadBefore int
		if commit.Older != nil {
			var err error
			if unreadBefore, err = folderLocalUnread(ctx, tx, commit.AccountID, commit.MailboxPath); err != nil {
				return err
			}
		}
		if err := endHoldsOfOtherGenerations(holdOps, commit.AccountID, commit.MailboxPath, commit.UIDValidity); err != nil {
			return err
		}
		holds, err := loadDirectHolds(holdOps, commit.AccountID, commit.MailboxPath, commit.UIDValidity)
		if err != nil {
			return err
		}
		// A message without a Message-ID is named by its coordinate. One the device moved here itself already has
		// this coordinate, under the ID it had before the move (the server named the copy in its COPYUID). It is
		// that message: importing it under the ID of the new coordinate left a second messages row that no
		// membership pointed to but search still listed (DS-7).
		commit.Messages = append([]store.IncomingMessage(nil), commit.Messages...)
		for index := range commit.Messages {
			message := &commit.Messages[index]
			if message.RFCMessageID != nil && *message.RFCMessageID != "" {
				continue
			}
			var owner string
			err := tx.QueryRowContext(ctx, `SELECT message_id FROM mailbox_messages
				WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
				commit.AccountID, commit.MailboxPath, int64(commit.UIDValidity), int64(message.UID)).Scan(&owner)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("core store: coordinate owner: %w", err)
			}
			if err == nil && owner != "" {
				message.ID = owner
			}
		}
		if err := adoptMovedPlaceholders(ctx, tx, commit); err != nil {
			return err
		}
		w := &pageWriter{ctx: st.ctx, tx: st, commit: commit, changed: map[string]bool{}, resetFloor: d.resetFloor,
			threads: newThreader(st.ctx, st, commit.AccountID), holds: holds}
		inboxBefore := map[string]bool{}
		if isInboxPath(commit.MailboxPath) {
			for _, m := range commit.Messages {
				had, err := w.hasInboxMembership(m.ID)
				if err != nil {
					return err
				}
				inboxBefore[m.ID] = had
			}
		}
		byID := map[string]store.IncomingMessage{}
		for _, message := range commit.Messages {
			if err := ctx.Err(); err != nil {
				return err
			}
			if holds.holdsUpsert(message.ID, message.UID) {
				continue
			}
			if err := w.writeMessage(message); err != nil {
				return err
			}
			byID[message.ID] = message
		}
		if err := w.threadPage(); err != nil {
			return err
		}
		if len(commit.Flags) > 0 {
			if err := w.applyFlagUpdates(commit.Flags); err != nil {
				return err
			}
		}
		for _, uid := range commit.Removed {
			if err := w.removeUID(uid); err != nil {
				return err
			}
		}
		// The page's new Inbox messages, each once, in ID order (processNewMessages sorts them).
		if isInboxPath(commit.MailboxPath) {
			var candidates []string
			for id, had := range inboxBefore {
				if had {
					continue
				}
				live, err := w.liveInboxMember(id)
				if err != nil {
					return err
				}
				if live {
					candidates = append(candidates, id)
				}
			}
			slices.Sort(candidates)
			w.newInbox = candidates
			suppressed := map[string]bool{}
			if commit.RulesApply && evaluate != nil && len(commit.Rules) > 0 {
				for _, id := range candidates {
					if w.reimported(byID[id]) {
						continue
					}
					outcome := evaluate(byID[id])
					silenced, err := w.applyRules(id, outcome)
					if err != nil {
						return err
					}
					if silenced {
						suppressed[id] = true
					}
				}
			}
			for _, id := range w.newMail {
				if suppressed[id] {
					w.suppressed = append(w.suppressed, id)
				}
			}
		}
		if !commit.SparseHits {
			if err := w.saveCursorAndProgress(); err != nil {
				return err
			}
		}
		if commit.Older != nil {
			unreadAfter, err := folderLocalUnread(ctx, tx, commit.AccountID, commit.MailboxPath)
			if err != nil {
				return err
			}
			if err := commitOlderPage(ctx, tx, commit, unreadAfter-unreadBefore); err != nil {
				return err
			}
		}
		return w.appendLog(&result)
	})
	return result, err
}

type pageWriter struct {
	ctx    context.Context
	tx     sqlTx
	commit store.SyncPageCommit
	// resetFloor is the store's ResetFloor: mail that arrived before it is re-imported after a reset.
	resetFloor float64

	inserted, softDeleted, removed []string
	newInbox, newMail, suppressed  []string
	changed                        map[string]bool
	// threads keeps the page's thread IDs to the header rule (threading.go) and logs its moves.
	threads *threader
	// holds are the changes held against this page (direct_holds.go).
	holds *directHolds
	// pending are the page's written messages until its rethread step (threadPage), by ID in threadIndex.
	pending     []pageThread
	threadIndex map[string]int
}

// reimported: the store was started over (a cache-wiping StoreReset) after m arrived, so the file it replaced
// already had it; the current rules don't run on it and it raises no alert (R4 M7). Mail without an INTERNALDATE
// counts as re-imported then. A store never reset has no floor.
func (w *pageWriter) reimported(m store.IncomingMessage) bool {
	if w.resetFloor <= 0 {
		return false
	}
	return m.InternalDate == nil || *m.InternalDate < w.resetFloor
}

func (w *pageWriter) exec(query string, args ...any) (sql.Result, error) {
	result, err := w.tx.ExecContext(w.ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: sync write: %w", err)
	}
	return result, nil
}

func (w *pageWriter) hasInboxMembership(messageID string) (bool, error) {
	var exists bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE message_id = ?
        AND account_id = ? AND mailbox_path = 'INBOX' COLLATE NOCASE)`, messageID, w.commit.AccountID).Scan(&exists)
	return exists, err
}

func (w *pageWriter) liveInboxMember(messageID string) (bool, error) {
	var live bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM messages m JOIN mailbox_messages mm ON mm.message_id = m.id
        WHERE m.id = ? AND m.is_deleted = 0 AND mm.account_id = ? AND mm.mailbox_path = 'INBOX' COLLATE NOCASE)`,
		messageID, w.commit.AccountID).Scan(&live)
	return live, err
}

// writeMessage stores one message: commitIncomingMessage (writeIncomingMessage) with the rule's thread,
// cacheThread, applyMessageStates.
// sentCopyHolds reports whether the message is in the account's Sent folder (a \Sent mailbox): the message that
// went out, which a Drafts copy of it never overwrites.
func (w *pageWriter) sentCopyHolds(messageID string) (bool, error) {
	var held bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages mm JOIN mailboxes mb
            ON mb.account_id = mm.account_id AND mb.path = mm.mailbox_path COLLATE NOCASE
        WHERE mm.account_id = ? AND mm.message_id = ? AND mb.special_use = '\Sent' COLLATE NOCASE)`,
		w.commit.AccountID, messageID).Scan(&held)
	return held, err
}

func (w *pageWriter) writeMessage(m store.IncomingMessage) error {
	c := w.commit
	before, err := w.threads.storedRow(m.ID)
	if err != nil {
		return err
	}
	exists := before != nil
	// The row is written with its committed thread and header ID (a new one with the formula's, which the rule keeps
	// for every well-formed thread), then gets the rule's over the stored set it joined. Its provider thread ID is the
	// page's, else the one it had.
	row := incomingThreadRow(m, c.AccountID)
	thread := row.formula(c.AccountID)
	header := validString(thread)
	if exists && before.thread.Valid {
		thread = before.thread.String
	}
	row.thread = validString(thread)
	if exists {
		if row.provider == "" {
			row.provider = before.provider
		}
		if before.account == c.AccountID {
			header = before.header
		}
	}
	row.header = header
	// A server Drafts copy of a draft that was sent shares the sent message's Message-ID, and so its row, but may be
	// a save from before the last edit: it never replaces what went out. Only its membership is written, and it goes
	// when the copy is erased.
	staleDraft := false
	if exists && slices.Contains(m.Flags, `\draft`) {
		if staleDraft, err = w.sentCopyHolds(m.ID); err != nil {
			return err
		}
	}
	var attachments []attachmentMeta
	if !staleDraft {
		if attachments, err = writeMessageRow(w.ctx, w.tx, c.AccountID, c.MailboxPath, m, thread, header); err != nil {
			return err
		}
		w.noteThread(m, row, thread, before)
	}
	if !exists {
		w.inserted = append(w.inserted, m.ID)
	}
	w.changed[m.ID] = true
	// acknowledgeDesiredSeenIfObserved is applyStates' below: an intent ends when the copy that decides the
	// message's state shows it, which need not be this page's copy.
	result, err := w.exec(`INSERT OR IGNORE INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
        VALUES (?, ?, ?, ?, ?)`, c.AccountID, c.MailboxPath, int64(c.UIDValidity), int64(m.UID), m.ID)
	if err != nil {
		return err
	}
	affected, _ := result.RowsAffected()
	insertedMembership := affected > 0
	if insertedMembership && isInboxPath(c.MailboxPath) {
		// releaseCompletedRuleHolds.
		if _, err := w.exec(`UPDATE mail_rule_message_actions SET released_at = ?
            WHERE message_id = ? AND action IN ('skipInbox', 'moveToJunk') AND released_at IS NULL
              AND moved_uid IS NOT NULL AND NOT (moved_uid_validity = ? AND moved_uid = ?)`,
			nowSeconds(), m.ID, int64(c.UIDValidity), int64(m.UID)); err != nil {
			return err
		}
	}
	if c.UIDValidity > 0 {
		if _, err := w.exec(`DELETE FROM mailbox_messages
            WHERE account_id = ? AND mailbox_path = ? AND message_id = ? AND uid_validity = 0 AND uid < 0
              AND EXISTS(SELECT 1 FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ?
                  AND uid = ? AND message_id = ?)`,
			c.AccountID, c.MailboxPath, m.ID, c.AccountID, c.MailboxPath, int64(c.UIDValidity), int64(m.UID), m.ID); err != nil {
			return err
		}
	}
	if _, err := w.exec(`UPDATE mailbox_messages SET internal_date = COALESCE(?, internal_date)
        WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
		m.InternalDate, c.AccountID, c.MailboxPath, int64(c.UIDValidity), int64(m.UID)); err != nil {
		return err
	}
	// applyMessageStates with the flags the fetch carried. Swift runs it after the commit and refreshes the search
	// row again; applying the flags first lets the one search write below see them.
	if err := w.applyStatesRefreshing([]store.FlagUpdate{{UID: m.UID, Flags: m.Flags}}, false); err != nil {
		return err
	}
	if staleDraft {
		if err := refreshSearchIfIndexable(w.ctx, w.tx, m.ID); err != nil {
			return err
		}
	} else if err := upsertSearch(w.ctx, w.tx, m.ID, &searchMetadata{to: m.To, cc: m.CC, bcc: m.BCC,
		attachments: attachments, identifiers: m.SearchIdentifiers}); err != nil {
		return err
	}
	if c.Notification == store.NotifyCandidate && isInboxPath(c.MailboxPath) && !exists && insertedMembership &&
		m.InternalDate != nil && c.Now >= *m.InternalDate && c.Now-*m.InternalDate <= c.AlertWindow && !w.reimported(m) {
		w.newMail = append(w.newMail, m.ID)
	}
	return nil
}

// writeMessageRow writes m as accountID's message in mailboxPath on thread (header: its header thread ID): the row,
// its body, its Bcc, List-Unsubscribe and Auto-Submitted columns, and its attachments. It is the one mapping from a
// read message (store.IncomingMessage) to its rows: a sync page writes its messages with it (writeMessage), and so does
// the local Sent copy (RecordSent), so the copy and the server's copy of a sent message are the same rows. It returns
// the attachments as the search document lists them; the membership, flags, thread and search row are the caller's.
func writeMessageRow(ctx context.Context, tx sqlTx, accountID, mailboxPath string, m store.IncomingMessage, thread string, header sql.NullString) ([]attachmentMeta, error) {
	exec := func(query string, args ...any) error {
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("core store: sync write: %w", err)
		}
		return nil
	}
	var providerThread any
	if m.ProviderThreadID != "" {
		providerThread = m.ProviderThreadID
	}
	references := swiftJSONStrings(m.References)
	if err := exec(`INSERT INTO messages (id, account_id, thread_id, from_email, from_display_name, subject, preview,
            smart_category, labels_json, is_seen, mailbox_path, is_deleted, sent_at, rfc_message_id,
            in_reply_to, references_json, reply_to_email, to_emails, cc_emails, provider_thread_id, header_thread_id,
            conversation_key)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, '[]', ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(id) DO UPDATE SET
            provider_thread_id = COALESCE(excluded.provider_thread_id, messages.provider_thread_id),
            header_thread_id = CASE WHEN messages.account_id IS excluded.account_id THEN messages.header_thread_id
                ELSE excluded.header_thread_id END,
            account_id = excluded.account_id, thread_id = excluded.thread_id, from_email = excluded.from_email,
            from_display_name = excluded.from_display_name, subject = excluded.subject,
            preview = excluded.preview,
            labels_json = messages.labels_json,
            is_seen = COALESCE(
                (SELECT desired_seen FROM message_seen_intents WHERE message_id = excluded.id),
                excluded.is_seen
            ), mailbox_path = excluded.mailbox_path,
            is_deleted = excluded.is_deleted, sent_at = excluded.sent_at,
            rfc_message_id = excluded.rfc_message_id, in_reply_to = excluded.in_reply_to,
            references_json = excluded.references_json, reply_to_email = excluded.reply_to_email,
            to_emails = excluded.to_emails, cc_emails = excluded.cc_emails, conversation_key = excluded.conversation_key`,
		m.ID, accountID, thread, m.FromEmail, m.FromDisplayName, m.Subject, m.Preview,
		m.SmartCategory, boolInt(m.IsSeen), mailboxPath, m.SentAt, m.RFCMessageID, m.InReplyTo, references, m.ReplyTo,
		strings.Join(m.To, "\n"), strings.Join(m.CC, "\n"), providerThread, header,
		conversationKeyColumn(m.ConversationKey, func() any {
			return storedConversationKey(accountID, m.ID, m.RFCMessageID, m.InReplyTo, m.References, m.SentAt, m.FromEmail, m.Subject)
		})); err != nil {
		return nil, err
	}
	if err := exec(messageBodyUpsertSQL, m.ID, m.BodyText, m.BodyHTML); err != nil {
		return nil, err
	}
	if len(m.BCC) > 0 {
		if err := exec(`UPDATE messages SET bcc_emails = ? WHERE id = ?`, strings.Join(m.BCC, "\n"), m.ID); err != nil {
			return nil, err
		}
	}
	if m.ListUnsubscribeJSON != nil {
		if err := exec(`UPDATE messages SET list_unsubscribe_json = ? WHERE id = ?`, *m.ListUnsubscribeJSON, m.ID); err != nil {
			return nil, err
		}
	}
	if m.AutoSubmitted {
		// Sticky: a later copy read without its headers doesn't clear it.
		if err := exec(`UPDATE messages SET auto_submitted = 1 WHERE id = ?`, m.ID); err != nil {
			return nil, err
		}
	}
	// A part this sync left for later (issue #60) keeps the bytes an earlier download stored for it: the message's
	// other copy, synced after the attachment was opened, must not take them away. Every other row is replaced.
	var later []string
	for _, a := range m.Attachments {
		if a.Pending() {
			later = append(later, a.PartPath)
		}
	}
	if err := exec(`DELETE FROM incoming_message_attachments WHERE message_id = ?
            AND NOT (length(payload) > 0 AND part_path IN (`+placeholders(len(later))+`))`,
		append([]any{m.ID}, toArgs(later)...)...); err != nil {
		return nil, err
	}
	attachments := make([]attachmentMeta, 0, len(m.Attachments))
	for ordinal, a := range m.Attachments {
		byteCount := int64(len(a.Payload))
		if a.Pending() {
			byteCount = a.DeclaredBytes
		}
		if err := exec(`INSERT INTO incoming_message_attachments (
                message_id, part_path, ordinal, filename, mime_type, byte_count, sha256, payload, content_id
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT(message_id, part_path) DO UPDATE SET ordinal = excluded.ordinal, filename = excluded.filename,
                mime_type = excluded.mime_type, content_id = excluded.content_id`,
			m.ID, a.PartPath, ordinal, a.Filename, a.MIMEType, byteCount,
			a.SHA256, nonNilBytes(a.Payload), a.ContentID); err != nil {
			return nil, err
		}
		attachments = append(attachments, attachmentMeta{Filename: a.Filename, MIMEType: a.MIMEType})
	}
	return attachments, nil
}

// saveSkipped adds the page's skipped UIDs to the cursor's and drops the ones the page saw expunged.
func (w *pageWriter) saveSkipped() error {
	c := w.commit
	current, err := skippedUIDs(w.ctx, w.tx, c.AccountID, c.MailboxPath, c.UIDValidity)
	if err != nil {
		return err
	}
	set := map[uint32]bool{}
	for _, uid := range append(current, c.Skipped...) {
		set[uid] = true
	}
	for _, uid := range c.Removed {
		delete(set, uid)
	}
	uids := make([]uint32, 0, len(set))
	for uid := range set {
		uids = append(uids, uid)
	}
	slices.Sort(uids)
	if len(uids) > maxSkippedUIDs {
		uids = uids[len(uids)-maxSkippedUIDs:]
	}
	fields := make([]string, len(uids))
	for i, uid := range uids {
		fields[i] = strconv.FormatUint(uint64(uid), 10)
	}
	_, err = w.exec(`UPDATE core_sync_cursors SET skipped_uids = ? WHERE account_id = ? AND mailbox_path = ?`,
		strings.Join(fields, " "), c.AccountID, c.MailboxPath)
	return err
}

// pageThread is a message the page wrote, waiting for the page's rethread step: m as written with its committed
// thread, row as the rule reads it, before the row as it was before the page (nil for a new one).
type pageThread struct {
	m           store.IncomingMessage
	row, before *threadRow
	thread      string
}

// noteThread records the message just written (with thread) for the page's rethread step (threadPage). A message
// the page writes twice keeps its first before and its last write.
func (w *pageWriter) noteThread(m store.IncomingMessage, row *threadRow, thread string, before *threadRow) {
	w.threads.written(m.ID, row.rfc, before == nil)
	if index, ok := w.threadIndex[m.ID]; ok {
		w.pending[index].m, w.pending[index].row, w.pending[index].thread = m, row, thread
		return
	}
	if w.threadIndex == nil {
		w.threadIndex = map[string]int{}
	}
	w.threadIndex[m.ID] = len(w.pending)
	w.pending = append(w.pending, pageThread{m: m, row: row, before: before, thread: thread})
}

// threadPage gives the page's messages the rule's threads over the stored set they joined, in one rethread step
// (threading.go: it also moves every other message whose ID that changes, each at most once), then, in page order,
// writes each one's thread where it differs from its committed one (with its search document), caches that thread's
// row (Swift's cacheThread: the participants united with the stored ones, sorted case-insensitively, and this
// message's subject), and notes a move of a stored message. One step per page keeps a chain the page writes newest
// first linear: per message, each would move every message of the page below it again.
func (w *pageWriter) threadPage() error {
	if len(w.pending) == 0 {
		return nil
	}
	t := w.threads
	written := make([]writtenRow, len(w.pending))
	for i, p := range w.pending {
		written[i] = writtenRow{now: p.row, before: p.before, self: true}
	}
	results, err := t.rethread(written)
	if err != nil {
		return err
	}
	for _, p := range w.pending {
		final, ok := results[p.m.ID]
		if !ok {
			return fmt.Errorf("core store: message %s has no thread", p.m.ID)
		}
		if final != p.thread {
			if _, err := w.exec(`UPDATE messages SET thread_id = ? WHERE id = ?`, final, p.m.ID); err != nil {
				return err
			}
			if err := refreshSearchIfIndexable(w.ctx, w.tx, p.m.ID); err != nil {
				return err
			}
		}
		if err := mergeThreadRow(w.ctx, w.tx, final, w.commit.AccountID, p.m.ThreadSubject, p.m.Participants, true); err != nil {
			return err
		}
		if p.before != nil && (!p.before.thread.Valid || p.before.thread.String != final) {
			t.moved(p.m.ID, p.row.rfc, p.before.thread, final)
		}
	}
	w.pending, w.threadIndex = nil, nil
	return nil
}

// incomingThreadRow is what the rule reads of a message a page writes into accountID.
func incomingThreadRow(m store.IncomingMessage, accountID string) *threadRow {
	row := &threadRow{id: m.ID, account: accountID, references: m.References, subject: m.Subject, sender: m.FromEmail,
		provider: m.ProviderThreadID, participants: m.Participants}
	if m.RFCMessageID != nil {
		row.rfc = *m.RFCMessageID
	}
	if m.InReplyTo != nil {
		row.inReplyTo = *m.InReplyTo
	}
	if m.SentAt != nil {
		row.sent = *m.SentAt
	}
	return row
}

// applyFlagUpdates is applyMessageStates for a page's metadata changes.
func (w *pageWriter) applyFlagUpdates(updates []store.FlagUpdate) error {
	return w.applyStates(updates)
}

// applyStates is Swift's applyRemoteMessageStates for cached UIDs: the membership's flags, then seen (a pending
// local read or unread wins) and deleted on the message, and a seen intent the server now agrees with is dropped.
func (w *pageWriter) applyStates(updates []store.FlagUpdate) error {
	return w.applyStatesRefreshing(updates, true)
}

func (w *pageWriter) applyStatesRefreshing(updates []store.FlagUpdate, refresh bool) error {
	c := w.commit
	for _, update := range updates {
		var messageID string
		err := w.tx.QueryRowContext(w.ctx, `SELECT message_id FROM mailbox_messages
            WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
			c.AccountID, c.MailboxPath, int64(c.UIDValidity), int64(update.UID)).Scan(&messageID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("core store: flags: %w", err)
		}
		normalized := map[string]bool{}
		for _, flag := range update.Flags {
			if v := strings.ToLower(strings.TrimSpace(flag)); v != "" {
				normalized[v] = true
			}
		}
		if w.holds != nil {
			if err := w.holds.flags(messageID, normalized); err != nil {
				return err
			}
		}
		// Only a change is written: an equal row would be rewritten (and its trigger rewrite the message row,
		// body and all) for nothing, on every flag sweep.
		flagsResult, err := w.exec(`UPDATE mailbox_messages SET flags = ?1
            WHERE account_id = ?2 AND mailbox_path = ?3 AND uid_validity = ?4 AND uid = ?5 AND flags IS NOT ?1`,
			strings.Join(sortedKeys(normalized), " "), c.AccountID, c.MailboxPath, int64(c.UIDValidity), int64(update.UID))
		if err != nil {
			return err
		}
		flagsChanged, _ := flagsResult.RowsAffected()
		// The message's state is decided by one of all its copies (message_copy_state.go), not by the copy this
		// page happens to hold: the same message unread in the Inbox and read in Sent took the state of the folder
		// synced last (DS-4).
		observedSeen, deleted := normalized[`\seen`], normalized[`\deleted`]
		var deciding sql.NullString
		switch err := w.tx.QueryRowContext(w.ctx, decidingCopyFlagsSQL, messageID).Scan(&deciding); {
		case err == nil:
			observedSeen, deleted = copyState(deciding.String)
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		var desired sql.NullBool
		err = w.tx.QueryRowContext(w.ctx, `SELECT desired_seen FROM message_seen_intents WHERE message_id = ?`, messageID).Scan(&desired)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		seen := observedSeen
		if desired.Valid {
			seen = desired.Bool
		}
		var wasSeen, wasDeleted bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT is_seen, is_deleted FROM messages WHERE id = ?`, messageID).Scan(&wasSeen, &wasDeleted); err != nil {
			return err
		}
		if seen != wasSeen || deleted != wasDeleted {
			if _, err := w.exec(`UPDATE messages SET is_seen = ?, is_deleted = ? WHERE id = ?`, boolInt(seen), boolInt(deleted), messageID); err != nil {
				return err
			}
		}
		if deleted && !wasDeleted {
			w.softDeleted = append(w.softDeleted, messageID)
		}
		if desired.Valid && desired.Bool == observedSeen {
			if _, err := w.exec(`DELETE FROM message_seen_intents WHERE message_id = ?`, messageID); err != nil {
				return err
			}
		}
		if flagsChanged == 0 && seen == wasSeen && deleted == wasDeleted {
			// Nothing the server said is new: no change to log or search row to refresh.
			continue
		}
		w.changed[messageID] = true
		if refresh {
			if err := refreshSearchIfIndexable(w.ctx, w.tx, messageID); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeUID is reconcileMailboxState for one UID the server no longer has: the membership goes, and the message is
// soft-deleted when no membership is left.
func (w *pageWriter) removeUID(uid uint32) error {
	c := w.commit
	if w.holds != nil {
		if err := w.holds.removed(uid); err != nil {
			return err
		}
	}
	var messageID string
	err := w.tx.QueryRowContext(w.ctx, `SELECT message_id FROM mailbox_messages
        WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
		c.AccountID, c.MailboxPath, int64(c.UIDValidity), int64(uid)).Scan(&messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := w.exec(`DELETE FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
		c.AccountID, c.MailboxPath, int64(c.UIDValidity), int64(uid)); err != nil {
		return err
	}
	w.removed = append(w.removed, messageID)
	w.changed[messageID] = true
	if isInboxPath(c.MailboxPath) {
		// It left this device's Inbox: Auto Done never takes it again (decision 5's leftInbox).
		if err := noteAutoDoneLeftInbox(w.ctx, w.tx, messageID); err != nil {
			return err
		}
	}
	deleted, err := softDeleteIfOrphaned(w.ctx, w.tx, messageID)
	if err != nil {
		return err
	}
	if deleted {
		w.softDeleted = append(w.softDeleted, messageID)
	}
	return refreshSearchIfIndexable(w.ctx, w.tx, messageID)
}

func softDeleteIfOrphaned(ctx context.Context, tx sqlTx, messageID string) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE messages SET is_deleted = 1 WHERE id = ?
        AND NOT EXISTS (SELECT 1 FROM mailbox_messages WHERE message_id = ?)`, messageID, messageID)
	if err != nil {
		return false, fmt.Errorf("core store: soft delete: %w", err)
	}
	n, _ := result.RowsAffected()
	return n > 0, nil
}

func (w *pageWriter) saveCursorAndProgress() error {
	c := w.commit
	if _, err := w.exec(`INSERT INTO core_sync_cursors (account_id, mailbox_path, uid_validity, cursor, floor, history_complete, baseline)
        VALUES (?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(account_id, mailbox_path) DO UPDATE SET uid_validity = excluded.uid_validity, cursor = excluded.cursor,
            floor = excluded.floor, history_complete = excluded.history_complete, baseline = excluded.baseline,
            skipped_uids = CASE WHEN core_sync_cursors.uid_validity = excluded.uid_validity
                THEN core_sync_cursors.skipped_uids ELSE '' END`,
		c.AccountID, c.MailboxPath, int64(c.UIDValidity), c.Cursor.Cursor, int64(c.Cursor.Floor),
		boolInt(c.Cursor.HistoryComplete), boolInt(c.Cursor.Baseline)); err != nil {
		return err
	}
	if len(c.Skipped) > 0 || len(c.Removed) > 0 {
		if err := w.saveSkipped(); err != nil {
			return err
		}
	}
	if c.Phase != "" {
		var downloaded int
		if err := w.tx.QueryRowContext(w.ctx, `SELECT count(*) FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ?
            AND uid_validity = ?`, c.AccountID, c.MailboxPath, int64(c.UIDValidity)).Scan(&downloaded); err != nil {
			return err
		}
		if err := recordSyncProgress(w.ctx, w.tx, c.AccountID, c.MailboxPath, c.Phase, downloaded, downloaded+c.Remaining, c.Complete, nil); err != nil {
			return err
		}
	}
	if c.BaselineComplete {
		if _, err := w.exec(`UPDATE mailbox_sync_state SET baseline_complete = 1, updated_at = ?
            WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ?`, nowSeconds(), c.AccountID, c.MailboxPath, int64(c.UIDValidity)); err != nil {
			return err
		}
	}
	if c.UIDNext > 0 || c.HighestModSeq > 0 {
		if _, err := w.exec(`UPDATE mailbox_sync_state SET uid_next = COALESCE(?, uid_next), highest_mod_sequence = COALESCE(?, highest_mod_sequence)
            WHERE account_id = ? AND mailbox_path = ?`, nullUint(uint64(c.UIDNext)), nullUint(c.HighestModSeq), c.AccountID, c.MailboxPath); err != nil {
			return err
		}
	}
	return nil
}

func (w *pageWriter) appendLog(result *store.SyncPageResult) error {
	if err := w.threads.settle(); err != nil {
		return err
	}
	for _, id := range w.threads.order {
		w.changed[id] = true
	}
	result.InsertedMessages = uniqueSorted(w.inserted)
	result.NewInbox = w.newInbox
	result.NewMail = uniqueSorted(w.newMail)
	result.Suppressed = uniqueSorted(w.suppressed)
	result.Changed = sortedKeys(w.changed)
	var live []string
	for _, id := range result.InsertedMessages {
		var deleted bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT is_deleted FROM messages WHERE id = ?`, id).Scan(&deleted); err != nil {
			return err
		}
		if !deleted {
			live = append(live, id)
		}
	}
	// The messages the page left erased (one it removed and imported again is present).
	for _, id := range uniqueSorted(w.softDeleted) {
		var deleted bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT is_deleted FROM messages WHERE id = ?`, id).Scan(&deleted); err != nil {
			return err
		}
		if deleted {
			result.SoftDeleted = append(result.SoftDeleted, id)
		}
	}
	for _, entry := range []struct {
		kind string
		ids  []string
	}{
		{store.ChangeMailboxChanged, result.Changed},
		{store.ChangeRemoved, uniqueSorted(w.removed)},
		{store.ChangeSoftDeleted, uniqueSorted(w.softDeleted)},
		{store.ChangeRethreaded, nil},
		{store.ChangeThreadsGainedMessage, live},
		{store.ChangeNewMail, result.NewMail},
		{store.ChangeNewMailSuppressed, result.Suppressed},
	} {
		if entry.kind == store.ChangeRethreaded {
			// One entry per moved message, with its move (threading.go), then the reply drafts that followed.
			if err := w.threads.log(&result.LastSeq); err != nil {
				return err
			}
			continue
		}
		if err := appendChanges(w.ctx, w.tx, &result.LastSeq, entry.kind, entry.ids); err != nil {
			return err
		}
	}
	return nil
}

// appendChanges logs ids under kind when there are any, keeping the last seq.
func appendChanges(ctx context.Context, tx sqlTx, last *int64, kind string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	seq, err := AppendChange(ctx, tx, kind, ids)
	if err != nil {
		return err
	}
	if last != nil {
		*last = seq
	}
	return nil
}

func isInboxPath(path string) bool { return strings.EqualFold(path, "INBOX") }

func nullableEqual(value sql.NullString, want *string) bool {
	if want == nil {
		return !value.Valid
	}
	return value.Valid && value.String == *want
}

func nullUint(v uint64) any {
	if v == 0 {
		return nil
	}
	return int64(v)
}

func nonNilBytes(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func uniqueSorted(values []string) []string {
	set := map[string]bool{}
	for _, v := range values {
		set[v] = true
	}
	return sortedKeys(set)
}

func scanStringsQuery(ctx context.Context, tx sqlTx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: %w", err)
	}
	return scanStrings(rows)
}

// swiftJSONStrings is Swift's labelsJSON (JSONSerialization of a string array): slashes escaped, everything else
// as encoding/json writes it without HTML escaping.
func swiftJSONStrings(values []string) string {
	if values == nil {
		values = []string{}
	}
	text, err := mailSearchJSON(values)
	if err != nil {
		return "[]"
	}
	return strings.ReplaceAll(text, "/", `\/`)
}

// SwiftJSONStrings is swiftJSONStrings for the engine (references_json, labels_json).
func SwiftJSONStrings(values []string) string { return swiftJSONStrings(values) }

// adoptMovedPlaceholders finds, for each message of the page without a Message-ID whose coordinate no message owns
// yet, the message the device moved here itself on a server that did not say where the copy went (no COPYUID). The
// move left that message a local placeholder in this mailbox (UIDVALIDITY 0, a negative UID); the copy arrives under
// a coordinate nobody owns and, named by its coordinate, became a second message beside it (DS-7, the rest of it).
//
// The copy is the same bytes, so the match is its fingerprint: a placeholder of this mailbox whose message has no
// Message-ID either, no real coordinate here, and the same sender, subject, sent date and preview, and the same
// INTERNALDATE where both are known (a COPY or MOVE keeps it, RFC 3501 §6.4.7). It is adopted only when the match is
// one to one: a message with two candidates, or a candidate two of the page's messages match (copies of one message),
// stays a message of its own, as before, rather than merging two that may differ. The placeholder then goes once the
// adopted message holds this coordinate (the page writer's placeholder clean-up).
func adoptMovedPlaceholders(ctx context.Context, tx *sql.Tx, commit store.SyncPageCommit) error {
	if commit.UIDValidity == 0 {
		return nil
	}
	candidates := map[int][]string{}
	claims := map[string]int{}
	for index := range commit.Messages {
		message := &commit.Messages[index]
		if message.RFCMessageID != nil && *message.RFCMessageID != "" || message.SentAt == nil {
			continue
		}
		var owned bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages
			WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?)`,
			commit.AccountID, commit.MailboxPath, int64(commit.UIDValidity), int64(message.UID)).Scan(&owned); err != nil {
			return fmt.Errorf("core store: coordinate owner: %w", err)
		}
		if owned {
			continue
		}
		var internalDate any
		if message.InternalDate != nil {
			internalDate = *message.InternalDate
		}
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT placeholder.message_id FROM mailbox_messages placeholder
			JOIN messages m ON m.id = placeholder.message_id
			WHERE placeholder.account_id = ? AND placeholder.mailbox_path = ? AND placeholder.uid_validity = 0 AND placeholder.uid < 0
			  AND COALESCE(m.rfc_message_id, '') = '' AND m.from_email = ? AND m.subject = ? AND m.sent_at = ? AND m.preview = ?
			  AND (placeholder.internal_date IS NULL OR ? IS NULL OR abs(placeholder.internal_date - ?) < 1)
			  AND NOT EXISTS (SELECT 1 FROM mailbox_messages real WHERE real.account_id = placeholder.account_id
			      AND real.mailbox_path = placeholder.mailbox_path AND real.message_id = placeholder.message_id AND real.uid_validity > 0)
			LIMIT 2`,
			commit.AccountID, commit.MailboxPath, message.FromEmail, message.Subject, *message.SentAt, message.Preview, internalDate, internalDate)
		if err != nil {
			return fmt.Errorf("core store: moved placeholder: %w", err)
		}
		var found []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return fmt.Errorf("core store: moved placeholder: %w", err)
			}
			found = append(found, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("core store: moved placeholder: %w", err)
		}
		if len(found) == 1 {
			candidates[index] = found
			claims[found[0]]++
		}
	}
	for index, found := range candidates {
		if claims[found[0]] == 1 {
			commit.Messages[index].ID = found[0]
		}
	}
	return nil
}
