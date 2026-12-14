package searchquery

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/internal/gregorian"
)

// parser is a recursive descent over the lexer's tokens: OR of ANDs of unaries of primaries.
type parser struct {
	tokens []lexToken
	now    time.Time
	loc    *time.Location

	index                 int
	terms                 int
	clauses               int
	textFieldContextDepth int
}

func (p *parser) current() lexToken { return p.tokens[p.index] }

func (p *parser) peek() lexToken { return p.tokens[min(p.index+1, len(p.tokens)-1)] }

func (p *parser) advance() {
	if p.index < len(p.tokens)-1 {
		p.index++
	}
}

func (p *parser) atEnd() bool { return p.current().kind == tokenEnd }

func (p *parser) requireEnd() *Error {
	if !p.atEnd() {
		return invalidAt("Unexpected token.", p.current().rng)
	}
	return nil
}

func (p *parser) parseOr(depth int) (Expression, *Error) {
	first, err := p.parseAnd(depth)
	if err != nil {
		return Expression{}, err
	}
	values := []Expression{first}
	for p.consumeKeyword("or") {
		next, err := p.parseAnd(depth)
		if err != nil {
			return Expression{}, err
		}
		values = append(values, next)
	}
	if len(values) == 1 {
		return values[0], nil
	}
	return Expression{Kind: KindAny, Children: values}, nil
}

func (p *parser) parseAnd(depth int) (Expression, *Error) {
	first, err := p.parseUnary(depth)
	if err != nil {
		return Expression{}, err
	}
	values := []Expression{first}
	for p.consumeKeyword("and") || p.canStartExpression() {
		next, err := p.parseUnary(depth)
		if err != nil {
			return Expression{}, err
		}
		values = append(values, next)
	}
	if len(values) == 1 {
		return values[0], nil
	}
	return Expression{Kind: KindAll, Children: values}, nil
}

func (p *parser) parseUnary(depth int) (Expression, *Error) {
	if p.consumeKeyword("not") || p.consumeMinus() {
		value, err := p.parseUnary(depth)
		if err != nil {
			return Expression{}, err
		}
		return Expression{Kind: KindNot, Children: []Expression{value}}, nil
	}
	return p.parsePrimary(depth)
}

func (p *parser) parsePrimary(depth int) (Expression, *Error) {
	token := p.current()
	switch token.kind {
	case tokenLeftParenthesis:
		if depth >= MaxDepth {
			return Expression{}, invalidQuery(fmt.Sprintf("Nesting is too deep; maximum is %d.", MaxDepth), nil)
		}
		p.advance()
		if p.current().kind == tokenRightParenthesis {
			return Expression{}, invalidAt("Grouped expression is empty.", p.current().rng)
		}
		expression, err := p.parseOr(depth + 1)
		if err != nil {
			return Expression{}, err
		}
		if p.current().kind != tokenRightParenthesis {
			return Expression{}, invalidAt("Closing parenthesis is missing.", p.current().rng)
		}
		p.advance()
		return expression, nil
	case tokenPhrase:
		if token.value == "" {
			return Expression{}, invalidAt("Search value is empty.", token.rng)
		}
		p.advance()
		if err := p.recordTerm(); err != nil {
			return Expression{}, err
		}
		return Expression{Kind: KindPhrase, Text: token.value}, nil
	case tokenWord:
		if p.peek().kind == tokenColon {
			return p.parseField(token, depth)
		}
		keyword := fold(token.value)
		if keyword == "and" || keyword == "or" {
			return Expression{}, invalidAt("Boolean operator is missing an operand.", token.rng)
		}
		p.advance()
		if keyword == "delegated" && p.textFieldContextDepth == 0 {
			if err := p.recordClause(); err != nil {
				return Expression{}, err
			}
			return Expression{Kind: KindState, State: StateDelegated}, nil
		}
		if err := p.recordTerm(); err != nil {
			return Expression{}, err
		}
		return Expression{Kind: KindTerm, Text: token.value, Prefix: true}, nil
	default:
		return Expression{}, invalidAt("Expected a search expression.", token.rng)
	}
}

