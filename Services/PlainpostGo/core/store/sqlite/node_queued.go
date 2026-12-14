package sqlite

import (
	"database/sql"
	"fmt"
	"strings"
)

// The queued-change ops (FamilyQueued): ports of the writes in SQLiteMailStore+QueuedMailChanges.swift.
//
// A Sync Node account's Done, Trash, Move, Spam or star shows on the device the moment it is journaled, not when
// its Node answers. The change is written through the confirmed-change hold (recordConfirmedChange, route node),
// so stale Node reads never undo it and a read that reflects it ends the hold. `mail_queued_changes` keeps, per
// operation, the provider copies it took out of place (with their flags) and the star the message had, so a
// change that ends without taking effect puts exactly those back (WithdrawQueuedMailChange), and a direct
// fallback dispatch can act on the real copies (RestoreQueuedMailChangeForDirect).

func init() {
	RegisterOp(FamilyQueued, "ShowQueuedMailChange", Op(showQueuedMailChangeOp))
	RegisterOp(FamilyQueued, "SettleQueuedMailChange", Op(settleQueuedMailChangeOp))
	RegisterOp(FamilyQueued, "WithdrawQueuedMailChange", Op(withdrawQueuedMailChangeOp))
	RegisterOp(FamilyQueued, "RestoreQueuedMailChangeForDirect", Op(restoreQueuedMailChangeForDirectOp))
	RegisterOp(FamilyQueued, "ReconcileQueuedMailChanges", Op(reconcileQueuedMailChangesOp))
}

// ShowQueuedMailChangeOp is SQLiteMailStore.showQueuedMailChange: shows journaled operation operationID now.
// Nothing for a kind that isn't a placement or star, for a message that's gone, or for an operation already
// shown. The Swift parameter `kind` is `intentKind` here (`kind` is the op's tag).
type ShowQueuedMailChangeOp struct {
	OperationID string  `json:"operationID"`
	Kind        string  `json:"intentKind"`
	MessageID   string  `json:"messageID"`
	Folder      *string `json:"folder,omitempty"`
	Now         float64 `json:"now"`
}

// ShowQueuedMailChangeResult says whether it showed.
type ShowQueuedMailChangeResult struct {
	Kind  string `json:"kind"`
	Shown bool   `json:"shown"`
}

