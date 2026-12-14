package bodytext

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// DefaultPreviewLimit is the preview length import stores, in grapheme clusters.
const DefaultPreviewLimit = 500

// linkMarker is what a plain-text part leaves where the HTML had an image or a link: `[https://…]`, `<https://…>`,
// `(www.…)`, `[image: logo]`, `[cid:…]`, possibly cut off by the end of the text. No lookaround, so RE2's
// leftmost-first match is ICU's; Go's simple case folding agrees with ICU's full folding on these literals.
var linkMarker = regexp.MustCompile(`(?i)[\[<(][` + spaceClass + `]*(?:(?:https?://|www\.|mailto:|cid:)[^\]>)` +
	spaceClass + `]*|image:[^\]>)]*)[` + spaceClass + `]*(?:[\]>)]|\z)`)

// Preview is the list preview import stores for a message: Swift's MailPreviewNormalizer.normalized(text, limit:).
// Every whitespace run becomes one space; invisible padding, a leading "View in browser" line, bare links and link
// markers go; HTML in the plain part previews as its readable text and a stylesheet in plain text is left out. The
// result is at most limit grapheme clusters (DefaultPreviewLimit is the usual limit).
func Preview(text string, limit int) string {
	var readable string
	if isMarkup(text) {
		readable = readableTextInMarkup(text)
	} else {
		readable = bounded(text, limit)
	}
	linkless := collapse(withoutLeadingViewInBrowser(readable))
	if strings.ContainsAny(linkless, "[<(") {
		linkless = linkMarker.ReplaceAllLiteralString(linkless, " ")
	}
	spaced := collapse(withoutBareLinks(linkless))
	preview := spaced
	if strings.IndexByte(spaced, '{') >= 0 {
		preview = collapse(withoutStylesheets(spaced, limit))
	}
	return prefixGraphemes(preview, max(0, limit))
}

// bounded is the plain text read for a preview of limit characters: limit*16 characters once the text is longer than
// that many UTF-8 bytes, or limit*128 when those hold a brace (a stylesheet may run for pages before the text).
func bounded(text string, limit int) string {
	limit = max(limit, 1)
	plain := limit * 16
	if len(text) <= plain {
		return text
	}
	head := prefixGraphemes(text, plain)
	if strings.IndexByte(head, '{') >= 0 {
		return prefixGraphemes(text, limit*128)
	}
	return head
}

