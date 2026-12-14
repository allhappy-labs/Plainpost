package sqlite

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Ask Mail's lexical retrieval (P5-S1): the port of SQLiteMailStore.rankedMailSearch (a natural-language query over
// the search index, an evidence snippet from the body) and searchMessages (a whole-text phrase search), pinned by
// Protocol/search-results-v1's knowledge-v1.json. The ranked search orders by search's rank score (search_compile.go)
// without proximity, its recency taken at the newest match, so a question about a receipt that comes every week
// finds the latest one first, and the order needs no clock.

// KnowledgeFilter is MailKnowledgeFilter. Mailbox is any, inbox, sent or archive; the sent bounds are seconds since
// 1970.
type KnowledgeFilter struct {
	UnreadOnly     bool
	Mailbox        string
	SenderContains *string
	SentAfter      *float64
	SentBefore     *float64
	Categories     []string
}

// KnowledgeQuery is MailKnowledgeQuery. Scope is all_mail or active_conversation.
type KnowledgeQuery struct {
	Text                  string
	Scope                 string
	ActiveConversationKey *string
	AccountID             *string
	Filter                KnowledgeFilter
	Limit                 int
	// BodyExcerptBytes (issue 91), when positive: each candidate's message carries at most that many bytes of its
	// plain body, cut at a character boundary, and no HTML body.
	BodyExcerptBytes int
	// Budget (issue 91), when MaxBytes is positive: the candidates stop, in rank order, before the one that would
	// take them past it (the first always comes); KnowledgeSearchPage answers the rest's IDs.
	Budget PageBudget
}

// KnowledgeCandidate is RankedMailKnowledgeCandidate: the message, its 1-based rank among the lexical matches
// (before the conversation filter), 1 / (1 + |bm25|), and the evidence snippet.
type KnowledgeCandidate struct {
	MessageID    string
	LexicalRank  int
	LexicalScore float64
	Snippet      string
	Message      store.MessageSummary
	// BodyTruncated (with BodyExcerptBytes): the message has more body than Message carries.
	BodyTruncated bool
}

// knowledgeStopWords are rankedMailSearch's stop words.
var knowledgeStopWords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "can": true, "did": true, "do": true, "find": true, "for": true,
	"from": true, "have": true, "i": true, "in": true, "is": true, "it": true, "mail": true, "me": true, "my": true,
	"of": true, "on": true, "or": true, "please": true, "show": true, "that": true, "the": true, "this": true,
	"to": true, "was": true, "what": true, "when": true, "where": true, "who": true, "with": true,
}

// NaturalLanguageFTSQuery is rankedMailSearch's FTS5 query: the text lowercased and split at everything that isn't
// a letter, mark or number; tokens of one character and stop words dropped; each searched as its plural's stem
// (searchStem), repeats dropped; at most twelve, each a quoted prefix, ORed.
func NaturalLanguageFTSQuery(text string) string {
	seen := map[string]bool{}
	var parts []string
	for _, token := range strings.FieldsFunc(lowercased(text), func(r rune) bool { return !isFoundationAlphanumeric(r) }) {
		if len(parts) == 12 {
			break
		}
		if len(graphemes(token)) <= 1 || knowledgeStopWords[token] {
			continue
		}
		if token = searchStem(token); seen[token] {
			continue
		}
		seen[token] = true
		parts = append(parts, `"`+strings.ReplaceAll(token, `"`, `""`)+`"*`)
	}
	return strings.Join(parts, " OR ")
}

// isFoundationAlphanumeric is CharacterSet.alphanumerics: the general categories L*, M* and N*.
func isFoundationAlphanumeric(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r)
}

