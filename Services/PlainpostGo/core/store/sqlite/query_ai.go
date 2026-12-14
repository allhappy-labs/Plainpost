package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The AI-input reads (phase 5 plan, P5-r6, decision 12): Smart Inbox's classification inputs and label state, the AI
// conversation reference, Ask Mail's knowledge filters, an account's and a conversation's messages, and the Auto
// Draft candidates, facts and markers. Each is the core half of a Swift `SQLiteMailStore+SmartInboxReads` or
// `+AutoDrafts` statement as it was, cut where it met app-DB tables (accounts, the Smart Inbox policy, the saved Auto
// Drafts), which the host now reads itself and passes in or applies after. query-fixture-ai-* pins them: Swift's
// answers over testdata/query-fixture-ai-seed.sql.

// ownedPredicate is Swift's `accountOwnershipPredicate` over messages m: the effective account is the account, no copy
// is in another, the account_id column is empty or it, and the thread isn't another account's. It binds the account
// four times (ownedArgs).
var ownedPredicate = `
         AND ` + knowledgeAccountExpression + ` = ?
         AND NOT EXISTS (
             SELECT 1 FROM mailbox_messages mm
             WHERE mm.message_id = m.id AND mm.account_id <> ?
         )
         AND (m.account_id IS NULL OR m.account_id = ?)
         AND NOT EXISTS (
             SELECT 1 FROM threads t
             WHERE t.id = m.thread_id AND t.account_id IS NOT NULL
               AND t.account_id <> ?
         )`

func ownedArgs(accountID string) []any { return []any{accountID, accountID, accountID, accountID} }

// inboxPredicate is Swift's `mailboxFilter(mailboxPath: "INBOX", accountFilter: .all, query: "")` over messages m: a
// copy in INBOX (any case), or before any copy existed the message's own path; never hidden by a Node bulk job nor
// held by Skip Inbox or Move to Junk.
func (d *DB) inboxPredicate(ctx context.Context) (string, []any, error) {
	memberships, err := d.hasAnyMembership(ctx)
	if err != nil {
		return "", nil, err
	}
	var clause string
	var args []any
	if memberships {
		clause, args = mailboxMembershipFilter("INBOX", store.AccountFilter{All: true})
	} else {
		clause, args = `
            AND m.mailbox_path = ? COLLATE NOCASE`, []any{"INBOX"}
	}
	return clause + ruleActionExclusion("INBOX"), args, nil
}

// SmartInboxBodyTextCut is how many characters (code points) of a body SmartInboxInputs answers.
const SmartInboxBodyTextCut = 16384

// SmartInboxInput is one message's Smart Inbox classification input (Swift `smartInboxClassificationInputs`' row).
type SmartInboxInput struct {
	Message           store.MailboxListMessage
	AccountID         *string
	ToEmails          string
	CcEmails          string
	BodyText          string
	BodyTextTruncated bool
	ExcerptHTML       *string
}

