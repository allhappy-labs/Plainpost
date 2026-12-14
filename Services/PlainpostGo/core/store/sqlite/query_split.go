package sqlite

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Inbox splits (P5-T1): the port of Swift's InboxSplitSQL and the split list, count and assignment SQL of
// SQLiteMailStore+InboxSplits, row for row (testdata/query-fixture-split-expected.json pins that against Swift's own
// output). Swift joined the app DB's split definitions, sender overrides, account addresses and reminder returns.
// Phase 5 had the host pass them with each request as a TriageContext (plan decision 8); since P6-u2 the splits,
// overrides and returns are the core's own definitions (userrecord_defs.go), read for a request that leaves them out
// (TriageContext.Stored), and the account addresses, clock and zone still come from the host. Either way the SQL binds
// them: the overrides as IN lists (SQLite builds each one's index once per statement), an account's address by its ID,
// and the unseen returns as a VALUES table.

// TriageContext is a request's triage definitions: those the host passed, and the ones it left out (Stored), which
// every query here reads from the stored definitions first (resolveTriage).
type TriageContext struct {
	// Stored names the parts read from the core's definition tables instead of the fields below (P6-u2).
	Stored TriageParts
	// Splits as stored; the plan orders them by position, then id.
	Splits []triage.Split
	// Overrides pin a sender (compared ignoring ASCII case, as the app DB's NOCASE key) to Important or a split.
	Overrides         []triage.Override
	SmartInboxEnabled bool
	// Accounts are each account's own address: a conversation it wrote in is Important.
	Accounts []TriageAccount
	// Returns are the unseen reminder returns, one row per Message-ID.
	Returns []ReminderReturn
	// Now and Location are the host's clock and zone, for a query: criterion's dates.
	Now      time.Time
	Location *time.Location
}

// TriageAccount is one account's own address.
type TriageAccount struct {
	AccountID string
	Address   string
}

// ReminderReturn is one Message-ID an unseen reminder return names, in its account, and when it came back.
type ReminderReturn struct {
	AccountID    string
	RFCMessageID string
	ReturnedAt   float64
}

// binder numbers a statement's parameters (?1, ?2, …) so fragments built in any order bind the right values, and
// one bound value can be read in several places.
type binder struct{ args []any }

func (b *binder) bind(value any) string {
	b.args = append(b.args, value)
	return "?" + strconv.Itoa(len(b.args))
}

// add numbers fragment's plain placeholders, in order, with args. Fragments hold no '?' inside a string literal.
func (b *binder) add(fragment string, args []any) string {
	var out strings.Builder
	next := 0
	for i := 0; i < len(fragment); i++ {
		c := fragment[i]
		if c == '?' && (i+1 == len(fragment) || fragment[i+1] < '0' || fragment[i+1] > '9') {
			if next == len(args) {
				panic("binder: more placeholders than arguments")
			}
			out.WriteString(b.bind(args[next]))
			next++
			continue
		}
		out.WriteByte(c)
	}
	if next != len(args) {
		panic("binder: more arguments than placeholders")
	}
	return out.String()
}

func (b *binder) list(values []string) string {
	if len(values) == 0 {
		return "NULL"
	}
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = b.bind(v)
	}
	return strings.Join(parts, ", ")
}

// splitSenderSQL is `m`'s sender as EmailAddress.normalized compares it: trimmed and lowercased (InboxSplitSQL's
// senderSQL; from_email holds a bare address).
const splitSenderSQL = "lower(trim(m.from_email, ' ' || char(9, 10, 11, 12, 13)))"

// splitCategorySQL is `m`'s category as SmartCategory(rawValue:) ?? .unknown reads it.
var splitCategorySQL = "CASE WHEN m.smart_category IN ('" + strings.Join(triage.Categories, "', '") +
	"') THEN m.smart_category ELSE '" + triage.CategoryUnknown + "' END"

// liveInboxSQL: `t` is a live Inbox message, by its memberships or its own path before it has any.
var liveInboxSQL = liveRow("t") + ` AND (
            EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = t.id AND mm.mailbox_path = 'INBOX' COLLATE NOCASE)
            OR (t.mailbox_path = 'INBOX' COLLATE NOCASE AND NOT EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = t.id))
        )`

