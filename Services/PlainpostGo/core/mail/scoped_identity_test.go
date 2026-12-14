package mail

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestScopedProviderIdentityKeepsPrimaryAndSeparatesOtherAccounts(t *testing.T) {
	a, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{1}, 32))
	b, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{2}, 32))
	if got := ScopedProviderIdentity(a, true, "1789"); got != "1789" {
		t.Fatalf("primary identity rewritten: %q", got)
	}
	x, y := ScopedProviderIdentity(a, false, "1789"), ScopedProviderIdentity(b, false, "1789")
	if x == y || !strings.HasPrefix(x, "gm2.") || len(x) != 44 || MessageID(x).Validate() != nil {
		t.Fatalf("non-primary identities collide or are invalid: %q %q", x, y)
	}
}

// The namespaced form is a pinned derivation: a stored message keeps its ID
// only if every Node release derives exactly these bytes.
func TestScopedProviderIdentityIsPinnedAndRawSensitive(t *testing.T) {
	a, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{1}, 32))
	digest := sha256.Sum256(append(append(bytes.Repeat([]byte{1}, 32), 0), []byte("1789")...))
	if got, want := ScopedProviderIdentity(a, false, "1789"), "gm2."+hex.EncodeToString(digest[:])[:40]; got != want {
		t.Fatalf("namespaced identity = %q, want %q", got, want)
	}
	if ScopedProviderIdentity(a, false, "1789") == ScopedProviderIdentity(a, false, "1790") {
		t.Fatal("different raw identities collide within one account")
	}
}
