package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The Inbox split reads without the ranking (issue #58, ST-4).
//
// inboxConversations ranks every Inbox message with two window functions before it reads anything: at 200,000
// messages that is more than half of each read's 0.9 s, whatever the read wants. The reads here find the same
// conversations another way:
//
//   - A conversation's newest Inbox message is read through messages_thread_id (newestOfThread), so a statement
//     that needs a few conversations reads a few threads.
//   - A page walks the Inbox newest first and stops when it is full (pageWalk): a tab that holds a fair share of the
//     Inbox fills its page from the first few hundred messages.
//   - A read that needs every conversation (a tab's message count, a page of a tab too sparse to fill from the
//     walk) groups the Inbox by thread, which costs a quarter of the ranking (everyConversation).
//   - The tab counts start from the unread messages: only a conversation with one is counted.
//
// They answer exactly what the ranking answers. The ranking stays, as the oracle of the tests and for the stores
// these statements don't read: one with a legacy per-UID thread (thr_uid_, whose conversation is its subject's, not
// its thread's: the core's sync never writes one), one without a membership row, and an Inbox too small for the
// date walk (the ranking is fast there).

// splitPlan is how the split reads find their conversations.
type splitPlan int

const (
	// splitPlanAuto: the reads here where they apply, else the ranking.
	splitPlanAuto splitPlan = iota
	// splitPlanRanked: always the ranking (the tests' oracle).
	splitPlanRanked
	// splitPlanWalk: the reads here even over an Inbox the date walk doesn't suit (the tests).
	splitPlanWalk
)

// splitWalkBudget is how many of the Inbox's newest messages a page's walk reads before the tab counts as sparse:
// a tab with a fiftieth of the Inbox fills a 200-message page within it.
const splitWalkBudget = 10_000

// splitTuning replaces the three limits (splitWalkBudget, splitUnreadBound, splitUnreadShare) for one store: the
// tests run each read under small ones to reach the sparse paths, and a package variable would be shared with the
// tests running beside them.
type splitTuning struct{ walkBudget, unreadBound, unreadShare int }

func (d *DB) walkBudget() int {
	if d.splitTuning != nil {
		return d.splitTuning.walkBudget
	}
	return splitWalkBudget
}

func (d *DB) unreadLimits() (bound, share int) {
	if d.splitTuning != nil {
		return d.splitTuning.unreadBound, d.splitTuning.unreadShare
	}
	return splitUnreadBound, splitUnreadShare
}

// splitInbox is one split read's Inbox: its candidates' WHERE over alias m (bound in t's binder, so every use
// reads the same parameters).
type splitInbox struct {
	t     *triageSQL
	where string
}

// splitReadApplies reports whether the reads here apply to this store; false: the caller reads the ranking. page
// is the rows a date walk is asked for, 0 for a read that walks nothing.
func (d *DB) splitReadApplies(ctx context.Context, accounts store.AccountFilter, page int) (bool, error) {
	if d.splitPlan == splitPlanRanked {
		return false, nil
	}
	hasMembership, err := d.hasAnyMembership(ctx)
	if err != nil || !hasMembership {
		return false, err
	}
	var legacy bool
	// The thr_uid_ prefix as a range of messages_thread_id.
	if err := d.queryRow(ctx, planProbe+"SELECT EXISTS(SELECT 1 FROM messages WHERE thread_id >= 'thr_uid_' AND thread_id < 'thr_uid`')").Scan(&legacy); err != nil {
		return false, fmt.Errorf("core store: split inbox: %w", err)
	}
	if legacy {
		return false, nil
	}
	if page > 0 && d.splitPlan == splitPlanAuto {
		// An Inbox with few memberships per row asked for is no place for the date walk, and small enough for
		// the ranking (the Inbox list's own rule, isSparse).
		sparse, err := d.isSparse(ctx, "INBOX", accounts, page)
		if err != nil || sparse {
			return false, err
		}
	}
	return true, nil
}

// compileSplitInbox is the Inbox of accounts and query, less extra's messages, bound in t's binder.
func (d *DB) compileSplitInbox(ctx context.Context, t *triageSQL, accounts store.AccountFilter, query, extra string) (splitInbox, error) {
	filter, err := d.inboxFilter(ctx, t.b, accounts, query)
	if err != nil {
		return splitInbox{}, err
	}
	return splitInbox{t: t, where: liveRow("m") + "\n" + filter + "\n" + extra}, nil
}

// newestOfThread is the id of the newest candidate of thread (an expression outside alias m): the conversation's
// newest Inbox message, as the ranking's recency_rank = 1.
func (s splitInbox) newestOfThread(thread string) string {
	return `(SELECT m.id FROM messages m INDEXED BY messages_thread_id
                WHERE m.thread_id = ` + thread + ` AND ` + s.where + `
                ORDER BY m.sent_at DESC, m.id DESC LIMIT 1)`
}

// head is the newest candidate of the conversation of row (an alias with id and thread_id): the message itself
// without a thread.
func (s splitInbox) head(row string) string {
	return "CASE WHEN " + row + ".thread_id IS NULL THEN " + row + ".id ELSE " + s.newestOfThread(row+".thread_id") + " END"
}

// statement is body after `WITH` the given CTEs, and returned_messages first when body or a CTE reads the returns
// (they are compiled before this looks, being its arguments).
func (s splitInbox) statement(body string, ctes ...string) string {
	if cte := s.t.returnedMessages(); cte != "" {
		ctes = append([]string{cte}, ctes...)
	}
	if len(ctes) == 0 {
		return body
	}
	text := "WITH "
	for i, cte := range ctes {
		if i > 0 {
			text += ",\n        "
		}
		text += cte
	}
	return text + "\n" + body
}

// conversationsOf are the CTEs `conversation_returns` and `conversations(thread_id, newest_id, n, returned_at,
// split_id)` over heads, a CTE or table of (thread_id, newest_id, n): each conversation's returned reminder and
// split, read at its newest message as the ranking reads them. A head without a newest message (no candidate left)
// is left out.
func (s splitInbox) conversationsOf(heads string) []string {
	returnedAt := s.t.returnedReminderAt()
	assignment := s.t.assignment("b.returned_at IS NOT NULL")
	return []string{
		`conversation_returns AS MATERIALIZED (
            SELECT h.thread_id, m.id AS newest_id, h.n, ` + returnedAt + ` AS returned_at
            FROM ` + heads + ` h JOIN messages m ON m.id = h.newest_id
        )`,
		`conversations AS MATERIALIZED (
            SELECT b.thread_id, b.newest_id, b.n, b.returned_at, ` + assignment + ` AS split_id
            FROM conversation_returns b JOIN messages m ON m.id = b.newest_id
        )`,
	}
}

// everyConversation are the CTEs of every conversation of the Inbox, or with unread (a test over alias m) of those
// with an unread message: one pass that groups the candidates by thread, no ranking, plus the messages without a
// thread, then conversationsOf.
//
// A thread's newest message comes out of the same pass: SQLite gives an aggregate query's bare columns the values of
// the row its one max() came from, so m.id beside MAX(m.sent_at) is the id of a newest message. That is the newest
// one only when no other message of the thread has its time, so a thread with two messages at one time, or with no
// dated message, is read again through newestOfThread, which orders by time and then id.
func (s splitInbox) everyConversation(unread string) []string {
	having, lone := "", ""
	if unread != "" {
		having = "\n            HAVING SUM(" + unread + ") > 0"
		lone = " AND " + unread
	}
	return append([]string{
		`threads_in AS MATERIALIZED (
            SELECT m.thread_id AS thread_id, COUNT(*) AS n, MAX(m.sent_at) AS newest_at, m.id AS newest_id,
                (COUNT(m.sent_at) = 0 OR COUNT(DISTINCT m.sent_at) < COUNT(m.sent_at)) AS tied
            FROM messages m
            WHERE ` + s.where + ` AND m.thread_id IS NOT NULL
            GROUP BY m.thread_id` + having + `
        )`,
		`heads AS MATERIALIZED (
            SELECT g.thread_id AS thread_id,
                CASE WHEN g.tied THEN ` + s.newestOfThread("g.thread_id") + ` ELSE g.newest_id END AS newest_id, g.n AS n
            FROM threads_in g
            UNION ALL
            SELECT NULL, m.id, 1 FROM messages m WHERE ` + s.where + ` AND m.thread_id IS NULL` + lone + `
        )`,
	}, s.conversationsOf("heads")...)
}

// returnedConversations are the CTEs of the conversations a returned reminder may be in: the returned messages'
// threads, and those of them without a thread. conversationsOf says which really came back (its newest message is
// the returned one, or in its thread and account).
func (s splitInbox) returnedConversations() []string {
	return append([]string{
		`returned_in AS MATERIALIZED (
            SELECT DISTINCT x.thread_id AS thread_id, CASE WHEN x.thread_id IS NULL THEN x.id END AS lone_id
            FROM returned_messages x
        )`,
		`heads AS MATERIALIZED (
            SELECT r.thread_id AS thread_id,
                CASE WHEN r.thread_id IS NULL
                    THEN (SELECT m.id FROM messages m WHERE m.id = r.lone_id AND ` + s.where + `)
                    ELSE ` + s.newestOfThread("r.thread_id") + ` END AS newest_id,
                0 AS n
            FROM returned_in r
        )`,
	}, s.conversationsOf("heads")...)
}

// pageOfConversations is a list statement's page of the candidates of the conversations that pass keep (over
// alias c), each with its conversation's returned reminder: a thread's messages through messages_thread_id, a message
// without a thread by its id; the conversations that came back first (the latest return first), then newest first.
func (s splitInbox) pageOfConversations(keep, limit string) string {
	return `SELECT ` + listColumns + `, m.account_id AS owner_account_id, page.returned_at AS reminder_returned_at
            FROM (
                SELECT k.id AS page_id, k.sent_at AS page_sent_at, k.returned_at AS returned_at
                FROM (
                    SELECT m.id AS id, m.sent_at AS sent_at, c.returned_at AS returned_at
                    FROM conversations c CROSS JOIN messages m INDEXED BY messages_thread_id ON m.thread_id = c.thread_id
                    WHERE c.thread_id IS NOT NULL AND ` + keep + ` AND ` + s.where + `
                    UNION ALL
                    SELECT m.id, m.sent_at, c.returned_at
                    FROM conversations c CROSS JOIN messages m ON m.id = c.newest_id
                    WHERE c.thread_id IS NULL AND ` + keep + `
                ) k
                ORDER BY k.returned_at IS NULL, k.returned_at DESC, k.sent_at DESC, k.id DESC
                LIMIT ` + limit + `
            ) page
            JOIN messages m ON m.id = page.page_id
            ORDER BY page.returned_at IS NULL, page.returned_at DESC, page.page_sent_at DESC, page.page_id DESC`
}

// splitOfHead is the split of the conversation whose newest message is newest (an expression), or NULL when the
// conversation has a returned reminder: the walk leaves those to the returned conversations' own read.
func (s splitInbox) splitOfHead(newest string) string {
	if s.t.returns() == "" {
		return `(SELECT ` + s.t.assignment("0") + ` FROM messages m WHERE m.id = ` + newest + `)`
	}
	return `(SELECT CASE WHEN b.returned_at IS NULL THEN ` + s.t.assignment("0") + ` END
                FROM (SELECT m.id AS id, ` + s.t.returnedReminderAt() + ` AS returned_at FROM messages m WHERE m.id = ` + newest + `) b
                JOIN messages m ON m.id = b.id)`
}

// walked is the Inbox's candidates as the date walk reads them, (id, sent_at, thread_id), with bound's terms (""
// or `AND …` over alias m); the statement around it orders and limits it. One account's walks its own date index,
// as the Inbox list's does.
func (s splitInbox) walked(accounts store.AccountFilter, bound string) string {
	text := `SELECT m.id AS id, m.sent_at AS sent_at, m.thread_id AS thread_id
                ` + denseWalk + s.where[len(liveRow("m")):] + bound
	if account, one := oneAccount(accounts); one {
		text = walkOneAccount(text, s.t.b.bind(account))
	}
	return text
}

// splitPageWalked is SplitPage without the ranking; ok false: read the ranking.
func (d *DB) splitPageWalked(ctx context.Context, q SplitQuery) (page []store.MailboxListMessage, ok bool, err error) {
	limit := boundedLimit(q.Limit)
	if ok, err := d.splitReadApplies(ctx, q.Accounts, limit); err != nil || !ok {
		return nil, false, err
	}
	compile := func() (*binder, *triageSQL, splitInbox, error) {
		b := &binder{}
		t := newTriageSQL(b, q.Triage)
		inbox, err := d.compileSplitInbox(ctx, t, q.Accounts, q.Query, "")
		return b, t, inbox, err
	}
	// The conversations that came back, the latest return first: few, and found from the returns.
	var returned []store.MailboxListMessage
	if len(q.Triage.Returns) > 0 {
		b, t, inbox, err := compile()
		if err != nil {
			return nil, false, err
		}
		statement := inbox.statement(
			inbox.pageOfConversations("c.returned_at IS NOT NULL AND "+t.tab(q.SplitID, "c.split_id"), b.bind(limit)),
			inbox.returnedConversations()...)
		if returned, err = d.queryList(ctx, statement, b.args...); err != nil {
			return nil, false, err
		}
		if len(returned) >= limit {
			return returned[:limit], true, nil
		}
	}
	// Then by date. The walk reads the Inbox's newest messages, as far as the budget's last: where that is, and
	// whether the Inbox goes on past it.
	b, _, inbox, err := compile()
	if err != nil {
		return nil, false, err
	}
	var last struct {
		sentAt *float64
		id     string
	}
	bounded := true
	err = d.queryRow(ctx, `SELECT c.sent_at, c.id FROM (`+inbox.walked(q.Accounts, "")+`) c
            ORDER BY c.sent_at DESC, c.id DESC LIMIT 1 OFFSET `+b.bind(d.walkBudget()-1), b.args...).Scan(&last.sentAt, &last.id)
	if errors.Is(err, sql.ErrNoRows) {
		bounded, err = false, nil // the whole Inbox is inside the budget
	}
	if err != nil {
		return nil, false, fmt.Errorf("core store: split page: %w", err)
	}
	b, t, inbox, err := compile()
	if err != nil {
		return nil, false, err
	}
	bound := ""
	switch {
	case !bounded:
	case last.sentAt == nil:
		bound = " AND (m.sent_at IS NOT NULL OR m.id >= " + b.bind(last.id) + ")"
	default:
		at := b.bind(*last.sentAt)
		bound = " AND (m.sent_at > " + at + " OR (m.sent_at = " + at + " AND m.id >= " + b.bind(last.id) + "))"
	}
	need := limit - len(returned)
	body := `SELECT ` + listColumns + `, m.account_id AS owner_account_id, NULL AS reminder_returned_at
            FROM (
                SELECT c.id AS page_id
                FROM (` + inbox.walked(q.Accounts, bound) + `) c
                WHERE ` + inbox.splitOfHead(inbox.head("c")) + ` IN (` + tabIDs(t, q.SplitID) + `)
                ORDER BY c.sent_at DESC, c.id DESC
                LIMIT ` + b.bind(need) + `
            ) page
            JOIN messages m ON m.id = page.page_id
            ORDER BY m.sent_at DESC, m.id DESC`
	dated, err := d.queryList(ctx, inbox.statement(body), b.args...)
	if err != nil {
		return nil, false, err
	}
	if len(dated) < need && bounded {
		// The budget didn't fill the page: a sparse tab, read from every conversation of the Inbox.
		b, t, inbox, err := compile()
		if err != nil {
			return nil, false, err
		}
		statement := inbox.statement(
			inbox.pageOfConversations(t.tab(q.SplitID, "c.split_id"), b.bind(limit)), inbox.everyConversation("")...)
		page, err := d.queryList(ctx, statement, b.args...)
		return page, true, err
	}
	return append(returned, dated...), true, nil
}

// tabIDs is the split IDs a tab lists, as a bound list (triageSQL.tab's, for an IN over an expression).
func tabIDs(t *triageSQL, split string) string {
	ids := []string{split}
	if split == triage.ImportantID {
		for _, s := range t.plan.Splits {
			if s.AlsoShowInImportant {
				ids = append(ids, s.ID)
			}
		}
	}
	return t.b.list(ids)
}

// splitMessageCountGrouped is SplitMessageCount without the ranking; ok false: read the ranking.
func (d *DB) splitMessageCountGrouped(ctx context.Context, q SplitQuery) (count int, ok bool, err error) {
	if ok, err := d.splitReadApplies(ctx, q.Accounts, 0); err != nil || !ok {
		return 0, false, err
	}
	b := &binder{}
	t := newTriageSQL(b, q.Triage)
	inbox, err := d.compileSplitInbox(ctx, t, q.Accounts, q.Query, "")
	if err != nil {
		return 0, false, err
	}
	statement := inbox.statement(`SELECT COALESCE(SUM(c.n), 0) FROM conversations c WHERE `+t.tab(q.SplitID, "c.split_id"),
		inbox.everyConversation("")...)
	if err := d.queryRow(ctx, statement, b.args...).Scan(&count); err != nil {
		return 0, false, fmt.Errorf("core store: split count: %w", err)
	}
	return count, true, nil
}

// The tab counts read one conversation at a time from the unread messages when those are few beside the Inbox, and
// group the Inbox once when they are many: a grouped pass costs about what reading a tenth of the Inbox's messages
// as unread ones does (measured at 200,000: the two meet near 15% unread). splitUnreadBound is the most unread
// messages ever read one at a time; splitUnreadShare how many Inbox messages there must be to each unread one.
const (
	splitUnreadBound = 30_000
	splitUnreadShare = 10
)

// countsFromUnread decides between the two: true to start from the unread messages.
func (d *DB) countsFromUnread(ctx context.Context) (bool, error) {
	splitUnreadBound, splitUnreadShare := d.unreadLimits()
	var unread int
	if err := d.queryRow(ctx, `SELECT COUNT(*) FROM (
            SELECT 1 FROM messages INDEXED BY messages_account_unread WHERE is_seen = 0 AND `+liveRow("")+` LIMIT ?
        )`, splitUnreadBound+1).Scan(&unread); err != nil {
		return false, fmt.Errorf("core store: split counts: %w", err)
	}
	if unread > splitUnreadBound {
		return false, nil
	}
	if unread <= 500 {
		return true, nil
	}
	var inbox int
	if err := d.queryRow(ctx, planProbe+`SELECT COUNT(*) FROM (
            SELECT 1 FROM mailbox_messages WHERE mailbox_path = 'INBOX' COLLATE NOCASE LIMIT ?
        )`, unread*splitUnreadShare+1).Scan(&inbox); err != nil {
		return false, fmt.Errorf("core store: split counts: %w", err)
	}
	return inbox > unread*splitUnreadShare, nil
}

// splitCountStatementFromUnread is splitCountStatement without the ranking: the conversations with an unread
// message, each under its newest message's split. "" when the reads here don't apply.
//
// With few unread messages beside the Inbox (the usual one) it starts from them: messages_account_unread lists them,
// and each one's conversation is read through its thread. With many it groups the Inbox once and keeps the
// conversations that have one (everyConversation). countsFromUnread decides.
func (d *DB) splitCountStatementFromUnread(
	ctx context.Context, t *triageSQL, accounts store.AccountFilter, query string, overlay SplitCountOverlay,
) (string, error) {
	// Before anything is bound: a statement the ranking writes instead binds its own.
	if ok, err := d.splitReadApplies(ctx, accounts, 0); err != nil || !ok {
		return "", err
	}
	fromUnread, err := d.countsFromUnread(ctx)
	if err != nil {
		return "", err
	}
	var read, unread []string
	for id, seen := range overlay.Seen {
		if seen {
			read = append(read, id)
		} else {
			unread = append(unread, id)
		}
	}
	read, unread = sortedUnique(read), sortedUnique(unread)
	extra := ""
	if hidden := sortedUnique(overlay.Hidden); len(hidden) > 0 {
		extra = "AND m.id NOT IN (" + t.b.list(hidden) + ")"
	}
	inbox, err := d.compileSplitInbox(ctx, t, accounts, query, extra)
	if err != nil {
		return "", err
	}
	counts := `SELECT split_id, COUNT(*) AS unread_count
            FROM conversations
            GROUP BY split_id`
	if !fromUnread {
		// The overlay's word first, then the stored flag (Swift's CASE).
		isUnread := "m.is_seen = 0"
		if len(read)+len(unread) > 0 {
			isUnread = `(CASE WHEN m.id IN (` + t.b.list(read) + `) THEN 1 WHEN m.id IN (` + t.b.list(unread) + `) THEN 0
                    ELSE m.is_seen END) = 0`
		}
		return inbox.statement(counts, inbox.everyConversation(isUnread)...), nil
	}
	conversation := `m.thread_id AS thread_id, CASE WHEN m.thread_id IS NULL THEN m.id END AS lone_id`
	// The unread messages, less the ones read during the Undo window; and the ones marked unread in it.
	stillUnread := `SELECT ` + conversation + ` FROM messages m INDEXED BY messages_account_unread
                WHERE ` + inbox.where + ` AND m.is_seen = 0`
	if len(read) > 0 {
		stillUnread += " AND m.id NOT IN (" + t.b.list(read) + ")"
	}
	if len(unread) > 0 {
		stillUnread += `
                UNION
                SELECT ` + conversation + ` FROM messages m WHERE ` + inbox.where + ` AND m.id IN (` + t.b.list(unread) + `)`
	}
	ctes := append([]string{
		`unread_in AS MATERIALIZED (
            SELECT DISTINCT thread_id, lone_id FROM (` + stillUnread + `)
        )`,
		`heads AS MATERIALIZED (
            SELECT u.thread_id AS thread_id,
                CASE WHEN u.thread_id IS NULL THEN u.lone_id ELSE ` + inbox.newestOfThread("u.thread_id") + ` END AS newest_id,
                0 AS n
            FROM unread_in u
        )`,
	}, inbox.conversationsOf("heads")...)
	return inbox.statement(counts, ctes...), nil
}

// splitRowKeysWalked are splitRows' keys without the ranking: a tab's conversations after boundary, each at its
// newest Inbox message, at most need; ok false: read the ranking. The Important tab lists the conversations that
// came back first.
func (d *DB) splitRowKeysWalked(ctx context.Context, q SplitQuery, boundary *rowKey, need int) (keys []rowKey, ok bool, err error) {
	returnedFirst := q.SplitID == triage.ImportantID
	scan := func(statement string, args []any) error {
		result, err := d.query(ctx, statement, args...)
		if err != nil {
			return fmt.Errorf("core store: split rows: %w", err)
		}
		defer result.Close()
		for result.Next() {
			var k rowKey
			if err := result.Scan(&k.id, &k.sentAt, &k.returned); err != nil {
				return fmt.Errorf("core store: split rows: %w", err)
			}
			keys = append(keys, k)
		}
		if err := result.Err(); err != nil {
			return fmt.Errorf("core store: split rows: %w", err)
		}
		return nil
	}
	if ok, err := d.splitReadApplies(ctx, q.Accounts, need); err != nil || !ok {
		return nil, false, err
	}
	if returnedFirst && len(q.Triage.Returns) > 0 && (boundary == nil || boundary.returned != nil) {
		b := &binder{}
		t := newTriageSQL(b, q.Triage)
		inbox, err := d.compileSplitInbox(ctx, t, q.Accounts, q.Query, "")
		if err != nil {
			return nil, false, err
		}
		after := ""
		if boundary != nil {
			at := b.bind(*boundary.returned)
			after = " AND (c.returned_at < " + at + " OR (c.returned_at = " + at + " AND " + dateAfter(b, "m.", boundary) + "))"
		}
		statement := inbox.statement(`SELECT m.id, m.sent_at, c.returned_at
            FROM conversations c JOIN messages m ON m.id = c.newest_id
            WHERE c.returned_at IS NOT NULL AND `+t.tab(q.SplitID, "c.split_id")+after+`
            ORDER BY c.returned_at DESC, m.sent_at DESC, m.id ASC
            LIMIT `+b.bind(need), inbox.returnedConversations()...)
		if err := scan(statement, b.args); err != nil {
			return nil, false, err
		}
		if len(keys) >= need {
			return keys, true, nil
		}
	}
	// The rest by date: each conversation at its newest message, found walking the Inbox as far as the budget's last
	// message after the boundary.
	compile := func() (*binder, *triageSQL, splitInbox, string, error) {
		b := &binder{}
		t := newTriageSQL(b, q.Triage)
		inbox, err := d.compileSplitInbox(ctx, t, q.Accounts, q.Query, "")
		after := ""
		if boundary != nil && (!returnedFirst || boundary.returned == nil) {
			after = " AND " + dateAfter(b, "m.", boundary)
		}
		return b, t, inbox, after, err
	}
	b, _, inbox, after, err := compile()
	if err != nil {
		return nil, false, err
	}
	var last struct {
		sentAt *float64
		id     string
	}
	bounded := true
	err = d.queryRow(ctx, `SELECT c.sent_at, c.id FROM (`+inbox.walked(q.Accounts, after)+`) c
            ORDER BY c.sent_at DESC, c.id ASC LIMIT 1 OFFSET `+b.bind(d.walkBudget()-1), b.args...).Scan(&last.sentAt, &last.id)
	if errors.Is(err, sql.ErrNoRows) {
		bounded, err = false, nil // the rest of the Inbox is inside the budget
	}
	if err != nil {
		return nil, false, fmt.Errorf("core store: split rows: %w", err)
	}
	b, t, inbox, after, err := compile()
	if err != nil {
		return nil, false, err
	}
	switch {
	case !bounded:
	case last.sentAt == nil:
		after += " AND (m.sent_at IS NOT NULL OR m.id <= " + b.bind(last.id) + ")"
	default:
		at := b.bind(*last.sentAt)
		after += " AND (m.sent_at > " + at + " OR (m.sent_at = " + at + " AND m.id <= " + b.bind(last.id) + "))"
	}
	var selected, kept string
	if returnedFirst {
		// A conversation that came back was listed above: splitOfHead is NULL for it.
		selected = "NULL"
		kept = inbox.splitOfHead("c.id") + " IN (" + tabIDs(t, q.SplitID) + ")"
	} else {
		// Any other tab lists its conversations by date alone, and says which came back.
		selected = "(SELECT " + t.returnedReminderAt() + " FROM messages m WHERE m.id = c.id)"
		kept = "(SELECT " + t.assignment(t.returnedReminder()) + " FROM messages m WHERE m.id = c.id) IN (" + tabIDs(t, q.SplitID) + ")"
	}
	body := `SELECT c.id, c.sent_at, ` + selected + `
            FROM (` + inbox.walked(q.Accounts, after) + `) c
            WHERE c.id = ` + inbox.head("c") + `
              AND ` + kept + `
            ORDER BY c.sent_at DESC, c.id ASC
            LIMIT ` + b.bind(need-len(keys))
	if err := scan(inbox.statement(body), b.args); err != nil {
		return nil, false, err
	}
	if len(keys) < need && bounded {
		// The budget didn't fill the page: a sparse tab, read from every conversation of the Inbox.
		keys = nil
		b := &binder{}
		t := newTriageSQL(b, q.Triage)
		inbox, err := d.compileSplitInbox(ctx, t, q.Accounts, q.Query, "")
		if err != nil {
			return nil, false, err
		}
		order := "r.sent_at DESC, r.id ASC"
		if returnedFirst {
			order = "c.returned_at IS NULL, c.returned_at DESC, " + order
		}
		statement := inbox.statement(`SELECT r.id, r.sent_at, c.returned_at
            FROM conversations c JOIN messages r ON r.id = c.newest_id
            WHERE `+t.tab(q.SplitID, "c.split_id")+splitAfter(b, boundary, returnedFirst)+`
            ORDER BY `+order+`
            LIMIT `+b.bind(need), inbox.everyConversation("")...)
		if err := scan(statement, b.args); err != nil {
			return nil, false, err
		}
	}
	return keys, true, nil
}

// dateAfter is the rows' date keyset after boundary over alias's sent_at and id: the order sent_at DESC (none
// last), id ASC.
func dateAfter(b *binder, alias string, boundary *rowKey) string {
	if boundary.sentAt == nil {
		return "(" + alias + "sent_at IS NULL AND " + alias + "id > " + b.bind(boundary.id) + ")"
	}
	s := b.bind(*boundary.sentAt)
	return "(" + alias + "sent_at < " + s + " OR " + alias + "sent_at IS NULL OR (" + alias + "sent_at = " + s + " AND " + alias + "id > " + b.bind(boundary.id) + "))"
}
