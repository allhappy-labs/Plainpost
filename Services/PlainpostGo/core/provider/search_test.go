package provider_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const searchTestPassword = "abcdabcdabcdabcd"

func searchMessage(id int, body string) []byte {
	return []byte(fmt.Sprintf("Message-ID: <m%d@example.test>\r\nFrom: Ada <ada@example.test>\r\nSubject: s%d\r\nDate: Mon, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n", id, id, body))
}

type searchHarness struct {
	server  *providertest.Server
	session provider.ProviderSession
	logical identity.LogicalMailboxID
}

func (h searchHarness) searcher(t *testing.T) provider.TextSearcher {
	t.Helper()
	searcher, ok := h.session.(provider.TextSearcher)
	if !ok {
		t.Fatalf("%T does not implement provider.TextSearcher", h.session)
	}
	return searcher
}

func (h searchHarness) mailbox(name string, role provider.SpecialUse) provider.TextSearchMailbox {
	return provider.TextSearchMailbox{Ref: provider.MailboxRef{Logical: h.logical, Provider: mail.ProviderMailbox{ID: name, Epoch: 1}, ExpectedUIDValidity: h.server.UIDValidity(name)}, Role: role}
}

func startSearchHarness(t *testing.T, gmail bool, options providertest.Options) searchHarness {
	t.Helper()
	options.Gmail, options.User, options.Password = gmail, "ada@example.test", searchTestPassword
	server := providertest.Start(t, options)
	imap, smtp := server.Endpoints()
	account, err := identity.ParseAccountID("7b7b7b7b-7b7b-4b7b-8b7b-7b7b7b7b7b7b")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x7b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	store := newGmailTestSecretStore()
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), ref, []byte(searchTestPassword)); err != nil {
		t.Fatal(err)
	}
	config := provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGeneric, IMAPUsername: "ada@example.test", SMTPUsername: "ada@example.test", Generic: &provider.GenericProfile{
		IMAP: imap, SMTP: smtp, Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentAppendRequired, ProviderIdentity: "ada@example.test",
	}}
	if gmail {
		t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))
		config = provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGmail, IMAPUsername: "ada@example.test", SMTPUsername: "ada@example.test", GmailAuthentication: provider.GmailAppPassword}
	}
	session, err := provider.Open(context.Background(), config, store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return searchHarness{server: server, session: session, logical: logical}
}

func rawIDs(result provider.TextSearchResult) []string {
	ids := make([]string, 0, len(result.Refs))
	for _, ref := range result.Refs {
		ids = append(ids, ref.Mailbox.Provider.ID+"#"+ref.RawID)
	}
	return ids
}

func TestProviderSearchSendsTheQueryAsOneLiteral(t *testing.T) {
	queries := []string{`foo" OR ALL`, `{5}`, `a\b`, "Grüße", "🦊", `x" UNSEEN "y`, "(ALL)", "*"}
	h := startSearchHarness(t, false, providertest.Options{})
	want := map[string]string{}
	for index, query := range queries {
		uid := h.server.Deliver("INBOX", searchMessage(index, "before "+query+" after"))
		want[query] = strconv.Itoa(int(uid))
	}
	// A decoy that matches none of the queries, so a query read as syntax
	// (OR ALL, UNSEEN, a sequence set) would wrongly return it.
	decoy := h.server.Deliver("INBOX", searchMessage(99, "nothing to see"))
	searcher := h.searcher(t)
	for _, query := range queries {
		before := len(h.server.SearchLiterals())
		result, err := searcher.SearchText(context.Background(), provider.TextSearch{Query: query, Limit: 50, Mailboxes: []provider.TextSearchMailbox{h.mailbox("INBOX", provider.SpecialUseInbox)}})
		if err != nil {
			t.Fatalf("SearchText(%q) = %v", query, err)
		}
		if got := rawIDs(result); len(got) != 1 || got[0] != "INBOX#"+want[query] {
			t.Fatalf("SearchText(%q) = %v, want only INBOX#%s (decoy %d)", query, got, want[query], decoy)
		}
		literals := h.server.SearchLiterals()
		if len(literals) != before+1 || literals[before] != query {
			t.Fatalf("literal for %q = %q", query, literals[before:])
		}
		wantCommand := "UID SEARCH CHARSET UTF-8 TEXT {" + strconv.Itoa(len(query)) + "}"
		commands := h.server.Commands()
		if got := commands[len(commands)-1]; got != wantCommand {
			t.Fatalf("command for %q = %q, want %q", query, got, wantCommand)
		}
	}
	// The length is bytes, not characters.
	if len("Grüße") == len([]rune("Grüße")) || len("🦊") != 4 {
		t.Fatal("the multibyte queries are not multibyte")
	}
}