// knowledgeFilterPredicate is knowledgeFilterPredicate over messages m.
func knowledgeFilterPredicate(filter KnowledgeFilter) (string, []any) {
	var clauses []string
	var args []any
	if filter.UnreadOnly {
		clauses = append(clauses, "m.is_seen = 0")
	}
	switch filter.Mailbox {
	case "inbox":
		clauses = append(clauses, "lower(m.mailbox_path) = 'inbox'")
	case "sent":
		clauses = append(clauses, "lower(m.mailbox_path) LIKE '%sent%'")
	case "archive":
		clauses = append(clauses, "(lower(m.mailbox_path) LIKE '%archive%' OR lower(m.mailbox_path) LIKE '%all mail%')")
	}
	if filter.SenderContains != nil {
		if sender := lowercased(*filter.SenderContains); sender != "" {
			clauses = append(clauses, `(lower(m.from_email) LIKE ? ESCAPE '\' OR lower(COALESCE(m.from_display_name, '')) LIKE ? ESCAPE '\')`)
			escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(sender)
			args = append(args, "%"+escaped+"%", "%"+escaped+"%")
		}
	}
	if filter.SentAfter != nil {
		clauses = append(clauses, "m.sent_at >= ?")
		args = append(args, *filter.SentAfter)
	}
	if filter.SentBefore != nil {
		clauses = append(clauses, "m.sent_at < ?")
		args = append(args, *filter.SentBefore)
	}
	if len(filter.Categories) > 0 {
		clauses = append(clauses, "m.smart_category IN ("+placeholders(len(filter.Categories))+")")
		for _, category := range filter.Categories {
			args = append(args, category)
		}
	}
	var sql strings.Builder
	for _, clause := range clauses {
		sql.WriteString(" AND " + clause)
	}
	return sql.String(), args
}

// knowledgeAccountExpression is smartInboxMessageAccountExpression: an Inbox membership's account first, then the
// message's own, then its thread's.
const knowledgeAccountExpression = `COALESCE(
            (
                SELECT NULLIF(trim(mm.account_id), '')
                FROM mailbox_messages mm
                WHERE mm.message_id = m.id
                ORDER BY CASE
                    WHEN mm.mailbox_path = 'INBOX' COLLATE NOCASE THEN 0 ELSE 1
                END, mm.mailbox_path, mm.uid
                LIMIT 1
            ),
            NULLIF(trim(m.account_id), ''),
            (
                SELECT NULLIF(trim(t.account_id), '')
                FROM threads t
                WHERE t.id = m.thread_id
                LIMIT 1
            )
        )`

// knowledgeRankSQL is the rank score (rankScoreSQL) over the normalized matches, its anchor the newest match.
var knowledgeRankSQL = strings.Replace(rankScoreSQL(), "?", "newest_sort_date", 1)

// conversationKey is MailThreading.listGroupKey(threadID:messageID:subject:).
func conversationKey(threadID *string, messageID, subject string) string {
	if threadID == nil {
		return "message_" + messageID
	}
	if strings.HasPrefix(*threadID, "thr_uid_") {
		return "legacy_subject_" + normalizedSubject(subject)
	}
	return *threadID
}

// KnowledgeSearch is rankedMailSearch.
func (d *DB) KnowledgeSearch(ctx context.Context, query KnowledgeQuery) ([]KnowledgeCandidate, error) {
	candidates, _, err := d.KnowledgeSearchPage(ctx, query)
	return candidates, err
}

// KnowledgeSearchPage is KnowledgeSearch with the IDs of the candidates query.Budget left out, in rank order.
func (d *DB) KnowledgeSearchPage(ctx context.Context, query KnowledgeQuery) ([]KnowledgeCandidate, []string, error) {
	candidates, err := d.knowledgeSearch(ctx, query)
	if err != nil || !query.Budget.active() {
		return candidates, nil, err
	}
	var spent int64
	for i, c := range candidates {
		size := int64(summaryWireBytes(c.Message) + jsonStringBytes(c.Snippet) + jsonStringBytes(c.MessageID) + 128)
		if i > 0 && spent+size > query.Budget.MaxBytes {
			more := make([]string, 0, len(candidates)-i)
			for _, rest := range candidates[i:] {
				more = append(more, rest.MessageID)
			}
			return candidates[:i], more, nil
		}
		spent += size
	}
	return candidates, nil, nil
}

