package sqlite

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"

	"golang.org/x/text/cases"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
)

// Search suggestions (P5-S1): the port of SQLiteMailSearchService.suggestions. For what's typed at the active range:
// recent searches, people (senders), field names and filter values (with mailbox names under mailbox:), at most 30
// in all, in that order.

// SuggestionRequest is MailSearchSuggestionRequest (normalised as its init does) plus the selected account.
type SuggestionRequest struct {
	Query             string
	Scope             SearchScope
	RecentQueries     []string
	ActiveRange       *searchquery.TextRange
	SelectedAccountID *string
}

// SuggestionKind is MailSearchSuggestionKind.
type SuggestionKind string

const (
	SuggestionRecent  SuggestionKind = "recent"
	SuggestionPeople  SuggestionKind = "people"
	SuggestionFields  SuggestionKind = "fields"
	SuggestionFilters SuggestionKind = "filters"
)

// SuggestionItem is MailSearchSuggestionItem.
type SuggestionItem struct {
	ID               string
	Title            string
	Detail           string
	Insertion        string
	ReplacementRange *searchquery.TextRange
}

// SuggestionSection is MailSearchSuggestionSection.
type SuggestionSection struct {
	Kind  SuggestionKind
	Items []SuggestionItem
}

const (
	suggestionLimit       = 30
	suggestionPeopleLimit = 10
	suggestionMailboxes   = 8
	recentQueryLimit      = 10
)

// searchFieldDescriptions are MailSearchFieldRegistry's descriptions, the field suggestions' detail. The names and
// aliases are searchquery.Fields(); TestSearchFieldDescriptionsCoverTheGrammar pins the two together.
var searchFieldDescriptions = map[string]string{
	"from":         "Sender matches the value.",
	"to":           "A To recipient matches.",
	"cc":           "A Cc recipient matches.",
	"bcc":          "A Bcc recipient matches.",
	"participants": "Sender or any recipient matches.",
	"subject":      "Search only the subject.",
	"filename":     "Search attachment filenames.",
	"has":          "Require the named content type.",
	"with":         "Readable alias for has.",
	"is":           "Filter by message state.",
	"in":           "Filter by canonical mailbox role.",
	"mailbox":      "Filter by local mailbox membership.",
	"since":        "On or after the boundary.",
	"after":        "Strict lower date boundary.",
	"before":       "Strict upper date boundary.",
	"on":           "Match one calendar day.",
	"date":         "Inclusive ISO date range.",
}

// filterValues are the values the filter suggestions offer, by field.
var filterValues = map[string][]string{
	"has":  {"attachment", "document"},
	"with": {"attachments", "documents"},
	"is":   {"unread", "read", "flagged", "delegated"},
	"in":   {"inbox", "sent", "trash"},
}

// NormalizedSuggestionRequest is MailSearchSuggestionRequest's init: recent queries trimmed, without blanks or
// case-insensitive repeats, at most ten; the active range checked against the query (nil when outside it) and
// widened to whole composed character sequences.
func NormalizedSuggestionRequest(r SuggestionRequest) SuggestionRequest {
	out := SuggestionRequest{Query: r.Query, Scope: normalizedScope(r.Scope), RecentQueries: []string{},
		SelectedAccountID: r.SelectedAccountID}
	for _, raw := range r.RecentQueries {
		query := strings.TrimFunc(raw, unicode.IsSpace)
		if query == "" {
			continue
		}
		repeated := false
		for _, kept := range out.RecentQueries {
			if caseInsensitiveEqual(kept, query) {
				repeated = true
				break
			}
		}
		if repeated {
			continue
		}
		out.RecentQueries = append(out.RecentQueries, query)
		if len(out.RecentQueries) == recentQueryLimit {
			break
		}
	}
	if r.ActiveRange != nil {
		length := utf16Length(r.Query)
		a := *r.ActiveRange
		if a.Location >= 0 && a.Length >= 0 && a.Location <= length && a.Length <= length-a.Location {
			composed := searchquery.ComposedRange(r.Query, a)
			out.ActiveRange = &composed
		}
	}
	return out
}

