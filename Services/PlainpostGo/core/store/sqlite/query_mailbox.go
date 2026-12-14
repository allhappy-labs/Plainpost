package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The store's read queries (store.Reads). Each mirrors the Swift SQLiteMailStore method its comment names: the
// same predicates, the same order and the same decoding, so a list read through the core matches the GRDB read
// row for row (testdata/query-fixture-*.json pins that against Swift's own output). Where a query's plan differs
// from Swift's, the comment says why and the result doesn't change.

var _ store.Reads = (*DB)(nil)

// accountClause is Swift's `MailboxAccountFilter.sql(column:)`: nothing for every account, `AND 0` for none,
// else `AND column IN (…)` over the sorted ids.
func accountClause(filter store.AccountFilter, column string) (string, []any) {
	if filter.All {
		return "", nil
	}
	ids := sortedUnique(filter.IDs)
	if len(ids) == 0 {
		return "AND 0", nil
	}
	return "AND " + column + " IN (" + placeholders(len(ids)) + ")", toArgs(ids)
}

// The dense lists walk the date index over every account's messages (messages_mailbox_list_page) and keep the
// rows of the accounts asked for. A list of one account whose mail is a small or old part of the store walked
// past everyone else's mail to fill its page (ST-6: a Done page went from 18 ms to 704 ms). With exactly one
// account the walk is that account's own date index instead: the same rows in the same order (sent_at DESC with
// NULL last from the index, id DESC among equal times from a sort of those few rows), stopping at the page.
var (
	denseWalk           = "FROM messages m\n            WHERE " + liveRow("m")
	denseWalkOneAccount = "FROM messages m INDEXED BY messages_account_sent_at\n            WHERE " + liveRow("m") + " AND m.account_id = "
)

// walkOneAccount turns a dense list's walk into account's own, where account is the SQL for its ID.
func walkOneAccount(sqlText, account string) string {
	if !strings.Contains(sqlText, denseWalk) {
		panic("core store: a dense list without the date walk")
	}
	return strings.Replace(sqlText, denseWalk, denseWalkOneAccount+account, 1)
}

// oneAccount is the filter's account when it names exactly one.
func oneAccount(filter store.AccountFilter) (string, bool) {
	if filter.All {
		return "", false
	}
	if ids := sortedUnique(filter.IDs); len(ids) == 1 {
		return ids[0], true
	}
	return "", false
}

func sortedUnique(values []string) []string {
	out := slices.Clone(values)
	slices.Sort(out)
	return slices.Compact(out)
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func toArgs(values []string) []any {
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return args
}

func boundedLimit(limit int) int { return max(limit, 1) }

// isInbox is Swift's `caseInsensitiveCompare("INBOX") == .orderedSame`.
func isInbox(path string) bool { return strings.EqualFold(path, "INBOX") && len(path) == 5 }

// trimQuery is Swift's `trimmingCharacters(in: .whitespacesAndNewlines)`.
func trimQuery(query string) string { return strings.TrimFunc(query, unicode.IsSpace) }

// searchPattern is Swift's `mailboxSearchPattern`.
func searchPattern(query string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(query)
	return "%" + escaped + "%"
}

// searchClause is the list search over alias's sender, subject and preview, with its four arguments.
func searchClause(query, alias string) (string, []any) {
	query = trimQuery(query)
	if query == "" {
		return "", nil
	}
	pattern := searchPattern(query)
	clause := fmt.Sprintf(`
            AND (
                %[1]sfrom_email LIKE ? ESCAPE '\' COLLATE NOCASE OR
                COALESCE(%[1]sfrom_display_name, '') LIKE ? ESCAPE '\' COLLATE NOCASE OR
                %[1]ssubject LIKE ? ESCAPE '\' COLLATE NOCASE OR
                %[1]spreview LIKE ? ESCAPE '\' COLLATE NOCASE
            )`, alias)
	return clause, []any{pattern, pattern, pattern, pattern}
}

// Swift's `nodeBulkHiddenExclusion`: every list leaves out a message a pending Node bulk job hides.
const nodeBulkHiddenExclusion = `
        AND NOT EXISTS (SELECT 1 FROM node_bulk_hidden bh WHERE bh.message_id = m.id)`

// inboxRuleExclusion: the Inbox leaves out what an unreleased Skip Inbox or Move to Junk rule action holds, and
// what a Direct account's snooze on this device holds until it ends (P6-d1g, decision 19).
const inboxRuleExclusion = `
        AND NOT EXISTS (
            SELECT 1 FROM mail_rule_message_actions ra
            WHERE ra.message_id = m.id AND ra.action IN ('skipInbox', 'moveToJunk') AND ra.released_at IS NULL
        )` + directSnoozeExclusion

// ruleActionExclusion is Swift's `nodeBulkHiddenExclusion` plus, for the Inbox, the rule hold.
func ruleActionExclusion(path string) string {
	if isInbox(path) {
		return nodeBulkHiddenExclusion + inboxRuleExclusion
	}
	return nodeBulkHiddenExclusion
}

// listColumns are the columns `decodeMailboxListMessage` reads, over `messages m`.
const listColumns = `m.id, m.thread_id, m.from_email, m.from_display_name,
                m.subject, m.preview, m.smart_category, m.smart_priority,
                m.smart_requires_action, m.smart_confidence, m.labels_json, m.is_seen, m.is_flagged,
                m.mailbox_path, m.is_deleted, m.sent_at`

func (d *DB) hasAnyMembership(ctx context.Context) (bool, error) {
	var found bool
	err := d.queryRow(ctx, planProbe+`SELECT EXISTS(SELECT 1 FROM mailbox_messages LIMIT 1)`).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("core store: %w", err)
	}
	return found, nil
}