const labelSQL = `EXISTS (SELECT 1 FROM message_label_assignments la WHERE la.message_id = m.id AND la.label_id = %s)`

// triageSQL compiles one context's pieces into a statement's binder.
type triageSQL struct {
	b    *binder
	ctx  TriageContext
	plan triage.Plan
	// returnsSQL and emailsSQL are bound on first use (a statement binds only what it reads: SQLite refuses a
	// value bound past its last parameter) and then read in place.
	returnsSQL, emailsSQL *string
}

func newTriageSQL(b *binder, ctx TriageContext) *triageSQL {
	return &triageSQL{b: b, ctx: ctx, plan: triage.NewPlan(ctx.Splits, ctx.Overrides)}
}

// returns is the VALUES table of the unseen returns (columns account, Message-ID, returned at); empty without
// returns.
func (t *triageSQL) returns() string {
	if t.returnsSQL == nil {
		text := ""
		if len(t.ctx.Returns) > 0 {
			rows := make([]string, len(t.ctx.Returns))
			for i, r := range t.ctx.Returns {
				rows[i] = "(" + t.b.bind(r.AccountID) + ", " + t.b.bind(r.RFCMessageID) + ", " + t.b.bind(r.ReturnedAt) + ")"
			}
			text = "(VALUES " + strings.Join(rows, ", ") + ")"
		}
		t.returnsSQL = &text
	}
	return *t.returnsSQL
}

// emails is `CASE m.account_id WHEN … THEN address … END`; empty without accounts.
func (t *triageSQL) emails() string {
	if t.emailsSQL == nil {
		text := ""
		if len(t.ctx.Accounts) > 0 {
			var cases strings.Builder
			seen := map[string]bool{}
			for _, a := range t.ctx.Accounts {
				if seen[a.AccountID] {
					continue // the first row wins, as one accounts row per ID
				}
				seen[a.AccountID] = true
				cases.WriteString(" WHEN " + t.b.bind(a.AccountID) + " THEN " + t.b.bind(a.Address))
			}
			text = "CASE m.account_id" + cases.String() + " END"
		}
		t.emailsSQL = &text
	}
	return *t.emailsSQL
}

// writtenIn is InboxSplitSQL.writtenInPredicate: a live message of m's thread and account sent from the account's
// own address (`+` keeps the planner on messages_thread_id).
func (t *triageSQL) writtenIn() string {
	if t.emails() == "" {
		return "0"
	}
	return `m.thread_id IS NOT NULL AND EXISTS (
            SELECT 1 FROM messages w
            WHERE w.thread_id = m.thread_id AND +w.account_id = m.account_id
              AND ` + liveRow("w") + ` AND w.from_email = (` + t.emails() + `) COLLATE NOCASE
        )`
}

// returnedMessages is the CTE `returned_messages(id, thread_id, account_id, returned_at)`: the live Inbox messages
// the unseen returns name, each with its return's time, read from the returns to their messages through
// messages_account_rfc_message_id (CROSS JOIN holds that order, as Swift's). A statement that reads
// returnedReminder or returnedReminderAt starts `WITH` it; "" without returns. Swift joined the returns to their
// messages again for every conversation it tested (R5: a 100-return split page over 100k messages took 20 s); here
// that join runs once per statement, and each conversation looks its messages up in the result (SQLite indexes
// the materialized table for the lookup).
func (t *triageSQL) returnedMessages() string {
	if t.returnsSQL == nil || *t.returnsSQL == "" {
		return ""
	}
	return `returned_messages(id, thread_id, account_id, returned_at) AS MATERIALIZED (
            SELECT t.id, t.thread_id, t.account_id, x.column3
            FROM ` + *t.returnsSQL + ` x
            CROSS JOIN messages t ON t.account_id = x.column1 AND t.rfc_message_id = x.column2
            WHERE ` + liveInboxSQL + `
        )`
}

// withReturnedMessages is statement with returnedMessages' CTE in front when it has one (statement doesn't start
// with its own WITH).
func (t *triageSQL) withReturnedMessages(statement string) string {
	if cte := t.returnedMessages(); cte != "" {
		return "WITH " + cte + "\n" + statement
	}
	return statement
}

