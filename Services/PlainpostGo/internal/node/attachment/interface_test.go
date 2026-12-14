package attachment

import (
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

// TestAttachmentRefCanonicalIdentity catches a caller being able to supply a
// filesystem/provider identity instead of the exact projection identity.
func TestAttachmentRefCanonicalIdentity(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("11111111-2222-4333-8444-555555555555"))
	mailbox, err := identity.NewLogicalMailboxID([]byte("0123456789abcdefghijklmnopqrstuv"))
	if err != nil {
		t.Fatal("test mailbox must be valid")
	}
	ref, err := NewAttachmentRef(account, mailbox, mail.MessageID("message-1"), "2.14")
	if err != nil {
		t.Fatalf("NewAttachmentRef(canonical identity) = %v", err)
	}
	if ref == (AttachmentRef{}) {
		t.Fatal("NewAttachmentRef(canonical identity) returned a zero ref")
	}
}

// TestAttachmentRefRejectsLegacyAndTraversalForms catches a legacy or
// filesystem-shaped part identity reaching a provider or blob backend.
func TestAttachmentRefRejectsLegacyAndTraversalForms(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("11111111-2222-4333-8444-555555555555"))
	mailbox, err := identity.NewLogicalMailboxID([]byte("0123456789abcdefghijklmnopqrstuv"))
	if err != nil {
		t.Fatal("test mailbox must be valid")
	}
	for _, path := range []string{"legacy:1", "", "0", "01", "1.02", "1..2", "1/2", "1\\2", "1\x00", "١"} {
		_, err := NewAttachmentRef(account, mailbox, mail.MessageID("message-1"), path)
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("NewAttachmentRef(invalid canonical path) error = %v, want ErrInvalid", err)
		}
	}
}
