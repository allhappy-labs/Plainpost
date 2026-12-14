package lifecycle

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/allhappy-labs/plainpost/services/internal/node/durable"
	"github.com/allhappy-labs/plainpost/services/internal/node/keyderivation"
)

type fileCheckpointRecord struct {
	Checkpoint Checkpoint `json:"checkpoint"`
	Tag        string     `json:"tag"`
}

// FileCheckpointJournal is the outer anti-resurrection checkpoint owner. It
// shares durable.Store with the inner erase journal and therefore remains
// usable after the mail database has been dropped.
type FileCheckpointJournal struct {
	store *durable.Store
	name  string
	key   [32]byte
	mu    sync.Mutex
}

func NewFileCheckpointJournal(path string, key [32]byte) (*FileCheckpointJournal, error) {
	defer wipeKey(key[:])
	if key == [32]byte{} || !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) == "." || filepath.Base(path) == ".." {
		return nil, errors.New("cleanup checkpoint configuration is invalid")
	}
	store, err := durable.Open(filepath.Dir(path))
	if err != nil {
		return nil, errors.New("cleanup checkpoint parent is unavailable")
	}
	checkpointKey, err := keyderivation.DerivePurposeKey(key, keyderivation.PurposeCleanupCheckpoint)
	if err != nil {
		_ = store.Close()
		return nil, errors.New("cleanup checkpoint key derivation failed")
	}
	journal := &FileCheckpointJournal{store: store, name: filepath.Base(path), key: checkpointKey}
	return journal, nil
}

func wipeKey(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
func (journal *FileCheckpointJournal) Close() error {
	if journal == nil {
		return nil
	}
	journal.mu.Lock()
	defer journal.mu.Unlock()
	for i := range journal.key {
		journal.key[i] = 0
	}
	if journal.store == nil {
		return nil
	}
	return journal.store.Close()
}
func (journal *FileCheckpointJournal) Load() (*Checkpoint, error) {
	if journal != nil {
		journal.mu.Lock()
		defer journal.mu.Unlock()
	}
	if journal == nil || journal.store == nil {
		return nil, ErrUnavailable
	}
	data, err := journal.store.Read(context.Background(), journal.name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, ErrUnavailable
	}
	var stored fileCheckpointRecord
	if json.Unmarshal(data, &stored) != nil || !validStoredCheckpointShape(stored.Checkpoint) {
		return nil, ErrConflict
	}
	if stored.Tag != journal.tag(stored.Checkpoint) {
		return nil, ErrConflict
	}
	return &stored.Checkpoint, nil
}
func (journal *FileCheckpointJournal) Save(next Checkpoint) error {
	if journal != nil {
		journal.mu.Lock()
		defer journal.mu.Unlock()
	}
	if journal == nil || journal.store == nil || !validStoredCheckpointShape(next) {
		return ErrConflict
	}
	data, err := json.Marshal(fileCheckpointRecord{Checkpoint: next, Tag: journal.tag(next)})
	if err != nil {
		return ErrConflict
	}
	err = journal.store.Update(context.Background(), journal.name, func(current []byte, exists bool) ([]byte, error) {
		if exists {
			var previous fileCheckpointRecord
			if json.Unmarshal(current, &previous) != nil || !validStoredCheckpointShape(previous.Checkpoint) || previous.Tag != journal.tag(previous.Checkpoint) {
				return nil, ErrConflict
			}
			if previous.Checkpoint == next {
				return current, nil
			}
			if previous.Checkpoint.Version != next.Version || previous.Checkpoint.TargetHandle != next.TargetHandle || previous.Checkpoint.Generation != next.Generation || !nextCheckpoint(previous.Checkpoint, next) {
				return nil, ErrConflict
			}
		} else if next.Phase != PhasePrepared {
			return nil, ErrConflict
		}
		return data, nil
	})
	if err != nil {
		if errors.Is(err, ErrConflict) {
			return ErrConflict
		}
		return ErrUnavailable
	}
	return nil
}
func validStoredCheckpointShape(value Checkpoint) bool {
	metadataEmpty := value.AccountID == [16]byte{} && value.BackupRevision == 0 && value.BackupID == [16]byte{} && !value.BackupReceiptPresent && value.BackupContainerDigest == [32]byte{} && value.BackupManifestDigest == [32]byte{}
	receiptPresent := value.BackupContainerDigest != [32]byte{} || value.BackupManifestDigest != [32]byte{}
	metadataComplete := value.AccountID != [16]byte{} && value.BackupRevision > 0 && value.BackupID != [16]byte{} && value.BackupReceiptPresent == receiptPresent && (!receiptPresent || (value.BackupContainerDigest != [32]byte{} && value.BackupManifestDigest != [32]byte{}))
	return value.Version == 1 && value.TargetHandle != [32]byte{} && value.Generation > 0 && validPhase(value.Phase) && ((value.Phase == PhasePurged || value.Phase == PhaseAcknowledged) == (value.ResultDigest != [32]byte{})) && value.AuthenticationTag != [32]byte{} && (metadataEmpty || metadataComplete)
}
func (journal *FileCheckpointJournal) tag(value Checkpoint) string {
	return checkpointTag(value, journal.key)
}

func checkpointTag(value Checkpoint, key [32]byte) string {
	payload, _ := json.Marshal(value)
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte("Plainpost.SyncNodeExternalCleanupCheckpoint.v1\x00"))
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

var _ Journal = (*FileCheckpointJournal)(nil)
