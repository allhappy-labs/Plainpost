package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// A Direct account's older mail (scroll past the window, docs/plans/2026-12-02-scroll-past-window-design.md,
// decision 3). The device sync keeps each mailbox's newest messages (its first sync reads the account's recent limit)
// and leaves the rest below the mailbox's floor (core_sync_cursors.floor, a UID: everything above it the device holds
// whole, and a steady-state pass reads every message it lacks there). Scrolling a list past the end of a windowed
// mailbox reads one page below the floor (the engine's PageOlder, provider.SyncOlder), commits it as ordinary synced
// mail and lowers the floor to below that page; a floor that reaches 0 completes the mailbox's history, so the folder
// is whole. The floor is the horizon in the provider's order; the lists' cut is the oldest send date among the
// folder's held messages above the floor (the floor names no date, and the oldest held message is what the device can
// list in order).
//
// A view (Starred, Muted, a list's Unread only; "Device views page too") pages each windowed mailbox with a UID SEARCH
// below the view's own floor (the engine's PageOlderView). Its page commits messages below the mailbox's floor without
// moving it, so the folder's cut reads only messages above the folder's floor, and the view's cut those above the
// view's effective floor (the lower of the two: folder paging below the view's floor makes the view whole there too).
//
// Beside the cursors, one record per account in core_store_meta (direct_sync.paging.<account>, no schema change),
// per mailbox path and bound to its UIDVALIDITY: the floor the mailbox had before its first older page (the window's
// own floor: the AI classification leaves the mail below it alone, SmartInboxInputs) and the last failed step.

// directPagingKeyPrefix is the core_store_meta key of a Direct account's paging record, before its account ID.
const directPagingKeyPrefix = "direct_sync.paging."

// directFolderPaging is one mailbox's paging state in its generation UIDValidity: WindowFloor is its floor before its
// first older page, a folder's or a view's (0: none read yet), FailedAt when the folder's last step failed (seconds;
// nil after a step that read a page), its views' paging by view (AccountFolder.View), and the server's unseen count
// the last pass read.
type directFolderPaging struct {
	UIDValidity uint32                      `json:"uidValidity"`
	WindowFloor uint32                      `json:"windowFloor,omitempty"`
	// WindowDays is the largest time-based Keep on this device window (days) synced for this mailbox generation
	// (0 when synced under a count-based window). When Keep on this device widens past it, the engine backfills
	// older mail down to the new cutoff.
	WindowDays  int                         `json:"windowDays,omitempty"`
	FailedAt    *float64                    `json:"failedAt,omitempty"`
	Views       map[string]directViewPaging `json:"views,omitempty"`
	// Unseen is the server's unseen count (STATUS UNSEEN) at UnseenAt, when the device last read it, and UnseenLocal
	// the folder's unread messages on the device then: the folder's count is the server's moved by the local change
	// since (server_unread.go).
	Unseen      *uint32 `json:"unseen,omitempty"`
	UnseenLocal int     `json:"unseenLocal,omitempty"`
	UnseenAt    float64 `json:"unseenAt,omitempty"`
}

// directViewPaging is one view's paging in a mailbox: Floor is the UID its next page reads below (0: none read yet,
// the mailbox's own floor), Exhausted that the server has nothing older in the view, FailedAt when its last step
// failed.
type directViewPaging struct {
	Floor     uint32   `json:"floor,omitempty"`
	Exhausted bool     `json:"exhausted,omitempty"`
	FailedAt  *float64 `json:"failedAt,omitempty"`
}

// directPaging is a Direct account's paging record, by mailbox path.
type directPaging struct {
	Folders map[string]directFolderPaging `json:"folders,omitempty"`
}

// DirectOlderFolder is a windowed Direct mailbox with older mail on the server: its path as the cursor names it, the
// cursor (its floor is where the next page reads below), the lists' cut (the oldest send date among the mailbox's
// held live messages, 0 when none has one) and the last failed step.
type DirectOlderFolder struct {
	Path     string
	Cursor   store.MailboxSyncCursor
	Cut      float64
	FailedAt *float64
}

