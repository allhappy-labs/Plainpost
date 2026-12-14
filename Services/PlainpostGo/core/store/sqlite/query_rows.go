package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The Rows reads (phase 5 plan, P5-r1): messages, threads, mailbox copies, attachment bytes, seen intents, counts and
// the notification and alert reads, each Swift `SQLiteMailStore+MessageReads` (or `recordCoreNewMail`) statement as it
// was, row for row. query-fixture-rows-* pins them: Swift's answers over testdata/query-fixture-rows-seed.sql.

// MessagesFilterKind picks the messages of a MessagesQuery (core-api-v1 messagesFilter).
type MessagesFilterKind string

const (
	FilterAllMessages     MessagesFilterKind = "all"
	FilterAccountMessages MessagesFilterKind = "account"
	FilterThreadMessages  MessagesFilterKind = "thread"
	FilterMailboxMessages MessagesFilterKind = "mailbox"
	FilterRFCMessageID    MessagesFilterKind = "rfcMessageID"
	// The AI inputs' filters (P5-r6, query_ai.go).
	FilterOwnedMessages        MessagesFilterKind = "owned"
	FilterConversationMessages MessagesFilterKind = "conversation"
	FilterKnowledgeMessages    MessagesFilterKind = "knowledge"
	// FilterAttachmentsFrom is the Contact pane's attachment messages (P5-r2).
	FilterAttachmentsFrom MessagesFilterKind = "attachmentsFrom"
)

// MessagesFilter is a MessagesQuery's filter; Kind says which members it reads.
type MessagesFilter struct {
	Kind         MessagesFilterKind
	AccountID    string
	ThreadID     string
	Path         string
	RFCMessageID string
	// ConversationKey and Knowledge are the AI inputs' (P5-r6).
	ConversationKey string
	Knowledge       KnowledgeSelection
	// Sender and AccountIDs are the Contact pane's attachment messages' (P5-r2).
	Sender     string
	AccountIDs []string
}

// MessagesOrder is a MessagesQuery's order.
type MessagesOrder string

const (
	// OrderByID is by message id (bytes).
	OrderByID MessagesOrder = "id"
	// OrderOldestFirst is by sent time (none as 0), then id.
	OrderOldestFirst MessagesOrder = "oldestFirst"
	// OrderNewestFirst is by sent time descending (none last), then id descending (P5-r6).
	OrderNewestFirst MessagesOrder = "newestFirst"
	// OrderSentAt is by sent time ascending (none first), then id (P5-r6).
	OrderSentAt MessagesOrder = "sentAt"
)

// prefixedSummaryColumns are summaryColumnsWithBcc on the alias m.
var prefixedSummaryColumns = summaryColumnList("m.", true)

// accountOwnership is Swift's owner precedence (`messages(accountID:)`, `notificationMessageIDs`,
// `activeMessageCount(accountID:)`) over messages m LEFT JOIN threads t: the account_id column, else the copies when
// every one is in the account, else the thread's account when there is no copy. It binds the account four times.
const accountOwnership = `(m.account_id = ?
                 OR (m.account_id IS NULL
                     AND EXISTS (SELECT 1 FROM mailbox_messages mm
                                 WHERE mm.message_id = m.id AND mm.account_id = ?)
                     AND NOT EXISTS (SELECT 1 FROM mailbox_messages other
                                     WHERE other.message_id = m.id AND other.account_id <> ?))
                 OR (m.account_id IS NULL AND t.account_id = ?
                     AND NOT EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id)))`

func ownershipArgs(accountID string) []any { return []any{accountID, accountID, accountID, accountID} }

// accountActiveCountSQL counts an account's live messages under accountOwnership (its four arguments), as two
// counts (ST-9). The ownership rule is "the message's account is this one, OR it has none and its memberships or
// its thread say so"; as one predicate the OR made the count read every message of the store, on every launch
// and for every account. The halves are disjoint (an account, or none): the first is a range of
// messages_account_sent_at, the second the same index's messages without an account, of which a store written
// by the core has none.
var accountActiveCountSQL = `SELECT
            (SELECT COUNT(*) FROM messages m WHERE m.account_id = ? AND ` + liveRow("m") + `)
          + (SELECT COUNT(*) FROM messages m LEFT JOIN threads t ON t.id = m.thread_id
             WHERE m.account_id IS NULL AND ` + liveRow("m") + `
               AND ((EXISTS (SELECT 1 FROM mailbox_messages mm
                             WHERE mm.message_id = m.id AND mm.account_id = ?)
                     AND NOT EXISTS (SELECT 1 FROM mailbox_messages other
                                     WHERE other.message_id = m.id AND other.account_id <> ?))
                    OR (t.account_id = ?
                        AND NOT EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id))))`