// caseInsensitiveEqual is caseInsensitiveCompare(_:) == .orderedSame: equal after full case folding.
func caseInsensitiveEqual(a, b string) bool {
	return foldCase(a) == foldCase(b)
}

// suggestionContext is the service's SuggestionContext: the range a suggestion replaces (the active range, else the
// text back from the end to a colon, parenthesis or whitespace), its text without quotes, and the field it sits in.
type suggestionContext struct {
	replacement searchquery.TextRange
	fragment    string
	activeField string // "" outside any field
}

func (c suggestionContext) acceptsPeople() bool {
	switch c.activeField {
	case "", "from", "to", "cc", "bcc", "participants":
		return true
	}
	return false
}

func newSuggestionContext(r SuggestionRequest) suggestionContext {
	units := utf16.Encode([]rune(r.Query))
	length := len(units)
	var replacement searchquery.TextRange
	if a := r.ActiveRange; a != nil && a.Location >= 0 && a.Length >= 0 && a.Location <= length &&
		a.Length <= length-a.Location {
		replacement = searchquery.ComposedRange(r.Query, *a)
	} else {
		start := length
		for start > 0 {
			unit := units[start-1]
			whitespace := !utf16.IsSurrogate(rune(unit)) && unicode.Is(unicode.White_Space, rune(unit))
			if unit == ':' || unit == '(' || unit == ')' || whitespace {
				break
			}
			start--
		}
		replacement = searchquery.TextRange{Location: start, Length: length - start}
	}
	fragment := string(utf16.Decode(units[replacement.Location : replacement.Location+replacement.Length]))
	fragment = strings.Trim(fragment, `"`)
	field := ""
	if context, ok := searchquery.SuggestionContextFor(r.Query, replacement); ok {
		field = context.CanonicalField
	}
	return suggestionContext{replacement: replacement, fragment: fragment, activeField: field}
}