// DirectOlderMailFolder is accountID's mailbox path when the device syncs the account itself (Direct, or a Node-backed
// account in fallback), keeps a window of that mailbox (its first sync finished at a floor above 0 and its history
// isn't complete) and doesn't download its whole history (the historical continuation reads it then); nil otherwise.
// An Inbox path matches in any case.
func (d *DB) DirectOlderMailFolder(ctx context.Context, accountID, path string) (*DirectOlderFolder, error) {
	return directOlderMailFolder(ctx, d.db, &d.directCuts, accountID, path)
}

// directOlderMailFolder is DirectOlderMailFolder over q; memo (nil inside a transaction) keeps the cut between reads.
func directOlderMailFolder(ctx context.Context, q sqlTx, memo *directCutMemo, accountID, path string) (*DirectOlderFolder, error) {
	windowed, err := directWindowedFolder(ctx, q, accountID, path)
	if err != nil || windowed == nil {
		return nil, err
	}
	folder := *windowed
	if folder.Cut, err = directFolderCut(ctx, q, memo, accountID, folder.Path, folder.Cursor.UIDValidity, folder.Cursor.Floor); err != nil {
		return nil, err
	}
	paging, err := readDirectPaging(ctx, q, accountID)
	if err != nil {
		return nil, err
	}
	if state, ok := paging.Folders[folder.Path]; ok && state.UIDValidity == folder.Cursor.UIDValidity {
		folder.FailedAt = state.FailedAt
	}
	return &folder, nil
}

// DirectOlderView is a view of a windowed Direct mailbox with older mail on the server: the mailbox (Path, Cursor), the
// view's cut (the oldest send date among the mailbox's held live messages above Floor) and last failed step, and Floor,
// where its next page reads below: the lower of the mailbox's floor and the view's own.
type DirectOlderView struct {
	DirectOlderFolder
	Floor uint32
}

// DirectOlderMailView is view's state in accountID's mailbox path when the device keeps a window of the mailbox
// (DirectOlderMailFolder) and the view isn't exhausted there; nil otherwise.
func (d *DB) DirectOlderMailView(ctx context.Context, accountID, path, view string) (*DirectOlderView, error) {
	return directOlderMailView(ctx, d.db, &d.directCuts, accountID, path, view)
}

func directOlderMailView(ctx context.Context, q sqlTx, memo *directCutMemo, accountID, path, view string) (*DirectOlderView, error) {
	windowed, err := directWindowedFolder(ctx, q, accountID, path)
	if err != nil || windowed == nil {
		return nil, err
	}
	out := DirectOlderView{DirectOlderFolder: *windowed, Floor: windowed.Cursor.Floor}
	paging, err := readDirectPaging(ctx, q, accountID)
	if err != nil {
		return nil, err
	}
	if state, ok := paging.Folders[windowed.Path]; ok && state.UIDValidity == windowed.Cursor.UIDValidity {
		own := state.Views[view]
		if own.Exhausted {
			return nil, nil
		}
		if own.Floor > 0 && own.Floor < out.Floor {
			out.Floor = own.Floor
		}
		out.FailedAt = own.FailedAt
	}
	if out.Cut, err = directFolderCut(ctx, q, memo, accountID, windowed.Path, windowed.Cursor.UIDValidity, out.Floor); err != nil {
		return nil, err
	}
	return &out, nil
}

// directCutMemo remembers windowed Direct mailboxes' cuts, by account: a list reads its edges on every page (a
// Starred or Muted list every windowed mailbox's), and a cut reads every message the device holds in its mailbox
// (tens of milliseconds for 20,000), while it only moves with a write, and every write that changes a list logs a
// change in its transaction naming the messages it changed (client-runtime B1: a view patches those rows). So an
// account's cuts follow the change log from where they were read: a change of another account leaves them, a change
// naming messages updates them from those messages alone (one of them now held above a floor and older lowers that
// cut; the message a cut is the date of, named, reads that cut again), and anything else (a change naming no message,
// too many ids, a kind that names something else) reads the account's cuts again. directCutsPerAccount bounds the
// cuts an account keeps (a mailbox's floor moves with each page).
type directCutMemo struct {
	mu       sync.Mutex
	accounts map[string]*directAccountCuts
}

