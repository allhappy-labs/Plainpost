// Package identity defines the frozen opaque identities shared by Plainpost services.
package identity

import (
	"encoding/base64"
	"errors"

	"github.com/google/uuid"
)

// AccountID is the frozen RFC 4122 UUID account identity shared by Plainpost services.
type AccountID uuid.UUID

func (id AccountID) IsZero() bool { return id == AccountID(uuid.Nil) }

func (id AccountID) String() string { return uuid.UUID(id).String() }

// ParseAccountID accepts only a lowercase canonical RFC 4122 UUID spelling.
func ParseAccountID(value string) (AccountID, error) {
	parsed, err := parseCanonicalUUID(value, "account")
	if err != nil {
		return AccountID{}, err
	}
	return AccountID(parsed), nil
}

// DeviceID is the frozen RFC 4122 UUID identity for a distinct account member.
// It is deliberately not assignable to AccountID.
type DeviceID uuid.UUID

func (id DeviceID) IsZero() bool { return id == DeviceID(uuid.Nil) }

func (id DeviceID) String() string { return uuid.UUID(id).String() }

// ParseDeviceID accepts only a lowercase canonical RFC 4122 UUID spelling.
func ParseDeviceID(value string) (DeviceID, error) {
	parsed, err := parseCanonicalUUID(value, "device")
	if err != nil {
		return DeviceID{}, err
	}
	return DeviceID(parsed), nil
}

// ClaimID is the opaque identity of a Sync Node enrollment claim. It is
// deliberately distinct from account and device identities.
type ClaimID uuid.UUID

func (id ClaimID) IsZero() bool { return id == ClaimID(uuid.Nil) }

func (id ClaimID) String() string { return uuid.UUID(id).String() }

// ParseClaimID accepts only a lowercase canonical RFC 4122 UUID spelling.
func ParseClaimID(value string) (ClaimID, error) {
	parsed, err := parseCanonicalUUID(value, "claim")
	if err != nil {
		return ClaimID{}, err
	}
	return ClaimID(parsed), nil
}

func parseCanonicalUUID(value, kind string) (uuid.UUID, error) {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return uuid.UUID{}, errors.New(kind + " ID is not canonical")
	}
	parsed, err := uuid.Parse(value)
	if err != nil {
		return uuid.UUID{}, errors.New(kind + " ID is invalid")
	}
	if parsed.String() != value {
		return uuid.UUID{}, errors.New(kind + " ID is not lowercase canonical")
	}
	return parsed, nil
}

// TrustEpoch is the nonzero monotonic generation of an account trust group.
// It is intentionally distinct from arbitrary counters such as revisions.
type TrustEpoch uint64

func NewTrustEpoch(value uint64) (TrustEpoch, error) {
	if value == 0 {
		return 0, errors.New("trust epoch must be positive")
	}
	return TrustEpoch(value), nil
}

func (epoch TrustEpoch) Uint64() uint64 { return uint64(epoch) }

// LogicalMailboxID is the opaque 32-byte account-local mailbox identifier.
type LogicalMailboxID [32]byte

func NewLogicalMailboxID(raw []byte) (LogicalMailboxID, error) {
	var result LogicalMailboxID
	if len(raw) != len(result) {
		return result, errors.New("logical mailbox ID must be exactly 32 bytes")
	}
	copy(result[:], raw)
	return result, nil
}

func (id LogicalMailboxID) Bytes() []byte {
	result := make([]byte, len(id))
	copy(result, id[:])
	return result
}

// EncodeLogicalMailboxID is the string spelling of a logical mailbox outside
// the wire codecs: unpadded base64url of its 32 bytes (node-sync-v1's spelling).
func EncodeLogicalMailboxID(id LogicalMailboxID) string {
	return base64.RawURLEncoding.EncodeToString(id[:])
}

// ParseLogicalMailboxID accepts only the canonical unpadded base64url of 32
// nonzero bytes.
func ParseLogicalMailboxID(value string) (LogicalMailboxID, error) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(raw) != 32 || base64.RawURLEncoding.EncodeToString(raw) != value {
		return LogicalMailboxID{}, errors.New("logical mailbox ID is not canonical")
	}
	id, _ := NewLogicalMailboxID(raw)
	if id == (LogicalMailboxID{}) {
		return LogicalMailboxID{}, errors.New("logical mailbox ID is zero")
	}
	return id, nil
}
