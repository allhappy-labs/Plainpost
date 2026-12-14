package sqlite

import (
	"context"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Budgeted body reads (issue 91, AR-13 P3): the readers whose replies carry whole bodies (Messages, MessagesQuery,
// ConversationOpen, KnowledgeSearch) stop at a byte budget the caller names, or the core's default, instead of
// growing with the page or the conversation, so a phone's core can run under a 32 MiB reply bound. A page stops
// before the message that would pass the budget, never inside a body: what it leaves out is the next page (a
// cursor), or a body part by reference (MessageBody, the existing file hand-off).

// PageBudget bounds one page of message summaries: their encoded bytes (summaryWireBytes) stop at MaxBytes. With
// Refs, a body part over half of MaxBytes is never loaded, and a message that alone would pass MaxBytes leaves its
// HTML body, then its plain body, out by reference; without Refs every body comes whole and only the page is cut.
// The zero value reads without a budget.
type PageBudget struct {
	MaxBytes int64
	Refs     bool
}

func (b PageBudget) active() bool { return b.MaxBytes > 0 }

// pageSpendKey carries a read's page budget to querySummaries.
type pageSpendKey struct{}

// pageSpend is a page's budget as querySummaries spends it.
type pageSpend struct {
	PageBudget
	spent int64
	// full: the page stopped before a message (the next page starts with it).
	full bool
}

// withPageBudget is ctx with budget for one querySummaries read, and that read's budget and inline limits (nil
// when budget is the zero value). With Refs it also carries the parts' inline limit (inlineBodies), whose refs the
// read fills.
func withPageBudget(ctx context.Context, budget PageBudget) (context.Context, *pageSpend, *inlineBodies) {
	if !budget.active() {
		return context.WithValue(ctx, pageSpendKey{}, (*pageSpend)(nil)), nil, nil
	}
	page := &pageSpend{PageBudget: budget}
	ctx = context.WithValue(ctx, pageSpendKey{}, page)
	if !budget.Refs {
		return wholeBodies(ctx), page, nil
	}
	bodies := &inlineBodies{limit: budget.MaxBytes / 2, refs: map[string]BodyRefs{}}
	return context.WithValue(ctx, inlineBodiesKey{}, bodies), page, bodies
}

// take decides whether m (already scanned, first is whether the page has no message yet) joins the page: false once
// it would take the page past its budget, which marks the page full. With refs, a message that alone is over the
// budget first leaves its HTML body, then its plain body, out by reference (recorded in bodies.refs).
func (b *pageSpend) take(m *store.MessageSummary, first bool, bodies *inlineBodies) bool {
	size := int64(summaryWireBytes(*m))
	if b.Refs && size > b.MaxBytes && bodies != nil {
		refs := bodies.refs[m.ID]
		if m.BodyHTML != nil {
			m.BodyHTML, refs.HTML = nil, true
			size = int64(summaryWireBytes(*m))
		}
		if size > b.MaxBytes && m.Body != "" && m.Body != m.Preview {
			m.Body, refs.Plain = "", true
			size = int64(summaryWireBytes(*m))
		}
		bodies.refs[m.ID] = refs
	}
	if !first && b.spent+size > b.MaxBytes {
		b.full = true
		return false
	}
	b.spent += size
	return true
}

// summaryWireOverhead is more than what a summary's JSON (the core-api MessageSummary, every optional member
// present) spends beyond its strings' encodings: the member names, separators, booleans and the sent time.
// TestSummaryWireBytesIsAnUpperBound pins it against encoding/json.
const summaryWireOverhead = 512

// summaryWireBytes is at least the bytes of m's JSON in a reply (encoding/json, HTML escaping on), and at most
// summaryWireOverhead more: every string's encoded length, each array item's separator, and the overhead.
func summaryWireBytes(m store.MessageSummary) int {
	n := summaryWireOverhead
	for _, s := range []string{m.ID, m.From, m.Subject, m.Preview, m.Body, m.SmartCategory, m.MailboxPath} {
		n += jsonStringBytes(s)
	}
	for _, s := range []*string{m.ThreadID, m.FromDisplayName, m.BodyHTML, m.RFCMessageID, m.InReplyTo, m.ReplyTo,
		m.ConversationKey} {
		if s != nil {
			n += jsonStringBytes(*s)
		}
	}
	for _, list := range [][]string{m.Labels, m.Bcc, m.References, m.To, m.Cc} {
		for _, s := range list {
			n += jsonStringBytes(s) + 1
		}
	}
	if u := m.ListUnsubscribe; u != nil {
		for _, s := range []*string{u.HTTPSURL, u.Mailto} {
			if s != nil {
				n += jsonStringBytes(*s)
			}
		}
	}
	return n
}

// jsonStringBytes is at least the length of s as encoding/json writes it with HTML escaping (its quotes
// included): an ASCII byte outside the safe set as a two-byte escape (\" \\ \n \r \t) or six (\u00XX, <, >, &
// among them, and \b and \f, which newer releases shorten), U+2028 and U+2029 as six, and each invalid UTF-8 byte
// as six (older releases escape its U+FFFD, newer ones write it in three bytes).
func jsonStringBytes(s string) int {
	n := 2
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			switch {
			case b == '"' || b == '\\' || b == '\n' || b == '\r' || b == '\t':
				n += 2
			case b < 0x20 || b == '<' || b == '>' || b == '&':
				n += 6
			default:
				n++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			n += 6
		case r == ' ' || r == ' ':
			n += 6
		default:
			n += size
		}
		i += size
	}
	return n
}

// cutUTF8 is s cut to at most n bytes at a character boundary, and whether it was cut.
func cutUTF8(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	end := n
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end], true
}

// SummaryWireBytes is summaryWireBytes, for the core-api encoding's test (core/ffi).
func SummaryWireBytes(m store.MessageSummary) int { return summaryWireBytes(m) }
