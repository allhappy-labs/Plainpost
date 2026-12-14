package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
	"github.com/allhappy-labs/plainpost/services/core/policy/searchrank"
)

// The Node's search query: the apps' search grammar (core/policy/searchquery, the parser the device runs) compiled
// for the Node's weighted index, as core/store/sqlite compiles it for the device's.
//
//   - A word is a prefix, an ASCII word its plural's stem (searchrank.Stem), with its Latin diacritics folded
//     (searchrank.Fold, as the documents are). Its lexemes are the ones PostgreSQL's 'simple' parser finds in it
//     (ts_debug), so it matches what to_tsvector stored: an address, a URL, a hyphenated word.
//   - A field searches its weight classes (searchrank.FieldClasses): from: the sender's, to:, cc:, bcc: and filename:
//     the recipients' and attachment names', subject: the subject's. A quoted phrase is its words in sequence.
//   - AND, OR and NOT are the predicate's; dates are received_at's, in UTC (the Node doesn't know the device's zone,
//     so a day's bound can be an hour or two off); has:attachment and has:document read the attachments,
//     is:unread, is:read and is:flagged the memberships' flags.
//   - mailbox:, in: and is:delegated aren't the Node's to answer: such a query finds nothing on the Node
//     (errNodeSearchUnsupported), never mail the clause would have left out. The device's own index answers it.
//
// The rank adds the device's exact tiers: a subject equal to a word or phrase (3), then a sender or recipient (2),
// then an attachment name (1).

// errNodeSearchUnsupported is a query the Node can't answer exactly.
var errNodeSearchUnsupported = errors.New("node search: the query has a clause the Node doesn't evaluate")

// maxTSQueryLexemeBytes is the longest word a tsquery holds.
const maxTSQueryLexemeBytes = 2047

type searchQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// compiledNodeSearch is a query compiled over node_messages AS message. predicate and tier take args, numbered from
// the first placeholder compileNodeSearch was given; score and proximity are tsquery text, to be cast (::tsquery).
type compiledNodeSearch struct {
	predicate     string
	tier          string
	args          []any
	predicateArgs int    // args[:predicateArgs] are the predicate's, the rest the tier's
	score         string // the positive words and phrases, ORed: the text rank's query
	proximity     string // the plain words in sequence, "" for fewer than two
	hasText       bool   // a positive word or phrase with a lexeme: without one the Node searches nothing
}

type nodeSearchLeaf struct {
	text     string // as typed
	folded   string
	field    searchquery.TextField
	phrase   bool
	negated  bool
	lexemes  []string
	plain    []string // the lexemes of whole tokens, not of a hyphenated word's parts
	stemmed  []bool
	hasWords bool
}

// compileNodeSearch compiles query at now; first is the first placeholder number its args take.
func compileNodeSearch(ctx context.Context, q searchQuerier, query string, now time.Time, first int) (compiledNodeSearch, error) {
	if strings.TrimFunc(query, unicode.IsSpace) == "" || strings.TrimSpace(query) == "*" {
		return compiledNodeSearch{}, nil
	}
	parsed, err := searchquery.Parse(query, now, time.UTC)
	if err != nil {
		// Text the grammar refuses (a pasted URL reads as an unknown field: https:) is searched as one word, as the
		// Node searched every query before it read the grammar.
		parsed = searchquery.ParsedQuery{Expression: searchquery.Expression{Kind: searchquery.KindTerm, Text: query, Prefix: true}}
	}
	var leaves []*nodeSearchLeaf
	collectNodeSearchLeaves(parsed.Expression, "", false, &leaves)
	if err := tokenizeNodeSearchLeaves(ctx, q, leaves); err != nil {
		return compiledNodeSearch{}, err
	}
	c := nodeSearchCompiler{next: first, leaves: leaves}
	predicate, err := c.compile(parsed.Expression, "", false)
	if err != nil {
		return compiledNodeSearch{}, err
	}
	out := compiledNodeSearch{predicate: predicate}
	scorer := nodeSearchScorer{leaves: leaves}
	out.score = scorer.score(parsed.Expression)
	var sequence []string
	seen := map[string]bool{}
	for _, leaf := range leaves {
		if leaf.negated || !leaf.hasWords {
			continue
		}
		out.hasText = true
		if leaf.field == "" && !leaf.phrase {
			for _, lexeme := range leaf.plain {
				if word := tsqueryLexeme(lexeme) + ":*"; !seen[word] {
					seen[word] = true
					sequence = append(sequence, word)
				}
			}
		}
	}
	if len(sequence) >= 2 {
		out.proximity = strings.Join(sequence, " <-> ")
	}
	out.predicateArgs = len(c.args)
	out.tier = c.tier()
	out.args = c.args
	return out, nil
}