// unseenReturnsOfConversation are the subqueries over returned_messages of m's conversation, in its account: the
// message itself, and the rest of its thread. Swift's single OR of the two can't use an index; two lookups can.
func (t *triageSQL) unseenReturnsOfConversation(selected string) (own, thread string) {
	return `SELECT ` + selected + ` FROM returned_messages x WHERE x.id = m.id AND x.account_id = m.account_id`,
		`SELECT ` + selected + ` FROM returned_messages x
            WHERE m.thread_id IS NOT NULL AND x.thread_id = m.thread_id AND x.account_id = m.account_id`
}

// returnedReminder is InboxSplitSQL.returnedReminderPredicate.
func (t *triageSQL) returnedReminder() string {
	if t.returns() == "" {
		return "0"
	}
	own, thread := t.unseenReturnsOfConversation("1")
	return "(EXISTS (" + own + ") OR EXISTS (" + thread + "))"
}

// returnedReminderAt is InboxSplitSQL.returnedReminderAtSQL: when m's conversation came back, or NULL.
func (t *triageSQL) returnedReminderAt() string {
	if t.returns() == "" {
		return "NULL"
	}
	own, thread := t.unseenReturnsOfConversation("MAX(x.returned_at)")
	// The later of the two; max() is NULL when either is.
	return "COALESCE(max((" + own + "), (" + thread + ")), (" + own + "), (" + thread + "))"
}

// pinnedAddresses are the stored addresses pinned to each of the plan's live targets (the app DB's key, compared
// ignoring ASCII case).
func (t *triageSQL) pinnedAddresses() map[string][]string {
	addresses := map[string][]string{}
	for _, rule := range t.plan.Rules {
		if rule.Kind == triage.RuleSender && addresses[rule.Target] == nil {
			addresses[rule.Target] = []string{}
		}
	}
	for _, o := range t.ctx.Overrides {
		if list, live := addresses[o.Target]; live {
			addresses[o.Target] = append(list, o.Address)
		}
	}
	return addresses
}

// pinned is `m`'s sender pinned to one of addresses (InboxSplitSQL.overridePredicate's lookup).
func (t *triageSQL) pinned(addresses []string) string {
	if len(addresses) == 0 {
		return "0"
	}
	return splitSenderSQL + " COLLATE NOCASE IN (" + t.b.list(addresses) + ")"
}

// assignment is InboxSplitSQL.assignmentExpression: `CASE … END` giving m's split ID, following the plan's rules in
// order, else 'important'. returnedReminder is the returned-reminder test to use (a conversation's may be known).
func (t *triageSQL) assignment(returnedReminder string) string {
	var whens []string
	addresses := t.pinnedAddresses()
	done := map[string]bool{}
	for _, rule := range t.plan.Rules {
		switch rule.Kind {
		case triage.RuleReturnedReminder:
			whens = append(whens, "WHEN "+returnedReminder+" THEN '"+triage.ImportantID+"'")
		case triage.RuleSender:
			// One WHEN per live target, not per address.
			if done[rule.Target] {
				continue
			}
			done[rule.Target] = true
			whens = append(whens, "WHEN "+t.pinned(addresses[rule.Target])+" THEN "+t.b.bind(rule.Target))
		case triage.RuleWrittenIn:
			whens = append(whens, "WHEN "+t.writtenIn()+" THEN '"+triage.ImportantID+"'")
		case triage.RuleSplit:
			whens = append(whens, "WHEN "+t.source(rule.Split.Source)+" THEN "+t.b.bind(rule.Split.ID))
		}
	}
	return "CASE " + strings.Join(whens, "\n") + " ELSE '" + triage.ImportantID + "' END"
}

// tab is InboxSplitSQL.tabPredicate over the split ID column: `column = ?`, or for Important, 'important' plus the
// splits shown there.
func (t *triageSQL) tab(split, column string) string {
	if split != triage.ImportantID {
		return column + " = " + t.b.bind(split)
	}
	ids := []string{triage.ImportantID}
	for _, s := range t.plan.Splits {
		if s.AlsoShowInImportant {
			ids = append(ids, s.ID)
		}
	}
	return column + " IN (" + t.b.list(ids) + ")"
}

