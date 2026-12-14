package device

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// Gap 1 (P4-c2): a server on this machine without TLS (Proton Mail Bridge on 127.0.0.1, security onThisMac) and a
// STARTTLS server both sync, as Swift's PlaintextIMAPClient and StartTLSIMAPClient do.
func TestSyncsLoopbackPlaintextAndSTARTTLSServers(t *testing.T) {
	inbox := []providertest.Message{{Raw: rawMessage("<p1@example.test>", "bridge@example.test", "Bridged", "Over loopback")}}
	for _, test := range []struct {
		name     string
		server   provider.TransportSecurity
		security string
		host     string
	}{
		{"onThisMac 127.0.0.1", provider.TransportOnThisMac, accounts.IMAPSecurityOnThisMac, "127.0.0.1"},
		{"onThisMac localhost", provider.TransportOnThisMac, accounts.IMAPSecurityOnThisMac, "localhost"},
		{"STARTTLS", provider.TransportSTARTTLS, accounts.IMAPSecuritySTARTTLS, "localhost"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixtureWith(t, providertest.Options{Mailboxes: defaultMailboxes(inbox, nil), IMAPSecurity: test.server},
				func(account *accounts.Account) {
					account.IMAP.Security, account.IMAP.Host = test.security, test.host
				})
			f.sync(Request{})
			if n := f.count(`SELECT count(*) FROM messages WHERE subject = 'Bridged'`); n != 1 {
				t.Fatalf("messages synced = %d, want 1", n)
			}
		})
	}
}

// onThisMac never sends a credential in the clear to another machine, and a TLS-only account never downgrades.
func TestPlaintextOnlyToLoopback(t *testing.T) {
	remote := accounts.Account{ID: "acc_remote", Username: "u", Auth: accounts.AuthPassword,
		IMAP: accounts.Endpoint{Host: "mail.example.test", Port: 1143, Security: accounts.IMAPSecurityOnThisMac},
		SMTP: accounts.Endpoint{Host: "mail.example.test", Port: 1025, Security: accounts.IMAPSecurityOnThisMac}}
	if _, err := sessionConfig(remote); !errors.Is(err, errUnsupportedAccount) {
		t.Fatalf("onThisMac to a remote host: %v, want errUnsupportedAccount", err)
	}
	for _, host := range []string{"127.0.0.1.", "127.example.test", "10.0.0.1"} {
		remote.IMAP.Host = host
		if _, err := sessionConfig(remote); !errors.Is(err, errUnsupportedAccount) {
			t.Fatalf("onThisMac to %q: %v, want errUnsupportedAccount", host, err)
		}
	}
	for _, host := range []string{"127.0.0.1", " [::1] ", "LOCALHOST.", "127.1.2.3"} {
		remote.IMAP.Host = host
		config, err := sessionConfig(remote)
		if err != nil || config.Generic.IMAP.Security != provider.TransportOnThisMac {
			t.Fatalf("onThisMac to %q: %+v, %v", host, config.Generic, err)
		}
	}
	// The same profile without the device's permission (a Node configuration) is refused.
	remote.IMAP.Host = "127.0.0.1"
	config, _ := sessionConfig(remote)
	config.AllowLoopbackPlaintext = false
	if err := provider.ValidateSessionConfig(config); err == nil {
		t.Fatal("a session without AllowLoopbackPlaintext took onThisMac")
	}
	// A TLS server on loopback is still TLS: a plaintext server there refuses the handshake.
	f := newFixtureWith(t, providertest.Options{Mailboxes: defaultMailboxes(nil, nil), IMAPSecurity: provider.TransportOnThisMac},
		func(account *accounts.Account) { account.IMAP.Host = "127.0.0.1" })
	if err := f.engine.SyncNow(context.Background(), Request{AccountID: testAccount}); err == nil {
		t.Fatal("an ssl account synced against a plaintext server")
	}
}

