package compose

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Canonicalize is MarkdownEmailRenderer.canonicalize: LF line endings, each line trimmed of spaces and tabs, and
// no blank lines at either end.
func Canonicalize(markdown string) string {
	text := strings.ReplaceAll(strings.ReplaceAll(markdown, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = trimSwift(line, isWhitespaces)
	}
	return trimSwift(strings.Join(lines, "\n"), isNewlines)
}

// MarkdownPlainText is MarkdownEmailRenderer.plainText(from:).
func MarkdownPlainText(markdown string) string {
	lines := strings.Split(Canonicalize(markdown), "\n")
	out := make([]string, 0, len(lines))
	for _, value := range lines {
		if hasCharPrefix(value, "```") {
			continue
		}
		if hasCharPrefix(value, "> ") {
			value = dropChars(value, 2)
		}
		// A link's destination is kept as written: it is set aside (U+FFFF n U+FFFF) while the markers are
		// stripped, so a * or a backtick in it stays.
		var destinations []string
		value = replaceLinks(value, func(label, url string) string {
			destinations = append(destinations, url)
			return label + " <\uFFFF" + strconv.Itoa(len(destinations)-1) + "\uFFFF>"
		})
		value = strings.ReplaceAll(value, "**", "")
		value = strings.ReplaceAll(value, "`", "")
		value = replaceItalic(value, func(inner string) string { return inner })
		for i, destination := range destinations {
			value = strings.ReplaceAll(value, "<\uFFFF"+strconv.Itoa(i)+"\uFFFF>", "<"+destination+">")
		}
		out = append(out, value)
	}
	return strings.Join(out, "\n")
}

const quoteOpen = `<blockquote type="cite" style="margin:0 0 0 0.8ex;border-left:1px solid #ccc;padding-left:1ex">`

type quotedLine struct {
	depth int
	text  string
}

// MarkdownHTML is MarkdownEmailRenderer.html(from:): the HTML part of a Markdown draft.
func MarkdownHTML(markdown string) string {
	var output []string
	listKind := ""
	codeBlock := false
	var paragraph []string
	var quote []quotedLine

	closeList := func() {
		if listKind != "" {
			output = append(output, "</"+listKind+">")
			listKind = ""
		}
	}
	closeParagraph := func() {
		if len(paragraph) > 0 {
			output = append(output, "<p>"+strings.Join(paragraph, "<br>\n")+"</p>")
			paragraph = nil
		}
	}
	closeQuote := func() {
		if len(quote) > 0 {
			output = append(output, quoteHTML(quote))
			quote = nil
		}
	}

	for _, line := range strings.Split(Canonicalize(markdown), "\n") {
		if !codeBlock {
			if q, ok := quoteLine(line); ok {
				closeParagraph()
				closeList()
				quote = append(quote, q)
				continue
			}
		}
		closeQuote()
		if hasCharPrefix(line, "```") {
			closeParagraph()
			closeList()
			if codeBlock {
				output = append(output, "</code></pre>")
			} else {
				output = append(output, "<pre><code>")
			}
			codeBlock = !codeBlock
			continue
		}
		if codeBlock {
			output = append(output, escapeHTML(line))
			continue
		}
		if line == "" {
			closeParagraph()
			closeList()
			continue
		}
		if kind, text, ok := listItem(line); ok {
			closeParagraph()
			if listKind != kind {
				closeList()
				listKind = kind
				output = append(output, "<"+kind+">")
			}
			output = append(output, "<li>"+inlineHTML(text)+"</li>")
			continue
		}
		closeList()
		paragraph = append(paragraph, inlineHTML(line))
	}
	closeParagraph()
	closeQuote()
	closeList()
	if codeBlock {
		output = append(output, "</code></pre>")
	}
	return strings.Join(output, "\n")
}

// quoteLine is a quoted line's depth and text: ">" or "> text", nested as "> > text" or ">> text".
func quoteLine(line string) (quotedLine, bool) {
	rest := line
	depth := 0
	for hasCharPrefix(rest, ">") {
		after := dropChars(rest, 1)
		if !(after == "" || hasCharPrefix(after, " ") || hasCharPrefix(after, ">")) {
			break
		}
		depth++
		if hasCharPrefix(after, " ") {
			after = dropChars(after, 1)
		}
		rest = after
	}
	return quotedLine{depth: depth, text: rest}, depth > 0
}

func quoteHTML(lines []quotedLine) string {
	var html strings.Builder
	depth := 0
	var paragraph []string
	closeParagraph := func() {
		if len(paragraph) > 0 {
			html.WriteString("<p>" + strings.Join(paragraph, "<br>\n") + "</p>")
			paragraph = nil
		}
	}
	for _, line := range lines {
		if line.depth != depth {
			closeParagraph()
			for depth < line.depth {
				html.WriteString(quoteOpen)
				depth++
			}
			for depth > line.depth {
				html.WriteString("</blockquote>")
				depth--
			}
		}
		if line.text == "" {
			closeParagraph()
		} else {
			paragraph = append(paragraph, escapeHTML(line.text))
		}
	}
	closeParagraph()
	html.WriteString(strings.Repeat("</blockquote>", depth))
	return html.String()
}

// listItem is "- " / "* " (ul) or `^\d+\.\s+(.+)$` (ol; ICU \d, \s, `.` and `$`).
func listItem(line string) (kind, text string, ok bool) {
	if hasCharPrefix(line, "- ") || hasCharPrefix(line, "* ") {
		return "ul", dropChars(line, 2), true
	}
	i := 0
	for i < len(line) {
		r, size := utf8.DecodeRuneInString(line[i:])
		if !unicode.Is(unicode.Nd, r) {
			break
		}
		i += size
	}
	if i == 0 || i >= len(line) || line[i] != '.' {
		return "", "", false
	}
	i++
	var spaceEnds []int // the end of each \s+ length, shortest first
	for i < len(line) {
		r, size := utf8.DecodeRuneInString(line[i:])
		if !isICUSpace(r) {
			break
		}
		i += size
		spaceEnds = append(spaceEnds, i)
	}
	// \s+ is greedy and gives back one character at a time until (.+)$ matches.
	for k := len(spaceEnds) - 1; k >= 0; k-- {
		if text, ok := dotPlusToEnd(line[spaceEnds[k]:]); ok {
			return "ol", text, true
		}
	}
	return "", "", false
}

// dotPlusToEnd matches `(.+)$` at the start of s: one or more characters that aren't line terminators, then the
// end, or a final line terminator (CR LF counts as one) at the end.
func dotPlusToEnd(s string) (string, bool) {
	end := len(s)
	for i, r := range s {
		if isICULineTerminator(r) {
			end = i
			break
		}
	}
	if end == 0 {
		return "", false
	}
	rest := s[end:]
	if rest == "" || rest == "\r\n" {
		return s[:end], true
	}
	if r, size := utf8.DecodeRuneInString(rest); size == len(rest) && isICULineTerminator(r) {
		return s[:end], true
	}
	return "", false
}

func inlineHTML(text string) string {
	value := escapeHTML(text)
	// A link's destination is taken verbatim: it is set aside as <n> (a < the escaped line can't hold otherwise)
	// while the emphasis and code passes run, so a * or a backtick in it stays one, and it is escaped once, for the
	// attribute.
	var destinations []string
	value = replaceLinks(value, func(label, escapedURL string) string {
		url := unescapeHTML(escapedURL)
		if !allowedLink(url) {
			return label
		}
		destinations = append(destinations, strings.ReplaceAll(escapeHTML(url), `"`, "&quot;"))
		return `<a href="<` + strconv.Itoa(len(destinations)-1) + `>">` + label + "</a>"
	})
	value = replaceDelimited(value, "**", func(inner string) string { return "<strong>" + inner + "</strong>" })
	value = replaceItalic(value, func(inner string) string { return "<em>" + inner + "</em>" })
	value = replaceDelimited(value, "`", func(inner string) string { return "<code>" + inner + "</code>" })
	for i, destination := range destinations {
		value = strings.ReplaceAll(value, `"<`+strconv.Itoa(i)+`>"`, `"`+destination+`"`)
	}
	return value
}

// unescapeHTML undoes escapeHTML: the text as written.
func unescapeHTML(value string) string {
	value = strings.ReplaceAll(value, "&lt;", "<")
	value = strings.ReplaceAll(value, "&gt;", ">")
	return strings.ReplaceAll(value, "&amp;", "&")
}

func escapeHTML(value string) string {
	value = strings.ReplaceAll(value, "&", "&amp;")
	value = strings.ReplaceAll(value, "<", "&lt;")
	return strings.ReplaceAll(value, ">", "&gt;")
}

// replaceLinks replaces each `\[([^\]]+)\]\(([^\s)]+)\)` match, left to right.
func replaceLinks(value string, replacement func(label, url string) string) string {
	var out strings.Builder
	last := 0
	for i := 0; i < len(value); {
		if value[i] != '[' {
			i++
			continue
		}
		labelEnd := strings.IndexByte(value[i+1:], ']')
		if labelEnd <= 0 {
			i++
			continue
		}
		labelEnd += i + 1
		if labelEnd+1 >= len(value) || value[labelEnd+1] != '(' {
			i++
			continue
		}
		urlStart := labelEnd + 2
		urlEnd := urlStart
		for urlEnd < len(value) {
			r, size := utf8.DecodeRuneInString(value[urlEnd:])
			if r == ')' || isICUSpace(r) {
				break
			}
			urlEnd += size
		}
		if urlEnd == urlStart || urlEnd >= len(value) || value[urlEnd] != ')' {
			i++
			continue
		}
		out.WriteString(value[last:i])
		out.WriteString(replacement(value[i+1:labelEnd], value[urlStart:urlEnd]))
		i = urlEnd + 1
		last = i
	}
	out.WriteString(value[last:])
	return out.String()
}

// replaceDelimited replaces each `D([^c]+)D` match (c is the delimiter's character), left to right.
func replaceDelimited(value, delimiter string, replacement func(string) string) string {
	c := delimiter[0]
	var out strings.Builder
	last := 0
	for i := 0; i < len(value); {
		if !strings.HasPrefix(value[i:], delimiter) {
			i++
			continue
		}
		start := i + len(delimiter)
		end := start
		for end < len(value) && value[end] != c {
			end++
		}
		if end == start || !strings.HasPrefix(value[end:], delimiter) {
			i++
			continue
		}
		out.WriteString(value[last:i])
		out.WriteString(replacement(value[start:end]))
		i = end + len(delimiter)
		last = i
	}
	out.WriteString(value[last:])
	return out.String()
}

// replaceItalic replaces each `(?<!\*)\*([^*]+)\*` match, left to right; the lookbehind reads the original text.
func replaceItalic(value string, replacement func(string) string) string {
	var out strings.Builder
	last := 0
	for i := 0; i < len(value); {
		if value[i] != '*' || (i > 0 && value[i-1] == '*') {
			i++
			continue
		}
		start := i + 1
		end := start
		for end < len(value) && value[end] != '*' {
			end++
		}
		if end == start || end >= len(value) {
			i++
			continue
		}
		out.WriteString(value[last:i])
		out.WriteString(replacement(value[start:end]))
		i = end + 1
		last = i
	}
	out.WriteString(value[last:])
	return out.String()
}

// allowedLink is MarkdownEmailRenderer.allowedLink: URLComponents(string:) parses it and its scheme is https, http
// or mailto. Foundation percent-encodes what a URL can't hold, so the parse fails only on a broken authority: a host
// character outside RFC 3986's reg-name or an IP literal, an unclosed [, or a port that isn't digits.
func allowedLink(value string) bool {
	colon := strings.IndexAny(value, ":/?#")
	if colon <= 0 || value[colon] != ':' {
		return false
	}
	scheme := value[:colon]
	if !isAlpha(scheme[0]) {
		return false
	}
	for i := 1; i < len(scheme); i++ {
		c := scheme[i]
		if !(isAlpha(c) || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	switch strings.ToLower(scheme) {
	case "https", "http", "mailto":
	default:
		return false
	}
	rest := value[colon+1:]
	if !strings.HasPrefix(rest, "//") {
		return true
	}
	authority := rest[2:]
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	host, port := authority, ""
	if strings.HasPrefix(authority, "[") {
		closeIndex := strings.IndexByte(authority, ']')
		if closeIndex < 0 {
			return false
		}
		host = authority[1:closeIndex]
		after := authority[closeIndex+1:]
		if after != "" {
			if after[0] != ':' {
				return false
			}
			port = after[1:]
		}
		for i := 0; i < len(host); i++ {
			c := host[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' || c == ':' || c == '.') {
				return false
			}
		}
	} else {
		if colonIndex := strings.LastIndexByte(authority, ':'); colonIndex >= 0 {
			host, port = authority[:colonIndex], authority[colonIndex+1:]
		}
		for _, r := range host {
			if r < utf8.RuneSelf && !(isAlpha(byte(r)) || r >= '0' && r <= '9' || strings.ContainsRune("-._~!$&'()*+,;=%", r)) {
				return false
			}
		}
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	return true
}

func isAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
