package mail

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// scopedProviderIdentityPrefix marks a Gmail identifier namespaced to one
// non-primary provider account. Raw X-GM-MSGID/X-GM-THRID values are decimal,
// so the prefix can never collide with a primary account's historical ID.
const scopedProviderIdentityPrefix = "gm2."

// ScopedProviderIdentity keeps the historical raw Gmail X-GM-MSGID/X-GM-THRID for the primary
// logical mailbox (existing rows and clients unchanged) and namespaces every other account:
// "gm2." + lowercase hex(SHA-256(logical || 0x00 || raw))[:40].
//
// Gmail identifiers are unique only within one Google account, while message
// and thread IDs are unique per Plainpost account; namespacing keeps two Gmail
// accounts of the same Plainpost account from colliding.
func ScopedProviderIdentity(logical identity.LogicalMailboxID, primary bool, raw string) string {
	if primary {
		return raw
	}
	hash := sha256.New()
	hash.Write(logical.Bytes())
	hash.Write([]byte{0})
	hash.Write([]byte(raw))
	return scopedProviderIdentityPrefix + hex.EncodeToString(hash.Sum(nil))[:40]
}
