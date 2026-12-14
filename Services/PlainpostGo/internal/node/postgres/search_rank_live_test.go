package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Node ranks as the device does (core/policy/searchrank): near-identical mail newest first whatever its length,
// a plural finds its singular, a word is a prefix, and a later page continues the first page's order.
func TestLiveSearchRanksNearIdenticalMailNewestFirstAndPagesAlike(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 5, 8, 0, 0, 0, time.UTC)
	// Copies of one template, committed out of date order, with a newsletter that mentions every word in passing.
	for index, item := range []struct {
		id, subject string
		age         time.Duration
	}{
		{"rank-sep", "Your Corner Coffee order: cappuccino", 54 * 24 * time.Hour},
		{"rank-news", "Weekly news: ten coffee trends, how to order at a corner shop, and more", 2 * 24 * time.Hour},
		{"rank-nov", "Your Corner Coffee order: flat white, almond croissant, cookie and a bottle of water", 0},
		{"rank-aug", "Your Corner Coffee order: oat latte and banana bread", 95 * 24 * time.Hour},
		{"rank-oct", "Your Corner Coffee order: cold brew", 5 * 24 * time.Hour},
	} {
		delta := testDelta(logical, 1, item.id, "thread-"+item.id, "raw-"+item.id, "receipt", uint64(index))
		delta.Messages[0].Subject = item.subject
		delta.Messages[0].ReceivedAt = base.Add(-item.age)
		if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
			t.Fatalf("CommitProviderDelta(%s) = %v", item.id, err)
		}
	}
	ids := func(results []mail.SearchResult) []mail.MessageID {
		out := make([]mail.MessageID, len(results))
		for i, r := range results {
			out[i] = r.MessageID
		}
		return out
	}
	want := []mail.MessageID{"rank-nov", "rank-oct", "rank-sep", "rank-aug", "rank-news"}
	for _, query := range []string{"corner coffee orders", "Corn coff", "coffee order"} {
		page, err := repository.SearchPage(ctx, liveAccount, true, nil, query, nil, 10)
		if err != nil {
			t.Fatalf("SearchPage(%q) = %v", query, err)
		}
		if got := ids(page.Results); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("SearchPage(%q) = %v, want %v", query, got, want)
		}
	}
	// Paging: each later page binds the first page's best rank and newest time.
	var paged []mail.MessageID
	var after *mail.SearchBoundary
	for range 4 {
		page, err := repository.SearchPage(ctx, liveAccount, true, nil, "corner coffee orders", after, 2)
		if err != nil {
			t.Fatalf("SearchPage(page) = %v", err)
		}
		paged = append(paged, ids(page.Results)...)
		if len(page.Results) < 2 {
			break
		}
		last := page.Results[len(page.Results)-1]
		after = &mail.SearchBoundary{Rank: last.Rank, ReceivedAt: last.ReceivedAt, MessageID: last.MessageID,
			BestRank: last.BestRank, NewestAt: last.NewestAt}
	}
	if fmt.Sprint(paged) != fmt.Sprint(want) {
		t.Fatalf("paged %v, want %v", paged, want)
	}
	// No words: nothing to search, as before.
	if page, err := repository.SearchPage(ctx, liveAccount, true, nil, "*", nil, 10); err != nil || len(page.Results) != 0 {
		t.Fatalf("SearchPage(*) = %v, %v; want no results", page.Results, err)
	}
	if words, err := repository.HasSearchWords(ctx, "*"); err != nil || words {
		t.Fatalf("HasSearchWords(*) = %v, %v", words, err)
	}
	if matched, err := repository.SearchIndexMatches(ctx, liveAccount, []mail.MessageID{"rank-nov", "rank-sep"}, "orders"); err != nil || len(matched) != 2 {
		t.Fatalf("SearchIndexMatches(orders) = %v, %v; want both", matched, err)
	}
}

