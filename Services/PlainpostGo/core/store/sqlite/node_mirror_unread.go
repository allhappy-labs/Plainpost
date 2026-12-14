package sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"

	"github.com/rivo/uniseg"
)

// The Node's unread counts of a mirrored account (FamilyMirror): ports of saveNodeMirrorUnreadCounts and
// clearNodeMirrorUnreadCounts in SQLiteMailStore+NodeMirrorUnreadCounts.swift. A device that mirrors only an
// account's recent mail stores the Node's count of each folder, shown moved by the local change since it was
// read. Swift posts no signal (the mirror posts one when what the folders show changed); the ops log
// ChangeMailbox when they return true.

func init() {
	RegisterOp(FamilyMirror, "SaveNodeMirrorUnreadCounts", Op(saveNodeMirrorUnreadCounts))
	RegisterOp(FamilyMirror, "ClearNodeMirrorUnreadCounts", Op(clearNodeMirrorUnreadCounts))
}

// NodeMirrorUnreadCount is Swift's NodeMirrorUnreadCount: the Sync Node's unread count of one folder, and for the
// inbox its unread conversations when the Node counts them (nil from an older Node).
type NodeMirrorUnreadCount struct {
	MailboxPath   string `json:"mailboxPath"`
	Unread        int    `json:"unread"`
	Inbox         bool   `json:"inbox"`
	Conversations *int   `json:"conversations,omitempty"`
}

// SaveNodeMirrorUnreadCountsOp is saveNodeMirrorUnreadCounts(_:scope:readAt:).
type SaveNodeMirrorUnreadCountsOp struct {
	Counts []NodeMirrorUnreadCount `json:"counts"`
	Scope  NodeMirrorScope         `json:"scope"`
	ReadAt float64                 `json:"readAt"`
}