func (p *parser) parseField(name lexToken, depth int) (Expression, *Error) {
	canonical, ok := CanonicalField(name.value)
	if !ok {
		return Expression{}, &Error{Code: CodeUnsupportedField, Name: fold(name.value), Range: &name.rng}
	}
	p.advance()
	p.advance()

	valueToken := p.current()
	switch valueToken.kind {
	case tokenEnd, tokenRightParenthesis, tokenColon:
		return Expression{}, invalidAt("Structured field value is empty.", valueToken.rng)
	}

	if field, ok := textField(canonical); ok {
		if err := p.recordClause(); err != nil {
			return Expression{}, err
		}
		p.textFieldContextDepth++
		expression, err := p.parseUnary(depth)
		p.textFieldContextDepth--
		if err != nil {
			return Expression{}, err
		}
		if !expression.IsTextOnly() {
			return Expression{}, invalidAt("Text field contains a structured filter.", valueToken.rng)
		}
		return Expression{Kind: KindField, Field: field, Children: []Expression{expression}}, nil
	}

	unsupported := &Error{Code: CodeUnsupportedValue, Field: canonical, Range: &valueToken.rng}
	if valueToken.kind != tokenWord {
		return Expression{}, unsupported
	}
	p.advance()
	if err := p.recordClause(); err != nil {
		return Expression{}, err
	}
	value := fold(valueToken.value)
	switch canonical {
	case "has", "with":
		switch value {
		case "attachment", "attachments":
			return Expression{Kind: KindContent, Content: ContentAttachment}, nil
		case "document", "documents":
			return Expression{Kind: KindContent, Content: ContentDocument}, nil
		}
		return Expression{}, unsupported
	case "is":
		switch filter := StateFilter(value); filter {
		case StateUnread, StateRead, StateFlagged, StateDelegated:
			return Expression{Kind: KindState, State: filter}, nil
		}
		return Expression{}, unsupported
	case "in":
		switch filter := LocationFilter(value); filter {
		case LocationInbox, LocationSent, LocationTrash:
			return Expression{Kind: KindLocation, Location: filter}, nil
		}
		return Expression{}, unsupported
	case "since", "after", "before", "on", "date":
		interval, ok := p.dateInterval(canonical, valueToken.value)
		if !ok {
			return Expression{}, unsupported
		}
		return Expression{Kind: KindDate, Interval: interval}, nil
	default:
		return Expression{}, &Error{Code: CodeUnsupportedField, Name: canonical, Range: &name.rng}
	}
}

func (p *parser) dateInterval(field, value string) (DateInterval, bool) {
	switch field {
	case "since":
		if day, ok := p.namedDay(value); ok {
			return DateInterval{Lower: &day}, true
		}
		boundary, ok := p.relativeBoundary(value)
		if !ok {
			return DateInterval{}, false
		}
		return DateInterval{Lower: &boundary}, true
	case "after":
		day, ok := p.namedDay(value)
		if !ok {
			return DateInterval{}, false
		}
		next := gregorian.AddDays(day, 1, p.loc)
		if !IsSupportedDate(next, false) {
			return DateInterval{}, false
		}
		return DateInterval{Lower: &next}, true
	case "before":
		day, ok := p.namedDay(value)
		if !ok {
			return DateInterval{}, false
		}
		return DateInterval{Upper: &day}, true
	case "on":
		day, ok := p.namedDay(value)
		if !ok {
			return DateInterval{}, false
		}
		next := gregorian.AddDays(day, 1, p.loc)
		if !IsSupportedDate(next, true) {
			return DateInterval{}, false
		}
		return DateInterval{Lower: &day, Upper: &next}, true
	case "date":
		parts := strings.Split(value, "..")
		if len(parts) != 2 {
			return DateInterval{}, false
		}
		start, ok := p.isoDay(parts[0])
		if !ok {
			return DateInterval{}, false
		}
		end, ok := p.isoDay(parts[1])
		if !ok || end.Before(start) {
			return DateInterval{}, false
		}
		upper := gregorian.AddDays(end, 1, p.loc)
		if !IsSupportedDate(upper, true) {
			return DateInterval{}, false
		}
		return DateInterval{Lower: &start, Upper: &upper}, true
	}
	return DateInterval{}, false
}

// namedDay is today, yesterday or an ISO day: the start of that day in the zone.
func (p *parser) namedDay(value string) (time.Time, bool) {
	var day time.Time
	switch fold(value) {
	case "today":
		day = gregorian.StartOfDay(p.now, p.loc)
	case "yesterday":
		day = gregorian.AddDays(gregorian.StartOfDay(p.now, p.loc), -1, p.loc)
	default:
		var ok bool
		if day, ok = p.isoDay(value); !ok {
			return time.Time{}, false
		}
	}
	return day, IsSupportedDate(day, false)
}

