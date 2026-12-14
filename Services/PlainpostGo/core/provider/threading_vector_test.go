package provider

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/threading-v1, which is Go only since P5-h2 (Swift no longer computes thread IDs).
// Each message's headers go through the production header normaliser (normalizeMIMEHeaders, the twin of the apps'
// MIMEHeaderCanonicalizer), and the case's messages, as one account's stored set, through
// core/policy/threading.ThreadIDs, the core's rule (Spec A phase 5, decision 10: the apps' formula applied to the top
// of each message's parent chain, with Gmail's threads, X-GM-THRID, on top for a Gmail case). The core meets every
// case. core/engine/device's TestThreadingVectorsInEveryArrivalOrder checks that the store keeps exactly these IDs
// whatever order the messages arrive in. The Node's own Gmail rule (syncMessageIdentities: the provider thread ID) is
// checked against the Gmail cases by TestThreadingNodeGmailThreadIDs.

type threadingVectorMessage struct {
	Key            string `json:"key"`
	MessageID      string `json:"messageID"`
	InReplyTo      string `json:"inReplyTo"`
	References     string `json:"references"`
	Subject        string `json:"subject"`
	From           string `json:"from"`
	Date           string `json:"date"`
	GmailMessageID string `json:"gmailMessageID"`
	GmailThreadID  string `json:"gmailThreadID"`
}

type threadingVectorInput struct {
	Provider string                   `json:"provider"`
	Messages []threadingVectorMessage `json:"messages"`
}

type threadingVectorExpect struct {
	Threads [][]string `json:"threads"`
}