// liveSearchMessage commits one message of its own thread, received age before base; edit shapes it.
func liveSearchMessage(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, index uint64, id string, base time.Time,
	age time.Duration, edit func(*mail.Message, *mail.Membership)) {
	t.Helper()
	delta := testDelta(logical, 1, id, "thread-"+id, "raw-"+id, "filler", index)
	message := &delta.Messages[0]
	message.Subject, message.Body, message.Sender, message.Attachments = "", "", "someone@example.test", nil
	message.ReceivedAt = base.Add(-age)
	edit(message, &delta.Memberships[0])
	if err := repository.CommitProviderDelta(context.Background(), liveAccount, delta); err != nil {
		t.Fatalf("CommitProviderDelta(%s) = %v", id, err)
	}
}

func liveSearchIDs(t *testing.T, repository *Repository, query string) []mail.MessageID {
	t.Helper()
	page, err := repository.SearchPage(context.Background(), liveAccount, true, nil, query, nil, 50)
	if err != nil {
		t.Fatalf("SearchPage(%q) = %v", query, err)
	}
	ids := make([]mail.MessageID, len(page.Results))
	for i, result := range page.Results {
		ids[i] = result.MessageID
	}
	return ids
}

// The weighted index and the search grammar: a subject or sender match ranks over a body mention, a field searches
// its own class, phrases, OR, NOT, dates, attachments and flags filter as on the device, accents fold, markup isn't
// indexed, and a clause the Node doesn't evaluate finds nothing rather than too much.
func TestLiveSearchWeightsFieldsAndGrammar(t *testing.T) {
	repository, logical := liveRepository(t)
	repository.SetSearchBodyIndexDefault(true)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	commits := []struct {
		id   string
		age  time.Duration
		edit func(*mail.Message, *mail.Membership)
	}{
		{"w-body", 0, func(m *mail.Message, _ *mail.Membership) {
			m.Subject, m.Body = "Weekly notes", "We talked about the invoice and lunch plans for the team."
		}},
		{"w-subject", 10 * day, func(m *mail.Message, _ *mail.Membership) {
			m.Subject, m.Body = "Invoice 1042", "Please find it attached."
			m.Attachments = []mail.Attachment{{PartID: "2", Filename: "invoice-1042.pdf", MIME: "application/pdf", Size: 10}}
		}},
		{"w-sender", 12 * day, func(m *mail.Message, membership *mail.Membership) {
			m.Subject, m.Body = "Your receipt", "Thanks."
			m.From = []mail.Address{{DisplayName: "Invoice Desk", Mailbox: "invoice@shop.example"}}
			membership.Flags = []mail.MessageFlag{mail.FlagFlagged, mail.FlagSeen}
		}},
		{"w-cafe", 3 * day, func(m *mail.Message, _ *mail.Membership) {
			m.Subject = "Réunion au Café"
			m.TextBody = mail.BodyValue{State: mail.BodyAbsent}
			m.HTMLBody = mail.BodyValue{State: mail.BodyComplete, Value: `<div style="color:red"><p>See you at the <b>crème</b> brûlée stand</p></div>`}
		}},
		{"w-old", 400 * day, func(m *mail.Message, membership *mail.Membership) {
			m.Subject, m.Body = "Lunch on Friday", "The coffee shop near the station."
			membership.Flags = []mail.MessageFlag{mail.FlagSeen}
		}},
	}
	for index, c := range commits {
		liveSearchMessage(t, repository, logical, uint64(index), c.id, base, c.age, c.edit)
	}
	for _, c := range []struct {
		query string
		want  string
	}{
		// The subject's and sender's matches over the newer body mention.
		{"invoice", "[w-subject w-sender w-body]"},
		{"subject:invoice", "[w-subject]"},
		{"from:invoice", "[w-sender]"},
		{"from:shop.example", "[w-sender]"},
		{"filename:invoice", "[w-subject]"},
		{"invoice -lunch", "[w-subject w-sender]"},
		{"invoice OR coffee", "[w-subject w-sender w-body w-old]"},
		{`"coffee shop"`, "[w-old]"},
		{`"shop coffee"`, "[]"},
		{"invoice has:attachment", "[w-subject]"},
		{"invoice has:document", "[w-subject]"},
		{"invoice is:flagged", "[w-sender]"},
		{"invoice is:unread", "[w-subject w-body]"},
		{"lunch is:read", "[w-old]"},
		{"lunch after:2026-01-01", "[w-body]"},
		{"lunch before:2026-01-01", "[w-old]"},
		// A word with no lexeme matches nothing: OR adds nothing, NOT leaves everything (as on the device).
		{"invoice OR 🎉", "[w-subject w-sender w-body]"},
		{"invoice -🎉", "[w-subject w-sender w-body]"},
		{"invoice -!", "[w-subject w-sender w-body]"},
		{"-(-invoice)", "[w-subject w-sender w-body]"},
		// A fielded phrase is in sequence in its field: w-old says "coffee shop" in its body only.
		{`subject:"coffee shop"`, "[]"},
		{"cafe", "[w-cafe]"},
		{"café brulee", "[w-cafe]"},
		{"div", "[]"},
		{"color", "[]"},
		// Not the Node's to answer: nothing, never mail the clause leaves out.
		{"invoice in:inbox", "[]"},
		{"mailbox:inbox invoice", "[]"},
		{"is:unread", "[]"},
	} {
		if got := fmt.Sprint(liveSearchIDs(t, repository, c.query)); got != c.want {
			t.Errorf("SearchPage(%q) = %s, want %s", c.query, got, c.want)
		}
	}
	// The exact tier: a subject equal to the query ranks first, whatever its age.
	liveSearchMessage(t, repository, logical, uint64(len(commits)), "w-exact", base, 900*day, func(m *mail.Message, _ *mail.Membership) {
		m.Subject = "Invoice"
	})
	if got := liveSearchIDs(t, repository, "invoice"); len(got) == 0 || got[0] != "w-exact" {
		t.Errorf("SearchPage(invoice) = %v, want the exact subject first", got)
	}
	// The helpers v2 uses agree with the page.
	if words, err := repository.HasSearchWords(ctx, "invoice in:inbox"); err != nil || words {
		t.Errorf("HasSearchWords(unsupported) = %v, %v", words, err)
	}
	if words, err := repository.HasSearchWords(ctx, "from:invoice"); err != nil || !words {
		t.Errorf("HasSearchWords(from:invoice) = %v, %v", words, err)
	}
	if matched, err := repository.SearchIndexMatches(ctx, liveAccount, []mail.MessageID{"w-subject", "w-sender", "w-body"}, "invoice is:flagged"); err != nil || fmt.Sprint(matched) != "[w-sender]" {
		t.Errorf("SearchIndexMatches(invoice is:flagged) = %v, %v", matched, err)
	}
}

