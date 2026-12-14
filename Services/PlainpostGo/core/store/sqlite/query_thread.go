package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchrank"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// summaryColumns are the columns of Swift's `messageSummaries` queries; summaryColumnsWithBcc adds bcc_emails,
// which only `messageSummary(id:)` selects.
var (
	summaryColumns        = summaryColumnList("", false)
	summaryColumnsWithBcc = summaryColumnList("", true)
)

// summaryColumnNames are a summary's columns in the order querySummaries scans them. body_text and body_html are
// not columns of messages since schema 25: summaryColumnList selects them from message_bodies.
var summaryColumnNames = []string{"id", "thread_id", "from_email", "from_display_name", "subject", "preview",
	"body_text", "body_html", "smart_category", "labels_json", "is_seen", "is_flagged", "mailbox_path", "is_deleted",
	"sent_at", "rfc_message_id", "in_reply_to", "references_json", "reply_to_email", "to_emails", "cc_emails",
	"list_unsubscribe_json", "conversation_key"}

// summaryColumnList is the summary columns of the messages rows a query names with prefix: "" for the table itself
// (FROM messages, no alias), "m." for the alias m. With bcc it ends with bcc_emails.
func summaryColumnList(prefix string, bcc bool) string {
	table := "messages"
	if prefix != "" {
		table = strings.TrimSuffix(prefix, ".")
	}
	columns := make([]string, 0, len(summaryColumnNames)+1)
	for _, name := range summaryColumnNames {
		switch name {
		case "body_text":
			columns = append(columns, bodyTextOf(table+".id"))
		case "body_html":
			columns = append(columns, bodyHTMLOf(table+".id"))
		default:
			columns = append(columns, prefix+name)
		}
	}
	if bcc {
		columns = append(columns, prefix+"bcc_emails")
	}
	return strings.Join(columns, ", ")
}

// ThreadDetail is Swift's `completeConversation(containing:)` (P4's GRDB projection source; store.Reads), with
// scope as the source's account filter (`covers`). A draft (ThreadDrafts) is not one of its messages unless it is
// the one selected: the server's Drafts copy of a reply never reads as sent mail.
func (d *DB) ThreadDetail(ctx context.Context, messageID string, scope store.AccountFilter) ([]store.MessageSummary, error) {
	messages, _, err := d.threadDetail(ctx, messageID, scope, false)
	return messages, err
}

// ThreadDetailWithDrafts is ThreadDetail and the conversation's drafts (ThreadDrafts), read together: the reader
// shows the messages and offers a draft in its reply.
func (d *DB) ThreadDetailWithDrafts(
	ctx context.Context, messageID string, scope store.AccountFilter,
) ([]store.MessageSummary, []ThreadDraft, error) {
	return d.threadDetail(ctx, messageID, scope, true)
}

func (d *DB) threadDetail(
	ctx context.Context, messageID string, scope store.AccountFilter, withDrafts bool,
) ([]store.MessageSummary, []ThreadDraft, error) {
	none := []ThreadDraft{}
	// The reply budget counts each row once: the opened message here is read again among its thread's messages
	// (ThreadMessages, legacyThreadDetail), and the drafts' summaries are among them too. Answered alone (no
	// thread), it's one message, which the encoding still bounds.
	selected, err := d.MessageSummary(store.WithoutReplyBudget(ctx), messageID)
	if err != nil {
		return nil, nil, err
	}
	if selected == nil {
		return []store.MessageSummary{}, none, nil
	}
	owner, found, err := d.MessageAccountID(ctx, messageID)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		// Swift returns the message alone to a source that reads every account.
		if scope.All {
			return []store.MessageSummary{*selected}, none, nil
		}
		return []store.MessageSummary{}, none, nil
	}
	if !scope.Covers(owner) {
		return []store.MessageSummary{}, none, nil
	}
	if selected.ThreadID == nil {
		return []store.MessageSummary{*selected}, none, nil
	}
	if !strings.HasPrefix(*selected.ThreadID, "thr_uid_") {
		messages, err := d.ThreadMessages(ctx, *selected.ThreadID, owner)
		if err != nil {
			return nil, nil, err
		}
		drafts, err := d.threadDrafts(store.WithoutReplyBudget(ctx), *selected.ThreadID, owner, messageID, withDrafts)
		if err != nil {
			return nil, nil, err
		}
		if len(drafts) == 0 {
			return messages, none, nil
		}
		draftIDs := map[string]bool{}
		for _, draft := range drafts {
			draftIDs[draft.Message.ID] = true
		}
		kept := make([]store.MessageSummary, 0, len(messages))
		for _, message := range messages {
			if !draftIDs[message.ID] {
				kept = append(kept, message)
			}
		}
		// A copy being erased stays out of the conversation, and isn't offered either.
		offered := none
		if withDrafts {
			for _, draft := range drafts {
				if !draft.erasing {
					offered = append(offered, draft)
				}
			}
		}
		return kept, offered, nil
	}
	// A legacy UID thread is the Inbox's (only builds before RFC header threading wrote one): no draft is in it.
	messages, err := d.legacyThreadDetail(ctx, messageID, owner, selected)
	return messages, none, err
}

