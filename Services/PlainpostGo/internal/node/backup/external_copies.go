package backup

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/durable"
	"github.com/allhappy-labs/plainpost/services/internal/node/keyderivation"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const externalCopyAttestationTTL = 24 * time.Hour

type ExternalCopyStatus string

const (
	// None means explicit fresh clearance. Missing state is Unknown and blocks.
	ExternalCopyNone    ExternalCopyStatus = "none"
	ExternalCopyUnknown ExternalCopyStatus = "operator_action_required"
	ExternalCopyCleared ExternalCopyStatus = ExternalCopyNone // compatibility alias
)

// ExternalCopyObligation is intentionally path-free. The local process cannot
// discover manual copies or immutable snapshots; this record therefore keeps
// an explicit operator obligation bound to the exact latest backup identity.
type ExternalCopyObligation struct {
	Version         uint8              `json:"version"`
	AccountID       string             `json:"accountID"`
	Revision        uint64             `json:"revision"`
	BackupID        [16]byte           `json:"backupID,omitempty"`
	Pending         bool               `json:"pending,omitempty"`
	ContainerDigest [32]byte           `json:"containerDigest"`
	ManifestDigest  [32]byte           `json:"manifestDigest"`
	Status          ExternalCopyStatus `json:"status"`
	AttestedAt      time.Time          `json:"attestedAt"`
	Tag             [32]byte           `json:"tag"`
}

// ExternalCopyReservation is persisted before capture starts. Its revision
// and opaque ID bind completion to exactly one backup attempt.
type ExternalCopyReservation struct {
	Revision uint64
	ID       [16]byte
}

type FileExternalCopyObligations struct {
	store *durable.Store
	name  string
	key   [32]byte
	mu    sync.Mutex
}

func NewFileExternalCopyObligations(path string, root [32]byte) (*FileExternalCopyObligations, error) {
	defer wipeBytes(root[:])
	if root == [32]byte{} || path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) == "." || filepath.Base(path) == ".." {
		return nil, errors.New("external copy obligation configuration is invalid")
	}
	key, err := keyderivation.DerivePurposeKey(root, keyderivation.PurposeExternalCopies)
	if err != nil {
		return nil, errors.New("external copy obligation key derivation failed")
	}
	store, err := durable.Open(filepath.Dir(path))
	if err != nil {
		return nil, errors.New("external copy obligation parent is unavailable")
	}
	obligations := &FileExternalCopyObligations{store: store, name: filepath.Base(path), key: key}
	return obligations, nil
}

