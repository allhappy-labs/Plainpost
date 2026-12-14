package sqlite

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Conversation rows and keyset pages (client-runtime design §4.2, slice C1): MailboxRows is Swift's
// MessageRowModel.threadedRows ported into the core, so a page holds whole conversations and a cursor continues after
// the last one. Protocol/core-api-v1/fixtures/calls-pages.json pins it (captured from Swift's threadedRows by
// Tests/PlainpostUITests/ConversationRowsCaptureTests).
//
// A date list's page walks the list's messages in row order (sent_at DESC with none last, then id ASC) from the
// cursor, through the same statements MailboxPage reads (listWalk), and emits a conversation when the walk reaches
// its newest message: a row's place is its newest message's, so each conversation is emitted once, on the page where
// that message falls. Which message is the newest, and the row's count, unread state and labels, come from the
// conversation's messages in the list (one more read of the same list, by thread, per batch). A cursor is the
// newest message's (sent_at, id) of the page's last row; the next page's walk starts after it with a range of the
// date index, so page N costs what page 1 does.

// ErrStaleCursor is a list or MessagesQuery cursor this store can't continue: from another query, from another file
// (a reset: another key), from before a write (a list's), or not authentic (core-api-v1 stale_cursor).
var ErrStaleCursor = errors.New("core store: stale cursor")

// rowsMaxLimit is MailboxRows' and MessagesQuery's most rows per page (core-api-v1).
const rowsMaxLimit = 1000

// rowKey is a row's place in its list's order: the newest message's sent_at and id, and in the Important split the
// conversation's returned reminder (returnedFirst).
type rowKey struct {
	returned *float64
	sentAt   *float64
	id       string
}

// listWalk is how a list statement orders and bounds its messages: MailboxPage's own (the zero value), a
// MailboxRows walk (rows: row order after boundary; undated: only the messages without a date), or the members of
// some conversations (threads, legacy subjects or ids: no order, no limit, and no forced walk).
type listWalk struct {
	rows     bool
	page     int // a rows walk's page: the rows the request needs, which sizes the sparse test, not the batch read
	boundary *rowKey
	undated  bool
	threads  []string
	legacy   []string
	ids      []string
}

func (w listWalk) isMembers() bool { return w.threads != nil || w.legacy != nil || w.ids != nil }

// strategyLimit is the row count a list's sparse test measures its size against: a rows walk's page, and for any
// other read its own limit. A rows walk reads batches of one and a half times its page (and the next steps' own
// sizes), so measuring against the batch tipped a list just past the page's bound into the sparse statement, which
// sorts the whole list: the sent list took 10 ms where the same page of MailboxPage's dense walk took 0.4.
func (w listWalk) strategyLimit(limit int) int {
	if w.page > 0 {
		return w.page
	}
	return limit
}

// tail ends a list statement whose last term is a WHERE condition over alias ("m." or "" for unaliased columns):
// MailboxPage's ORDER BY (pageOrder, or the date walk's) and LIMIT; a rows walk's keyset, row order and LIMIT; or the
// members' filter. It answers the SQL and its arguments, in order.
func (w listWalk) tail(alias string, limit int, pageOrder string) (string, []any) {
	switch {
	case w.threads != nil:
		return "\n            AND " + alias + "thread_id IN (" + placeholders(len(w.threads)) + ")", toArgs(w.threads)
	case w.legacy != nil:
		// The thr_uid_ prefix as a range of messages_thread_id (LIKE would fold case, and hasPrefix doesn't).
		return "\n            AND " + alias + "thread_id >= 'thr_uid_' AND " + alias + "thread_id < 'thr_uid`'" +
			" AND plainpost_normalized_subject(" + alias + "subject) IN (" + placeholders(len(w.legacy)) + ")", toArgs(w.legacy)
	case w.ids != nil:
		return "\n            AND " + alias + "id IN (" + placeholders(len(w.ids)) + ")", toArgs(w.ids)
	case !w.rows:
		if pageOrder == "" {
			pageOrder = "ORDER BY " + alias + "sent_at DESC, " + alias + "id DESC"
		}
		return "\n            " + pageOrder + "\n            LIMIT ?", []any{limit}
	}
	var clause string
	var args []any
	switch b := w.boundary; {
	case b == nil && !w.undated:
	case w.undated && (b == nil || b.sentAt != nil):
		clause = "\n            AND " + alias + "sent_at IS NULL"
	case b.sentAt == nil:
		clause = "\n            AND " + alias + "sent_at IS NULL AND " + alias + "id > ?"
		args = []any{b.id}
	default:
		// A range of the date index from the boundary's time, then that time's later ids.
		clause = "\n            AND " + alias + "sent_at <= ? AND (" + alias + "sent_at < ? OR " + alias + "id > ?)"
		args = []any{*b.sentAt, *b.sentAt, b.id}
	}
	return clause + "\n            ORDER BY " + alias + "sent_at DESC, " + alias + "id ASC\n            LIMIT ?", append(args, limit)
}

