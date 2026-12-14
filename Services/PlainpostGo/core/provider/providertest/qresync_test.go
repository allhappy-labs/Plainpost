package providertest_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A session on a server with QRESYNC enables it at sign-in, and its own move out of a folder comes back as a
// removal the server names: the sync after it reads no membership.
func TestSessionReadsItsOwnMoveAsVanished(t *testing.T) {
	server := providertest.Start(t, providertest.Options{User: "ada@example.test", Password: testPassword, Condstore: true, QResync: true})
	for index := 1; index <= 3; index++ {
		server.Deliver("INBOX", []byte(fmt.Sprintf("Message-ID: <m%d@example.test>\r\nFrom: Ada <ada@example.test>\r\nSubject: %d\r\nDate: Mon, 10 Aug 2026 12:34:56 +0000\r\n\r\nbody %d\r\n", index, index, index)))
	}
	imap, smtp := server.Endpoints()
	account, _ := identity.ParseAccountID("4c4c4c4c-4c4c-4c4c-8c4c-4c4c4c4c4c4c")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x4c}, 32))
	config := provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGeneric, IMAPUsername: "ada@example.test", SMTPUsername: "ada@example.test", Generic: &provider.GenericProfile{
		IMAP: imap, SMTP: smtp, Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentAppendRequired,
		Overrides: provider.MailboxOverrides{SentID: "Sent", TrashID: "Trash"}, ProviderIdentity: "ada@example.test",
	}}
	session, err := provider.Open(context.Background(), config, newStore(account, logical, testPassword))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	ref := func(name string) provider.MailboxRef {
		return provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: name, Epoch: 1}, ExpectedUIDValidity: server.UIDValidity(name)}
	}
	held := func(context.Context) ([]string, error) { return []string{"1", "2", "3"}, nil }
	page, err := session.Synchronize(context.Background(), provider.SyncRequest{Mailbox: ref("INBOX"), Mode: provider.SyncBaseline, PageSize: 10})
	if err != nil || len(page.Changes) != 3 {
		t.Fatalf("first sync = %d changes, %v", len(page.Changes), err)
	}
	if page, err = session.Synchronize(context.Background(), provider.SyncRequest{Mailbox: ref("INBOX"), Mode: provider.SyncReconcile, Cursor: page.NextCursor, PageSize: 10, Membership: held}); err != nil || len(page.Changes) != 0 {
		t.Fatalf("first reconcile = %d changes, %v", len(page.Changes), err)
	}
	move := provider.Operation{ID: "move", Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: provider.ProviderMessageRef{Mailbox: ref("INBOX"), RawID: "2"}, Destination: ref("Archive")}}
	if _, err := session.Apply(context.Background(), move); err != nil {
		t.Fatalf("Apply(move) = %v", err)
	}
	before := len(server.Commands())
	page, err = session.Synchronize(context.Background(), provider.SyncRequest{Mailbox: ref("INBOX"), Mode: provider.SyncIncremental, Cursor: page.NextCursor, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	commands := server.Commands()[before:]
	if len(page.Changes) != 1 || page.Changes[0].Kind != provider.ChangeMembershipRemoved || page.Changes[0].Ref.RawID != "2" || page.ReconcileNeeded {
		t.Fatalf("the sync after the move = %+v reconcile=%t; commands %q", page.Changes, page.ReconcileNeeded, commands)
	}
	enabled, vanished := false, false
	for _, command := range server.Commands() {
		enabled = enabled || strings.Contains(command, "ENABLE QRESYNC")
	}
	for _, command := range commands {
		vanished = vanished || strings.Contains(command, " VANISHED)")
		if strings.Contains(command, "UID SEARCH ALL") {
			t.Fatalf("the sync after the move read the whole membership: %q", commands)
		}
	}
	if !enabled || !vanished {
		t.Fatalf("enabled=%t vanished=%t; commands %q", enabled, vanished, commands)
	}
}