func (d *DB) knowledgeSearch(ctx context.Context, query KnowledgeQuery) ([]KnowledgeCandidate, error) {
	match := NaturalLanguageFTSQuery(query.Text)
	if match == "" {
		return []KnowledgeCandidate{}, nil
	}
	filterSQL, filterArgs := knowledgeFilterPredicate(query.Filter)
	accountSQL := ""
	if query.AccountID != nil {
		accountSQL = " AND " + knowledgeAccountExpression + " = ?"
	}
	active := query.Scope == "active_conversation"
	conversationSQL := ""
	var conversationArg *string
	if active && query.ActiveConversationKey != nil {
		key := *query.ActiveConversationKey
		switch {
		case strings.HasPrefix(key, "message_"):
			conversationSQL = " AND m.id = ?"
			id := strings.TrimPrefix(key, "message_")
			conversationArg = &id
		case !strings.HasPrefix(key, "legacy_subject_"):
			conversationSQL = " AND m.thread_id = ?"
			conversationArg = &key
		}
	}
	fetchLimit := max(1, min(max(query.Limit, 1)*4, 1000))
	if active && query.ActiveConversationKey != nil && strings.HasPrefix(*query.ActiveConversationKey, "legacy_subject_") {
		fetchLimit = 1000
	}
	args := []any{match}
	args = append(args, filterArgs...)
	if query.AccountID != nil {
		args = append(args, *query.AccountID)
	}
	if conversationArg != nil {
		args = append(args, *conversationArg)
	}
	args = append(args, int64(fetchLimit))

	type rankedRow struct {
		id, subject, preview string
		threadID             *string
		snippet              *string
		rank                 *float64
	}
	var ranked []rankedRow
	err := d.searchSnapshot(ctx, func(q searchQuerier) error {
		// The bodies aren't read here (issue 91): up to 4 × limit rows are ranked, and only the kept candidates'
		// summaries are read below.
		rows, err := q.QueryContext(ctx, `WITH matches AS (
                SELECT m.id, m.thread_id, m.from_email, m.from_display_name, m.subject, m.preview,
                    '' AS body_text, NULL AS body_html, m.smart_category, m.labels_json, m.is_seen, m.is_flagged,
                    m.mailbox_path, m.is_deleted, m.sent_at, m.rfc_message_id, m.in_reply_to,
                    m.references_json, m.reply_to_email, m.to_emails, m.cc_emails,
                    snippet(mail_search_fts, 9, '', '', ' … ', 24) AS evidence_snippet,
                    bm25(mail_search_fts) AS lexical_rank,
                    d.sort_date
                FROM mail_search_fts
                JOIN mail_search_documents d ON d.rowid = mail_search_fts.rowid
                JOIN messages m ON m.id = d.message_id
                WHERE mail_search_fts MATCH ? AND `+liveRow("d")+filterSQL+accountSQL+conversationSQL+`
            ), normalized AS (
                SELECT matches.*,
                    -lexical_rank AS raw_lexical_score,
                    MAX(-lexical_rank) OVER () AS best_raw_lexical_score,
                    MAX(sort_date) OVER () AS newest_sort_date,
                    0.0 AS is_near
                FROM matches
            )
            SELECT id, thread_id, from_email, from_display_name, subject, preview, body_text, body_html,
                smart_category, labels_json, is_seen, is_flagged, mailbox_path, is_deleted, sent_at, rfc_message_id,
                in_reply_to, references_json, reply_to_email, to_emails, cc_emails, evidence_snippet, lexical_rank
            FROM normalized
            ORDER BY `+knowledgeRankSQL+` DESC, sort_date DESC, id ASC
            LIMIT ?`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			return err
		}
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		for rows.Next() {
			if err := rows.Scan(pointers...); err != nil {
				return err
			}
			ranked = append(ranked, rankedRow{
				id: sqlString(values[0]), threadID: sqlOptionalString(values[1]), subject: sqlString(values[4]),
				preview: sqlString(values[5]), snippet: sqlOptionalString(values[len(values)-2]),
				rank: sqlOptionalFloat(values[len(values)-1]),
			})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, searchFailure(ctx, err)
	}
	keep := max(1, min(query.Limit, 100))
	var candidates []KnowledgeCandidate
	for offset, row := range ranked {
		if active && conversationKey(row.threadID, row.id, row.subject) != deref(query.ActiveConversationKey) {
			continue
		}
		if len(candidates) == keep {
			break
		}
		rank := float64(offset)
		if row.rank != nil {
			rank = *row.rank
		}
		snippet := row.preview
		if row.snippet != nil {
			snippet = *row.snippet
		}
		snippet = strings.TrimFunc(snippet, unicode.IsSpace)
		if snippet == "" {
			snippet = row.preview
		}
		candidates = append(candidates, KnowledgeCandidate{MessageID: row.id, LexicalRank: offset + 1,
			LexicalScore: 1 / (1 + math.Abs(rank)), Snippet: snippet})
	}
	if len(candidates) == 0 {
		return []KnowledgeCandidate{}, nil
	}
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i] = c.MessageID
	}
	var summaries []store.MessageSummary
	var truncated map[string]bool
	if query.BodyExcerptBytes > 0 {
		summaries, truncated, err = d.messageExcerpts(ctx, ids, query.BodyExcerptBytes)
	} else {
		summaries, err = d.MessageSummaries(ctx, ids)
	}
	if err != nil {
		return nil, searchFailure(ctx, err)
	}
	byID := map[string]store.MessageSummary{}
	for _, s := range summaries {
		byID[s.ID] = s
	}
	out := candidates[:0]
	for _, c := range candidates {
		if summary, ok := byID[c.MessageID]; ok {
			c.Message, c.BodyTruncated = summary, truncated[c.MessageID]
			out = append(out, c)
		}
	}
	return out, nil
}

