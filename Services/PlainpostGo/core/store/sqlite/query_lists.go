package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The Lists group of reads (phase 5 plan, P5-r2): the label, muted, contact and Smart Inbox lists, a folder's
// message IDs, Get Me To Zero's selection, the correspondents' scan, a removal's conversation siblings, Unsubscribe's
// Inbox mail and the Contact pane's attachment messages. Each is the Swift statement its comment names, which
// testdata/query-fixture-lists-expected.json pins row for row against Swift's own answers.

// rankedConversationRows are the rows of a list that keeps one row per conversation (its newest message): Swift's
// `candidates` window over the account and thread, a message without a thread its own. w orders and bounds them:
// MailboxPage's `ORDER BY sent_at DESC, id DESC LIMIT ?` (the zero walk), a MailboxRows walk's keyset and row order,
// or some conversations' members (listWalk.tail). It answers the SQL and the arguments after the candidates'.
func rankedConversationRows(w listWalk, limit int) (string, []any) {
	tail, args := w.tail("", limit, "")
	return `SELECT id, thread_id, from_email, from_display_name,
                subject, preview, smart_category, smart_priority,
                smart_requires_action, smart_confidence, labels_json, is_seen, is_flagged,
                mailbox_path, is_deleted, sent_at, account_id AS owner_account_id
            FROM candidates
            WHERE conversation_rank = 1` + tail, args
}

// conversationRank ranks a per-conversation list's candidates over alias ("m." or "c."), the newest first:
// MailboxPage's window over the account and thread (Swift's), or a MailboxRows walk's over threadedRows' key (the
// thread ID; a legacy thr_uid_ thread's normalized subject; a message without a thread on its own; no account), so
// that each of its rows is one conversation of the walk's grouping and no page needs another read to group it.
func conversationRank(alias string, w listWalk) string {
	partition := alias + "account_id, COALESCE(" + alias + "thread_id, 'message_' || " + alias + "id)"
	if w.rows {
		partition = rowGroupKeySQL(alias)
	}
	return `ROW_NUMBER() OVER (
                    PARTITION BY ` + partition + `
                    ORDER BY ` + alias + `sent_at DESC, ` + alias + `id DESC
                ) AS conversation_rank`
}

// rowGroupKeySQL is rowKeyOf in SQL over alias: the thr_uid_ prefix as a range (LIKE would fold case, and
// hasPrefix doesn't).
func rowGroupKeySQL(alias string) string {
	return `CASE WHEN ` + alias + `thread_id IS NULL THEN 'message_' || ` + alias + `id
                        WHEN ` + alias + `thread_id >= 'thr_uid_' AND ` + alias + "thread_id < 'thr_uid`'" + `
                            THEN 'legacy_subject_' || plainpost_normalized_subject(` + alias + `subject)
                        ELSE ` + alias + `thread_id END`
}

// outsideTrashAndSpamSQL is Swift's `isOutsideTrashAndSpamSQL` (P5-r3's \Trash fix): m has a copy outside Trash and
// Junk; without copies its own path decides. A folder is Trash or Junk as MailMailboxFilter.isTrashOrJunk says, given
// its special use in m's account and whether that account marks a folder \Trash.
func outsideTrashAndSpamSQL() string {
	isTrashOrJunk := func(path string) string {
		return `plainpost_mailbox_is_trash_or_junk(
                ` + path + `,
                (SELECT special_use FROM mailboxes b WHERE b.account_id = m.account_id AND b.path = ` + path + ` LIMIT 1),
                EXISTS (SELECT 1 FROM mailboxes b WHERE b.account_id = m.account_id AND b.special_use = '\Trash' COLLATE NOCASE)
            )`
	}
	return `CASE WHEN EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id)
                THEN EXISTS (
                    SELECT 1 FROM mailbox_messages mm
                    WHERE mm.message_id = m.id AND NOT ` + isTrashOrJunk("mm.mailbox_path") + `
                )
                ELSE NOT ` + isTrashOrJunk("m.mailbox_path") + `
            END`
}