// saveNodeMirrorUnreadCounts ports saveNodeMirrorUnreadCounts: replaces the account's stored Node counts with
// counts, read for the account's current binding (a changed binding refuses mirrorScopeChanged). Paths are
// grouped by folder key (INBOX in any case is one folder). The inbox's unread conversations, when the Node counted
// them, are kept beside (saveNodeMirrorInboxConversations, server_unread.go); without them the Inbox counts what the
// device holds. The result is whether any folder's shown count, or the Inbox's conversations, changed.
func saveNodeMirrorUnreadCounts(o *OpTx, in SaveNodeMirrorUnreadCountsOp) (any, error) {
	var inboxConversations *int
	for _, count := range in.Counts {
		// Swift's String.count is grapheme clusters.
		if count.MailboxPath == "" || uniseg.GraphemeClusterCount(count.MailboxPath) > 1024 || count.Unread < 0 {
			return nil, Refuse(RefusalInvalidMirrorPayload, "unread count")
		}
		if count.Conversations != nil {
			if !count.Inbox || *count.Conversations < 0 {
				return nil, Refuse(RefusalInvalidMirrorPayload, "unread conversations")
			}
			sum := *count.Conversations
			if inboxConversations != nil {
				sum += *inboxConversations
			}
			inboxConversations = &sum
		}
	}
	merged := map[string]NodeMirrorUnreadCount{}
	var order []string
	for _, count := range in.Counts {
		key := folderKey(count.MailboxPath)
		earlier, ok := merged[key]
		if !ok {
			order = append(order, key)
			earlier = NodeMirrorUnreadCount{MailboxPath: count.MailboxPath}
		}
		merged[key] = NodeMirrorUnreadCount{
			MailboxPath: earlier.MailboxPath, Unread: earlier.Unread + count.Unread, Inbox: earlier.Inbox || count.Inbox,
		}
	}
	scope := in.Scope
	if err := requireMirrorScope(o, scope); err != nil {
		return nil, err
	}
	local, err := mirrorLocalFolderUnreadCounts(o, scope.AccountID)
	if err != nil {
		return nil, err
	}
	before, err := mirrorUnreadCountsApplied(o, scope.AccountID, local)
	if err != nil {
		return nil, err
	}
	inboxBefore, err := shownInboxConversations(o.Ctx, o.Tx, scope.AccountID)
	if err != nil {
		return nil, err
	}
	localByKey := map[string]int{}
	for path, unread := range local {
		localByKey[folderKey(path)] += unread
	}
	if _, err := o.Exec("DELETE FROM node_mirror_unread_counts WHERE account_id = ?", scope.AccountID); err != nil {
		return nil, err
	}
	for _, key := range order {
		count := merged[key]
		if _, err := o.Exec(`
			INSERT INTO node_mirror_unread_counts (
			    account_id, path_key, mailbox_path, node_id, logical_mailbox_id,
			    is_inbox, server_unread, local_unread, read_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			scope.AccountID, key, count.MailboxPath, scope.NodeID, scope.LogicalMailboxID,
			count.Inbox, count.Unread, localByKey[key], in.ReadAt); err != nil {
			return nil, err
		}
	}
	if err := saveNodeMirrorInboxConversations(o, scope, inboxConversations, in.ReadAt); err != nil {
		return nil, err
	}
	after, err := mirrorUnreadCountsApplied(o, scope.AccountID, local)
	if err != nil {
		return nil, err
	}
	inboxAfter, err := shownInboxConversations(o.Ctx, o.Tx, scope.AccountID)
	if err != nil {
		return nil, err
	}
	changed := !maps.Equal(after, before) || !sameCount(inboxBefore, inboxAfter)
	if changed {
		o.Changed(ChangeMailbox)
	}
	return BoolResult{Kind: "SaveNodeMirrorUnreadCountsResult", Value: changed}, nil
}

// ClearNodeMirrorUnreadCountsOp is clearNodeMirrorUnreadCounts(accountID:).
type ClearNodeMirrorUnreadCountsOp struct {
	AccountID string `json:"accountID"`
}

// clearNodeMirrorUnreadCounts ports clearNodeMirrorUnreadCounts: drops the account's stored Node counts, so its
// folders show local counts again (nothing is written when there are none). The result is whether any folder's
// shown count changed.
func clearNodeMirrorUnreadCounts(o *OpTx, in ClearNodeMirrorUnreadCountsOp) (any, error) {
	result := BoolResult{Kind: "ClearNodeMirrorUnreadCountsResult"}
	var stored bool
	if err := o.QueryRow(`SELECT EXISTS(SELECT 1 FROM node_mirror_unread_counts WHERE account_id = ?)
	    OR EXISTS(SELECT 1 FROM core_store_meta WHERE key = ?)`, in.AccountID, nodeMirrorInboxConversationsKeyPrefix+in.AccountID).Scan(&stored); err != nil {
		return nil, err
	}
	if !stored {
		return result, nil
	}
	local, err := mirrorLocalFolderUnreadCounts(o, in.AccountID)
	if err != nil {
		return nil, err
	}
	before, err := mirrorUnreadCountsApplied(o, in.AccountID, local)
	if err != nil {
		return nil, err
	}
	inboxBefore, err := shownInboxConversations(o.Ctx, o.Tx, in.AccountID)
	if err != nil {
		return nil, err
	}
	if _, err := o.Exec("DELETE FROM node_mirror_unread_counts WHERE account_id = ?", in.AccountID); err != nil {
		return nil, err
	}
	if _, err := o.Exec(`DELETE FROM core_store_meta WHERE key = ?`, nodeMirrorInboxConversationsKeyPrefix+in.AccountID); err != nil {
		return nil, err
	}
	result.Value = !maps.Equal(before, local) || inboxBefore != nil
	if result.Value {
		o.Changed(ChangeMailbox)
	}
	return result, nil
}

// mirrorLocalFolderUnreadCounts is Swift's localFolderUnreadCounts inside the op's transaction (the SQL of
// FolderUnreadCounts in query_unread.go).
func mirrorLocalFolderUnreadCounts(o *OpTx, accountID string) (map[string]int, error) {
	var hasMembership bool
	if err := o.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_messages LIMIT 1)").Scan(&hasMembership); err != nil {
		return nil, err
	}
	var query string
	if hasMembership {
		query = `SELECT ` + folderKeySQL("mm.mailbox_path") + ` AS path,
                COUNT(DISTINCT CASE WHEN ` + unreadCondition("mm.mailbox_path") + ` THEN m.id END) AS unread
            FROM mailbox_messages mm
            JOIN messages m ON m.id = mm.message_id AND m.account_id = mm.account_id
            WHERE mm.account_id = ?
            GROUP BY 1`
	} else {
		query = `SELECT ` + folderKeySQL("m.mailbox_path") + ` AS path,
                COUNT(CASE WHEN ` + unreadCondition("m.mailbox_path") + ` THEN 1 END) AS unread
            FROM messages m
            LEFT JOIN threads t ON t.id = m.thread_id
            WHERE COALESCE(m.account_id, t.account_id) = ?
            GROUP BY 1`
	}
	rows, err := o.Query(query, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	local := map[string]int{}
	for rows.Next() {
		var path string
		var unread int
		if err := rows.Scan(&path, &unread); err != nil {
			return nil, err
		}
		local[path] += unread
	}
	return local, rows.Err()
}

// mirrorUnreadCountsApplied is Swift's nodeMirrorUnreadCountsApplied inside the op's transaction: local with each
// folder the Node counted (under the account's current binding) shown as max(0, server + local now − local then).
func mirrorUnreadCountsApplied(o *OpTx, accountID string, local map[string]int) (map[string]int, error) {
	rows, err := o.Query(`SELECT counts.path_key, counts.server_unread, counts.local_unread
            FROM node_mirror_unread_counts counts
            JOIN account_mail_sources source ON source.account_id = counts.account_id
                AND source.kind = 'node_backed' AND source.mode = 'node'
                AND source.node_id = counts.node_id AND source.logical_mailbox_id = counts.logical_mailbox_id
            WHERE counts.account_id = ?`, accountID)
	if err != nil {
		return nil, err
	}
	type stored struct{ server, local int }
	byKey := map[string]stored{}
	for rows.Next() {
		var key string
		var s stored
		if err := rows.Scan(&key, &s.server, &s.local); err != nil {
			rows.Close()
			return nil, err
		}
		byKey[key] = s
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(byKey) == 0 {
		return local, nil
	}
	shown := make(map[string]int, len(local))
	for path, unread := range local {
		shown[path] = unread
		if s, ok := byKey[folderKey(path)]; ok {
			shown[path] = max(0, s.server+unread-s.local)
		}
	}
	return shown, nil
}

// sameCount reports whether two optional counts are both absent or equal.
func sameCount(left, right *int) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// NodeMirrorUnreadBaseline is what an account's stored Node counts are moved by: its folders' unread messages on the
// device (by folder key) and its unread Inbox conversations.
type NodeMirrorUnreadBaseline struct {
	Folders            map[string]int `json:"folders"`
	InboxConversations int            `json:"inboxConversations"`
}

func nodeMirrorUnreadBaseline(o *OpTx, accountID string) (NodeMirrorUnreadBaseline, error) {
	local, err := mirrorLocalFolderUnreadCounts(o, accountID)
	if err != nil {
		return NodeMirrorUnreadBaseline{}, err
	}
	folders := map[string]int{}
	for path, unread := range local {
		folders[folderKey(path)] += unread
	}
	conversations, err := deviceInboxConversations(o.Ctx, o.Tx, accountID)
	if err != nil {
		return NodeMirrorUnreadBaseline{}, err
	}
	return NodeMirrorUnreadBaseline{Folders: folders, InboxConversations: conversations}, nil
}

// rebaseNodeMirrorUnreadCounts moves accountID's stored Node counts' local baselines by what changed on the device
// since before (MirrorPageOptions.RebaseUnreadCountsOf): mail an older page brought (scroll past the window), which
// the Node's counts already held. Each folder's change goes into its stored local count, the Inbox conversations'
// into the conversation record's, so what the folders show doesn't move, and no change is logged. An account without
// stored counts keeps none.
func rebaseNodeMirrorUnreadCounts(o *OpTx, accountID string, before NodeMirrorUnreadBaseline) error {
	after, err := nodeMirrorUnreadBaseline(o, accountID)
	if err != nil {
		return err
	}
	for key, unread := range after.Folders {
		if delta := unread - before.Folders[key]; delta != 0 {
			if _, err := o.Exec(`UPDATE node_mirror_unread_counts SET local_unread = MAX(0, local_unread + ?)
                WHERE account_id = ? AND path_key = ?`, delta, accountID, key); err != nil {
				return err
			}
		}
	}
	key := nodeMirrorInboxConversationsKeyPrefix + accountID
	var raw string
	switch err := o.QueryRow(`SELECT value FROM core_store_meta WHERE key = ?`, key).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	var record nodeMirrorInboxConversations
	if json.Unmarshal([]byte(raw), &record) != nil {
		return nil
	}
	record.Local = max(0, record.Local+after.InboxConversations-before.InboxConversations)
	encoded, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = o.Exec(`UPDATE core_store_meta SET value = ? WHERE key = ?`, string(encoded), key)
	return err
}