// MailboxPage is one page of a mailbox list (store.Reads).
func (d *DB) MailboxPage(ctx context.Context, q store.MailboxQuery) ([]store.MailboxListMessage, error) {
	switch q.Kind {
	case store.ListMailbox, store.ListFolder, store.ListFlagged, store.ListSent, store.ListDone:
		return d.walkList(ctx, q, listWalk{}, boundedLimit(q.Limit))
	case store.ListLabel, store.ListMuted, store.ListContact:
		return d.walkList(ctx, q, listWalk{}, boundedLimit(q.Limit))
	case store.ListSmartInbox:
		return d.smartInboxListMessages(ctx, boundedLimit(q.Limit))
	default:
		return nil, fmt.Errorf("core store: unknown mailbox list kind %d", q.Kind)
	}
}

// MailboxCount is the size of a ListMailbox or ListSent list (store.Reads), or the Starred rows of a ListFlagged one.
func (d *DB) MailboxCount(ctx context.Context, q store.MailboxQuery) (int, error) {
	switch q.Kind {
	case store.ListFlagged:
		return d.flaggedConversationCount(ctx, q.Accounts, q.ExcludedPaths)
	case store.ListMailbox:
		return d.mailboxListMessageCount(ctx, q.Path, q.Accounts, q.Query)
	case store.ListSent:
		return d.sentListMessageCount(ctx, q.Accounts, q.SentMailboxes, q.Query)
	default:
		return 0, fmt.Errorf("core store: mailbox list kind %d has no count", q.Kind)
	}
}

// mailboxMembershipFilter is the membership test of `mailboxListMessages` (and Swift's `mailboxFilter`): a
// membership of the path in a filtered account, and with a filter, the message's own account's. The unary + keeps
// the planner on the date walk (messages_mailbox_list_page) rather than an account's messages; it changes nothing
// else.
func mailboxMembershipFilter(path string, accounts store.AccountFilter) (string, []any) {
	clause, values := accountClause(accounts, "mm.account_id")
	canonical := ""
	if !accounts.All {
		canonical = "AND +m.account_id = mm.account_id"
	}
	sqlText := fmt.Sprintf(`
            AND EXISTS (
                SELECT 1
                FROM mailbox_messages mm
                WHERE mm.message_id = m.id
                  AND mm.mailbox_path = ? COLLATE NOCASE
                  %s
                  %s
            )`, clause, canonical)
	return sqlText, append([]any{path}, values...)
}

// membershipSource is mailboxMembershipFilter turned around, so the path's memberships drive the read through
// mailbox_messages_path_account instead of a walk over every message: a subquery `folder(message_id)` of the
// messages with a membership of the path in a filtered account, and the WHERE terms over `messages m` that keep
// exactly mailboxMembershipFilter's messages. With a filter, Swift's EXISTS over a membership in a filtered
// account that is also the message's own is "the message's account is filtered, and it has a membership of the
// path in its own account"; the folder list only narrows to messages with some filtered membership, which that
// implies.
func membershipSource(path string, accounts store.AccountFilter) (from string, fromArgs []any, where string, whereArgs []any) {
	clause, values := accountClause(accounts, "account_id")
	from = `(
                SELECT DISTINCT message_id FROM mailbox_messages
                WHERE mailbox_path = ? COLLATE NOCASE ` + clause + `
            ) folder`
	fromArgs = append([]any{path}, values...)
	if accounts.All {
		return from, fromArgs, "", nil
	}
	ownClause, ownValues := accountClause(accounts, "m.account_id")
	where = `
            ` + ownClause + `
            AND EXISTS (
                SELECT 1 FROM mailbox_messages mm
                WHERE mm.message_id = m.id AND mm.account_id = m.account_id
                  AND mm.mailbox_path = ? COLLATE NOCASE
            )`
	return from, fromArgs, where, append(ownValues, path)
}

