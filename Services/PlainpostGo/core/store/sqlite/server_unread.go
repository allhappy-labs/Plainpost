package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Server counts of windowed mail (scroll past the window, docs/plans/2026-12-02-scroll-past-window-design.md,
// decisions 5 and 11). Every list can now scroll to all of a folder's mail, so every count shows the server's total:
//
//   - A Sync Node account the device keeps a window of: each folder shows the Node's unread messages moved by the
//     local change since they were read (node_mirror_unread_counts, nodeMirrorUnreadCountsApplied), and its Inbox
//     the Node's unread conversations moved the same way in conversations (the record below,
//     node_mirror.unread_conversations.<account> in core_store_meta, saved with the folder counts). A Node that
//     doesn't count conversations leaves the Inbox at the device's own count.
//   - A Direct mailbox the device keeps a window of (directWindowedFolder): the server's STATUS UNSEEN, read each
//     pass and kept in the account's paging record (directFolderPaging.Unseen), moved by the local change; its Inbox
//     is the device's unread conversations plus the unread messages the server holds and the device doesn't
//     (STATUS UNSEEN minus the folder's unread messages on the device when it was read), never below the device's
//     own count. IMAP has no conversation count, so mail still on the server counts one per message.
//   - A whole account or mailbox counts what the device holds.
//
// The choice is the core's: the apps read UnreadCounts and FolderUnreadCounts and name no mode.

// nodeMirrorInboxConversationsKeyPrefix is the core_store_meta key of a windowed Node account's Inbox
// conversations, before its account ID.
const nodeMirrorInboxConversationsKeyPrefix = "node_mirror.unread_conversations."

// nodeMirrorInboxConversations is the Node's unread Inbox conversations of an account (Server), read under the
// binding NodeID and LogicalMailboxID at ReadAt, when the device's own count was Local.
type nodeMirrorInboxConversations struct {
	NodeID           string  `json:"nodeID"`
	LogicalMailboxID string  `json:"logicalMailboxID"`
	Server           int     `json:"server"`
	Local            int     `json:"local"`
	ReadAt           float64 `json:"readAt"`
}

// unreadConversationsSQL is UnreadConversationCount's device count: the list's conversations with an unread message.
func unreadConversationsSQL(hasMembership bool, path string, accounts store.AccountFilter, query string) (string, []any) {
	search, searchArgs := searchClause(query, "m.")
	if hasMembership {
		from, fromArgs, where, whereArgs := membershipSource(path, accounts)
		return `SELECT COUNT(DISTINCT ` + conversationKeySQL + `)
            FROM ` + from + `
            CROSS JOIN messages m ON m.id = folder.message_id
            WHERE ` + liveRow("m") + ` AND m.is_seen = 0` + where + ruleActionExclusion(path) + search,
			append(append(fromArgs, whereArgs...), searchArgs...)
	}
	clause, accountArgs := accountClause(accounts, "m.account_id")
	return `SELECT COUNT(DISTINCT ` + conversationKeySQL + `)
            FROM messages m
            WHERE ` + liveRow("m") + ` AND m.is_seen = 0
            AND m.mailbox_path = ? COLLATE NOCASE ` + clause + ruleActionExclusion(path) + search,
		append(append([]any{path}, accountArgs...), searchArgs...)
}

// deviceInboxConversations is one account's unread Inbox conversations among the mail the device holds.
func deviceInboxConversations(ctx context.Context, q sqlTx, accountID string) (int, error) {
	var hasMembership bool
	if err := q.QueryRowContext(ctx, planProbe+`SELECT EXISTS(SELECT 1 FROM mailbox_messages LIMIT 1)`).Scan(&hasMembership); err != nil {
		return 0, err
	}
	text, args := unreadConversationsSQL(hasMembership, "INBOX", store.OnlyAccounts(accountID), "")
	var count int
	if err := q.QueryRowContext(ctx, text, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("core store: unread conversations: %w", err)
	}
	return count, nil
}

// serverInbox is an account's Inbox count when it comes from the server: Shown, and the device's own count Local
// it replaces; NodeID names the Sync Node whose unread conversations it is ("" for a Direct Inbox's).
type serverInbox struct {
	Shown, Local int
	NodeID       string
}

// serverInboxConversations are the accounts of accounts whose Inbox counts the server's unread mail: windowed Node
// accounts whose Node counted conversations, and Direct accounts whose Inbox is windowed and was counted.
func serverInboxConversations(ctx context.Context, q sqlTx, accounts store.AccountFilter) (map[string]serverInbox, error) {
	result := map[string]serverInbox{}
	nodeRecords, err := metaRecords(ctx, q, nodeMirrorInboxConversationsKeyPrefix)
	if err != nil {
		return nil, err
	}
	for _, record := range nodeRecords {
		if !accounts.Covers(record.account) {
			continue
		}
		var value nodeMirrorInboxConversations
		if json.Unmarshal([]byte(record.raw), &value) != nil {
			continue
		}
		var bound bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_mail_sources
            WHERE account_id = ? AND kind = 'node_backed' AND mode = 'node' AND node_id = ? AND logical_mailbox_id = ?)`,
			record.account, value.NodeID, value.LogicalMailboxID).Scan(&bound); err != nil {
			return nil, fmt.Errorf("core store: node inbox conversations: %w", err)
		}
		if !bound {
			continue
		}
		local, err := deviceInboxConversations(ctx, q, record.account)
		if err != nil {
			return nil, err
		}
		result[record.account] = serverInbox{Shown: max(0, value.Server+local-value.Local), Local: local,
			NodeID: strings.ToLower(value.NodeID)}
	}
	directRecords, err := metaRecords(ctx, q, directPagingKeyPrefix)
	if err != nil {
		return nil, err
	}
	for _, record := range directRecords {
		if !accounts.Covers(record.account) {
			continue
		}
		if _, done := result[record.account]; done {
			continue
		}
		var paging directPaging
		if json.Unmarshal([]byte(record.raw), &paging) != nil {
			continue
		}
		state, ok := directInboxUnseen(paging)
		if !ok {
			continue
		}
		windowed, err := directWindowedFolder(ctx, q, record.account, "INBOX")
		if err != nil {
			return nil, err
		}
		if windowed == nil || windowed.Cursor.UIDValidity != state.UIDValidity {
			continue
		}
		local, err := deviceInboxConversations(ctx, q, record.account)
		if err != nil {
			return nil, err
		}
		result[record.account] = serverInbox{Shown: local + max(0, int(*state.Unseen)-state.UnseenLocal), Local: local}
	}
	return result, nil
}

// directInboxUnseen is the Inbox's counted state in a Direct paging record (its path in any case).
func directInboxUnseen(paging directPaging) (directFolderPaging, bool) {
	paths := make([]string, 0, len(paging.Folders))
	for path := range paging.Folders {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		if state := paging.Folders[path]; isASCIIInbox(path) && state.Unseen != nil {
			return state, true
		}
	}
	return directFolderPaging{}, false
}

type metaRecord struct{ account, raw string }

// metaRecords are core_store_meta's values under prefix, by the account ID after it.
func metaRecords(ctx context.Context, q sqlTx, prefix string) ([]metaRecord, error) {
	rows, err := q.QueryContext(ctx, `SELECT key, value FROM core_store_meta WHERE key LIKE ? ESCAPE '\' ORDER BY key`,
		strings.ReplaceAll(prefix, "_", `\_`)+"%")
	if err != nil {
		return nil, fmt.Errorf("core store: meta records: %w", err)
	}
	defer rows.Close()
	var records []metaRecord
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		records = append(records, metaRecord{account: strings.TrimPrefix(key, prefix), raw: raw})
	}
	return records, rows.Err()
}