// labelListMessages is Swift `labelListMessages(labelID:accountIDs:limit:)`: a label's conversations, one row each
// (its newest labelled message), newest first, outside Trash and Spam. The label's assignments drive it.
func (d *DB) labelListMessages(
	ctx context.Context, labelID string, accounts store.AccountFilter, limit int, w listWalk,
) ([]store.MailboxListMessage, error) {
	clause, args := accountClause(accounts, "m.account_id")
	if clause == "AND 0" {
		return []store.MailboxListMessage{}, nil
	}
	sqlText := `WITH candidates AS (
                SELECT m.*, ` + conversationRank("m.", w) + `
                FROM (SELECT DISTINCT message_id FROM message_label_assignments WHERE label_id = ?) a
                CROSS JOIN messages m ON m.id = a.message_id
                WHERE ` + liveRow("m") + ` ` + clause + `
                  AND NOT EXISTS (
                      SELECT 1 FROM message_label_exclusions x WHERE x.message_id = m.id AND x.label_id = ?
                  )
                  AND ` + outsideTrashAndSpamSQL() + `
            )
            `
	rows, rowArgs := rankedConversationRows(w, limit)
	all := append(append(append([]any{labelID}, args...), labelID), rowArgs...)
	return d.queryList(ctx, sqlText+rows, all...)
}

// mutedListMessages is Swift `messagesInThreads(rootMessageIDs:accountIDs:limit:)`: the accounts' live messages whose
// Message-ID, In-Reply-To or a References entry normalizes to one of roots, one row per conversation. Message-IDs are
// no indexed column and References is JSON, so it walks the accounts' messages. Swift's statement then tests each
// root with `instr` before the exact match, so its cost grew with roots × messages (R5: 17.5 s for 100 roots over
// 100k). With more than mutedInstrRoots roots, mutedMayMatch first keeps the messages with an identifier that can
// normalize to a root, by one lookup per identifier in the roots' index (SQLite indexes an IN subquery once);
// Swift's two tests then run on those few, so the rows stay Swift's.
//
// With byAccount (MailboxQuery.AccountRoots, instead of rootMessageIDs), each root finds only its own account's
// messages: the roots table carries the account, the exact tests match it, and the accounts are the entries'
// (those accounts covers). mutedMayMatch's pass stays over every root: it only keeps candidates.
func (d *DB) mutedListMessages(
	ctx context.Context, rootMessageIDs []string, byAccount []store.AccountRoots, accounts store.AccountFilter, limit int,
	w listWalk,
) ([]store.MailboxListMessage, error) {
	var roots []string
	var rootArgs []any
	values, ofAccount := "(?)", ""
	if byAccount != nil {
		pairs := map[[2]string]bool{}
		var owners []string
		for _, entry := range byAccount {
			if entry.AccountID == "" || !accounts.Covers(entry.AccountID) {
				continue
			}
			for _, root := range entry.Roots {
				if root != "" && !pairs[[2]string{entry.AccountID, root}] {
					pairs[[2]string{entry.AccountID, root}] = true
					roots = append(roots, root)
					rootArgs = append(rootArgs, entry.AccountID, root)
					owners = append(owners, entry.AccountID)
				}
			}
		}
		accounts = store.OnlyAccounts(sortedUnique(owners)...)
		values, ofAccount = "(?, ?)", " AND r.account_id = m.account_id"
	} else {
		roots = sortedUnique(slices.DeleteFunc(slices.Clone(rootMessageIDs), func(r string) bool { return r == "" }))
		rootArgs = toArgs(roots)
	}
	clause, accountArgs := accountClause(accounts, "m.account_id")
	if len(roots) == 0 || clause == "AND 0" {
		return []store.MailboxListMessage{}, nil
	}
	columns := "root"
	if byAccount != nil {
		columns = "account_id, root"
	}
	inRoots := "(SELECT root FROM roots)"
	if byAccount != nil {
		inRoots = "(SELECT r.root FROM roots r WHERE r.account_id = m.account_id)"
	}
	normalized := func(expression string) string { return "plainpost_normalized_message_id(" + expression + ")" }
	// A few roots: Swift's instr per root costs less than reading every message's References as JSON.
	mayMatch := "1"
	if len(roots) > mutedInstrRoots {
		mayMatch = `(
                      ` + mutedMayMatch("m.rfc_message_id") + `
                      OR ` + mutedMayMatch("m.in_reply_to") + `
                      OR m.references_json <> '[]' AND EXISTS (
                          SELECT 1 FROM json_each(CASE WHEN json_valid(m.references_json) THEN m.references_json ELSE '[]' END) ref
                          WHERE ` + mutedMayMatch("ref.value") + `
                      )
                  )`
	}
	sqlText := `WITH roots(` + columns + `) AS (VALUES ` + strings.TrimSuffix(strings.Repeat(values+", ", len(roots)), ", ") + `),
            root_keys(key) AS (SELECT root FROM roots UNION ALL SELECT '<' || root || '>' FROM roots),
            candidates AS (
                SELECT m.*, ` + conversationRank("m.", w) + `
                FROM messages m
                WHERE ` + liveRow("m") + ` ` + clause + `
                  AND ` + mayMatch + `
                  AND EXISTS (
                      SELECT 1 FROM roots r
                      WHERE instr(lower(COALESCE(m.rfc_message_id, '') || ' ' || COALESCE(m.in_reply_to, '') || ' '
                                        || replace(COALESCE(m.references_json, '[]'), '\/', '/')), r.root) > 0` + ofAccount + `
                  )
                  AND (
                      ` + normalized("m.rfc_message_id") + ` IN ` + inRoots + `
                      OR ` + normalized("m.in_reply_to") + ` IN ` + inRoots + `
                      OR EXISTS (
                          SELECT 1 FROM json_each(CASE WHEN json_valid(m.references_json) THEN m.references_json ELSE '[]' END) ref
                          WHERE ` + normalized("ref.value") + ` IN ` + inRoots + `
                      )
                  )
            )
            `
	rows, rowArgs := rankedConversationRows(w, limit)
	args := append(append(rootArgs, accountArgs...), rowArgs...)
	return d.queryList(ctx, sqlText+rows, args...)
}