// isSparse is Swift `folderListMessages`' test, for any account filter: fewer than sparseFolderFactor memberships
// of the path per row asked for. A sparse list reads its memberships and sorts them; a fuller one fills its page
// early in the date walk.
func (d *DB) isSparse(ctx context.Context, path string, accounts store.AccountFilter, limit int) (bool, error) {
	bound := limit * sparseFolderFactor
	if bound/sparseFolderFactor != limit {
		return false, nil
	}
	clause, values := accountClause(accounts, "account_id")
	var members int
	err := d.queryRow(ctx, planProbe+`SELECT COUNT(*) FROM (
            SELECT 1 FROM mailbox_messages
            WHERE mailbox_path = ? COLLATE NOCASE `+clause+`
            LIMIT ?
        )`, append(append([]any{path}, values...), bound)...).Scan(&members)
	if err != nil {
		return false, fmt.Errorf("core store: folder size: %w", err)
	}
	return members < bound, nil
}

// mailboxListMessages is Swift `mailboxListMessages(inMailboxPath:accountFilter:limit:query:split: nil)`: the
// messages with a copy in path, newest first. A store without any membership (Swift's legacy rows) reads the
// messages' own path. Swift always walks the date index; a sparse list here reads its memberships instead (the
// same rows, in the same order). w is the walk (listWalk): MailboxPage's, or a MailboxRows page's or members'.
func (d *DB) mailboxListMessages(
	ctx context.Context, path string, accounts store.AccountFilter, limit int, query string, w listWalk,
) ([]store.MailboxListMessage, error) {
	search, searchArgs := searchClause(query, "m.")
	hasMembership, err := d.hasAnyMembership(ctx)
	if err != nil {
		return nil, err
	}
	if hasMembership {
		sparse := false
		if !w.isMembers() {
			if sparse, err = d.isSparse(ctx, path, accounts, w.strategyLimit(limit)); err != nil {
				return nil, err
			}
		}
		if !w.isMembers() && d.pick(sparse) == strategySparse {
			from, args, where, whereArgs := membershipSource(path, accounts)
			tail, tailArgs := w.tail("m.", limit, "")
			// CROSS JOIN keeps the memberships the outer loop.
			sqlText := `SELECT ` + listColumns + `, m.account_id AS owner_account_id
            FROM ` + from + `
            CROSS JOIN messages m ON m.id = folder.message_id
            WHERE ` + liveRow("m") + where + ruleActionExclusion(path) + search + tail
			args = append(append(append(args, whereArgs...), searchArgs...), tailArgs...)
			return d.queryList(ctx, sqlText, args...)
		}
		membership, args := mailboxMembershipFilter(path, accounts)
		tail, tailArgs := w.tail("m.", limit, "")
		sqlText := `SELECT ` + listColumns + `, m.account_id AS owner_account_id
            FROM messages m
            WHERE ` + liveRow("m") + membership + ruleActionExclusion(path) + search + tail
		if account, one := oneAccount(accounts); one && !w.isMembers() {
			sqlText, args = walkOneAccount(sqlText, "?"), append([]any{account}, args...)
		}
		args = append(append(args, searchArgs...), tailArgs...)
		return d.queryList(ctx, sqlText, args...)
	}
	clause, accountArgs := accountClause(accounts, "account_id")
	tail, tailArgs := w.tail("m.", limit, "ORDER BY COALESCE(sent_at, 0) DESC, id DESC")
	sqlText := `SELECT ` + listColumns + `, m.account_id AS owner_account_id
            FROM messages m
            WHERE mailbox_path = ? COLLATE NOCASE AND ` + liveRow("") + `
            ` + clause + ruleActionExclusion(path) + search + tail
	args := append(append(append([]any{path}, accountArgs...), searchArgs...), tailArgs...)
	return d.queryList(ctx, sqlText, args...)
}

// mailboxListMessageCount is Swift `mailboxListMessageCount(inMailboxPath:accountFilter:query:split: nil)`.
func (d *DB) mailboxListMessageCount(
	ctx context.Context, path string, accounts store.AccountFilter, query string,
) (int, error) {
	search, searchArgs := searchClause(query, "m.")
	hasMembership, err := d.hasAnyMembership(ctx)
	if err != nil {
		return 0, err
	}
	var sqlText string
	var args []any
	if hasMembership {
		// Swift's COUNT(DISTINCT m.id) over the join counts the messages membershipSource keeps.
		from, fromArgs, where, whereArgs := membershipSource(path, accounts)
		sqlText = `SELECT COUNT(*)
            FROM ` + from + `
            CROSS JOIN messages m ON m.id = folder.message_id
            WHERE ` + liveRow("m") + where + ruleActionExclusion(path) + search
		args = append(append(fromArgs, whereArgs...), searchArgs...)
	} else {
		clause, accountArgs := accountClause(accounts, "account_id")
		sqlText = `SELECT COUNT(*)
            FROM messages m
            WHERE mailbox_path = ? COLLATE NOCASE AND ` + liveRow("") + `
            ` + clause + ruleActionExclusion(path) + search
		args = append(append([]any{path}, accountArgs...), searchArgs...)
	}
	var count int
	if err := d.queryRow(ctx, sqlText, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("core store: mailbox count: %w", err)
	}
	return count, nil
}

