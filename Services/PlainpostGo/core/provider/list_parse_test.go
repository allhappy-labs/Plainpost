package provider

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"

	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
)

// gmailListFixture is Gmail's LIST "" "*" RETURN (SPECIAL-USE) response for a
// typical account, plus names that exercise escaped quotes and backslashes, a
// NIL hierarchy delimiter, an atom and a server literal.
const gmailListFixture = "* LIST (\\HasNoChildren) \"/\" \"INBOX\"\r\n" +
	"* LIST (\\HasChildren \\Noselect) \"/\" \"[Gmail]\"\r\n" +
	"* LIST (\\All \\HasNoChildren) \"/\" \"[Gmail]/All Mail\"\r\n" +
	"* LIST (\\Drafts \\HasNoChildren) \"/\" \"[Gmail]/Drafts\"\r\n" +
	"* LIST (\\HasNoChildren \\Important) \"/\" \"[Gmail]/Important\"\r\n" +
	"* LIST (\\HasNoChildren \\Sent) \"/\" \"[Gmail]/Sent Mail\"\r\n" +
	"* LIST (\\HasNoChildren \\Junk) \"/\" \"[Gmail]/Spam\"\r\n" +
	"* LIST (\\Flagged \\HasNoChildren) \"/\" \"[Gmail]/Starred\"\r\n" +
	"* LIST (\\HasNoChildren \\Trash) \"/\" \"[Gmail]/Trash\"\r\n" +
	"* LIST (\\HasNoChildren) \"/\" \"Project \\\"Q3\\\" Notes\"\r\n" +
	"* LIST (\\HasNoChildren) \"/\" \"Old \\\\Sent\"\r\n" +
	"* LIST (\\HasNoChildren) NIL \"Flat Mailbox\"\r\n" +
	"* LIST (\\HasNoChildren) \"/\" Receipts\r\n" +
	"* LIST (\\HasNoChildren) \"/\" {15}\r\nLiteral Mailbox\r\n"

func TestDiscoverMailboxesParsesGmailListNames(t *testing.T) {
	catalog, err := discoverFixtureMailboxes(t, gmailListFixture)
	if err != nil {
		t.Fatal(err)
	}
	want := []ProviderMailboxDescriptor{
		{ID: "INBOX", DisplayName: "INBOX", Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: "[Gmail]", DisplayName: "[Gmail]", Selectable: false, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: "[Gmail]/All Mail", DisplayName: "[Gmail]/All Mail", Selectable: true, SpecialUse: SpecialUseAll, Delimiter: "/"},
		{ID: "[Gmail]/Drafts", DisplayName: "[Gmail]/Drafts", Selectable: true, SpecialUse: SpecialUseDrafts, Delimiter: "/"},
		{ID: "[Gmail]/Important", DisplayName: "[Gmail]/Important", Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: "[Gmail]/Sent Mail", DisplayName: "[Gmail]/Sent Mail", Selectable: true, SpecialUse: SpecialUseSent, Delimiter: "/"},
		{ID: "[Gmail]/Spam", DisplayName: "[Gmail]/Spam", Selectable: true, SpecialUse: SpecialUseJunk, Delimiter: "/"},
		{ID: "[Gmail]/Starred", DisplayName: "[Gmail]/Starred", Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: "[Gmail]/Trash", DisplayName: "[Gmail]/Trash", Selectable: true, SpecialUse: SpecialUseTrash, Delimiter: "/"},
		{ID: `Project "Q3" Notes`, DisplayName: `Project "Q3" Notes`, Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: `Old \Sent`, DisplayName: `Old \Sent`, Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: "Flat Mailbox", DisplayName: "Flat Mailbox", Selectable: true, SpecialUse: SpecialUseNone},
		{ID: "Receipts", DisplayName: "Receipts", Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
		{ID: "Literal Mailbox", DisplayName: "Literal Mailbox", Selectable: true, SpecialUse: SpecialUseNone, Delimiter: "/"},
	}
	if !reflect.DeepEqual(catalog.Mailboxes, want) {
		t.Fatalf("catalog = %#v\nwant %#v", catalog.Mailboxes, want)
	}
	selected, err := selectGoogleImportCatalog(catalog)
	if err != nil {
		t.Fatal(err)
	}
	roles := map[SpecialUse]string{}
	for _, mailbox := range selected.Mailboxes {
		roles[mailbox.SpecialUse] = mailbox.ID
	}
	wantRoles := map[SpecialUse]string{SpecialUseInbox: "INBOX", SpecialUseSent: "[Gmail]/Sent Mail", SpecialUseDrafts: "[Gmail]/Drafts", SpecialUseTrash: "[Gmail]/Trash", SpecialUseAll: "[Gmail]/All Mail", SpecialUseJunk: "[Gmail]/Spam"}
	if !reflect.DeepEqual(roles, wantRoles) {
		t.Fatalf("selected roles = %v, want %v", roles, wantRoles)
	}
}

// A malformed or repeated LIST row is skipped on its own; the rows around it
// are kept and discovery succeeds.
func TestDiscoverMailboxesSkipsMalformedAndDuplicateListNames(t *testing.T) {
	for name, response := range map[string]string{
		"duplicate mailbox":  "* LIST (\\HasNoChildren) \"/\" INBOX\r\n",
		"unterminated quote": "* LIST (\\HasNoChildren) \"/\" \"[Gmail]/Sent Mail\r\n",
		"invalid escape":     "* LIST (\\HasNoChildren) \"/\" \"Bad\\qEscape\"\r\n",
		"missing delimiter":  "* LIST (\\HasNoChildren) \"INBOX\"\r\n",
		"unclosed flags":     "* LIST (\\HasNoChildren \"/\" \"INBOX\"\r\n",
		"trailing garbage":   "* LIST (\\HasNoChildren) \"/\" \"INBOX\" garbage\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			response := "* LIST (\\HasNoChildren) \"/\" \"INBOX\"\r\n" + response + "* LIST (\\HasNoChildren) \"/\" \"Kept\"\r\n"
			catalog, err := discoverFixtureMailboxes(t, response)
			if err != nil || len(catalog.Mailboxes) != 2 || catalog.Mailboxes[0].ID != "INBOX" || catalog.Mailboxes[1].ID != "Kept" {
				t.Fatalf("DiscoverMailboxes() = %#v, %v; want only the bad row skipped", catalog, err)
			}
		})
	}
}