// directAccountCuts are an account's remembered cuts, current with every change through seq.
type directAccountCuts struct {
	seq  int64
	cuts map[directCutKey]directCut
}

type directCutKey struct {
	path               string
	uidValidity, floor uint32
}

// directCut is a cut and the message whose send date it is ("" when no held message has one: the cut is 0).
type directCut struct {
	cut    float64
	holder string
}

const (
	// directCutsPerAccount bounds an account's remembered cuts: a mailbox's folder and its views (a few floors each),
	// for each windowed mailbox. An account past it starts over.
	directCutsPerAccount = 64
	// directCutChanges and directCutChangeIDs bound the changes (and the message IDs they name) a memo applies to an
	// account's cuts; past them it reads the cuts again.
	directCutChanges   = 256
	directCutChangeIDs = 512
)

// directFolderCut is the cut of a windowed Direct mailbox generation at floor: the oldest send date among the device's
// live messages there above it (0 when none has one). Below the floor the device holds only what a view paged in.
// With memo (nil inside a transaction), a cut the change log since says nothing about is answered again.
func directFolderCut(ctx context.Context, q sqlTx, memo *directCutMemo, accountID, path string, uidValidity, floor uint32) (float64, error) {
	if memo == nil {
		cut, err := readDirectFolderCut(ctx, q, accountID, path, uidValidity, floor)
		return cut.cut, err
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	// The seq is read before the cut: a write between the two is applied to it again next time, which changes nothing.
	seq, err := maxChangeSeq(ctx, q)
	if err != nil {
		return 0, err
	}
	if memo.accounts == nil {
		memo.accounts = map[string]*directAccountCuts{}
	}
	account := memo.accounts[accountID]
	if account == nil {
		account = &directAccountCuts{seq: seq, cuts: map[directCutKey]directCut{}}
		memo.accounts[accountID] = account
	}
	if account.seq != seq {
		if err := account.follow(ctx, q, accountID, seq); err != nil {
			return 0, err
		}
	}
	key := directCutKey{path: path, uidValidity: uidValidity, floor: floor}
	if known, ok := account.cuts[key]; ok {
		return known.cut, nil
	}
	cut, err := readDirectFolderCut(ctx, q, accountID, path, uidValidity, floor)
	if err != nil {
		return 0, err
	}
	if len(account.cuts) >= directCutsPerAccount {
		clear(account.cuts)
	}
	account.cuts[key] = cut
	return cut.cut, nil
}

// follow applies the account's changes after its seq through seq to its cuts (directCutMemo).
func (a *directAccountCuts) follow(ctx context.Context, q sqlTx, accountID string, seq int64) error {
	from := a.seq
	a.seq = seq
	if len(a.cuts) == 0 {
		return nil
	}
	if seq < from {
		clear(a.cuts) // the change log went back (a store replaced under the memo): nothing to follow
		return nil
	}
	rows, err := q.QueryContext(ctx, `SELECT kind, ids, overflow FROM core_changes WHERE seq > ? AND seq <= ?
        AND (overflow = 1 OR account_ids = '[]' OR EXISTS (SELECT 1 FROM json_each(core_changes.account_ids) WHERE value = ?))
        ORDER BY seq LIMIT ?`, from, seq, accountID, directCutChanges+1)
	if err != nil {
		return fmt.Errorf("core store: direct older mail cut changes: %w", err)
	}
	named := map[string]bool{}
	whole, changes := false, 0
	for rows.Next() {
		var (
			kind, encoded string
			overflow      bool
		)
		if err := rows.Scan(&kind, &encoded, &overflow); err != nil {
			rows.Close()
			return fmt.Errorf("core store: direct older mail cut changes: %w", err)
		}
		changes++
		if operationChangeKinds[kind] {
			continue // logged beside the mailbox entry of the row's message, which names it
		}
		var ids []string
		if overflow || !messageChangeKinds[kind] || json.Unmarshal([]byte(encoded), &ids) != nil || len(ids) == 0 {
			whole = true
			break
		}
		for _, id := range ids {
			named[id] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("core store: direct older mail cut changes: %w", err)
	}
	if whole || changes > directCutChanges || len(named) > directCutChangeIDs {
		clear(a.cuts)
		return nil
	}
	if len(named) == 0 {
		return nil
	}
	for key, known := range a.cuts {
		if known.holder != "" && named[known.holder] {
			delete(a.cuts, key) // the message the cut is the date of changed: read it again
		}
	}
	// The named messages the account holds now, live and dated: each lowers the cuts of its mailbox it is above.
	ids := make([]any, 0, len(named)+1)
	ids = append(ids, accountID)
	for id := range named {
		ids = append(ids, id)
	}
	held, err := q.QueryContext(ctx, `SELECT mm.mailbox_path, mm.uid_validity, mm.uid, m.id, m.sent_at
        FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
        WHERE mm.account_id = ? AND mm.message_id IN (`+placeholders(len(named))+`) AND m.sent_at IS NOT NULL AND `+liveRow("m"), ids...)
	if err != nil {
		return fmt.Errorf("core store: direct older mail cut changes: %w", err)
	}
	defer held.Close()
	for held.Next() {
		var (
			path          string
			validity, uid int64
			id            string
			sent          float64
		)
		if err := held.Scan(&path, &validity, &uid, &id, &sent); err != nil {
			return fmt.Errorf("core store: direct older mail cut changes: %w", err)
		}
		for key, known := range a.cuts {
			if key.path == path && int64(key.uidValidity) == validity && uid > int64(key.floor) && (known.holder == "" || sent < known.cut) {
				a.cuts[key] = directCut{cut: sent, holder: id}
			}
		}
	}
	return held.Err()
}

// readDirectFolderCut reads directFolderCut from the store, with the message whose date it is.
func readDirectFolderCut(ctx context.Context, q sqlTx, accountID, path string, uidValidity, floor uint32) (directCut, error) {
	var cut directCut
	err := q.QueryRowContext(ctx, `SELECT m.id, m.sent_at FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
        WHERE mm.account_id = ? AND mm.mailbox_path = ? AND mm.uid_validity = ? AND mm.uid > ? AND m.sent_at IS NOT NULL
            AND `+liveRow("m")+` ORDER BY m.sent_at, m.id LIMIT 1`,
		accountID, path, int64(uidValidity), int64(floor)).Scan(&cut.holder, &cut.cut)
	if errors.Is(err, sql.ErrNoRows) {
		return directCut{}, nil
	}
	if err != nil {
		return directCut{}, fmt.Errorf("core store: direct older mail cut: %w", err)
	}
	return cut, nil
}

// DirectWindowedFolder is DirectOlderMailFolder without the cut and the failure (Path and Cursor only): what a pass
// reads the server's unseen count for (server_unread.go).
func (d *DB) DirectWindowedFolder(ctx context.Context, accountID, path string) (*DirectOlderFolder, error) {
	return directWindowedFolder(ctx, d.db, accountID, path)
}

// DirectWindowDays returns the largest time-based Keep on this device window (days) already synced for this
// mailbox generation (0 when none was recorded yet).
func (d *DB) DirectWindowDays(ctx context.Context, accountID, path string, uidValidity uint32) (int, error) {
	paging, err := readDirectPaging(ctx, d.db, accountID)
	if err != nil {
		return 0, err
	}
	if state, ok := paging.Folders[path]; ok && state.UIDValidity == uidValidity {
		return state.WindowDays, nil
	}
	return 0, nil
}

// SetDirectWindowDays records that mailbox path in generation uidValidity has been synced down to at least days.
func (d *DB) SetDirectWindowDays(ctx context.Context, accountID, path string, uidValidity uint32, days int) error {
	if days <= 0 {
		return nil
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		return updateDirectPaging(ctx, tx, accountID, path, uidValidity, func(state directFolderPaging) directFolderPaging {
			if days > state.WindowDays {
				state.WindowDays = days
			}
			return state
		})
	})
}

// DirectWindowedAccount describes a device-synced account (Direct, or Node-backed in fallback) that has at least
// one windowed mailbox with undownloaded history on the server (floor > 0, not history_complete, not complete mode).
type DirectWindowedAccount struct {
	AccountID string
	Folders   []DirectOlderFolder
}

// DirectWindowedSearchAccounts returns device-synced accounts in scope that hold partial history on this device
// (at least one windowed mailbox below whose floor older mail sits on the server). Honors both scope.AccountIDs
// and scope.MailboxIDs.
func (d *DB) DirectWindowedSearchAccounts(ctx context.Context, scope SearchScope) ([]DirectWindowedAccount, error) {
	// Resolve any mailbox IDs in scope to (account_id, path) pairs.
	var scopedMailboxes map[string]map[string]bool
	if len(scope.MailboxIDs) > 0 {
		scopedMailboxes = map[string]map[string]bool{}
		args := make([]any, len(scope.MailboxIDs))
		for i, id := range scope.MailboxIDs {
			args[i] = id
		}
		rows, err := d.query(ctx, `SELECT account_id, path FROM mailboxes WHERE id IN (`+placeholders(len(args))+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("core store: direct windowed search mailboxes: %w", err)
		}
		for rows.Next() {
			var accountID, path string
			if err := rows.Scan(&accountID, &path); err != nil {
				rows.Close()
				return nil, fmt.Errorf("core store: direct windowed search mailboxes: %w", err)
			}
			if scopedMailboxes[accountID] == nil {
				scopedMailboxes[accountID] = map[string]bool{}
			}
			if strings.EqualFold(path, "INBOX") {
				scopedMailboxes[accountID]["INBOX"] = true
			} else {
				scopedMailboxes[accountID][path] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("core store: direct windowed search mailboxes: %w", err)
		}
		if len(scopedMailboxes) == 0 {
			return nil, nil
		}
	}
	var allowedAccounts map[string]bool
	if len(scope.AccountIDs) > 0 {
		allowedAccounts = make(map[string]bool, len(scope.AccountIDs))
		for _, id := range scope.AccountIDs {
			allowedAccounts[id] = true
		}
	}
	rows, err := d.query(ctx, `SELECT account_id, mailbox_path FROM core_sync_cursors
        WHERE cursor != '' AND baseline = 0 AND floor > 0 AND history_complete = 0
        ORDER BY account_id, mailbox_path`)
	if err != nil {
		return nil, fmt.Errorf("core store: direct windowed search cursors: %w", err)
	}
	type pair struct{ accountID, path string }
	var candidates []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.accountID, &p.path); err != nil {
			rows.Close()
			return nil, fmt.Errorf("core store: direct windowed search cursors: %w", err)
		}
		if allowedAccounts != nil && !allowedAccounts[p.accountID] {
			continue
		}
		if scopedMailboxes != nil {
			paths := scopedMailboxes[p.accountID]
			key := p.path
			if strings.EqualFold(key, "INBOX") {
				key = "INBOX"
			}
			if paths == nil || !paths[key] {
				continue
			}
		}
		candidates = append(candidates, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: direct windowed search cursors: %w", err)
	}
	var out []DirectWindowedAccount
	byAccount := map[string]int{}
	for _, c := range candidates {
		folder, err := directWindowedFolder(ctx, d.db, c.accountID, c.path)
		if err != nil {
			return nil, err
		}
		if folder == nil {
			continue
		}
		idx, ok := byAccount[c.accountID]
		if !ok {
			idx = len(out)
			byAccount[c.accountID] = idx
			out = append(out, DirectWindowedAccount{AccountID: c.accountID})
		}
		out[idx].Folders = append(out[idx].Folders, *folder)
	}
	return out, nil
}

// MessageIDsForUIDs maps server UIDs in one mailbox generation to their live local message IDs.
func (d *DB) MessageIDsForUIDs(ctx context.Context, accountID, mailboxPath string, uidValidity uint32, uids []uint32) (map[uint32]string, error) {
	out := map[uint32]string{}
	if len(uids) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(uids)+3)
	args = append(args, accountID, mailboxPath, int64(uidValidity))
	for _, uid := range uids {
		args = append(args, int64(uid))
	}
	rows, err := d.query(ctx, `SELECT mm.uid, mm.message_id FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
        WHERE mm.account_id = ? AND mm.mailbox_path = ? AND mm.uid_validity = ? AND mm.uid IN (`+placeholders(len(uids))+`) AND `+liveRow("m"), args...)
	if err != nil {
		return nil, fmt.Errorf("core store: message ids for uids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var uid int64
		var id string
		if err := rows.Scan(&uid, &id); err != nil {
			return nil, fmt.Errorf("core store: message ids for uids: %w", err)
		}
		if uid > 0 {
			out[uint32(uid)] = id
		}
	}
	return out, rows.Err()
}

// directWindowedFolder is DirectOlderMailFolder without the cut and the failure: the mailbox's path and cursor when
// the device keeps a window of it, nil when it holds the mailbox whole (or doesn't sync it).
func directWindowedFolder(ctx context.Context, q sqlTx, accountID, path string) (*DirectOlderFolder, error) {
	source, err := accountDirectSource(ctx, q, accountID)
	if err != nil {
		return nil, fmt.Errorf("core store: direct older mail source: %w", err)
	}
	if !source.Eligible(true) {
		return nil, nil
	}
	var (
		folder          DirectOlderFolder
		validity, floor int64
	)
	err = q.QueryRowContext(ctx, `SELECT mailbox_path, uid_validity, cursor, floor, history_complete, baseline
        FROM core_sync_cursors WHERE account_id = ? AND (mailbox_path = ?
            OR (mailbox_path = 'INBOX' COLLATE NOCASE AND ? = 'INBOX' COLLATE NOCASE))
        ORDER BY mailbox_path = ? DESC LIMIT 1`, accountID, path, path, path).Scan(&folder.Path, &validity,
		&folder.Cursor.Cursor, &floor, &folder.Cursor.HistoryComplete, &folder.Cursor.Baseline)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: direct older mail cursor: %w", err)
	}
	folder.Cursor.UIDValidity, folder.Cursor.Floor = uint32(validity), uint32(floor)
	if folder.Cursor.Cursor == "" || folder.Cursor.Baseline || folder.Cursor.Floor == 0 || folder.Cursor.HistoryComplete {
		return nil, nil
	}
	complete, err := directMailboxComplete(ctx, q, accountID, folder.Path)
	if err != nil || complete {
		return nil, err
	}
	return &folder, nil
}