// sparseFolderFactor is Swift's `sparseFolderFactor`: a folder with fewer than this many memberships per row
// asked for is read from its memberships instead of the date walk.
const sparseFolderFactor = 20

// folderListMessages is Swift `folderListMessages(accountID:mailboxPath:limit:)`.
func (d *DB) folderListMessages(
	ctx context.Context, accountID, path string, limit int, w listWalk,
) ([]store.MailboxListMessage, error) {
	if w.isMembers() {
		// The memberships of the conversations asked for: every row of the list reads as the dense walk's.
		return d.mailboxListMessages(ctx, path, store.OnlyAccounts(accountID), limit, "", w)
	}
	sizeLimit := w.strategyLimit(limit)
	sparseBound := sizeLimit * sparseFolderFactor
	if sparseBound/sparseFolderFactor != sizeLimit {
		sparseBound = int(^uint(0) >> 1)
	}
	var members int
	err := d.queryRow(ctx, planProbe+`SELECT COUNT(*) FROM (
            SELECT 1 FROM mailbox_messages
            WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
            LIMIT ?
        )`, accountID, path, sparseBound).Scan(&members)
	if err != nil {
		return nil, fmt.Errorf("core store: folder size: %w", err)
	}
	if members >= sparseBound {
		return d.mailboxListMessages(ctx, path, store.OnlyAccounts(accountID), limit, "", w)
	}
	if members == 0 {
		hasMembership, err := d.hasAnyMembership(ctx)
		if err != nil {
			return nil, err
		}
		if hasMembership {
			return []store.MailboxListMessage{}, nil
		}
		return d.mailboxListMessages(ctx, path, store.OnlyAccounts(accountID), limit, "", w)
	}
	exclusion := nodeBulkHiddenExclusion
	if isInbox(path) {
		exclusion += inboxRuleExclusion
	}
	tail, tailArgs := w.tail("m.", limit, "")
	// CROSS JOIN keeps the memberships the outer loop, so the planner never swaps back to the date scan.
	return d.queryList(ctx, `SELECT `+listColumns+`, m.account_id AS owner_account_id
            FROM (
                SELECT DISTINCT message_id FROM mailbox_messages
                WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
            ) folder
            CROSS JOIN messages m ON m.id = folder.message_id
            WHERE `+liveRow("m")+` AND m.account_id = ?`+exclusion+tail,
		append([]any{accountID, path, accountID}, tailArgs...)...)
}

// flaggedListMessages is Swift `flaggedListMessages(accountFilter:limit:)`. The core's partial index
// messages_flagged_page serves its date walk. excluded (MailboxQuery.ExcludedPaths, issue 97) leaves out the messages
// whose own path is one of their account's paths there.
func (d *DB) flaggedListMessages(
	ctx context.Context, accounts store.AccountFilter, excluded []store.AccountPaths, limit int, w listWalk,
) ([]store.MailboxListMessage, error) {
	clause, args := accountClause(accounts, "m.account_id")
	without, withoutArgs := excludedPathsClause(excluded)
	tail, tailArgs := w.tail("m.", limit, "")
	return d.queryList(ctx, `SELECT `+listColumns+`, m.account_id AS owner_account_id
            FROM messages m
            WHERE `+liveRow("m")+` AND m.is_flagged = 1
            `+clause+nodeBulkHiddenExclusion+without+tail, append(append(args, withoutArgs...), tailArgs...)...)
}