func (t *triageSQL) source(source triage.Source) string {
	switch source.Kind {
	case triage.SourceCategory:
		if len(source.Categories) == 0 {
			return "0"
		}
		values := sortedUnique(source.Categories)
		return "(" + splitCategorySQL + ") IN (" + t.b.list(values) + ")"
	case triage.SourceLabel:
		return fmt.Sprintf(labelSQL, t.b.bind(source.LabelID))
	case triage.SourceFilter:
		if len(source.Criteria) == 0 {
			return "0"
		}
		parts := make([]string, len(source.Criteria))
		for i, c := range source.Criteria {
			parts[i] = "(" + t.criterion(c) + ")"
		}
		return strings.Join(parts, " AND ")
	}
	return "0"
}

// likeEscaped is InboxSplitSQL.likeEscaped.
func likeEscaped(value string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
}

func (t *triageSQL) criterion(c triage.Criterion) string {
	switch c.Field {
	case triage.FieldSender:
		return splitSenderSQL + " = " + t.b.bind(triage.NormalizedAddress(c.Value))
	case triage.FieldDomain:
		return splitSenderSQL + ` LIKE '%@' || ` + t.b.bind(likeEscaped(triage.Lowercased(c.Value))) + ` ESCAPE '\'`
	case triage.FieldRecipient:
		// Recipients are newline-separated; matching between newlines keeps "ateam@x" from matching "team@x".
		return `(char(10) || lower(m.to_emails) || char(10) || lower(COALESCE(m.cc_emails, '')) || char(10))
                    LIKE '%' || char(10) || ` + t.b.bind(likeEscaped(triage.Lowercased(c.Value))) + ` || char(10) || '%' ESCAPE '\'`
	case triage.FieldSubjectContains:
		return "m.subject LIKE " + t.b.bind(searchPattern(c.Value)) + ` ESCAPE '\' COLLATE NOCASE`
	case triage.FieldLabel:
		return fmt.Sprintf(labelSQL, t.b.bind(c.Value))
	case triage.FieldQuery:
		// A query this grammar can't read (say, one synced from a newer device) matches nothing.
		parsed, err := searchquery.Parse(c.Value, t.ctx.Now, t.ctx.Location)
		if err != nil {
			return "0"
		}
		predicate, args := searchMembershipPredicate(parsed)
		return "EXISTS (SELECT 1 FROM mail_search_documents d WHERE d.message_id = m.id AND " + t.b.add(predicate, args) + ")"
	}
	return "0"
}

// inboxFilter is Swift's mailboxFilter for the Inbox: the WHERE terms after `m.is_deleted = 0`.
func (d *DB) inboxFilter(ctx context.Context, b *binder, accounts store.AccountFilter, query string) (string, error) {
	hasMembership, err := d.hasAnyMembership(ctx)
	if err != nil {
		return "", err
	}
	var clause string
	if hasMembership {
		membership, args := mailboxMembershipFilter("INBOX", accounts)
		clause = b.add(membership, args)
	} else {
		accountSQL, args := accountClause(accounts, "m.account_id")
		clause = b.add("AND m.mailbox_path = ? COLLATE NOCASE "+accountSQL, append([]any{"INBOX"}, args...))
	}
	search, searchArgs := searchClause(query, "m.")
	return clause + "\n" + ruleActionExclusion("INBOX") + "\n" + b.add(search, searchArgs), nil
}

