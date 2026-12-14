package postgres

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestProjectGenericMailboxAssignmentUsesOnlySafeDurableFacts(t *testing.T) {
	account, err := identity.ParseAccountID("40000000-0000-4000-8000-000000000901")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	profile := provider.GenericProfile{ProviderIdentity: "acceptance@example.test", Overrides: provider.MailboxOverrides{SentID: "Sent", TrashID: "Trash"}}

	assignment, err := projectGenericMailboxAssignment(account, logical, "INBOX", 7, profile, provider.SpecialUseNone)
	if err != nil {
		t.Fatalf("projectGenericMailboxAssignment() = %v", err)
	}
	if assignment.ProviderKind != provider.ProviderGeneric || assignment.ProviderIdentity != "acceptance@example.test" || assignment.DisplayName != "Inbox" || assignment.Role != provider.SpecialUseInbox {
		t.Fatalf("generic assignment = %#v", assignment)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(assignment.MailboxHandle)
	if err != nil || len(decoded) != 32 || strings.Contains(assignment.MailboxHandle, "INBOX") {
		t.Fatalf("generic handle = %q, decoded=%d, err=%v; want opaque 32-byte handle", assignment.MailboxHandle, len(decoded), err)
	}

	repeated, err := projectGenericMailboxAssignment(account, logical, "INBOX", 7, profile, provider.SpecialUseNone)
	if err != nil || repeated.MailboxHandle != assignment.MailboxHandle {
		t.Fatalf("generic handle is not deterministic: first=%#v repeated=%#v err=%v", assignment, repeated, err)
	}
}

func TestProjectGenericMailboxAssignmentRejectsAmbiguousRole(t *testing.T) {
	account, _ := identity.ParseAccountID("40000000-0000-4000-8000-000000000902")
	logical, _ := identity.NewLogicalMailboxID([]byte("01234567890123456789012345678902"))
	_, err := projectGenericMailboxAssignment(account, logical, "INBOX", 1, provider.GenericProfile{ProviderIdentity: "acceptance@example.test"}, provider.SpecialUseSent)
	if !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("ambiguous generic role error = %v, want provider.ErrConflict", err)
	}
}

func TestProjectGenericMailboxAssignmentKeepsLegacyProfileReadOnly(t *testing.T) {
	account, _ := identity.ParseAccountID("40000000-0000-4000-8000-000000000903")
	logical, _ := identity.NewLogicalMailboxID([]byte("01234567890123456789012345678903"))

	assignment, err := projectGenericMailboxAssignment(account, logical, "INBOX", 1, provider.GenericProfile{}, provider.SpecialUseInbox)
	if err != nil {
		t.Fatal(err)
	}
	if assignment.ProviderIdentity != "" {
		t.Fatalf("legacy/read-only assignment identity = %q; want unavailable", assignment.ProviderIdentity)
	}
}