// flaggedConversationCount is how many rows `MailboxRows{list: flagged, grouping: newest}` lists (the Starred mailbox,
// issue 108): the conversations holding a starred message the walk would list, each once under the rows' key
// (rowKeyOf), counted from the messages' thread, id and subject alone, without paging the rows.
func (d *DB) flaggedConversationCount(ctx context.Context, accounts store.AccountFilter, excluded []store.AccountPaths) (int, error) {
	clause, args := accountClause(accounts, "m.account_id")
	without, withoutArgs := excludedPathsClause(excluded)
	rows, err := d.query(ctx, `SELECT m.thread_id, m.id, m.subject
            FROM messages m
            WHERE `+liveRow("m")+` AND m.is_flagged = 1
            `+clause+nodeBulkHiddenExclusion+without, append(args, withoutArgs...)...)
	if err != nil {
		return 0, fmt.Errorf("core store: flagged count: %w", err)
	}
	defer rows.Close()
	seen := map[string]struct{}{}
	for rows.Next() {
		var (
			thread  sql.NullString
			id, sub string
		)
		if err := rows.Scan(&thread, &id, &sub); err != nil {
			return 0, fmt.Errorf("core store: flagged count: %w", err)
		}
		seen[conversationKey(nullString(thread), id, sub)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("core store: flagged count: %w", err)
	}
	return len(seen), nil
}

// excludedPathsClause is MailboxQuery.ExcludedPaths over `messages m`: no message whose own path is one of its
// account's paths, compared as COLLATE NOCASE does (ASCII). The pairs travel as one JSON parameter, so any number
// of them is one statement.
func excludedPathsClause(excluded []store.AccountPaths) (string, []any) {
	var pairs [][2]string
	for _, entry := range excluded {
		for _, path := range entry.Paths {
			pairs = append(pairs, [2]string{entry.AccountID, path})
		}
	}
	if len(pairs) == 0 {
		return "", nil
	}
	data, err := json.Marshal(pairs)
	if err != nil { // strings always encode
		panic(err)
	}
	return `
            AND NOT EXISTS (
                SELECT 1 FROM json_each(?) x
                WHERE json_extract(x.value, '$[0]') = m.account_id
                  AND json_extract(x.value, '$[1]') = m.mailbox_path COLLATE NOCASE
            )`, []any{string(data)}
}

// sentAccounts is Swift's `FROM accounts a … AND a.id IN (…)` without the accounts table: the given Sent
// folders of the filtered accounts, one per account, as a VALUES list `a(id, sent_mailbox)`.
func sentAccounts(accounts store.AccountFilter, sent []store.SentMailbox) (string, []any) {
	seen := map[string]bool{}
	var rows []string
	var args []any
	for _, s := range sent {
		if seen[s.AccountID] || !accounts.Covers(s.AccountID) {
			continue
		}
		seen[s.AccountID] = true
		rows = append(rows, "(?, ?)")
		args = append(args, s.AccountID, s.Path)
	}
	if len(rows) == 0 {
		return "", nil
	}
	return "WITH a(id, sent_mailbox) AS (VALUES " + strings.Join(rows, ", ") + ")\n", args
}

// sentFrom is the body of Swift's Sent list and count: messages with a membership in their account's Sent
// folder, Direct accounts only, without a local copy of a send still in flight.
var sentFrom = `
            FROM a
            JOIN messages m ON m.account_id = a.id
            JOIN mailbox_messages mm ON mm.message_id = m.id
                AND mm.account_id = a.id
                AND mm.mailbox_path = a.sent_mailbox COLLATE NOCASE
            LEFT JOIN account_mail_sources source ON source.account_id = a.id
            WHERE ` + liveRow("m") + ` AND (source.kind IS NULL OR source.kind = 'direct')
              AND NOT EXISTS (
                  SELECT 1 FROM direct_send_intents intent
                  WHERE intent.account_id = a.id
                    AND m.rfc_message_id = '<' || intent.draft_id || '@plainpost.local>'
                    AND intent.state <> 'sent'
                    AND NOT EXISTS (
                        SELECT 1 FROM mailbox_messages remote
                        WHERE remote.message_id = m.id AND remote.account_id = a.id
                          AND remote.mailbox_path = a.sent_mailbox COLLATE NOCASE
                          AND remote.uid_validity > 0 AND remote.uid > 0
                    )
              )`

// sentListMessages is Swift `sentMailboxListMessages(accountFilter:limit:query:)`. Swift reads every Sent
// membership and sorts them (DISTINCT, then ORDER BY); a fuller Sent folder here walks the date index instead and
// stops at the page (sentDenseSQL), with the same rows.
func (d *DB) sentListMessages(
	ctx context.Context, accounts store.AccountFilter, sent []store.SentMailbox, limit int, query string, w listWalk,
) ([]store.MailboxListMessage, error) {
	with, args := sentAccounts(accounts, sent)
	if with == "" {
		return []store.MailboxListMessage{}, nil
	}
	search, searchArgs := searchClause(query, "m.")
	tail, tailArgs := w.tail("m.", limit, "")
	sizeLimit := w.strategyLimit(limit)
	bound := sizeLimit * sparseFolderFactor
	var members int
	if w.isMembers() {
		members = bound // the dense statement: the planner reads the conversations' messages by thread
	} else if bound/sparseFolderFactor == sizeLimit {
		err := d.queryRow(ctx, planProbe+with+`SELECT COUNT(*) FROM (
                SELECT 1 FROM a JOIN mailbox_messages mm
                    ON mm.mailbox_path = a.sent_mailbox COLLATE NOCASE AND mm.account_id = a.id
                LIMIT ?
            )`, append(slices.Clone(args), bound)...).Scan(&members)
		if err != nil {
			return nil, fmt.Errorf("core store: sent size: %w", err)
		}
	}
	if !w.isMembers() && d.pick(members < bound) == strategySparse {
		return d.queryList(ctx, with+`SELECT DISTINCT `+listColumns+`, a.id AS owner_account_id`+sentFrom+search+tail,
			append(append(args, searchArgs...), tailArgs...)...)
	}
	dense := sentDenseSQL
	if len(args) == 2 && !w.isMembers() {
		dense = walkOneAccount(dense, "(SELECT id FROM a)") // one row in a: one account
	}
	return d.queryList(ctx, with+dense+search+tail, append(append(args, searchArgs...), tailArgs...)...)
}

// sentDenseSQL is sentFrom over the date walk. Each message has one account, so Swift's DISTINCT rows are its
// messages, once each: a message with a Sent membership of its own account (the join), of a Direct account (the
// LEFT JOIN's `kind IS NULL OR 'direct'`: kind is NOT NULL, and account_id is the source's key), without a send
// in flight. The unary + keeps the walk on messages_mailbox_list_page.
var sentDenseSQL = `SELECT ` + listColumns + `, m.account_id AS owner_account_id
            FROM messages m
            WHERE ` + liveRow("m") + `
              AND EXISTS (
                  SELECT 1 FROM a JOIN mailbox_messages mm ON mm.message_id = m.id
                      AND mm.account_id = a.id AND mm.mailbox_path = a.sent_mailbox COLLATE NOCASE
                  WHERE a.id = +m.account_id
              )
              AND NOT EXISTS (
                  SELECT 1 FROM account_mail_sources source
                  WHERE source.account_id = m.account_id AND source.kind <> 'direct'
              )
              AND NOT EXISTS (
                  SELECT 1 FROM direct_send_intents intent
                  WHERE intent.account_id = m.account_id
                    AND m.rfc_message_id = '<' || intent.draft_id || '@plainpost.local>'
                    AND intent.state <> 'sent'
                    AND NOT EXISTS (
                        SELECT 1 FROM mailbox_messages remote JOIN a ON a.id = remote.account_id
                        WHERE remote.message_id = m.id AND remote.account_id = m.account_id
                          AND remote.mailbox_path = a.sent_mailbox COLLATE NOCASE
                          AND remote.uid_validity > 0 AND remote.uid > 0
                    )
              )`

// sentListMessageCount is Swift `sentMailboxListMessageCount(accountFilter:query:)`.
func (d *DB) sentListMessageCount(
	ctx context.Context, accounts store.AccountFilter, sent []store.SentMailbox, query string,
) (int, error) {
	with, args := sentAccounts(accounts, sent)
	if with == "" {
		return 0, nil
	}
	search, searchArgs := searchClause(query, "m.")
	var count int
	err := d.queryRow(ctx, with+`SELECT COUNT(DISTINCT m.id)`+sentFrom+search,
		append(args, searchArgs...)...).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("core store: sent count: %w", err)
	}
	return count, nil
}