// inboxConversations is Swift's inboxConversations: `WITH` the Inbox's candidates and ranked (conversationRanking)
// plus conversations: each conversation's key, is_unread, returned_at (a returned reminder's time) and split_id, its
// newest Inbox message's split. columns must include m.id, m.is_seen and m.sent_at; extra narrows the candidates.
func (d *DB) inboxConversations(
	ctx context.Context, t *triageSQL, columns, extra string, accounts store.AccountFilter, query string,
) (string, error) {
	filter, err := d.inboxFilter(ctx, t.b, accounts, query)
	if err != nil {
		return "", err
	}
	returnedAt := t.returnedReminderAt()
	assignment := t.assignment("b.returned_at IS NOT NULL")
	with := "WITH "
	if cte := t.returnedMessages(); cte != "" {
		with += cte + ",\n        "
	}
	// MATERIALIZED: flattened, SQLite would run the returned-at subquery for each use.
	return with + `candidates AS (
            SELECT ` + columns + `,
                ` + conversationKeySQL + ` AS conversation_key
            FROM messages m
            WHERE ` + liveRow("m") + `
            ` + filter + `
            ` + extra + `
        ), ranked AS (
            SELECT c.*,
                MAX(CASE WHEN c.is_seen = 0 THEN 1 ELSE 0 END)
                    OVER (PARTITION BY c.conversation_key) AS is_unread,
                ROW_NUMBER() OVER (
                    PARTITION BY c.conversation_key
                    ORDER BY c.sent_at DESC, c.id DESC
                ) AS recency_rank
            FROM candidates c
        ),
        conversation_returns AS MATERIALIZED (
            SELECT r.conversation_key, r.is_unread, r.id AS newest_id, ` + returnedAt + ` AS returned_at
            FROM ranked r JOIN messages m ON m.id = r.id
            WHERE r.recency_rank = 1
        ),
        conversations AS (
            SELECT b.conversation_key, b.is_unread, b.returned_at, ` + assignment + ` AS split_id
            FROM conversation_returns b JOIN messages m ON m.id = b.newest_id
        )`, nil
}

// SplitQuery is one Inbox split tab's list or count.
type SplitQuery struct {
	Triage   TriageContext
	Accounts store.AccountFilter
	Query    string
	SplitID  string
	Limit    int
	// UnreadOnly is the tab's Unread only (store.MailboxQuery.UnreadOnly): its older mail is its accounts' unread
	// Inbox mail. The rows are the same.
	UnreadOnly bool
}

// splitPageStatement is Swift's splitListStatement: a tab's page, returned reminders on top (newest return first),
// then newest first. The page is picked from the narrow ranking; only its rows read the list columns.
func (d *DB) splitPageStatement(ctx context.Context, q SplitQuery) (string, []any, error) {
	b := &binder{}
	t := newTriageSQL(b, q.Triage)
	conversations, err := d.inboxConversations(ctx, t, "m.id, m.is_seen, m.sent_at", "", q.Accounts, q.Query)
	if err != nil {
		return "", nil, err
	}
	tab := t.tab(q.SplitID, "c.split_id")
	return conversations + `
            SELECT ` + listColumns + `, m.account_id AS owner_account_id, page.page_returned_at AS reminder_returned_at
            FROM (
                SELECT r.id AS page_id, r.sent_at AS page_sent_at, c.returned_at AS page_returned_at
                FROM ranked r JOIN conversations c ON c.conversation_key = r.conversation_key
                WHERE ` + tab + `
                ORDER BY c.returned_at IS NULL, c.returned_at DESC, r.sent_at DESC, r.id DESC
                LIMIT ` + b.bind(boundedLimit(q.Limit)) + `
            ) page
            JOIN messages m ON m.id = page.page_id
            ORDER BY page.page_returned_at IS NULL, page.page_returned_at DESC, page.page_sent_at DESC, page.page_id DESC`,
		b.args, nil
}

// SplitPage is Swift `inboxSplitListMessages`: one Inbox tab's messages. Every message lists with its conversation,
// under the conversation's split, so a tab's rows group into whole conversations and agree with its unread count.
func (d *DB) SplitPage(ctx context.Context, q SplitQuery) ([]store.MailboxListMessage, error) {
	var err error
	if q.Triage, err = d.resolveTriage(ctx, q.Triage); err != nil {
		return nil, err
	}
	if page, ok, err := d.splitPageWalked(ctx, q); err != nil || ok {
		return page, err
	}
	statement, args, err := d.splitPageStatement(ctx, q)
	if err != nil {
		return nil, err
	}
	return d.queryList(ctx, statement, args...)
}