// SmartInboxInputs are the classification inputs by message id: with messageID that message, deleted or not;
// otherwise the live messages, of the effective account accountID when given, sent at or after since (or undated) when
// given; after a message id, only those with a greater id, and at most limit of them (0: every one), for a host that
// pages a large mailbox under the core's reply bound.
func (d *DB) SmartInboxInputs(ctx context.Context, accountID *string, since *float64, messageID *string, after *string, limit int) ([]SmartInboxInput, error) {
	account := knowledgeAccountExpression
	text := fmt.Sprintf(`SELECT m.id, m.thread_id, m.from_email, m.from_display_name, m.subject, m.preview,
                m.smart_category, m.smart_priority, m.smart_requires_action, m.smart_confidence, m.labels_json,
                m.is_seen, m.is_flagged, m.mailbox_path, m.is_deleted, m.sent_at,
                substr(COALESCE(b.body_text, ''), 1, %d), length(COALESCE(b.body_text, '')) > %d, m.to_emails, m.cc_emails,
                CASE WHEN trim(COALESCE(b.body_text, ''), ' ' || char(9, 10, 13)) = '' THEN substr(b.body_html, 1, 65536) END,
                %s
            FROM messages m LEFT JOIN message_bodies b ON b.message_id = m.id
            WHERE `+visible("m"), SmartInboxBodyTextCut, SmartInboxBodyTextCut, account)
	var args []any
	if messageID != nil {
		text += ` AND m.id = ?`
		args = append(args, *messageID)
	} else {
		text += ` AND ` + liveRow("m")
		if accountID != nil {
			text += ` AND ` + account + ` = ?`
			args = append(args, *accountID)
		}
		if since != nil {
			text += ` AND (m.sent_at IS NULL OR m.sent_at >= ?)`
			args = append(args, *since)
		}
		// A windowed Sync Node account's mail below its window (paged in as the user scrolled, or a search hit) is
		// old mail the user went looking for: it isn't classified (scroll past the window, the design's last risk).
		floors, err := d.NodeWindowFloors(ctx)
		if err != nil {
			return nil, err
		}
		for _, account := range slices.Sorted(maps.Keys(floors)) {
			text += ` AND NOT (` + knowledgeAccountExpression + ` = ? AND COALESCE(m.sent_at < ?, 0))`
			args = append(args, account, floors[account])
		}
		// A Direct mailbox's mail paged in below its window's floor is left out the same way: a message whose every
		// copy is such a copy.
		paged, err := d.directPagedFolders(ctx)
		if err != nil {
			return nil, err
		}
		if len(paged) > 0 {
			condition, conditionArgs := directPagedCopies("pc", paged)
			text += ` AND NOT (EXISTS (SELECT 1 FROM mailbox_messages pc WHERE pc.message_id = m.id AND ` + condition + `)
                AND NOT EXISTS (SELECT 1 FROM mailbox_messages pc WHERE pc.message_id = m.id AND NOT ` + condition + `))`
			args = append(append(args, conditionArgs...), conditionArgs...)
		}
		if after != nil {
			text += ` AND m.id > ?`
			args = append(args, *after)
		}
	}
	text += ` ORDER BY m.id`
	if limit > 0 {
		text += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := d.query(ctx, text, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: smart inbox inputs: %w", err)
	}
	defer rows.Close()
	out := []SmartInboxInput{}
	for rows.Next() {
		var (
			in                                 SmartInboxInput
			m                                  = &in.Message
			category, priority, labels         string
			requiresAction, seen, flagged, del int64
			threadID, display, html, owner     sql.NullString
			confidence, sentAt                 sql.NullFloat64
			truncated                          int64
		)
		if err := rows.Scan(&m.ID, &threadID, &m.From, &display, &m.Subject, &m.Preview, &category, &priority,
			&requiresAction, &confidence, &labels, &seen, &flagged, &m.MailboxPath, &del, &sentAt,
			&in.BodyText, &truncated, &in.ToEmails, &in.CcEmails, &html, &owner); err != nil {
			return nil, fmt.Errorf("core store: smart inbox inputs: %w", err)
		}
		m.ThreadID, m.FromDisplayName = nullString(threadID), nullString(display)
		m.From = trimSpace(m.From)
		m.SmartCategory, m.SmartPriority = smartCategory(category), smartPriority(priority)
		m.SmartRequiresAction, m.IsSeen, m.IsFlagged, m.IsDeleted = requiresAction != 0, seen != 0, flagged != 0, del != 0
		m.SmartConfidence, m.SentAt = nullFloat(confidence), nullFloat(sentAt)
		m.Labels = stringArrayJSON(labels)
		in.BodyTextTruncated, in.ExcerptHTML, in.AccountID = truncated != 0, nullString(html), nullString(owner)
		out = append(out, in)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: smart inbox inputs: %w", err)
	}
	return out, nil
}

// LabelScope is a stored label's account scope (nil: every account).
type LabelScope struct {
	ID             string
	ScopeAccountID *string
}

// SmartInboxLabelState is what applying a classification checks (Swift `applySmartInboxWork`,
// `enqueueSmartInboxJob`): the stored labels among labelIDs by id, and with messageID the message's excluded labels
// and its own Smart Inbox labels, each sorted.
func (d *DB) SmartInboxLabelState(ctx context.Context, labelIDs []string, messageID *string) ([]LabelScope, []string, []string, error) {
	labels := []LabelScope{}
	if len(labelIDs) > 0 {
		rows, err := d.query(ctx, `SELECT id, scope_account_id FROM mail_labels WHERE id IN (`+placeholders(len(labelIDs))+`)
            ORDER BY id`, toArgs(labelIDs)...)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("core store: label state: %w", err)
		}
		for rows.Next() {
			var l LabelScope
			var scope sql.NullString
			if err := rows.Scan(&l.ID, &scope); err != nil {
				rows.Close()
				return nil, nil, nil, fmt.Errorf("core store: label state: %w", err)
			}
			l.ScopeAccountID = nullString(scope)
			labels = append(labels, l)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, nil, nil, fmt.Errorf("core store: label state: %w", err)
		}
	}
	excluded, smart := []string{}, []string{}
	if messageID != nil {
		var err error
		if excluded, err = d.queryStrings(ctx, `SELECT label_id FROM message_label_exclusions WHERE message_id = ?`,
			*messageID); err != nil {
			return nil, nil, nil, fmt.Errorf("core store: label state: %w", err)
		}
		if smart, err = d.queryStrings(ctx, `SELECT label_id FROM message_label_assignments
            WHERE message_id = ? AND source_kind = 'smartInbox' AND source_id = ''`, *messageID); err != nil {
			return nil, nil, nil, fmt.Errorf("core store: label state: %w", err)
		}
		slices.Sort(excluded)
		slices.Sort(smart)
	}
	return labels, excluded, smart, nil
}

