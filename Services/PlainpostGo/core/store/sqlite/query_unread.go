package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// conversationKeySQL is Swift's `conversationKeySQL`: the conversation a message belongs to, as the list groups
// rows (`MessageRowModel.threadedRows`).
const conversationKeySQL = `CASE
            WHEN m.thread_id IS NULL THEN 'message_' || m.id
            WHEN m.thread_id LIKE 'thr\_uid\_%' ESCAPE '\'
                THEN 'legacy_subject_' || plainpost_normalized_subject(m.subject)
            ELSE m.thread_id
        END`

// UnreadConversationCount is Swift `mailboxUnreadConversationCounts(inMailboxPath:accountFilter:query:)`
// (store.Reads): the list's conversations whose messages include an unread one. Swift ranks every candidate
// (ROW_NUMBER and MAX over each conversation) and counts the newest of each conversation that has an unread
// message; each conversation has exactly one newest row, so that is the number of distinct conversation keys
// among the unread candidates, which this counts without the window functions.
//
// The Inbox without a search counts the server's unread mail for an account the device keeps a window of
// (serverInboxConversations, server_unread.go): every list now scrolls to all of it (the scroll-past-window design,
// decisions 5 and 11). A search, and every other folder, counts what the device holds.
func (d *DB) UnreadConversationCount(
	ctx context.Context, path string, accounts store.AccountFilter, query string,
) (int, error) {
	hasMembership, err := d.hasAnyMembership(ctx)
	if err != nil {
		return 0, err
	}
	sqlText, args := unreadConversationsSQL(hasMembership, path, accounts, query)
	var total int
	if err := d.queryRow(ctx, sqlText, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("core store: unread conversations: %w", err)
	}
	if query != "" || !isASCIIInbox(path) {
		return total, nil
	}
	extra, err := d.serverOnlyInboxConversations(ctx, accounts)
	if err != nil {
		return 0, err
	}
	return max(0, total+extra), nil
}

// serverOnlyInboxConversations is what the server's counts add to the device's unread Inbox conversations of
// accounts (serverInboxConversations): the Inbox count and the split tabs' All tab both add it.
func (d *DB) serverOnlyInboxConversations(ctx context.Context, accounts store.AccountFilter) (int, error) {
	counted, err := serverInboxConversations(ctx, d.db, accounts)
	if err != nil {
		return 0, err
	}
	extra := 0
	for _, inbox := range counted {
		extra += inbox.Shown - inbox.Local
	}
	return extra, nil
}

// folderKeySQL is Swift's `FolderUnread.folderKeySQL`: INBOX in any ASCII case is `INBOX`, other paths are
// exact.
func folderKeySQL(path string) string {
	return "CASE WHEN upper(" + path + ") = 'INBOX' THEN 'INBOX' ELSE " + path + " END"
}

// unreadCondition is Swift's `FolderUnread.condition(path:)` (pinned by Protocol/unread-v1), plus the Inbox's
// Direct snooze hold (P6-d1g; core-only: Swift's twin counts Node mirrors, which have no local snoozes).
func unreadCondition(path string) string {
	return `m.is_seen = 0 AND ` + liveRow("m") + nodeBulkHiddenExclusion + `
                AND NOT (
                    ` + path + ` = 'INBOX' COLLATE NOCASE
                    AND EXISTS (
                        SELECT 1 FROM mail_rule_message_actions ra
                        WHERE ra.message_id = m.id AND ra.action IN ('skipInbox', 'moveToJunk') AND ra.released_at IS NULL
                    )
                )
                AND NOT (
                    ` + path + ` = 'INBOX' COLLATE NOCASE
                    AND EXISTS (SELECT 1 FROM core_direct_snoozed_messages dsm WHERE dsm.message_id = m.id)
                )`
}

// nextFolderSQL is the account's (?1) first membership path after the recursion's last one (more), among the
// memberships whose message is the account's own: the paths Swift's join gives a row.
func nextFolderSQL(more string) string {
	return `SELECT mm.mailbox_path FROM mailbox_messages mm
                    WHERE mm.account_id = ?1 AND ` + visible("mm") + ` ` + more + `
                      AND EXISTS (SELECT 1 FROM messages m WHERE m.id = mm.message_id AND m.account_id = mm.account_id)
                    ORDER BY mm.mailbox_path LIMIT 1`
}