// walkList reads q's list (mailbox, folder, flagged, sent, done, label, muted or contact) as w walks it, at most
// limit messages.
func (d *DB) walkList(ctx context.Context, q store.MailboxQuery, w listWalk, limit int) ([]store.MailboxListMessage, error) {
	switch q.Kind {
	case store.ListMailbox:
		return d.mailboxListMessages(ctx, q.Path, q.Accounts, limit, q.Query, w)
	case store.ListFolder:
		return d.folderListMessages(ctx, q.AccountID, q.Path, limit, w)
	case store.ListFlagged:
		return d.flaggedListMessages(ctx, q.Accounts, q.ExcludedPaths, limit, w)
	case store.ListSent:
		return d.sentListMessages(ctx, q.Accounts, q.SentMailboxes, limit, q.Query, w)
	case store.ListDone:
		return d.doneListMessages(ctx, q.Done, limit, w)
	case store.ListLabel:
		return d.labelListMessages(ctx, q.LabelID, q.Accounts, limit, w)
	case store.ListMuted:
		return d.mutedListMessages(ctx, q.Roots, q.AccountRoots, q.Accounts, limit, w)
	case store.ListContact:
		return d.contactListMessages(ctx, q.Address, q.OwnAddresses, q.Accounts, limit, w)
	default:
		return nil, fmt.Errorf("core store: list kind %d has no conversation rows", q.Kind)
	}
}

// RowsQuery is a MailboxRows request for the store: List names a date list (mailbox, folder, flagged, sent, done) or
// a per-conversation list (label, muted, contact: one message per conversation key, which its row speaks for alone),
// or Split an Inbox split tab. Triage is the chips' context (nil: the stored returns); a split's is its own. Grouping
// is what a row is (core/ffi checks which lists take which).
type RowsQuery struct {
	List     store.MailboxQuery
	Split    *SplitQuery
	Triage   *TriageContext
	Limit    int
	Grouping Grouping
	// cut, when set, leaves out the rows whose newest message was sent before it or has no date (older_mail.go:
	// they wait for their folder's older mail); a returned reminder listed first still lists. MailboxRows sets it
	// from the list's folders.
	cut *float64
}

// Grouping is what a MailboxRows row is (issue 97): a conversation (threadedRows), each message of the list on its
// own (Sent, an account's folder, an account's Inbox split, as the apps list them), or each conversation's newest
// message in the list on its own (the Starred mailbox). A row of the last two speaks for its message alone: count 1,
// its own unread state, labels and reminder chip. The order and the cursors are the same.
type Grouping int

const (
	GroupConversations Grouping = iota
	GroupMessages
	GroupNewest
)

// ConversationRow is one MailboxRows row: the conversation's newest message and what its messages in the list say.
type ConversationRow struct {
	Newest             store.MailboxListMessage
	Count              int
	Unread             bool
	Pinned             bool
	HasLabels          bool
	Labels             []string
	ReturnedReminderAt *float64
}

// RowsPage is a page of rows and the cursor of the next ("" when this page holds the last row). Older, on the last
// page of a list whose folders have older mail to load, says so (nil: the list is whole, or a later page follows).
type RowsPage struct {
	Rows  []ConversationRow
	Next  string
	Older *OlderMail
}

// OlderMail is a list's older mail still to load (core-api-v1 MailboxRows.older): available, or Failed with
// RetryAfter, the time (seconds since 1970) after which a scroll may ask again (a tap may ask at once).
type OlderMail struct {
	Failed     bool
	RetryAfter float64
}

// OlderMailRetryDelay is how long a failed attempt to load older mail keeps a scroll from asking again (seconds).
const OlderMailRetryDelay = 30.0

// olderMail is the state the list's blocking edge answers.
func olderMail(edge OlderMailEdge) *OlderMail {
	if edge.FailedAt != nil {
		return &OlderMail{Failed: true, RetryAfter: *edge.FailedAt + OlderMailRetryDelay}
	}
	return &OlderMail{}
}

