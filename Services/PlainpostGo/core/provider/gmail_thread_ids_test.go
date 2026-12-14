package provider_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// The X-GM-THRID backfill's read (Spec A phase 5, decision 10): one EXAMINE and one UID FETCH (UID X-GM-THRID) of a
// batch of cached UIDs, on a Gmail session.

func TestFetchGmailThreadIDsReadsCachedUIDs(t *testing.T) {
	raw := func(id string) []byte {
		return []byte("Message-ID: <" + id + "@example.test>\r\nFrom: a@example.test\r\nTo: me@gmail.com\r\nSubject: s\r\n" +
			"Date: Mon, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nbody\r\n")
	}
	boxes := providertest.DefaultMailboxes(true)
	boxes[0].Messages = []providertest.Message{
		{Raw: raw("one"), GmailThreadID: 900}, {Raw: raw("two"), GmailThreadID: 900}, {Raw: raw("three"), GmailThreadID: 901},
		{Raw: raw("four")}, // X-GM-THRID is its own X-GM-MSGID
	}
	server := providertest.Start(t, providertest.Options{Gmail: true, User: "me@gmail.com", Password: gmailTestAppPassword, Mailboxes: boxes})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))
	account, logical := gmailTestAccount(t)
	ctx := context.Background()
	session, err := provider.OpenWithCredential(ctx, provider.SessionConfig{Account: account, Logical: logical,
		Provider: provider.ProviderGmail, GmailAuthentication: provider.GmailAppPassword, IMAPUsername: "me@gmail.com",
		SMTPUsername: "me@gmail.com"}, gmailTestAppPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	fetcher, ok := session.(provider.GmailThreadIDFetcher)
	if !ok {
		t.Fatal("a Gmail session can't read X-GM-THRID")
	}
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1},
		ExpectedUIDValidity: server.UIDValidity("INBOX")}
	before := len(server.Commands())
	ids, err := fetcher.FetchGmailThreadIDs(ctx, inbox, []uint32{1, 2, 3, 9})
	if err != nil {
		t.Fatal(err)
	}
	fourth := server.Messages("INBOX")[3].GmailID
	if want := map[uint32]string{1: "900", 2: "900", 3: "901"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("thread IDs %v, want %v (UID 9 isn't on the server)", ids, want)
	}
	if commands := server.Commands()[before:]; !slices.Contains(commands, "UID FETCH 1:3,9 (UID X-GM-THRID)") ||
		!slices.ContainsFunc(commands, func(c string) bool { return len(c) > 7 && c[:7] == "EXAMINE" }) {
		t.Fatalf("commands %v", commands)
	}
	if ids, err := fetcher.FetchGmailThreadIDs(ctx, inbox, []uint32{4}); err != nil || ids[4] == "" || ids[4] != strconv.FormatUint(fourth, 10) {
		t.Fatalf("UID 4: %v, %v (its X-GM-MSGID %d)", ids, err, fourth)
	}

	refused := func(mailbox provider.MailboxRef, uids []uint32, tag provider.ErrorTag) {
		t.Helper()
		var providerErr *provider.ProviderError
		if _, err := fetcher.FetchGmailThreadIDs(ctx, mailbox, uids); !errors.As(err, &providerErr) || providerErr.Tag != tag {
			t.Fatalf("FetchGmailThreadIDs(%s, %v) = %v, want %s", mailbox.Provider.ID, uids, err, tag)
		}
	}
	stale := inbox
	stale.ExpectedUIDValidity++
	refused(stale, []uint32{1}, provider.TagConflict)
	gone := inbox
	gone.Provider.ID, gone.ExpectedUIDValidity = "Gone", 0
	refused(gone, []uint32{1}, provider.TagNotFound)
	refused(inbox, []uint32{3, 1}, provider.TagInvalid)
	if ids, err := fetcher.FetchGmailThreadIDs(ctx, inbox, nil); err != nil || len(ids) != 0 {
		t.Fatalf("no UIDs: %v, %v", ids, err)
	}
}
