package searchquery

import (
	"strings"
	"time"
	"unicode/utf16"
)

// Search refinements (docs/plans/2026-11-29-parity-core-design.md, section 2): the quiet chips above a result list
// (Search all mail, From, Has attachment, Date, Account) and the search each one leads to, for both apps. It was the
// Swift MailSearchRefinements; the shells now render what this answers (core-api-v1 SearchRefinements).

// RefinementKind is which chip a refinement is.
type RefinementKind string

const (
	RefineSearchAllMail RefinementKind = "searchAllMail"
	RefineFrom          RefinementKind = "from"
	RefineHasAttachment RefinementKind = "hasAttachment"
	RefineDate          RefinementKind = "date"
	RefineAccount       RefinementKind = "account"
)

// MaxRefinementSenders is how many senders the From chip offers.
const MaxRefinementSenders = 5

// RefinementScope is the accounts and mailboxes a search covers (both empty: everything).
type RefinementScope struct {
	AccountIDs []string
	MailboxIDs []string
}

func (s RefinementScope) isEmpty() bool { return len(s.AccountIDs) == 0 && len(s.MailboxIDs) == 0 }

// RefinementTarget is the search a chip leads to.
type RefinementTarget struct {
	Query string
	Scope RefinementScope
}

// RefinementOption is one entry of a chip's menu.
type RefinementOption struct {
	Title  string
	Target RefinementTarget
}

// Refinement is one chip: Target when it applies on its own, else Options.
type Refinement struct {
	Kind    RefinementKind
	Title   string
	Target  *RefinementTarget
	Options []RefinementOption
}

// RefinementAccount is an account the Account chip offers.
type RefinementAccount struct {
	ID          string
	DisplayName string
}

// RefinementSender is the sender of a loaded result row.
type RefinementSender struct {
	Name    string
	Address string
}

// RefinementInput is what Refinements reads: the search as it stands and what its results show.
type RefinementInput struct {
	Query      string
	Scope      RefinementScope
	HasResults bool
	Accounts   []RefinementAccount
	// Senders are the loaded rows' senders, in row order.
	Senders []RefinementSender
	Now     time.Time
	Loc     *time.Location
}

// Refinements are the chips a result list offers, in their order; none before the first results come. The query's
// field tokens decide which apply: a filter the query already has isn't offered again.
func Refinements(in RefinementInput) []Refinement {
	if !in.HasResults {
		return nil
	}
	tokens := fieldTokens(in.Query, in.Now, in.Loc)
	fields := map[string]bool{}
	for _, t := range tokens {
		fields[t.field] = true
	}
	any := func(names ...string) bool {
		for _, name := range names {
			if fields[name] {
				return true
			}
		}
		return false
	}
	var out []Refinement
	if !in.Scope.isEmpty() || any("in", "mailbox") {
		target := RefinementTarget{Query: withoutFields(in.Query, tokens, "in", "mailbox"), Scope: RefinementScope{}}
		out = append(out, Refinement{Kind: RefineSearchAllMail, Title: "Search all mail", Target: &target})
	}
	if !any("from") {
		seen := map[string]bool{}
		var options []RefinementOption
		for _, sender := range in.Senders {
			address := strings.ToLower(strings.TrimSpace(sender.Address))
			if !strings.Contains(address, "@") || seen[address] {
				continue
			}
			seen[address] = true
			title := sender.Name
			if strings.TrimSpace(title) == "" {
				title = address
			}
			options = append(options, RefinementOption{Title: title, Target: appended(in, "from:"+address)})
			if len(options) == MaxRefinementSenders {
				break
			}
		}
		if len(options) > 0 {
			out = append(out, Refinement{Kind: RefineFrom, Title: "From", Options: options})
		}
	}
	if !any("has", "with", "filename") {
		target := appended(in, "has:attachment")
		out = append(out, Refinement{Kind: RefineHasAttachment, Title: "Has attachment", Target: &target})
	}
	if !any("since", "after", "before", "on", "date") {
		out = append(out, Refinement{Kind: RefineDate, Title: "Date", Options: []RefinementOption{
			{Title: "Past week", Target: appended(in, "since:7d")},
			{Title: "Past month", Target: appended(in, "since:1m")},
			{Title: "Past year", Target: appended(in, "since:1y")},
		}})
	}
	if len(in.Accounts) > 1 && len(in.Scope.AccountIDs) == 0 {
		options := make([]RefinementOption, 0, len(in.Accounts))
		for _, a := range in.Accounts {
			options = append(options, RefinementOption{Title: a.DisplayName,
				Target: RefinementTarget{Query: in.Query, Scope: RefinementScope{AccountIDs: []string{a.ID}}}})
		}
		out = append(out, Refinement{Kind: RefineAccount, Title: "Account", Options: options})
	}
	return out
}