// directMailboxComplete reports whether the device downloads the mailbox's whole history: the account's Download
// complete history, or the mailbox's own sync mode (the engine's mailboxModes).
func directMailboxComplete(ctx context.Context, q sqlTx, accountID, path string) (bool, error) {
	var complete bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_preferences WHERE account_id = ? AND download_complete_history = 1)
        OR EXISTS(SELECT 1 FROM mailbox_sync_preferences WHERE account_id = ? AND mode = 'complete' AND (mailbox_path = ?
            OR (mailbox_path = 'INBOX' COLLATE NOCASE AND ? = 'INBOX' COLLATE NOCASE)))`,
		accountID, accountID, path, path).Scan(&complete)
	if err != nil {
		return false, fmt.Errorf("core store: direct mailbox sync mode: %w", err)
	}
	return complete, nil
}

// readDirectPaging is accountID's paging record (empty when none is saved or it can't be read).
func readDirectPaging(ctx context.Context, q sqlTx, accountID string) (directPaging, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, directPagingKeyPrefix+accountID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return directPaging{}, nil
	}
	if err != nil {
		return directPaging{}, fmt.Errorf("core store: direct paging: %w", err)
	}
	var value directPaging
	if json.Unmarshal([]byte(raw), &value) != nil {
		return directPaging{}, nil
	}
	return value, nil
}

// updateDirectPaging changes one mailbox's state in accountID's paging record inside tx: update gets the state of the
// mailbox's generation validity (zero when none is saved for it) and answers the one to keep.
func updateDirectPaging(ctx context.Context, tx sqlTx, accountID, path string, validity uint32,
	update func(directFolderPaging) directFolderPaging) error {
	paging, err := readDirectPaging(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if paging.Folders == nil {
		paging.Folders = map[string]directFolderPaging{}
	}
	state := paging.Folders[path]
	if state.UIDValidity != validity {
		state = directFolderPaging{}
	}
	state = update(state)
	state.UIDValidity = validity
	paging.Folders[path] = state
	encoded, err := json.Marshal(paging)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, ?)
        ON CONFLICT(key) DO UPDATE SET value = excluded.value`, directPagingKeyPrefix+accountID, string(encoded))
	return err
}

