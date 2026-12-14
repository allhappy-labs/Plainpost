package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// oversizedMailboxFixture is a generic IMAP server whose mailbox holds many
// messages, and whose UID 2 and UID 3 each break one per-message bound: UID 2
// has a MIME tree deeper than maxMIMEDepth, UID 3 a header over
// maxMIMEHeaderBytes.
type oversizedMailboxFixture struct {
	searchUIDs int
}

func (fixture oversizedMailboxFixture) serve(connection *tls.Conn) {
	defer connection.Close()
	_ = connection.Handshake()
	reader := bufio.NewReader(connection)
	_, _ = io.WriteString(connection, "* OK oversized fixture\r\n")
	for _, response := range []string{
		"* CAPABILITY IMAP4rev1 UIDPLUS\r\n%s OK capability\r\n",
		"%s OK authenticated\r\n",
		"* CAPABILITY IMAP4rev1 UIDPLUS\r\n%s OK post-auth capability\r\n",
	} {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			return
		}
		_, _ = io.WriteString(connection, strings.ReplaceAll(response, "%s", fields[0]))
	}
	leaf := `("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "8BIT" 4 1 NIL NIL NIL)`
	for {
		command, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(command)
		if len(fields) < 1 {
			continue
		}
		tag := fields[0]
		rawID := ""
		if len(fields) > 3 && strings.EqualFold(fields[1], "UID") && strings.EqualFold(fields[2], "FETCH") {
			rawID = fields[3]
		}
		envelope := "* 1 FETCH (UID " + rawID + " FLAGS (\\Seen) INTERNALDATE \"10-Aug-2026 12:34:56 +0000\""
		switch {
		case strings.Contains(command, " SELECT "):
			_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 31] stable\r\n"+tag+" OK selected\r\n")
		case strings.Contains(command, "UID SEARCH ALL"):
			var search strings.Builder
			search.WriteString("* SEARCH")
			for uid := 1; uid <= fixture.searchUIDs; uid++ {
				search.WriteString(" ")
				search.WriteString(strconv.Itoa(uid))
			}
			_, _ = io.WriteString(connection, search.String()+"\r\n"+tag+" OK searched\r\n")
		case rawID == "7" && strings.Contains(command, "INTERNALDATE"):
			// Expunged after SEARCH: only an unsolicited FETCH for another
			// message comes back.
			_, _ = io.WriteString(connection, "* 9 FETCH (FLAGS (\\Seen))\r\n"+tag+" OK metadata\r\n")
		case rawID == "9" && strings.Contains(command, "INTERNALDATE"):
			// Unreadable even without its structure.
			_, _ = io.WriteString(connection, "* 1 FETCH (UID 9 FLAGS (\\Seen) INTERNALDATE \"not a date\")\r\n"+tag+" OK metadata\r\n")
		case strings.Contains(command, "BODYSTRUCTURE"):
			structure := leaf
			switch rawID {
			case "2":
				structure = strings.Repeat("(", maxMIMEDepth+2) + leaf + strings.Repeat(` "MIXED")`, maxMIMEDepth+2)
			case "5":
				structure = "(" + leaf + ` ("APPLICATION" "PDF" ("NAME" "UID 9") NIL NIL "BASE64" 10 NIL ("ATTACHMENT" ("FILENAME" "UID 9")) NIL) "MIXED")`
			case "6":
				structure = `("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "8BIT" NIL 1 NIL NIL NIL)`
			case "8":
				structure = "(\"TEXT\" \"PLAIN\" (\"NAME\" \"a\x01b\") NIL NIL \"8BIT\" 4 1 NIL NIL NIL)"
			}
			prefix := ""
			if rawID == "1" {
				prefix = "* 99 FETCH (FLAGS ())\r\n"
			}
			_, _ = io.WriteString(connection, prefix+envelope+" BODYSTRUCTURE "+structure+")\r\n"+tag+" OK metadata\r\n")
		case strings.Contains(command, "UID FETCH") && strings.Contains(command, "INTERNALDATE"):
			_, _ = io.WriteString(connection, envelope+")\r\n"+tag+" OK metadata\r\n")
		case strings.Contains(command, "BODY.PEEK[HEADER.FIELDS"):
			header := "Subject: kept subject " + rawID + "\r\nFrom: Sender <sender@example.invalid>\r\nMessage-ID: <kept-" + rawID + "@example.invalid>\r\n\r\n"
			_, _ = io.WriteString(connection, "* 1 FETCH (BODY[HEADER.FIELDS (DATE FROM SUBJECT MESSAGE-ID IN-REPLY-TO REFERENCES)] {"+strconv.Itoa(len(header))+"}\r\n"+header+")\r\n"+tag+" OK header fields\r\n")
		case strings.Contains(command, "BODY.PEEK[HEADER]"):
			if rawID == "3" {
				// Announce a header literal beyond maxMIMEHeaderBytes. The
				// client refuses it before reading and drops the connection.
				_, _ = io.WriteString(connection, "* 1 FETCH (BODY[HEADER] {"+strconv.Itoa(maxMIMEHeaderBytes+1)+"}\r\n")
				return
			}
			header := "Subject: normal " + rawID + "\r\nMessage-ID: <normal-" + rawID + "@example.invalid>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"
			if rawID == "10" {
				var to strings.Builder
				for index := range 300 {
					if index > 0 {
						to.WriteString(",\r\n ")
					}
					to.WriteString("r" + strconv.Itoa(index) + "@example.invalid")
				}
				header = "Subject: normal 10\r\nTo: " + to.String() + "\r\nContent-Type: text/plain; charset=x-unknown-charset\r\nContent-Transfer-Encoding: x-unknown\r\n\r\n"
			}
			_, _ = io.WriteString(connection, "* 1 FETCH (BODY[HEADER] {"+strconv.Itoa(len(header))+"}\r\n"+header+")\r\n"+tag+" OK header\r\n")
		case strings.Contains(command, "BODY.PEEK[1]"):
			_, _ = io.WriteString(connection, "* 1 FETCH (BODY[1] {4}\r\nbody)\r\n"+tag+" OK body\r\n")
		default:
			_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
		}
	}
}