func (store *FileExternalCopyObligations) Close() error {
	if store == nil {
		return nil
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for i := range store.key {
		store.key[i] = 0
	}
	if store.store == nil {
		return nil
	}
	return store.store.Close()
}

// RecordBackup creates a new unknown obligation. Every successful or
// publication-uncertain backup invalidates the previous clearance.
func (store *FileExternalCopyObligations) RecordBackup(ctx context.Context, account identity.AccountID, receipt Receipt) error {
	if account.IsZero() || receipt.ContainerDigest == [32]byte{} || receipt.ManifestDigest == [32]byte{} {
		return errors.New("external copy obligation is invalid")
	}
	reservation, err := store.ReserveBackup(ctx, account)
	if err != nil {
		return err
	}
	return store.CompleteBackup(ctx, account, reservation, receipt)
}

// ReserveBackup must be called before any dump, attachment read, or
// publication. A failed attempt leaves this blocking reservation durable.
func (store *FileExternalCopyObligations) ReserveBackup(ctx context.Context, account identity.AccountID) (ExternalCopyReservation, error) {
	if account.IsZero() {
		return ExternalCopyReservation{}, errors.New("external copy reservation is invalid")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return ExternalCopyReservation{}, errors.New("external copy reservation is unavailable")
	}
	var reservation ExternalCopyReservation
	err := store.mutate(ctx, func(current *ExternalCopyObligation, exists bool) (ExternalCopyObligation, error) {
		revision := uint64(1)
		if exists {
			if err := store.validate(*current); err != nil {
				return ExternalCopyObligation{}, err
			}
			if current.Revision == ^uint64(0) {
				return ExternalCopyObligation{}, errors.New("external copy reservation revision overflow")
			}
			revision = current.Revision + 1
		}
		reservation = ExternalCopyReservation{Revision: revision, ID: id}
		return ExternalCopyObligation{Version: 1, AccountID: account.String(), Revision: revision, BackupID: id, Pending: true, Status: ExternalCopyUnknown}, nil
	})
	if err != nil {
		return ExternalCopyReservation{}, err
	}
	return reservation, nil
}

// CompleteBackup binds the verified receipt to an existing reservation. It
// never changes the blocking status to clearance.
func (store *FileExternalCopyObligations) CompleteBackup(ctx context.Context, account identity.AccountID, reservation ExternalCopyReservation, receipt Receipt) error {
	return store.mutate(ctx, func(current *ExternalCopyObligation, exists bool) (ExternalCopyObligation, error) {
		if !exists || current == nil || account.IsZero() || reservation.Revision == 0 || reservation.ID == [16]byte{} || receipt.ContainerDigest == [32]byte{} || receipt.ManifestDigest == [32]byte{} {
			return ExternalCopyObligation{}, errors.New("external copy completion is invalid")
		}
		if err := store.validate(*current); err != nil || current.AccountID != account.String() || !current.Pending || current.Revision != reservation.Revision || current.BackupID != reservation.ID {
			return ExternalCopyObligation{}, errors.New("external copy completion does not match reservation")
		}
		current.ContainerDigest = receipt.ContainerDigest
		current.ManifestDigest = receipt.ManifestDigest
		current.Pending = false
		return *current, nil
	})
}

// RecordUncertainBackup binds the authenticated receipt to a still-blocking
// reservation.  Publication uncertainty means the destination may already be
// visible, so recovery must retain both the exact backup identity and the
// receipt rather than creating a fresh capture or inferring durability.
func (store *FileExternalCopyObligations) RecordUncertainBackup(ctx context.Context, account identity.AccountID, reservation ExternalCopyReservation, receipt Receipt) error {
	return store.mutate(ctx, func(current *ExternalCopyObligation, exists bool) (ExternalCopyObligation, error) {
		if !exists || current == nil || account.IsZero() || reservation.Revision == 0 || reservation.ID == [16]byte{} || receipt.ContainerDigest == [32]byte{} || receipt.ManifestDigest == [32]byte{} {
			return ExternalCopyObligation{}, errors.New("external copy uncertainty is invalid")
		}
		if err := store.validate(*current); err != nil || current.AccountID != account.String() || !current.Pending || current.Revision != reservation.Revision || current.BackupID != reservation.ID {
			return ExternalCopyObligation{}, errors.New("external copy uncertainty does not match reservation")
		}
		current.ContainerDigest = receipt.ContainerDigest
		current.ManifestDigest = receipt.ManifestDigest
		return *current, nil
	})
}

// DeclareExternalCopy records a new copy declaration and deliberately resets
// clearance. It is separate from filesystem scanning: manual declarations are
// durable operator input, not an inference from receipt paths.
func (store *FileExternalCopyObligations) DeclareExternalCopy(ctx context.Context, account identity.AccountID, receipt Receipt) error {
	return store.RecordBackup(ctx, account, receipt)
}

func (store *FileExternalCopyObligations) AttestDeleted(ctx context.Context, account identity.AccountID, receipt Receipt, revision uint64) error {
	return store.AttestDeletedAt(ctx, account, receipt, revision, time.Now().UTC().Truncate(time.Second))
}

func (store *FileExternalCopyObligations) AttestDeletedAt(ctx context.Context, account identity.AccountID, receipt Receipt, revision uint64, now time.Time) error {
	return store.mutate(ctx, func(current *ExternalCopyObligation, exists bool) (ExternalCopyObligation, error) {
		if !exists || current == nil || account.IsZero() || revision == 0 || receipt.ContainerDigest == [32]byte{} || receipt.ManifestDigest == [32]byte{} || now.IsZero() {
			return ExternalCopyObligation{}, errors.New("external copy attestation is unavailable")
		}
		if err := store.validate(*current); err != nil || current.AccountID != account.String() || current.Revision != revision || current.ContainerDigest != receipt.ContainerDigest || current.ManifestDigest != receipt.ManifestDigest {
			return ExternalCopyObligation{}, errors.New("external copy attestation does not match latest backup")
		}
		if current.ContainerDigest == [32]byte{} || current.ManifestDigest == [32]byte{} {
			return ExternalCopyObligation{}, errors.New("external copy attestation is pending")
		}
		current.Status = ExternalCopyNone
		current.Pending = false
		current.AttestedAt = now.UTC().Truncate(time.Second)
		return *current, nil
	})
}

// AttestReservationDeletedAt clears a failed or cancelled reservation that
// never produced a receipt. The exact account, reservation ID, and revision
// remain the binding; callers must obtain operator authorization separately.
func (store *FileExternalCopyObligations) AttestReservationDeletedAt(ctx context.Context, account identity.AccountID, reservation ExternalCopyReservation, now time.Time) error {
	return store.mutate(ctx, func(current *ExternalCopyObligation, exists bool) (ExternalCopyObligation, error) {
		if !exists || current == nil || account.IsZero() || reservation.Revision == 0 || reservation.ID == [16]byte{} || now.IsZero() {
			return ExternalCopyObligation{}, errors.New("external copy reservation attestation is unavailable")
		}
		if err := store.validate(*current); err != nil || current.AccountID != account.String() || !current.Pending || current.Revision != reservation.Revision || current.BackupID != reservation.ID || current.ContainerDigest != [32]byte{} || current.ManifestDigest != [32]byte{} {
			return ExternalCopyObligation{}, errors.New("external copy reservation attestation does not match")
		}
		current.Pending = false
		current.Status = ExternalCopyNone
		current.AttestedAt = now.UTC().Truncate(time.Second)
		return *current, nil
	})
}

func (store *FileExternalCopyObligations) Status(ctx context.Context, account identity.AccountID) (ExternalCopyStatus, error) {
	if store == nil || store.store == nil || ctx == nil || ctx.Err() != nil || account.IsZero() {
		return ExternalCopyUnknown, errors.New("external copy obligation unavailable")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	data, err := store.store.Read(ctx, store.name)
	if errors.Is(err, os.ErrNotExist) {
		return ExternalCopyUnknown, nil
	}
	if err != nil {
		return ExternalCopyUnknown, errors.New("external copy obligation unavailable")
	}
	value, err := store.decode(data)
	if err != nil || value.AccountID != account.String() {
		return ExternalCopyUnknown, errors.New("external copy obligation integrity failure")
	}
	now := time.Now().UTC()
	if value.Pending || value.Status != ExternalCopyNone || value.AttestedAt.IsZero() || now.Before(value.AttestedAt) || now.Sub(value.AttestedAt) > externalCopyAttestationTTL {
		return ExternalCopyUnknown, nil
	}
	return ExternalCopyNone, nil
}

func (store *FileExternalCopyObligations) Latest(ctx context.Context, account identity.AccountID) (ExternalCopyObligation, error) {
	if store == nil || store.store == nil || ctx == nil || ctx.Err() != nil || account.IsZero() {
		return ExternalCopyObligation{}, errors.New("external copy obligation unavailable")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	data, err := store.store.Read(ctx, store.name)
	if err != nil {
		return ExternalCopyObligation{}, err
	}
	value, err := store.decode(data)
	if err != nil || value.AccountID != account.String() {
		return ExternalCopyObligation{}, errors.New("external copy obligation integrity failure")
	}
	return value, nil
}

func (store *FileExternalCopyObligations) mutate(ctx context.Context, fn func(*ExternalCopyObligation, bool) (ExternalCopyObligation, error)) error {
	if store == nil || ctx == nil || ctx.Err() != nil || fn == nil || store.store == nil {
		return errors.New("external copy obligation unavailable")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.store.Update(ctx, store.name, func(data []byte, exists bool) ([]byte, error) {
		var current ExternalCopyObligation
		if exists {
			var err error
			current, err = store.decode(data)
			if err != nil {
				return nil, err
			}
		}
		next, err := fn(&current, exists)
		if err != nil {
			return nil, err
		}
		return store.encode(next)
	})
}

func (store *FileExternalCopyObligations) encode(value ExternalCopyObligation) ([]byte, error) {
	value.Tag = [32]byte{}
	unsigned, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("external copy obligation encoding failed")
	}
	mac := hmac.New(sha256.New, store.key[:])
	_, _ = mac.Write([]byte("Plainpost.SyncNode.ExternalCopies.v1\x00"))
	_, _ = mac.Write(unsigned)
	copy(value.Tag[:], mac.Sum(nil))
	return json.Marshal(value)
}

func (store *FileExternalCopyObligations) decode(data []byte) (ExternalCopyObligation, error) {
	var value ExternalCopyObligation
	if json.Unmarshal(data, &value) != nil || store.validate(value) != nil {
		return ExternalCopyObligation{}, errors.New("external copy obligation integrity failure")
	}
	tag := value.Tag
	value.Tag = [32]byte{}
	unsigned, _ := json.Marshal(value)
	mac := hmac.New(sha256.New, store.key[:])
	_, _ = mac.Write([]byte("Plainpost.SyncNode.ExternalCopies.v1\x00"))
	_, _ = mac.Write(unsigned)
	if !hmac.Equal(tag[:], mac.Sum(nil)) {
		return ExternalCopyObligation{}, errors.New("external copy obligation authentication failed")
	}
	value.Tag = tag
	return value, nil
}

func normalizeExternalCopyStatus(status ExternalCopyStatus) ExternalCopyStatus {
	if status == ExternalCopyStatus("cleared") {
		return ExternalCopyNone
	}
	return status
}

func (store *FileExternalCopyObligations) validate(value ExternalCopyObligation) error {
	value.Status = normalizeExternalCopyStatus(value.Status)
	if value.Version != 1 || value.AccountID == "" || value.Revision == 0 || (value.Status != ExternalCopyUnknown && value.Status != ExternalCopyNone) {
		return errors.New("external copy obligation is invalid")
	}
	if value.Pending {
		if value.Status != ExternalCopyUnknown || !value.AttestedAt.IsZero() || value.BackupID == [16]byte{} || (value.ContainerDigest == [32]byte{}) != (value.ManifestDigest == [32]byte{}) {
			return errors.New("external copy reservation is invalid")
		}
	} else if (value.ContainerDigest == [32]byte{}) != (value.ManifestDigest == [32]byte{}) {
		return errors.New("external copy receipt is invalid")
	}
	if value.Status == ExternalCopyUnknown && !value.AttestedAt.IsZero() || value.Status == ExternalCopyNone && value.AttestedAt.IsZero() {
		return errors.New("external copy obligation timestamp is invalid")
	}
	return nil
}

var _ interface {
	RecordBackup(context.Context, identity.AccountID, Receipt) error
	ReserveBackup(context.Context, identity.AccountID) (ExternalCopyReservation, error)
	CompleteBackup(context.Context, identity.AccountID, ExternalCopyReservation, Receipt) error
	RecordUncertainBackup(context.Context, identity.AccountID, ExternalCopyReservation, Receipt) error
	AttestDeleted(context.Context, identity.AccountID, Receipt, uint64) error
	Status(context.Context, identity.AccountID) (ExternalCopyStatus, error)
} = (*FileExternalCopyObligations)(nil)