// folderWalkSQL is the account's (?1) folders: each distinct path of its memberships whose message is the
// account's, one seek per folder along the memberships' primary key, as `columns` more select-list columns.
func folderWalkSQL(columns string) string {
	return `WITH RECURSIVE folders(path) AS (
                SELECT (` + nextFolderSQL("") + `)
                UNION ALL
                SELECT (` + nextFolderSQL("AND mm.mailbox_path > folders.path") + `)
                FROM folders WHERE folders.path IS NOT NULL
            )
            SELECT ` + folderKeySQL("path") + ` AS path` + columns + ` FROM folders WHERE path IS NOT NULL`
}

// FolderPaths is the folders FolderUnreadCounts lists, without the counts (ST-3: a caller that wants only the
// paths, as the Done and Drafts lookups do, pays for the folder walk and not for counting the account's unread
// mail, nor for a Sync Node's server counts, which only change a count).
func (d *DB) FolderPaths(ctx context.Context, accountID string) ([]string, error) {
	hasMembership, err := d.hasAnyMembership(ctx)
	if err != nil {
		return nil, err
	}
	sqlText := `SELECT DISTINCT ` + folderKeySQL("m.mailbox_path") + ` AS path
            FROM messages m
            LEFT JOIN threads t ON t.id = m.thread_id
            WHERE COALESCE(m.account_id, t.account_id) = ? AND ` + visible("m")
	if hasMembership {
		sqlText = folderWalkSQL("")
	}
	rows, err := d.query(ctx, sqlText, accountID)
	if err != nil {
		return nil, fmt.Errorf("core store: folder paths: %w", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	paths := []string{}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, fmt.Errorf("core store: folder paths: %w", err)
		}
		if !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: folder paths: %w", err)
	}
	sort.Strings(paths)
	return paths, nil
}

// FolderUnreadCounts is Swift `folderUnreadCounts(accountID:)` (store.Reads): the account's unread messages per
// folder key, with each folder a Sync Node counted shown as the Node's count moved by the local change since, and each
// windowed Direct mailbox the server counted shown as its STATUS UNSEEN moved the same way.
func (d *DB) FolderUnreadCounts(ctx context.Context, accountID string) (map[string]int, error) {
	hasMembership, err := d.hasAnyMembership(ctx)
	if err != nil {
		return nil, err
	}
	var sqlText string
	if hasMembership {
		// Swift's query reads every membership of the account and counts the unread ones per folder, so the
		// answer cost what the account holds: 254 ms at 200k messages, on every row action and badge update
		// (ST-3). The same rows from two cheaper reads:
		//   - the folders: each distinct path of the account's memberships whose message is the account's, one
		//     seek per folder along the memberships' primary key (a folder with nothing unread is a row with 0);
		//   - the counts: the account's unread messages (messages_account_unread) and their memberships. CROSS
		//     JOIN keeps the messages the outer loop; left to itself the planner starts from the memberships.
		sqlText = folderWalkSQL(", 0 AS unread") + `
            UNION ALL
            SELECT path, COUNT(DISTINCT id) FROM (
                SELECT ` + folderKeySQL("mm.mailbox_path") + ` AS path, m.id AS id
                FROM messages m
                CROSS JOIN mailbox_messages mm ON mm.message_id = m.id AND mm.account_id = m.account_id
                WHERE m.account_id = ?1 AND ` + unreadCondition("mm.mailbox_path") + `
            ) GROUP BY 1`
	} else {
		sqlText = `SELECT ` + folderKeySQL("m.mailbox_path") + ` AS path,
                COUNT(CASE WHEN ` + unreadCondition("m.mailbox_path") + ` THEN 1 END) AS unread
            FROM messages m
            LEFT JOIN threads t ON t.id = m.thread_id
            WHERE COALESCE(m.account_id, t.account_id) = ? AND ` + visible("m") + `
            GROUP BY 1`
	}
	rows, err := d.query(ctx, sqlText, accountID)
	if err != nil {
		return nil, fmt.Errorf("core store: folder unread: %w", err)
	}
	local := map[string]int{}
	for rows.Next() {
		var path string
		var unread int
		if err := rows.Scan(&path, &unread); err != nil {
			rows.Close()
			return nil, fmt.Errorf("core store: folder unread: %w", err)
		}
		local[path] += unread
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("core store: folder unread: %w", err)
	}
	rows.Close()
	shown, err := d.nodeMirrorUnreadCountsApplied(ctx, accountID, local)
	if err != nil {
		return nil, err
	}
	// A windowed Direct mailbox shows the server's unseen count (server_unread.go).
	return directUnseenApplied(ctx, d.db, accountID, shown)
}

