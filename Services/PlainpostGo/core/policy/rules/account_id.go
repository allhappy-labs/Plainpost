package rules

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/google/uuid"
)

// AccountIDScope is the namespace a mail account ID is derived in (conversation-state design §2.4): personal, or the
// team tenant through whose membership a device holds the mailbox. One address held both ways is two accounts.
type AccountIDScope struct {
	team string // the team tenant ID, a lowercase canonical UUID; "" for personal
}

// PersonalScope is the scope of a mailbox a person holds for themselves: every account until team tenants exist.
var PersonalScope = AccountIDScope{}

// TeamScope is the scope of a mailbox held through a membership of the team tenant.
func TeamScope(tenant uuid.UUID) AccountIDScope { return AccountIDScope{team: tenant.String()} }

// ErrInvalidAccountIDScope is a scope that is neither "personal" nor a UUID.
var ErrInvalidAccountIDScope = errors.New("rules: an account ID scope is \"personal\" or a team tenant UUID")

// ParseAccountIDScope reads "personal" or a team tenant UUID (any case).
func ParseAccountIDScope(value string) (AccountIDScope, error) {
	if value == "personal" {
		return PersonalScope, nil
	}
	tenant, err := uuid.Parse(value)
	if err != nil || len(value) != 36 {
		return AccountIDScope{}, ErrInvalidAccountIDScope
	}
	return TeamScope(tenant), nil
}

// String is the scope as hashed: "personal" or the lowercase team tenant ID.
func (s AccountIDScope) String() string {
	if s.team == "" {
		return "personal"
	}
	return s.team
}

// StableAccountID is the mail account ID every Plainpost device and the Sync Node give the account at email in scope
// (Swift AccountID.stableAccountID(email:scope:)): "acc2_" and the first 32 lowercase hex digits of
// SHA-256("plainpost.mail-account.v2" 0x00 scope 0x00 address), the address trimmed as Foundation trims and
// lowercased as Swift's lowercased() (no normalization). Deterministic, so standalone devices agree without syncing;
// injective up to SHA-256; no address in the ID. Protocol/message-identity-v1 account-ids-v2 pins it.
func StableAccountID(scope AccountIDScope, email string) string {
	hash := sha256.New()
	hash.Write([]byte("plainpost.mail-account.v2\x00"))
	hash.Write([]byte(scope.String()))
	hash.Write([]byte{0})
	hash.Write([]byte(swiftLower(trim(email))))
	return "acc2_" + hex.EncodeToString(hash.Sum(nil))[:32]
}
