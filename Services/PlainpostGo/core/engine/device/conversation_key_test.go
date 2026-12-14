package device

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/convkey"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// A synced message carries its conversation key from the provider's headers as read (conversation-key-v1), before
// the store's substitutions: a message without a From or a Date takes the local key of its account and the provider's
// stable ID, not a synthetic key of "unknown@example.invalid" and the arrival time.
func TestASyncedMessageCarriesItsConversationKey(t *testing.T) {
	key := func(m convkey.Message) string {
		t.Helper()
		value, err := convkey.Key(m)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	sent := time.Date(2026, 1, 2, 3, 4, 5, 600_000_000, time.UTC)
	reply := provider.NormalizedMessage{RFCMessageID: "<reply@x>", InReplyTo: []string{"<root@x>"}, Subject: "Re: Plan",
		From: []provider.Address{{Mailbox: "ann@example.com"}}, SentAt: &sent, ReceivedAt: sent}
	if got, want := incomingMessage("acc-1", "INBOX", "inbox", 1, 7, &reply).ConversationKey,
		key(convkey.Message{MessageID: "<root@x>"}); got != want {
		t.Errorf("reply: %q, want the root's %q", got, want)
	}

	bare := provider.NormalizedMessage{ProviderStableID: "imap:INBOX:1:8", ReceivedAt: sent}
	incoming := incomingMessage("acc-1", "INBOX", "inbox", 1, 8, &bare)
	if incoming.FromEmail != unknownSender || incoming.SentAt == nil {
		t.Fatalf("the store's row substitutes: from %q, sent %v", incoming.FromEmail, incoming.SentAt)
	}
	if got, want := incoming.ConversationKey, key(convkey.Message{AccountID: "acc-1", ProviderStableID: "imap:INBOX:1:8"}); got != want {
		t.Errorf("bare: %q, want the local %q", got, want)
	}
	bare.ProviderStableID = ""
	incoming = incomingMessage("acc-1", "INBOX", "inbox", 1, 8, &bare)
	if got, want := incoming.ConversationKey, key(convkey.Message{AccountID: "acc-1", ProviderStableID: incoming.ID}); got != want {
		t.Errorf("bare without a stable ID: %q, want the local key of the row ID %q", got, want)
	}
}