func (d *DB) queryStrings(ctx context.Context, text string, args ...any) ([]string, error) {
	rows, err := d.query(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

// ConversationThread is Swift `aiConversationReference`'s reads: with messageID the message's stored thread id (nil
// when none or not stored), else threadID; and that thread's row.
func (d *DB) ConversationThread(ctx context.Context, messageID, threadID *string) (thread *string, found bool, owner *string, err error) {
	if messageID != nil {
		var stored sql.NullString
		err := d.queryRow(ctx, `SELECT thread_id FROM messages WHERE id = ? AND `+visible(""), *messageID).Scan(&stored)
		if err != nil && err != sql.ErrNoRows {
			return nil, false, nil, fmt.Errorf("core store: conversation reference: %w", err)
		}
		thread = nullString(stored)
	} else {
		thread = threadID
	}
	if thread == nil {
		return nil, false, nil, nil
	}
	var account sql.NullString
	switch err := d.queryRow(ctx, `SELECT account_id FROM threads WHERE id = ? AND `+visible(""), *thread).Scan(&account); {
	case err == sql.ErrNoRows:
		return thread, false, nil, nil
	case err != nil:
		return nil, false, nil, fmt.Errorf("core store: conversation reference: %w", err)
	}
	return thread, true, nullString(account), nil
}

// KnowledgeMailbox is an (account, path) pair; Account nil is a message no account owns.
type KnowledgeMailbox struct {
	AccountID *string
	Path      string
}

// KnowledgeMailboxes are what Ask Mail's Trash and Junk exclusion judges: the copies' distinct (account, path) pairs
// (of accountID when given), and the distinct (effective account, path) of live messages without a copy; by account
// then path, none first.
func (d *DB) KnowledgeMailboxes(ctx context.Context, accountID *string) (inUse, legacy []KnowledgeMailbox, err error) {
	text := `SELECT DISTINCT account_id, mailbox_path FROM mailbox_messages WHERE ` + visible("")
	var args []any
	if accountID != nil {
		text += ` AND account_id = ?`
		args = append(args, *accountID)
	}
	if inUse, err = d.knowledgePairs(ctx, text+` ORDER BY account_id, mailbox_path`, args...); err != nil {
		return nil, nil, err
	}
	legacy, err = d.knowledgePairs(ctx, `SELECT DISTINCT `+knowledgeAccountExpression+`, m.mailbox_path FROM messages m
            WHERE `+liveRow("m")+`
              AND NOT EXISTS (SELECT 1 FROM mailbox_messages legacy_membership WHERE legacy_membership.message_id = m.id)
            ORDER BY 1, 2`)
	return inUse, legacy, err
}

func (d *DB) knowledgePairs(ctx context.Context, text string, args ...any) ([]KnowledgeMailbox, error) {
	rows, err := d.query(ctx, text, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: knowledge mailboxes: %w", err)
	}
	defer rows.Close()
	out := []KnowledgeMailbox{}
	for rows.Next() {
		var account sql.NullString
		var pair KnowledgeMailbox
		if err := rows.Scan(&account, &pair.Path); err != nil {
			return nil, fmt.Errorf("core store: knowledge mailboxes: %w", err)
		}
		pair.AccountID = nullString(account)
		out = append(out, pair)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: knowledge mailboxes: %w", err)
	}
	return out, nil
}

// KnowledgeSelection is Ask Mail's filter as filteredMailMessages reads it (core-api-v1 knowledgeSelection): the
// filter, and for mailbox any the Trash and Junk mailboxes the host judged.
type KnowledgeSelection struct {
	Filter         KnowledgeFilter
	Excluded       []KnowledgeMailbox
	ExcludedLegacy []KnowledgeMailbox
}

// MailboxAny is the knowledge filter's every-mailbox choice, the one that leaves out Trash and Junk.
const MailboxAny = "any"

// knowledgeWhere is Swift `filteredMailWhere` over messages m, with the Trash and Junk mailboxes the host judged.
func knowledgeWhere(k KnowledgeSelection, accountID *string) (string, []any) {
	f := k.Filter
	predicate, args := knowledgeFilterPredicate(f)
	text := `WHERE ` + liveRow("m") + predicate
	if f.Mailbox == MailboxAny {
		legacy := `0`
		if len(k.ExcludedLegacy) > 0 {
			legacy = `(COALESCE(` + knowledgeAccountExpression + `, ''), m.mailbox_path) IN (VALUES ` +
				strings.TrimSuffix(strings.Repeat(`(?, ?), `, len(k.ExcludedLegacy)), `, `) + `)`
			for _, pair := range k.ExcludedLegacy {
				owner := ""
				if pair.AccountID != nil {
					owner = *pair.AccountID
				}
				args = append(args, owner, pair.Path)
			}
		}
		indexed := `0`
		if len(k.Excluded) > 0 {
			pairs := make([]string, len(k.Excluded))
			paths := make([]string, len(k.Excluded))
			for i, pair := range k.Excluded {
				pairs[i] = `(m.account_id = ? AND m.mailbox_path = ?)`
				paths[i] = pair.Path
				args = append(args, deref(pair.AccountID), pair.Path)
			}
			paths = sortedUnique(paths)
			indexed = `(` + strings.Join(pairs, ` OR `) + ` OR (COALESCE(m.account_id, '') = '' AND m.mailbox_path IN (` +
				placeholders(len(paths)) + `)))`
			args = append(args, toArgs(paths)...)
		}
		text += `
             AND NOT (CASE WHEN NOT EXISTS (
                 SELECT 1 FROM mailbox_messages legacy_membership WHERE legacy_membership.message_id = m.id
             ) THEN ` + legacy + ` ELSE ` + indexed + ` END)`
	}
	if accountID != nil {
		text += ownedPredicate
		args = append(args, ownedArgs(*accountID)...)
	}
	return text, args
}

// CategoryCount is how many messages a knowledge filter keeps in one raw smart category.
type CategoryCount struct {
	Category string
	Count    int64
}

// KnowledgeCounts is Swift `filteredMailCategoryCounts`: the filter's live messages by raw category (bytes).
func (d *DB) KnowledgeCounts(ctx context.Context, k KnowledgeSelection, accountID *string) ([]CategoryCount, error) {
	where, args := knowledgeWhere(k, accountID)
	rows, err := d.query(ctx, `SELECT m.smart_category, COUNT(*) FROM messages m `+where+`
            GROUP BY m.smart_category ORDER BY m.smart_category`, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: knowledge counts: %w", err)
	}
	defer rows.Close()
	out := []CategoryCount{}
	for rows.Next() {
		var c CategoryCount
		if err := rows.Scan(&c.Category, &c.Count); err != nil {
			return nil, fmt.Errorf("core store: knowledge counts: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: knowledge counts: %w", err)
	}
	return out, nil
}

// aiMessagesWhere is the FROM and WHERE of the AI inputs' MessagesQuery filters: owned (accountMessageIDs),
// conversation (conversationMessages, before Swift's key check) and knowledge (filteredMailMessages).
func aiMessagesWhere(filter MessagesFilter) (string, []any, error) {
	switch filter.Kind {
	case FilterOwnedMessages:
		return `WHERE ` + liveRow("m") + ownedPredicate, ownedArgs(filter.AccountID), nil
	case FilterConversationMessages:
		key := filter.ConversationKey
		var text string
		var args []any
		switch {
		case strings.HasPrefix(key, "message_"):
			text, args = ` AND m.id = ?`, []any{strings.TrimPrefix(key, "message_")}
		case strings.HasPrefix(key, "legacy_subject_"):
			text = ` AND m.thread_id LIKE 'thr\_uid\_%' ESCAPE '\'`
		default:
			text, args = ` AND m.thread_id = ?`, []any{key}
		}
		text = `WHERE ` + liveRow("m") + text
		if filter.AccountID != "" {
			text += ownedPredicate
			args = append(args, ownedArgs(filter.AccountID)...)
		}
		return text, args, nil
	case FilterKnowledgeMessages:
		var account *string
		if filter.AccountID != "" {
			account = &filter.AccountID
		}
		text, args := knowledgeWhere(filter.Knowledge, account)
		return text, args, nil
	}
	return "", nil, fmt.Errorf("core store: messages query: unknown filter %q", filter.Kind)
}

// AutoDraftCandidates is Swift `autoDraftCandidates`' statement without its app-DB half: live messages requiring
// action, sent at or after since, with a body, HTML or preview, in the Inbox; newest first.
func (d *DB) AutoDraftCandidates(ctx context.Context, since float64) ([]string, error) {
	inbox, inboxArgs, err := d.inboxPredicate(ctx)
	if err != nil {
		return nil, err
	}
	ids, err := d.queryStrings(ctx, `SELECT m.id FROM messages m
            WHERE `+liveRow("m")+` AND m.smart_requires_action = 1 AND m.sent_at >= ?
              AND (m.preview <> '' OR EXISTS (SELECT 1 FROM message_bodies b WHERE b.message_id = m.id
                  AND (b.body_text <> '' OR COALESCE(b.body_html, '') <> '')))
              `+inbox+`
            ORDER BY m.sent_at DESC, m.id DESC`, append([]any{since}, inboxArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("core store: auto draft candidates: %w", err)
	}
	return ids, nil
}

// AutoDraftFacts is the stored half of Swift `autoDraftFacts`.
type AutoDraftFacts struct {
	AccountID          *string
	FromEmail          string
	InInbox            bool
	RequiresAction     bool
	HasListUnsubscribe bool
	HasUserReplyDraft  bool
}

// AutoDraftFacts reads a message's stored Auto Draft facts; nil when it isn't stored. A user's own draft (not a
// background job's drf_ai_) of the message's account replies when its source thread is the message's thread or its
// In-Reply-To is the message's Message-ID.
func (d *DB) AutoDraftFacts(ctx context.Context, messageID string) (*AutoDraftFacts, error) {
	inbox, inboxArgs, err := d.inboxPredicate(ctx)
	if err != nil {
		return nil, err
	}
	var (
		facts                                   AutoDraftFacts
		account, threadID, rfc                  sql.NullString
		inInbox, requiresAction, list, hasDraft int64
	)
	err = d.queryRow(ctx, `SELECT m.account_id, m.from_email, COALESCE(m.smart_requires_action, 0),
                m.list_unsubscribe_json IS NOT NULL, m.thread_id, m.rfc_message_id,
                EXISTS(SELECT 1 FROM messages m WHERE m.id = ? `+inbox+`)
            FROM messages m WHERE m.id = ? AND `+visible("m"), append(append([]any{messageID}, inboxArgs...), messageID)...).
		Scan(&account, &facts.FromEmail, &requiresAction, &list, &threadID, &rfc, &inInbox)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: auto draft facts: %w", err)
	}
	err = d.queryRow(ctx, `SELECT EXISTS(
                SELECT 1 FROM drafts d
                WHERE d.owner_account_id = ? AND substr(d.id, 1, 7) <> 'drf_ai_'
                  AND (COALESCE(json_extract(d.payload_json, '$.sourceThreadID.rawValue'),
                                json_extract(d.payload_json, '$.sourceThreadID')) = ?
                       OR json_extract(d.payload_json, '$.inReplyTo') = ?)
            )`, account, threadID, rfc).Scan(&hasDraft)
	if err != nil {
		return nil, fmt.Errorf("core store: auto draft facts: %w", err)
	}
	facts.AccountID = nullString(account)
	facts.InInbox, facts.RequiresAction, facts.HasListUnsubscribe, facts.HasUserReplyDraft =
		inInbox != 0, requiresAction != 0, list != 0, hasDraft != 0
	return &facts, nil
}

// AutoDraftRow is a saved Auto Draft as the host stores it.
type AutoDraftRow struct {
	MessageID string
	AccountID string
	ThreadKey string
}

// AutoDraftMarker is a saved draft whose message is in the Inbox: the key its list row looks it up by, and whether a
// legacy draft is superseded by a later message of its subject.
type AutoDraftMarker struct {
	MessageID  string
	RowKey     string
	Superseded bool
}

// AutoDraftMarkers is Swift `autoDraftThreadKeys`' statement over the host's saved drafts, by message id.
func (d *DB) AutoDraftMarkers(ctx context.Context, drafts []AutoDraftRow) ([]AutoDraftMarker, error) {
	out := []AutoDraftMarker{}
	if len(drafts) == 0 {
		return out, nil
	}
	inbox, inboxArgs, err := d.inboxPredicate(ctx)
	if err != nil {
		return nil, err
	}
	args := make([]any, 0, len(drafts)*3+len(inboxArgs))
	for _, draft := range drafts {
		args = append(args, draft.MessageID, draft.AccountID, draft.ThreadKey)
	}
	rows, err := d.query(ctx, `WITH d(message_id, account_id, thread_key) AS (VALUES `+
		strings.TrimSuffix(strings.Repeat(`(?, ?, ?), `, len(drafts)), `, `)+`)
            SELECT d.message_id, COALESCE(m.thread_id, m.id),
                (d.thread_key LIKE 'legacy\_subject\_%' ESCAPE '\' AND EXISTS (
                    SELECT 1 FROM messages n
                    WHERE n.account_id = d.account_id AND `+liveRow("n")+`
                      AND n.thread_id LIKE 'thr\_uid\_%' ESCAPE '\'
                      AND 'legacy_subject_' || plainpost_normalized_subject(n.subject) = d.thread_key
                      AND (n.sent_at > m.sent_at OR (n.sent_at = m.sent_at AND n.id > m.id))
                ))
            FROM d JOIN messages m ON m.id = d.message_id
            WHERE 1 = 1 `+inbox+`
            ORDER BY d.message_id`, append(args, inboxArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("core store: auto draft markers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var marker AutoDraftMarker
		var superseded int64
		if err := rows.Scan(&marker.MessageID, &marker.RowKey, &superseded); err != nil {
			return nil, fmt.Errorf("core store: auto draft markers: %w", err)
		}
		marker.Superseded = superseded != 0
		out = append(out, marker)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: auto draft markers: %w", err)
	}
	return out, nil
}