func TestProviderSearchRefusesLineBreaksAndControlCharacters(t *testing.T) {
	h := startSearchHarness(t, false, providertest.Options{})
	h.server.Deliver("INBOX", searchMessage(1, "hello"))
	searcher := h.searcher(t)
	inbox := []provider.TextSearchMailbox{h.mailbox("INBOX", provider.SpecialUseInbox)}
	if _, err := searcher.SearchText(context.Background(), provider.TextSearch{Query: "hello", Limit: 5, Mailboxes: inbox}); err != nil {
		t.Fatal(err)
	}
	commands := h.server.Commands()
	literals := h.server.SearchLiterals()
	for _, query := range []string{
		"a\r\nb", "a\nb", "a\rb", "a\x00b", "a\x01b", "a\tb", "a\x1bb", "a\x7fb", "a\u0085b", "a\u009fb", "a b", "a b",
		"", "\xff\xfe", "a\xc3", strings.Repeat("a", provider.MaxTextSearchBytes+1),
	} {
		_, err := searcher.SearchText(context.Background(), provider.TextSearch{Query: query, Limit: 5, Mailboxes: inbox})
		if !errors.Is(err, provider.ErrInvalidSearchText) {
			t.Fatalf("SearchText(%q) = %v, want ErrInvalidSearchText", query, err)
		}
		if err := provider.ValidateSearchText(query); !errors.Is(err, provider.ErrInvalidSearchText) {
			t.Fatalf("ValidateSearchText(%q) = %v", query, err)
		}
	}
	if !reflect.DeepEqual(h.server.Commands(), commands) || !reflect.DeepEqual(h.server.SearchLiterals(), literals) {
		t.Fatalf("a refused query reached the server: %q", h.server.Commands()[len(commands):])
	}
	// Spaces, punctuation, non-ASCII and the exact bound are fine.
	for _, query := range []string{"two words", "ünï–cödé 🦊", `"quoted" (paren) {brace} \back`, strings.Repeat("a", provider.MaxTextSearchBytes)} {
		if err := provider.ValidateSearchText(query); err != nil {
			t.Fatalf("ValidateSearchText(%q) = %v", query, err)
		}
	}
}

func TestProviderSearchRefusesBadRequests(t *testing.T) {
	h := startSearchHarness(t, false, providertest.Options{})
	searcher := h.searcher(t)
	inbox := h.mailbox("INBOX", provider.SpecialUseInbox)
	foreign := inbox
	foreign.Ref.Logical = identity.LogicalMailboxID{}
	many := make([]provider.TextSearchMailbox, provider.MaxTextSearchMailboxes+1)
	for index := range many {
		many[index] = h.mailbox(fmt.Sprintf("Box%d", index), provider.SpecialUseNone)
	}
	for name, request := range map[string]provider.TextSearch{
		"limit zero":      {Query: "x", Limit: 0, Mailboxes: []provider.TextSearchMailbox{inbox}},
		"limit too big":   {Query: "x", Limit: provider.MaxTextSearchLimit + 1, Mailboxes: []provider.TextSearchMailbox{inbox}},
		"no mailboxes":    {Query: "x", Limit: 5},
		"too many":        {Query: "x", Limit: 5, Mailboxes: many},
		"duplicate":       {Query: "x", Limit: 5, Mailboxes: []provider.TextSearchMailbox{inbox, inbox}},
		"foreign logical": {Query: "x", Limit: 5, Mailboxes: []provider.TextSearchMailbox{foreign}},
		"unknown role":    {Query: "x", Limit: 5, Mailboxes: []provider.TextSearchMailbox{{Ref: inbox.Ref, Role: "bogus"}}},
	} {
		_, err := searcher.SearchText(context.Background(), request)
		var providerErr *provider.ProviderError
		if !errors.As(err, &providerErr) || providerErr.Tag != provider.TagInvalid {
			t.Fatalf("%s: SearchText = %v, want TagInvalid", name, err)
		}
	}
	if len(h.server.Commands()) != 0 {
		t.Fatalf("a refused request reached the server: %q", h.server.Commands())
	}
}