// A URL with a query string, a hyphenated word or an address finds the mail that holds it.
func TestLiveSearchFindsItsOwnText(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	texts := []string{"https://shop.example.com/track?order=12345", "https://www.example.com/path/to/page.html?q=1#frag",
		"https://example.com/it's/a-b-c", "foo-bar e-mail", "wi-fi co-op 3-d", "example.com/a/b", "orders@corner.example",
		"Your order #1042 (2 items)", "замовлення кавʼярні"}
	base := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	for index, text := range texts {
		liveSearchMessage(t, repository, logical, uint64(index), fmt.Sprintf("own-%d", index), base, time.Duration(index)*time.Hour,
			func(m *mail.Message, _ *mail.Membership) { m.Subject = "Subject: " + text + " and more" })
	}
	for index, text := range texts {
		got := liveSearchIDs(t, repository, text)
		want := mail.MessageID(fmt.Sprintf("own-%d", index))
		found := false
		for _, id := range got {
			found = found || id == want
		}
		if !found {
			t.Errorf("SearchPage(%q) = %v, want %s among them", text, got, want)
		}
	}
	long := strings.Repeat("x", 3000)
	if ids := liveSearchIDs(t, repository, long); len(ids) != 0 {
		t.Errorf("SearchPage(a 3000-byte word) = %v, want nothing", ids)
	}
}