func TestMailboxCatalogValidateRejectsDuplicateIDs(t *testing.T) {
	catalog := MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{
		{ID: "Archive", DisplayName: "Archive", Selectable: true, SpecialUse: SpecialUseNone},
		{ID: "Archive", DisplayName: "Archive", Selectable: false, SpecialUse: SpecialUseNone},
	}}
	if err := (MailboxCatalog{Mailboxes: catalog.Mailboxes[:1]}).Validate(); err != nil {
		t.Fatalf("Validate() of one mailbox = %v", err)
	}
	if err := catalog.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Validate() = %v, want invalid for a duplicate mailbox ID", err)
	}
}

func discoverFixtureMailboxes(t *testing.T, response string) (MailboxCatalog, error) {
	t.Helper()
	client, closeClient := authenticatedFixtureIMAP(t, func(reader *bufio.Reader, connection net.Conn) {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			if strings.Contains(line, " LIST ") {
				_, _ = io.WriteString(connection, response+tag+" OK listed\r\n")
				continue
			}
			_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
		}
	})
	defer closeClient()
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGmail}}, imapSession: client}
	return runtime.DiscoverMailboxes(context.Background())
}

// Every name LIST discovers, including escaped quotes and backslashes, is sent
// back in SELECT, STATUS, COPY, MOVE and APPEND as the quoted string that
// decodes to the same mailbox ID.
func TestDiscoveredMailboxNamesRoundTripThroughQuote(t *testing.T) {
	catalog, err := discoverFixtureMailboxes(t, gmailListFixture)
	if err != nil {
		t.Fatal(err)
	}
	for _, mailbox := range append(catalog.Mailboxes, ProviderMailboxDescriptor{ID: `Both \"mixed\\ names`}, ProviderMailboxDescriptor{ID: `trailing\`}) {
		quoted := imapwire.Quote(mailbox.ID)
		decoded, rest, ok := parseIMAPQuoted(quoted)
		if !ok || rest != "" || decoded != mailbox.ID {
			t.Fatalf("Quote(%q) = %s decodes to %q rest=%q ok=%v", mailbox.ID, quoted, decoded, rest, ok)
		}
	}
}