// SearchSuggestions is SQLiteMailSearchService.suggestions. The request is normalised first (as the Swift model's
// init does); a selected account binds the scope and drops the recent searches, which carry no account.
func (d *DB) SearchSuggestions(ctx context.Context, request SuggestionRequest) ([]SuggestionSection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	request = NormalizedSuggestionRequest(request)
	scope, err := bindSelectedAccount(request.Scope, request.SelectedAccountID)
	if err != nil {
		return nil, err
	}
	request.Scope = scope
	if request.SelectedAccountID != nil {
		request.RecentQueries = []string{}
	}
	if err := validateSearchScope(scope); err != nil {
		return nil, err
	}
	context := newSuggestionContext(request)
	var people, mailboxes []SuggestionItem
	err = d.searchSnapshot(ctx, func(q searchQuerier) error {
		var err error
		if context.acceptsPeople() {
			if people, err = peopleSuggestions(ctx, q, request.Scope, context); err != nil {
				return err
			}
		}
		if context.activeField == "mailbox" {
			if mailboxes, err = mailboxSuggestions(ctx, q, request.Scope, context); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, searchFailure(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	proposed := []SuggestionSection{
		{Kind: SuggestionRecent, Items: recentSuggestions(request)},
		{Kind: SuggestionPeople, Items: people},
		{Kind: SuggestionFields, Items: fieldSuggestions(context)},
		{Kind: SuggestionFilters, Items: append(filterSuggestions(context), mailboxes...)},
	}
	remaining := suggestionLimit
	sections := []SuggestionSection{}
	for _, section := range proposed {
		if remaining <= 0 {
			break
		}
		items := section.Items
		if len(items) > remaining {
			items = items[:remaining]
		}
		if len(items) == 0 {
			continue
		}
		sections = append(sections, SuggestionSection{Kind: section.Kind, Items: items})
		remaining -= len(items)
	}
	return sections, nil
}

func recentSuggestions(r SuggestionRequest) []SuggestionItem {
	replacement := searchquery.TextRange{Location: 0, Length: utf16Length(r.Query)}
	items := make([]SuggestionItem, 0, len(r.RecentQueries))
	for _, query := range r.RecentQueries {
		rng := replacement
		items = append(items, SuggestionItem{
			ID:               fmt.Sprintf("recent:%d:%s", len(query), lowercased(query)),
			Title:            query,
			Detail:           "Recent search",
			Insertion:        query,
			ReplacementRange: &rng,
		})
	}
	return items
}

func peopleSuggestions(ctx context.Context, q searchQuerier, scope SearchScope, c suggestionContext) ([]SuggestionItem, error) {
	predicates := []string{liveRow("d"), "d.is_trash = 0", "d.sender_email <> ''"}
	var args []any
	if fragment := strings.TrimFunc(c.fragment, unicode.IsSpace); fragment != "" {
		pattern := escapedLikePrefix(lowercased(fragment))
		predicates = append(predicates,
			`(lower(COALESCE(d.sender_display_name, '')) LIKE ? ESCAPE '\' OR lower(d.sender_email) LIKE ? ESCAPE '\')`)
		args = append(args, pattern, pattern)
	}
	inboxIDs, err := scopeInboxIDs(ctx, q, scope)
	if err != nil {
		return nil, err
	}
	scopeSQL, scopeArgs := scopePredicates(scope, inboxIDs)
	predicates = append(predicates, scopeSQL...)
	args = append(args, scopeArgs...)
	wrapped := make([]string, len(predicates))
	for i, p := range predicates {
		wrapped[i] = "(" + p + ")"
	}
	rows, err := q.QueryContext(ctx, `SELECT
                    lower(d.sender_email) AS folded_email,
                    d.sender_email,
                    MAX(NULLIF(d.sender_display_name, '')) AS sender_display_name,
                    MAX(d.sort_date) AS latest_activity
                FROM mail_search_documents d
                WHERE `+strings.Join(wrapped, " AND ")+`
                GROUP BY lower(d.sender_email)
                ORDER BY latest_activity DESC, folded_email ASC
                LIMIT 10`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []SuggestionItem{}
	for rows.Next() {
		var folded, email string
		var name *string
		var latest any
		if err := rows.Scan(&folded, &email, &name, &latest); err != nil {
			return nil, err
		}
		title, detail := email, "Sender"
		if name != nil {
			title, detail = *name, email
		}
		insertion := quotedIfNeeded(email)
		if c.activeField == "" {
			insertion = "participants:" + insertion
		}
		rng := c.replacement
		items = append(items, SuggestionItem{ID: "person:" + lowercased(email), Title: title, Detail: detail,
			Insertion: insertion, ReplacementRange: &rng})
	}
	return items, rows.Err()
}

func fieldSuggestions(c suggestionContext) []SuggestionItem {
	if c.activeField != "" {
		return nil
	}
	folded := lowercased(c.fragment)
	var items []SuggestionItem
	for _, field := range searchquery.Fields() {
		matches := folded == "" || strings.HasPrefix(field.Name, folded)
		for _, alias := range field.Aliases {
			matches = matches || strings.HasPrefix(alias, folded)
		}
		if !matches {
			continue
		}
		rng := c.replacement
		items = append(items, SuggestionItem{ID: "field:" + field.Name, Title: field.Name,
			Detail: searchFieldDescriptions[field.Name], Insertion: field.Name + ":", ReplacementRange: &rng})
	}
	return items
}

func filterSuggestions(c suggestionContext) []SuggestionItem {
	var fields []string
	switch {
	case c.activeField != "":
		if _, ok := filterValues[c.activeField]; !ok {
			return nil
		}
		fields = []string{c.activeField}
	default:
		for _, field := range searchquery.Fields() {
			if _, ok := filterValues[field.Name]; ok {
				fields = append(fields, field.Name)
			}
		}
	}
	folded := lowercased(c.fragment)
	var items []SuggestionItem
	for _, field := range fields {
		for _, value := range filterValues[field] {
			complete := field + ":" + value
			var matches bool
			if c.activeField == "" {
				matches = folded == "" || localizedCaseInsensitiveContains(complete, folded)
			} else {
				matches = folded == "" || strings.HasPrefix(value, folded)
			}
			if !matches {
				continue
			}
			insertion := complete
			if c.activeField != "" {
				insertion = value
			}
			rng := c.replacement
			items = append(items, SuggestionItem{ID: "filter:" + complete, Title: complete,
				Detail: searchFieldDescriptions[field], Insertion: insertion, ReplacementRange: &rng})
		}
	}
	return items
}

func mailboxSuggestions(ctx context.Context, q searchQuerier, scope SearchScope, c suggestionContext) ([]SuggestionItem, error) {
	var predicates []string
	var args []any
	if fragment := strings.TrimFunc(c.fragment, unicode.IsSpace); fragment != "" {
		predicates = append(predicates, `lower(name) LIKE ? ESCAPE '\'`)
		args = append(args, escapedLikePrefix(lowercased(fragment)))
	}
	if len(scope.AccountIDs) > 0 {
		predicates = append(predicates, "account_id IN ("+placeholders(len(scope.AccountIDs))+")")
		for _, id := range scope.AccountIDs {
			args = append(args, id)
		}
	}
	if len(scope.MailboxIDs) > 0 {
		predicates = append(predicates, "id IN ("+placeholders(len(scope.MailboxIDs))+")")
		for _, id := range scope.MailboxIDs {
			args = append(args, id)
		}
	}
	where := ""
	if len(predicates) > 0 {
		wrapped := make([]string, len(predicates))
		for i, p := range predicates {
			wrapped[i] = "(" + p + ")"
		}
		where = "WHERE " + strings.Join(wrapped, " AND ")
	}
	rows, err := q.QueryContext(ctx, `SELECT id, name FROM mailboxes
                `+where+`
                ORDER BY lower(name), id
                LIMIT 8`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []SuggestionItem
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		rng := c.replacement
		items = append(items, SuggestionItem{ID: "mailbox:" + id, Title: name, Detail: "Mailbox",
			Insertion: quotedIfNeeded(name), ReplacementRange: &rng})
	}
	return items, rows.Err()
}

// escapedLikePrefix is a LIKE pattern matching value as a prefix (\ escapes \, % and _).
func escapedLikePrefix(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(value) + "%"
}

// quotedIfNeeded quotes a value that is empty or holds whitespace, a colon or a quote, escaping \ and ".
func quotedIfNeeded(value string) string {
	needs := value == ""
	for _, c := range graphemes(value) {
		if r := []rune(c)[0]; unicode.Is(unicode.White_Space, r) || c == ":" || c == `"` {
			needs = true
			break
		}
	}
	if !needs {
		return value
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

// localizedCaseInsensitiveOrder is Foundation's localizedCaseInsensitiveCompare as a sort function: the locale's
// collation (CLDR's order for English) ignoring case. A Collator isn't safe for concurrent use, so each sort makes
// its own.
func localizedCaseInsensitiveOrder() func(a, b string) int {
	c := collate.New(language.English, collate.IgnoreCase)
	return c.CompareString
}

// foldCase is full Unicode case folding (Foundation's case-insensitive comparisons).
func foldCase(value string) string { return cases.Fold().String(value) }

// localizedCaseInsensitiveContains is Foundation's localizedCaseInsensitiveContains for the fragments the filter
// suggestions see: a case-insensitive substring test.
func localizedCaseInsensitiveContains(text, fragment string) bool {
	return strings.Contains(foldCase(text), foldCase(fragment))
}