// withoutBareLinks drops every word (a run of non-space characters) that starts with http://, https:// or www.,
// case-insensitively: `(?i)(?<!\S)(?:https?://|www\.)\S*` → " ".
func withoutBareLinks(s string) string {
	if !strings.Contains(s, "://") && !containsFold(s, "www.") {
		return s
	}
	var b strings.Builder
	last := 0
	previousSpace := true
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if isSpace(r) {
			previousSpace = true
			i += size
			continue
		}
		if previousSpace && startsLink(s, i) {
			end := i
			for end < len(s) {
				r, size := utf8.DecodeRuneInString(s[end:])
				if isSpace(r) {
					break
				}
				end += size
			}
			b.WriteString(s[last:i])
			b.WriteByte(' ')
			last, i = end, end
			continue
		}
		previousSpace = false
		i += size
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func startsLink(s string, i int) bool {
	if _, ok := matchFold(s, i, "www."); ok {
		return true
	}
	end, ok := matchFold(s, i, "http")
	if !ok {
		return false
	}
	if e, ok := matchFold(s, end, "s"); ok {
		if strings.HasPrefix(s[e:], "://") {
			return true
		}
	}
	return strings.HasPrefix(s[end:], "://")
}

func containsFold(s, needle string) bool {
	k, _ := indexFold(s, 0, needle)
	return k >= 0
}

// skipSpacesTabs returns the end of the run of spaces and tabs at i.
func skipSpacesTabs(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return i
}

// spacesTabs is `[ \t]+`: the end of a non-empty run of spaces and tabs at i.
func spacesTabs(s string, i int) (int, bool) {
	end := skipSpacesTabs(s, i)
	return end, end > i
}

// withoutLeadingViewInBrowser drops a "View in browser", "View online", "View this email in your browser" or "View it
// in your browser" line opening the text, ended by `.`, `|` or `:`, a line break, the link it offers or the end. It is
// Swift's `\A\s*view[ \t]+(?:(?:this[ \t]+(?:e-?mail|message)|it)[ \t]+)?(?:in[ \t]+(?:your[ \t]+|a[ \t]+)?browser|online)`
// `[ \t]*(?:[.|:]+|(?=[\r\n])|(?=[\[<(]?\s*(?:https?://|www\.))|\z)`, case-insensitive with ICU's full case folding.
func withoutLeadingViewInBrowser(s string) string {
	i, ok := matchFold(s, skipSpaces(s, 0), "view")
	if !ok {
		return s
	}
	if i, ok = spacesTabs(s, i); !ok {
		return s
	}
	if object, ok := viewObject(s, i); ok {
		if end, ok := viewWhere(s, object); ok {
			return s[end:]
		}
	}
	if end, ok := viewWhere(s, i); ok {
		return s[end:]
	}
	return s
}

// viewObject is `(?:this[ \t]+(?:e-?mail|message)|it)[ \t]+`.
func viewObject(s string, i int) (int, bool) {
	if j, ok := matchFold(s, i, "this"); ok {
		if j, ok = spacesTabs(s, j); ok {
			k, ok := matchFold(s, j, "e")
			if ok {
				if strings.HasPrefix(s[k:], "-") {
					if m, ok := matchFold(s, k+1, "mail"); ok {
						if end, ok := spacesTabs(s, m); ok {
							return end, true
						}
					}
				}
				if m, ok := matchFold(s, k, "mail"); ok {
					if end, ok := spacesTabs(s, m); ok {
						return end, true
					}
				}
			}
			if m, ok := matchFold(s, j, "message"); ok {
				if end, ok := spacesTabs(s, m); ok {
					return end, true
				}
			}
		}
	}
	if j, ok := matchFold(s, i, "it"); ok {
		return spacesTabs(s, j)
	}
	return 0, false
}

// viewWhere is `(?:in[ \t]+(?:your[ \t]+|a[ \t]+)?browser|online)` and the ending after it.
func viewWhere(s string, i int) (int, bool) {
	if j, ok := matchFold(s, i, "in"); ok {
		if j, ok = spacesTabs(s, j); ok {
			for _, article := range [...]string{"your", "a"} {
				if k, ok := matchFold(s, j, article); ok {
					if k, ok = spacesTabs(s, k); ok {
						if m, ok := matchFold(s, k, "browser"); ok {
							if end, ok := viewEnding(s, m); ok {
								return end, true
							}
						}
					}
				}
			}
			if m, ok := matchFold(s, j, "browser"); ok {
				if end, ok := viewEnding(s, m); ok {
					return end, true
				}
			}
		}
	}
	if m, ok := matchFold(s, i, "online"); ok {
		return viewEnding(s, m)
	}
	return 0, false
}

// viewEnding is `[ \t]*(?:[.|:]+|(?=[\r\n])|(?=[\[<(]?\s*(?:https?://|www\.))|\z)`. The greedy `[ \t]*` decides:
// backing off it only puts spaces or tabs in front of the same choices.
func viewEnding(s string, i int) (int, bool) {
	i = skipSpacesTabs(s, i)
	if i == len(s) {
		return i, true
	}
	if end := i; strings.IndexByte(".|:", s[end]) >= 0 {
		for end < len(s) && strings.IndexByte(".|:", s[end]) >= 0 {
			end++
		}
		return end, true
	}
	if s[i] == '\r' || s[i] == '\n' {
		return i, true
	}
	j := i
	if s[j] == '[' || s[j] == '<' || s[j] == '(' {
		j++
	}
	if startsLink(s, skipSpaces(s, j)) {
		return i, true
	}
	return 0, false
}

// collapse makes every whitespace run (ICU's \s, which takes in VT and NEL) one space, drops a run of invisible
// characters (\p{Cf}, U+034F) standing between spaces or the text's ends, and trims.
func collapse(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	invisible := false
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c == ' ' || (c >= '\t' && c <= '\r') {
				b.WriteByte(' ')
				i = skipSpaces(s, i)
				continue
			}
			b.WriteByte(c)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if isSpace(r) {
			b.WriteByte(' ')
			i = skipSpaces(s, i)
			continue
		}
		invisible = invisible || isInvisible(r)
		b.WriteString(s[i : i+size])
		i += size
	}
	spaced := b.String()
	if !invisible {
		return trimSwiftWhitespaces(spaced)
	}
	return trimSwiftWhitespaces(withoutInvisibleWords(spaced))
}

