package secrets

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestAttachmentBlobLocatorKeyIsClosedAndExactly32Bytes catches both a stale
// secret-kind spelling and accidental acceptance of a short/long key before
// envelope encryption or database I/O begins.
func TestAttachmentBlobLocatorKeyIsClosedAndExactly32Bytes(t *testing.T) {
	ref := attachmentRef(t, SecretKindAttachmentBlobLocatorKey)
	for _, size := range []int{0, 1, 31, 33, 64} {
		if err := validateSecretValue(ref, make([]byte, size)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("locator key accepted %d bytes", size)
		}
	}
	if err := validateSecretValue(ref, make([]byte, 32)); err != nil {
		t.Fatal("locator key rejected exactly 32 bytes")
	}
}

// The wrap root is one generation's key, or two while a rotation rewraps:
// u64be(generation) ‖ key, the current generation first.
func TestAttachmentBlobWrapRootIsGenerationsAndKeys(t *testing.T) {
	ref := attachmentRef(t, SecretKindAttachmentBlobWrapRoot)
	value := func(generations ...uint64) []byte {
		var out []byte
		for _, generation := range generations {
			out = binary.BigEndian.AppendUint64(out, generation)
			out = append(out, make([]byte, 32)...)
		}
		return out
	}
	for _, good := range [][]byte{value(1), value(7), value(2, 1), value(9, 3)} {
		if err := validateSecretValue(ref, good); err != nil {
			t.Fatalf("wrap root %x refused: %v", good[:min(len(good), 8)], err)
		}
	}
	for name, bad := range map[string][]byte{
		"empty": nil, "bare key": make([]byte, 32), "short": value(1)[:39], "long": append(value(1), 0),
		"generation 0": value(0), "previous 0": value(2, 0), "previous not older": value(2, 2), "previous newer": value(2, 3),
		"three generations": value(3, 2, 1),
	} {
		if err := validateSecretValue(ref, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("wrap root %s accepted", name)
		}
	}
}

func attachmentRef(t *testing.T, kind SecretKind) SecretRef {
	t.Helper()
	account, err := identity.ParseAccountID("00000000-0000-4000-8000-000000000099")
	if err != nil {
		t.Fatal("test account must be valid")
	}
	ref, err := NewAccountSecretRef(account, kind)
	if err != nil {
		t.Fatalf("%s must be an account-scoped closed kind", kind)
	}
	return ref
}