// collectNodeSearchLeaves gathers the words and phrases in order, each with its field and whether it sits under an
// odd number of NOTs.
func collectNodeSearchLeaves(e searchquery.Expression, field searchquery.TextField, negated bool, leaves *[]*nodeSearchLeaf) {
	switch e.Kind {
	case searchquery.KindTerm, searchquery.KindPhrase:
		*leaves = append(*leaves, &nodeSearchLeaf{text: e.Text, folded: searchrank.Fold(e.Text), field: field,
			phrase: e.Kind == searchquery.KindPhrase, negated: negated})
	case searchquery.KindField:
		collectNodeSearchLeaves(e.Children[0], e.Field, negated, leaves)
	case searchquery.KindAll, searchquery.KindAny:
		for _, child := range e.Children {
			collectNodeSearchLeaves(child, field, negated, leaves)
		}
	case searchquery.KindNot:
		collectNodeSearchLeaves(e.Children[0], field, !negated, leaves)
	}
}

// tokenizeNodeSearchLeaves finds each leaf's lexemes as to_tsvector('simple') finds a document's, in one statement.
func tokenizeNodeSearchLeaves(ctx context.Context, q searchQuerier, leaves []*nodeSearchLeaf) error {
	if len(leaves) == 0 {
		return nil
	}
	texts := make([]string, len(leaves))
	for i, leaf := range leaves {
		texts[i] = leaf.folded
	}
	rows, err := q.Query(ctx, `SELECT leaf.ord,token.alias,token.lexemes
		FROM unnest($1::text[]) WITH ORDINALITY AS leaf(text,ord),
		     LATERAL ts_debug('simple',leaf.text) WITH ORDINALITY AS token(alias,description,token,dictionaries,dictionary,lexemes,pos)
		ORDER BY leaf.ord,token.pos`, texts)
	if err != nil {
		return normalizeNodeError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var ord int64
		var alias string
		var lexemes []string
		if err := rows.Scan(&ord, &alias, &lexemes); err != nil {
			return normalizeNodeError(err)
		}
		if ord < 1 || int(ord) > len(leaves) || len(lexemes) == 0 || lexemes[0] == "" || len(lexemes[0]) > maxTSQueryLexemeBytes {
			// A word longer than a tsquery holds isn't in the index either.
			continue
		}
		leaf := leaves[ord-1]
		lexeme := lexemes[0]
		stem := !leaf.phrase && alias == "asciiword"
		if stem {
			lexeme = searchrank.Stem(lexeme)
		}
		leaf.lexemes = append(leaf.lexemes, lexeme)
		leaf.stemmed = append(leaf.stemmed, stem)
		if !strings.HasSuffix(alias, "part") {
			leaf.plain = append(leaf.plain, lexeme)
		}
		leaf.hasWords = true
	}
	return normalizeNodeError(rows.Err())
}

// leafTerms are the leaf's lexemes as tsquery terms: prefixes for a word, restricted to its field's classes.
func leafTerms(leaf *nodeSearchLeaf) []string {
	classes := searchrank.FieldClasses(leaf.field)
	if classes == "ABCD" {
		classes = ""
	}
	terms := make([]string, len(leaf.lexemes))
	for i, lexeme := range leaf.lexemes {
		suffix := ":" + classes
		if !leaf.phrase {
			suffix = ":*" + classes
		}
		if suffix == ":" {
			suffix = ""
		}
		terms[i] = tsqueryLexeme(lexeme) + suffix
	}
	return terms
}

// leafQuery is the leaf as tsquery text: a word's lexemes all required, a phrase's in sequence, each restricted to the
// field's classes (so subject:"coffee shop" finds the words side by side in the subject, not anywhere). The lexemes are
// ts_debug's in position order, the sequence phraseto_tsquery builds ('wi-fi' <-> 'wi' <-> 'fi' for a hyphenated
// word), so a phrase matches what to_tsvector stored.
func leafQuery(leaf *nodeSearchLeaf) string {
	separator := " & "
	if leaf.phrase {
		separator = " <-> "
	}
	return strings.Join(leafTerms(leaf), separator)
}

