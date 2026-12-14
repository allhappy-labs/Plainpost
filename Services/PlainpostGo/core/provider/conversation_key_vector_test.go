package provider

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/convkey"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// minimalFetchFixture is a generic IMAP server whose one message's MIME tree is past maxMIMEDepth, so the sync
// keeps it minimal, and which answers the minimal header fetch with only the fields the command names.
type minimalFetchFixture struct {
	header []byte
	// fields is the HEADER.FIELDS list the client asked for, as sent.
	fields chan string
}

func (fixture minimalFetchFixture) serve(connection *tls.Conn) {
	defer connection.Close()
	_ = connection.Handshake()
	reader := bufio.NewReader(connection)
	_, _ = io.WriteString(connection, "* OK minimal fetch fixture\r\n")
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
	deep := strings.Repeat("(", maxMIMEDepth+2) + leaf + strings.Repeat(` "MIXED")`, maxMIMEDepth+2)
	envelope := `* 1 FETCH (UID 1 FLAGS (\Seen) INTERNALDATE "10-Aug-2026 12:34:56 +0000"`
	for {
		command, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(command)
		if len(fields) == 0 {
			continue
		}
		tag := fields[0]
		switch {
		case strings.Contains(command, " SELECT "):
			_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 31] stable\r\n"+tag+" OK selected\r\n")
		case strings.Contains(command, "UID SEARCH ALL"):
			_, _ = io.WriteString(connection, "* SEARCH 1\r\n"+tag+" OK searched\r\n")
		case strings.Contains(command, "BODYSTRUCTURE"):
			_, _ = io.WriteString(connection, envelope+" BODYSTRUCTURE "+deep+")\r\n"+tag+" OK metadata\r\n")
		case strings.Contains(command, "UID FETCH") && strings.Contains(command, "INTERNALDATE"):
			_, _ = io.WriteString(connection, envelope+")\r\n"+tag+" OK metadata\r\n")
		case strings.Contains(command, "BODY.PEEK[HEADER.FIELDS ("):
			_, list, _ := strings.Cut(command, "BODY.PEEK[HEADER.FIELDS (")
			list, _, _ = strings.Cut(list, ")")
			select {
			case fixture.fields <- list:
			default:
			}
			header := liveMIMEHeaderFields(fixture.header, strings.Fields(list)...)
			_, _ = io.WriteString(connection, "* 1 FETCH (BODY[HEADER.FIELDS ("+list+")] {"+strconv.Itoa(len(header))+"}\r\n"+string(header)+")\r\n"+tag+" OK header fields\r\n")
		default:
			_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
		}
	}
}

// TestVectorConversationKeyMinimalFetch reads conversation-key-v1's minimalFetch cases (convkey-3): a minimal
// message, synced through the generic runtime from a server that returns only the header fields asked for, keys on
// the root its reply headers name. The other ops are core/policy/convkey's.
func TestVectorConversationKeyMinimalFetch(t *testing.T) {
	result := contracttest.Run(t, "conversation-key-v1", "message-key-v1.json", func(t *testing.T, c contracttest.Case) {
		var op struct {
			Op string `json:"op"`
		}
		if err := json.Unmarshal(c.Input, &op); err != nil {
			t.Fatal(err)
		}
		if op.Op != "minimalFetch" {
			t.Skipf("op %s is read by core/policy/convkey", op.Op)
		}
		var in struct {
			Op      string   `json:"op"`
			Headers []string `json:"headers"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Key string `json:"key"`
		}
		c.DecodeExpect(t, &expect)
		fixture := minimalFetchFixture{header: []byte(strings.Join(in.Headers, "\r\n") + "\r\n\r\n"), fields: make(chan string, 1)}
		session, mailbox := openOversizedMailboxFixture(t, fixture)
		page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Changes) != 1 || page.Changes[0].Message == nil {
			t.Fatalf("page = %#v, want the one message", page)
		}
		message := page.Changes[0].Message
		if message.TextBody.State != BodyOmittedOversized {
			t.Fatalf("text body %v: the message wasn't kept minimal", message.TextBody.State)
		}
		if asked := <-fixture.fields; asked != minimalSyncHeaderFields {
			t.Fatalf("asked for %q, want %q", asked, minimalSyncHeaderFields)
		}
		key, err := convkey.Key(convkeyMessage(message))
		if err != nil {
			t.Fatal(err)
		}
		if key != expect.Key {
			t.Fatalf("key %s, want %s (message-id %q, in-reply-to %q, references %q)", key, expect.Key, message.RFCMessageID, message.InReplyTo, message.References)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no message-key-v1 case ran")
	}
}

// convkeyMessage is the key's reading of a synced message, as the Node's projection stores it: the Date and the
// first From addr-spec for a synthetic key.
func convkeyMessage(message *NormalizedMessage) convkey.Message {
	m := convkey.Message{MessageID: message.RFCMessageID, InReplyTo: message.InReplyTo, References: message.References, Subject: message.Subject}
	if message.SentAt != nil {
		m.Date = *message.SentAt
	}
	if len(message.From) > 0 {
		m.From = message.From[0].Mailbox
	}
	return m
}
