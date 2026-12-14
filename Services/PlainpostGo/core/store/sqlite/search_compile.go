package sqlite

import (
	"context"
	"fmt"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
	"github.com/allhappy-labs/plainpost/services/core/policy/searchrank"
)

// The search compiler (plan decision 1): the port of SQLiteMailSearchQueryCompiler. A parsed query becomes one
// statement over mail_search_documents and its FTS5 index (mail_search_fts): bm25 with the weights
// 8, 4, 4, 4, 10, 6, 3, 1, 8, 1 over the ten columns, exact-match tiers (subject 3; sender and recipients 2;
// filenames and mailbox names 1), the rank score below, and the keyset order. Values are always bound, never
// interpolated.

// searchBM25Weights are the FTS columns' weights, in mail_search_fts's column order (sender, to_value, cc_value,
// bcc_value, subject, filenames, labels, mailbox_names, identifiers, body_text).
var searchBM25Weights = []float64{8, 4, 4, 4, 10, 6, 3, 1, 8, 1}

// The rank score (core/policy/searchrank): within an exact tier, relevance (bm25 over the best bm25 of the search's
// matches, in bands), recency at the first page's now (the cursor's anchor) and proximity (the query's plain words
// within rankProximityDistance tokens: one NEAR lookup), then the date and the identity. Everything is arithmetic
// over columns the ranking already reads.
const (
	rankRelevanceWeight   = searchrank.RelevanceWeight
	rankRecencyWeight     = searchrank.RecencyWeight
	rankProximityWeight   = searchrank.ProximityWeight
	rankRelevanceTop      = searchrank.RelevanceTop
	rankRecencyHalfLife   = searchrank.RecencyHalfLife
	rankProximityDistance = 4 // NEAR distance, in tokens
)

// rankRelevanceSQL is the relevance band of a row with raw_lexical_score and best_raw_lexical_score.
func rankRelevanceSQL() string {
	return fmt.Sprintf(`CASE
                            WHEN best_raw_lexical_score > 0.0 AND raw_lexical_score > 0.0
                            THEN round(min(1.0, raw_lexical_score / best_raw_lexical_score / %g) * 10.0) / 10.0
                            ELSE 0.0
                        END`, rankRelevanceTop)
}

// rankRecencySQL is the recency of a row with sort_date; its one argument is the anchor (seconds since 1970).
func rankRecencySQL() string {
	return fmt.Sprintf(`CASE
                            WHEN sort_date <= 0.0 THEN 0.0
                            ELSE 1.0 / (1.0 + max(0.0, ? - sort_date) / %.1f)
                        END`, rankRecencyHalfLife)
}

// rankScoreSQL is the rank score of a row with raw_lexical_score, best_raw_lexical_score, sort_date and is_near;
// its one argument is the anchor.
func rankScoreSQL() string {
	return fmt.Sprintf(`min(1.0, %g * (%s) + %g * (%s) + %g * is_near)`,
		rankRelevanceWeight, rankRelevanceSQL(), rankRecencyWeight, rankRecencySQL(), rankProximityWeight)
}

// searchStem is searchrank.Stem.
func searchStem(word string) string { return searchrank.Stem(word) }

// compiledSearch is one search statement and its arguments.
type compiledSearch struct {
	sql      string
	args     []any
	ftsQuery string // "" for a structured-only query
	hasFTS   bool
}

// textLeaf is a positive term or phrase, with the field it's under (nil: every column).
type textLeaf struct {
	value  string
	prefix bool
	field  searchquery.TextField
}

// ftsExpression is the leaf as an FTS5 query: a quoted string ("" doubles a quote), * for a prefix, and the field's
// column filter.
func (l textLeaf) ftsExpression() string {
	if l.field == "" {
		return l.ftsPhrase()
	}
	return ftsColumnSelector(l.field) + " : " + l.ftsPhrase()
}