// MailboxRows is one page of q's conversation rows after the cursor after ("" for the first), for the request whose
// fingerprint (core/ffi's digest of its query, without its limit and clock) the cursor must carry.
func (d *DB) MailboxRows(ctx context.Context, q RowsQuery, after, fingerprint string) (RowsPage, error) {
	if q.Limit < 1 || q.Limit > rowsMaxLimit {
		return RowsPage{}, fmt.Errorf("core store: rows limit %d is outside 1…%d", q.Limit, rowsMaxLimit)
	}
	codec, err := d.listCursorCodec(ctx)
	if err != nil {
		return RowsPage{}, err
	}
	// The change log's seq before the page: a write during or after it moves the log, so the next page's cursor
	// is stale rather than continuing over a store its page didn't see.
	seq, err := d.LastChangeSeq(ctx)
	if err != nil {
		return RowsPage{}, err
	}
	var boundary *rowKey
	if after != "" {
		if boundary, err = codec.decode(after, fingerprint, seq, true); err != nil {
			return RowsPage{}, err
		}
	}
	edges, err := d.ListOlderMailEdges(ctx, q)
	if err != nil {
		return RowsPage{}, err
	}
	blocking, blocked := BlockingEdge(edges)
	if blocked {
		q.cut = &blocking.Cut
	}
	rows, err := d.listRows(ctx, q, boundary, q.Limit+1)
	if err != nil {
		return RowsPage{}, err
	}
	page := RowsPage{Rows: make([]ConversationRow, 0, min(len(rows), q.Limit))}
	if len(rows) > q.Limit {
		last := rows[q.Limit-1].key
		if page.Next, err = codec.encode(last, fingerprint, seq); err != nil {
			return RowsPage{}, err
		}
		rows = rows[:q.Limit]
	} else if blocked {
		page.Older = olderMail(blocking)
	}
	for _, r := range rows {
		page.Rows = append(page.Rows, r.row)
	}
	return page, nil
}

// listRows reads at most need of q's rows after boundary, cut at q.cut.
func (d *DB) listRows(ctx context.Context, q RowsQuery, boundary *rowKey, need int) ([]conversationRow, error) {
	var rows []conversationRow
	var err error
	switch {
	case q.Split != nil && q.Grouping == GroupMessages:
		rows, err = d.splitMessageRows(ctx, *q.Split, boundary, need)
	case q.Split != nil:
		rows, err = d.splitRows(ctx, *q.Split, boundary, need)
	default:
		rows, err = d.dateRows(ctx, q, boundary, need)
	}
	if err != nil || q.cut == nil || q.Split == nil {
		return rows, err
	}
	// A split tab's rows come ranked: the returned reminders listed first (always kept), then by date, so the rows
	// below the cut are a tail.
	kept := rows[:0]
	for _, r := range rows {
		if r.key.returned != nil || r.key.sentAt != nil && *r.key.sentAt >= *q.cut {
			kept = append(kept, r)
		}
	}
	return kept, nil
}

// HasRowsBetween reports whether q's list has a row whose newest message was sent at or after low and before high:
// what a step that moved q's folders' cut from high down to low made appear (LoadOlderMail's split tabs and views).
// Under Unread only (the host shows the unread rows) it is an unread row; past unreadRowsBetween rows it answers true
// without looking further.
func (d *DB) HasRowsBetween(ctx context.Context, q RowsQuery, low, high float64) (bool, error) {
	q.cut = &low
	// Past every row sent at high itself (an id above any stored one), and past the returned reminders.
	boundary := &rowKey{sentAt: &high, id: "\uffff"}
	unreadOnly := q.List.UnreadOnly || q.Split != nil && q.Split.UnreadOnly
	need := 1
	if unreadOnly {
		need = unreadRowsBetween
	}
	rows, err := d.listRows(ctx, q, boundary, need)
	if err != nil || !unreadOnly || len(rows) == need {
		return len(rows) > 0, err
	}
	return slices.ContainsFunc(rows, func(r conversationRow) bool { return r.row.Unread }), nil
}

// unreadRowsBetween is how many rows HasRowsBetween reads under Unread only.
const unreadRowsBetween = 200

// conversationRow is a row, its place and the messages it speaks for (its reminder chip is theirs).
type conversationRow struct {
	key     rowKey
	row     ConversationRow
	members []store.MailboxListMessage
}

// rowKeyOf is m's conversation under Swift's grouping key (MailThreading.listGroupKey): the thread ID; a legacy
// per-UID thread's (thr_uid_) normalized subject; a message without a thread on its own. The account isn't part of it.
func rowKeyOf(m store.MailboxListMessage) string { return conversationKey(m.ThreadID, m.ID, m.Subject) }

// newerFirst is the list order of a conversation's messages: sent_at descending, none last, then id descending; the
// first is the newest (Swift's max by sentAt ?? distantPast, then id).
func newerFirst(a, b store.MailboxListMessage) int {
	switch {
	case a.SentAt != nil && b.SentAt == nil:
		return -1
	case a.SentAt == nil && b.SentAt != nil:
		return 1
	case a.SentAt != nil && *a.SentAt != *b.SentAt:
		if *a.SentAt > *b.SentAt {
			return -1
		}
		return 1
	}
	return -strings.Compare(a.ID, b.ID)
}