// nodeMirrorUnreadCountsApplied is Swift's: a folder the Node counted (under the account's current Node
// binding) shows max(0, server + local now − local then); others keep their local count.
func (d *DB) nodeMirrorUnreadCountsApplied(ctx context.Context, accountID string, local map[string]int) (map[string]int, error) {
	rows, err := d.query(ctx, `SELECT counts.path_key, counts.server_unread, counts.local_unread
            FROM node_mirror_unread_counts counts
            JOIN account_mail_sources source ON source.account_id = counts.account_id
                AND source.kind = 'node_backed' AND source.mode = 'node'
                AND source.node_id = counts.node_id AND source.logical_mailbox_id = counts.logical_mailbox_id
            WHERE counts.account_id = ?`, accountID)
	if err != nil {
		return nil, fmt.Errorf("core store: node unread counts: %w", err)
	}
	defer rows.Close()
	type stored struct{ server, local int }
	byPath := map[string]stored{}
	for rows.Next() {
		var key string
		var s stored
		if err := rows.Scan(&key, &s.server, &s.local); err != nil {
			return nil, fmt.Errorf("core store: node unread counts: %w", err)
		}
		byPath[key] = s
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: node unread counts: %w", err)
	}
	if len(byPath) == 0 {
		return local, nil
	}
	shown := make(map[string]int, len(local))
	for path, unread := range local {
		shown[path] = unread
		if s, ok := byPath[folderKey(path)]; ok {
			shown[path] = max(0, s.server+unread-s.local)
		}
	}
	return shown, nil
}

// folderKey is Swift's `FolderUnread.folderKey`.
func folderKey(path string) string {
	if isASCIIInbox(path) {
		return "INBOX"
	}
	return path
}

func isASCIIInbox(path string) bool {
	if len(path) != 5 {
		return false
	}
	for i := 0; i < 5; i++ {
		c := path[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != "inbox"[i] {
			return false
		}
	}
	return true
}

// Mailboxes is Swift `mailboxes(limit:accountFilter:)` (store.Reads).
func (d *DB) Mailboxes(ctx context.Context, accounts store.AccountFilter, limit int) ([]store.Mailbox, error) {
	list := []store.Mailbox{}
	if limit <= 0 {
		return list, nil
	}
	clause, args := accountClause(accounts, "account_id")
	rows, err := d.query(ctx, `SELECT id, account_id, name, path, special_use, is_selectable
            FROM mailboxes WHERE 1 `+clause+` ORDER BY id LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("core store: mailboxes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var m store.Mailbox
		var specialUse sql.NullString
		var selectable sql.NullInt64
		if err := rows.Scan(&m.ID, &m.AccountID, &m.Name, &m.Path, &specialUse, &selectable); err != nil {
			return nil, fmt.Errorf("core store: mailboxes: %w", err)
		}
		m.SpecialUse = nullString(specialUse)
		m.IsSelectable = !selectable.Valid || selectable.Int64 != 0
		list = append(list, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: mailboxes: %w", err)
	}
	return list, nil
}

// MailSources are the core's `account_mail_sources` rows, by account (store.Reads).
func (d *DB) MailSources(ctx context.Context) ([]store.MailSource, error) {
	rows, err := d.query(ctx, `SELECT account_id, kind, mode, node_id, logical_mailbox_id,
            provider_identity, generation
        FROM account_mail_sources ORDER BY account_id`)
	if err != nil {
		return nil, fmt.Errorf("core store: mail sources: %w", err)
	}
	defer rows.Close()
	list := []store.MailSource{}
	for rows.Next() {
		var s store.MailSource
		var mode, node, logical, provider sql.NullString
		if err := rows.Scan(&s.AccountID, &s.Kind, &mode, &node, &logical, &provider, &s.Generation); err != nil {
			return nil, fmt.Errorf("core store: mail sources: %w", err)
		}
		s.Mode, s.NodeID, s.LogicalMailboxID, s.ProviderIdentity =
			nullString(mode), nullString(node), nullString(logical), nullString(provider)
		list = append(list, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: mail sources: %w", err)
	}
	return list, nil
}