// openOversizedMailboxFixture opens a generic session on a fixture server
// (oversizedMailboxFixture, or another that answers its login the same way)
// and returns the mailbox it serves.
func openOversizedMailboxFixture(t *testing.T, fixture interface{ serve(*tls.Conn) }) (ProviderSession, MailboxRef) {
	t.Helper()
	certificate, roots := localCertificate(t, "localhost")
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	go func() {
		for {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go fixture.serve(connection.(*tls.Conn))
		}
	}()
	account, _ := identity.ParseAccountID("72727272-7272-4272-8272-727272727272")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x72}, 32))
	config := SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "localhost", Port: uint16(listener.Addr().(*net.TCPAddr).Port), Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}
	opened, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return opened, MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "All Mail", Epoch: 1}, ExpectedUIDValidity: 31}
}

// A big mailbox answers UID SEARCH ALL with one untagged line far longer than
// the 64 KiB IMAP line bound (about 9,000 UIDs fill it). That one line is the
// mailbox's membership, not a single oversized message, so the baseline must
// read it instead of durably blocking the mailbox with resource_limit.
func TestSynchronizeReadsASearchResponseLongerThanOneIMAPLine(t *testing.T) {
	session, mailbox := openOversizedMailboxFixture(t, oversizedMailboxFixture{searchUIDs: 30000})
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
	if err != nil {
		t.Fatalf("Synchronize() over a %d-UID mailbox = %v, want the first page", 30000, err)
	}
	if len(page.Changes) != 1 || page.Changes[0].Ref.RawID != "1" || !page.HasMore {
		t.Fatalf("Synchronize() page = %#v, want UID 1 and more to come", page)
	}
}