// legacyThreadDetail is a legacy UID thread's conversation: every Inbox message of the owner with the same subject,
// plus the selected one.
func (d *DB) legacyThreadDetail(
	ctx context.Context, messageID, owner string, selected *store.MessageSummary,
) ([]store.MessageSummary, error) {
	ids, err := d.LegacyInboxConversationMessageIDs(ctx, owner, normalizedSubject(selected.Subject))
	if err != nil {
		return nil, err
	}
	keep := map[string]bool{messageID: true}
	for _, id := range ids {
		account, ok, err := d.MessageAccountID(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok && account == owner {
			keep[id] = true
		}
	}
	all := make([]string, 0, len(keep))
	for id := range keep {
		all = append(all, id)
	}
	return d.MessageSummaries(ctx, all)
}

// MessageSummary is Swift `messageSummary(id:)` (store.Reads).
func (d *DB) MessageSummary(ctx context.Context, id string) (*store.MessageSummary, error) {
	list, err := d.querySummaries(ctx, true, `SELECT `+summaryColumnsWithBcc+` FROM messages WHERE id = ? AND `+visible(""), id)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

// MessageSummaries is Swift `messageSummaries(ids:)` (store.Reads).
func (d *DB) MessageSummaries(ctx context.Context, ids []string) ([]store.MessageSummary, error) {
	if len(ids) == 0 {
		return []store.MessageSummary{}, nil
	}
	return d.querySummaries(ctx, false, `SELECT `+summaryColumns+`
            FROM messages
            WHERE id IN (`+placeholders(len(ids))+`) AND `+visible("")+`
            ORDER BY COALESCE(sent_at, 0) ASC, id ASC`, toArgs(ids)...)
}

// ThreadMessages is Swift `messageSummaries(threadID:accountID:)` (store.Reads).
func (d *DB) ThreadMessages(ctx context.Context, threadID, accountID string) ([]store.MessageSummary, error) {
	return d.querySummaries(ctx, false, `SELECT `+summaryColumns+`
            FROM messages
            WHERE thread_id = ? AND account_id = ? AND `+liveRow("")+`
            ORDER BY COALESCE(sent_at, 0) ASC, id ASC`, threadID, accountID)
}

// LegacyInboxConversationMessageIDs is Swift `legacyInboxConversationMessageIDs` (store.Reads). Subject
// matching visits the account's live messages (messages_account_sent_at); only builds before RFC header
// threading wrote `thr_uid_` threads, and the core's sync never does.
func (d *DB) LegacyInboxConversationMessageIDs(ctx context.Context, accountID, subject string) ([]string, error) {
	hasMembership, err := d.hasAnyMembership(ctx)
	if err != nil {
		return nil, err
	}
	inbox := "AND m.mailbox_path = 'INBOX' COLLATE NOCASE"
	if hasMembership {
		inbox = `AND EXISTS (
                  SELECT 1 FROM mailbox_messages mm
                  WHERE mm.message_id = m.id AND mm.account_id = m.account_id
                    AND mm.mailbox_path = 'INBOX' COLLATE NOCASE
              )`
	}
	rows, err := d.query(ctx, `SELECT m.id FROM messages m
            WHERE m.account_id = ? AND `+liveRow("m")+`
              AND plainpost_subject_matches(m.subject, ?)
              `+inbox+inboxRuleExclusion, accountID, subject)
	if err != nil {
		return nil, fmt.Errorf("core store: legacy conversation: %w", err)
	}
	return scanStrings(rows)
}

// MessageAccountID is Swift `accountID(forMessageID:)` (store.Reads): a membership's account, else the
// message's thread's.
func (d *DB) MessageAccountID(ctx context.Context, id string) (string, bool, error) {
	var account sql.NullString
	err := d.queryRow(ctx, `SELECT account_id FROM mailbox_messages WHERE message_id = ? AND `+visible("")+` LIMIT 1`, id).Scan(&account)
	if err == nil && account.Valid {
		return account.String, true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, fmt.Errorf("core store: message account: %w", err)
	}
	err = d.queryRow(ctx, `SELECT thread.account_id FROM messages AS message
            JOIN threads AS thread ON thread.id = message.thread_id WHERE message.id = ? AND `+visible("message")+`
              AND `+visible("thread"), id).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !account.Valid) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("core store: message account: %w", err)
	}
	return account.String, true, nil
}