// commitOlderPage records a committed older page in the mailbox's paging state (CommitSyncPage, inside its
// transaction): the window's floor the first time, and no failure; a view's page records the view's new floor
// (exhausted at 0) instead. The page's unread mail (unreadAdded, the folder's unread messages on the device since
// before the page) was on the server, so the unseen count's local baseline takes it too: the folder's count doesn't
// move (server_unread.go).
func commitOlderPage(ctx context.Context, tx sqlTx, commit store.SyncPageCommit, unreadAdded int) error {
	return updateDirectPaging(ctx, tx, commit.AccountID, commit.MailboxPath, commit.UIDValidity, func(state directFolderPaging) directFolderPaging {
		switch {
		case commit.Older.WidenWindow:
			// Window widening moves the user's chosen window downward: mail in the new window is not user-paged
			// mail, so keep WindowFloor at 0 if never paged or lower it to the new floor.
			if state.WindowFloor > 0 && commit.Cursor.Floor < state.WindowFloor {
				state.WindowFloor = commit.Cursor.Floor
			}
		case state.WindowFloor == 0:
			state.WindowFloor = commit.Older.WindowFloor
		}
		if view := commit.Older.View; view != "" {
			if state.Views == nil {
				state.Views = map[string]directViewPaging{}
			}
			state.Views[view] = directViewPaging{Floor: commit.Older.ViewFloor, Exhausted: commit.Older.ViewFloor == 0}
		} else if !commit.SparseHits {
			state.FailedAt = nil
		}
		if state.Unseen != nil {
			state.UnseenLocal = max(0, state.UnseenLocal+unreadAdded)
		}
		return state
	})
}

