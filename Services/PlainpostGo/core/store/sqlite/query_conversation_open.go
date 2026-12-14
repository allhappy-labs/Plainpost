package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// ConversationOpen and MessageBody (client-runtime C2, issue 32): the reader opens a conversation in one read, with
// each body inline up to a limit and the larger ones read on their own.

// BodyRefs are the body parts of a message ConversationOpen left out for being over its inline limit.
type BodyRefs struct{ Plain, HTML bool }

// OpenedMessage is one message of an opened conversation.
type OpenedMessage struct {
	Summary     store.MessageSummary
	Attachments []store.AttachmentMetadata
	Refs        BodyRefs
}

// OpenedConversation is ConversationOpen's answer.
type OpenedConversation struct {
	// Owner is the account that holds the opened message, nil when none does or scope doesn't cover it.
	Owner *string
	// Generation is the owner's mail source generation (0 without a row, as Swift reads it).
	Generation int64
	// Thread is the opened (else the last) message's thread row when stored and covered.
	Thread *store.Thread
	// Anchor and KeySet are the conversation's (conversationKeySet), "" and nil without an owner or an anchor.
	Anchor   string
	KeySet   []string
	Messages []OpenedMessage
	Drafts   []ThreadDraft
}

// inlineBodiesKey carries a ConversationOpen's inline limit to querySummaries.
type inlineBodiesKey struct{}

// inlineBodies is a ConversationOpen's limit and the refs its summary reads left out, by message ID.
type inlineBodies struct {
	limit int64
	refs  map[string]BodyRefs
}

// bodyColumnsOf are the summary columns' bodies as summaryColumnList spells them for table (messages, or the
// alias m).
func bodyColumnsOf(table string) string {
	prefix := ""
	if table != "messages" {
		prefix = table + "."
	}
	return prefix + "preview, " + bodyTextOf(table+".id") + ", " + bodyHTMLOf(table+".id") + ","
}

// columns is sqlText with its bodies read only up to the limit (octet_length counts UTF-8 bytes without loading the
// value), followed by whether each was over it. sqlText reads the summary columns of messages or of the alias m.
func (b *inlineBodies) columns(sqlText string) (string, error) {
	for _, table := range []string{"messages", "m"} {
		bodyColumns := bodyColumnsOf(table)
		if strings.Count(sqlText, bodyColumns) != 1 {
			continue
		}
		n := strconv.FormatInt(b.limit, 10)
		prefix := strings.TrimSuffix(bodyColumns, "preview, "+bodyTextOf(table+".id")+", "+bodyHTMLOf(table+".id")+",")
		// The length is read in the lookup itself, so a body over the limit is never loaded.
		of := " FROM message_bodies WHERE message_id = " + table + ".id)"
		return strings.Replace(sqlText, bodyColumns, prefix+`preview,
                COALESCE((SELECT CASE WHEN octet_length(body_text) <= `+n+` THEN body_text ELSE '' END`+of+`, ''),
                (SELECT CASE WHEN octet_length(body_html) <= `+n+` THEN body_html END`+of+`,
                COALESCE((SELECT octet_length(body_text) > `+n+of+`, 0),
                COALESCE((SELECT octet_length(body_html) > `+n+of+`, 0),`, 1), nil
	}
	return "", errors.New("core store: inline bodies: a summary query without its body columns")
}

// wholeBodies is ctx without a ConversationOpen's inline limit.
func wholeBodies(ctx context.Context) context.Context {
	if ctx.Value(inlineBodiesKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, inlineBodiesKey{}, (*inlineBodies)(nil))
}

// OpenBudget bounds a ConversationOpen's inline bodies (issue 91): at most MaxBytes of reply (0: no byte budget)
// and at most Newest messages with theirs (negative: any number). The zero value with Newest -1 is no budget.
type OpenBudget struct {
	MaxBytes int64
	Newest   int
}

// NoOpenBudget is ConversationOpen without a budget: every body up to the inline limit comes inline.
var NoOpenBudget = OpenBudget{Newest: -1}

func (b OpenBudget) active() bool { return b.MaxBytes > 0 || b.Newest >= 0 }