// PhraseSearch is searchMessages: the messages whose index holds the whole text as one phrase (deleted mail
// included), in bm25 order then by ID, at most limit (1…1000).
func (d *DB) PhraseSearch(ctx context.Context, text string, limit int) ([]string, error) {
	normalized := strings.TrimFunc(text, unicode.IsSpace)
	if normalized == "" {
		return []string{}, nil
	}
	match := `"` + strings.ReplaceAll(normalized, `"`, `""`) + `"`
	var ids []string
	err := d.searchSnapshot(ctx, func(q searchQuerier) error {
		rows, err := q.QueryContext(ctx, `SELECT documents.message_id
            FROM mail_search_fts
            JOIN mail_search_documents documents ON documents.rowid = mail_search_fts.rowid
            WHERE mail_search_fts MATCH ? AND `+visible("documents")+`
            ORDER BY bm25(mail_search_fts), documents.message_id
            LIMIT ?`, match, int64(max(1, min(limit, 1000))))
		if err != nil {
			return err
		}
		ids, err = scanStrings(rows)
		return err
	})
	if err != nil {
		return nil, searchFailure(ctx, err)
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, nil
}

// messageExcerpts are MessageSummaries with each body cut to at most n bytes (issue 91: KnowledgeSearch's
// bodyExcerptBytes) at a character boundary and no HTML body, and which messages have more body than that (a longer
// plain body, an HTML one, or a preview cut where the plain body is empty). No body is loaded past its first n
// characters, nor any HTML body.
func (d *DB) messageExcerpts(ctx context.Context, ids []string, n int) ([]store.MessageSummary, map[string]bool, error) {
	limit := strconv.Itoa(n)
	columns := strings.Replace(strings.Replace(summaryColumns, bodyTextOf("messages.id"),
		"substr("+bodyTextOf("messages.id")+", 1, "+limit+")", 1), bodyHTMLOf("messages.id"), "NULL", 1)
	summaries, err := d.querySummaries(wholeBodies(ctx), false, `SELECT `+columns+`
            FROM messages
            WHERE id IN (`+placeholders(len(ids))+`) AND `+visible("")+`
            ORDER BY COALESCE(sent_at, 0) ASC, id ASC`, toArgs(ids)...)
	if err != nil {
		return nil, nil, err
	}
	rows, err := d.query(ctx, `SELECT message_id, COALESCE(octet_length(body_text), 0), COALESCE(octet_length(body_html), 0)
            FROM message_bodies WHERE message_id IN (`+placeholders(len(ids))+`) AND `+visibleMessage("message_id"), toArgs(ids)...)
	if err != nil {
		return nil, nil, fmt.Errorf("core store: message excerpts: %w", err)
	}
	defer rows.Close()
	lengths := map[string][2]int64{}
	for rows.Next() {
		var id string
		var text, html int64
		if err := rows.Scan(&id, &text, &html); err != nil {
			return nil, nil, fmt.Errorf("core store: message excerpts: %w", err)
		}
		lengths[id] = [2]int64{text, html}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("core store: message excerpts: %w", err)
	}
	truncated := map[string]bool{}
	for i := range summaries {
		m := &summaries[i]
		var cut bool
		m.Body, cut = cutUTF8(m.Body, n)
		length := lengths[m.ID]
		truncated[m.ID] = length[0] > int64(n) || length[1] > 0 || (length[0] == 0 && cut)
	}
	return summaries, truncated, nil
}