// isoDay reads yyyy-MM-dd strictly, as Swift's non-lenient en_US_POSIX formatter with its round trip did: ASCII
// digits, at least four for the year and no more than it needs, two each for month and day, a day that exists, and
// a midnight the zone doesn't skip (America/Sao_Paulo's 2018-11-04 isn't a day here, as it wasn't in Swift).
func (p *parser) isoDay(value string) (time.Time, bool) {
	yearText, rest, ok := strings.Cut(value, "-")
	if !ok || len(yearText) < 4 || len(yearText) > 6 || !asciiDigits(yearText) {
		return time.Time{}, false
	}
	monthText, dayText, ok := strings.Cut(rest, "-")
	if !ok || len(monthText) != 2 || len(dayText) != 2 || !asciiDigits(monthText) || !asciiDigits(dayText) {
		return time.Time{}, false
	}
	year, _ := strconv.Atoi(yearText)
	month, _ := strconv.Atoi(monthText)
	dayOfMonth, _ := strconv.Atoi(dayText)
	if fmt.Sprintf("%04d", year) != yearText || !gregorian.ValidDate(year, month, dayOfMonth) {
		return time.Time{}, false
	}
	midnight := gregorian.Wall{Year: year, Month: month, Day: dayOfMonth}
	instant := gregorian.At(midnight, p.loc)
	if gregorian.WallOf(instant, p.loc) != midnight {
		return time.Time{}, false // the zone skips this midnight: the strict formatter refused it
	}
	day := gregorian.StartOfDay(instant, p.loc)
	return day, IsSupportedDate(day, false)
}

// relativeBoundary is now minus a count of days, weeks, months or years ("7d", "2w", "3m", "1y"), on the wall clock.
func (p *parser) relativeBoundary(value string) (time.Time, bool) {
	folded := fold(value)
	if len(folded) < 2 {
		return time.Time{}, false
	}
	unit := folded[len(folded)-1]
	// Swift's Int(_:) takes an optional sign and ASCII digits, as ParseInt does.
	amount, err := strconv.ParseInt(folded[:len(folded)-1], 10, 64)
	if err != nil || amount <= 0 {
		return time.Time{}, false
	}
	// Past these the boundary is before 1582 from any supported now, so the calendar never sees absurd counts.
	var boundary time.Time
	switch unit {
	case 'd':
		if amount > 5_000_000 {
			return time.Time{}, false
		}
		boundary = gregorian.AddDays(p.now, -int(amount), p.loc)
	case 'w':
		if amount > 700_000 {
			return time.Time{}, false
		}
		boundary = gregorian.AddDays(p.now, -7*int(amount), p.loc)
	case 'm':
		if amount > 160_000 {
			return time.Time{}, false
		}
		boundary = gregorian.AddMonths(p.now, -int(amount), p.loc)
	case 'y':
		if amount > 13_000 {
			return time.Time{}, false
		}
		boundary = gregorian.AddMonths(p.now, -12*int(amount), p.loc)
	default:
		return time.Time{}, false
	}
	return boundary, IsSupportedDate(boundary, false)
}

func asciiDigits(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	return text != ""
}

func (p *parser) recordTerm() *Error {
	p.terms++
	if p.terms > MaxTerms {
		return invalidQuery(fmt.Sprintf("Too many terms; maximum is %d.", MaxTerms), nil)
	}
	return nil
}

func (p *parser) recordClause() *Error {
	p.clauses++
	if p.clauses > MaxClauses {
		return invalidQuery(fmt.Sprintf("Too many clauses; maximum is %d.", MaxClauses), nil)
	}
	return nil
}

func (p *parser) canStartExpression() bool {
	switch token := p.current(); token.kind {
	case tokenPhrase, tokenLeftParenthesis, tokenMinus:
		return true
	case tokenWord:
		folded := fold(token.value)
		return folded != "and" && folded != "or"
	default:
		return false
	}
}

// consumeKeyword takes the current word if it folds to keyword (given in lower case).
func (p *parser) consumeKeyword(keyword string) bool {
	token := p.current()
	if token.kind != tokenWord || fold(token.value) != keyword {
		return false
	}
	p.advance()
	return true
}

func (p *parser) consumeMinus() bool {
	if p.current().kind != tokenMinus {
		return false
	}
	p.advance()
	return true
}