// Messages are the stored messages among ids, oldest first, every column read; with bodies false each body is empty
// and there is no HTML.
func (d *DB) Messages(ctx context.Context, ids []string, bodies bool) ([]store.MessageSummary, error) {
	if len(ids) == 0 {
		return []store.MessageSummary{}, nil
	}
	columns := prefixedSummaryColumns
	if !bodies {
		columns = bodilessSummaryColumns
	}
	rows, err := d.querySummaries(ctx, true, `SELECT `+columns+`
            FROM messages m
            WHERE m.id IN (`+placeholders(len(ids))+`) AND `+visible("m")+`
            ORDER BY COALESCE(m.sent_at, 0) ASC, m.id ASC`, toArgs(ids)...)
	if err == nil && !bodies {
		withoutBodies(rows)
	}
	return rows, err
}

// MessagesPageByIDs is Messages as one page under budget (issue 91): the messages among ids in Messages' order
// after the cursor after ("" for the first), stopping before the one that would pass budget; next continues after
// the page's last message ("" when the page holds the rest). fingerprint (the ids and bodies) is what the cursor
// carries. refs names the body parts budget.Refs left out, by message ID.
func (d *DB) MessagesPageByIDs(
	ctx context.Context, ids []string, bodies bool, budget PageBudget, after, fingerprint string,
) (rows []store.MessageSummary, next string, refs map[string]BodyRefs, err error) {
	codec, err := d.listCursorCodec(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	var boundary *rowKey
	if after != "" {
		if boundary, err = codec.decode(after, fingerprint, 0, false); err != nil {
			return nil, "", nil, err
		}
	}
	if len(ids) == 0 {
		return []store.MessageSummary{}, "", nil, nil
	}
	columns := prefixedSummaryColumns
	if !bodies {
		columns = bodilessSummaryColumns
	}
	keyset, keysetArgs := messagesAfter(OrderOldestFirst, boundary)
	pageCtx, page, inline := withPageBudget(ctx, budget)
	rows, err = d.querySummaries(pageCtx, true, `SELECT `+columns+`
            FROM messages m
            WHERE m.id IN (`+placeholders(len(ids))+`) AND `+visible("m")+keyset+`
            ORDER BY COALESCE(m.sent_at, 0) ASC, m.id ASC`, append(toArgs(ids), keysetArgs...)...)
	if err != nil {
		return nil, "", nil, err
	}
	if !bodies {
		withoutBodies(rows)
	}
	if page != nil && page.full && len(rows) > 0 {
		last := rows[len(rows)-1]
		if next, err = codec.encodePayload(rowKey{sentAt: last.SentAt, id: last.ID}, fingerprint, nil); err != nil {
			return nil, "", nil, err
		}
	}
	return rows, next, pageRefs(rows, inline), nil
}

// pageRefs are inline's refs of the messages among rows (a read that stopped before a message may have named its).
func pageRefs(rows []store.MessageSummary, inline *inlineBodies) map[string]BodyRefs {
	if inline == nil {
		return nil
	}
	out := map[string]BodyRefs{}
	for _, m := range rows {
		if r, ok := inline.refs[m.ID]; ok && (r.Plain || r.HTML) {
			out[m.ID] = r
		}
	}
	return out
}

// bodilessSummaryColumns are prefixedSummaryColumns with the bodies left unread (P5-r6's bodies false).
var bodilessSummaryColumns = strings.Replace(strings.Replace(prefixedSummaryColumns, bodyTextOf("m.id"), "'' AS body_text", 1),
	bodyHTMLOf("m.id"), "NULL AS body_html", 1)

// MessagesQuery are the messages filter picks, in order, at most limit (0: all), every column read; with bodies false
// each body is empty and there is no HTML.
func (d *DB) MessagesQuery(ctx context.Context, filter MessagesFilter, order MessagesOrder, limit int, bodies bool) ([]store.MessageSummary, error) {
	return d.messagesQuery(ctx, filter, order, limit, bodies, nil)
}

// MessagesPage is MessagesQuery's page of at most limit (1…1000) after the cursor after ("" for the first), for the
// request whose fingerprint (its filter, order and bodies) the cursor carries; Next continues after the page's last
// message, "" when there is none (client-runtime C1). A write between pages doesn't make a cursor stale: the next
// page starts after that message in order, as the store is then.
//
// Under budget (issue 91, PageBudget) the page also stops before the message that would pass it, and next
// continues with that message; refs names the body parts budget.Refs left out, by message ID.
func (d *DB) MessagesPage(
	ctx context.Context, filter MessagesFilter, order MessagesOrder, limit int, bodies bool, after, fingerprint string,
	budget PageBudget,
) (rows []store.MessageSummary, next string, refs map[string]BodyRefs, err error) {
	if limit < 1 || limit > rowsMaxLimit {
		return nil, "", nil, fmt.Errorf("core store: messages limit %d is outside 1…%d", limit, rowsMaxLimit)
	}
	codec, err := d.listCursorCodec(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	var boundary *rowKey
	if after != "" {
		if boundary, err = codec.decode(after, fingerprint, 0, false); err != nil {
			return nil, "", nil, err
		}
	}
	pageCtx, page, inline := withPageBudget(ctx, budget)
	rows, err = d.messagesQuery(pageCtx, filter, order, limit+1, bodies, boundary)
	if err != nil {
		return nil, "", nil, err
	}
	more := len(rows) > limit || (page != nil && page.full)
	if len(rows) > limit {
		rows = rows[:limit]
	}
	if !more || len(rows) == 0 {
		return rows, "", pageRefs(rows, inline), nil
	}
	last := rows[len(rows)-1]
	next, err = codec.encodePayload(rowKey{sentAt: last.SentAt, id: last.ID}, fingerprint, nil)
	return rows, next, pageRefs(rows, inline), err
}

// messagesAfter is the keyset of order after boundary (the last message's sent_at and id).
func messagesAfter(order MessagesOrder, boundary *rowKey) (string, []any) {
	if boundary == nil {
		return "", nil
	}
	s, id := boundary.sentAt, boundary.id
	switch order {
	case OrderOldestFirst: // COALESCE(sent_at, 0) ASC, id ASC
		k := 0.0
		if s != nil {
			k = *s
		}
		return ` AND (COALESCE(m.sent_at, 0) > ? OR (COALESCE(m.sent_at, 0) = ? AND m.id > ?))`, []any{k, k, id}
	case OrderNewestFirst: // sent_at DESC (none last), id DESC
		if s == nil {
			return ` AND m.sent_at IS NULL AND m.id < ?`, []any{id}
		}
		return ` AND (m.sent_at < ? OR m.sent_at IS NULL OR (m.sent_at = ? AND m.id < ?))`, []any{*s, *s, id}
	case OrderSentAt: // sent_at ASC (none first), id ASC
		if s == nil {
			return ` AND (m.sent_at IS NOT NULL OR m.id > ?)`, []any{id}
		}
		return ` AND (m.sent_at > ? OR (m.sent_at = ? AND m.id > ?))`, []any{*s, *s, id}
	default: // id
		return ` AND m.id > ?`, []any{id}
	}
}

func (d *DB) messagesQuery(
	ctx context.Context, filter MessagesFilter, order MessagesOrder, limit int, bodies bool, boundary *rowKey,
) ([]store.MessageSummary, error) {
	var from, where string
	var args []any
	switch filter.Kind {
	case FilterAllMessages:
		from, where = `messages m`, visible("m")
	case FilterAccountMessages:
		from, where, args = `messages m LEFT JOIN threads t ON t.id = m.thread_id`, accountOwnership+` AND `+visible("m"), ownershipArgs(filter.AccountID)
	case FilterThreadMessages:
		from, where, args = `messages m`, `m.thread_id = ? AND `+liveRow("m"), []any{filter.ThreadID}
		if filter.AccountID != "" {
			where += ` AND m.account_id = ?`
			args = append(args, filter.AccountID)
		}
	case FilterRFCMessageID:
		from, where = `messages m`, `m.account_id = ? AND m.rfc_message_id = ? AND `+liveRow("m")
		args = []any{filter.AccountID, filter.RFCMessageID}
	case FilterMailboxMessages:
		// Pre-membership stores only have messages.mailbox_path: read it while no copy exists at all; once any does,
		// a message without one in this mailbox isn't in it.
		memberships, err := d.hasAnyMembership(ctx)
		if err != nil {
			return nil, err
		}
		if memberships {
			from = `messages m`
			where = `EXISTS (SELECT 1 FROM mailbox_messages mm
                WHERE mm.message_id = m.id AND mm.mailbox_path = ? COLLATE NOCASE`
			args = []any{filter.Path}
			if filter.AccountID != "" {
				where += ` AND mm.account_id = ? AND (m.account_id IS NULL OR m.account_id = mm.account_id)`
				args = append(args, filter.AccountID)
			}
			where += `) AND ` + liveRow("m")
		} else {
			from = `messages m LEFT JOIN threads t ON t.id = m.thread_id`
			where, args = `m.mailbox_path = ? COLLATE NOCASE AND `+liveRow("m"), []any{filter.Path}
			if filter.AccountID != "" {
				where += ` AND COALESCE(m.account_id, t.account_id) = ?`
				args = append(args, filter.AccountID)
			}
		}
	case FilterAttachmentsFrom:
		// Swift `recentAttachmentMessages(from:accountIDs:limit:)`.
		from = `messages m`
		where, args = attachmentsFromWhere(filter)
	default:
		clause, clauseArgs, err := aiMessagesWhere(filter)
		if err != nil {
			return nil, err
		}
		from, where, args = `messages m`, strings.TrimPrefix(clause, `WHERE `), clauseArgs
	}
	orderBy := `m.id`
	switch order {
	case OrderOldestFirst:
		orderBy = `COALESCE(m.sent_at, 0) ASC, m.id ASC`
	case OrderNewestFirst:
		orderBy = `m.sent_at DESC, m.id DESC`
	case OrderSentAt:
		orderBy = `m.sent_at, m.id`
	}
	columns := prefixedSummaryColumns
	if !bodies {
		columns = bodilessSummaryColumns
	}
	keyset, keysetArgs := messagesAfter(order, boundary)
	text := `SELECT ` + columns + ` FROM ` + from + ` WHERE (` + where + `)` + keyset + ` ORDER BY ` + orderBy
	args = append(args, keysetArgs...)
	if limit > 0 {
		text += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := d.querySummaries(ctx, true, text, args...)
	if err == nil && !bodies {
		withoutBodies(rows)
	}
	return rows, err
}

// withoutBodies empties each body (the summary's initializer filled it from the preview).
func withoutBodies(rows []store.MessageSummary) {
	for i := range rows {
		rows[i].Body, rows[i].BodyHTML = "", nil
	}
}

// Threads are every thread row, by id (Swift `threads`).
func (d *DB) Threads(ctx context.Context) ([]store.Thread, error) {
	rows, err := d.query(ctx, `SELECT id, account_id, subject_normalized, participant_emails FROM threads WHERE `+visible("")+` ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("core store: threads: %w", err)
	}
	defer rows.Close()
	out := []store.Thread{}
	for rows.Next() {
		var t store.Thread
		var participants string
		if err := rows.Scan(&t.ID, &t.AccountID, &t.SubjectNormalized, &participants); err != nil {
			return nil, fmt.Errorf("core store: threads: %w", err)
		}
		t.ParticipantEmails = splitLines(participants)
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: threads: %w", err)
	}
	return out, nil
}

// MembershipPick chooses a message's copies (core-api-v1 memberships.pick).
type MembershipPick string

const (
	PickCopies     MembershipPick = "copies"
	PickFirst      MembershipPick = "first"
	PickAction     MembershipPick = "action"
	PickAccount    MembershipPick = "account"
	PickExact      MembershipPick = "exact"
	PickInbox      MembershipPick = "inbox"
	PickDuplicates MembershipPick = "duplicates"
	PickMailbox    MembershipPick = "mailbox"
)

// MembershipQuery is a Memberships request; Pick says which members it reads. UID is optional for PickAction only
// (HasUID), MailboxPath likewise (HasPath).
type MembershipQuery struct {
	Pick        MembershipPick
	MessageID   string
	AccountID   string
	MailboxPath string
	HasPath     bool
	UIDValidity int64
	UID         int64
	HasUID      bool
}

// Memberships are a message's copies as q.Pick chooses them, each Swift statement as it was.
func (d *DB) Memberships(ctx context.Context, q MembershipQuery) ([]Membership, error) {
	const columns = `mm.account_id, mm.mailbox_path, mm.uid_validity, mm.uid, mm.message_id`
	var text string
	var args []any
	switch q.Pick {
	case PickCopies:
		text = `SELECT ` + columns + ` FROM mailbox_messages mm WHERE mm.message_id = ? AND ` + visible("mm") + `
            ORDER BY mm.mailbox_path, mm.uid_validity, mm.uid`
		args = []any{q.MessageID}
	case PickFirst: // membership(for:)
		text = `SELECT ` + columns + ` FROM mailbox_messages mm WHERE mm.message_id = ? AND ` + visible("mm") + `
            ORDER BY CASE WHEN mm.mailbox_path = 'INBOX' THEN 0 ELSE 1 END, mm.mailbox_path, mm.uid
            LIMIT 1`
		args = []any{q.MessageID}
	case PickAction: // actionMembership(for:shownIn:uid:)
		if q.HasPath {
			args = []any{q.MessageID}
			path := `mm.mailbox_path = 'INBOX' COLLATE NOCASE`
			if !strings.EqualFold(q.MailboxPath, "INBOX") || !isASCII(q.MailboxPath) {
				path = `mm.mailbox_path = ?`
				args = append(args, q.MailboxPath)
			}
			uid := ``
			if q.HasUID {
				uid = `AND mm.uid = ?`
				args = append(args, q.UID)
			}
			text = `SELECT ` + columns + ` FROM mailbox_messages mm
                WHERE mm.message_id = ? AND ` + visible("mm") + ` AND ` + path + ` ` + uid + `
                ORDER BY CASE WHEN mm.uid_validity = 0 THEN 1 ELSE 0 END, mm.uid
                LIMIT 1`
		} else {
			text = `SELECT ` + columns + ` FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
                WHERE mm.message_id = ? AND ` + visible("m") + ` AND ` + visible("mm") + `
                  AND (mm.mailbox_path = 'INBOX' COLLATE NOCASE OR mm.mailbox_path = m.mailbox_path)
                ORDER BY CASE WHEN mm.mailbox_path = 'INBOX' COLLATE NOCASE THEN 0 ELSE 1 END,
                         CASE WHEN mm.uid_validity = 0 THEN 1 ELSE 0 END, mm.uid
                LIMIT 1`
			args = []any{q.MessageID}
		}
	case PickAccount: // membership(for:accountID:)
		text = `SELECT ` + columns + ` FROM mailbox_messages mm WHERE mm.message_id = ? AND mm.account_id = ? AND ` + visible("mm") + `
            ORDER BY CASE WHEN mm.mailbox_path = 'INBOX' THEN 0 ELSE 1 END, mm.mailbox_path, mm.uid`
		args = []any{q.MessageID, q.AccountID}
	case PickExact: // membership(for:accountID:mailboxPath:uidValidity:uid:)
		text = `SELECT ` + columns + ` FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
            WHERE mm.message_id = ? AND mm.account_id = ? AND mm.mailbox_path = ? COLLATE NOCASE
              AND mm.uid_validity = ? AND mm.uid = ?
              AND (m.account_id IS NULL OR m.account_id = mm.account_id) AND ` + visible("mm") + `
              AND ` + visible("m")
		args = []any{q.MessageID, q.AccountID, q.MailboxPath, q.UIDValidity, q.UID}
	case PickInbox: // hasInboxMembership, inboxMembership
		text = `SELECT ` + columns + ` FROM mailbox_messages mm
            LEFT JOIN mailboxes mb ON mb.account_id = mm.account_id AND mb.path = mm.mailbox_path
            WHERE mm.message_id = ? AND mm.account_id = ? AND ` + visible("mm") + `
              AND (mm.mailbox_path = 'INBOX' COLLATE NOCASE OR mb.special_use = ? COLLATE NOCASE)
            ORDER BY CASE WHEN mb.special_use = ? COLLATE NOCASE THEN 0 ELSE 1 END, mm.mailbox_path, mm.uid`
		args = []any{q.MessageID, q.AccountID, `\Inbox`, `\Inbox`}
	case PickDuplicates: // duplicateCopyUIDs(of:)
		text = `SELECT ` + columns + ` FROM mailbox_messages mm
            WHERE mm.account_id = ? AND mm.message_id = ? AND mm.mailbox_path = ? AND mm.uid_validity = ?
              AND mm.uid > 0 AND mm.uid <> ? AND ` + visible("mm") + `
            ORDER BY mm.uid`
		args = []any{q.AccountID, q.MessageID, q.MailboxPath, q.UIDValidity, q.UID}
	case PickMailbox: // cachedUIDs
		text = `SELECT ` + columns + ` FROM mailbox_messages mm
            WHERE mm.account_id = ? AND mm.mailbox_path = ? AND mm.uid_validity = ? AND ` + visible("mm") + `
            ORDER BY mm.uid`
		args = []any{q.AccountID, q.MailboxPath, q.UIDValidity}
	default:
		return nil, fmt.Errorf("core store: memberships: unknown pick %q", q.Pick)
	}
	rows, err := d.query(ctx, text, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: memberships: %w", err)
	}
	defer rows.Close()
	out := []Membership{}
	for rows.Next() {
		var m Membership
		if err := rows.Scan(&m.AccountID, &m.MailboxPath, &m.UIDValidity, &m.UID, &m.MessageID); err != nil {
			return nil, fmt.Errorf("core store: memberships: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: memberships: %w", err)
	}
	return out, nil
}

// isASCII: Swift's `caseInsensitiveCompare("INBOX")` and SQLite's NOCASE agree only on ASCII text; a path with
// other letters compares exactly, as Swift then binds it.
func isASCII(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= 0x80 {
			return false
		}
	}
	return true
}

// AttachmentBytes are length bytes of a stored attachment's payload from offset (SQLite substr), and whether the
// message has that part (Swift `incomingMessageAttachmentChunk`'s read). A part left for later (issue #60) has no
// bytes to give and answers as a part the message doesn't have: its caller downloads it first.
func (d *DB) AttachmentBytes(ctx context.Context, messageID, partPath string, offset, length int64) ([]byte, bool, error) {
	var data []byte
	// A range that covers the whole part reads the column itself: substr would copy the loaded blob once more (a
	// 50 MiB part peaked about 50 MiB higher). length() of a blob doesn't load it.
	err := d.queryRow(ctx, `SELECT CASE WHEN ?1 = 1 AND ?2 >= length(payload) THEN payload ELSE substr(payload, ?1, ?2) END
            FROM incoming_message_attachments
            WHERE message_id = ?3 AND part_path = ?4 AND NOT (`+pendingAttachmentSQL+`) AND `+visibleMessage("message_id"), offset+1, length, messageID, partPath).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("core store: attachment bytes: %w", err)
	}
	if data == nil {
		data = []byte{}
	}
	return data, true, nil
}

// InlineImagePart is one image attachment a message's HTML can show (Swift `InlineImagePart`, as stored).
type InlineImagePart struct {
	ContentID *string
	Filename  string
	MIMEType  string
	Data      []byte
	// Pending: the image waits for its download (issue #60) and has no bytes yet; the host shows a placeholder
	// and asks for it when the message is opened.
	Pending bool
}

// InlineImageParts are a message's image attachments of at most maximumBytes, by ordinal, then part path (Swift
// `inlineImageParts(messageID:)`).
func (d *DB) InlineImageParts(ctx context.Context, messageID string, maximumBytes int64) ([]InlineImagePart, error) {
	rows, err := d.query(ctx, `SELECT filename, mime_type, content_id, payload, `+pendingAttachmentSQL+`
            FROM incoming_message_attachments
            WHERE message_id = ? AND lower(mime_type) LIKE 'image/%' AND byte_count <= ? AND `+visibleMessage("message_id")+`
            ORDER BY ordinal, part_path`, messageID, maximumBytes)
	if err != nil {
		return nil, fmt.Errorf("core store: inline images: %w", err)
	}
	defer rows.Close()
	out := []InlineImagePart{}
	for rows.Next() {
		var p InlineImagePart
		var contentID sql.NullString
		if err := rows.Scan(&p.Filename, &p.MIMEType, &contentID, &p.Data, &p.Pending); err != nil {
			return nil, fmt.Errorf("core store: inline images: %w", err)
		}
		p.ContentID = nullString(contentID)
		if p.Data == nil {
			p.Data = []byte{}
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: inline images: %w", err)
	}
	return out, nil
}

// SeenIntents are the seen intents of messageIDs (MessageID and Desired only), by message id (Swift
// `desiredSeenState(messageID:)`).
func (d *DB) SeenIntents(ctx context.Context, messageIDs []string) ([]SeenIntent, error) {
	out := []SeenIntent{}
	if len(messageIDs) == 0 {
		return out, nil
	}
	rows, err := d.query(ctx, `SELECT message_id, desired_seen FROM message_seen_intents
            WHERE message_id IN (`+placeholders(len(messageIDs))+`) ORDER BY message_id`, toArgs(messageIDs)...)
	if err != nil {
		return nil, fmt.Errorf("core store: seen intents: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s SeenIntent
		if err := rows.Scan(&s.MessageID, &s.Desired); err != nil {
			return nil, fmt.Errorf("core store: seen intents: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: seen intents: %w", err)
	}
	return out, nil
}

// ActiveMessageCount is the store's live messages (Swift `activeMessageCount()`).
func (d *DB) ActiveMessageCount(ctx context.Context) (int, error) {
	var n int
	if err := d.queryRow(ctx, `SELECT COUNT(*) FROM messages WHERE `+liveRow("")).Scan(&n); err != nil {
		return 0, fmt.Errorf("core store: message count: %w", err)
	}
	return n, nil
}

// AccountActiveMessageCount is an account's live messages, owned by Swift's precedence
// (`activeMessageCount(accountID:)`).
func (d *DB) AccountActiveMessageCount(ctx context.Context, accountID string) (int, error) {
	var n int
	if err := d.queryRow(ctx, accountActiveCountSQL, ownershipArgs(accountID)...).Scan(&n); err != nil {
		return 0, fmt.Errorf("core store: message count: %w", err)
	}
	return n, nil
}

// MessageCounts is ActiveMessageCount and each of accountIDs' AccountActiveMessageCount, in request order, read in
// one read transaction so they all count the same snapshot (two calls could straddle a sync commit). The guard
// select opens the snapshot before the counts.
func (d *DB) MessageCounts(ctx context.Context, accountIDs []string) (active int, perAccount []int, err error) {
	perAccount = make([]int, len(accountIDs))
	err = d.readTx(ctx, func(q outboxQuerier) error {
		var guard int
		if err := q.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master LIMIT 1`).Scan(&guard); err != nil && err != sql.ErrNoRows {
			return err
		}
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE `+liveRow("")).Scan(&active); err != nil {
			return err
		}
		for i, accountID := range accountIDs {
			if err := q.QueryRowContext(ctx, accountActiveCountSQL, ownershipArgs(accountID)...).Scan(&perAccount[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, nil, fmt.Errorf("core store: message count: %w", err)
	}
	return active, perAccount, nil
}

// notificationPageMaximum is the most ids a notification page holds (Swift's `min(limit, 256)`).
const notificationPageMaximum = 256

// NotificationMessageIDs are a keyset page of live message ids after after (Swift `notificationMessageIDs`): with
// accounts.All every live message; otherwise each account's own page, merged, each id once, by id, at most limit.
// That merge is the first limit ids owned by any of the accounts, which one walk of the ids reads (R5: Swift's walk
// per account read the store once for each).
func (d *DB) NotificationMessageIDs(ctx context.Context, accounts store.AccountFilter, after *string, limit int) ([]string, error) {
	limit = min(limit, notificationPageMaximum)
	if limit <= 0 {
		return []string{}, nil
	}
	if accounts.All {
		return d.notificationPage(ctx, nil, after, limit)
	}
	ids := sortedUnique(accounts.IDs)
	if len(ids) == 0 {
		return []string{}, nil
	}
	return d.notificationPage(ctx, ids, after, limit)
}

// accountsOwnership is accountOwnership for any of n accounts (its arguments: accountsOwnershipArgs). A message
// without an account and with copies is owned by the account of its copies when they're all in one account.
func accountsOwnership(n int) string {
	list := placeholders(n)
	// The unary + keeps the planner on the id walk (with an index on the accounts it sorts all their mail).
	return `(+m.account_id IN (` + list + `)
                 OR (m.account_id IS NULL
                     AND EXISTS (SELECT 1 FROM mailbox_messages mm
                                 WHERE mm.message_id = m.id AND mm.account_id IN (` + list + `)
                                   AND NOT EXISTS (SELECT 1 FROM mailbox_messages other
                                                   WHERE other.message_id = m.id AND other.account_id <> mm.account_id)))
                 OR (m.account_id IS NULL AND t.account_id IN (` + list + `)
                     AND NOT EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id)))`
}

func accountsOwnershipArgs(accountIDs []string) []any {
	args := toArgs(accountIDs)
	return append(append(slices.Clone(args), args...), args...)
}

func (d *DB) notificationPage(ctx context.Context, accountIDs []string, after *string, limit int) ([]string, error) {
	predicates := []string{liveRow("m")}
	args := []any{}
	if after != nil {
		predicates = append(predicates, `m.id > ?`)
		args = append(args, *after)
	}
	join := ``
	if accountIDs != nil {
		join = `LEFT JOIN threads t ON t.id = m.thread_id`
		predicates = append(predicates, accountsOwnership(len(accountIDs)))
		args = append(args, accountsOwnershipArgs(accountIDs)...)
	}
	args = append(args, limit)
	rows, err := d.query(ctx, `SELECT m.id FROM messages m `+join+`
            WHERE `+strings.Join(predicates, " AND ")+`
            ORDER BY m.id LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: notification messages: %w", err)
	}
	return scanStrings(rows)
}

// MessageArrival is when a message arrived, for the Mac's new-mail alerts.
type MessageArrival struct {
	MessageID string
	AccountID string
	// ArrivedAt is the latest Inbox copy's internal date, else the sent time; nil without either.
	ArrivedAt *float64
}

// MessageArrivals are the arrivals of messageIDs that have an account_id column, by message id (Swift
// `recordCoreNewMail`'s read).
func (d *DB) MessageArrivals(ctx context.Context, messageIDs []string) ([]MessageArrival, error) {
	out := []MessageArrival{}
	if len(messageIDs) == 0 {
		return out, nil
	}
	rows, err := d.query(ctx, `SELECT m.id, m.account_id, m.sent_at,
                   (SELECT MAX(mm.internal_date) FROM mailbox_messages mm
                    WHERE mm.message_id = m.id AND mm.mailbox_path = 'INBOX' COLLATE NOCASE) AS arrived
            FROM messages m WHERE m.id IN (`+placeholders(len(messageIDs))+`) AND m.account_id IS NOT NULL AND `+visible("m")+`
            ORDER BY m.id`, toArgs(messageIDs)...)
	if err != nil {
		return nil, fmt.Errorf("core store: message arrivals: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a MessageArrival
		var sentAt, arrived sql.NullFloat64
		if err := rows.Scan(&a.MessageID, &a.AccountID, &sentAt, &arrived); err != nil {
			return nil, fmt.Errorf("core store: message arrivals: %w", err)
		}
		if arrived.Valid {
			a.ArrivedAt = &arrived.Float64
		} else {
			a.ArrivedAt = nullFloat(sentAt)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: message arrivals: %w", err)
	}
	return out, nil
}
