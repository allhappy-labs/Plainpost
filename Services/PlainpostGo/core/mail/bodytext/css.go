package bodytext

import (
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// withoutStylesheets leaves out of single-spaced text every style rule wherever it is, with the `96` Outlook's
// settings block leaves beside one, and any <style> element (Swift's MailPreviewNormalizer.withoutStylesheets).
// Reading stops once the kept words hold limit UTF-16 code units (each counted with a space after it).
func withoutStylesheets(text string, limit int) string {
	if strings.IndexByte(text, '{') < 0 {
		return text
	}
	s := withoutStyleElements(text)
	sheet := newStylesheet(s)
	var words []string
	kept := 0
	for at := 0; at < len(s) && kept < limit; {
		if s[at] == ' ' {
			at++
		} else if end, ok := sheet.end(at); ok {
			if len(words) > 0 && words[len(words)-1] == "96" {
				words = words[:len(words)-1]
			}
			at = end
		} else {
			wordEnd := strings.IndexByte(s[at:], ' ')
			if wordEnd < 0 {
				wordEnd = len(s)
			} else {
				wordEnd += at
			}
			word := s[at:wordEnd]
			words = append(words, word)
			kept += utf16Length(word) + 1
			at = wordEnd
		}
	}
	return strings.Join(words, " ")
}

// hasCharacterPrefix is Swift's String.hasPrefix for an ASCII prefix: it compares Characters, so "/*" is not a
// prefix of "/*\u034F…", whose second Character is "*" with the mark.
func hasCharacterPrefix(s, prefix string) bool {
	if !strings.HasPrefix(s, prefix) {
		return false
	}
	if len(s) == len(prefix) || s[len(prefix)] < utf8.RuneSelf {
		return true
	}
	// The prefix is ASCII, so only the cluster of its last byte can run past it.
	cluster, _, _, _ := uniseg.FirstGraphemeClusterInString(s[len(prefix)-1:], -1)
	return len(cluster) == 1
}

func utf16Length(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			n++
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		n += utf16.RuneLen(r)
		i += size
	}
	return n
}

