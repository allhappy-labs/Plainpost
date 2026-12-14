package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Direct sync holds (client-runtime design §2.2 item 5, slice A3; Protocol/direct-sync-holds-v1): a Direct IMAP pass
// honours the changes held for the account the way the Node mirror does (node_confirmed.go), so the first sync after
// an offline archive doesn't bring the row back.
//
// What is held is what mail_confirmed_changes and mail_queued_changes already record for a shown or confirmed change:
//   - a coordinate (path, UIDVALIDITY, UID) the change took out (removed_keys). A page of that mailbox generation that
//     still lists it leaves it out: the upsert isn't written and its flags aren't applied. The page that reports it
//     expunged ends that coordinate's hold, and so does the mailbox's next generation (a changed UIDVALIDITY: the
//     coordinate can never be listed again). MembershipUIDs reports held UIDs as stored, so a reconcile neither
//     reads one again as missing nor fails to report it gone.
//   - while the change is unsettled (its mail_queued_changes row is there), the message itself in each mailbox it was
//     taken out of, whatever its coordinate: a mailbox whose UIDVALIDITY changed before the change left lists it under
//     a new UID, which stays out too until the change settles or is withdrawn.
//   - a star (flagged): a page's flags for any copy of the message show the held star; a page whose flags agree ends
//     the hold, as the mirror's read that shows it does.
//
// Gmail archives by dropping \Inbox: the change took out only the INBOX copy, so only that coordinate is held and the
// All Mail copy keeps syncing. A local placeholder (UIDVALIDITY 0) the change left in its destination survives that
// mailbox's generation change and goes when the provider's copy arrives (writeMessage).

// directHolds are one page's holds: its mailbox generation's held coordinates and the messages an unsettled change
// took out of the mailbox. It reads and writes in the page's transaction.
type directHolds struct {
	o        *OpTx
	account  string
	path     string
	validity int64
	// coordinates are the held UIDs of this mailbox generation, with the message each was taken from.
	coordinates map[int64]string
	// unsettled are the messages an unsettled change took out of this mailbox.
	unsettled map[string]bool
	// flagged are the account's messages with a held star.
	flagged map[string]bool
}

// holdTx is the OpTx the hold code runs on inside a page's or a generation's transaction.
func holdTx(ctx context.Context, tx *sql.Tx, now float64) *OpTx {
	return &OpTx{Ctx: ctx, Tx: tx, Now: func() time.Time { return secondsTime(now) }}
}