// Thread is Swift `thread(id:)` (store.Reads).
func (d *DB) Thread(ctx context.Context, id string) (*store.Thread, error) {
	var t store.Thread
	var participants string
	err := d.queryRow(ctx,
		`SELECT id, account_id, subject_normalized, participant_emails FROM threads WHERE id = ? AND `+visible(""), id,
	).Scan(&t.ID, &t.AccountID, &t.SubjectNormalized, &participants)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: thread: %w", err)
	}
	t.ParticipantEmails = splitLines(participants)
	return &t, nil
}

func (d *DB) querySummaries(ctx context.Context, withBcc bool, sqlText string, args ...any) ([]store.MessageSummary, error) {
	// ConversationOpen (client-runtime C2) reads each body only when it is at most the inline limit; a larger one
	// is left out and named in the read's refs (inlineBodies), so it is never loaded or spent from the budget.
	bodies, _ := ctx.Value(inlineBodiesKey{}).(*inlineBodies)
	// A budgeted read (issue 91, PageBudget) stops before the message that would take the page past its budget.
	budget, _ := ctx.Value(pageSpendKey{}).(*pageSpend)
	if bodies != nil {
		limited, err := bodies.columns(sqlText)
		if err != nil {
			return nil, err
		}
		sqlText = limited
	}
	rows, err := d.query(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: message summaries: %w", err)
	}
	defer rows.Close()
	list := []store.MessageSummary{}
	for rows.Next() {
		var (
			m                                    store.MessageSummary
			threadID, display, bodyHTML, rfc     sql.NullString
			inReplyTo, replyTo, unsubscribe      sql.NullString
			conversationKey                      sql.NullString
			category, labels, references, to, cc string
			bcc                                  string
			seen, flagged, deleted               int64
			sentAt                               sql.NullFloat64
		)
		dest := []any{&m.ID, &threadID, &m.From, &display, &m.Subject, &m.Preview, &m.Body, &bodyHTML, &category,
			&labels, &seen, &flagged, &m.MailboxPath, &deleted, &sentAt, &rfc, &inReplyTo, &references, &replyTo,
			&to, &cc, &unsubscribe, &conversationKey}
		if withBcc {
			dest = append(dest, &bcc)
		}
		var plainOver, htmlOver int64
		if bodies != nil {
			dest = slices.Insert(dest, 8, any(&plainOver), any(&htmlOver))
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("core store: message summaries: %w", err)
		}
		// The read's reply budget (store.SpendReply): the strings the summary's encoding writes at least once (the
		// body as stored, before it falls back to the preview), so a mailbox's every body stops at the bound. It is
		// spent once the message joins the page (a budgeted page's next message isn't in the reply).
		spend := len(m.Body) + len(bodyHTML.String) + len(m.Preview) + len(m.Subject)
		// MessageSummary's initializer: a display name, Message-ID and In-Reply-To are trimmed and dropped when
		// empty, an empty body falls back to the preview when there is no HTML body (an HTML-only message's preview
		// is a cut of its HTML's text, never its body), an empty HTML body is none, addresses are trimmed.
		m.ThreadID = nullString(threadID)
		m.FromDisplayName, m.RFCMessageID, m.InReplyTo = trimmedOrNil(display), trimmedOrNil(rfc), trimmedOrNil(inReplyTo)
		if bodyHTML.Valid && bodyHTML.String != "" {
			m.BodyHTML = &bodyHTML.String
		}
		if bodies != nil && (plainOver != 0 || htmlOver != 0) {
			bodies.refs[m.ID] = BodyRefs{Plain: plainOver != 0, HTML: htmlOver != 0}
		}
		if m.Body == "" && plainOver == 0 && m.BodyHTML == nil && htmlOver == 0 {
			m.Body = m.Preview
		}
		m.From = trimSpace(m.From)
		if replyTo.Valid {
			address := trimSpace(replyTo.String)
			m.ReplyTo = &address
		}
		m.SmartCategory = smartCategory(category)
		m.Labels, m.References = stringArrayJSON(labels), stringArrayJSON(references)
		m.IsSeen, m.IsFlagged, m.IsDeleted = seen != 0, flagged != 0, deleted != 0
		m.SentAt = nullFloat(sentAt)
		m.ConversationKey = nullString(conversationKey)
		m.To, m.Cc, m.Bcc = splitLines(to), splitLines(cc), splitLines(bcc)
		if unsubscribe.Valid {
			m.ListUnsubscribe = decodeListUnsubscribe(unsubscribe.String)
		}
		if budget != nil && !budget.take(&m, len(list) == 0, bodies) {
			break
		}
		if err := store.SpendReply(ctx, spend); err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: message summaries: %w", err)
	}
	return list, nil
}

