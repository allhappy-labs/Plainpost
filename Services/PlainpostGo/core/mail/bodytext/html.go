package bodytext

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// HTMLText is the text a person reads in an HTML body: Swift's EmailBodyRenderer.render(.html(html)).safeText.
// Comments and merge-tag lines go, then unsafe markup (scripts, frames, plugins, refreshes, base and link tags,
// event handlers, javascript: URLs), then style elements and images; block ends become line breaks, every other
// tag goes, the minimal entity set decodes and whitespace is normalised per line.
func HTMLText(html string) string {
	safe := removeUnsafeMarkup(cleanGeneratedMarkup(html))
	return normalizeDisplayWhitespace(decodeMinimalEntities(textOnly(safe)))
}

// PlainText is the display text of a plain-text body: Swift's EmailBodyRenderer.render(.plainText(text)).safeText.
// Comments and merge-tag lines go and whitespace is normalised per line; markup stays.
func PlainText(text string) string {
	return normalizeDisplayWhitespace(cleanGeneratedMarkup(text))
}

// SearchableBodyText is the body text search indexes (Swift's SQLiteMailSearchProjectionWriter.searchableBodyText):
// the plain part as stored when it is non-empty, else the HTML's text. An absent HTML part is "".
func SearchableBodyText(bodyText, bodyHTML string) string {
	if bodyText != "" || bodyHTML == "" {
		return bodyText
	}
	return HTMLText(bodyHTML)
}

var (
	commentPattern  = regexp.MustCompile(`(?s)<!--.*?-->`)
	mergeTagPattern = regexp.MustCompile(`\*\|[^|]+\|\*`)
	paragraphEnd    = regexp.MustCompile(`(?i)</p[` + spaceClass + `]*>`)
	lineEnd         = regexp.MustCompile(`(?i)</(?:div|li|tr)[` + spaceClass + `]*>`)
	lineBreak       = regexp.MustCompile(`(?i)<br[` + spaceClass + `]*/?>`)
	anyTag          = regexp.MustCompile(`<[^>]+>`)
)

// cleanGeneratedMarkup removes comments and merge tags (Swift's Rule.generatedMarkup). A stylesheet wrapped in a
// comment loses only the comment's markers.
func cleanGeneratedMarkup(s string) string {
	if strings.Contains(s, "<!--") {
		s = unwrapStyleComments(s)
		s = commentPattern.ReplaceAllLiteralString(s, "")
	}
	if strings.Contains(s, "*|") {
		s = removeMergeTagLines(s)
		s = mergeTagPattern.ReplaceAllLiteralString(s, "")
	}
	return s
}