// ConversationOpen is ThreadDetailWithDrafts (the same messages and drafts) with each message's attachments (when
// the owner holds it, as Swift's attachments(for:) reads them), the owner, its source's generation and the thread.
// A message's body and HTML body come only when each is at most inlineBodyBytes; Refs names the others. Under an
// active budget, the bodies come inline for the opened message first, then from the newest message to the oldest,
// while the conversation's encoded size stays within it (inlineBudgeted); the rest are Refs too.
func (d *DB) ConversationOpen(
	ctx context.Context, messageID string, scope store.AccountFilter, inlineBodyBytes int64, budget OpenBudget,
) (OpenedConversation, error) {
	var open OpenedConversation
	owner, found, err := d.MessageAccountID(ctx, messageID)
	if err != nil {
		return open, err
	}
	if found && scope.Covers(owner) {
		open.Owner = &owner
		if open.Generation, err = d.sourceGeneration(ctx, owner); err != nil {
			return open, err
		}
	}
	limit := inlineBodyBytes
	if budget.active() {
		limit = 0 // every body by reference first; inlineBudgeted reads the ones the budget takes
	}
	bodies := &inlineBodies{limit: limit, refs: map[string]BodyRefs{}}
	messages, drafts, err := d.threadDetail(context.WithValue(ctx, inlineBodiesKey{}, bodies), messageID, scope, true)
	if err != nil {
		return open, err
	}
	open.Drafts = drafts
	open.Messages = make([]OpenedMessage, len(messages))
	var selected *store.MessageSummary
	for i, m := range messages {
		open.Messages[i] = OpenedMessage{Summary: m, Refs: bodies.refs[m.ID], Attachments: []store.AttachmentMetadata{}}
		if m.ID == messageID {
			selected = &messages[i]
		}
		if open.Owner == nil {
			continue
		}
		holder, held, err := d.MessageAccountID(ctx, m.ID)
		if err != nil {
			return open, err
		}
		if held && holder == owner {
			if open.Messages[i].Attachments, err = d.MessageAttachments(ctx, m.ID); err != nil {
				return open, err
			}
		}
	}
	if selected == nil && len(messages) > 0 {
		selected = &messages[len(messages)-1]
	}
	if budget.active() {
		if err := d.inlineBudgeted(ctx, &open, messageID, inlineBodyBytes, budget); err != nil {
			return open, err
		}
	}
	if open.Owner != nil {
		if open.Anchor, open.KeySet, err = d.conversationKeySet(ctx, owner, messages); err != nil {
			return open, err
		}
	}
	if selected != nil && selected.ThreadID != nil {
		thread, err := d.Thread(ctx, *selected.ThreadID)
		if err != nil {
			return open, err
		}
		if thread != nil && scope.Covers(thread.AccountID) {
			open.Thread = thread
		}
	}
	return open, nil
}

// inlineBudgeted fills in the bodies of open's messages (read with every body by reference) under budget: the
// opened message first, then the newest to the oldest, each part at most limit bytes, while the reply's encoded
// size (the headers of every message, its attachments and the drafts, then each body taken) stays within
// budget.MaxBytes and at most budget.Newest messages carry theirs. The walk stops at the first message whose bodies
// don't fit: a contiguous run of the newest messages (and the opened one) comes whole, the rest by reference.
func (d *DB) inlineBudgeted(ctx context.Context, open *OpenedConversation, messageID string, limit int64, budget OpenBudget) error {
	var spent int64
	for _, m := range open.Messages {
		spent += int64(summaryWireBytes(m.Summary)) + 64
		for _, a := range m.Attachments {
			spent += int64(256 + jsonStringBytes(a.PartPath) + jsonStringBytes(a.Filename) + jsonStringBytes(deref(a.MIMEType)))
		}
	}
	for _, draft := range open.Drafts {
		spent += int64(summaryWireBytes(draft.Message)) + 256
	}
	order := make([]int, 0, len(open.Messages))
	for i := len(open.Messages) - 1; i >= 0; i-- {
		if open.Messages[i].Summary.ID == messageID {
			order = append([]int{i}, order...)
		} else {
			order = append(order, i)
		}
	}
	taken := 0
	for _, i := range order {
		m := &open.Messages[i]
		if !m.Refs.Plain && !m.Refs.HTML {
			continue // nothing by reference: an empty body (the preview) or none stored
		}
		if budget.Newest >= 0 && taken >= budget.Newest {
			return nil
		}
		text, html, textOver, htmlOver, err := d.inlineParts(ctx, m.Summary.ID, limit)
		if err != nil {
			return err
		}
		size := int64(0)
		if m.Refs.Plain && !textOver {
			size += int64(jsonStringBytes(text)) - 2
		}
		if m.Refs.HTML && !htmlOver && html != nil {
			size += int64(jsonStringBytes(*html)) + int64(len(`,"bodyHTML":`))
		}
		if budget.MaxBytes > 0 && spent+size > budget.MaxBytes {
			return nil
		}
		spent += size
		taken++
		if m.Refs.Plain && !textOver {
			m.Summary.Body, m.Refs.Plain = text, false
		}
		if m.Refs.HTML && !htmlOver && html != nil {
			m.Summary.BodyHTML, m.Refs.HTML = html, false
		}
	}
	return nil
}

// inlineParts are a message's stored plain and HTML bodies when each is at most limit bytes (the over flags when
// not, and then neither is loaded).
func (d *DB) inlineParts(ctx context.Context, messageID string, limit int64) (text string, html *string, textOver, htmlOver bool, err error) {
	var markup sql.NullString
	err = d.queryRow(ctx, `SELECT CASE WHEN octet_length(body_text) <= ? THEN COALESCE(body_text, '') ELSE '' END,
                CASE WHEN octet_length(body_html) <= ? THEN body_html END,
                COALESCE(octet_length(body_text) > ?, 0), COALESCE(octet_length(body_html) > ?, 0)
            FROM message_bodies WHERE message_id = ? AND `+visibleMessage("message_id"), limit, limit, limit, limit, messageID).
		Scan(&text, &markup, &textOver, &htmlOver)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, false, false, nil
	}
	if err != nil {
		return "", nil, false, false, fmt.Errorf("core store: conversation open: %w", err)
	}
	if markup.Valid && markup.String != "" {
		html = &markup.String
	}
	return text, html, textOver, htmlOver, nil
}