// splitLines is Swift's `split(separator: "\n").map { EmailAddress(String($0)) }`: empty pieces dropped, each
// address trimmed.
func splitLines(text string) []string {
	out := []string{}
	for _, part := range strings.Split(text, "\n") {
		if part != "" {
			out = append(out, trimSpace(part))
		}
	}
	return out
}

// trimSpace is Swift's `trimmingCharacters(in: .whitespacesAndNewlines)`.
func trimSpace(text string) string { return strings.TrimFunc(text, unicode.IsSpace) }

// trimmedOrNil is Swift's `value?.trimmingCharacters(in: .whitespacesAndNewlines).nonEmptyModelValue`.
func trimmedOrNil(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	trimmed := trimSpace(value.String)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// decodeListUnsubscribe is Swift's `try? JSONDecoder().decode(ListUnsubscribe.self, …)`: oneClick is required,
// an https link is kept only with the https scheme, and one-click needs it.
func decodeListUnsubscribe(text string) *store.ListUnsubscribe {
	var raw struct {
		HTTPSURL *string `json:"httpsURL"`
		Mailto   *string `json:"mailto"`
		OneClick *bool   `json:"oneClick"`
	}
	if err := json.Unmarshal([]byte(text), &raw); err != nil || raw.OneClick == nil {
		return nil
	}
	var value store.ListUnsubscribe
	if raw.HTTPSURL != nil {
		parsed, err := url.Parse(*raw.HTTPSURL)
		if err != nil {
			return nil
		}
		if strings.EqualFold(parsed.Scheme, "https") {
			value.HTTPSURL = raw.HTTPSURL
		}
	}
	if raw.Mailto != nil {
		if _, err := url.Parse(*raw.Mailto); err != nil {
			return nil
		}
		value.Mailto = raw.Mailto
	}
	value.OneClick = *raw.OneClick && value.HTTPSURL != nil
	return &value
}

func scanStrings(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("core store: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: %w", err)
	}
	return out, nil
}

