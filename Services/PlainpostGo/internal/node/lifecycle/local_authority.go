package lifecycle

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/allhappy-labs/plainpost/services/internal/node/durable"
	"github.com/allhappy-labs/plainpost/services/internal/node/keyderivation"
)

// LocalCleanupAuthority is the deletion authority of a Node that is the
// account: a member device or the operator asks this Node to erase, the Node
// records the request here, and the restore gate then stops, purges and
// acknowledges against this record. The record is authenticated with a key derived from the mounted
// backup key and bound to the cleanup capability, and it lives beside the
// cleanup checkpoint so it survives the purge of the mail database.
type LocalCleanupAuthority struct {
	parent string
	name   string
	key    [32]byte
	mu     sync.Mutex
	closed bool
}

type localCleanupRecord struct {
	Generation   uint64 `json:"generation"`
	ResultDigest string `json:"resultDigest,omitempty"`
	Status       Status `json:"status"`
	Tag          string `json:"tag"`
	TargetHandle string `json:"targetHandle"`
	Version      int    `json:"version"`
}

// LocalCleanupAuthorityPath is where a Node account keeps its deletion
// directive under dataDir.
func LocalCleanupAuthorityPath(dataDir string) string {
	return filepath.Join(dataDir, "local-cleanup", "state")
}

func NewLocalCleanupAuthority(path string, root [32]byte) (*LocalCleanupAuthority, error) {
	defer wipeKey(root[:])
	if root == [32]byte{} || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("local cleanup authority configuration is invalid")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, errors.New("local cleanup authority parent is unavailable")
	}
	key, err := keyderivation.DerivePurposeKey(root, keyderivation.PurposeLocalCleanup)
	if err != nil {
		return nil, errors.New("local cleanup authority key derivation failed")
	}
	return &LocalCleanupAuthority{parent: filepath.Dir(path), name: filepath.Base(path), key: key}, nil
}

// Close wipes the key. The record is opened per operation, so nothing else
// stays open.
func (authority *LocalCleanupAuthority) Close() error {
	if authority == nil {
		return nil
	}
	authority.mu.Lock()
	defer authority.mu.Unlock()
	wipeKey(authority.key[:])
	authority.closed = true
	return nil
}

// withStore runs fn with the record's durable store open, under the lock.
func (authority *LocalCleanupAuthority) withStore(fn func(*durable.Store) error) error {
	authority.mu.Lock()
	defer authority.mu.Unlock()
	if authority.closed {
		return ErrUnavailable
	}
	store, err := durable.Open(authority.parent)
	if err != nil {
		return ErrUnavailable
	}
	defer store.Close()
	return fn(store)
}

func (authority *LocalCleanupAuthority) tag(capability Capability, record localCleanupRecord) string {
	mac := hmac.New(sha256.New, authority.key[:])
	var generation [8]byte
	binary.BigEndian.PutUint64(generation[:], record.Generation)
	_, _ = mac.Write([]byte("Plainpost.SyncNodeLocalCleanup.v1"))
	_, _ = mac.Write(capability.Credential[:])
	_, _ = mac.Write([]byte(record.TargetHandle))
	_, _ = mac.Write(generation[:])
	_, _ = mac.Write([]byte(record.Status))
	_, _ = mac.Write([]byte(record.ResultDigest))
	return hex.EncodeToString(mac.Sum(nil))
}

func (authority *LocalCleanupAuthority) load(ctx context.Context, store *durable.Store, capability Capability) (localCleanupRecord, bool, error) {
	data, err := store.Read(ctx, authority.name)
	if errors.Is(err, os.ErrNotExist) {
		return localCleanupRecord{}, false, nil
	}
	if err != nil {
		return localCleanupRecord{}, false, ErrUnavailable
	}
	var record localCleanupRecord
	if json.Unmarshal(data, &record) != nil || record.Version != 1 || (record.Status != StatusPending && record.Status != StatusErased) {
		return localCleanupRecord{}, false, ErrConflict
	}
	if record.TargetHandle != hex.EncodeToString(capability.TargetHandle[:]) || record.Generation != capability.Generation || !hmac.Equal([]byte(record.Tag), []byte(authority.tag(capability, record))) {
		return localCleanupRecord{}, false, ErrConflict
	}
	return record, true, nil
}

func (authority *LocalCleanupAuthority) save(ctx context.Context, store *durable.Store, capability Capability, record localCleanupRecord) error {
	record.Version, record.TargetHandle, record.Generation = 1, hex.EncodeToString(capability.TargetHandle[:]), capability.Generation
	record.Tag = authority.tag(capability, record)
	data, err := json.Marshal(record)
	if err != nil {
		return ErrUnavailable
	}
	return store.Update(ctx, authority.name, func([]byte, bool) ([]byte, error) { return data, nil })
}

// RequestErase records the account's own decision to erase this Node. It is
// idempotent; an acknowledged erase stays acknowledged.
func (authority *LocalCleanupAuthority) RequestErase(ctx context.Context, capability Capability) error {
	if authority == nil || ctx == nil || !validCapability(capability) {
		return ErrConflict
	}
	return authority.withStore(func(store *durable.Store) error {
		if _, found, err := authority.load(ctx, store, capability); err != nil || found {
			return err
		}
		return authority.save(ctx, store, capability, localCleanupRecord{Status: StatusPending})
	})
}

// Check is DeletionAuthority.Check against the local record: found only after an erase
// was requested.
func (authority *LocalCleanupAuthority) Check(ctx context.Context, capability Capability) (Directive, bool, error) {
	if authority == nil || ctx == nil || !validCapability(capability) {
		return Directive{}, false, ErrConflict
	}
	var directive Directive
	found := false
	err := authority.withStore(func(store *durable.Store) error {
		record, ok, err := authority.load(ctx, store, capability)
		if err != nil || !ok {
			return err
		}
		directive, found = Directive{Generation: capability.Generation, Status: record.Status}, true
		return nil
	})
	if err != nil {
		return Directive{}, false, err
	}
	return directive, found, nil
}

// Acknowledge is DeletionAuthority.Acknowledge: it binds the cleanup result and marks
// the erase done. A different result after acknowledgement is a conflict.
func (authority *LocalCleanupAuthority) Acknowledge(ctx context.Context, capability Capability, digest [32]byte) error {
	if authority == nil || ctx == nil || !validCapability(capability) || digest == [32]byte{} {
		return ErrConflict
	}
	return authority.withStore(func(store *durable.Store) error {
		record, found, err := authority.load(ctx, store, capability)
		if err != nil {
			return err
		}
		if !found {
			return ErrConflict
		}
		encoded := hex.EncodeToString(digest[:])
		if record.Status == StatusErased {
			if record.ResultDigest != encoded {
				return ErrConflict
			}
			return nil
		}
		return authority.save(ctx, store, capability, localCleanupRecord{Status: StatusErased, ResultDigest: encoded})
	})
}

var _ DeletionAuthority = (*LocalCleanupAuthority)(nil)