// mutedInstrRoots is the most roots the Muted list tests with Swift's per-root instr alone, before mutedMayMatch's
// pass pays off (a var: the timing test moves it to compare the two).
var mutedInstrRoots = 4

// mutedMayMatch is SQL that is true for every identifier (an expression) that plainpost_normalized_message_id maps
// into the `roots` table, and for few others. On printable ASCII without spaces that function strips each <…>
// around the ID and lowercases ASCII: with none or one pair, the lowercased ID is a root or a root in <…>
// (`root_keys`); anything else (a space, a character outside printable ASCII, two pairs) is kept, for the exact
// test to decide.
func mutedMayMatch(id string) string {
	return "(" + id + " GLOB '*[^!-~]*' OR " + id + " GLOB '<<*>>' OR lower(" + id + ") IN (SELECT key FROM root_keys))"
}

// contactListMessages is Swift `conversationsWith(address:ownAddresses:accountIDs:limit:)`: the conversations where
// address wrote a live message, or one of ownAddresses wrote to it in To or Cc, one row each (its newest live
// message). The person's and the user's messages come through messages_from_email (`+` keeps the planner off the
// accounts' date index); each conversation's messages then by its thread, or by id for a lone one.
func (d *DB) contactListMessages(
	ctx context.Context, address string, ownAddresses []string, accounts store.AccountFilter, limit int, w listWalk,
) ([]store.MailboxListMessage, error) {
	own := sortedUnique(slices.DeleteFunc(slices.Clone(ownAddresses), func(a string) bool { return a == "" || a == address }))
	clause, accountArgs := accountClause(accounts, "+m.account_id")
	if address == "" || clause == "AND 0" {
		return []store.MailboxListMessage{}, nil
	}
	sqlText := `WITH involved AS (
                SELECT DISTINCT m.account_id, m.thread_id, CASE WHEN m.thread_id IS NULL THEN m.id END AS lone_id
                FROM messages m
                WHERE m.from_email COLLATE NOCASE IN (` + placeholders(len(own)+1) + `) AND ` + liveRow("m") + `
                  AND (m.from_email = ? COLLATE NOCASE
                       OR instr(char(10) || lower(m.to_emails) || char(10) || lower(m.cc_emails) || char(10),
                                char(10) || ? || char(10)) > 0)
                  ` + clause + `
            ),
            conversation_messages AS (
                SELECT m.* FROM involved i
                CROSS JOIN messages m ON m.thread_id = i.thread_id AND +m.account_id = i.account_id
                WHERE i.thread_id IS NOT NULL AND ` + liveRow("m") + `
                UNION ALL
                SELECT m.* FROM involved i
                CROSS JOIN messages m ON m.id = i.lone_id
                WHERE i.thread_id IS NULL AND ` + liveRow("m") + `
            ),
            candidates AS (
                SELECT c.*, ` + conversationRank("c.", w) + `
                FROM conversation_messages c
            )
            `
	rows, rowArgs := rankedConversationRows(w, limit)
	args := append([]any{address}, toArgs(own)...)
	args = append(append(append(args, address, address), accountArgs...), rowArgs...)
	return d.queryList(ctx, sqlText+rows, args...)
}

