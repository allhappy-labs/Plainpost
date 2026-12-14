package searchquery

import (
	"fmt"
	"strings"
	"time"

	"github.com/rivo/uniseg"
)

// Kind is an expression node's kind.
type Kind int

const (
	KindMatchAll Kind = iota
	KindTerm
	KindPhrase
	KindField
	KindContent
	KindState
	KindLocation
	KindDate
	KindAll
	KindAny
	KindNot
)

// TextField is a field searched as text.
type TextField string

const (
	FieldFrom         TextField = "from"
	FieldTo           TextField = "to"
	FieldCc           TextField = "cc"
	FieldBcc          TextField = "bcc"
	FieldParticipants TextField = "participants"
	FieldSubject      TextField = "subject"
	FieldFilename     TextField = "filename"
	FieldMailbox      TextField = "mailbox"
)

func textField(canonical string) (TextField, bool) {
	switch field := TextField(canonical); field {
	case FieldFrom, FieldTo, FieldCc, FieldBcc, FieldParticipants, FieldSubject, FieldFilename, FieldMailbox:
		return field, true
	}
	return "", false
}

// ContentFilter is has:/with:'s value.
type ContentFilter string

const (
	ContentAttachment ContentFilter = "attachment"
	ContentDocument   ContentFilter = "document"
)

// StateFilter is is:'s value.
type StateFilter string

const (
	StateUnread    StateFilter = "unread"
	StateRead      StateFilter = "read"
	StateFlagged   StateFilter = "flagged"
	StateDelegated StateFilter = "delegated"
)

// LocationFilter is in:'s value.
type LocationFilter string

const (
	LocationInbox LocationFilter = "inbox"
	LocationSent  LocationFilter = "sent"
	LocationTrash LocationFilter = "trash"
)

// DateInterval is a half-open interval [Lower, Upper); a nil bound is open.
type DateInterval struct {
	Lower *time.Time
	Upper *time.Time
}

// Expression is a node of a parsed query (MailSearchQueryExpression). Which fields are set depends on Kind:
//   - KindTerm: Text and Prefix (bare words are always prefix terms);
//   - KindPhrase: Text;
//   - KindField: Field and its one child;
//   - KindContent, KindState, KindLocation: Content, State, Location;
//   - KindDate: Interval;
//   - KindAll, KindAny: two or more children; KindNot: one.
type Expression struct {
	Kind     Kind
	Text     string
	Prefix   bool
	Field    TextField
	Content  ContentFilter
	State    StateFilter
	Location LocationFilter
	Interval DateInterval
	Children []Expression
}

// MatchAll is the expression of an empty query with an account or mailbox scope.
func MatchAll() Expression { return Expression{Kind: KindMatchAll} }

func (e Expression) normalized() Expression {
	switch e.Kind {
	case KindField:
		return Expression{Kind: KindField, Field: e.Field, Children: []Expression{e.Children[0].normalized()}}
	case KindNot:
		return Expression{Kind: KindNot, Children: []Expression{e.Children[0].normalized()}}
	case KindAll, KindAny:
		var values []Expression
		for _, child := range e.Children {
			child = child.normalized()
			if child.Kind == e.Kind {
				values = append(values, child.Children...)
			} else {
				values = append(values, child)
			}
		}
		if len(values) == 1 {
			return values[0]
		}
		return Expression{Kind: e.Kind, Children: values}
	default:
		return e
	}
}

// Canonical is the expression's canonical query: operators upper case, AND written out, parentheses only where
// precedence needs them, field aliases resolved, dates as UTC instants.
func (e Expression) Canonical() string { return e.rendered(0) }

func (e Expression) precedence() int {
	switch e.Kind {
	case KindAny:
		return 1
	case KindAll:
		return 2
	case KindNot:
		return 3
	default:
		return 4
	}
}

func (e Expression) rendered(parentPrecedence int) string {
	var rendered string
	switch e.Kind {
	case KindMatchAll:
		rendered = "*"
	case KindTerm:
		rendered = e.Text
	case KindPhrase:
		rendered = `"` + escapePhrase(e.Text) + `"`
	case KindField:
		child := e.Children[0]
		value := child.rendered(0)
		switch child.Kind {
		case KindAll, KindAny, KindNot:
			rendered = string(e.Field) + ":(" + value + ")"
		default:
			rendered = string(e.Field) + ":" + value
		}
	case KindContent:
		rendered = "has:" + string(e.Content)
	case KindState:
		rendered = "is:" + string(e.State)
	case KindLocation:
		rendered = "in:" + string(e.Location)
	case KindDate:
		rendered = "date:[" + canonicalInstant(e.Interval.Lower) + ".." + canonicalInstant(e.Interval.Upper) + ")"
	case KindAll, KindAny:
		separator := " AND "
		if e.Kind == KindAny {
			separator = " OR "
		}
		parts := make([]string, len(e.Children))
		for i, child := range e.Children {
			parts[i] = child.rendered(e.precedence())
		}
		rendered = strings.Join(parts, separator)
	case KindNot:
		rendered = "NOT " + e.Children[0].rendered(e.precedence())
	}
	if e.precedence() < parentPrecedence {
		return "(" + rendered + ")"
	}
	return rendered
}

// canonicalInstant is ISO8601DateFormatter's internet date time with milliseconds, in UTC; nil is "*".
func canonicalInstant(t *time.Time) string {
	if t == nil {
		return "*"
	}
	u := t.UTC().Round(time.Millisecond)
	return fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d.%03dZ",
		u.Year(), int(u.Month()), u.Day(), u.Hour(), u.Minute(), u.Second(), u.Nanosecond()/int(time.Millisecond))
}

// IsTextOnly reports whether the expression holds only terms and phrases under AND, OR and NOT: what a text field's
// value may be.
func (e Expression) IsTextOnly() bool {
	pending := []Expression{e}
	nodes := 0
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		nodes++
		if nodes > maxExpressionNodeCount {
			return false
		}
		switch current.Kind {
		case KindTerm, KindPhrase:
		case KindAll, KindAny, KindNot:
			pending = append(pending, current.Children...)
		default:
			return false
		}
	}
	return true
}

// escapePhrase escapes backslashes and quotes that stand alone: Swift's replacingOccurrences matches whole grapheme
// clusters, so a quote carrying a combining mark stays as it is.
func escapePhrase(text string) string {
	var b strings.Builder
	state := -1
	for rest := text; rest != ""; {
		var cluster string
		cluster, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
		if cluster == `\` || cluster == `"` {
			b.WriteByte('\\')
		}
		b.WriteString(cluster)
	}
	return b.String()
}
