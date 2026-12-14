package convkey

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
)

// Canon is message-identity-v1's canonical form: wherever it keeps a value, that value is what
// identity.CanonicalMessageID hashes for the raw one.
func TestCanonMatchesMessageIdentity(t *testing.T) {
	for _, raw := range []string{"<a@b>", " <A@B> ", "　<İ@X>\n", "<ÄÖÜ@例え.JP>", "​<x.y@z>\t"} {
		canonical := Canon(raw)
		if canonical == "" {
			t.Fatalf("Canon(%q) is absent", raw)
		}
		if identity.CanonicalMessageID("acc", raw) != identity.CanonicalMessageID("acc", canonical) {
			t.Fatalf("Canon(%q) = %q differs from message-identity-v1's form", raw, canonical)
		}
	}
	for _, raw := range []string{"", "a@b", "<>", "<a b@c>", "<a b@c>", "<<a@b>>", "<a@b> x", "<a@b", "a@b>"} {
		if got := Canon(raw); got != "" {
			t.Fatalf("Canon(%q) = %q, want absent", raw, got)
		}
	}
}

// headerTops is the top threading.HeaderThreadIDs reaches: every message's header thread ID is the formula of its top.
func TestHeaderTopsMatchThreading(t *testing.T) {
	messages := []threading.Message{
		{Key: "1", MessageID: "<r@x>"},
		{Key: "2", MessageID: "<a@x>", InReplyTo: "<r@x>", References: []string{"<r@x>"}},
		{Key: "3", MessageID: "<b@x>", InReplyTo: "<a@x>"},
		{Key: "4", MessageID: "<c1@x>", InReplyTo: "<c2@x>"},
		{Key: "5", MessageID: "<c2@x>", InReplyTo: "<c1@x>"},
		{Key: "6", MessageID: "<r@x>", Subject: "duplicate Message-ID"},
		{Key: "7", Subject: "no ids", Sender: "s@x"},
		{Key: "8", InReplyTo: "<missing@x>", References: []string{"<root@x>", "<missing@x>"}},
	}
	tops := headerTops(messages)
	headers := threading.HeaderThreadIDs("acc", messages)
	for i, m := range messages {
		top := messages[tops[i]]
		want := threading.ThreadID("acc", top.MessageID, top.InReplyTo, top.References, top.Subject, top.Sender)
		if headers[m.Key] != want {
			t.Fatalf("message %s: top %s gives %s, threading has %s", m.Key, top.Key, want, headers[m.Key])
		}
	}
}

func TestKeySetsRefusesDuplicateKeys(t *testing.T) {
	_, err := KeySets("acc", "", []StoredMessage{{Key: "1", Message: Message{MessageID: "<a@x>"}}, {Key: "1", Message: Message{MessageID: "<b@x>"}}})
	if err == nil {
		t.Fatal("duplicate keys were accepted")
	}
}

func TestKeySetsNeedsAddressForGmailThreads(t *testing.T) {
	_, err := KeySets("acc", "", []StoredMessage{{Key: "1", Message: Message{MessageID: "<a@x>"}, GmailThreadID: "1"}})
	if err == nil {
		t.Fatal("a Gmail thread without an account address was accepted")
	}
}

func TestValid(t *testing.T) {
	for _, value := range []string{"cv1_0123456789abcdef0123456789abcdef01234567", "gmt1_0123456789abcdef0123456789abcdef01234567"} {
		if !Valid(value) {
			t.Fatalf("%s is refused", value)
		}
	}
	for _, value := range []string{"", "cv1_", "cv1_0123456789ABCDEF0123456789abcdef01234567", "cv2_0123456789abcdef0123456789abcdef01234567",
		"cv1_0123456789abcdef0123456789abcdef0123456"} {
		if Valid(value) {
			t.Fatalf("%s is accepted", value)
		}
	}
}

func TestValidMessageKey(t *testing.T) {
	for _, value := range []string{"cv1_0123456789abcdef0123456789abcdef01234567", "cv1s_0123456789abcdef0123456789abcdef01234567",
		"cvl_0123456789abcdef0123456789abcdef01234567"} {
		if !ValidMessageKey(value) {
			t.Fatalf("%s is refused", value)
		}
	}
	for _, value := range []string{"", "gmt1_0123456789abcdef0123456789abcdef01234567", "cv1_0123456789abcdef0123456789abcdef0123456"} {
		if ValidMessageKey(value) {
			t.Fatalf("%s is accepted", value)
		}
	}
}