// smartInboxListMessages is Swift `smartInboxListMessages()`: every live message by id, without its account.
func (d *DB) smartInboxListMessages(ctx context.Context, limit int) ([]store.MailboxListMessage, error) {
	return d.queryList(ctx, `SELECT `+listColumns+`, NULL AS owner_account_id
            FROM messages m
            WHERE `+liveRow("m")+`
            ORDER BY m.id
            LIMIT ?`, limit)
}

// MailboxMessageIDs is Swift `mailboxListMessageIDs(inMailboxPath:)` and `mailboxListMessageIDs(accountID:
// inMailboxPath:)`: the live messages with a copy in path (with accountID, in that account), by id. A store without
// any copy reads the messages' own path, and only without accountID (Swift's account read always joins copies).
func (d *DB) MailboxMessageIDs(ctx context.Context, path string, accountID *string) ([]string, error) {
	hasMembership, err := d.hasAnyMembership(ctx)
	if err != nil {
		return nil, err
	}
	var sqlText string
	args := []any{path}
	switch {
	case accountID != nil:
		sqlText = `SELECT DISTINCT m.id FROM messages m
            JOIN mailbox_messages mm ON mm.message_id = m.id
            WHERE mm.account_id = ? AND mm.mailbox_path = ? COLLATE NOCASE AND ` + liveRow("m") +
			ruleActionExclusion(path) + `
            ORDER BY m.id`
		args = []any{*accountID, path}
	case hasMembership:
		sqlText = `SELECT DISTINCT m.id FROM messages m
            JOIN mailbox_messages mm ON mm.message_id = m.id
            WHERE mm.mailbox_path = ? COLLATE NOCASE AND ` + liveRow("m") + ruleActionExclusion(path) + `
            ORDER BY m.id`
	default:
		sqlText = `SELECT m.id FROM messages m
            WHERE m.mailbox_path = ? COLLATE NOCASE AND ` + liveRow("m") + ruleActionExclusion(path) + `
            ORDER BY m.id`
	}
	ids, err := d.queryStrings(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: message ids: %w", err)
	}
	return ids, nil
}

// listFilter is Swift's `mailboxFilter(mailboxPath:accountFilter:query: "")`: the WHERE terms after
// `m.is_deleted = 0` that keep `messages m` to one folder's list (its copies, or before copies its own path; the
// accounts; for the Inbox the rule holds; a Node bulk job's hidden mail).
func (d *DB) listFilter(ctx context.Context, path string, accounts store.AccountFilter) (string, []any, error) {
	hasMembership, err := d.hasAnyMembership(ctx)
	if err != nil {
		return "", nil, err
	}
	if hasMembership {
		clause, args := mailboxMembershipFilter(path, accounts)
		return clause + ruleActionExclusion(path), args, nil
	}
	clause, accountArgs := accountClause(accounts, "m.account_id")
	return `
            AND m.mailbox_path = ? COLLATE NOCASE ` + clause + ruleActionExclusion(path), append([]any{path}, accountArgs...), nil
}

// conversationRanking is Swift's `conversationRanking(columns:filter:)`: `candidates` holds columns and the
// conversation key, `ranked` adds recency_rank (1 for the conversation's newest message) and is_unread.
func conversationRanking(columns, filter string) string {
	return conversationRankingFrom(columns, "messages m", filter)
}

// conversationRankingFrom is conversationRanking over messages m joined from another source (a folder's copies).
func conversationRankingFrom(columns, from, filter string) string {
	return `candidates AS (
            SELECT ` + columns + `,
                ` + conversationKeySQL + ` AS conversation_key
            FROM ` + from + `
            WHERE ` + liveRow("m") + `
            ` + filter + `
        ), ranked AS (
            SELECT c.*,
                MAX(CASE WHEN c.is_seen = 0 THEN 1 ELSE 0 END)
                    OVER (PARTITION BY c.conversation_key) AS is_unread,
                ROW_NUMBER() OVER (
                    PARTITION BY c.conversation_key
                    ORDER BY c.sent_at DESC, c.id DESC
                ) AS recency_rank
            FROM candidates c
        )`
}

// ConversationMessage is a message and its conversation key.
type ConversationMessage struct {
	ID              string
	ConversationKey string
}

