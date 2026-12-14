package account

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// MaxPinnedRoots is the size of an offline root set: the primary and one
// backup (docs/plans/2026-11-22-backup-root-design.md §2, D1).
const MaxPinnedRoots = 2

// RootSetDescriptorKind names the public descriptor of the roots the apps pin
// (Protocol/account-v1/fixtures/production-root-set.json).
const RootSetDescriptorKind = "plainpost.offline-root-set.v1"

// PinnedRoot is one offline root a verifier trusts. Its key ID is the scope a
// manifest names in its signed rootKeyID; its suite says how it signs.
type PinnedRoot struct {
	KeyID     string
	Suite     string
	PublicKey []byte
}

// RootSet is one or two pinned offline roots with equal authority: either can
// sign a key manifest. The zero value is empty and verifies nothing.
type RootSet struct {
	roots []PinnedRoot
}

// NewRootSet checks every root (a known suite, a valid key ID and P-256 key)
// and refuses duplicate IDs or keys and more than MaxPinnedRoots.
func NewRootSet(roots ...PinnedRoot) (RootSet, error) {
	if len(roots) == 0 || len(roots) > MaxPinnedRoots {
		return RootSet{}, errors.New("offline root set must hold one or two roots")
	}
	result := make([]PinnedRoot, len(roots))
	for index, root := range roots {
		if root.Suite != SuiteP256V1 || !validKeyID(root.KeyID) || !validP256PublicKey(root.PublicKey) {
			return RootSet{}, errors.New("offline root configuration is invalid")
		}
		for _, earlier := range result[:index] {
			if earlier.KeyID == root.KeyID || bytes.Equal(earlier.PublicKey, root.PublicKey) {
				return RootSet{}, errors.New("offline roots must be distinct")
			}
		}
		result[index] = PinnedRoot{KeyID: root.KeyID, Suite: root.Suite, PublicKey: append([]byte(nil), root.PublicKey...)}
	}
	return RootSet{roots: result}, nil
}

// SingleRoot is a set of one P-256 root, the shape every verifier had before
// the backup root.
func SingleRoot(keyID string, publicKey []byte) (RootSet, error) {
	return NewRootSet(PinnedRoot{KeyID: keyID, Suite: SuiteP256V1, PublicKey: publicKey})
}

// Len is the number of pinned roots.
func (set RootSet) Len() int { return len(set.roots) }

// Roots returns copies of the pinned roots in their configured order.
func (set RootSet) Roots() []PinnedRoot {
	result := make([]PinnedRoot, len(set.roots))
	for index, root := range set.roots {
		result[index] = PinnedRoot{KeyID: root.KeyID, Suite: root.Suite, PublicKey: append([]byte(nil), root.PublicKey...)}
	}
	return result
}

// Root finds the pinned root a manifest names.
func (set RootSet) Root(keyID string) (PinnedRoot, bool) {
	for _, root := range set.roots {
		if root.KeyID == keyID {
			return root, true
		}
	}
	return PinnedRoot{}, false
}

// HoldsKey reports whether publicKey is one of the pinned roots' keys.
func (set RootSet) HoldsKey(publicKey []byte) bool {
	for _, root := range set.roots {
		if bytes.Equal(root.PublicKey, publicKey) {
			return true
		}
	}
	return false
}

// RootSetDescriptor is the parsed public descriptor: the roots it pins and how
// many entries are still placeholders awaiting the owner's public key.
type RootSetDescriptor struct {
	Set     RootSet
	Pending []string
}

type rootSetDescriptorWire struct {
	Kind    string            `json:"kind"`
	Version int               `json:"version"`
	Roots   []json.RawMessage `json:"roots"`
}

type rootDescriptorWire struct {
	RootKeyID       string `json:"rootKeyID"`
	Suite           string `json:"suite"`
	PublicKey       string `json:"publicKey"`
	PublicKeySHA256 string `json:"publicKeySHA256"`
}

type pendingRootWire struct {
	Pending string `json:"pending"`
}

// ParseRootSetDescriptor reads a plainpost.offline-root-set.v1 document. An
// entry {"pending": "…"} is a marked placeholder for a root whose public key
// the owner has not handed over yet. allowPending=false (release
// verification) refuses any placeholder; allowPending=true pins the real
// entries and lists the placeholders, but still needs at least one real root.
func ParseRootSetDescriptor(document []byte, allowPending bool) (RootSetDescriptor, error) {
	if len(document) == 0 || len(document) > 16*1024 || rejectDuplicateJSON(document) != nil {
		return RootSetDescriptor{}, errors.New("offline root set descriptor is invalid")
	}
	var wire rootSetDescriptorWire
	if err := strictJSON(document, &wire); err != nil || wire.Kind != RootSetDescriptorKind || wire.Version != 1 || len(wire.Roots) == 0 || len(wire.Roots) > MaxPinnedRoots {
		return RootSetDescriptor{}, errors.New("offline root set descriptor is invalid")
	}
	var roots []PinnedRoot
	var pending []string
	for _, raw := range wire.Roots {
		var placeholder pendingRootWire
		if strictJSON(raw, &placeholder) == nil {
			if placeholder.Pending == "" || len(placeholder.Pending) > 512 {
				return RootSetDescriptor{}, errors.New("offline root set descriptor is invalid")
			}
			pending = append(pending, placeholder.Pending)
			continue
		}
		var entry rootDescriptorWire
		if err := strictJSON(raw, &entry); err != nil {
			return RootSetDescriptor{}, errors.New("offline root set descriptor is invalid")
		}
		public, err := bytesExact(entry.PublicKey, 65)
		if err != nil {
			return RootSetDescriptor{}, errors.New("offline root set descriptor is invalid")
		}
		digest := sha256.Sum256(public)
		if entry.PublicKeySHA256 != hex.EncodeToString(digest[:]) {
			return RootSetDescriptor{}, errors.New("offline root digest does not match its key")
		}
		roots = append(roots, PinnedRoot{KeyID: entry.RootKeyID, Suite: entry.Suite, PublicKey: public})
	}
	if len(pending) > 0 && !allowPending {
		return RootSetDescriptor{}, errors.New("offline root set still holds a placeholder")
	}
	set, err := NewRootSet(roots...)
	if err != nil {
		return RootSetDescriptor{}, err
	}
	return RootSetDescriptor{Set: set, Pending: pending}, nil
}

// EncodeRootSetDescriptor writes the descriptor for a complete set (no
// placeholders), in the checked-in layout.
func EncodeRootSetDescriptor(set RootSet) ([]byte, error) {
	if set.Len() == 0 {
		return nil, errors.New("offline root set is empty")
	}
	roots := make([]map[string]any, set.Len())
	for index, root := range set.roots {
		digest := sha256.Sum256(root.PublicKey)
		roots[index] = map[string]any{"rootKeyID": root.KeyID, "suite": root.Suite, "publicKey": base64.RawURLEncoding.EncodeToString(root.PublicKey), "publicKeySHA256": hex.EncodeToString(digest[:])}
	}
	encoded, err := json.MarshalIndent(map[string]any{"kind": RootSetDescriptorKind, "version": 1, "roots": roots}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func strictJSON(document []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("trailing JSON")
	}
	return nil
}