// doneListMessages is Swift `doneListMessages(paths:limit:)`: the accounts' conversations with a copy in their
// archive, none of whose live messages has a copy in an excluded folder, and which aren't sent mail alone;
// newest first, one row per conversation. Swift ranks every archived message (doneListSQL); a fuller archive
// here walks the date index and keeps a conversation's first candidate (doneDenseSQL), with the same rows.
func (d *DB) doneListMessages(ctx context.Context, paths []store.DonePaths, limit int, w listWalk) ([]store.MailboxListMessage, error) {
	if len(paths) == 0 {
		return []store.MailboxListMessage{}, nil
	}
	var args, excludedArgs []any
	excludedCount := 0
	accountIDs := map[string]bool{}
	for _, p := range paths {
		var sent any
		if p.Sent != nil {
			sent = *p.Sent
		}
		accountIDs[p.AccountID] = true
		args = append(args, p.AccountID, p.Archive, sent)
		for _, e := range p.Excluded {
			excludedArgs = append(excludedArgs, p.AccountID, e)
			excludedCount++
		}
	}
	strategy := strategySparse
	// An account listed twice ranks its rows across both entries in Swift; only Swift's own query does that.
	if len(accountIDs) == len(paths) && w.isMembers() {
		strategy = strategyDense // the conversations' messages by thread
	} else if len(accountIDs) == len(paths) {
		sizeLimit := w.strategyLimit(limit)
		bound := sizeLimit * sparseFolderFactor
		members := 0
		if bound/sparseFolderFactor == sizeLimit {
			rows := strings.TrimSuffix(strings.Repeat("(?, ?), ", len(paths)), ", ")
			countArgs := []any{}
			for _, p := range paths {
				countArgs = append(countArgs, p.AccountID, p.Archive)
			}
			err := d.queryRow(ctx, planProbe+`WITH done_accounts(account_id, archive_path) AS (VALUES `+rows+`)
                SELECT COUNT(*) FROM (
                    SELECT 1 FROM done_accounts a CROSS JOIN mailbox_messages archived
                        ON archived.account_id = a.account_id AND archived.mailbox_path = a.archive_path
                    LIMIT ?
                )`, append(countArgs, bound)...).Scan(&members)
			if err != nil {
				return nil, fmt.Errorf("core store: archive size: %w", err)
			}
		}
		strategy = d.pick(members < bound)
	}
	args = append(args, excludedArgs...)
	if strategy == strategySparse {
		tail, tailArgs := w.tail("", limit, "ORDER BY sent_at DESC, id DESC")
		return d.queryList(ctx, doneListSQL(len(paths), excludedCount)+tail, append(args, tailArgs...)...)
	}
	tail, tailArgs := w.tail("m.", limit, "")
	args = append(args, tailArgs...)
	dense := doneDenseSQL(len(paths), excludedCount) + tail
	if len(paths) == 1 && !w.isMembers() {
		walk := "FROM messages m\n            CROSS JOIN done_accounts a ON a.account_id = +m.account_id\n            WHERE " + liveRow("m")
		if !strings.Contains(dense, walk) {
			panic("core store: the dense Done list without the date walk")
		}
		dense = strings.Replace(dense, walk, "FROM messages m INDEXED BY messages_account_sent_at\n            CROSS JOIN done_accounts a ON a.account_id = +m.account_id\n            WHERE "+liveRow("m")+" AND m.account_id = (SELECT account_id FROM done_accounts)", 1)
	}
	return d.queryList(ctx, dense, args...)
}