// recordDirectOlderMailFailure records a failed step on a windowed Direct mailbox, or on its view (folder.View, the
// mailbox in folder.Path); false when the folder isn't one.
func (d *DB) recordDirectOlderMailFailure(ctx context.Context, folder AccountFolder, at float64) (bool, error) {
	if folder.Path == "" {
		return false, nil // an account view fails on one of its mailboxes
	}
	recorded := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		windowed, err := directWindowedFolder(ctx, tx, folder.AccountID, folder.Path)
		if err != nil || windowed == nil {
			return err
		}
		recorded = true
		return updateDirectPaging(ctx, tx, folder.AccountID, windowed.Path, windowed.Cursor.UIDValidity, func(state directFolderPaging) directFolderPaging {
			if folder.View == "" {
				state.FailedAt = &at
				return state
			}
			if state.Views == nil {
				state.Views = map[string]directViewPaging{}
			}
			view := state.Views[folder.View]
			view.FailedAt = &at
			state.Views[folder.View] = view
			return state
		})
	})
	if err != nil {
		return false, fmt.Errorf("core store: direct older mail failure: %w", err)
	}
	return recorded, nil
}

// directOlderMailEdges is the Direct source of OlderMailEdges: each windowed Direct mailbox, cut at its oldest held
// message above its floor; a view in each windowed mailbox it covers (an account view: every one of the account's) where
// it isn't exhausted, cut at its oldest held message above the view's floor.
func directOlderMailEdges(ctx context.Context, d *DB, folders []AccountFolder) ([]OlderMailEdge, error) {
	var edges []OlderMailEdge
	for _, folder := range folders {
		if folder.View == "" {
			windowed, err := d.DirectOlderMailFolder(ctx, folder.AccountID, folder.Path)
			if err != nil {
				return nil, err
			}
			if windowed != nil {
				edges = append(edges, OlderMailEdge{AccountFolder: folder, Cut: windowed.Cut, FailedAt: windowed.FailedAt})
			}
			continue
		}
		paths := []string{folder.Path}
		if folder.Path == "" {
			var err error
			if paths, err = d.directSyncedMailboxes(ctx, folder.AccountID); err != nil {
				return nil, err
			}
		}
		for _, path := range paths {
			view, err := d.DirectOlderMailView(ctx, folder.AccountID, path, folder.View)
			if err != nil {
				return nil, err
			}
			if view == nil {
				continue
			}
			edge := OlderMailEdge{AccountFolder: folder, Cut: view.Cut, FailedAt: view.FailedAt}
			if folder.Path == "" {
				edge.Path = view.Path
			}
			edges = append(edges, edge)
		}
	}
	return edges, nil
}

