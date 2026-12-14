package lifecycle

// This file-backed journal is the production erase checkpoint owner.  It is
// deliberately independent of the mail PostgreSQL database: the database is
// one of the resources the saga is allowed to remove, so an erase operation
// must never depend on a connection to that database for replay.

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

const maxFileEraseJournalBytes = 16 * 1024

type fileEraseJournalRecord struct {
	Record EraseRecord `json:"record"`
	Tag    string      `json:"tag"`
}

// FileEraseJournal stores only the authenticated opaque erase state.  The key
// is supplied by the external installation owner and is never written to the
// journal.  The parent directory must be private and is fsync'd on every
// replacement so a crash cannot turn a completed destructive step into an
// untracked step.
type FileEraseJournal struct {
	store *durable.Store
	name  string
	key   [32]byte
	mu    sync.Mutex
}

func NewFileEraseJournal(path string, key [32]byte) (*FileEraseJournal, error) {
	defer wipeKey(key[:])
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) == "." || filepath.Base(path) == ".." || key == [32]byte{} {
		return nil, errors.New("erase journal configuration is invalid")
	}
	store, err := durable.Open(filepath.Dir(path))
	if err != nil {
		return nil, errors.New("erase journal parent is unavailable")
	}
	journalKey, err := keyderivation.DerivePurposeKey(key, keyderivation.PurposeEraseJournal)
	if err != nil {
		_ = store.Close()
		return nil, errors.New("erase journal key derivation failed")
	}
	journal := &FileEraseJournal{store: store, name: filepath.Base(path), key: journalKey}
	return journal, nil
}

var _ EraseJournal = (*FileEraseJournal)(nil)

func (journal *FileEraseJournal) Load(ctx context.Context) (*EraseRecord, error) {
	if journal != nil {
		journal.mu.Lock()
		defer journal.mu.Unlock()
	}
	if journal == nil || ctx == nil || ctx.Err() != nil || journal.store == nil {
		return nil, ErrUnavailable
	}
	data, err := journal.store.Read(ctx, journal.name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || len(data) > maxFileEraseJournalBytes {
		return nil, ErrUnavailable
	}
	var stored fileEraseJournalRecord
	if json.Unmarshal(data, &stored) != nil {
		return nil, ErrConflict
	}
	tag, err := hex.DecodeString(stored.Tag)
	expected := journal.tag(stored.Record)
	if err != nil || len(tag) != sha256.Size || !hmac.Equal(tag, expected[:]) || !validEraseRecordShape(stored.Record) {
		return nil, ErrConflict
	}
	return &stored.Record, nil
}

func (journal *FileEraseJournal) Save(ctx context.Context, record EraseRecord) error {
	if journal != nil {
		journal.mu.Lock()
		defer journal.mu.Unlock()
	}
	if journal == nil || ctx == nil || ctx.Err() != nil || journal.store == nil || !validEraseRecordShape(record) {
		return ErrConflict
	}
	tag := journal.tag(record)
	value, err := json.Marshal(fileEraseJournalRecord{Record: record, Tag: hex.EncodeToString(tag[:])})
	if err != nil || len(value) > maxFileEraseJournalBytes {
		return ErrConflict
	}
	err = journal.store.Update(ctx, journal.name, func(current []byte, exists bool) ([]byte, error) {
		if exists {
			var previous fileEraseJournalRecord
			if json.Unmarshal(current, &previous) != nil || !validEraseRecordShape(previous.Record) {
				return nil, ErrConflict
			}
			expectedPrevious := journal.tag(previous.Record)
			if previous.Tag != hex.EncodeToString(expectedPrevious[:]) {
				return nil, ErrConflict
			}
			if previous.Record == record {
				return current, nil
			}
			if previous.Record.Version != record.Version || previous.Record.TargetHandle != record.TargetHandle || previous.Record.Generation != record.Generation || !nextEraseRecord(previous.Record, record) {
				return nil, ErrConflict
			}
		} else if record.Phase != ErasePhasePrepared {
			return nil, ErrConflict
		}
		return value, nil
	})
	if err != nil {
		if errors.Is(err, ErrConflict) {
			return ErrConflict
		}
		return ErrUnavailable
	}
	return nil
}

func (journal *FileEraseJournal) Close() error {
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

func (journal *FileEraseJournal) tag(record EraseRecord) [32]byte {
	return eraseJournalTag(record, journal.key)
}

func eraseJournalTag(record EraseRecord, key [32]byte) [32]byte {
	value, _ := json.Marshal(record)
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte("Plainpost.SyncNodeExternalEraseJournal.v1\x00"))
	_, _ = mac.Write(value)
	var tag [32]byte
	copy(tag[:], mac.Sum(nil))
	return tag
}

// File journals are checked for shape here; the saga subsequently performs
// the capability-bound validation against its cleanup credential.
func validEraseRecordShape(record EraseRecord) bool {
	return record.Version == 1 && record.TargetHandle != [32]byte{} && record.Generation != 0 && validErasePhase(record.Phase) && record.AuthenticationTag != [32]byte{}
}