// Gap 2 (P4-c2): without CONDSTORE a user refresh reads every flag, as Swift's manual sync did
// (reconcileRemoteState); a background pass keeps the provider's 15-minute pacing (Swift's real-time passes never
// re-read flags).
func TestRefreshSweepsFlagsWithoutCondstore(t *testing.T) {
	inbox := []providertest.Message{
		{Raw: rawMessage("<f1@example.test>", "a@example.test", "One", "1")},
		{Raw: rawMessage("<f2@example.test>", "b@example.test", "Two", "2")},
		{Raw: rawMessage("<f3@example.test>", "c@example.test", "Three", "3")},
	}
	f := newFixtureWith(t, providertest.Options{Mailboxes: defaultMailboxes(inbox, nil)}, nil)
	f.sync(Request{})
	flagged := func(messageID string) any {
		return f.rows(`SELECT is_flagged FROM messages WHERE id = ?`, identity.CanonicalMessageID(testAccount, messageID))[0]["is_flagged"]
	}
	setFlags(t, f, "2", provider.FlagFlagged)
	f.sync(Request{Trigger: TriggerBackground})
	if got := flagged("<f2@example.test>"); got != int64(0) {
		t.Fatalf("a background pass inside the interval swept flags: is_flagged = %v", got)
	}
	f.sync(Request{})
	if got := flagged("<f2@example.test>"); got != int64(1) {
		t.Fatalf("a refresh left is_flagged = %v, want 1", got)
	}
	setFlags(t, f, "3", provider.FlagFlagged)
	f.sync(Request{})
	if got := flagged("<f3@example.test>"); got != int64(1) {
		t.Fatalf("a second refresh right after left is_flagged = %v, want 1", got)
	}
}

// Gap 3 (P4-c2): a mailbox's name is its last component by the server's own delimiter, as Swift's LIST parse
// splits it, not a guess from "/" or ".".
func TestMailboxNamesUseTheListDelimiter(t *testing.T) {
	for _, test := range []struct {
		delimiter string
		names     map[string]string
	}{
		{".", map[string]string{"INBOX.Work": "Work", "Archive/2026": "Archive/2026"}},
		{"/", map[string]string{"Clients/Acme": "Acme", "v1.2 notes": "v1.2 notes"}},
	} {
		t.Run(test.delimiter, func(t *testing.T) {
			boxes := defaultMailboxes(nil, nil)
			for path := range test.names {
				boxes = append(boxes, providertest.Mailbox{Name: path})
			}
			f := newFixtureWith(t, providertest.Options{Mailboxes: boxes, Delimiter: test.delimiter}, nil)
			f.sync(Request{})
			for path, want := range test.names {
				rows := f.rows(`SELECT name FROM mailboxes WHERE path = ?`, path)
				if len(rows) != 1 || rows[0]["name"] != want {
					t.Fatalf("%q named %v, want %q", path, rows, want)
				}
			}
		})
	}
}

// Gap 4 (P4-c2): only a pass the user didn't ask for raises NewMail (Swift: incremental-scope syncs only, never a
// manual refresh), on both apps.
func TestOnlyUnaskedPassesRaiseNewMail(t *testing.T) {
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<n0@example.test>", "n@example.test", "Zero", "0")}}, nil))
	f.sync(Request{})
	f.server.Deliver("INBOX", rawMessage("<n1@example.test>", "n@example.test", "One", "1"))
	f.sync(Request{})
	if len(f.events.newMail) != 0 {
		t.Fatalf("a user refresh raised NewMail: %v", f.events.newMail)
	}
	f.server.Deliver("INBOX", rawMessage("<n2@example.test>", "n@example.test", "Two", "2"))
	f.sync(Request{Trigger: TriggerBackground})
	f.server.Deliver("INBOX", rawMessage("<n3@example.test>", "n@example.test", "Three", "3"))
	if err := f.engine.RunFor(context.Background(), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.server.Deliver("INBOX", rawMessage("<n4@example.test>", "n@example.test", "Four", "4"))
	f.sync(Request{Trigger: TriggerChange})
	want := [][]string{{identity.CanonicalMessageID(testAccount, "<n2@example.test>")},
		{identity.CanonicalMessageID(testAccount, "<n3@example.test>")}, {identity.CanonicalMessageID(testAccount, "<n4@example.test>")}}
	if fmt.Sprint(f.events.newMail) != fmt.Sprint(want) {
		t.Fatalf("NewMail = %v, want %v (background, RunFor, IDLE)", f.events.newMail, want)
	}
}

// setFlags adds flags to one INBOX UID through a second session, as another client would.
func setFlags(t *testing.T, f *fixture, uid string, flags ...provider.MessageFlag) {
	t.Helper()
	account, _ := f.accounts.Account(testAccount)
	session, err := openSession(context.Background(), account, testPassword, false)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	ref := provider.MailboxRef{Logical: logicalMailbox(testAccount), Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1},
		ExpectedUIDValidity: f.server.UIDValidity("INBOX")}
	if _, err := session.Apply(context.Background(), provider.Operation{ID: "flag-" + uid, Kind: provider.OperationSetFlags,
		SetFlags: &provider.SetFlagsOperation{Ref: provider.ProviderMessageRef{Mailbox: ref, RawID: uid}, Add: flags}}); err != nil {
		t.Fatalf("flag: %v", err)
	}
}

