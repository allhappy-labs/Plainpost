//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Issue 91: the budget's string sizes are never under what encoding/json writes, and only \b and \f (six bytes
// here, two in newer releases) are over it.
func TestJSONStringBytesIsAtLeastEncodingJSON(t *testing.T) {
	random := rand.New(rand.NewSource(91))
	pieces := []string{"a", "é", "😀", "<", ">", "&", `"`, `\`, "\n", "\r", "\t", "\b", "\f", "\x00", "\x1f", " ",
		" ", "\xff", "\xc3", " ", "z"}
	for i := 0; i < 2000; i++ {
		var b strings.Builder
		for j := random.Intn(40); j > 0; j-- {
			b.WriteString(pieces[random.Intn(len(pieces))])
		}
		s := b.String()
		encoded, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		// Over only where releases differ: \b and \f (two or six bytes), an invalid byte (U+FFFD raw or escaped).
		slack := 4 * (strings.Count(s, "\b") + strings.Count(s, "\f"))
		for k := 0; k < len(s); {
			r, size := utf8.DecodeRuneInString(s[k:])
			if r == utf8.RuneError && size == 1 {
				slack += 3
			}
			k += size
		}
		if got := jsonStringBytes(s); got < len(encoded) || got > len(encoded)+slack {
			t.Fatalf("jsonStringBytes(%q) = %d, encoding/json wrote %d", s, got, len(encoded))
		}
	}
}

func TestCutUTF8KeepsWholeCharacters(t *testing.T) {
	for _, c := range []struct {
		s    string
		n    int
		want string
		cut  bool
	}{{"abc", 5, "abc", false}, {"abc", 3, "abc", false}, {"abcd", 3, "abc", true}, {"aé", 2, "a", true},
		{"aé", 3, "aé", false}, {"😀x", 3, "", true}, {"😀x", 4, "😀", true}} {
		got, cut := cutUTF8(c.s, c.n)
		if got != c.want || cut != c.cut || !utf8.ValidString(got) {
			t.Errorf("cutUTF8(%q, %d) = %q, %v; want %q, %v", c.s, c.n, got, cut, c.want, c.cut)
		}
	}
}

// Issue 91: KnowledgeSearch's excerpts carry at most bodyExcerptBytes of the plain body (whole characters) and no
// HTML, flag what they left out, and the budget leaves the lower-ranked candidates' IDs for a follow-up read.
func TestKnowledgeSearchExcerptsAndBudget(t *testing.T) {
	inbox := `\Inbox`
	html := "<p>" + strings.Repeat("flight details ", 2000) + "</p>"
	message := func(id, body string, bodyHTML *string) corpusMessage {
		thread := "thread-" + id
		return corpusMessage{ID: id, AccountID: "a1", ThreadID: &thread, From: "noreply@airline.example",
			Subject: "Flight to Lisbon " + id, Preview: "Your flight to Lisbon.", Body: body, BodyHTML: bodyHTML,
			Labels: []string{}, To: []string{"me@example.com"}, Cc: []string{}, Bcc: []string{},
			Attachments: []corpusAttachment{}, Identifiers: []string{}, SmartCategory: "travel",
			Memberships: []corpusMembership{{MailboxPath: "INBOX", UID: int64(len(id))}}}
	}
	long := strings.Repeat("Flight Lisbon é ", 4000) // 2-byte characters across the cut
	_, reader := openCorpusStore(t, []corpusMailbox{{ID: "mb-inbox", AccountID: "a1", Name: "Inbox", Path: "INBOX", SpecialUse: &inbox}},
		[]corpusMessage{message("k1", long, &html), message("k22", "Flight Lisbon, short.", nil), message("k333", long, nil)})
	query := KnowledgeQuery{Text: "flight Lisbon", Scope: "all_mail", Filter: KnowledgeFilter{Mailbox: "any"}, Limit: 24}
	whole, err := reader.KnowledgeSearch(context.Background(), query)
	if err != nil || len(whole) != 3 {
		t.Fatalf("the search = %v, %v", whole, err)
	}
	query.BodyExcerptBytes = 101
	excerpts, more, err := reader.KnowledgeSearchPage(context.Background(), query)
	if err != nil || len(excerpts) != 3 || more != nil {
		t.Fatalf("excerpts = %d, more %v, %v", len(excerpts), more, err)
	}
	for i, c := range excerpts {
		w := whole[i]
		if c.MessageID != w.MessageID || c.LexicalRank != w.LexicalRank || c.Snippet != w.Snippet {
			t.Fatalf("excerpt %d ranks %s/%d, want %s/%d", i, c.MessageID, c.LexicalRank, w.MessageID, w.LexicalRank)
		}
		if len(c.Message.Body) > 101 || !utf8.ValidString(c.Message.Body) || !strings.HasPrefix(w.Message.Body, c.Message.Body) ||
			c.Message.BodyHTML != nil {
			t.Fatalf("%s's excerpt = %d bytes %q, HTML %v", c.MessageID, len(c.Message.Body), c.Message.Body, c.Message.BodyHTML != nil)
		}
		if wantCut := c.MessageID != "k22"; c.BodyTruncated != wantCut {
			t.Fatalf("%s bodyTruncated = %v, want %v", c.MessageID, c.BodyTruncated, wantCut)
		}
	}
	// A budget the first candidate alone passes: it still comes, and the rest are named in rank order.
	query.Budget = PageBudget{MaxBytes: 1024}
	page, more, err := reader.KnowledgeSearchPage(context.Background(), query)
	if err != nil || len(page) != 1 || page[0].MessageID != whole[0].MessageID ||
		strings.Join(more, ",") != whole[1].MessageID+","+whole[2].MessageID {
		t.Fatalf("budgeted page = %v, more %v, %v", page, more, err)
	}
}

// Issue 91: a budgeted page never cuts a body and never answers an empty page while messages are left; with refs, a
// message alone over the budget leaves its HTML (then its plain body) by reference, and its page still fits.
func TestPageBudgetTake(t *testing.T) {
	html := strings.Repeat("<b>", 3000)
	m := store.MessageSummary{ID: "m1", Body: strings.Repeat("p", 3000), BodyHTML: &html, Preview: "p"}
	page := &pageSpend{PageBudget: PageBudget{MaxBytes: 8192, Refs: true}}
	bodies := &inlineBodies{refs: map[string]BodyRefs{}}
	if !page.take(&m, true, bodies) || m.BodyHTML != nil || m.Body == "" || !bodies.refs["m1"].HTML || bodies.refs["m1"].Plain {
		t.Fatalf("the first message = %+v, refs %+v", m, bodies.refs)
	}
	next := store.MessageSummary{ID: "m2", Body: strings.Repeat("q", 6000)}
	if page.take(&next, false, bodies) || !page.full {
		t.Fatalf("a message past the budget joined the page (spent %d)", page.spent)
	}
	whole := &pageSpend{PageBudget: PageBudget{MaxBytes: 1024}}
	big := store.MessageSummary{ID: "m3", Body: strings.Repeat("r", 5000), BodyHTML: &html}
	if !whole.take(&big, true, nil) || big.BodyHTML == nil || len(big.Body) != 5000 {
		t.Fatal("without refs the first message didn't come whole")
	}
}