// One message over a per-message MIME bound must not stop the mailbox: it is
// kept with its identity and minimal metadata, its body marked
// omitted_oversized, and the page goes on to the next message.
func TestSynchronizeKeepsAMessageOverAMIMELimitAndContinues(t *testing.T) {
	session, mailbox := openOversizedMailboxFixture(t, oversizedMailboxFixture{searchUIDs: 4})
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 4})
	if err != nil {
		t.Fatalf("Synchronize() = %v, want messages over a MIME limit kept as omitted_oversized", err)
	}
	if len(page.Changes) != 4 || page.HasMore {
		t.Fatalf("Synchronize() page = %#v, want all four messages", page)
	}
	for index, change := range page.Changes {
		rawID := strconv.Itoa(index + 1)
		message := change.Message
		if change.Kind != ChangeUpsert || change.Ref.RawID != rawID || message == nil {
			t.Fatalf("change %d = %#v", index, change)
		}
		if message.ReceivedAt.IsZero() || message.ProviderStableID == "" || len(message.Flags) != 1 || message.Flags[0] != FlagSeen {
			t.Fatalf("message %s lost its identity or metadata: %#v", rawID, message)
		}
		switch rawID {
		case "2", "3":
			if message.TextBody.State != BodyOmittedOversized || message.HTMLBody.State != BodyAbsent || len(message.Parts) != 0 {
				t.Fatalf("oversized message %s bodies = %#v / %#v parts=%#v, want omitted_oversized text and no parts", rawID, message.TextBody, message.HTMLBody, message.Parts)
			}
			if message.Subject != "kept subject "+rawID || message.RFCMessageID != "<kept-"+rawID+"@example.invalid>" || len(message.From) != 1 || message.From[0].Mailbox != "sender@example.invalid" {
				t.Fatalf("oversized message %s header = subject %q id %q from %#v", rawID, message.Subject, message.RFCMessageID, message.From)
			}
		default:
			if message.TextBody.State != BodyComplete || message.TextBody.Value != "body" || message.Subject != "normal "+rawID {
				t.Fatalf("ordinary message %s = %#v", rawID, message)
			}
		}
	}
}

func TestSyncMetadataCommandWithoutStructureKeepsGmailIdentity(t *testing.T) {
	if got := syncMinimalMetadataCommand("9", true); got != "UID FETCH 9 (UID FLAGS INTERNALDATE X-GM-MSGID X-GM-THRID X-GM-LABELS)" {
		t.Fatalf("Gmail minimal metadata command = %q", got)
	}
	if got := syncMinimalMetadataCommand("9", false); got != "UID FETCH 9 (UID FLAGS INTERNALDATE)" {
		t.Fatalf("generic minimal metadata command = %q", got)
	}
}

// One page holding one of each odd message the audit found next to ordinary
// ones. Each is kept whole, kept minimal, left out as expunged, or skipped
// with its reason; none fails the page, and the cursor moves past them all.
func TestSynchronizeCarriesAPoisonCorpusPage(t *testing.T) {
	session, mailbox := openOversizedMailboxFixture(t, oversizedMailboxFixture{searchUIDs: 10})
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 10})
	if err != nil {
		t.Fatalf("Synchronize(poison corpus) = %v", err)
	}
	if page.NextCursor == "" || page.HasMore {
		t.Fatalf("poison page cursor = %q more=%t, want one complete page", page.NextCursor, page.HasMore)
	}
	byUID := map[string]ProviderMessageChange{}
	for _, change := range page.Changes {
		byUID[change.Ref.RawID] = change
	}
	if _, present := byUID["7"]; present || len(page.Changes) != 9 {
		t.Fatalf("poison page has %d changes (expunged UID 7 present=%t), want 9 without it", len(page.Changes), present)
	}
	whole := func(rawID string) *NormalizedMessage {
		t.Helper()
		change := byUID[rawID]
		if change.Kind != ChangeUpsert || change.Message == nil || change.Message.TextBody.State != BodyComplete {
			t.Fatalf("UID %s = %#v, want kept whole", rawID, change)
		}
		return change.Message
	}
	whole("1")
	if message := whole("5"); len(message.Parts) != 1 || message.Parts[0].Filename != "UID 9" {
		t.Fatalf("UID 5 parts = %#v, want the attachment named \"UID 9\"", message.Parts)
	}
	if message := whole("6"); message.partDescriptors[0].DeclaredSize != 0 {
		t.Fatalf("UID 6 NIL size = %d, want 0", message.partDescriptors[0].DeclaredSize)
	}
	for _, rawID := range []string{"2", "3", "8"} {
		change := byUID[rawID]
		if change.Kind != ChangeUpsert || change.Message == nil || change.Message.TextBody.State != BodyOmittedOversized || change.Message.ReceivedAt.IsZero() {
			t.Fatalf("UID %s = %#v, want kept minimal", rawID, change)
		}
	}
	if change := byUID["9"]; change.Kind != ChangeSkipped || change.SkipTag != TagProtocol || change.Message != nil {
		t.Fatalf("UID 9 = %#v, want skipped as protocol", change)
	}
	if change := byUID["10"]; change.Kind != ChangeUpsert || change.Message == nil || len(change.Message.To) != maxMIMEAddressEntries {
		t.Fatalf("UID 10 = %#v, want kept with its To list at the bound", change)
	}
}
