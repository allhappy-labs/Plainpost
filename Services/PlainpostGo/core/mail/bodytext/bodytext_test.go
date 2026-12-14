package bodytext

import (
	"strings"
	"testing"
	"time"
)

func TestPrefixGraphemes(t *testing.T) {
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{"abc", 0, ""},
		{"abc", -1, ""},
		{"abc", 5, "abc"},
		{"a\r\nb", 2, "a\r\n"},
		{"aéx", 2, "aé"},
		{"\U0001F1E9\U0001F1EA\U0001F1EB\U0001F1F7", 1, "\U0001F1E9\U0001F1EA"},
		{"xx\U0001F44D\U0001F3FDy", 3, "xx\U0001F44D\U0001F3FD"},
	} {
		if got := prefixGraphemes(tc.in, tc.n); got != tc.want {
			t.Errorf("prefixGraphemes(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}

func TestMatchFoldFullCaseFolding(t *testing.T) {
	for _, tc := range []struct {
		text, needle string
		want         bool
	}{
		{"MESSAGE", "message", true},
		{"meßage", "message", true},
		{"<ﬅyle", "<style", true},
		{"<ſcript", "<script", true},
		{"<linK", "<link", true},
		{"thiß", "this", false}, // the fold "ss" runs past the literal
		{"<styl", "<style", false},
	} {
		if _, got := matchFold(tc.text, 0, tc.needle); got != tc.want {
			t.Errorf("matchFold(%q, %q) = %v, want %v", tc.text, tc.needle, got, tc.want)
		}
	}
}

func TestReplaceUnlessExtended(t *testing.T) {
	if got := replaceUnlessExtended("a&amp;́&amp;b&amp;", "&amp;", "&"); got != "a&amp;́&b&" {
		t.Fatalf("got %q", got)
	}
}

// largeBody is a newsletter-shaped HTML body of about size bytes.
func largeBody(size int) string {
	var b strings.Builder
	b.WriteString(`<!DOCTYPE html><html><head><style type="text/css"><!-- .a { color: red; } --></style></head><body>`)
	for b.Len() < size {
		b.WriteString(`<table><tr><td class="x" onclick="go('a>b')"><p>Hello *|FNAME|*, here is the news &amp; more.</p>`)
		b.WriteString(`<a href="javascript:void(0)">Read</a> <img src="https://x.example/a.png"><br/>  ` + "‌ ͏ " + `</td></tr></table>`)
		b.WriteString("<!-- spacer --><div>Line\r\nwith \t tabs</div>\n\n\n")
	}
	b.WriteString(`</body></html>`)
	return b.String()
}

func within(t *testing.T, what string, limit time.Duration, fn func()) {
	t.Helper()
	start := time.Now()
	fn()
	elapsed := time.Since(start)
	t.Logf("%s: %v", what, elapsed)
	if elapsed > limit {
		t.Errorf("%s took %v, want under %v", what, elapsed, limit)
	}
}

// TestLargeBodiesAreFast runs every entry point over ~1 MB bodies, realistic and adversarial (unclosed elements,
// handlers without a closing quote, comment starts without an end, long whitespace runs), and checks that none
// is quadratic: each would take minutes if it were (each is linear: 4 MB takes about four times 1 MB). The limit
// leaves room for a loaded machine, and for -race, which slows these scans about tenfold.
func TestLargeBodiesAreFast(t *testing.T) {
	const size = 1 << 20
	limit := 5 * time.Second
	if raceEnabled {
		limit = 60 * time.Second
	}
	html := largeBody(size)
	within(t, "HTMLText", limit, func() { _ = HTMLText(html) })
	within(t, "Preview of markup", limit, func() { _ = Preview(html, DefaultPreviewLimit) })
	within(t, "PlainText", limit, func() { _ = PlainText(html) })
	within(t, "SearchableBodyText", limit, func() { _ = SearchableBodyText("", html) })
	plain := strings.Repeat("Hello there, see https://x.example/a?utm=1 and [image: logo] now.\n", size/64)
	within(t, "Preview of plain text", limit, func() { _ = Preview(plain, DefaultPreviewLimit) })

	adversarial := map[string]string{
		"unclosed scripts":   strings.Repeat("<script>x", size/9),
		"unclosed styles":    strings.Repeat("<style><!-- a ", size/14),
		"unclosed iframes":   strings.Repeat("<iframe ", size/8),
		"open tags":          strings.Repeat("<meta http-equiv ", size/17),
		"handlers no quote":  strings.Repeat(` onclick="x`, size/11),
		"handlers no value":  strings.Repeat(" onclick= ", size/10),
		"merge tags no end":  strings.Repeat("*|a\n", size/4),
		"merge tag openers":  strings.Repeat("*|", size/2),
		"javascript no end":  strings.Repeat(`href="javascript:`, size/17),
		"comment starts":     "<p>" + strings.Repeat("/* ", size/3) + "{",
		"selector words":     "<p>" + strings.Repeat("a ", size/2) + "{ x",
		"whitespace":         strings.Repeat(" \t \n", size/5),
		"invisible padding":  strings.Repeat("‌ ", size/4),
		"style elements":     "a { " + strings.Repeat("<style>", size/7),
		"unfinished element": "<div>" + strings.Repeat("<title", size/6),
		"entities":           strings.Repeat("&amp;́", size/7),
	}
	for name, body := range adversarial {
		within(t, name+" (HTMLText)", limit, func() { _ = HTMLText(body) })
		within(t, name+" (Preview)", limit, func() { _ = Preview(body, DefaultPreviewLimit) })
		within(t, name+" (PlainText)", limit, func() { _ = PlainText(body) })
	}
}

func BenchmarkHTMLText1MB(b *testing.B) {
	html := largeBody(1 << 20)
	b.SetBytes(int64(len(html)))
	for b.Loop() {
		_ = HTMLText(html)
	}
}

func BenchmarkPreview1MB(b *testing.B) {
	html := largeBody(1 << 20)
	b.SetBytes(int64(len(html)))
	for b.Loop() {
		_ = Preview(html, DefaultPreviewLimit)
	}
}

// TestMessagePreview: the plain part previews a message; an HTML-only one (or one whose plain part reads as nothing)
// previews as its HTML's text; no readable text at all is no preview.
func TestMessagePreview(t *testing.T) {
	for _, c := range []struct{ name, text, html, want string }{
		{"plain wins", "Hello there", "<p>Other</p>", "Hello there"},
		{"html only", "", "<style>.a{color:red}</style><div><a href=\"https://x.example\">Go to the app ↗</a></div><img src=\"https://x.example/p.gif\" width=\"1\" height=\"1\">", "Go to the app ↗"},
		{"blank plain", " \n ", "<p>From the HTML</p>", "From the HTML"},
		{"pixel only", "", "<img src=\"https://x.example/p.gif\">", ""},
		{"neither", "", "", ""},
	} {
		if got := MessagePreview(c.text, c.html, DefaultPreviewLimit); got != c.want {
			t.Errorf("%s: MessagePreview = %q, want %q", c.name, got, c.want)
		}
	}
}