// Swift's limits on stored attachments (`IncomingMessageAttachmentPayload`).
const (
	maxPartPathBytes         = 512
	maxFilenameBytes         = 255
	maxMIMETypeBytes         = 255
	maxAttachmentCount       = 256
	maxBytesPerAttachment    = 50 * 1024 * 1024
	maxAggregateDecodedBytes = 100 * 1024 * 1024
)

// MessageAttachments is Swift `incomingMessageAttachmentMetadata(messageID:)` (store.Reads): the rows in order,
// checked as Swift checks them; any broken row makes the whole collection store.ErrInvalidAttachments.
func (d *DB) MessageAttachments(ctx context.Context, messageID string) ([]store.AttachmentMetadata, error) {
	rows, err := d.query(ctx, `SELECT part_path, ordinal, filename, mime_type, byte_count, sha256, content_id,
                length(payload) AS payload_byte_count
            FROM incoming_message_attachments
            WHERE message_id = ? AND `+visibleMessage("message_id")+`
            ORDER BY ordinal, part_path`, messageID)
	if err != nil {
		return nil, fmt.Errorf("core store: attachments: %w", err)
	}
	defer rows.Close()
	list := []store.AttachmentMetadata{}
	partPaths := map[string]bool{}
	var aggregate int64
	for rows.Next() {
		var (
			a                    store.AttachmentMetadata
			ordinal, payloadSize int64
			mimeType, contentID  sql.NullString
		)
		if err := rows.Scan(&a.PartPath, &ordinal, &a.Filename, &mimeType, &a.ByteCount, &a.SHA256, &contentID,
			&payloadSize); err != nil {
			return nil, fmt.Errorf("core store: attachments: %w", err)
		}
		if len(list) >= maxAttachmentCount {
			return nil, store.ErrInvalidAttachments
		}
		a.MIMEType = nullString(mimeType)
		aggregate += a.ByteCount
		// A part left for later holds no bytes and no digest yet, and says its declared size.
		a.Pending = payloadSize == 0 && a.SHA256 == "" && a.ByteCount > 0
		if a.Pending {
			payloadSize = a.ByteCount
		}
		if ordinal != int64(len(list)) || partPaths[a.PartPath] ||
			!validAttachment(a) || payloadSize != a.ByteCount || aggregate > maxAggregateDecodedBytes {
			return nil, store.ErrInvalidAttachments
		}
		partPaths[a.PartPath] = true
		if contentID.Valid && contentID.String != "" {
			a.ContentID = &contentID.String
		}
		list = append(list, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: attachments: %w", err)
	}
	return list, nil
}

// validAttachment is Swift's `validStoredIncomingAttachmentMetadata`.
func validAttachment(a store.AttachmentMetadata) bool {
	if len(a.PartPath) > maxPartPathBytes {
		return false
	}
	for _, segment := range strings.Split(a.PartPath, ".") {
		value, err := strconv.Atoi(segment)
		if err != nil || value <= 0 || strconv.Itoa(value) != segment {
			return false
		}
	}
	f := a.Filename
	if f == "" || f == "." || f == ".." || !utf8.ValidString(f) || norm.NFC.String(f) != f ||
		strings.TrimFunc(f, unicode.IsSpace) != f || len(f) > maxFilenameBytes ||
		strings.ContainsAny(f, `/\`) || strings.ContainsFunc(f, unicode.IsControl) {
		return false
	}
	if a.MIMEType != nil {
		if len(*a.MIMEType) > maxMIMETypeBytes || canonicalMIMEType(*a.MIMEType) != *a.MIMEType {
			return false
		}
	}
	if a.ByteCount < 0 || a.ByteCount > maxBytesPerAttachment || (len(a.SHA256) != 64 && !a.Pending) {
		return false
	}
	for _, c := range []byte(a.SHA256) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// canonicalMIMEType is searchrank.CanonicalMIMEType (Swift's MailSearchDocumentClassifier.canonicalMIMEType).
func canonicalMIMEType(mimeType string) string { return searchrank.CanonicalMIMEType(mimeType) }
