package mirror

// Ports of Tests/PlainpostNodeMailModeTests/NodeMailMirrorMappingBccTests.swift and
// NodeMailMirrorMappingListUnsubscribeTests.swift over mapContent (NodeMailMirrorMapping.content).

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
)

func mappingBody(state mailmode.BodyState, value *string) mailmode.Body {
	return mailmode.Body{State: state, Value: value}
}

func mappingMessage(id string, from mailmode.Address, subject string, to string) mailmode.Message {
	sent := "2026-08-26T10:00:00Z"
	return mailmode.Message{Attachments: []mailmode.Attachment{}, BCC: []mailmode.Address{}, CC: []mailmode.Address{},
		Flags: []string{}, From: []mailmode.Address{from}, HTMLBody: mappingBody(mailmode.BodyAbsent, nil), ID: id,
		InReplyTo: []string{}, Labels: []string{}, ReceivedAt: sent, References: []string{}, ReplyTo: []mailmode.Address{},
		SentAt: &sent, Subject: subject, TextBody: mappingBody(mailmode.BodyComplete, rfc("Body")), ThreadID: "thread-1",
		To: []mailmode.Address{{Mailbox: to}}}
}

// MARK: - NodeMailMirrorMappingBccTests

func TestMirroredContentCarriesTheBcc(t *testing.T) {
	message := mappingMessage("node-1", mailmode.Address{DisplayName: "Me", Mailbox: "me@example.com"}, "Plan", "maria@example.org")
	message.BCC = []mailmode.Address{{Mailbox: "boss@example.com"}}
	content := mapContent(message, "m1", rfc("<m1@example.com>"), nil)
	sameList(t, content.metadata.Bcc, []string{"boss@example.com"}, "bcc")
}

// A mirrored reply keeps its thread headers, so a device-side Mute (thread rule) matches it.
func TestMirroredContentCarriesTheThreadHeaders(t *testing.T) {
	message := mappingMessage("node-2", mailmode.Address{DisplayName: "New", Mailbox: "new@y.com"}, "Re: Plan", "me@example.com")
	message.InReplyTo = []string{"<root@x.com>"}
	message.References = []string{"<root@x.com>", "<r1@z.com>"}
	content := mapContent(message, "m2", rfc("<r2@y.com>"), nil)
	summary := content.message
	if summary.RFCMessageID == nil || *summary.RFCMessageID != "<r2@y.com>" {
		t.Fatalf("rfcMessageID %v", summary.RFCMessageID)
	}
	if summary.InReplyTo == nil || *summary.InReplyTo != "<root@x.com>" {
		t.Fatalf("inReplyTo %v", summary.InReplyTo)
	}
	sameList(t, summary.References, []string{"<root@x.com>", "<r1@z.com>"}, "references")
	mute := triage.MakeMuteRule(triage.MuteTarget{Kind: triage.MuteThread, RootMessageID: "root@x.com", Subject: "Plan", AccountID: "a"},
		time.Unix(1_800_000_000, 0))
	// The rule sees the summary's headers (Swift's MailRuleEvaluation over the MessageSummary).
	candidate := rules.Message{From: summary.From, To: summary.To, CC: summary.Cc, Subject: summary.Subject,
		RFCMessageID: *summary.RFCMessageID, InReplyTo: []string{*summary.InReplyTo}, References: summary.References}
	if !rules.Matches(candidate, "a", mute) {
		t.Fatal("the mute rule doesn't match the mirrored reply")
	}
}

// MARK: - NodeMailMirrorMappingListUnsubscribeTests

func listUnsubscribeMessage(listUnsubscribe, post *string, from string) mailmode.Message {
	message := mappingMessage("node-1", mailmode.Address{DisplayName: "News", Mailbox: from}, "Weekly", "me@example.com")
	sent := "2026-10-28T10:00:00Z"
	message.ReceivedAt, message.SentAt = sent, &sent
	message.ListUnsubscribe, message.ListUnsubscribePost = listUnsubscribe, post
	return message
}

func listUnsubscribeContent(message mailmode.Message) content {
	return mapContent(message, "m1", rfc("<m1@example.com>"), nil)
}

func TestMirroredContentCarriesListUnsubscribe(t *testing.T) {
	value := listUnsubscribeContent(listUnsubscribeMessage(
		rfc("<mailto:leave@lists.example.test>, <https://lists.example.test/u?id=42>"), rfc("List-Unsubscribe=One-Click"),
		"news@lists.example.test")).message.ListUnsubscribeJSON
	if value == nil {
		t.Fatal("no List-Unsubscribe")
	}
	var parsed struct {
		HTTPSURL string `json:"httpsURL"`
		Mailto   string `json:"mailto"`
		OneClick bool   `json:"oneClick"`
	}
	if err := json.Unmarshal([]byte(*value), &parsed); err != nil {
		t.Fatal(err)
	}
	eq(t, parsed.HTTPSURL, "https://lists.example.test/u?id=42", "httpsURL")
	eq(t, parsed.Mailto, "mailto:leave@lists.example.test", "mailto")
	eq(t, parsed.OneClick, true, "oneClick")
}

// The core classifies a mirrored message with the Node's List-Unsubscribe, so the commit hands it the header as the
// Node sent it, with the Node's thread ID; the summary carries no thread.
func TestTheCommitCarriesTheNodesListUnsubscribeAndThreadID(t *testing.T) {
	person := "anna.smith@example.test"
	if got := listUnsubscribeContent(listUnsubscribeMessage(nil, nil, person)).listUnsubscribe; got != nil {
		t.Fatalf("listUnsubscribe %q, want none", *got)
	}
	listed := listUnsubscribeContent(listUnsubscribeMessage(rfc("<mailto:leave@example.test>"), nil, person))
	if listed.listUnsubscribe == nil || *listed.listUnsubscribe != "<mailto:leave@example.test>" {
		t.Fatalf("listUnsubscribe %v", listed.listUnsubscribe)
	}
	eq(t, listed.providerThreadID, "thread-1", "providerThreadID")
	// Swift's summary.threadID is nil: sqlite.MirroredMessage has no thread field (the core threads the commit).
}

func TestAMessageWithoutTheHeadersHasNone(t *testing.T) {
	if value := listUnsubscribeContent(listUnsubscribeMessage(nil, nil, "news@lists.example.test")).message.ListUnsubscribeJSON; value != nil {
		t.Fatalf("listUnsubscribe %q, want none", *value)
	}
}

// A message without a Date (or one that doesn't parse) is dated by its arrival, as the device sync dates one
// (engine/device convert): an undated row would sort below every list's older-mail cut and wait there until its
// folder is paged whole, though its folder's count holds it.
func TestMirroredContentDatesUndatedMailByItsArrival(t *testing.T) {
	arrived := float64(time.Date(2026, 8, 26, 10, 0, 0, 0, time.UTC).Unix())
	for _, sent := range []*string{nil, rfc("not a date")} {
		message := mappingMessage("node-3", mailmode.Address{Mailbox: "a@example.com"}, "Undated", "me@example.com")
		message.SentAt = sent
		summary := mapContent(message, "m3", rfc("<m3@example.com>"), nil).message
		if summary.SentAt == nil || *summary.SentAt != arrived {
			t.Fatalf("sentAt of a message dated %v = %v; want its arrival %v", sent, summary.SentAt, arrived)
		}
	}
}
