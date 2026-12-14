// Package keyderivation contains the small, versioned key hierarchy shared by
// durable Node records.  A mounted backup key is a root secret only: every
// durable consumer receives a purpose-specific child key.
package keyderivation

import (
	"crypto/sha256"
	"errors"
	"io"

	"golang.org/x/crypto/hkdf"
)

const (
	Version = 1

	PurposeRestoreRegistry   = "restore-registry"
	PurposePurgeJournal      = "purge-journal"
	PurposeEraseJournal      = "erase-journal"
	PurposeCleanupCheckpoint = "cleanup-checkpoint"
	PurposeOfflineEvidence   = "offline-evidence"
	PurposeExternalRecovery  = "external-recovery"
	PurposeExternalCopies    = "external-copies"
	PurposeLocalCleanup      = "local-cleanup"
	// PurposeBackupContainer seals backup containers (format v2). The root is
	// never a key in its own right: v1 containers, sealed under it, are no
	// longer read (SEC-6).
	PurposeBackupContainer = "backup-container"
)

var ErrInvalidPurpose = errors.New("key derivation purpose is invalid")

// DerivePurposeKey returns a fresh 32-byte child key.  The label and version
// are encoded into HKDF info, making substitution between durable consumers
// fail closed while keeping the hierarchy stable across restarts.
func DerivePurposeKey(root [32]byte, purpose string) ([32]byte, error) {
	var result [32]byte
	if root == [32]byte{} || !validPurpose(purpose) {
		return result, ErrInvalidPurpose
	}
	info := []byte("Plainpost.SyncNode.KeyPurpose.v1\x00" + purpose + "\x00")
	info = append(info, byte(Version))
	if _, err := io.ReadFull(hkdf.New(sha256.New, root[:], nil, info), result[:]); err != nil {
		return [32]byte{}, err
	}
	return result, nil
}

func validPurpose(value string) bool {
	switch value {
	case PurposeRestoreRegistry, PurposePurgeJournal, PurposeEraseJournal, PurposeCleanupCheckpoint, PurposeOfflineEvidence, PurposeExternalRecovery, PurposeExternalCopies, PurposeLocalCleanup, PurposeBackupContainer:
		return true
	default:
		return false
	}
}