// tsqueryLexeme quotes a finished lexeme for tsquery text: inside the quotes a quote or backslash doubles.
func tsqueryLexeme(lexeme string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(lexeme, `\`, `\\`), "'", "''") + "'"
}

type nodeSearchCompiler struct {
	next   int
	args   []any
	leaves []*nodeSearchLeaf
	leaf   int
}

func (c *nodeSearchCompiler) arg(value any) string {
	c.args = append(c.args, value)
	c.next++
	return fmt.Sprintf("$%d", c.next-1)
}

func (c *nodeSearchCompiler) compile(e searchquery.Expression, field searchquery.TextField, negated bool) (string, error) {
	switch e.Kind {
	case searchquery.KindMatchAll:
		return "TRUE", nil
	case searchquery.KindTerm, searchquery.KindPhrase:
		leaf := c.leaves[c.leaf]
		c.leaf++
		if searchrank.FieldClasses(field) == "" {
			return "", errNodeSearchUnsupported
		}
		if !leaf.hasWords {
			// A word with no lexeme (an emoji, punctuation alone) matches nothing, as its empty FTS5 phrase does on
			// the device: under OR it adds nothing, under NOT it leaves everything.
			return "FALSE", nil
		}
		return "message.search_document @@ " + c.arg(leafQuery(leaf)) + "::tsquery", nil
	case searchquery.KindField:
		return c.compile(e.Children[0], e.Field, negated)
	case searchquery.KindContent:
		if e.Content == searchquery.ContentAttachment {
			return "EXISTS (SELECT 1 FROM node_attachments AS attachment WHERE attachment.account_id=message.account_id AND attachment.message_id=message.id)", nil
		}
		mime := "lower(trim(split_part(attachment.mime,';',1)))"
		return "EXISTS (SELECT 1 FROM node_attachments AS attachment WHERE attachment.account_id=message.account_id AND attachment.message_id=message.id AND (" +
			mime + "=ANY(" + c.arg(searchrank.DocumentMIMETypes) + "::text[]) OR ((" + mime + "='' OR " + mime +
			" IN ('application/octet-stream','binary/octet-stream')) AND lower(substring(attachment.filename from '\\.([^.]*)$'))=ANY(" +
			c.arg(searchrank.DocumentExtensions) + "::text[]))))", nil
	case searchquery.KindState:
		var flag string
		switch e.State {
		case searchquery.StateUnread:
			flag = "NOT (COALESCE(membership.flags,'[]'::jsonb) ? 'seen')"
		case searchquery.StateRead:
			flag = "COALESCE(membership.flags,'[]'::jsonb) ? 'seen'"
		case searchquery.StateFlagged:
			flag = "COALESCE(membership.flags,'[]'::jsonb) ? 'flagged'"
		default:
			return "", errNodeSearchUnsupported
		}
		return "EXISTS (SELECT 1 FROM node_memberships AS membership WHERE membership.account_id=message.account_id AND membership.message_id=message.id AND " + flag + ")", nil
	case searchquery.KindLocation:
		return "", errNodeSearchUnsupported
	case searchquery.KindDate:
		var bounds []string
		if lower := e.Interval.Lower; lower != nil {
			bounds = append(bounds, "message.received_at>="+c.arg(lower.UTC())+"::timestamptz")
		}
		if upper := e.Interval.Upper; upper != nil {
			bounds = append(bounds, "message.received_at<"+c.arg(upper.UTC())+"::timestamptz")
		}
		if len(bounds) == 0 {
			return "TRUE", nil
		}
		return strings.Join(bounds, " AND "), nil
	case searchquery.KindAll, searchquery.KindAny:
		separator := " AND "
		if e.Kind == searchquery.KindAny {
			separator = " OR "
		}
		parts := make([]string, len(e.Children))
		for i, child := range e.Children {
			part, err := c.compile(child, field, negated)
			if err != nil {
				return "", err
			}
			parts[i] = "(" + part + ")"
		}
		return strings.Join(parts, separator), nil
	case searchquery.KindNot:
		part, err := c.compile(e.Children[0], field, !negated)
		if err != nil {
			return "", err
		}
		return "NOT (" + part + ")", nil
	}
	return "", errNodeSearchUnsupported
}

// tier is the device's exact tier of a message for the positive words and phrases (exactTierSQL): 3 for a subject
// equal to one, 2 for a sender or recipient, 1 for an attachment name; ASCII case folded.
func (c *nodeSearchCompiler) tier() string {
	addresses := func(column, value string) string {
		return "EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(message." + column +
			")='array' THEN message." + column + " ELSE '[]'::jsonb END) AS address WHERE lower(address->>'mailbox')=lower(" +
			value + ") OR lower(address->>'display_name')=lower(" + value + "))"
	}
	tiers := make([][]string, 4)
	for _, leaf := range c.leaves {
		if leaf.negated || !leaf.hasWords {
			continue
		}
		value := c.arg(leaf.text) + "::text"
		subject := "lower(message.subject)=lower(" + value + ")"
		sender := "(lower(message.sender)=lower(" + value + ") OR " + addresses("from_addresses", value) + ")"
		filename := "EXISTS (SELECT 1 FROM node_attachments AS attachment WHERE attachment.account_id=message.account_id AND attachment.message_id=message.id AND lower(attachment.filename)=lower(" + value + "))"
		switch leaf.field {
		case "":
			tiers[3] = append(tiers[3], subject)
			tiers[2] = append(tiers[2], sender)
			tiers[1] = append(tiers[1], filename)
		case searchquery.FieldSubject:
			tiers[3] = append(tiers[3], subject)
		case searchquery.FieldFrom:
			tiers[2] = append(tiers[2], sender)
		case searchquery.FieldTo:
			tiers[2] = append(tiers[2], addresses("to_addresses", value))
		case searchquery.FieldCc:
			tiers[2] = append(tiers[2], addresses("cc_addresses", value))
		case searchquery.FieldBcc:
			tiers[2] = append(tiers[2], addresses("bcc_addresses", value))
		case searchquery.FieldParticipants:
			tiers[2] = append(tiers[2], sender, addresses("to_addresses", value), addresses("cc_addresses", value),
				addresses("bcc_addresses", value))
		case searchquery.FieldFilename:
			tiers[1] = append(tiers[1], filename)
		}
	}
	var cases []string
	for tier := 3; tier >= 1; tier-- {
		if len(tiers[tier]) > 0 {
			cases = append(cases, fmt.Sprintf("WHEN %s THEN %d", strings.Join(tiers[tier], " OR "), tier))
		}
	}
	if len(cases) == 0 {
		return "0"
	}
	return "CASE " + strings.Join(cases, " ") + " ELSE 0 END"
}

// nodeSearchScorer builds the text rank's query from the expression's shape: its positive words and phrases, ANDed
// where the query ANDs them and ORed where it ORs, so cover density sees the words a message must hold together (an
// OR of every word would rank a mention of each, scattered, like the words side by side). What sits under a NOT
// takes no part.
type nodeSearchScorer struct {
	leaves []*nodeSearchLeaf
	leaf   int
}

func (s *nodeSearchScorer) score(e searchquery.Expression) string {
	return s.walk(e, false)
}

func (s *nodeSearchScorer) walk(e searchquery.Expression, negated bool) string {
	switch e.Kind {
	case searchquery.KindTerm, searchquery.KindPhrase:
		leaf := s.leaves[s.leaf]
		s.leaf++
		if negated || !leaf.hasWords {
			return ""
		}
		return "(" + leafQuery(leaf) + ")"
	case searchquery.KindField:
		return s.walk(e.Children[0], negated)
	case searchquery.KindNot:
		// What sits under one NOT takes no part; under two it's positive again.
		return s.walk(e.Children[0], !negated)
	case searchquery.KindAll, searchquery.KindAny:
		separator := " & "
		if e.Kind == searchquery.KindAny {
			separator = " | "
		}
		var parts []string
		for _, child := range e.Children {
			if part := s.walk(child, negated); part != "" {
				parts = append(parts, part)
			}
		}
		if len(parts) == 0 {
			return ""
		}
		return "(" + strings.Join(parts, separator) + ")"
	}
	return ""
}