// ftsPhrase is the leaf's quoted string, * for a prefix. A word anywhere or in the subject searches as its plural's
// stem (searchStem); addresses, filenames and mailbox names as typed.
func (l textLeaf) ftsPhrase() string {
	value := l.value
	if l.prefix && (l.field == "" || l.field == searchquery.FieldSubject) {
		value = searchStem(value)
	}
	token := `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
	if l.prefix {
		token += "*"
	}
	return token
}

// proximityQuery is the FTS5 NEAR query over the plain (unfielded) positive leaves, "" for fewer than two.
func proximityQuery(leaves []textLeaf) string {
	var phrases []string
	seen := map[string]bool{}
	for _, leaf := range leaves {
		if phrase := leaf.ftsPhrase(); leaf.field == "" && !seen[phrase] {
			seen[phrase] = true
			phrases = append(phrases, phrase)
		}
	}
	if len(phrases) < 2 {
		return ""
	}
	return fmt.Sprintf("NEAR(%s, %d)", strings.Join(phrases, " "), rankProximityDistance)
}

func ftsColumnSelector(field searchquery.TextField) string {
	switch field {
	case searchquery.FieldFrom:
		return "sender"
	case searchquery.FieldTo:
		return "to_value"
	case searchquery.FieldCc:
		return "cc_value"
	case searchquery.FieldBcc:
		return "bcc_value"
	case searchquery.FieldParticipants:
		return "{sender to_value cc_value bcc_value}"
	case searchquery.FieldSubject:
		return "subject"
	case searchquery.FieldFilename:
		return "filenames"
	case searchquery.FieldMailbox:
		return "mailbox_names"
	}
	panic("searchquery: unknown text field " + string(field))
}

// positiveTextLeaves are the terms and phrases not under a NOT (an even number of them), in order.
func positiveTextLeaves(e searchquery.Expression, field searchquery.TextField, negated bool) []textLeaf {
	switch e.Kind {
	case searchquery.KindTerm:
		if negated {
			return nil
		}
		return []textLeaf{{value: e.Text, prefix: e.Prefix, field: field}}
	case searchquery.KindPhrase:
		if negated {
			return nil
		}
		return []textLeaf{{value: e.Text, field: field}}
	case searchquery.KindField:
		return positiveTextLeaves(e.Children[0], e.Field, negated)
	case searchquery.KindAll, searchquery.KindAny:
		var leaves []textLeaf
		for _, child := range e.Children {
			leaves = append(leaves, positiveTextLeaves(child, field, negated)...)
		}
		return leaves
	case searchquery.KindNot:
		return positiveTextLeaves(e.Children[0], field, !negated)
	}
	return nil
}

func textLeafCount(e searchquery.Expression) int {
	switch e.Kind {
	case searchquery.KindTerm, searchquery.KindPhrase:
		return 1
	case searchquery.KindField, searchquery.KindNot, searchquery.KindAll, searchquery.KindAny:
		n := 0
		for _, child := range e.Children {
			n += textLeafCount(child)
		}
		return n
	}
	return 0
}

// requiresTextLeaf reports whether every document matching e matches a text leaf of e: the leaf is reached from the
// root through conjunctions only. Under OR another branch can match without it, and NOT is left out to stay simple.
func requiresTextLeaf(e searchquery.Expression) bool {
	switch e.Kind {
	case searchquery.KindTerm, searchquery.KindPhrase:
		return true
	case searchquery.KindField:
		return requiresTextLeaf(e.Children[0])
	case searchquery.KindAll:
		for _, child := range e.Children {
			if requiresTextLeaf(child) {
				return true
			}
		}
	case searchquery.KindAny:
		return len(e.Children) == 1 && requiresTextLeaf(e.Children[0])
	}
	return false
}

// containsPositiveTrashLocation reports an in:trash that isn't negated: only then does a search include Trash.
func containsPositiveTrashLocation(e searchquery.Expression, negated bool) bool {
	switch e.Kind {
	case searchquery.KindLocation:
		return e.Location == searchquery.LocationTrash && !negated
	case searchquery.KindField:
		return containsPositiveTrashLocation(e.Children[0], negated)
	case searchquery.KindAll, searchquery.KindAny:
		for _, child := range e.Children {
			if containsPositiveTrashLocation(child, negated) {
				return true
			}
		}
		return false
	case searchquery.KindNot:
		return containsPositiveTrashLocation(e.Children[0], !negated)
	}
	return false
}

// predicateCompiler turns an expression into a WHERE predicate over the document alias d. With one text leaf in the
// whole query (and it positive) the leaf reuses the materialized FTS candidates; otherwise each leaf is its own FTS
// lookup.
// searchInboxPredicate is in:inbox over the search documents: in the Inbox, less what the Inbox list leaves out
// (inboxRuleExclusion: an unreleased Skip Inbox or Move to Junk rule hold, a live Direct snooze on this device), so
// Inbox-scoped search finds what the Inbox shows.
const searchInboxPredicate = `d.is_inbox = 1
            AND ` + searchInboxExclusions

// searchInboxExclusions is what the Inbox list leaves out of the Inbox, over the document alias d: an unreleased Skip
// Inbox or Move to Junk rule hold, a live Direct snooze. in:inbox and an Inbox mailbox scope (the Inbox chip) share it.
const searchInboxExclusions = `NOT EXISTS (
                SELECT 1 FROM mail_rule_message_actions ra
                WHERE ra.message_id = d.message_id AND ra.action IN ('skipInbox', 'moveToJunk') AND ra.released_at IS NULL
            )
            AND NOT EXISTS (SELECT 1 FROM core_direct_snoozed_messages dsm WHERE dsm.message_id = d.message_id)`

type predicateCompiler struct {
	reusesSingleFTSCandidateSet bool
	args                        []any
}

func (p *predicateCompiler) compile(e searchquery.Expression, field searchquery.TextField) string {
	switch e.Kind {
	case searchquery.KindMatchAll:
		return "1"
	case searchquery.KindTerm:
		return p.textPredicate(textLeaf{value: e.Text, prefix: e.Prefix, field: field})
	case searchquery.KindPhrase:
		return p.textPredicate(textLeaf{value: e.Text, field: field})
	case searchquery.KindField:
		return p.compile(e.Children[0], e.Field)
	case searchquery.KindContent:
		if e.Content == searchquery.ContentAttachment {
			return "d.has_attachments = 1"
		}
		return "d.has_documents = 1"
	case searchquery.KindState:
		switch e.State {
		case searchquery.StateUnread:
			return "d.is_seen = 0"
		case searchquery.StateRead:
			return "d.is_seen = 1"
		case searchquery.StateFlagged:
			return "d.is_flagged = 1"
		default:
			return "d.is_delegated = 1"
		}
	case searchquery.KindLocation:
		switch e.Location {
		case searchquery.LocationInbox:
			return searchInboxPredicate
		case searchquery.LocationSent:
			return "d.is_sent = 1"
		default:
			return "d.is_trash = 1"
		}
	case searchquery.KindDate:
		var predicates []string
		if lower := e.Interval.Lower; lower != nil {
			predicates = append(predicates, "(d.sort_date >= ?)")
			p.args = append(p.args, secondsSince1970(*lower))
		}
		if upper := e.Interval.Upper; upper != nil {
			predicates = append(predicates, "(d.sort_date < ?)")
			p.args = append(p.args, secondsSince1970(*upper))
		}
		if len(predicates) == 0 {
			return "1"
		}
		return strings.Join(predicates, " AND ")
	case searchquery.KindAll:
		return p.combine(e.Children, "AND", field, "1")
	case searchquery.KindAny:
		return p.combine(e.Children, "OR", field, "0")
	case searchquery.KindNot:
		return "NOT (" + p.compile(e.Children[0], field) + ")"
	}
	panic(fmt.Sprintf("searchquery: unknown expression kind %d", e.Kind))
}

func (p *predicateCompiler) combine(children []searchquery.Expression, separator string, field searchquery.TextField,
	empty string) string {
	if len(children) == 0 {
		return empty
	}
	parts := make([]string, len(children))
	for i, child := range children {
		parts[i] = "(" + p.compile(child, field) + ")"
	}
	return strings.Join(parts, " "+separator+" ")
}

func (p *predicateCompiler) textPredicate(leaf textLeaf) string {
	if p.reusesSingleFTSCandidateSet {
		return "fts_score.rowid IS NOT NULL"
	}
	p.args = append(p.args, leaf.ftsExpression())
	return "d.rowid IN (SELECT rowid FROM mail_search_fts WHERE mail_search_fts MATCH ?)"
}

// searchMembershipPredicate is SQLiteMailSearchQueryCompiler.membershipPredicate: whether document d matches parsed,
// on its own (each text leaf its own FTS lookup), deleted documents never. Inbox splits evaluate it per message
// (P5-T1).
func searchMembershipPredicate(parsed searchquery.ParsedQuery) (string, []any) {
	p := predicateCompiler{}
	predicate := p.compile(parsed.Expression, "")
	return liveRow("d") + " AND (" + predicate + ")", p.args
}

// exactTierSQL is the exact-match tier of a document for the positive text leaves: 3 when a subject equals a leaf
// (case-insensitively, ASCII), 2 for a sender or recipient field, 1 for filenames or mailbox names, else 0.
func exactTierSQL(leaves []textLeaf) (string, []any) {
	type condition struct {
		sql   string
		value string
	}
	tiers := make([][]condition, 4)
	sender := "(lower(d.sender_email) = lower(?) OR lower(COALESCE(d.sender_display_name, '')) = lower(?))"
	for _, leaf := range leaves {
		switch leaf.field {
		case searchquery.FieldSubject:
			tiers[3] = append(tiers[3], condition{"lower(d.subject) = lower(?)", leaf.value})
		case searchquery.FieldFrom:
			tiers[2] = append(tiers[2], condition{sender, leaf.value})
		case searchquery.FieldTo:
			tiers[2] = append(tiers[2], condition{"lower(d.to_value) = lower(?)", leaf.value})
		case searchquery.FieldCc:
			tiers[2] = append(tiers[2], condition{"lower(d.cc_value) = lower(?)", leaf.value})
		case searchquery.FieldBcc:
			tiers[2] = append(tiers[2], condition{"lower(d.bcc_value) = lower(?)", leaf.value})
		case searchquery.FieldParticipants:
			tiers[2] = append(tiers[2], condition{"(lower(d.sender_email) = lower(?) OR lower(COALESCE(d.sender_display_name, '')) = lower(?) OR lower(d.to_value) = lower(?) OR lower(d.cc_value) = lower(?) OR lower(d.bcc_value) = lower(?))", leaf.value})
		case searchquery.FieldFilename:
			tiers[1] = append(tiers[1], condition{"lower(d.filenames) = lower(?)", leaf.value})
		case searchquery.FieldMailbox:
			tiers[1] = append(tiers[1], condition{"lower(d.mailbox_names) = lower(?)", leaf.value})
		case "":
			tiers[3] = append(tiers[3], condition{"lower(d.subject) = lower(?)", leaf.value})
			tiers[2] = append(tiers[2], condition{sender, leaf.value})
			tiers[1] = append(tiers[1], condition{"lower(d.filenames) = lower(?)", leaf.value})
		}
	}
	var cases []string
	var args []any
	for tier := 3; tier >= 1; tier-- {
		if len(tiers[tier]) == 0 {
			continue
		}
		sqls := make([]string, len(tiers[tier]))
		for i, c := range tiers[tier] {
			sqls[i] = c.sql
			for range strings.Count(c.sql, "?") {
				args = append(args, c.value)
			}
		}
		cases = append(cases, fmt.Sprintf("WHEN %s THEN %d", strings.Join(sqls, " OR "), tier))
	}
	if len(cases) == 0 {
		return "0", nil
	}
	return "CASE " + strings.Join(cases, " ") + " ELSE 0 END", args
}

// keysetClause is the WHERE after the cursor's boundary, in the mode's order.
func keysetClause(cursor *cursorBoundary, mode SearchMode) (string, []any) {
	if cursor == nil {
		return "", nil
	}
	tier := int64(cursor.exactTier)
	prefix := []any{
		tier,
		tier, cursor.rankScore,
		tier, cursor.rankScore, cursor.sortDate,
	}
	if mode == SearchMessages {
		return `WHERE
                    exact_tier < ?
                    OR (exact_tier = ? AND rank_score < ?)
                    OR (exact_tier = ? AND rank_score = ? AND sort_date < ?)
                    OR (exact_tier = ? AND rank_score = ? AND sort_date = ? AND message_id > ?)`,
			append(prefix, tier, cursor.rankScore, cursor.sortDate, cursor.stableID)
	}
	return `WHERE
                    exact_tier < ?
                    OR (exact_tier = ? AND rank_score < ?)
                    OR (exact_tier = ? AND rank_score = ? AND sort_date < ?)
                    OR (exact_tier = ? AND rank_score = ? AND sort_date = ? AND conversation_activity < ?)
                    OR (exact_tier = ? AND rank_score = ? AND sort_date = ? AND conversation_activity = ? AND conversation_id > ?)`,
		append(prefix,
			tier, cursor.rankScore, cursor.sortDate, cursor.activityDate,
			tier, cursor.rankScore, cursor.sortDate, cursor.activityDate, cursor.conversationID)
}

// The stable identities (MailSearchStableIdentity): a threadless message is its own conversation.
const (
	stableThreadPrefix  = "thread|"
	stableMessagePrefix = "message|"
)

func conversationIdentitySQL(alias string) string {
	return `CASE
            WHEN NULLIF(` + alias + `.thread_id, '') IS NULL
            THEN ` + stableMessageIdentitySQL(alias) + `
            ELSE '` + stableThreadPrefix + `' || hex(CAST(` + alias + `.account_id AS BLOB))
                 || '|' || hex(CAST(` + alias + `.thread_id AS BLOB))
        END`
}

func stableMessageIdentitySQL(alias string) string {
	return `'` + stableMessagePrefix + `' || hex(CAST(` + alias + `.account_id AS BLOB))
        || '|' || hex(CAST(` + alias + `.message_id AS BLOB))`
}

// stableMessageIdentity is MailSearchStableIdentity.message: "message|" and the account and message IDs' UTF-8 bytes
// in upper-case hex.
func stableMessageIdentity(accountID, messageID string) string {
	return stableMessagePrefix + strings.ToUpper(hexString(accountID)) + "|" + strings.ToUpper(hexString(messageID))
}

func hexString(value string) string { return fmt.Sprintf("%x", value) }

// searchFingerprintInput is what a cursor's query fingerprint digests: the canonical query, the mode, the scope and
// the page size, each length-prefixed.
func searchFingerprintInput(parsed searchquery.ParsedQuery, mode SearchMode, scope SearchScope, limit int) string {
	return strings.Join([]string{
		fmt.Sprintf("query:%d:%s", len(parsed.CanonicalQuery), parsed.CanonicalQuery),
		"mode:" + string(mode),
		"accounts:" + lengthPrefixed(scope.AccountIDs),
		"mailboxes:" + lengthPrefixed(scope.MailboxIDs),
		fmt.Sprintf("limit:%d", limit),
	}, "|")
}

// scopePredicates are the scope's account and mailbox predicates over the document alias d. A scoped mailbox in
// inboxIDs (an account's Inbox: scopeInboxIDs) is its membership less searchInboxExclusions, so the Inbox chip finds
// what the Inbox list shows, as in:inbox does; any other mailbox is its membership alone.
func scopePredicates(scope SearchScope, inboxIDs map[string]bool) ([]string, []any) {
	const alias = "d"
	var predicates []string
	var args []any
	if len(scope.AccountIDs) > 0 {
		predicates = append(predicates, alias+".account_id IN ("+placeholders(len(scope.AccountIDs))+")")
		for _, id := range scope.AccountIDs {
			args = append(args, id)
		}
	}
	if len(scope.MailboxIDs) > 0 {
		parts := make([]string, len(scope.MailboxIDs))
		for i, id := range scope.MailboxIDs {
			parts[i] = "instr(' ' || " + alias + ".mailbox_ids || ' ', ' ' || ? || ' ') > 0"
			if inboxIDs[id] {
				parts[i] = "(" + parts[i] + "\n            AND " + searchInboxExclusions + ")"
			}
			args = append(args, id)
		}
		predicates = append(predicates, "("+strings.Join(parts, " OR ")+")")
	}
	return predicates, args
}

// compileSearch is SQLiteMailSearchQueryCompiler.compile: the page's statement (limit + 1 rows, so a next page is
// known) with snippets marked by markers, ranked at anchor (the first page's now, seconds since 1970).
func compileSearch(parsed searchquery.ParsedQuery, scope SearchScope, inboxIDs map[string]bool, mode SearchMode,
	limit int, cursor *cursorBoundary, markers *snippetMarkers, anchor float64) compiledSearch {
	positive := positiveTextLeaves(parsed.Expression, "", false)
	reuses := len(positive) == 1 && textLeafCount(parsed.Expression) == 1
	predicates := predicateCompiler{reusesSingleFTSCandidateSet: reuses}
	expressionPredicate := predicates.compile(parsed.Expression, "")
	base := []string{liveRow("d")}
	if !containsPositiveTrashLocation(parsed.Expression, false) {
		base = append(base, "d.is_trash = 0")
	}
	scopeSQL, scopeArgs := scopePredicates(scope, inboxIDs)
	base = append(base, scopeSQL...)
	base = append(base, expressionPredicate)

	ftsParts := make([]string, len(positive))
	for i, leaf := range positive {
		ftsParts[i] = leaf.ftsExpression()
	}
	ftsQuery := strings.Join(ftsParts, " OR ")
	hasFTS := len(positive) > 0
	exactSQL, exactArgs := exactTierSQL(positive)
	rankSQL := rankScoreSQL()

	// Ranking in two phases (ST-2). A common word or a prefix matches a large part of the mailbox, and every match
	// went through the ranking's sort (and, for conversations, its window) as a whole row: sender, recipients,
	// subject, preview. The ranking now carries only what it orders and groups by; the page's rows are read
	// afterwards, for the winners alone. Same rows, same order, same columns in the same positions.
	selected := `d.message_id, d.thread_id, d.account_id, d.sent_at, d.sort_date,
            d.sender_email, d.sender_display_name, d.to_value, d.cc_value, d.bcc_value,
            d.subject, d.preview, d.mailbox_ids, d.is_seen, d.is_flagged, d.is_delegated,
            d.has_attachments, d.has_documents`
	var ftsScoreCTE, ftsScoreJoin, lexicalSQL, bestLexicalSQL string
	var lexicalArgs, bestArgs []any
	nearSQL, nearJoin := "0.0", ""
	if hasFTS {
		weights := make([]string, len(searchBM25Weights))
		for i, w := range searchBM25Weights {
			weights[i] = fmt.Sprintf("%.1f", w)
		}
		ftsScoreCTE = `fts_scores AS MATERIALIZED (
                    SELECT
                        rowid,
                        -bm25(mail_search_fts, ` + strings.Join(weights, ", ") + `) AS raw_lexical_score
                    FROM mail_search_fts
                    WHERE mail_search_fts MATCH ?
                ),`
		// The scores drive the statement when every result must match the one text leaf: SQLite never turns a LEFT
		// JOIN into an inner one here, so it scanned every search document and probed the scores for each (ST-1).
		// The rows are the same either way: the leaf's predicate already drops documents without a score.
		if reuses && requiresTextLeaf(parsed.Expression) {
			ftsScoreJoin = "JOIN fts_scores AS fts_score ON fts_score.rowid = d.rowid"
		} else {
			ftsScoreJoin = "LEFT JOIN fts_scores AS fts_score ON fts_score.rowid = d.rowid"
		}
		lexicalSQL = "COALESCE(fts_score.raw_lexical_score, 0.0)"
		bestLexicalSQL = "MAX(raw_lexical_score) OVER ()"
		if cursor != nil {
			bestLexicalSQL = "?"
			bestArgs = []any{cursor.bestLexical}
		}
		lexicalArgs = append(lexicalArgs, ftsQuery)
		if near := proximityQuery(positive); near != "" {
			ftsScoreCTE += `
                near_matches AS MATERIALIZED (
                    SELECT rowid FROM mail_search_fts WHERE mail_search_fts MATCH ?
                ),`
			lexicalArgs = append(lexicalArgs, near)
			nearJoin = "LEFT JOIN near_matches AS near_match ON near_match.rowid = d.rowid"
			nearSQL = "CASE WHEN near_match.rowid IS NULL THEN 0.0 ELSE 1.0 END"
		}
	} else {
		lexicalSQL = "0.0"
		bestLexicalSQL = "0.0"
	}

	cursorSQL, cursorArgs := keysetClause(cursor, mode)
	var markedSnippetSQL, markedSubjectSQL, collisionSQL string
	var snippetArgs, subjectArgs, collisionArgs []any
	if hasFTS {
		// The context line under a hit. When the subject matched, the best column would be the subject itself and
		// the row would repeat it, so the body's snippet is used: its matches marked, or its opening words when only
		// the subject matched. Columns are mail_search_fts's: 4 is subject, 9 body_text.
		markedSnippetSQL = `COALESCE((
                    SELECT CASE
                        WHEN instr(snippet(mail_search_fts, 4, ?, ?, '', 64), ?) > 0
                        THEN COALESCE(
                            NULLIF(snippet(mail_search_fts, 9, ?, ?, ' … ', 24), ''),
                            snippet(mail_search_fts, -1, ?, ?, ' … ', 24)
                        )
                        ELSE snippet(mail_search_fts, -1, ?, ?, ' … ', 24)
                    END
                    FROM mail_search_fts
                    WHERE mail_search_fts.rowid = w.rowid AND mail_search_fts MATCH ?
                ), substr(w.preview, 1, 320))`
		snippetArgs = []any{markers.start, markers.end, markers.start, markers.start, markers.end,
			markers.start, markers.end, markers.start, markers.end, ftsQuery}
		// The whole subject with its matches marked, so the row can mark them in place.
		markedSubjectSQL = `(
                    SELECT snippet(mail_search_fts, 4, ?, ?, '', 64)
                    FROM mail_search_fts
                    WHERE mail_search_fts.rowid = w.rowid AND mail_search_fts MATCH ?
                )`
		subjectArgs = []any{markers.start, markers.end, ftsQuery}
		columns := []string{"sender", "to_value", "cc_value", "bcc_value", "subject", "filenames", "labels",
			"mailbox_names", "identifiers", "body_text"}
		collisions := make([]string, 0, 2*len(columns))
		for _, column := range columns {
			collisions = append(collisions, "instr(source."+column+", ?) > 0", "instr(source."+column+", ?) > 0")
			collisionArgs = append(collisionArgs, markers.start, markers.end)
		}
		collisionSQL = `EXISTS (
                    SELECT 1
                    FROM mail_search_documents source
                    WHERE source.rowid = w.rowid
                      AND (` + strings.Join(collisions, " OR ") + `)
                )`
	} else {
		markedSnippetSQL = "substr(w.preview, 1, 320)"
		markedSubjectSQL = "NULL"
		collisionSQL = "0"
	}

	where := make([]string, len(base))
	for i, predicate := range base {
		where[i] = "(" + predicate + ")"
	}
	whereSQL := strings.Join(where, " AND ")
	var sql string
	switch mode {
	case SearchMessages:
		sql = `WITH ` + ftsScoreCTE + ` scored AS (
                    SELECT
                        d.rowid,
                        d.message_id,
                        d.sort_date,
                        ` + exactSQL + ` AS exact_tier,
                        ` + lexicalSQL + ` AS raw_lexical_score,
                        ` + nearSQL + ` AS is_near
                    FROM mail_search_documents d
                    ` + ftsScoreJoin + `
                    ` + nearJoin + `
                    WHERE ` + whereSQL + `
                ), normalized AS (
                    SELECT scored.*, ` + bestLexicalSQL + ` AS best_raw_lexical_score
                    FROM scored
                ), ranked AS (
                    SELECT
                        normalized.*,
                        ` + rankSQL + ` AS rank_score
                    FROM normalized
                ), picked AS MATERIALIZED (
                    SELECT * FROM ranked
                    ` + cursorSQL + `
                    ORDER BY exact_tier DESC, rank_score DESC, sort_date DESC, message_id ASC
                    LIMIT ?
                ), winners AS (
                    SELECT
                        d.rowid,
                        ` + selected + `,
                        picked.exact_tier,
                        picked.raw_lexical_score,
                        picked.best_raw_lexical_score,
                        picked.rank_score
                    FROM picked
                    CROSS JOIN mail_search_documents d ON d.rowid = picked.rowid
                )
                SELECT
                    w.*,
                    ` + markedSnippetSQL + ` AS marked_snippet,
                    ` + markedSubjectSQL + ` AS marked_subject,
                    ` + collisionSQL + ` AS source_contains_snippet_markers
                FROM winners w
                ORDER BY w.exact_tier DESC, w.rank_score DESC, w.sort_date DESC, w.message_id ASC`
	default:
		conversationID := conversationIdentitySQL("d")
		messageStableID := stableMessageIdentitySQL("d")
		sql = `WITH ` + ftsScoreCTE + ` scored AS (
                    SELECT
                        d.rowid,
                        d.account_id,
                        d.thread_id,
                        d.sort_date,
                        ` + conversationID + ` AS conversation_id,
                        ` + messageStableID + ` AS message_stable_id,
                        ` + exactSQL + ` AS exact_tier,
                        ` + lexicalSQL + ` AS raw_lexical_score,
                        ` + nearSQL + ` AS is_near
                    FROM mail_search_documents d
                    ` + ftsScoreJoin + `
                    ` + nearJoin + `
                    WHERE ` + whereSQL + `
                ), normalized AS (
                    SELECT scored.*, ` + bestLexicalSQL + ` AS best_raw_lexical_score
                    FROM scored
                ), ranked_candidates AS (
                    SELECT
                        normalized.*,
                        ` + rankSQL + ` AS rank_score
                    FROM normalized
                ), grouped_candidates AS (
                    SELECT
                        ranked_candidates.*,
                        ROW_NUMBER() OVER (
                            PARTITION BY account_id, conversation_id
                            ORDER BY exact_tier DESC, rank_score DESC, sort_date DESC, message_stable_id ASC
                        ) AS match_position,
                        COUNT(*) OVER (
                            PARTITION BY account_id, conversation_id
                        ) AS matching_message_count
                    FROM ranked_candidates
                ), winning_conversations AS (
                    SELECT
                        grouped_candidates.*,
                        CASE
                            WHEN NULLIF(grouped_candidates.thread_id, '') IS NULL
                            THEN grouped_candidates.sort_date
                            ELSE COALESCE((
                                SELECT MAX(activity.sort_date)
                                FROM mail_search_documents activity
                                WHERE activity.account_id = grouped_candidates.account_id
                                  AND activity.thread_id = grouped_candidates.thread_id
                                  AND ` + liveRow("activity") + `
                            ), grouped_candidates.sort_date)
                        END AS conversation_activity
                    FROM grouped_candidates
                    WHERE match_position = 1
                ), picked AS MATERIALIZED (
                    SELECT * FROM winning_conversations
                    ` + cursorSQL + `
                    ORDER BY exact_tier DESC, rank_score DESC, sort_date DESC, conversation_activity DESC,
                             conversation_id ASC
                    LIMIT ?
                ), winners AS (
                    SELECT
                        d.rowid,
                        ` + selected + `,
                        picked.conversation_id,
                        picked.message_stable_id AS stable_id,
                        picked.message_stable_id,
                        picked.exact_tier,
                        picked.raw_lexical_score,
                        picked.best_raw_lexical_score,
                        picked.rank_score,
                        picked.match_position,
                        picked.matching_message_count,
                        picked.conversation_activity
                    FROM picked
                    CROSS JOIN mail_search_documents d ON d.rowid = picked.rowid
                )
                SELECT
                    w.*,
                    ` + markedSnippetSQL + ` AS marked_snippet,
                    ` + markedSubjectSQL + ` AS marked_subject,
                    ` + collisionSQL + ` AS source_contains_snippet_markers
                FROM winners w
                ORDER BY w.exact_tier DESC, w.rank_score DESC, w.sort_date DESC, w.conversation_activity DESC,
                         w.conversation_id ASC`
	}
	args := make([]any, 0, 32)
	args = append(args, lexicalArgs...)
	args = append(args, exactArgs...)
	args = append(args, scopeArgs...)
	args = append(args, predicates.args...)
	args = append(args, bestArgs...)
	args = append(args, anchor)
	args = append(args, cursorArgs...)
	args = append(args, int64(limit+1))
	args = append(args, snippetArgs...)
	args = append(args, subjectArgs...)
	args = append(args, collisionArgs...)
	return compiledSearch{sql: sql, args: args, ftsQuery: ftsQuery, hasFTS: hasFTS}
}

// scopeInboxIDs are the scope's mailbox IDs that name an account's Inbox (special use \Inbox or path INBOX, either
// case-insensitive), read once per query; nil when the scope names no mailbox.
func scopeInboxIDs(ctx context.Context, q searchQuerier, scope SearchScope) (map[string]bool, error) {
	if len(scope.MailboxIDs) == 0 {
		return nil, nil
	}
	args := make([]any, len(scope.MailboxIDs))
	for i, id := range scope.MailboxIDs {
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `SELECT id FROM mailboxes
        WHERE id IN (`+placeholders(len(scope.MailboxIDs))+`)
          AND (special_use = '\Inbox' COLLATE NOCASE OR path = 'INBOX' COLLATE NOCASE)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	inboxIDs := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		inboxIDs[id] = true
	}
	return inboxIDs, rows.Err()
}