func showQueuedMailChangeOp(o *OpTx, in ShowQueuedMailChangeOp) (any, error) {
	if err := checkIntentKind(in.Kind); err != nil {
		return nil, err
	}
	result := ShowQueuedMailChangeResult{Kind: "ShowQueuedMailChangeResult"}
	if !confirmedChangeKinds[in.Kind] {
		return result, nil
	}
	var exists int
	err := o.QueryRow("SELECT 1 FROM mail_queued_changes WHERE operation_id = ?", in.OperationID).Scan(&exists)
	if err == nil {
		return result, nil
	}
	if err != sql.ErrNoRows {
		return nil, err
	}
	before, err := queuedMembershipRows(o, in.MessageID)
	if err != nil {
		return nil, err
	}
	wasFlagged := false
	beforeKeys := make([]StableMessageKey, len(before))
	for index, membership := range before {
		beforeKeys[index] = membership.Key
		if isFlagged(membership.Flags) {
			wasFlagged = true
		}
	}
	recorded, err := recordConfirmedChange(o, in.OperationID, in.Kind, in.MessageID, in.Folder, routeNode, beforeKeys, in.Now, nil)
	if err != nil || !recorded {
		return result, err
	}
	after, err := mailboxKeys(o, in.MessageID)
	if err != nil {
		return nil, err
	}
	removed := []queuedMembership{}
	for _, membership := range before {
		if membership.Key.UIDValidity > 0 && !containsKey(after, membership.Key) {
			removed = append(removed, membership)
		}
	}
	if _, err := o.Exec(`
		INSERT INTO mail_queued_changes (operation_id, message_id, kind, removed_keys, was_flagged, shown_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		in.OperationID, in.MessageID, in.Kind, encodeQueuedRows(removed), wasFlagged, in.Now); err != nil {
		return nil, err
	}
	o.Changed(ChangeMailbox, in.MessageID)
	result.Shown = true
	return result, nil
}

// SettleQueuedMailChangeOp is SQLiteMailStore.settleQueuedMailChange: the operation took effect (confirmed), so
// its hold now lives on as a confirmed change.
type SettleQueuedMailChangeOp struct {
	OperationID string `json:"operationID"`
}

func settleQueuedMailChangeOp(o *OpTx, in SettleQueuedMailChangeOp) (any, error) {
	if err := settleQueuedMailChange(o, in.OperationID); err != nil {
		return nil, err
	}
	return queuedKindResult{Kind: "SettleQueuedMailChangeResult"}, nil
}

func settleQueuedMailChange(o *OpTx, operationID string) error {
	_, err := o.Exec("DELETE FROM mail_queued_changes WHERE operation_id = ?", operationID)
	return err
}

// WithdrawQueuedMailChangeOp is SQLiteMailStore.withdrawQueuedMailChange: the operation ended without taking
// effect (refused, failed, unconfirmed). The copies it took out come back and the star goes back to what it was,
// unless a newer change of the same sort (a placement, or a star) to the message is still on its way or took
// effect, which is kept. The mirror reads the message again at once either way (audit_retry_at = now), so the
// Node's state leads.
type WithdrawQueuedMailChangeOp struct {
	OperationID string  `json:"operationID"`
	Now         float64 `json:"now"`
}

// WithdrawQueuedMailChangeResult says whether anything was put back.
type WithdrawQueuedMailChangeResult struct {
	Kind      string `json:"kind"`
	Withdrawn bool   `json:"withdrawn"`
}

func withdrawQueuedMailChangeOp(o *OpTx, in WithdrawQueuedMailChangeOp) (any, error) {
	withdrawn, err := withdrawQueuedMailChange(o, in.OperationID, in.Now)
	if err != nil {
		return nil, err
	}
	return WithdrawQueuedMailChangeResult{Kind: "WithdrawQueuedMailChangeResult", Withdrawn: withdrawn}, nil
}

func withdrawQueuedMailChange(o *OpTx, operationID string, now float64) (bool, error) {
	queued, err := takeQueuedChange(o, operationID)
	if err != nil || queued == nil {
		return false, err
	}
	restored, err := putBack(o, *queued, true)
	if err != nil {
		return false, err
	}
	if _, err := o.Exec(`
		UPDATE node_mirror_message_links SET audit_retry_at = MIN(COALESCE(audit_retry_at, ?), ?)
		WHERE message_id = ?`, now, now, queued.MessageID); err != nil {
		return false, err
	}
	if restored {
		o.Changed(ChangeMailbox, queued.MessageID)
	}
	return restored, nil
}

// RestoreQueuedMailChangeForDirectOp is SQLiteMailStore.restoreQueuedMailChangeForDirect: a shown operation
// about to go straight to the provider (an account in fallback). The provider copies it took out are put back, so
// the direct route acts on them rather than on the local placeholder; the direct result then shows as any
// confirmed direct change. A deferral shows it again (ShowQueuedMailChange). Swift posts no change signal here;
// the op logs the mailbox when it put copies back, since the list shows them.
type RestoreQueuedMailChangeForDirectOp struct {
	OperationID string `json:"operationID"`
}

// RestoreQueuedMailChangeForDirectResult says whether it put anything back.
type RestoreQueuedMailChangeForDirectResult struct {
	Kind     string `json:"kind"`
	Restored bool   `json:"restored"`
}

func restoreQueuedMailChangeForDirectOp(o *OpTx, in RestoreQueuedMailChangeForDirectOp) (any, error) {
	result := RestoreQueuedMailChangeForDirectResult{Kind: "RestoreQueuedMailChangeForDirectResult"}
	queued, err := takeQueuedChange(o, in.OperationID)
	if err != nil {
		return nil, err
	}
	if queued == nil || !placementKinds[queued.Kind] {
		return result, nil
	}
	restored, err := putBack(o, *queued, false)
	if err != nil {
		return nil, err
	}
	if restored {
		o.Changed(ChangeMailbox, queued.MessageID)
	}
	result.Restored = restored
	return result, nil
}

// ReconcileQueuedMailChangesOp is SQLiteMailStore.reconcileQueuedMailChanges: operations shown early whose journal
// row has ended since (a pass that marked rows unconfirmed, a restart). Confirmed ones settle, the rest are
// withdrawn; a row whose journal entry is gone settles. Swift reads the rows and then writes each in its own
// transaction; here the read and the writes share the op's transaction.
type ReconcileQueuedMailChangesOp struct {
	Now float64 `json:"now"`
}

// ReconcileQueuedMailChangesResult is how many were withdrawn.
type ReconcileQueuedMailChangesResult struct {
	Kind      string `json:"kind"`
	Withdrawn int    `json:"withdrawn"`
}

func reconcileQueuedMailChangesOp(o *OpTx, in ReconcileQueuedMailChangesOp) (any, error) {
	rows, err := o.Query(`
		SELECT q.operation_id, j.state FROM mail_queued_changes q
		LEFT JOIN mail_intent_journal j ON j.operation_id = q.operation_id
		WHERE j.state IS NULL OR j.state IN ('confirmed', 'failed', 'unconfirmed', 'unconfirmed_after_removal')`)
	if err != nil {
		return nil, err
	}
	type ended struct {
		operationID string
		state       sql.NullString
	}
	var list []ended
	for rows.Next() {
		var row ended
		if err := rows.Scan(&row.operationID, &row.state); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	withdrawn := 0
	for _, row := range list {
		if !row.state.Valid || row.state.String == "confirmed" {
			if err := settleQueuedMailChange(o, row.operationID); err != nil {
				return nil, err
			}
			continue
		}
		restored, err := withdrawQueuedMailChange(o, row.operationID, in.Now)
		if err != nil {
			return nil, err
		}
		if restored {
			withdrawn++
		}
	}
	return ReconcileQueuedMailChangesResult{Kind: "ReconcileQueuedMailChangesResult", Withdrawn: withdrawn}, nil
}

// queuedMembership is one provider copy and its flags (Swift's QueuedMembership).
type queuedMembership struct {
	Key   StableMessageKey
	Flags string
}

// queuedChange is one row of mail_queued_changes (Swift's QueuedChange).
type queuedChange struct {
	OperationID string
	MessageID   string
	Kind        string
	Removed     []queuedMembership
	WasFlagged  bool
}

// queuedMembershipRows is Swift's queuedMembershipRows: the message's copies with their flags, by path,
// UIDVALIDITY and UID.
func queuedMembershipRows(o *OpTx, messageID string) ([]queuedMembership, error) {
	rows, err := o.Query(`
		SELECT account_id, mailbox_path, uid_validity, uid, flags FROM mailbox_messages
		WHERE message_id = ? ORDER BY mailbox_path, uid_validity, uid`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []queuedMembership
	for rows.Next() {
		var membership queuedMembership
		var flags sql.NullString
		if err := rows.Scan(&membership.Key.AccountID, &membership.Key.MailboxPath, &membership.Key.UIDValidity,
			&membership.Key.UID, &flags); err != nil {
			return nil, err
		}
		membership.Flags = flags.String
		list = append(list, membership)
	}
	return list, rows.Err()
}

// isFlagged is Swift's isFlagged.
func isFlagged(flags string) bool { return strings.Contains(strings.ToLower(flags), "flagged") }

// takeQueuedChange is Swift's takeQueuedChange: reads and deletes the operation's row. A row whose kind isn't a
// mail intent kind is left alone.
func takeQueuedChange(o *OpTx, operationID string) (*queuedChange, error) {
	var (
		messageID, kind, removedKeys string
		wasFlagged                   bool
	)
	err := o.QueryRow("SELECT message_id, kind, removed_keys, was_flagged FROM mail_queued_changes WHERE operation_id = ?",
		operationID).Scan(&messageID, &kind, &removedKeys, &wasFlagged)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !mailIntentKinds[kind] {
		return nil, nil
	}
	if _, err := o.Exec("DELETE FROM mail_queued_changes WHERE operation_id = ?", operationID); err != nil {
		return nil, err
	}
	var account sql.NullString
	if err := o.QueryRow("SELECT account_id FROM messages WHERE id = ?", messageID).Scan(&account); err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	return &queuedChange{
		OperationID: operationID, MessageID: messageID, Kind: kind,
		Removed: decodeQueuedRows(removedKeys, account.String), WasFlagged: wasFlagged,
	}, nil
}

// putBack is Swift's putBack: puts the operation's placement or star back. keepingNewer: a newer change of the
// same sort still on its way, or that took effect, keeps its own state (and is handed what this one took out).
func putBack(o *OpTx, queued queuedChange, keepingNewer bool) (bool, error) {
	isPlacement := placementKinds[queued.Kind]
	if keepingNewer {
		newer, err := hasNewerChange(o, queued, isPlacement)
		if err != nil {
			return false, err
		}
		if newer {
			// The newer change stands. If it is still on its way and ends without effect too, what this one took
			// out comes back with it.
			return false, handOver(o, queued, isPlacement)
		}
	}
	change, err := loadConfirmedChange(o, queued.MessageID)
	if err != nil || change == nil {
		// Nothing held any more: the Node already shows a later state, which the audit read brings.
		return false, err
	}
	restored := false
	if isPlacement {
		present, err := mailboxKeys(o, queued.MessageID)
		if err != nil {
			return false, err
		}
		var missing []queuedMembership
		for _, membership := range queued.Removed {
			if !containsKey(present, membership.Key) {
				missing = append(missing, membership)
			}
		}
		if len(missing) > 0 {
			// The local placeholders the change made (UIDVALIDITY 0) go; the real copies return.
			if _, err := o.Exec("DELETE FROM mailbox_messages WHERE message_id = ? AND uid_validity = 0", queued.MessageID); err != nil {
				return false, err
			}
			for _, membership := range missing {
				if _, err := o.Exec(`
					INSERT OR IGNORE INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags)
					VALUES (?, ?, ?, ?, ?, ?)`,
					membership.Key.AccountID, membership.Key.MailboxPath, membership.Key.UIDValidity, membership.Key.UID,
					queued.MessageID, membership.Flags); err != nil {
					return false, err
				}
			}
			// The message's own folder follows its copies, INBOX first, as the mirror sets it.
			keys, err := mailboxKeys(o, queued.MessageID)
			if err != nil {
				return false, err
			}
			memberships := make([]MirroredMembership, len(keys))
			for index, key := range keys {
				memberships[index] = MirroredMembership{Key: key, Flags: []string{}}
			}
			var path any
			if ordered := inboxFirstMemberships(memberships); len(ordered) > 0 {
				path = ordered[0].Key.MailboxPath
			}
			if _, err := o.Exec("UPDATE messages SET is_deleted = 0, mailbox_path = COALESCE(?, mailbox_path) WHERE id = ?",
				path, queued.MessageID); err != nil {
				return false, err
			}
			restored = true
		}
		returned := map[StableMessageKey]bool{}
		for _, membership := range queued.Removed {
			returned[membership.Key] = true
		}
		var held []StableMessageKey
		for _, key := range change.RemovedKeys {
			if !returned[key] {
				held = append(held, key)
			}
		}
		if len(held) == 0 {
			change.clearPlacement()
		} else {
			change.HasRemoved, change.RemovedKeys = true, held
		}
	} else if change.Flagged != nil && *change.Flagged == (queued.Kind == intentFlag) {
		if err := setFlagged(o, queued.MessageID, queued.WasFlagged); err != nil {
			return false, err
		}
		change.Flagged = nil
		restored = true
	}
	if err := saveConfirmedChange(o, *change); err != nil {
		return false, err
	}
	if err := projectSearchRefresh(o, queued.MessageID); err != nil {
		return false, err
	}
	return restored, nil
}

func sameSortKinds(placement bool) string {
	if placement {
		return "'archive','delete','move'"
	}
	return "'flag','unflag'"
}

// hasNewerChange is Swift's hasNewerChange: a change of the same sort to the message journaled after this one,
// not ended without effect.
func hasNewerChange(o *OpTx, queued queuedChange, placement bool) (bool, error) {
	var createdAt float64
	err := o.QueryRow("SELECT created_at FROM mail_intent_journal WHERE operation_id = ?", queued.OperationID).Scan(&createdAt)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var exists bool
	err = o.QueryRow(fmt.Sprintf(`
		SELECT EXISTS(
			SELECT 1 FROM mail_intent_journal
			WHERE message_id = ? AND operation_id != ? AND created_at > ?
			  AND kind IN (%s)
			  AND state NOT IN ('failed', 'unconfirmed', 'unconfirmed_after_removal')
		)`, sameSortKinds(placement)), queued.MessageID, queued.OperationID, createdAt).Scan(&exists)
	return exists, err
}

// handOver is Swift's handOver: gives the copies queued took out, and the star the message had before it, to the
// newest change of the same sort still shown early, so that one puts them back if it ends without effect as well.
func handOver(o *OpTx, queued queuedChange, placement bool) error {
	var createdAt float64
	err := o.QueryRow("SELECT created_at FROM mail_intent_journal WHERE operation_id = ?", queued.OperationID).Scan(&createdAt)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var operationID, removedKeys string
	err = o.QueryRow(fmt.Sprintf(`
		SELECT q.operation_id, q.removed_keys FROM mail_queued_changes q
		JOIN mail_intent_journal j ON j.operation_id = q.operation_id
		WHERE q.message_id = ? AND q.kind IN (%s) AND j.created_at > ?
		ORDER BY j.created_at DESC LIMIT 1`, sameSortKinds(placement)), queued.MessageID, createdAt).Scan(&operationID, &removedKeys)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if !placement {
		_, err = o.Exec("UPDATE mail_queued_changes SET was_flagged = ? WHERE operation_id = ?", queued.WasFlagged, operationID)
		return err
	}
	accountID := ""
	if len(queued.Removed) > 0 {
		accountID = queued.Removed[0].Key.AccountID
	}
	merged := decodeQueuedRows(removedKeys, accountID)
	for _, membership := range queued.Removed {
		present := false
		for _, existing := range merged {
			if existing.Key == membership.Key {
				present = true
				break
			}
		}
		if !present {
			merged = append(merged, membership)
		}
	}
	_, err = o.Exec("UPDATE mail_queued_changes SET removed_keys = ? WHERE operation_id = ?", encodeQueuedRows(merged), operationID)
	return err
}

// encodeQueuedRows is Swift's encodeQueuedRows: `[[path,uidValidity,uid,flags],…]` in the rows' order, in
// JSONSerialization's text.
func encodeQueuedRows(rows []queuedMembership) string {
	var out strings.Builder
	out.WriteByte('[')
	for index, row := range rows {
		if index > 0 {
			out.WriteByte(',')
		}
		fmt.Fprintf(&out, "[%s,%d,%d,%s]", foundationJSONString(row.Key.MailboxPath), row.Key.UIDValidity, row.Key.UID,
			foundationJSONString(row.Flags))
	}
	out.WriteByte(']')
	return out.String()
}

// decodeQueuedRows is Swift's decodeQueuedRows: rows that aren't [string, int, int, string] are skipped.
func decodeQueuedRows(text, accountID string) []queuedMembership {
	rows, ok := decodeJSONRows(text)
	if !ok {
		return []queuedMembership{}
	}
	list := make([]queuedMembership, 0, len(rows))
	for _, row := range rows {
		if len(row) != 4 {
			continue
		}
		path, ok1 := row[0].(string)
		validity, ok2 := jsonInt(row[1])
		uid, ok3 := jsonInt(row[2])
		flags, ok4 := row[3].(string)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			continue
		}
		list = append(list, queuedMembership{
			Key:   StableMessageKey{AccountID: accountID, MailboxPath: path, UIDValidity: validity, UID: uid},
			Flags: flags,
		})
	}
	return list
}