// doneExcludedCopy: message alias has a copy in an excluded folder of its account.
func doneExcludedCopy(alias string) string {
	return `EXISTS (
                SELECT 1 FROM mailbox_messages copy
                JOIN excluded_paths e ON e.account_id = copy.account_id
                    AND copy.mailbox_path = e.path COLLATE NOCASE
                WHERE copy.message_id = ` + alias + `.id AND copy.account_id = ` + alias + `.account_id
            )`
}

// doneSentCopy: message alias has a copy in its account's Sent folder.
func doneSentCopy(alias string) string {
	return `EXISTS (
                SELECT 1 FROM mailbox_messages sent
                WHERE sent.message_id = ` + alias + `.id AND sent.account_id = ` + alias + `.account_id
                  AND sent.mailbox_path = a.sent_path COLLATE NOCASE
            )`
}

// doneThreadHasUnsent: alias's thread has a live message with a copy outside Sent.
func doneThreadHasUnsent(alias string) string {
	return `EXISTS (
                  SELECT 1 FROM messages t
                  WHERE ` + alias + `.thread_id IS NOT NULL AND t.thread_id = ` + alias + `.thread_id
                    AND +t.account_id = ` + alias + `.account_id AND ` + liveRow("t") + `
                    AND EXISTS (
                        SELECT 1 FROM mailbox_messages kept
                        WHERE kept.message_id = t.id AND kept.account_id = t.account_id
                    )
                    AND NOT ` + doneSentCopy("t") + `
              )`
}

func doneValues(accountCount, excludedCount int) string {
	accounts := strings.TrimSuffix(strings.Repeat("(?, ?, ?), ", accountCount), ", ")
	excludedRows := "SELECT NULL, NULL WHERE 0"
	if excludedCount > 0 {
		excludedRows = "VALUES " + strings.TrimSuffix(strings.Repeat("(?, ?), ", excludedCount), ", ")
	}
	return `WITH done_accounts(account_id, archive_path, sent_path) AS (VALUES ` + accounts + `),
            excluded_paths(account_id, path) AS (` + excludedRows + `)`
}

// doneDenseSQL is doneListSQL over the date walk: a message is a candidate as there, and the walk's order is the
// ranking's (sent_at DESC with NULL last, then id DESC), so a candidate is its conversation's newest when no
// newer message of its thread is a candidate. That message shares the thread's own terms (no excluded copy in
// the thread, a copy outside Sent), so only its own are checked. Each account has one done_accounts row here.
// The unary + on the archive tests keeps them on the message's memberships, not a range over the whole archive.
func doneDenseSQL(accountCount, excludedCount int) string {
	return doneValues(accountCount, excludedCount) + `
            SELECT ` + listColumns + `, m.account_id AS owner_account_id
            FROM messages m
            CROSS JOIN done_accounts a ON a.account_id = +m.account_id
            WHERE ` + liveRow("m") + `
              AND EXISTS (
                  SELECT 1 FROM mailbox_messages archived
                  WHERE archived.message_id = m.id AND +archived.account_id = a.account_id
                    AND +archived.mailbox_path = a.archive_path
              )
              AND NOT ` + doneExcludedCopy("m") + `
              AND NOT EXISTS (
                  SELECT 1 FROM messages t
                  WHERE m.thread_id IS NOT NULL AND t.thread_id = m.thread_id
                    AND +t.account_id = m.account_id AND ` + liveRow("t") + `
                    AND ` + doneExcludedCopy("t") + `
              )
              AND (NOT ` + doneSentCopy("m") + ` OR ` + doneThreadHasUnsent("m") + `)
              AND NOT EXISTS (
                  SELECT 1 FROM messages n
                  WHERE m.thread_id IS NOT NULL AND n.thread_id = m.thread_id
                    AND +n.account_id = m.account_id AND ` + liveRow("n") + `
                    AND (n.sent_at > m.sent_at OR (m.sent_at IS NULL AND n.sent_at IS NOT NULL)
                         OR (n.sent_at IS m.sent_at AND n.id > m.id))
                    AND EXISTS (
                        SELECT 1 FROM mailbox_messages archived
                        WHERE archived.message_id = n.id AND +archived.account_id = a.account_id
                          AND +archived.mailbox_path = a.archive_path
                    )
                    AND NOT ` + doneExcludedCopy("n") + `
                    AND (NOT ` + doneSentCopy("n") + ` OR ` + doneThreadHasUnsent("m") + `)
              )`
}