// SplitMessageCount is Swift `inboxSplitMessageCount`: how many messages SplitPage would list without a limit.
func (d *DB) SplitMessageCount(ctx context.Context, q SplitQuery) (int, error) {
	var err error
	if q.Triage, err = d.resolveTriage(ctx, q.Triage); err != nil {
		return 0, err
	}
	if count, ok, err := d.splitMessageCountGrouped(ctx, q); err != nil || ok {
		return count, err
	}
	b := &binder{}
	t := newTriageSQL(b, q.Triage)
	conversations, err := d.inboxConversations(ctx, t, "m.id, m.is_seen, m.sent_at", "", q.Accounts, q.Query)
	if err != nil {
		return 0, err
	}
	statement := conversations + `
            SELECT COUNT(*)
            FROM ranked r JOIN conversations c ON c.conversation_key = r.conversation_key
            WHERE ` + t.tab(q.SplitID, "c.split_id")
	var count int
	if err := d.queryRow(ctx, statement, b.args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("core store: split count: %w", err)
	}
	return count, nil
}

// SplitCountOverlay is the app's optimistic changes during an Undo window (InboxSplitCountOverlay): hidden messages
// are left out, and a seen change counts as made.
type SplitCountOverlay struct {
	Hidden []string
	Seen   map[string]bool
}

// SplitTabCount is one tab's unread conversations.
type SplitTabCount struct {
	SplitID string
	Unread  int
}