// withoutStyleElements is `(?is)<style\b[^>]*>.*?(?:</style\s*>|\z)` → " ".
func withoutStyleElements(s string) string {
	var b strings.Builder
	last, from := 0, 0
	for {
		k, p := indexFold(s, from, "<style")
		if k < 0 {
			break
		}
		from = k + 1
		if !wordBoundaryAfterWord(s, p) {
			continue
		}
		gt := strings.IndexByte(s[p:], '>')
		if gt < 0 {
			break
		}
		end := len(s)
		for at := p + gt + 1; ; {
			c, e := indexFold(s, at, "</style")
			if c < 0 {
				break
			}
			if e = skipSpaces(s, e); e < len(s) && s[e] == '>' {
				end = e + 1
				break
			}
			at = c + 1
		}
		b.WriteString(s[last:k])
		b.WriteByte(' ')
		last, from = end, end
		if end == len(s) {
			break
		}
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// stylesheet reads style rules in single-spaced text. It is a hand-written matcher for Swift's anchored ICU patterns
// (possessive quantifiers and lookaheads, which RE2 lacks); each function says which pattern it is.
//
// The word loop tries a stylesheet at every word it keeps, so the scans that can run far (to a comment's end, a
// bracket, a brace, the end of a selector list) remember their last answer: text full of selector-like words or
// comment starts stays linear instead of rescanning to the same far point from every word.
type stylesheet struct {
	s                                                       string
	commentClose, closeBracket, closeParen, declarationStop finder
	// lastBrace is the last '{' or '}' (-1: none); lastOpenBrace the last '{'; lastColon the last ':'.
	lastBrace, lastOpenBrace, lastColon int
	// listEnds maps each compound start of the last compound list read to that list's end: a list read from a later
	// compound of the same chain ends at the same place (its quantifiers are possessive).
	listEnds map[int]int
}

func newStylesheet(s string) *stylesheet {
	return &stylesheet{
		s:               s,
		commentClose:    finder{needle: "*/", from: -1},
		closeBracket:    finder{needle: "]", from: -1},
		closeParen:      finder{needle: ")", from: -1},
		declarationStop: finder{needle: "{};", any: true, from: -1},
		lastBrace:       strings.LastIndexAny(s, "{}"),
		lastOpenBrace:   strings.LastIndexByte(s, '{'),
		lastColon:       strings.LastIndexByte(s, ':'),
		listEnds:        map[int]int{},
	}
}

// finder finds the first needle (or, with any, the first byte of needle) at or after a position, remembering its
// last search: a later search from inside [from, at] has the same answer.
type finder struct {
	needle   string
	any      bool
	from, at int // the last search: from from, found at at (-1: none)
}

func (f *finder) next(s string, from int) int {
	if f.from >= 0 && from >= f.from && (f.at < 0 || from <= f.at) {
		return f.at
	}
	var k int
	if f.any {
		k = strings.IndexAny(s[from:], f.needle)
	} else {
		k = strings.Index(s[from:], f.needle)
	}
	if k >= 0 {
		k += from
	}
	f.from, f.at = from, k
	return k
}

// end is where a stylesheet starting at start ends (Swift's stylesheetEnd). A stylesheet takes a selector and a
// declaration such as `width: 100%`, so a brace or two in a person's text, a template field or a code sample is not one.
func (c *stylesheet) end(start int) (int, bool) {
	s := c.s
	at, rules, declared, depth := start, 0, false, 0
	for {
		if at < len(s) && s[at] == ' ' {
			at++
		}
		if at == len(s) {
			break
		}
		if end, ok := c.comment(at); ok {
			at = end
		} else if end, ok := c.rule(at); ok {
			rules++
			declared = declared || strings.IndexByte(s[at:end], ':') >= 0
			at = end
		} else if end, ok := c.blockOpening(at); ok {
			depth++
			at = end
		} else if depth > 0 && s[at] == '}' {
			depth--
			at++
		} else if rules > 0 && strings.HasPrefix(s[at:], "96") && (at+2 == len(s) || s[at+2] == ' ') {
			at += 2
		} else if end, ok := c.strayClosing(at); rules > 0 && ok {
			// Some senders' text drops the selector of a block but keeps its body.
			at = end
		} else if c.unfinished(at) && (rules > 0 || (!hasCharacterPrefix(s[at:], "/*") && c.lastOpenBrace >= at)) {
			// A stored preview is cut at its limit, so it may end inside a rule or a comment.
			rules++
			declared = declared || c.lastColon >= at
			at = len(s)
		} else {
			break
		}
	}
	return at, rules > 0 && declared
}

// comment is `/\*[\s\S]*?\*/`.
func (c *stylesheet) comment(at int) (int, bool) {
	if !strings.HasPrefix(c.s[at:], "/*") {
		return 0, false
	}
	k := c.commentClose.next(c.s, at+2)
	if k < 0 {
		return 0, false
	}
	return k + 2, true
}

// gap is `(?:\s|/\*[\s\S]*?\*/)*+`.
func (c *stylesheet) gap(at int) int {
	for at < len(c.s) {
		if end, ok := c.comment(at); ok {
			at = end
			continue
		}
		r, size := utf8.DecodeRuneInString(c.s[at:])
		if !isSpace(r) {
			break
		}
		at += size
	}
	return at
}

// identifierEnd is the end of the run of `[-\w]` characters at at.
func (c *stylesheet) identifierEnd(at int) int {
	s := c.s
	for at < len(s) {
		if s[at] == '-' {
			at++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[at:])
		if !isWord(r) {
			break
		}
		at += size
	}
	return at
}

// cssElements are the element names a selector may use (case-sensitive).
var cssElements = func() map[string]bool {
	names := map[string]bool{}
	for _, name := range strings.Fields(`html body table thead tbody tfoot tr td th div span p a img ul ol li dl dt dd
		h1 h2 h3 h4 h5 h6 br hr center font b strong i em u s small big sup sub blockquote pre code section header footer
		article nav main figure picture video iframe svg form input button label select textarea`) {
		names[name] = true
	}
	return names
}()

// compound is `(?:element(?![-\w])|\*|[.#][-\w]+|\[[^\]]*\]|::?[-\w]+(?:\([^)]*\))?)++`: element names, `*`,
// classes, ids, attributes and pseudo-classes, read once (possessive).
func (c *stylesheet) compound(at int) (int, bool) {
	s := c.s
	start := at
	for at < len(s) {
		if end := c.identifierEnd(at); end > at && cssElements[s[at:end]] {
			at = end
			continue
		}
		switch s[at] {
		case '*':
			at++
			continue
		case '.', '#':
			if end := c.identifierEnd(at + 1); end > at+1 {
				at = end
				continue
			}
		case '[':
			if k := c.closeBracket.next(s, at+1); k >= 0 {
				at = k + 1
				continue
			}
		case ':':
			name := at + 1
			if name < len(s) && s[name] == ':' {
				name++
			}
			end := c.identifierEnd(name)
			if end == name && name == at+2 {
				// `::?` backs off to one colon, and then a colon can't start `[-\w]+`.
				break
			}
			if end > name {
				at = end
				if at < len(s) && s[at] == '(' {
					if k := c.closeParen.next(s, at+1); k >= 0 {
						at = k + 1
					}
				}
				continue
			}
		}
		break
	}
	return at, at > start
}

// compoundList is compound followed by `(?:separator compound)*+`, separator being `gap [,>+~]? gap`.
func (c *stylesheet) compoundList(start int) (int, bool) {
	if end, ok := c.listEnds[start]; ok {
		return end, true
	}
	at, ok := c.compound(start)
	if !ok {
		return 0, false
	}
	clear(c.listEnds)
	starts := []int{start}
	for {
		next := c.gap(at)
		if next < len(c.s) && strings.IndexByte(",>+~", c.s[next]) >= 0 {
			next++
		}
		compoundStart := c.gap(next)
		end, ok := c.compound(compoundStart)
		if !ok {
			break
		}
		starts = append(starts, compoundStart)
		at = end
	}
	for _, compoundStart := range starts {
		c.listEnds[compoundStart] = at
	}
	return at, true
}

// selector is `@(?:font-face|page|-ms-viewport|viewport) gap` or `compoundList gap`.
func (c *stylesheet) atRuleSelector(at int) (int, bool) {
	if !strings.HasPrefix(c.s[at:], "@") {
		return 0, false
	}
	for _, name := range [...]string{"font-face", "page", "-ms-viewport", "viewport"} {
		if strings.HasPrefix(c.s[at+1:], name) {
			return c.gap(at + 1 + len(name)), true
		}
	}
	return 0, false
}

// rule is selector + declarations (cssRule).
func (c *stylesheet) rule(at int) (int, bool) {
	if end, ok := c.atRuleSelector(at); ok {
		if end, ok := c.declarations(end); ok {
			return end, true
		}
	}
	end, ok := c.compoundList(at)
	if !ok {
		return 0, false
	}
	return c.declarations(c.gap(end))
}

// declaration is `[-\w]+\s*:[^{};]*`.
func (c *stylesheet) declaration(at int) (int, bool) {
	s := c.s
	end := c.identifierEnd(at)
	if end == at {
		return 0, false
	}
	end = skipSpaces(s, end)
	if end >= len(s) || s[end] != ':' {
		return 0, false
	}
	if k := c.declarationStop.next(s, end+1); k >= 0 {
		return k, true
	}
	return len(s), true
}

// declarationRun is `(?:declaration ; gap)*`.
func (c *stylesheet) declarationRun(at int) int {
	for {
		end, ok := c.declaration(at)
		if !ok || end >= len(c.s) || c.s[end] != ';' {
			return at
		}
		at = c.gap(end + 1)
	}
}

// declarations is `\{ gap (?:declaration ; gap)* (?:declaration)? \}`.
func (c *stylesheet) declarations(at int) (int, bool) {
	s := c.s
	if at >= len(s) || s[at] != '{' {
		return 0, false
	}
	at = c.declarationRun(c.gap(at + 1))
	if end, ok := c.declaration(at); ok && end < len(s) && s[end] == '}' {
		return end + 1, true
	}
	if at < len(s) && s[at] == '}' {
		return at + 1, true
	}
	return 0, false
}

// strayClosing is `(?:declaration ; gap)*\}`.
func (c *stylesheet) strayClosing(at int) (int, bool) {
	at = c.declarationRun(at)
	if at < len(c.s) && c.s[at] == '}' {
		return at + 1, true
	}
	return 0, false
}

// blockOpening is `@(?:media|supports|document|-[a-z]+-document|container|layer)\b[^{};]*\{`.
func (c *stylesheet) blockOpening(at int) (int, bool) {
	s := c.s
	if !strings.HasPrefix(s[at:], "@") {
		return 0, false
	}
	at++
	nameEnd := -1
	for _, name := range [...]string{"media", "supports", "document"} {
		if strings.HasPrefix(s[at:], name) && wordBoundaryAfterWord(s, at+len(name)) {
			nameEnd = at + len(name)
			break
		}
	}
	if nameEnd < 0 && at < len(s) && s[at] == '-' {
		letters := at + 1
		for letters < len(s) && s[letters] >= 'a' && s[letters] <= 'z' {
			letters++
		}
		if letters > at+1 && strings.HasPrefix(s[letters:], "-document") && wordBoundaryAfterWord(s, letters+len("-document")) {
			nameEnd = letters + len("-document")
		}
	}
	if nameEnd < 0 {
		for _, name := range [...]string{"container", "layer"} {
			if strings.HasPrefix(s[at:], name) && wordBoundaryAfterWord(s, at+len(name)) {
				nameEnd = at + len(name)
				break
			}
		}
	}
	if nameEnd < 0 {
		return 0, false
	}
	if k := c.declarationStop.next(s, nameEnd); k >= 0 && s[k] == '{' {
		return k + 1, true
	}
	return 0, false
}

// unfinished is `(?:/\*[\s\S]*|compoundList(?:separator[.#:]?)?(?:\{[^{}]*)?)\z`: a rule or comment the text ends inside.
func (c *stylesheet) unfinished(at int) bool {
	s := c.s
	if strings.HasPrefix(s[at:], "/*") {
		return true
	}
	end, ok := c.compoundList(at)
	if !ok {
		return false
	}
	tail := func(at int) bool { // `(?:\{[^{}]*)?\z`
		return at == len(s) || (s[at] == '{' && c.lastBrace == at)
	}
	if tail(end) {
		return true
	}
	first := c.gap(end)
	afterCombinators := []int{first}
	if first < len(s) && strings.IndexByte(",>+~", s[first]) >= 0 {
		afterCombinators = append(afterCombinators, first+1)
	}
	for _, next := range afterCombinators {
		second := c.gap(next)
		if tail(second) {
			return true
		}
		if second < len(s) && strings.IndexByte(".#:", s[second]) >= 0 && tail(second+1) {
			return true
		}
	}
	return false
}