// directSyncedMailboxes are the mailboxes the device sync keeps a cursor for in accountID (none for an account it
// doesn't sync), sorted.
func (d *DB) directSyncedMailboxes(ctx context.Context, accountID string) ([]string, error) {
	source, err := accountDirectSource(ctx, d.db, accountID)
	if err != nil {
		return nil, fmt.Errorf("core store: direct older mail source: %w", err)
	}
	if !source.Eligible(true) {
		return nil, nil
	}
	rows, err := d.query(ctx, `SELECT mailbox_path FROM core_sync_cursors WHERE account_id = ? ORDER BY mailbox_path`, accountID)
	if err != nil {
		return nil, fmt.Errorf("core store: direct synced mailboxes: %w", err)
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, fmt.Errorf("core store: direct synced mailboxes: %w", err)
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}

// directPagedFolder is a Direct mailbox generation that paged older mail in below its window's floor.
type directPagedFolder struct {
	AccountID, Path string
	UIDValidity     uint32
	WindowFloor     uint32
}

// directPagedFolders are the Direct mailboxes whose older mail the user paged in, in their current generation and
// while the device doesn't download their whole history: the copies at or below WindowFloor are mail the user went
// looking for, which the AI classification leaves alone (SmartInboxInputs; the design's last risk).
func (d *DB) directPagedFolders(ctx context.Context) ([]directPagedFolder, error) {
	rows, err := d.query(ctx, `SELECT key, value FROM core_store_meta WHERE key LIKE ? ESCAPE '\' ORDER BY key`,
		strings.ReplaceAll(directPagingKeyPrefix, "_", `\_`)+"%")
	if err != nil {
		return nil, fmt.Errorf("core store: direct paged folders: %w", err)
	}
	type record struct {
		account string
		paging  directPaging
	}
	var records []record
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		var value directPaging
		if json.Unmarshal([]byte(raw), &value) == nil {
			records = append(records, record{account: strings.TrimPrefix(key, directPagingKeyPrefix), paging: value})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []directPagedFolder
	for _, r := range records {
		for path, state := range r.paging.Folders {
			if state.WindowFloor == 0 {
				continue
			}
			var validity int64
			err := d.queryRow(ctx, `SELECT uid_validity FROM core_sync_cursors WHERE account_id = ? AND mailbox_path = ?`,
				r.account, path).Scan(&validity)
			if errors.Is(err, sql.ErrNoRows) || err == nil && uint32(validity) != state.UIDValidity {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("core store: direct paged folders: %w", err)
			}
			complete, err := directMailboxComplete(ctx, d.db, r.account, path)
			if err != nil {
				return nil, err
			}
			if !complete {
				out = append(out, directPagedFolder{AccountID: r.account, Path: path, UIDValidity: state.UIDValidity, WindowFloor: state.WindowFloor})
			}
		}
	}
	return out, nil
}

// directPagedCopies is a condition on a mailbox_messages row alias that holds when it is a paged copy of one of
// folders (below its window's floor), and its arguments.
func directPagedCopies(alias string, folders []directPagedFolder) (string, []any) {
	terms := make([]string, 0, len(folders))
	var args []any
	for _, f := range folders {
		terms = append(terms, fmt.Sprintf(`(%[1]s.account_id = ? AND %[1]s.mailbox_path = ? AND %[1]s.uid_validity = ? AND %[1]s.uid <= ?)`, alias))
		args = append(args, f.AccountID, f.Path, int64(f.UIDValidity), int64(f.WindowFloor))
	}
	return "(" + strings.Join(terms, " OR ") + ")", args
}