// InboxOlderThan is Swift `inboxMessageIDs(olderThan:keepUnread:keepStarred:accountFilter:)`: the Inbox
// conversations, as the list groups them, whose newest Inbox message was sent before cutoff; keepUnread leaves out a
// conversation with an unread Inbox message, keepStarred one with a starred one. Newest first.
func (d *DB) InboxOlderThan(
	ctx context.Context, cutoff float64, keepUnread, keepStarred bool, accounts store.AccountFilter,
) ([]ConversationMessage, error) {
	hasMembership, err := d.hasAnyMembership(ctx)
	if err != nil {
		return nil, err
	}
	from, filter, args := "messages m", "", []any(nil)
	if hasMembership {
		// The Inbox's copies drive it (membershipSource: exactly the list's messages), not a walk of every message.
		folder, folderArgs, where, whereArgs := membershipSource("INBOX", accounts)
		from = folder + "\n            CROSS JOIN messages m ON m.id = folder.message_id"
		filter, args = where+ruleActionExclusion("INBOX"), append(folderArgs, whereArgs...)
	} else if filter, args, err = d.listFilter(ctx, "INBOX", accounts); err != nil {
		return nil, err
	}
	keep := ""
	if keepUnread {
		keep += "AND is_unread = 0\n"
	}
	if keepStarred {
		keep += "AND is_starred = 0\n"
	}
	sqlText := `WITH ` + conversationRankingFrom("m.id, m.is_seen, m.is_flagged, m.sent_at", from, filter) + `, conversations AS (
            SELECT r.id, r.sent_at, r.conversation_key, r.is_unread,
                MAX(r.sent_at) OVER (PARTITION BY r.conversation_key) AS newest_sent_at,
                MAX(CASE WHEN r.is_flagged = 1 THEN 1 ELSE 0 END)
                    OVER (PARTITION BY r.conversation_key) AS is_starred
            FROM ranked r
        )
        SELECT id, conversation_key
        FROM conversations
        WHERE newest_sent_at < ?
        ` + keep + `ORDER BY sent_at DESC, id DESC`
	rows, err := d.query(ctx, sqlText, append(args, cutoff)...)
	if err != nil {
		return nil, fmt.Errorf("core store: older than: %w", err)
	}
	defer rows.Close()
	out := []ConversationMessage{}
	for rows.Next() {
		var m ConversationMessage
		if err := rows.Scan(&m.ID, &m.ConversationKey); err != nil {
			return nil, fmt.Errorf("core store: older than: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: older than: %w", err)
	}
	return out, nil
}

// CorrespondentMessage is one message of the correspondents' scan.
type CorrespondentMessage struct {
	From            string
	FromDisplayName *string
	To, Cc          string
	SentAt          *float64
	MailboxPath     string
}

// Correspondents is the scan of Swift `correspondentHistory(accountID:…)` (`recentCorrespondentsSQL`): the
// account's newest scanLimit live messages, read in two index-ordered branches that each stop at the limit (rows the
// account owns, and legacy rows without an account in one of its threads), merged newest first.
func (d *DB) Correspondents(ctx context.Context, accountID string, scanLimit int) ([]CorrespondentMessage, error) {
	scanLimit = max(0, scanLimit)
	rows, err := d.query(ctx, `SELECT from_email, from_display_name, to_emails, cc_emails, sent_at, mailbox_path
        FROM (
            SELECT * FROM (
                SELECT m.from_email, m.from_display_name, m.to_emails, m.cc_emails, m.sent_at, m.mailbox_path
                FROM messages m
                WHERE m.account_id = ? AND `+liveRow("m")+`
                ORDER BY m.sent_at DESC
                LIMIT ?
            )
            UNION ALL
            SELECT * FROM (
                SELECT m.from_email, m.from_display_name, m.to_emails, m.cc_emails, m.sent_at, m.mailbox_path
                FROM messages m
                JOIN threads t ON t.id = m.thread_id
                WHERE m.account_id IS NULL AND t.account_id = ? AND `+liveRow("m")+`
                ORDER BY m.sent_at DESC
                LIMIT ?
            )
        )
        ORDER BY sent_at DESC
        LIMIT ?`, accountID, scanLimit, accountID, scanLimit, scanLimit)
	if err != nil {
		return nil, fmt.Errorf("core store: correspondents: %w", err)
	}
	defer rows.Close()
	out := []CorrespondentMessage{}
	for rows.Next() {
		var m CorrespondentMessage
		var name sql.NullString
		var sentAt sql.NullFloat64
		if err := rows.Scan(&m.From, &name, &m.To, &m.Cc, &sentAt, &m.MailboxPath); err != nil {
			return nil, fmt.Errorf("core store: correspondents: %w", err)
		}
		m.FromDisplayName, m.SentAt = nullString(name), nullFloat(sentAt)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: correspondents: %w", err)
	}
	return out, nil
}

// UnsubscribeCandidate is a message and the account whose Inbox has it.
type UnsubscribeCandidate struct {
	MessageID, AccountID string
}

// UnsubscribeCandidates is Swift `inboxMessages(fromAddress:accountIDs:)`: the live messages from address with a copy
// in an Inbox of one of accountIDs (INBOX, or a folder whose special use is \Inbox), each with the least such
// account; newest first, then by id. The unary + keeps the planner on the sender's messages (messages_from_email),
// not every copy in the accounts.
func (d *DB) UnsubscribeCandidates(ctx context.Context, address string, accountIDs []string) ([]UnsubscribeCandidate, error) {
	accounts := sortedUnique(accountIDs)
	if address == "" || len(accounts) == 0 {
		return []UnsubscribeCandidate{}, nil
	}
	args := append(append([]any{address}, toArgs(accounts)...), `\Inbox`)
	rows, err := d.query(ctx, `SELECT m.id AS message_id, MIN(mm.account_id) AS account_id
            FROM messages m
            JOIN mailbox_messages mm ON mm.message_id = m.id
            LEFT JOIN mailboxes mb ON mb.account_id = mm.account_id AND mb.path = mm.mailbox_path
            WHERE `+liveRow("m")+`
              AND m.from_email = ? COLLATE NOCASE
              AND +mm.account_id IN (`+placeholders(len(accounts))+`)
              AND (mm.mailbox_path = 'INBOX' COLLATE NOCASE OR mb.special_use = ? COLLATE NOCASE)
            GROUP BY m.id
            ORDER BY COALESCE(m.sent_at, 0) DESC, m.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: unsubscribe candidates: %w", err)
	}
	defer rows.Close()
	out := []UnsubscribeCandidate{}
	for rows.Next() {
		var c UnsubscribeCandidate
		if err := rows.Scan(&c.MessageID, &c.AccountID); err != nil {
			return nil, fmt.Errorf("core store: unsubscribe candidates: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: unsubscribe candidates: %w", err)
	}
	return out, nil
}

// SiblingCopies says which of a conversation's messages a removal takes along (Swift `ConversationCopies`).
type SiblingCopies struct {
	// Kind is "mailbox" (Path, RequireMember), "ownMailbox" or "done" (Done, IncludingSent).
	Kind          string
	Path          string
	RequireMember bool
	Done          []store.DonePaths
	IncludingSent bool
}

// SiblingsLeftOut is what a removal never takes along (Swift `ConversationLeftOut`): a copy in one of an account's
// Folders (by account), or mail from one of OwnAddresses.
type SiblingsLeftOut struct {
	Folders      map[string][]string
	OwnAddresses []string
}

// Sibling is a message taken along, with the copy of it that was matched.
type Sibling struct {
	ID, MailboxPath string
}

type siblingWanted struct {
	id, conversationKey string
	account, thread     *string
	ownPath             string
}

// ConversationSiblings is Swift `conversationSiblings(of:in:leavingOut:)` before its Sync Node copy check: the other
// messages of each message's conversation that copies names, in the message's own account, each with its copy there.
// Messages that take nothing along are absent.
func (d *DB) ConversationSiblings(
	ctx context.Context, messageIDs []string, copies SiblingCopies, leftOut SiblingsLeftOut,
) (map[string][]Sibling, error) {
	ids := sortedUnique(messageIDs)
	result := map[string][]Sibling{}
	if len(ids) == 0 {
		return result, nil
	}
	var wanted []siblingWanted
	for start := 0; start < len(ids); start += splitIDChunk {
		chunk := ids[start:min(start+splitIDChunk, len(ids))]
		rows, err := d.query(ctx, `SELECT m.id, m.account_id, m.thread_id, `+conversationKeySQL+` AS conversation_key,
                CASE
                    WHEN EXISTS (
                        SELECT 1 FROM mailbox_messages own
                        WHERE own.message_id = m.id AND own.mailbox_path = 'INBOX' COLLATE NOCASE
                    ) THEN 'INBOX'
                    WHEN EXISTS (
                        SELECT 1 FROM mailbox_messages own
                        WHERE own.message_id = m.id AND own.mailbox_path = m.mailbox_path
                    ) THEN m.mailbox_path
                    ELSE COALESCE((
                        SELECT own.mailbox_path FROM mailbox_messages own
                        WHERE own.message_id = m.id ORDER BY own.mailbox_path LIMIT 1
                    ), m.mailbox_path)
                END AS own_path
            FROM messages m WHERE m.id IN (`+placeholders(len(chunk))+`) AND `+visible("m"), toArgs(chunk)...)
		if err != nil {
			return nil, fmt.Errorf("core store: conversation siblings: %w", err)
		}
		for rows.Next() {
			var w siblingWanted
			var account, thread sql.NullString
			if err := rows.Scan(&w.id, &account, &thread, &w.conversationKey, &w.ownPath); err != nil {
				rows.Close()
				return nil, fmt.Errorf("core store: conversation siblings: %w", err)
			}
			w.account, w.thread = nullString(account), nullString(thread)
			wanted = append(wanted, w)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("core store: conversation siblings: %w", err)
		}
	}
	always, alwaysArgs := siblingsLeftOutClause(leftOut)
	switch copies.Kind {
	case "mailbox":
		if err := d.collectSiblings(ctx, wanted, copies.Path, copies.RequireMember, always, alwaysArgs, result); err != nil {
			return nil, err
		}
	case "ownMailbox":
		var paths []string
		byPath := map[string][]siblingWanted{}
		for _, w := range wanted {
			if _, seen := byPath[w.ownPath]; !seen {
				paths = append(paths, w.ownPath)
			}
			byPath[w.ownPath] = append(byPath[w.ownPath], w)
		}
		for _, path := range paths {
			if err := d.collectSiblings(ctx, byPath[path], path, false, always, alwaysArgs, result); err != nil {
				return nil, err
			}
		}
	case "done":
		for _, account := range copies.Done {
			var rows []siblingWanted
			for _, w := range wanted {
				if w.account != nil && *w.account == account.AccountID {
					rows = append(rows, w)
				}
			}
			if len(rows) == 0 {
				continue
			}
			kept := slices.Clone(account.Excluded)
			if !copies.IncludingSent && account.Sent != nil {
				kept = append(kept, *account.Sent)
			}
			// The unary + keeps the planner on the threads' messages, not the account's.
			narrowing := `
                AND +m.account_id = ?
                AND NOT EXISTS (
                    SELECT 1 FROM mailbox_messages other
                    WHERE other.message_id = m.id AND other.account_id = m.account_id
                      AND other.mailbox_path COLLATE NOCASE IN (` + placeholders(len(kept)) + `)
                )
                ` + always
			args := append(append([]any{account.AccountID}, toArgs(kept)...), alwaysArgs...)
			if err := d.collectSiblings(ctx, rows, account.Archive, false, narrowing, args, result); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("core store: conversation siblings: unknown copies %q", copies.Kind)
	}
	return result, nil
}

// siblingsLeftOutClause is Swift's `leftOutClause`: the SQL (over m) that keeps leftOut's messages from being taken
// along, with a Draft-flagged copy always left out (a Node mirror's Drafts may have no folder role).
func siblingsLeftOutClause(leftOut SiblingsLeftOut) (string, []any) {
	copyClause := "LOWER(other.flags) LIKE '%draft%'"
	var args []any
	accounts := make([]string, 0, len(leftOut.Folders))
	for account, paths := range leftOut.Folders {
		if len(paths) > 0 {
			accounts = append(accounts, account)
		}
	}
	slices.Sort(accounts)
	for _, account := range accounts {
		paths := leftOut.Folders[account]
		copyClause += " OR (other.account_id = ? AND other.mailbox_path COLLATE NOCASE IN (" + placeholders(len(paths)) + "))"
		args = append(append(args, account), toArgs(paths)...)
	}
	clause := `AND NOT EXISTS (
                SELECT 1 FROM mailbox_messages other
                WHERE other.message_id = m.id AND other.account_id = m.account_id AND (` + copyClause + `)
            )
`
	if own := sortedUnique(leftOut.OwnAddresses); len(own) > 0 {
		clause += "AND m.from_email COLLATE NOCASE NOT IN (" + placeholders(len(own)) + ")"
		args = append(args, toArgs(own)...)
	}
	return clause, args
}

// collectSiblings is Swift's `collectSiblings`: each of wanted's conversation's other messages in path (as the
// folder's list has them, cut down by narrowing), its own excluded, each with its copy there. Outside the Inbox a
// legacy thread acts per message: it groups by subject, which there can be anything.
func (d *DB) collectSiblings(
	ctx context.Context, wanted []siblingWanted, path string, requireMember bool,
	narrowing string, narrowingArgs []any, result map[string][]Sibling,
) error {
	inbox := isInbox(path)
	threadSet := map[string]bool{}
	var kept []siblingWanted
	for _, w := range wanted {
		if !inbox && w.thread != nil && strings.HasPrefix(*w.thread, "thr_uid_") {
			continue
		}
		kept = append(kept, w)
		if w.thread != nil {
			threadSet[*w.thread] = true
		}
	}
	if len(threadSet) == 0 {
		return nil
	}
	var plain []string
	for thread := range threadSet {
		if !strings.HasPrefix(thread, "thr_uid_") {
			plain = append(plain, thread)
		}
	}
	slices.Sort(plain)
	hasLegacy := len(plain) != len(threadSet)
	filter, filterArgs, err := d.listFilter(ctx, path, store.AllAccounts())
	if err != nil {
		return err
	}
	threads := "AND m.thread_id IN (" + placeholders(len(plain)) + ")"
	if hasLegacy {
		threads = "AND (m.thread_id IN (" + placeholders(len(plain)) + ") OR m.thread_id LIKE 'thr\\_uid\\_%' ESCAPE '\\')"
	}
	args := append(append(slices.Clone(filterArgs), narrowingArgs...), toArgs(plain)...)
	rows, err := d.query(ctx, `WITH `+conversationRanking("m.id, m.is_seen, m.sent_at, m.account_id",
		filter+"\n"+narrowing+"\n"+threads)+`
        SELECT id, account_id, conversation_key FROM candidates ORDER BY sent_at DESC, id DESC`, args...)
	if err != nil {
		return fmt.Errorf("core store: conversation siblings: %w", err)
	}
	type conversation struct{ account, key string }
	members := map[conversation][]string{}
	var found []string
	for rows.Next() {
		var id, key string
		var account sql.NullString
		if err := rows.Scan(&id, &account, &key); err != nil {
			rows.Close()
			return fmt.Errorf("core store: conversation siblings: %w", err)
		}
		c := conversation{key: key}
		if account.Valid {
			c.account = "\x00" + account.String // a NULL account is its own group
		}
		members[c] = append(members[c], id)
		found = append(found, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("core store: conversation siblings: %w", err)
	}
	// The copy's own spelling, which an action names; a store without copies has only the asked path.
	copies := map[string]string{}
	for start := 0; start < len(found); start += splitIDChunk {
		chunk := found[start:min(start+splitIDChunk, len(found))]
		rows, err := d.query(ctx, `SELECT message_id, mailbox_path FROM mailbox_messages
            WHERE mailbox_path = ? COLLATE NOCASE AND message_id IN (`+placeholders(len(chunk))+`) AND `+visible(""),
			append([]any{path}, toArgs(chunk)...)...)
		if err != nil {
			return fmt.Errorf("core store: conversation siblings: %w", err)
		}
		for rows.Next() {
			var id, copyPath string
			if err := rows.Scan(&id, &copyPath); err != nil {
				rows.Close()
				return fmt.Errorf("core store: conversation siblings: %w", err)
			}
			if _, seen := copies[id]; !seen {
				copies[id] = copyPath
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("core store: conversation siblings: %w", err)
		}
	}
	for _, w := range kept {
		c := conversation{key: w.conversationKey}
		if w.account != nil {
			c.account = "\x00" + *w.account
		}
		group := members[c]
		if requireMember && !slices.Contains(group, w.id) {
			continue
		}
		var others []Sibling
		for _, id := range group {
			if id == w.id {
				continue
			}
			copyPath, ok := copies[id]
			if !ok {
				copyPath = path
			}
			others = append(others, Sibling{ID: id, MailboxPath: copyPath})
		}
		if len(others) > 0 {
			result[w.id] = others
		}
	}
	return nil
}

// attachmentsFromWhere is Swift's `recentAttachmentMessagesSQL`: the live messages of the accounts (the account_id
// column) from the sender that carry a stored attachment.
func attachmentsFromWhere(filter MessagesFilter) (string, []any) {
	accounts := sortedUnique(filter.AccountIDs)
	if filter.Sender == "" || len(accounts) == 0 {
		return `0`, nil
	}
	return `m.from_email = ? COLLATE NOCASE AND ` + liveRow("m") + ` AND m.account_id IN (` + placeholders(len(accounts)) + `)
              AND EXISTS (SELECT 1 FROM incoming_message_attachments a WHERE a.message_id = m.id)`,
		append([]any{filter.Sender}, toArgs(accounts)...)
}