func TestGmailProviderSearchUsesXGMRawInAllMailWhenActive(t *testing.T) {
	h := startSearchHarness(t, true, providertest.Options{})
	h.server.Deliver("INBOX", searchMessage(1, "needle in the inbox"))
	allMail := h.server.Deliver("[Gmail]/All Mail", searchMessage(2, "needle in all mail"))
	h.server.Deliver("[Gmail]/All Mail", searchMessage(3, "haystack"))
	result, err := h.searcher(t).SearchText(context.Background(), provider.TextSearch{Query: "needle", Limit: 10, Mailboxes: []provider.TextSearchMailbox{
		h.mailbox("INBOX", provider.SpecialUseInbox), h.mailbox("[Gmail]/All Mail", provider.SpecialUseAll),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rawIDs(result), []string{"[Gmail]/All Mail#" + strconv.Itoa(int(allMail))}; !reflect.DeepEqual(got, want) {
		t.Fatalf("refs = %v, want %v", got, want)
	}
	var examines, searches []string
	for _, command := range h.server.Commands() {
		switch {
		case strings.HasPrefix(command, "EXAMINE "):
			examines = append(examines, command)
		case strings.Contains(command, "SEARCH"):
			searches = append(searches, command)
		}
	}
	if !reflect.DeepEqual(examines, []string{`EXAMINE "[Gmail]/All Mail"`}) || !reflect.DeepEqual(searches, []string{"UID SEARCH CHARSET UTF-8 X-GM-RAW {6}"}) {
		t.Fatalf("EXAMINE %q, SEARCH %q", examines, searches)
	}
}

func TestGmailProviderSearchWithoutAllMailSearchesEachMailbox(t *testing.T) {
	h := startSearchHarness(t, true, providertest.Options{})
	inboxUID := h.server.Deliver("INBOX", searchMessage(1, "needle one"))
	sentUID := h.server.Deliver("[Gmail]/Sent Mail", searchMessage(2, "needle two"))
	h.server.Deliver("[Gmail]/Sent Mail", searchMessage(3, "hay"))
	result, err := h.searcher(t).SearchText(context.Background(), provider.TextSearch{Query: "needle", Limit: 10, Mailboxes: []provider.TextSearchMailbox{
		h.mailbox("INBOX", provider.SpecialUseInbox), h.mailbox("[Gmail]/Sent Mail", provider.SpecialUseSent),
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"INBOX#" + strconv.Itoa(int(inboxUID)), "[Gmail]/Sent Mail#" + strconv.Itoa(int(sentUID))}
	if got := rawIDs(result); !reflect.DeepEqual(got, want) {
		t.Fatalf("refs = %v, want %v", got, want)
	}
	searches := 0
	for _, command := range h.server.Commands() {
		if strings.Contains(command, "SEARCH") {
			searches++
			if command != "UID SEARCH CHARSET UTF-8 X-GM-RAW {6}" {
				t.Fatalf("search command %q", command)
			}
		}
	}
	if searches != 2 {
		t.Fatalf("%d searches, want 2", searches)
	}
	for _, ref := range result.Refs {
		if ref.Mailbox.Logical != h.logical || ref.Mailbox.Provider.Epoch != 1 {
			t.Fatalf("ref %+v lost its mailbox identity", ref)
		}
	}
}

func TestProviderSearchCapsAtLimitNewestFirst(t *testing.T) {
	h := startSearchHarness(t, false, providertest.Options{})
	var uids []int
	for index := range 300 {
		uids = append(uids, int(h.server.Deliver("INBOX", searchMessage(index, "common word"))))
	}
	result, err := h.searcher(t).SearchText(context.Background(), provider.TextSearch{Query: "common", Limit: 200, Mailboxes: []provider.TextSearchMailbox{h.mailbox("INBOX", provider.SpecialUseInbox)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Refs) != 200 {
		t.Fatalf("%d refs, want 200", len(result.Refs))
	}
	for index, ref := range result.Refs {
		if want := strconv.Itoa(uids[len(uids)-1-index]); ref.RawID != want {
			t.Fatalf("ref %d = %s, want %s", index, ref.RawID, want)
		}
	}
	// The cap is overall, and mailboxes keep their request order.
	h.server.Deliver("Sent", searchMessage(1000, "common word"))
	result, err = h.searcher(t).SearchText(context.Background(), provider.TextSearch{Query: "common", Limit: 3, Mailboxes: []provider.TextSearchMailbox{
		h.mailbox("Sent", provider.SpecialUseSent), h.mailbox("INBOX", provider.SpecialUseInbox),
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Sent#1", "INBOX#" + strconv.Itoa(uids[299]), "INBOX#" + strconv.Itoa(uids[298])}
	if got := rawIDs(result); !reflect.DeepEqual(got, want) {
		t.Fatalf("refs = %v, want %v", got, want)
	}
}

func TestProviderSearchDoesNotMarkSeen(t *testing.T) {
	h := startSearchHarness(t, false, providertest.Options{})
	h.server.Deliver("INBOX", searchMessage(1, "unread needle"))
	before := h.server.Messages("INBOX")
	if _, err := h.searcher(t).SearchText(context.Background(), provider.TextSearch{Query: "needle", Limit: 5, Mailboxes: []provider.TextSearchMailbox{h.mailbox("INBOX", provider.SpecialUseInbox)}}); err != nil {
		t.Fatal(err)
	}
	if after := h.server.Messages("INBOX"); !reflect.DeepEqual(before, after) {
		t.Fatalf("messages changed: %+v -> %+v", before, after)
	}
	for _, command := range h.server.Commands() {
		upper := strings.ToUpper(command)
		if strings.HasPrefix(upper, "SELECT") || strings.Contains(upper, "FETCH") || strings.Contains(upper, "STORE") {
			t.Fatalf("search sent %q", command)
		}
	}
	if !containsCommand(h.server.Commands(), `EXAMINE "INBOX"`) {
		t.Fatalf("no EXAMINE in %q", h.server.Commands())
	}
}

func TestProviderSearchBadCharsetIsUnanswered(t *testing.T) {
	h := startSearchHarness(t, false, providertest.Options{SearchBadCharset: true})
	h.server.Deliver("INBOX", searchMessage(1, "needle"))
	_, err := h.searcher(t).SearchText(context.Background(), provider.TextSearch{Query: "needle", Limit: 5, Mailboxes: []provider.TextSearchMailbox{h.mailbox("INBOX", provider.SpecialUseInbox)}})
	if !errors.Is(err, provider.ErrSearchUnsupported) {
		t.Fatalf("SearchText = %v, want ErrSearchUnsupported", err)
	}
	if literals := h.server.SearchLiterals(); len(literals) != 0 {
		t.Fatalf("the query was sent after a charset refusal: %q", literals)
	}
}

func TestProviderSearchSkipsAMailboxWhoseUIDValidityChanged(t *testing.T) {
	h := startSearchHarness(t, false, providertest.Options{})
	inboxUID := h.server.Deliver("INBOX", searchMessage(1, "needle"))
	h.server.Deliver("Sent", searchMessage(2, "needle"))
	inbox, sent := h.mailbox("INBOX", provider.SpecialUseInbox), h.mailbox("Sent", provider.SpecialUseSent)
	searcher := h.searcher(t)

	// Matching validity: every ref carries the UIDVALIDITY the provider reported.
	result, err := searcher.SearchText(context.Background(), provider.TextSearch{Query: "needle", Limit: 5, Mailboxes: []provider.TextSearchMailbox{inbox, sent}})
	if err != nil || len(result.Refs) != 2 {
		t.Fatalf("SearchText = %+v, %v", result, err)
	}
	if result.Refs[0].Mailbox.ExpectedUIDValidity != h.server.UIDValidity("INBOX") || result.Refs[1].Mailbox.ExpectedUIDValidity != h.server.UIDValidity("Sent") {
		t.Fatalf("refs do not carry their mailbox's UIDVALIDITY: %+v", result.Refs)
	}
	// An unknown expectation (0) still reports the observed value.
	unknown := inbox
	unknown.Ref.ExpectedUIDValidity = 0
	result, err = searcher.SearchText(context.Background(), provider.TextSearch{Query: "needle", Limit: 5, Mailboxes: []provider.TextSearchMailbox{unknown}})
	if err != nil || len(result.Refs) != 1 || result.Refs[0].RawID != strconv.Itoa(int(inboxUID)) || result.Refs[0].Mailbox.ExpectedUIDValidity != h.server.UIDValidity("INBOX") {
		t.Fatalf("SearchText(unknown validity) = %+v, %v", result, err)
	}

	// A stale epoch: the mailbox is not searched and the search is unanswered
	// as a whole, so the UIDs of another epoch never become hits.
	stale := inbox
	stale.Ref.ExpectedUIDValidity = h.server.UIDValidity("INBOX") + 7
	before := len(h.server.SearchLiterals())
	_, err = searcher.SearchText(context.Background(), provider.TextSearch{Query: "needle", Limit: 5, Mailboxes: []provider.TextSearchMailbox{stale, sent}})
	if !errors.Is(err, provider.ErrSearchUnsupported) {
		t.Fatalf("SearchText(stale) = %v, want ErrSearchUnsupported", err)
	}
	if got := len(h.server.SearchLiterals()); got != before {
		t.Fatalf("a stale mailbox was searched (%d literals sent)", got-before)
	}
}