func samePath(a, b string) bool {
	if isInboxPath(a) || isInboxPath(b) {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// loadDirectHolds reads the holds of the account's mailbox generation (path, validity).
func loadDirectHolds(o *OpTx, account, path string, validity uint32) (*directHolds, error) {
	h := &directHolds{o: o, account: account, path: path, validity: int64(validity), coordinates: map[int64]string{}, unsettled: map[string]bool{},
		flagged: map[string]bool{}}
	held, err := heldCoordinates(o, account)
	if err != nil {
		return nil, err
	}
	for _, c := range held {
		if samePath(c.key.MailboxPath, path) && c.key.UIDValidity == h.validity && c.key.UID > 0 {
			h.coordinates[c.key.UID] = c.messageID
		}
	}
	stars, err := o.Query(`SELECT message_id FROM mail_confirmed_changes WHERE account_id = ? AND flagged IS NOT NULL`, account)
	if err != nil {
		return nil, fmt.Errorf("core store: direct holds: %w", err)
	}
	ids, err := scanStrings(stars)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		h.flagged[id] = true
	}
	rows, err := o.Query(`
		SELECT q.message_id, q.removed_keys FROM mail_queued_changes q
		JOIN messages m ON m.id = q.message_id
		WHERE m.account_id = ?`, account)
	if err != nil {
		return nil, fmt.Errorf("core store: direct holds: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var messageID, removed string
		if err := rows.Scan(&messageID, &removed); err != nil {
			return nil, err
		}
		for _, membership := range decodeQueuedRows(removed, account) {
			if samePath(membership.Key.MailboxPath, path) {
				h.unsettled[messageID] = true
			}
		}
	}
	return h, rows.Err()
}

type heldCoordinate struct {
	messageID string
	key       StableMessageKey
}

// heldCoordinates are the account's held placement coordinates (every confirmed or shown change's removed_keys that
// are still held: a placement past its expires_at isn't).
func heldCoordinates(o *OpTx, account string) ([]heldCoordinate, error) {
	rows, err := o.Query(`
		SELECT message_id, removed_keys, expires_at FROM mail_confirmed_changes
		WHERE account_id = ? AND removed_keys IS NOT NULL`, account)
	if err != nil {
		return nil, fmt.Errorf("core store: held coordinates: %w", err)
	}
	defer rows.Close()
	now := o.Seconds()
	var out []heldCoordinate
	for rows.Next() {
		var messageID, removed string
		var expires sql.NullFloat64
		if err := rows.Scan(&messageID, &removed, &expires); err != nil {
			return nil, err
		}
		if expires.Valid && expires.Float64 <= now {
			continue
		}
		for _, key := range decodeConfirmedKeys(removed, account) {
			out = append(out, heldCoordinate{messageID: messageID, key: key})
		}
	}
	return out, rows.Err()
}

// holdsUpsert: the page lists a held coordinate, or a message an unsettled change took out of this mailbox.
func (h *directHolds) holdsUpsert(messageID string, uid uint32) bool {
	if _, held := h.coordinates[int64(uid)]; held {
		return true
	}
	return h.unsettled[messageID]
}

// holdsUID: the page's flags for uid are left out (a held coordinate has no membership row to apply them to).
func (h *directHolds) holdsUID(uid uint32) bool {
	_, held := h.coordinates[int64(uid)]
	return held
}

// removed ends the hold of a coordinate the page reports expunged.
func (h *directHolds) removed(uid uint32) error {
	messageID, held := h.coordinates[int64(uid)]
	if !held {
		return nil
	}
	delete(h.coordinates, int64(uid))
	key := StableMessageKey{AccountID: h.account, MailboxPath: h.path, UIDValidity: h.validity, UID: int64(uid)}
	return endHeldCoordinates(h.o, messageID, func(k StableMessageKey) bool {
		return samePath(k.MailboxPath, key.MailboxPath) && k.UIDValidity == key.UIDValidity && k.UID == key.UID
	})
}

// endHeldCoordinates drops the coordinates gone answers true for from the message's held change; a change left
// with no coordinate stops holding its placement.
func endHeldCoordinates(o *OpTx, messageID string, gone func(StableMessageKey) bool) error {
	change, err := loadConfirmedChange(o, messageID)
	if err != nil || change == nil || !change.HasRemoved {
		return err
	}
	kept := make([]StableMessageKey, 0, len(change.RemovedKeys))
	for _, key := range change.RemovedKeys {
		if !gone(key) {
			kept = append(kept, key)
		}
	}
	if len(kept) == len(change.RemovedKeys) {
		return nil
	}
	if len(kept) == 0 {
		change.clearPlacement()
	} else {
		change.RemovedKeys = kept
	}
	return saveConfirmedChange(o, *change)
}

// endHoldsOfOtherGenerations ends the held coordinates of the account's mailbox path in any generation but
// validity: a mailbox whose UIDVALIDITY changed never lists them again.
func endHoldsOfOtherGenerations(o *OpTx, account, path string, validity uint32) error {
	if validity == 0 {
		// No observed generation: nothing says the held one is gone.
		return nil
	}
	held, err := heldCoordinates(o, account)
	if err != nil {
		return err
	}
	stale := map[string]bool{}
	for _, c := range held {
		if samePath(c.key.MailboxPath, path) && c.key.UIDValidity != int64(validity) {
			stale[c.messageID] = true
		}
	}
	for messageID := range stale {
		if err := endHeldCoordinates(o, messageID, func(k StableMessageKey) bool {
			return samePath(k.MailboxPath, path) && k.UIDValidity != int64(validity)
		}); err != nil {
			return err
		}
	}
	return nil
}

// flags applies the message's held star to a page's normalized flags for one of its copies: a page that agrees ends
// the hold; one that doesn't shows the held star instead of its own.
func (h *directHolds) flags(messageID string, normalized map[string]bool) error {
	if !h.flagged[messageID] {
		return nil
	}
	ended, err := heldFlag(h.o, messageID, normalized)
	if ended {
		delete(h.flagged, messageID)
	}
	return err
}

func heldFlag(o *OpTx, messageID string, normalized map[string]bool) (ended bool, err error) {
	change, err := loadConfirmedChange(o, messageID)
	if err != nil {
		return false, err
	}
	if change == nil || change.Flagged == nil {
		return true, nil
	}
	flagged := *change.Flagged
	if normalized[`\flagged`] == flagged {
		change.Flagged = nil
		return true, saveConfirmedChange(o, *change)
	}
	if flagged {
		normalized[`\flagged`] = true
	} else {
		delete(normalized, `\flagged`)
	}
	return false, nil
}

// heldUIDs are the held UIDs of the account's mailbox generation, for MembershipUIDs.
func heldUIDs(ctx context.Context, db *sql.DB, account, path string, validity uint32) ([]int64, error) {
	var out []int64
	err := func() error {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		held, err := heldCoordinates(holdTx(ctx, tx, nowSeconds()), account)
		if err != nil {
			return err
		}
		for _, c := range held {
			if samePath(c.key.MailboxPath, path) && c.key.UIDValidity == int64(validity) && c.key.UID > 0 {
				out = append(out, c.key.UID)
			}
		}
		return nil
	}()
	return out, err
}