func TestVectorThreadingGrouping(t *testing.T) {
	result := contracttest.Run(t, "threading-v1", "grouping-v1.json", func(t *testing.T, c contracttest.Case) {
		got, want := coreThreadingCase(t, c)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("[%s] threads %v, want %v", c.ID, got, want)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no threading-v1 case ran")
	}
}

// TestVectorThreadingPendingStillMissed checks that a case pending on Go (none since P5-h1b) still differs from
// expect: once the core meets one, its pending must drop "go" in the same commit, or the case stays unchecked here.
func TestVectorThreadingPendingStillMissed(t *testing.T) {
	vectors, err := contracttest.Load("threading-v1", "grouping-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range vectors.Cases {
		if c.Pending.Go == "" {
			continue
		}
		t.Run(c.ID, func(t *testing.T) {
			if got, want := coreThreadingCase(t, c); reflect.DeepEqual(got, want) {
				t.Fatalf("[%s] the core now meets this case: drop \"go\" from its pending and its id from the fixture description", c.ID)
			}
		})
	}
}

// TestThreadingNodeGmailThreadIDs keeps the Node's Gmail rule pinned: every Gmail case groups by X-GM-THRID through
// the FETCH envelope parser and syncMessageIdentities, which is the vectors' target rule for Gmail.
func TestThreadingNodeGmailThreadIDs(t *testing.T) {
	vectors, err := contracttest.Load("threading-v1", "grouping-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	gmail := 0
	for _, c := range vectors.Cases {
		var in threadingVectorInput
		c.DecodeInput(t, &in)
		if in.Provider != string(ProviderGmail) {
			continue
		}
		gmail++
		t.Run(c.ID, func(t *testing.T) {
			if got, want := nodeThreadingCase(t, c); !reflect.DeepEqual(got, want) {
				t.Fatalf("[%s] the Node's Gmail threads %v, want %v", c.ID, got, want)
			}
		})
	}
	if gmail == 0 {
		t.Fatal("threading-v1 has no Gmail case")
	}
}

// coreThreadingCase returns the core's grouping of the case's messages and the expected one.
func coreThreadingCase(t *testing.T, c contracttest.Case) (got, want [][]string) {
	t.Helper()
	var in threadingVectorInput
	c.DecodeInput(t, &in)
	var expect threadingVectorExpect
	c.DecodeExpect(t, &expect)
	stored := make([]threading.Message, len(in.Messages))
	for index, message := range in.Messages {
		normalized, err := normalizeMIMEHeaders(strings.NewReader(threadingVectorHeader(message)))
		if err != nil {
			t.Fatalf("[%s] %s: the header normaliser refuses the headers: %v", c.ID, message.Key, err)
		}
		inReplyTo, sender := "", "unknown@example.invalid"
		if len(normalized.InReplyTo) > 0 {
			inReplyTo = normalized.InReplyTo[0]
		}
		if len(normalized.From) > 0 {
			sender = normalized.From[0].Mailbox
		}
		stored[index] = threading.Message{Key: message.Key, MessageID: normalized.RFCMessageID, InReplyTo: inReplyTo,
			References: normalized.References, Subject: normalized.Subject, Sender: sender}
		if normalized.SentAt != nil {
			stored[index].Sent = float64(normalized.SentAt.Unix())
		}
		if in.Provider == string(ProviderGmail) {
			stored[index].ProviderThreadID = message.GmailThreadID
		}
	}
	ids := threading.ThreadIDs("acc-threading", stored)
	threadOf := make([]string, len(in.Messages))
	for index, message := range in.Messages {
		threadOf[index] = ids[message.Key]
	}
	return groupThreads(in.Messages, threadOf), expect.Threads
}

func groupThreads(messages []threadingVectorMessage, threadOf []string) (got [][]string) {
	threadIndex := map[string]int{}
	for index, thread := range threadOf {
		position, known := threadIndex[thread]
		if !known {
			position = len(got)
			threadIndex[thread] = position
			got = append(got, nil)
		}
		got[position] = append(got[position], messages[index].Key)
	}
	return got
}

// nodeThreadingCase returns the Node's grouping (syncMessageIdentities) of the case's messages and the expected one.
func nodeThreadingCase(t *testing.T, c contracttest.Case) (got, want [][]string) {
	t.Helper()
	var in threadingVectorInput
	c.DecodeInput(t, &in)
	var expect threadingVectorExpect
	c.DecodeExpect(t, &expect)
	kind := ProviderKind(in.Provider)
	mailbox := MailboxRef{Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	mailbox.Logical[0] = 7
	threadOf := make([]string, len(in.Messages))
	for index, message := range in.Messages {
		rawID := fmt.Sprint(index + 1)
		fetch := "* " + rawID + " FETCH (UID " + rawID + ` FLAGS (\Seen) INTERNALDATE "07-Nov-2026 09:00:00 +0000"`
		if kind == ProviderGmail {
			fetch += " X-GM-MSGID " + message.GmailMessageID + " X-GM-THRID " + message.GmailThreadID + " X-GM-LABELS ()"
		}
		envelope, err := parseSyncMinimalEnvelope([]string{fetch + ")"}, kind, rawID)
		if err != nil {
			t.Fatalf("[%s] %s: the envelope parser refuses %q: %v", c.ID, message.Key, fetch, err)
		}
		if _, err := normalizeMIMEHeaders(strings.NewReader(threadingVectorHeader(message))); err != nil {
			t.Fatalf("[%s] %s: the header normaliser refuses the headers: %v", c.ID, message.Key, err)
		}
		_, threadOf[index] = syncMessageIdentities(envelope, mailbox, rawID)
	}
	return groupThreads(in.Messages, threadOf), expect.Threads
}

func threadingVectorHeader(message threadingVectorMessage) string {
	var header strings.Builder
	for _, field := range [][2]string{
		{"Message-ID", message.MessageID}, {"In-Reply-To", message.InReplyTo}, {"References", message.References},
		{"From", message.From}, {"Subject", message.Subject}, {"Date", message.Date},
	} {
		if field[1] != "" {
			header.WriteString(field[0] + ": " + field[1] + "\r\n")
		}
	}
	header.WriteString("\r\n")
	return header.String()
}