// sourceGeneration is an account's mail source generation, 0 without a row.
func (d *DB) sourceGeneration(ctx context.Context, accountID string) (int64, error) {
	var generation int64
	err := d.queryRow(ctx, `SELECT generation FROM account_mail_sources WHERE account_id = ?`, accountID).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("core store: mail source generation: %w", err)
	}
	return generation, nil
}

// MessageBodyPart is one body part of a stored message as its summary carries it (MessageBody): plain is
// body_text, or the preview when that is empty and there is no HTML; html is body_html, none when absent or empty. found reports the
// message; has, the part.
func (d *DB) MessageBodyPart(ctx context.Context, messageID string, html bool) (text string, found, has bool, err error) {
	var plain, preview string
	var markup sql.NullString
	err = d.queryRow(ctx, `SELECT `+bodyTextOf("messages.id")+`, preview, `+bodyHTMLOf("messages.id")+` FROM messages WHERE id = ? AND `+visible(""), messageID).
		Scan(&plain, &preview, &markup)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, fmt.Errorf("core store: message body: %w", err)
	}
	if html {
		return markup.String, true, markup.String != "", nil
	}
	if plain == "" && markup.String == "" {
		plain = preview
	}
	return plain, true, true, nil
}

// SeedConversationMessage is one message DebugSeedConversation stores.
type SeedConversationMessage struct {
	ID, ThreadID, AccountID, Body string
	BodyHTML                      *string
	SentAt                        *float64
	Attachments                   []store.AttachmentMetadata
}

// SeedConversationDraft is one draft DebugSeedConversation stores in the first message's thread.
type SeedConversationDraft struct {
	ID, BodyText string
	To           []string
}

// SeedConversation (DebugSeedConversation, client-runtime C2's vectors) upserts messages with their bodies, a copy
// in INBOX, a thread row and their attachments (payloads of byteCount bytes of 'a'), each draft as a \Draft copy in
// Drafts of the first message's thread, and logs one mailboxChanged entry naming them; it answers that entry's seq.
func (d *DB) SeedConversation(
	ctx context.Context, messages []SeedConversationMessage, drafts []SeedConversationDraft, created float64,
) (int64, error) {
	if len(messages) == 0 {
		return 0, errors.New("core store: seed conversation: no messages")
	}
	var last int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		ids := []string{}
		insert := func(m SeedConversationMessage, to []string, path, flags string) error {
			subject := "Seeded conversation " + m.ThreadID
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO threads (id, account_id, subject_normalized, participant_emails)
                VALUES (?, ?, ?, '')`, m.ThreadID, m.AccountID, threading.NormalizedSubject(subject)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, m.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview, smart_category,
                    labels_json, is_seen, is_flagged, mailbox_path, is_deleted, sent_at,
                    rfc_message_id, to_emails)
                VALUES (?, ?, ?, 'sender@seed.invalid', ?, '', 'unknown', '[]', 1, 0, ?, 0, ?, ?, ?)`,
				m.ID, m.ThreadID, m.AccountID, subject, path, m.SentAt,
				"<"+m.ID+"@seed.invalid>", strings.Join(to, "\n")); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, messageBodyUpsertSQL, m.ID, m.Body, m.BodyHTML); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags)
                SELECT ?, ?, 1, COALESCE(MAX(uid), 0) + 1, ?, ? FROM mailbox_messages
                WHERE account_id = ? AND mailbox_path = ? AND uid_validity = 1`,
				m.AccountID, path, m.ID, flags, m.AccountID, path); err != nil {
				return err
			}
			for i, a := range m.Attachments {
				if _, err := tx.ExecContext(ctx, `INSERT INTO incoming_message_attachments (message_id, part_path, ordinal,
                        filename, mime_type, byte_count, sha256, payload, content_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					m.ID, a.PartPath, i, a.Filename, a.MIMEType, a.ByteCount, a.SHA256,
					[]byte(strings.Repeat("a", int(a.ByteCount))), a.ContentID); err != nil {
					return err
				}
			}
			ids = append(ids, m.ID)
			return nil
		}
		for _, m := range messages {
			if err := insert(m, nil, "INBOX", ""); err != nil {
				return err
			}
		}
		first := messages[0]
		for _, draft := range drafts {
			m := SeedConversationMessage{ID: draft.ID, ThreadID: first.ThreadID, AccountID: first.AccountID, Body: draft.BodyText}
			if err := insert(m, draft.To, "Drafts", `\Draft`); err != nil {
				return err
			}
		}
		seq, err := appendChange(ctx, tx, store.ChangeMailboxChanged, ids, nil, created)
		last = seq
		return err
	})
	return last, err
}