// saveNodeMirrorInboxConversations records (or, with server nil, drops) a windowed Node account's Inbox
// conversations inside a mirror op, with the device's own count now.
func saveNodeMirrorInboxConversations(o *OpTx, scope NodeMirrorScope, server *int, readAt float64) error {
	key := nodeMirrorInboxConversationsKeyPrefix + scope.AccountID
	if server == nil {
		_, err := o.Exec(`DELETE FROM core_store_meta WHERE key = ?`, key)
		return err
	}
	local, err := deviceInboxConversations(o.Ctx, o.Tx, scope.AccountID)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(nodeMirrorInboxConversations{NodeID: scope.NodeID, LogicalMailboxID: scope.LogicalMailboxID,
		Server: *server, Local: local, ReadAt: readAt})
	if err != nil {
		return err
	}
	_, err = o.Exec(`INSERT INTO core_store_meta (key, value) VALUES (?, ?)
        ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, string(encoded))
	return err
}

// shownInboxConversations is the account's Inbox count as UnreadCounts answers it (nil when the device's own).
func shownInboxConversations(ctx context.Context, q sqlTx, accountID string) (*int, error) {
	counted, err := serverInboxConversations(ctx, q, store.OnlyAccounts(accountID))
	if err != nil {
		return nil, err
	}
	if inbox, ok := counted[accountID]; ok {
		return &inbox.Shown, nil
	}
	return nil, nil
}

// DirectUnseen is one Direct mailbox's server unseen count, as a pass read it.
type DirectUnseen struct {
	Path        string
	UIDValidity uint32
	Unseen      uint32
}

// RecordDirectUnseen keeps the unseen counts a pass read for accountID's mailboxes (a mailbox the device holds whole,
// or whose UIDVALIDITY moved since, keeps nothing), each with the folder's unread messages on the device now, and
// logs a mailbox change when a count it shows changed: seq is that change's, 0 when none.
func (d *DB) RecordDirectUnseen(ctx context.Context, accountID string, counts []DirectUnseen, readAt float64) (seq int64, err error) {
	if len(counts) == 0 {
		return 0, nil
	}
	err = d.Update(ctx, func(tx *sql.Tx) error {
		o := &OpTx{Ctx: ctx, Tx: tx}
		local, err := mirrorLocalFolderUnreadCounts(o, accountID)
		if err != nil {
			return err
		}
		before, err := directShownCounts(ctx, tx, accountID, local)
		if err != nil {
			return err
		}
		localByKey := map[string]int{}
		for path, unread := range local {
			localByKey[folderKey(path)] += unread
		}
		for _, count := range counts {
			windowed, err := directWindowedFolder(ctx, tx, accountID, count.Path)
			if err != nil {
				return err
			}
			if windowed == nil || windowed.Cursor.UIDValidity != count.UIDValidity {
				continue
			}
			unseen := count.Unseen
			if err := updateDirectPaging(ctx, tx, accountID, windowed.Path, count.UIDValidity, func(state directFolderPaging) directFolderPaging {
				state.Unseen, state.UnseenLocal, state.UnseenAt = &unseen, localByKey[folderKey(windowed.Path)], readAt
				return state
			}); err != nil {
				return err
			}
		}
		after, err := directShownCounts(ctx, tx, accountID, local)
		if err != nil {
			return err
		}
		if !sameShown(before, after) {
			seq, err = AppendChange(ctx, tx, ChangeMailbox, nil)
		}
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("core store: direct unseen: %w", err)
	}
	return seq, nil
}

// directShownCounts is what the account's folders and Inbox show, for telling whether a recorded count changed it.
func directShownCounts(ctx context.Context, q sqlTx, accountID string, local map[string]int) (map[string]int, error) {
	shown, err := directUnseenApplied(ctx, q, accountID, local)
	if err != nil {
		return nil, err
	}
	inbox, err := shownInboxConversations(ctx, q, accountID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(shown)+1)
	for path, unread := range shown {
		out[path] = unread
	}
	if inbox != nil {
		out["\x00inbox"] = *inbox
	}
	return out, nil
}

func sameShown(left, right map[string]int) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if other, ok := right[key]; !ok || other != value {
			return false
		}
	}
	return true
}

// directUnseenApplied is local with each windowed Direct mailbox of the account the server counted shown as
// max(0, unseen + local now − local then); others keep their local count.
func directUnseenApplied(ctx context.Context, q sqlTx, accountID string, local map[string]int) (map[string]int, error) {
	paging, err := readDirectPaging(ctx, q, accountID)
	if err != nil {
		return nil, err
	}
	type counted struct {
		validity uint32
		unseen   int
		local    int
	}
	byKey := map[string]counted{}
	for path, state := range paging.Folders {
		if state.Unseen == nil {
			continue
		}
		windowed, err := directWindowedFolder(ctx, q, accountID, path)
		if err != nil {
			return nil, err
		}
		if windowed == nil || windowed.Cursor.UIDValidity != state.UIDValidity {
			continue
		}
		byKey[folderKey(windowed.Path)] = counted{validity: state.UIDValidity, unseen: int(*state.Unseen), local: state.UnseenLocal}
	}
	if len(byKey) == 0 {
		return local, nil
	}
	shown := make(map[string]int, len(local))
	for path, unread := range local {
		shown[path] = unread
		if c, ok := byKey[folderKey(path)]; ok {
			shown[path] = max(0, c.unseen+unread-c.local)
		}
	}
	return shown, nil
}

// folderLocalUnread is one folder's unread messages on the device, as FolderUnreadCounts counts them before any
// server count (mirrorLocalFolderUnreadCounts, for the folder key of path).
func folderLocalUnread(ctx context.Context, tx *sql.Tx, accountID, path string) (int, error) {
	local, err := mirrorLocalFolderUnreadCounts(&OpTx{Ctx: ctx, Tx: tx}, accountID)
	if err != nil {
		return 0, err
	}
	total := 0
	for folder, unread := range local {
		if folderKey(folder) == folderKey(path) {
			total += unread
		}
	}
	return total, nil
}

// InboxNodePart is a Sync Node's part of the Inbox count: Conversations of its accounts, as its push badge counts.
type InboxNodePart struct {
	NodeID        string
	Conversations int
}

// InboxNodeParts splits UnreadConversationCount's Inbox (no query) by the Sync Node whose push badge counts the same
// number (the scroll-past-window design, decision 6): each Node all of whose accounts in scope show its unread
// conversations (a windowed account whose Node counted them), with their sum, sorted by Node ID. A Node with an
// account that counts otherwise (whole, in fallback, or an older Node) has no part: its pushes can't stand for it.
func (d *DB) InboxNodeParts(ctx context.Context, accounts store.AccountFilter) ([]InboxNodePart, error) {
	counted, err := serverInboxConversations(ctx, d.db, accounts)
	if err != nil {
		return nil, err
	}
	rows, err := d.query(ctx, `SELECT account_id, lower(node_id) FROM account_mail_sources
        WHERE kind = 'node_backed' AND node_id IS NOT NULL AND node_id <> '' ORDER BY account_id`)
	if err != nil {
		return nil, fmt.Errorf("core store: inbox node parts: %w", err)
	}
	defer rows.Close()
	sums := map[string]int{}
	whole := map[string]bool{}
	for rows.Next() {
		var account, node string
		if err := rows.Scan(&account, &node); err != nil {
			return nil, fmt.Errorf("core store: inbox node parts: %w", err)
		}
		if !accounts.Covers(account) {
			continue
		}
		if _, seen := whole[node]; !seen {
			whole[node] = true
		}
		inbox, ok := counted[account]
		if !ok || inbox.NodeID != node {
			whole[node] = false
			continue
		}
		sums[node] += inbox.Shown
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: inbox node parts: %w", err)
	}
	parts := []InboxNodePart{}
	for node, ok := range whole {
		if ok {
			parts = append(parts, InboxNodePart{NodeID: node, Conversations: sums[node]})
		}
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].NodeID < parts[j].NodeID })
	return parts, nil
}