// appended is the search with filter added at the end of the query, the scope as it is.
func appended(in RefinementInput, filter string) RefinementTarget {
	trimmed := strings.TrimSpace(in.Query)
	if trimmed == "" {
		return RefinementTarget{Query: filter, Scope: in.Scope}
	}
	return RefinementTarget{Query: trimmed + " " + filter, Scope: in.Scope}
}

// fieldToken is a field with its value (`from:ann`, `in:(a OR b)`) as the search field edits it: its canonical
// field and its span in UTF-16 code units.
type fieldToken struct {
	field string
	rng   TextRange
}

// fieldTokens are query's field tokens, by its parse's presentation tokens (MailSearchPresentation.editableTokens):
// a field, its colon and a value that is a word, a phrase or a balanced group. A query that doesn't parse has none.
func fieldTokens(query string, now time.Time, loc *time.Location) []fieldToken {
	parsed, err := Parse(query, now, loc)
	if err != nil {
		return nil
	}
	tokens := parsed.Tokens
	var out []fieldToken
	for index := 0; index+2 < len(tokens); {
		field, colon := tokens[index], tokens[index+1]
		if field.Kind != TokenFilter || colon.Kind != TokenFilter || colon.Text != ":" {
			index++
			continue
		}
		value := tokens[index+2]
		end := -1
		switch {
		case value.Kind == TokenGrouping && value.Text == "(":
			depth := 0
			for cursor := index + 2; cursor < len(tokens); cursor++ {
				if tokens[cursor].Kind != TokenGrouping {
					continue
				}
				if tokens[cursor].Text == "(" {
					depth++
				} else if tokens[cursor].Text == ")" {
					depth--
					if depth == 0 {
						end = cursor
						break
					}
				}
			}
		case value.Kind == TokenText || value.Kind == TokenPhrase:
			end = index + 2
		}
		if end < 0 {
			index++
			continue
		}
		last := tokens[end]
		rng := TextRange{Location: field.Range.Location, Length: last.Range.end() - field.Range.Location}
		if canonical, ok := CanonicalField(field.Text); ok && rng.Length > 0 {
			out = append(out, fieldToken{field: canonical, rng: rng})
		}
		index = end + 1
	}
	return out
}

// withoutFields is query without the tokens of fields, its whitespace collapsed to single spaces.
func withoutFields(query string, tokens []fieldToken, fields ...string) string {
	drop := map[string]bool{}
	for _, f := range fields {
		drop[f] = true
	}
	units := utf16.Encode([]rune(query))
	// The tokens come in query order and don't overlap: drop from the end so earlier spans stay put.
	for i := len(tokens) - 1; i >= 0; i-- {
		t := tokens[i]
		if !drop[t.field] || t.rng.Location < 0 || t.rng.end() > len(units) {
			continue
		}
		units = append(units[:t.rng.Location:t.rng.Location], units[t.rng.end():]...)
	}
	return strings.Join(strings.Fields(string(utf16.Decode(units))), " ")
}