// Gap 5 (P4-c2): a page's attachments are read on the pass's own connection: one sign-in per pass, not one per
// attachment part.
func TestAttachmentsReuseThePassConnection(t *testing.T) {
	var inbox []providertest.Message
	for i := range 6 {
		raw := strings.Replace(string(attachmentMessage()), "<attach@example.test>", fmt.Sprintf("<attach%d@example.test>", i), 1)
		inbox = append(inbox, providertest.Message{Raw: []byte(raw)})
	}
	f := newFixture(t, defaultMailboxes(inbox, nil))
	f.sync(Request{})
	if n := f.count(`SELECT count(*) FROM incoming_message_attachments WHERE filename = 'report.pdf' AND byte_count > 0`); n != 6 {
		t.Fatalf("attachments = %d, want 6", n)
	}
	if logins := f.server.Logins(); logins != 1 {
		t.Fatalf("logins = %d, want 1 for the whole pass", logins)
	}
	// The attachment bytes are the decoded part.
	decoded, _ := base64.StdEncoding.DecodeString("JVBERi0xLjQKJcOkw7zDtsOfCg==")
	digest := sha256.Sum256(decoded)
	for _, row := range f.rows(`SELECT byte_count, sha256 FROM incoming_message_attachments`) {
		if row["byte_count"] != int64(len(decoded)) || row["sha256"] != hex.EncodeToString(digest[:]) {
			t.Fatalf("attachment %v, want the decoded PDF (%d bytes)", row, len(decoded))
		}
	}
}

// Gap 6 (P4-c2): a verification mail the sync read and left (marked \Deleted) is remembered, so the next full
// membership check doesn't read it again; an expunge forgets it.
func TestVerificationMailIsReadOnce(t *testing.T) {
	verification := []byte("Message-ID: <plainpost-account-verification-123e4567-e89b-12d3-a456-426614174000@local.plainpost>\r\n" +
		"From: " + testEmail + "\r\nTo: " + testEmail + "\r\nSubject: Plainpost account verification\r\nX-Plainpost-Account-Verification: v1\r\n" +
		"Date: Mon, 2 Nov 2026 10:00:00 +0000\r\n\r\nTesting local SMTP credentials.\r\n")
	inbox := []providertest.Message{{Raw: rawMessage("<v0@example.test>", "x@example.test", "Base", "b")}, {Raw: verification}}
	// Without CONDSTORE a refresh compares the whole membership every time.
	f := newFixtureWith(t, providertest.Options{Mailboxes: defaultMailboxes(inbox, nil)}, nil)
	f.sync(Request{})
	bodyFetches := func() int {
		n := 0
		for _, command := range f.server.Commands() {
			if strings.HasPrefix(command, "UID FETCH ") && strings.Contains(command, "BODY.PEEK[HEADER]") {
				n++
			}
		}
		return n
	}
	first := bodyFetches()
	f.sync(Request{})
	f.sync(Request{})
	if again := bodyFetches(); again != first {
		t.Fatalf("messages read %d times after two refreshes, want still %d: %v", again, first, f.server.Commands())
	}
	if uids, _ := f.store.MembershipUIDs(context.Background(), testAccount, "INBOX", f.server.UIDValidity("INBOX")); fmt.Sprint(uids) != "[1 2]" {
		t.Fatalf("membership = %v, want [1 2] (the skipped UID counted)", uids)
	}
	if n := f.count(`SELECT count(*) FROM messages WHERE subject = 'Plainpost account verification'`); n != 0 {
		t.Fatal("the verification mail was stored")
	}
	// Gone from the server (another client's expunge): the cursor forgets it.
	account, _ := f.accounts.Account(testAccount)
	session, err := openSession(context.Background(), account, testPassword, false)
	if err != nil {
		t.Fatal(err)
	}
	ref := provider.MailboxRef{Logical: logicalMailbox(testAccount), Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: f.server.UIDValidity("INBOX")}
	trash := provider.MailboxRef{Logical: ref.Logical, Provider: mail.ProviderMailbox{ID: "Trash", Epoch: 1}, ExpectedUIDValidity: f.server.UIDValidity("Trash")}
	if _, err := session.Apply(context.Background(), provider.Operation{ID: "expunge", Kind: provider.OperationMove,
		Move: &provider.MoveOperation{Ref: provider.ProviderMessageRef{Mailbox: ref, RawID: "2"}, Destination: trash}}); err != nil {
		t.Fatal(err)
	}
	session.Close()
	f.sync(Request{})
	if got := f.rows(`SELECT skipped_uids FROM core_sync_cursors WHERE mailbox_path = 'INBOX'`)[0]["skipped_uids"]; got != "" {
		t.Fatalf("skipped_uids after the expunge = %q, want empty", got)
	}
}