// splitCountStatement is Swift's splitCountStatement: unread conversations per split. From the unread messages
// where that applies (splitCountStatementFromUnread), else from the ranking.
func (d *DB) splitCountStatement(
	ctx context.Context, t *triageSQL, accounts store.AccountFilter, query string, overlay SplitCountOverlay,
) (string, error) {
	if statement, err := d.splitCountStatementFromUnread(ctx, t, accounts, query, overlay); err != nil || statement != "" {
		return statement, err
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
	columns := `m.id, CASE WHEN m.id IN (` + t.b.list(read) + `) THEN 1 WHEN m.id IN (` + t.b.list(unread) + `) THEN 0
                    ELSE m.is_seen END AS is_seen, m.sent_at`
	extra := ""
	if hidden := sortedUnique(overlay.Hidden); len(hidden) > 0 {
		extra = "AND m.id NOT IN (" + t.b.list(hidden) + ")"
	}
	conversations, err := d.inboxConversations(ctx, t, columns, extra, accounts, query)
	if err != nil {
		return "", err
	}
	return conversations + `
            SELECT split_id, COUNT(*) AS unread_count
            FROM conversations
            WHERE is_unread = 1
            GROUP BY split_id`, nil
}

// SplitCounts is Swift `inboxSplitUnreadConversationCounts`: every tab's unread conversations, in tab order, 0
// included; a conversation counts once, under its newest Inbox message's split, when any of its Inbox messages is
// unread; Important also counts the splits shown there. The All tab's count (triage.AllID) comes last: every unread
// Inbox conversation once, whichever split it sorts into. Without a search the All tab is the Inbox count
// (UnreadConversationCount): a windowed account adds the unread mail only the server holds, as the badge does. The
// other tabs count the mail on the device, which triage needs (the scroll-past-window design, "Counts and the
// badge"), so the tabs need not add up to it.
func (d *DB) SplitCounts(
	ctx context.Context, tc TriageContext, accounts store.AccountFilter, query string, overlay SplitCountOverlay,
) ([]SplitTabCount, error) {
	tc, err := d.resolveTriage(ctx, tc)
	if err != nil {
		return nil, err
	}
	b := &binder{}
	t := newTriageSQL(b, tc)
	statement, err := d.splitCountStatement(ctx, t, accounts, query, overlay)
	if err != nil {
		return nil, err
	}
	rows, err := d.query(ctx, statement, b.args...)
	if err != nil {
		return nil, fmt.Errorf("core store: split counts: %w", err)
	}
	defer rows.Close()
	bySplit := map[string]int{}
	for rows.Next() {
		var split string
		var count int
		if err := rows.Scan(&split, &count); err != nil {
			return nil, fmt.Errorf("core store: split counts: %w", err)
		}
		bySplit[split] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: split counts: %w", err)
	}
	tabs := t.plan.Tabs()
	counts := make([]SplitTabCount, len(tabs))
	for i, tab := range tabs {
		counts[i] = SplitTabCount{SplitID: tab, Unread: bySplit[tab]}
	}
	important := bySplit[triage.ImportantID]
	for _, s := range t.plan.Splits {
		if s.AlsoShowInImportant {
			important += bySplit[s.ID]
		}
	}
	counts[0].Unread = important
	all := 0
	for _, count := range bySplit {
		all += count
	}
	if query == "" {
		extra, err := d.serverOnlyInboxConversations(ctx, accounts)
		if err != nil {
			return nil, err
		}
		all = max(0, all+extra)
	}
	return append(counts, SplitTabCount{SplitID: triage.AllID, Unread: all}), nil
}

// SplitAssignment is one message's split.
type SplitAssignment struct {
	MessageID        string
	SplitID          string
	ShownInImportant bool
}

// splitIDChunk is Swift's chunk of 500 IDs per statement.
const splitIDChunk = 500

// SplitAssignments is Swift `inboxSplitAssignments(messageIDs:)`: each stored message's split under the context's
// plan, whatever folder it is in, in request order (each ID once); a message not stored is left out.
func (d *DB) SplitAssignments(ctx context.Context, tc TriageContext, messageIDs []string) ([]SplitAssignment, error) {
	tc, err := d.resolveTriage(ctx, tc)
	if err != nil {
		return nil, err
	}
	ids := firstOccurrences(messageIDs)
	found := map[string]string{}
	var plan triage.Plan
	for start := 0; start < len(ids); start += splitIDChunk {
		chunk := ids[start:min(start+splitIDChunk, len(ids))]
		b := &binder{}
		t := newTriageSQL(b, tc)
		plan = t.plan
		assignment := t.assignment(t.returnedReminder())
		rows, err := d.query(ctx, t.withReturnedMessages(`SELECT m.id, `+assignment+` AS split_id
            FROM messages m
            WHERE m.id IN (`+b.list(chunk)+`) AND `+visible("m")), b.args...)
		if err != nil {
			return nil, fmt.Errorf("core store: split assignments: %w", err)
		}
		for rows.Next() {
			var id, split string
			if err := rows.Scan(&id, &split); err != nil {
				rows.Close()
				return nil, fmt.Errorf("core store: split assignments: %w", err)
			}
			found[id] = split
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("core store: split assignments: %w", err)
		}
	}
	out := []SplitAssignment{}
	for _, id := range ids {
		if split, ok := found[id]; ok {
			out = append(out, SplitAssignment{MessageID: id, SplitID: split, ShownInImportant: plan.ImportantTabIncludes(split)})
		}
	}
	return out, nil
}

// ReminderChips is Swift `withReminderReturns` (until P5-r2): each listed message's reminder chip (when its conversation came
// back), for a list outside the split tabs. No unseen return, the usual case, reads nothing.
func (d *DB) ReminderChips(ctx context.Context, tc TriageContext, messages []store.MailboxListMessage) error {
	if len(messages) == 0 {
		return nil
	}
	tc, err := d.resolveTriage(ctx, tc)
	if err != nil {
		return err
	}
	if len(tc.Returns) == 0 || len(messages) == 0 {
		return nil
	}
	ids := make([]string, len(messages))
	for i, m := range messages {
		ids[i] = m.ID
	}
	times := map[string]float64{}
	for start := 0; start < len(ids); start += splitIDChunk {
		chunk := ids[start:min(start+splitIDChunk, len(ids))]
		b := &binder{}
		t := newTriageSQL(b, tc)
		rows, err := d.query(ctx, t.withReturnedMessages(`SELECT m.id, `+t.returnedReminderAt()+` AS at FROM messages m
            WHERE m.id IN (`+b.list(chunk)+`) AND `+visible("m")), b.args...)
		if err != nil {
			return fmt.Errorf("core store: reminder chips: %w", err)
		}
		for rows.Next() {
			var id string
			var at *float64
			if err := rows.Scan(&id, &at); err != nil {
				rows.Close()
				return fmt.Errorf("core store: reminder chips: %w", err)
			}
			if at != nil {
				times[id] = *at
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return fmt.Errorf("core store: reminder chips: %w", err)
		}
	}
	for i := range messages {
		if at, ok := times[messages[i].ID]; ok {
			messages[i].ReturnedReminderAt = &at
		}
	}
	return nil
}

func firstOccurrences(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