// perConversation is a list whose statement keeps one message per conversation (label, muted, contact): a row of it
// is that message alone (threadMessageCount 1, its own unread state and labels), as the apps' rows of these lists
// are (DoneMailbox.rows).
func perConversation(kind store.ListKind) bool {
	return kind == store.ListLabel || kind == store.ListMuted || kind == store.ListContact
}

// rowsWalkBatch is the most messages one step of a date list's walk reads.
const rowsWalkBatch = 1000

// dateRows walks a date list from boundary until it has need rows or the list ends. By message each walked message
// is its own row; by conversation or newest a conversation's row comes where the walk reaches its newest message in
// the list (its members, read by thread, say which that is), so an older one on a later page never lists it again.
func (d *DB) dateRows(ctx context.Context, q RowsQuery, boundary *rowKey, need int) ([]conversationRow, error) {
	keyOf := rowKeyOf
	if q.Grouping == GroupMessages {
		keyOf = func(m store.MailboxListMessage) string { return m.ID }
	}
	alone := q.Grouping == GroupMessages || perConversation(q.List.Kind)
	members := map[string][]store.MailboxListMessage{}
	emitted := map[string]bool{}
	var rows []conversationRow
	walk := listWalk{rows: true, page: need, boundary: boundary}
	batch := min(need+need/2+1, rowsWalkBatch)
	ended := false
	for len(rows) < need {
		messages, err := d.walkList(ctx, q.List, walk, batch)
		if err != nil {
			return nil, err
		}
		if alone {
			// Each message is its own row; a rows walk ranks the per-conversation lists by the row's key, so each of
			// their messages is its conversation's row, alone.
			for _, m := range messages {
				members[keyOf(m)] = []store.MailboxListMessage{m}
			}
		} else if err := d.readMembers(ctx, q.List, messages, members); err != nil {
			return nil, err
		}
		for _, m := range messages {
			if q.cut != nil && (m.SentAt == nil || *m.SentAt < *q.cut) {
				// Below the cut, and so is the rest of the walk: the list ends here.
				ended = true
				break
			}
			key := keyOf(m)
			group := members[key]
			if len(group) == 0 { // gone between the two reads: the message speaks for itself
				group = []store.MailboxListMessage{m}
				members[key] = group
			}
			if group[0].ID != m.ID || emitted[key] {
				continue
			}
			emitted[key] = true
			if q.Grouping == GroupNewest {
				group = group[:1] // the newest speaks for itself; members keeps it, so the older ones stay skipped
				members[key] = group
			}
			rows = append(rows, conversationRow{key: rowKey{sentAt: m.SentAt, id: m.ID}, row: buildRow(group), members: group})
			if len(rows) == need {
				break
			}
		}
		if len(rows) == need || ended {
			break
		}
		if len(messages) < batch {
			if walk.undated || (walk.boundary != nil && walk.boundary.sentAt == nil) || walk.boundary == nil {
				break // the walk without a boundary, or the undated part, reached the list's end
			}
			walk = listWalk{rows: true, page: need, boundary: walk.boundary, undated: true}
			continue
		}
		last := messages[len(messages)-1]
		walk.boundary = &rowKey{sentAt: last.SentAt, id: last.ID}
		// The next step reads about twice the rows still missing, so few conversations past the page are read.
		batch = min(2*(need-len(rows))+16, rowsWalkBatch)
	}
	if err := d.rowChips(ctx, q.Triage, rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// readMembers reads, into members, every message of list in the conversations of messages it doesn't hold yet.
func (d *DB) readMembers(
	ctx context.Context, list store.MailboxQuery, messages []store.MailboxListMessage,
	members map[string][]store.MailboxListMessage,
) error {
	var threads, legacy, ids []string
	asked := map[string]bool{}
	for _, m := range messages {
		key := rowKeyOf(m)
		if _, held := members[key]; held || asked[key] {
			continue
		}
		asked[key] = true
		switch {
		case m.ThreadID == nil:
			ids = append(ids, m.ID)
		case strings.HasPrefix(*m.ThreadID, "thr_uid_"):
			legacy = append(legacy, strings.TrimPrefix(key, "legacy_subject_"))
		default:
			threads = append(threads, *m.ThreadID)
		}
	}
	read := func(values []string, walk func([]string) listWalk) error {
		for start := 0; start < len(values); start += splitIDChunk {
			found, err := d.walkList(ctx, list, walk(values[start:min(start+splitIDChunk, len(values))]), 0)
			if err != nil {
				return err
			}
			for _, m := range found {
				key := rowKeyOf(m)
				if asked[key] {
					members[key] = append(members[key], m)
				}
			}
		}
		return nil
	}
	if err := read(threads, func(v []string) listWalk { return listWalk{threads: v} }); err != nil {
		return err
	}
	if err := read(legacy, func(v []string) listWalk { return listWalk{legacy: v} }); err != nil {
		return err
	}
	if err := read(ids, func(v []string) listWalk { return listWalk{ids: v} }); err != nil {
		return err
	}
	for key := range asked {
		group := members[key]
		slices.SortStableFunc(group, newerFirst)
		members[key] = slices.CompactFunc(group, func(a, b store.MailboxListMessage) bool { return a.ID == b.ID })
	}
	return nil
}

// buildRow is threadedRows' row of one conversation, its messages newest first.
func buildRow(group []store.MailboxListMessage) ConversationRow {
	row := ConversationRow{Newest: group[0], Count: len(group), Labels: []string{}}
	seen := map[string]bool{}
	for _, m := range group {
		row.Unread = row.Unread || !m.IsSeen
		row.HasLabels = row.HasLabels || len(m.Labels) > 0
		for _, label := range m.Labels {
			if strings.EqualFold(label, "Pinned") {
				row.Pinned = true
				continue
			}
			if lower := swiftLowercased(label); !seen[lower] {
				seen[lower] = true
				row.Labels = append(row.Labels, label)
			}
		}
	}
	return row
}

// rowChips sets each row's reminder chip: the latest of its members' (ReminderChips, under tc or the stored
// returns).
func (d *DB) rowChips(ctx context.Context, tc *TriageContext, rows []conversationRow) error {
	if len(rows) == 0 {
		return nil
	}
	chips := TriageContext{Stored: TriageParts{Returns: true}}
	if tc != nil {
		chips = *tc
	}
	var messages []store.MailboxListMessage
	for _, r := range rows {
		messages = append(messages, r.members...)
	}
	if err := d.ReminderChips(ctx, chips, messages); err != nil {
		return err
	}
	next := 0
	for i := range rows {
		for _, m := range messages[next : next+len(rows[i].members)] {
			if at := m.ReturnedReminderAt; at != nil && (rows[i].row.ReturnedReminderAt == nil || *at > *rows[i].row.ReturnedReminderAt) {
				value := *at
				rows[i].row.ReturnedReminderAt = &value
			}
		}
		next += len(rows[i].members)
	}
	return nil
}

// splitRows is one Inbox split tab's rows after boundary, at most need: the tab's conversations, each at its newest
// Inbox message (splitRowKeysWalked, which walks the Inbox as far as the page needs; splitRowKeysRanked where that
// doesn't apply), then each conversation's Inbox messages read as the Inbox list reads them. The Important tab lists
// the conversations with a returned reminder first, the latest return first; every tab then by date.
func (d *DB) splitRows(ctx context.Context, q SplitQuery, boundary *rowKey, need int) ([]conversationRow, error) {
	var err error
	if q.Triage, err = d.resolveTriage(ctx, q.Triage); err != nil {
		return nil, err
	}
	returnedFirst := q.SplitID == triage.ImportantID
	keys, walked, err := d.splitRowKeysWalked(ctx, q, boundary, need)
	if err != nil {
		return nil, err
	}
	if !walked {
		if keys, err = d.splitRowKeysRanked(ctx, q, boundary, need); err != nil {
			return nil, err
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	inbox := store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: q.Accounts, Query: q.Query}
	ids := make([]string, len(keys))
	for i, k := range keys {
		ids[i] = k.id
	}
	newest, err := d.walkList(ctx, inbox, listWalk{ids: ids}, 0)
	if err != nil {
		return nil, err
	}
	members := map[string][]store.MailboxListMessage{}
	if err := d.readMembers(ctx, inbox, newest, members); err != nil {
		return nil, err
	}
	byID := map[string]store.MailboxListMessage{}
	for _, m := range newest {
		byID[m.ID] = m
	}
	rows := make([]conversationRow, 0, len(keys))
	for _, k := range keys {
		m, ok := byID[k.id]
		if !ok {
			continue // gone between the two reads
		}
		group := members[rowKeyOf(m)]
		if len(group) == 0 || group[0].ID != m.ID {
			group = append([]store.MailboxListMessage{m}, group...)
		}
		row := buildRow(group)
		row.ReturnedReminderAt = k.returned // the conversation's, as SplitPage gives each of its messages
		if !returnedFirst {
			k.returned = nil
		}
		rows = append(rows, conversationRow{key: k, row: row, members: group})
	}
	return rows, nil
}

// splitMessageRows is one Inbox split tab's messages after boundary, each its own row, at most need: MailboxPage's
// split page (splitPageStatement: returned reminders first on every tab, the latest return first, then by date) in
// the rows' order (the lesser id first among equal times) from a keyset over the return, the date and the id. Each
// row carries its conversation's return, as SplitPage gives each of its messages. It ranks the whole Inbox for every
// page, as the split's conversation rows do where they aren't walked.
func (d *DB) splitMessageRows(ctx context.Context, q SplitQuery, boundary *rowKey, need int) ([]conversationRow, error) {
	var err error
	if q.Triage, err = d.resolveTriage(ctx, q.Triage); err != nil {
		return nil, err
	}
	b := &binder{}
	t := newTriageSQL(b, q.Triage)
	conversations, err := d.inboxConversations(ctx, t, "m.id, m.is_seen, m.sent_at", "", q.Accounts, q.Query)
	if err != nil {
		return nil, err
	}
	statement := conversations + `
            SELECT ` + listColumns + `, m.account_id AS owner_account_id, page.page_returned_at AS reminder_returned_at
            FROM (
                SELECT r.id AS page_id, r.sent_at AS page_sent_at, c.returned_at AS page_returned_at
                FROM ranked r JOIN conversations c ON c.conversation_key = r.conversation_key
                WHERE ` + t.tab(q.SplitID, "c.split_id") + splitAfter(b, boundary, true) + `
                ORDER BY c.returned_at IS NULL, c.returned_at DESC, r.sent_at DESC, r.id ASC
                LIMIT ` + b.bind(need) + `
            ) page
            JOIN messages m ON m.id = page.page_id
            ORDER BY page.page_returned_at IS NULL, page.page_returned_at DESC, page.page_sent_at DESC, page.page_id ASC`
	messages, err := d.queryList(ctx, statement, b.args...)
	if err != nil {
		return nil, fmt.Errorf("core store: split message rows: %w", err)
	}
	rows := make([]conversationRow, 0, len(messages))
	for _, m := range messages {
		row := buildRow([]store.MailboxListMessage{m})
		row.ReturnedReminderAt = m.ReturnedReminderAt
		rows = append(rows, conversationRow{
			key: rowKey{returned: m.ReturnedReminderAt, sentAt: m.SentAt, id: m.ID}, row: row,
			members: []store.MailboxListMessage{m},
		})
	}
	return rows, nil
}

// splitRowKeysRanked are splitRows' keys from the ranking (inboxConversations, which ranks the whole Inbox): for the
// stores splitRowKeysWalked doesn't read, and the tests' oracle.
func (d *DB) splitRowKeysRanked(ctx context.Context, q SplitQuery, boundary *rowKey, need int) ([]rowKey, error) {
	b := &binder{}
	t := newTriageSQL(b, q.Triage)
	conversations, err := d.inboxConversations(ctx, t, "m.id, m.is_seen, m.sent_at", "", q.Accounts, q.Query)
	if err != nil {
		return nil, err
	}
	returnedFirst := q.SplitID == triage.ImportantID
	order := "r.sent_at DESC, r.id ASC"
	if returnedFirst {
		order = "c.returned_at IS NULL, c.returned_at DESC, " + order
	}
	statement := conversations + `
            SELECT r.id, r.sent_at, c.returned_at
            FROM ranked r JOIN conversations c ON c.conversation_key = r.conversation_key
            WHERE r.recency_rank = 1 AND ` + t.tab(q.SplitID, "c.split_id") + splitAfter(b, boundary, returnedFirst) + `
            ORDER BY ` + order + `
            LIMIT ` + b.bind(need)
	result, err := d.query(ctx, statement, b.args...)
	if err != nil {
		return nil, fmt.Errorf("core store: split rows: %w", err)
	}
	var keys []rowKey
	for result.Next() {
		var k rowKey
		if err := result.Scan(&k.id, &k.sentAt, &k.returned); err != nil {
			result.Close()
			return nil, fmt.Errorf("core store: split rows: %w", err)
		}
		keys = append(keys, k)
	}
	err = result.Err()
	result.Close()
	if err != nil {
		return nil, fmt.Errorf("core store: split rows: %w", err)
	}
	return keys, nil
}

// splitAfter is the split rows' keyset after boundary, over r.sent_at, r.id and, returnedFirst, c.returned_at: the
// order `c.returned_at IS NULL, c.returned_at DESC, r.sent_at DESC (none last), r.id ASC`.
func splitAfter(b *binder, boundary *rowKey, returnedFirst bool) string {
	if boundary == nil {
		return ""
	}
	var date string
	if boundary.sentAt == nil {
		date = "(r.sent_at IS NULL AND r.id > " + b.bind(boundary.id) + ")"
	} else {
		s := b.bind(*boundary.sentAt)
		date = "(r.sent_at < " + s + " OR r.sent_at IS NULL OR (r.sent_at = " + s + " AND r.id > " + b.bind(boundary.id) + "))"
	}
	if !returnedFirst {
		return "\n              AND " + date
	}
	if boundary.returned == nil {
		return "\n              AND c.returned_at IS NULL AND " + date
	}
	at := b.bind(*boundary.returned)
	return "\n              AND (c.returned_at IS NULL OR c.returned_at < " + at + " OR (c.returned_at = " + at + " AND " + date + "))"
}

// List cursors: base64url (no padding) of a JSON payload, a dot, and base64url of its HMAC-SHA256 under the file's
// cursor key (core_store_meta.search_cursor_key, domain-separated from search's). A reset makes another key, so a
// cursor of another file doesn't authenticate. The payload carries the boundary (its times as float64 bit patterns),
// the request's fingerprint and, for a list, the change log's seq when its page was read.
type listCursorCodec struct{ key []byte }

type listCursorPayload struct {
	Fingerprint string  `json:"f"`
	ID          string  `json:"i"`
	Seq         *int64  `json:"q,omitempty"`
	Returned    *string `json:"r,omitempty"`
	SentAt      *string `json:"s,omitempty"`
	Version     int     `json:"v"`
}

const listCursorVersion = 1

func (d *DB) listCursorCodec(ctx context.Context) (listCursorCodec, error) {
	key, err := searchCursorKey(ctx, d.db)
	if err != nil {
		return listCursorCodec{}, err
	}
	return listCursorCodec{key: key}, nil
}

func (c listCursorCodec) tag(payload []byte) []byte {
	mac := hmac.New(sha256.New, c.key)
	mac.Write([]byte("plainpost-list-cursor|"))
	mac.Write(payload)
	return mac.Sum(nil)
}

// encode signs boundary for fingerprint; withSeq is a list's (seq checked on decode), else seq is ignored.
func (c listCursorCodec) encode(boundary rowKey, fingerprint string, seq int64) (string, error) {
	return c.encodePayload(boundary, fingerprint, &seq)
}

func (c listCursorCodec) encodePayload(boundary rowKey, fingerprint string, seq *int64) (string, error) {
	payload := listCursorPayload{Fingerprint: fingerprint, ID: boundary.id, Seq: seq, Version: listCursorVersion}
	if boundary.sentAt != nil {
		bits := bitsHex(*boundary.sentAt)
		payload.SentAt = &bits
	}
	if boundary.returned != nil {
		bits := bitsHex(*boundary.returned)
		payload.Returned = &bits
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	raw := base64.RawURLEncoding.EncodeToString(data) + "." + base64.RawURLEncoding.EncodeToString(c.tag(data))
	if len(raw) > 4096 {
		return "", fmt.Errorf("core store: a cursor of %d bytes", len(raw))
	}
	return raw, nil
}

// decode checks raw against fingerprint and, withSeq, the change log's seq now: ErrStaleCursor unless it
// authenticates under this file's key and names this request (and, for a list, no write since its page).
func (c listCursorCodec) decode(raw, fingerprint string, seq int64, withSeq bool) (*rowKey, error) {
	body, mac, ok := strings.Cut(raw, ".")
	if !ok {
		return nil, ErrStaleCursor
	}
	data, err1 := base64.RawURLEncoding.Strict().DecodeString(body)
	tag, err2 := base64.RawURLEncoding.Strict().DecodeString(mac)
	if err1 != nil || err2 != nil || !hmac.Equal(tag, c.tag(data)) {
		return nil, ErrStaleCursor
	}
	var payload listCursorPayload
	if err := json.Unmarshal(data, &payload); err != nil || payload.Version != listCursorVersion ||
		payload.Fingerprint != fingerprint || (payload.Seq != nil) != withSeq || (withSeq && *payload.Seq != seq) {
		return nil, ErrStaleCursor
	}
	key := &rowKey{id: payload.ID}
	var ok1, ok2 = true, true
	if payload.SentAt != nil {
		var v float64
		v, ok1 = parseBits(*payload.SentAt)
		key.sentAt = &v
	}
	if payload.Returned != nil {
		var v float64
		v, ok2 = parseBits(*payload.Returned)
		key.returned = &v
	}
	if !ok1 || !ok2 {
		return nil, ErrStaleCursor
	}
	return key, nil
}

// SeedMailbox (DebugSeedMailbox, client-runtime C1's vectors) upserts list messages with a copy in their path, a
// thread row and a Message-ID each, stores an unseen return for each with ReturnedReminderAt, and logs one
// mailboxChanged entry naming them; it answers that entry's seq.
func (d *DB) SeedMailbox(ctx context.Context, messages []store.MailboxListMessage, created float64) (int64, error) {
	return d.SeedMailboxLabels(ctx, messages, nil, created)
}

// LabelSeed is a label and the messages SeedMailboxLabels assigns it to.
type LabelSeed struct {
	LabelID    string
	MessageIDs []string
}

// SeedMailboxLabels is SeedMailbox, then each label (created with its id as its title when new) assigned by the
// user to its messages, in the same transaction, before the one mailboxChanged entry.
func (d *DB) SeedMailboxLabels(ctx context.Context, messages []store.MailboxListMessage, labels []LabelSeed, created float64) (int64, error) {
	var last int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		ids := make([]string, 0, len(messages))
		for _, m := range messages {
			account := "acct"
			if m.AccountID != nil {
				account = *m.AccountID
			}
			labels, err := json.Marshal(m.Labels)
			if err != nil || m.Labels == nil {
				labels = []byte("[]")
			}
			rfc := "<" + m.ID + "@seed.invalid>"
			if m.ThreadID != nil {
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO threads (id, account_id, subject_normalized, participant_emails)
                    VALUES (?, ?, ?, '')`, *m.ThreadID, account, threading.NormalizedSubject(m.Subject)); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages (id, thread_id, account_id, from_email, from_display_name,
                    subject, preview, smart_category, smart_priority, smart_requires_action, smart_confidence, labels_json,
                    is_seen, is_flagged, mailbox_path, is_deleted, sent_at, rfc_message_id)
                VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                ON CONFLICT(id) DO UPDATE SET thread_id = excluded.thread_id, account_id = excluded.account_id,
                    from_email = excluded.from_email, from_display_name = excluded.from_display_name,
                    subject = excluded.subject, preview = excluded.preview, smart_category = excluded.smart_category,
                    smart_priority = excluded.smart_priority, smart_requires_action = excluded.smart_requires_action,
                    smart_confidence = excluded.smart_confidence, labels_json = excluded.labels_json,
                    is_seen = excluded.is_seen, is_flagged = excluded.is_flagged, mailbox_path = excluded.mailbox_path,
                    is_deleted = excluded.is_deleted, sent_at = excluded.sent_at, rfc_message_id = excluded.rfc_message_id`,
				m.ID, m.ThreadID, account, m.From, m.FromDisplayName, m.Subject, m.Preview, m.SmartCategory,
				m.SmartPriority, m.SmartRequiresAction, m.SmartConfidence, string(labels), m.IsSeen, m.IsFlagged,
				m.MailboxPath, m.IsDeleted, m.SentAt, rfc); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM mailbox_messages WHERE message_id = ?`, m.ID); err != nil {
				return err
			}
			// The copy's flags carry the flag: the membership triggers derive messages.is_flagged from them.
			flags := ""
			if m.IsFlagged {
				flags = `\Flagged`
			}
			// Above the mailbox's sync floor when it has one (a windowed Direct folder SeedOlderMail made): the device
			// holds its window above the floor.
			if _, err := tx.ExecContext(ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags)
                SELECT ?, ?, 1, MAX(COALESCE(MAX(uid), 0), COALESCE((SELECT floor FROM core_sync_cursors
                    WHERE account_id = ? AND mailbox_path = ? AND uid_validity = 1), 0)) + 1, ?, ? FROM mailbox_messages
                WHERE account_id = ? AND mailbox_path = ? AND uid_validity = 1`,
				account, m.MailboxPath, account, m.MailboxPath, m.ID, flags, account, m.MailboxPath); err != nil {
				return err
			}
			if m.ReturnedReminderAt != nil {
				job := "seed-" + m.ID
				ids, _ := json.Marshal([]string{rfc})
				if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO core_reminder_returns
                    (job_id, account_id, rfc_message_ids_json, subject, sender, returned_at) VALUES (?, ?, ?, ?, ?, ?)`,
					job, account, string(ids), m.Subject, m.From, *m.ReturnedReminderAt); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO core_reminder_return_messages
                    (job_id, account_id, rfc_message_id) VALUES (?, ?, ?)`, job, account, rfc); err != nil {
					return err
				}
			}
			ids = append(ids, m.ID)
		}
		for _, label := range labels {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO mail_labels (id, title, normalized_title, created_at, updated_at)
                VALUES (?, ?, lower(?), ?, ?)`, label.LabelID, label.LabelID, label.LabelID, created, created); err != nil {
				return err
			}
			for _, id := range label.MessageIDs {
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO message_label_assignments
                    (message_id, label_id, source_kind, source_id, created_at) VALUES (?, ?, 'user', '', ?)`,
					id, label.LabelID, created); err != nil {
					return err
				}
				if !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
		}
		seq, err := appendChange(ctx, tx, store.ChangeMailboxChanged, ids, nil, created)
		last = seq
		return err
	})
	return last, err
}