// unwrapStyleComments is `(?is)(<style\b[^>]*>\s*)<!--((?:(?!</style)(?!<!--).)*?)-->(\s*</style)` → "$1$2$3".
func unwrapStyleComments(s string) string {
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
			break // no later <style has a '>' either
		}
		open := skipSpaces(s, p+gt+1)
		if !strings.HasPrefix(s[open:], "<!--") {
			continue
		}
		body := open + 4
		end := -1
		closeAt := -1
		for pos := body; pos <= len(s); {
			if strings.HasPrefix(s[pos:], "-->") {
				if e, ok := matchFold(s, skipSpaces(s, pos+3), "</style"); ok {
					closeAt, end = pos, e
					break
				}
			}
			if pos == len(s) {
				break
			}
			if _, ok := matchFold(s, pos, "</style"); ok || strings.HasPrefix(s[pos:], "<!--") {
				break
			}
			_, size := utf8.DecodeRuneInString(s[pos:])
			pos += size
		}
		if end < 0 {
			continue
		}
		b.WriteString(s[last:open])
		b.WriteString(s[body:closeAt])
		b.WriteString(s[closeAt+3 : end])
		last, from = end, end
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// lineTerminatorEnd returns the end of the line starting at i (the position of its terminator, or len(s)).
func lineTerminatorEnd(s string, i int) int {
	for i < len(s) {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= '\n' && c <= '\r' {
				return i
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if isLineTerminator(r) {
			return i
		}
		i += size
	}
	return i
}

// removeMergeTagLines is `(?im)^.*\*\|[^|]+\|\*.*$` → "": a line holding a merge tag goes whole, through the end
// of the line where the tag closes (`[^|]+` crosses lines).
func removeMergeTagLines(s string) string {
	var b strings.Builder
	last := 0
	lineStart := 0
	for lineStart <= len(s) {
		lineStop := lineTerminatorEnd(s, lineStart)
		matchEnd := -1
		// `.*` is greedy: the last "*|" on the line is tried first.
		for q := strings.LastIndex(s[lineStart:lineStop], "*|"); q >= 0; q = strings.LastIndex(s[lineStart:lineStart+q], "*|") {
			tag := lineStart + q + 2
			if tag >= len(s) || s[tag] == '|' {
				continue
			}
			bar := strings.IndexByte(s[tag:], '|')
			if bar < 0 {
				continue
			}
			if closeAt := tag + bar; closeAt+1 < len(s) && s[closeAt+1] == '*' {
				matchEnd = lineTerminatorEnd(s, closeAt+2)
				break
			}
		}
		next := lineStop
		if matchEnd >= 0 {
			b.WriteString(s[last:lineStart])
			last = matchEnd
			next = matchEnd
		}
		if next >= len(s) {
			break
		}
		_, size := utf8.DecodeRuneInString(s[next:])
		lineStart = next + size
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// removeUnsafeMarkup is Swift's Rule.unsafeMarkup, pass for pass.
func removeUnsafeMarkup(s string) string {
	if !strings.Contains(s, "<") && !strings.Contains(s, "=") {
		return s
	}
	s = removeElements(s, "<script", "</script>")
	s = removeElements(s, "<iframe", "</iframe>")
	s = removeElements(s, "<object", "</object>")
	s = removeTags(s, "<embed")
	s = removeMetaRefresh(s)
	s = removeTags(s, "<base")
	s = removeTags(s, "<link")
	s = removeHandlers(s, true)
	s = removeHandlers(s, false)
	return neutralizeJavaScriptURLs(s)
}

// textOnly is Swift's Rule.textOnly: styles and images go, block ends become line breaks, every tag goes.
func textOnly(s string) string {
	if !strings.Contains(s, "<") {
		return s
	}
	s = removeElements(s, "<style", "</style>")
	s = removeTags(s, "<img")
	s = paragraphEnd.ReplaceAllLiteralString(s, "\n\n")
	s = lineEnd.ReplaceAllLiteralString(s, "\n")
	s = lineBreak.ReplaceAllLiteralString(s, "\n")
	return anyTag.ReplaceAllLiteralString(s, "")
}

// removeElements is `(?is)<name\b[^>]*>.*?</name>` → "", open being "<name" and closing "</name>".
func removeElements(s, open, closing string) string {
	var b strings.Builder
	last, from := 0, 0
	for {
		k, p := indexFold(s, from, open)
		if k < 0 {
			break
		}
		from = k + 1
		if !wordBoundaryAfterWord(s, p) {
			continue
		}
		gt := strings.IndexByte(s[p:], '>')
		if gt < 0 {
			break // no later candidate has a '>' either
		}
		c, e := indexFold(s, p+gt+1, closing)
		if c < 0 {
			break // no later candidate has a closing tag either
		}
		b.WriteString(s[last:k])
		last, from = e, e
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// removeTags is `(?is)<name\b[^>]*>` → "".
func removeTags(s, open string) string {
	var b strings.Builder
	last, from := 0, 0
	for {
		k, p := indexFold(s, from, open)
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
		b.WriteString(s[last:k])
		last, from = p+gt+1, p+gt+1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// removeMetaRefresh is `(?is)<meta\b[^>]*http-equiv\s*=\s*["']?refresh["']?[^>]*>` → "".
func removeMetaRefresh(s string) string {
	var b strings.Builder
	last, from := 0, 0
	for {
		k, p := indexFold(s, from, "<meta")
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
		tag := s[:p+gt] // the attributes end at the first '>'
		refresh := false
		for at := p; !refresh; {
			h, e := indexFold(tag, at, "http-equiv")
			if h < 0 {
				break
			}
			at = h + 1
			i := skipSpaces(tag, e)
			if i >= len(tag) || tag[i] != '=' {
				continue
			}
			i = skipSpaces(tag, i+1)
			if i < len(tag) && (tag[i] == '"' || tag[i] == '\'') {
				i++
			}
			_, refresh = matchFold(tag, i, "refresh")
		}
		if !refresh {
			continue
		}
		b.WriteString(s[last:k])
		last, from = p+gt+1, p+gt+1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// isHandlerLetter is `[a-z]` under ICU's (?i): ASCII letters, the long s and the Kelvin sign.
func isHandlerLetter(r rune) bool {
	return (r|0x20 >= 'a' && r|0x20 <= 'z') || r == 0x017F || r == 0x212A
}

// removeHandlers is `(?is)(?<!\s)\s+on[a-z]+\s*=\s*(["']).*?\1` → "" (quoted) or
// `(?is)(?<!\s)\s+on[a-z]+\s*=\s*[^\s>]+` → "" (unquoted). A match starts only at the start of a whitespace run.
func removeHandlers(s string, quoted bool) string {
	var b strings.Builder
	last := 0
	noCloser := [2]bool{} // no '"' / '\'' after the current position: every later quoted match fails too
	previousSpace := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !isSpace(r) || previousSpace {
			previousSpace = isSpace(r)
			i += size
			continue
		}
		runEnd := skipSpaces(s, i)
		previousSpace = true
		end := matchHandler(s, runEnd, quoted, &noCloser)
		if end < 0 {
			i = runEnd
			continue
		}
		b.WriteString(s[last:i])
		last, i = end, end
		previousSpace = false // the match ends after a non-space character
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// matchHandler matches `on[a-z]+\s*=\s*` and the value at i, returning the match end or -1.
func matchHandler(s string, i int, quoted bool, noCloser *[2]bool) int {
	i, ok := matchFold(s, i, "on")
	if !ok {
		return -1
	}
	letters := 0
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !isHandlerLetter(r) {
			break
		}
		i += size
		letters++
	}
	if letters == 0 {
		return -1
	}
	i = skipSpaces(s, i)
	if i >= len(s) || s[i] != '=' {
		return -1
	}
	i = skipSpaces(s, i+1)
	if i >= len(s) {
		return -1
	}
	if quoted {
		quote := s[i]
		if quote != '"' && quote != '\'' {
			return -1
		}
		slot := 0
		if quote == '\'' {
			slot = 1
		}
		if noCloser[slot] {
			return -1
		}
		closeAt := strings.IndexByte(s[i+1:], quote)
		if closeAt < 0 {
			noCloser[slot] = true
			return -1
		}
		return i + 1 + closeAt + 1
	}
	start := i
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == '>' || isSpace(r) {
			break
		}
		i += size
	}
	if i == start {
		return -1
	}
	return i
}

// neutralizeJavaScriptURLs is `(?is)(href|src)\s*=\s*(["'])\s*javascript:[^"']*\2` → `$1="#"`.
func neutralizeJavaScriptURLs(s string) string {
	if !strings.Contains(s, ":") {
		return s
	}
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !mayStartFold(c, "href") && !mayStartFold(c, "src") || (c >= 0x80 && !utf8.RuneStart(c)) {
			continue
		}
		nameEnd, ok := matchFold(s, i, "href")
		if !ok {
			if nameEnd, ok = matchFold(s, i, "src"); !ok {
				continue
			}
		}
		j := skipSpaces(s, nameEnd)
		if j >= len(s) || s[j] != '=' {
			continue
		}
		j = skipSpaces(s, j+1)
		if j >= len(s) || (s[j] != '"' && s[j] != '\'') {
			continue
		}
		quote := s[j]
		j, ok = matchFold(s, skipSpaces(s, j+1), "javascript:")
		if !ok {
			continue
		}
		q := strings.IndexAny(s[j:], `"'`)
		if q < 0 || s[j+q] != quote {
			continue
		}
		b.WriteString(s[last:nameEnd])
		b.WriteString(`="#"`)
		last = j + q + 1
		i = last - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// decodeMinimalEntities decodes &nbsp; &amp; &lt; &gt; &quot; &#39;, one after another, as Swift does.
func decodeMinimalEntities(s string) string {
	if !strings.Contains(s, "&") {
		return s
	}
	for _, entity := range [...][2]string{{"&nbsp;", " "}, {"&amp;", "&"}, {"&lt;", "<"}, {"&gt;", ">"}, {"&quot;", `"`}, {"&#39;", "'"}} {
		s = replaceUnlessExtended(s, entity[0], entity[1])
	}
	return s
}

// normalizeDisplayWhitespace turns CRLF into LF, collapses spaces and tabs within each line, keeps at most one blank
// line in a row and drops leading and trailing blank lines. A space or tab is a separator only as a character of its
// own: one carrying a combining mark is text.
func normalizeDisplayWhitespace(s string) string {
	s = replaceUnlessExtended(s, "\r\n", "\n")
	var b strings.Builder
	b.Grow(len(s))
	var line []byte
	started, blankPending := false, false
	for {
		raw := s
		k := strings.IndexByte(s, '\n')
		if k >= 0 {
			raw, s = s[:k], s[k+1:]
		}
		line = collapseLine(line[:0], raw)
		if len(line) == 0 {
			blankPending = started
		} else {
			if started {
				b.WriteByte('\n')
				if blankPending {
					b.WriteByte('\n')
				}
			}
			b.Write(line)
			started, blankPending = true, false
		}
		if k < 0 {
			return b.String()
		}
	}
}

// collapseLine appends the words of line (split on space and tab characters, empty words dropped) to dst, joined
// with one space.
func collapseLine(dst []byte, line string) []byte {
	write := func(word string) {
		if word == "" {
			return
		}
		if len(dst) > 0 {
			dst = append(dst, ' ')
		}
		dst = append(dst, word...)
	}
	ascii := true
	for i := 0; i < len(line); i++ {
		if line[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	start := 0
	if ascii {
		for i := 0; i < len(line); i++ {
			if line[i] == ' ' || line[i] == '\t' {
				write(line[start:i])
				start = i + 1
			}
		}
		write(line[start:])
		return dst
	}
	state := -1
	for i := 0; i < len(line); {
		var cluster string
		cluster, _, _, state = uniseg.FirstGraphemeClusterInString(line[i:], state)
		if cluster == " " || cluster == "\t" {
			write(line[start:i])
			start = i + len(cluster)
		}
		i += len(cluster)
	}
	write(line[start:])
	return dst
}