// withoutInvisibleWords is `(?<![^ ])[\p{Cf}\u034F]+(?![^ ])` → "" then ` {2,}` → " " over single-spaced text: a word
// made only of invisible characters goes, and the spaces around it merge.
func withoutInvisibleWords(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for start := 0; start <= len(s); {
		end := strings.IndexByte(s[start:], ' ')
		if end < 0 {
			end = len(s)
		} else {
			end += start
		}
		word := s[start:end]
		if !invisibleOnly(word) {
			b.WriteString(word)
		}
		if end < len(s) && (b.Len() == 0 || !strings.HasSuffix(b.String(), " ")) {
			b.WriteByte(' ')
		}
		start = end + 1
	}
	return b.String()
}

func invisibleOnly(word string) bool {
	if word == "" {
		return false
	}
	for _, r := range word {
		if !isInvisible(r) {
			return false
		}
	}
	return true
}

// openingTagNames are the tags that make text markup when one opens it (followed by whitespace, / or >).
var openingTagNames = [...]string{
	"html", "head", "body", "meta", "style", "title", "div", "span", "p", "table", "tbody", "tr", "td", "center",
	"font", "a", "img", "br", "h1", "h2", "h3", "h4", "h5", "h6", "ul", "ol", "section", "article", "header", "b",
	"strong", "i", "em",
}

// isMarkup says whether text opens with an HTML tag (in its first 200 characters): Swift's
// MailPreviewNormalizer.isMarkup. A bare link such as `<https://example.com>` does not.
func isMarkup(text string) bool {
	if strings.IndexByte(text, '<') < 0 {
		return false
	}
	head := prefixGraphemes(text, 200)
	i := skipSpaces(head, 0)
	if i >= len(head) || head[i] != '<' {
		return false
	}
	i++
	if _, ok := matchFold(head, i, "!doctype"); ok || strings.HasPrefix(head[i:], "!--") {
		return true
	}
	for _, name := range openingTagNames {
		if end, ok := matchFold(head, i, name); ok && end < len(head) {
			if r, _ := utf8.DecodeRuneInString(head[end:]); r == '/' || r == '>' || isSpace(r) {
				return true
			}
		}
	}
	return false
}

// unfinishedNames are the elements whose unclosed opening runs to the end of a cut-off preview.
var unfinishedNames = [...]string{"style", "script", "head", "title"}

// readableTextInMarkup is the text of markup that may have been cut at a stored preview's limit: an element among
// unfinishedNames that is never closed goes to the end (`(?is)<(style|script|head|title)\b(?:(?!</\1\s*>).)*\z`), so
// does a tag cut before its '>' (`(?s)<[^>]*\z`), and the rest is HTMLText.
func readableTextInMarkup(markup string) string {
	// The start of the last `</name\s*>` for each name: an opening is unclosed when none starts after its name.
	var lastClose [len(unfinishedNames)]int
	for n := range lastClose {
		lastClose[n] = -1
	}
	for from := 0; ; {
		k := strings.Index(markup[from:], "</")
		if k < 0 {
			break
		}
		at := from + k
		for n, name := range unfinishedNames {
			if end, ok := matchFold(markup, at+2, name); ok {
				if end = skipSpaces(markup, end); end < len(markup) && markup[end] == '>' {
					lastClose[n] = at
				}
			}
		}
		from = at + 1
	}
	cut := -1
	for from := 0; cut < 0; {
		k := strings.IndexByte(markup[from:], '<')
		if k < 0 {
			break
		}
		at := from + k
		for n, name := range unfinishedNames {
			if end, ok := matchFold(markup, at+1, name); ok && wordBoundaryAfterWord(markup, end) && lastClose[n] < end {
				cut = at
				break
			}
		}
		from = at + 1
	}
	if cut >= 0 {
		markup = markup[:cut]
	}
	lastGT := strings.LastIndexByte(markup, '>')
	if lt := strings.IndexByte(markup[lastGT+1:], '<'); lt >= 0 {
		markup = markup[:lastGT+1+lt]
	}
	return HTMLText(markup)
}

// MessagePreview is the list preview a stored message gets: its plain part's (Preview), else, when that previews as
// nothing and the message has HTML, what its HTML reads (HTMLText). A message sent only as HTML (no text/plain part)
// previews as its text rather than as nothing.
func MessagePreview(text, html string, limit int) string {
	preview := Preview(text, limit)
	if preview != "" || strings.TrimSpace(html) == "" {
		return preview
	}
	return Preview(HTMLText(html), limit)
}