func doneListSQL(accountCount, excludedCount int) string {
	return doneValues(accountCount, excludedCount) + `,
            candidates AS (
                SELECT m.*, ROW_NUMBER() OVER (
                    PARTITION BY m.account_id, COALESCE(m.thread_id, 'message_' || m.id)
                    ORDER BY m.sent_at DESC, m.id DESC
                ) AS conversation_rank
                FROM done_accounts a
                CROSS JOIN mailbox_messages archived
                    ON archived.account_id = a.account_id AND archived.mailbox_path = a.archive_path
                CROSS JOIN messages m ON m.id = archived.message_id AND m.account_id = a.account_id
                WHERE ` + liveRow("m") + `
                  AND NOT ` + doneExcludedCopy("m") + `
                  AND NOT EXISTS (
                      SELECT 1 FROM messages t
                      WHERE m.thread_id IS NOT NULL AND t.thread_id = m.thread_id
                        AND +t.account_id = m.account_id AND ` + liveRow("t") + `
                        AND ` + doneExcludedCopy("t") + `
                  )
                  AND (
                      NOT ` + doneSentCopy("m") + `
                      OR ` + doneThreadHasUnsent("m") + `
                  )
            )
            SELECT id, thread_id, from_email, from_display_name,
                subject, preview, smart_category, smart_priority,
                smart_requires_action, smart_confidence, labels_json, is_seen, is_flagged,
                mailbox_path, is_deleted, sent_at, account_id AS owner_account_id
            FROM candidates
            WHERE conversation_rank = 1`
}

// queryList runs a list query whose columns are listColumns plus owner_account_id, and optionally
// reminder_returned_at (a split tab's, P5-T1).
func (d *DB) queryList(ctx context.Context, sqlText string, args ...any) ([]store.MailboxListMessage, error) {
	rows, err := d.query(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: mailbox list: %w", err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("core store: mailbox list: %w", err)
	}
	withReminder := len(columns) > 17
	list := []store.MailboxListMessage{}
	for rows.Next() {
		var (
			m                       store.MailboxListMessage
			category, priority      string
			labels                  string
			requiresAction, seen    int64
			flagged, deleted        int64
			threadID, display, acct sql.NullString
			confidence, sentAt      sql.NullFloat64
		)
		dest := []any{&m.ID, &threadID, &m.From, &display, &m.Subject, &m.Preview, &category, &priority,
			&requiresAction, &confidence, &labels, &seen, &flagged, &m.MailboxPath, &deleted, &sentAt, &acct}
		if withReminder {
			dest = append(dest, &m.ReturnedReminderAt)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("core store: mailbox list: %w", err)
		}
		m.ThreadID, m.FromDisplayName, m.AccountID = nullString(threadID), nullString(display), nullString(acct)
		m.From = trimSpace(m.From) // Swift's EmailAddress trims
		m.SmartCategory, m.SmartPriority = smartCategory(category), smartPriority(priority)
		m.SmartRequiresAction, m.IsSeen, m.IsFlagged, m.IsDeleted = requiresAction != 0, seen != 0, flagged != 0, deleted != 0
		m.SmartConfidence, m.SentAt = nullFloat(confidence), nullFloat(sentAt)
		m.Labels = stringArrayJSON(labels)
		list = append(list, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: mailbox list: %w", err)
	}
	return list, nil
}

func nullString(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	return &v.String
}

func nullFloat(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	return &v.Float64
}

var smartCategories = map[string]bool{
	"personal": true, "notification": true, "newsletter": true, "receipt": true, "security": true, "finance": true,
	"travel": true, "support": true, "social": true, "system": true, "invitation": true, "invitation_response": true,
	"unknown": true,
}

// smartCategory is Swift's `SmartCategory(rawValue:) ?? .unknown`.
func smartCategory(raw string) string {
	if smartCategories[raw] {
		return raw
	}
	return "unknown"
}

// smartPriority is Swift's `SmartPriority(rawValue:) ?? .normal`.
func smartPriority(raw string) string {
	switch raw {
	case "high", "normal", "low":
		return raw
	default:
		return "normal"
	}
}

// stringArrayJSON is Swift's `parseLabelsJSON`: a JSON array of strings, else empty.
func stringArrayJSON(text string) []string {
	var values []any
	if err := json.Unmarshal([]byte(text), &values); err != nil {
		return []string{}
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		s, ok := v.(string)
		if !ok {
			return []string{}
		}
		out = append(out, s)
	}
	return out
}
