package provider

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestGenericProviderMessageIdentityBindsMailboxEpochAndUID(t *testing.T) {
	mailbox := MailboxRef{Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 3}}
	first := genericProviderMessageIdentity(mailbox, "1")
	if first == "" || len(first) != 64 {
		t.Fatalf("identity = %q, want bounded SHA-256 identity", first)
	}
	if first != genericProviderMessageIdentity(mailbox, "1") {
		t.Fatal("identity is not deterministic")
	}
	if first == genericProviderMessageIdentity(MailboxRef{Provider: mail.ProviderMailbox{ID: "SENT", Epoch: 3}}, "1") || first == genericProviderMessageIdentity(mailbox, "2") {
		t.Fatal("identity does not bind mailbox and UID")
	}
	if first == genericProviderMessageIdentity(MailboxRef{Logical: identity.LogicalMailboxID{2}, Provider: mailbox.Provider}, "1") {
		t.Fatal("identity does not bind logical mailbox")
	}
}

func TestGenericSyncEnvelopeAcceptsVendorlessUIDMetadata(t *testing.T) {
	line := `* 1 FETCH (UID 1 FLAGS () INTERNALDATE "10-Aug-2026 12:34:56 +0000" BODYSTRUCTURE ("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "8BIT" 5 1 NIL NIL NIL))`
	envelope, err := parseSyncEnvelope([]string{line}, ProviderGeneric, "1")
	if err != nil {
		t.Fatalf("parseSyncEnvelope() = %v", err)
	}
	if envelope.providerStableID != "" || envelope.providerThreadID != "" {
		t.Fatalf("generic vendor identities = %q/%q, want absent", envelope.providerStableID, envelope.providerThreadID)
	}
}
