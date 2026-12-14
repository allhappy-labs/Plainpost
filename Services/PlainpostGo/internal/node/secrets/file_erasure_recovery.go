package secrets

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/allhappy-labs/plainpost/services/internal/node/durable"
	"github.com/allhappy-labs/plainpost/services/internal/node/keyderivation"
)

// FileErasureRecoveryStore keeps the cleanup-only capability outside the
// deletable mail database. AES-GCM authenticates the envelope; durable.Store
// supplies private ownership, descriptor-relative no-follow access, locking,
// CAS serialization, and fsync'd replacement.
type FileErasureRecoveryStore struct {
	store *durable.Store
	name  string
	key   [32]byte
	mu    sync.Mutex
}

func NewFileErasureRecoveryStore(path string, key [32]byte) (*FileErasureRecoveryStore, error) {
	defer wipe(wipeStorePutPlaintext, key[:])
	if key == [32]byte{} || !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) == "." || filepath.Base(path) == ".." {
		return nil, errors.New("erasure recovery file configuration is invalid")
	}
	store, err := durable.Open(filepath.Dir(path))
	if err != nil {
		return nil, errors.New("erasure recovery file parent is unavailable")
	}
	recoveryKey, err := keyderivation.DerivePurposeKey(key, keyderivation.PurposeExternalRecovery)
	if err != nil {
		_ = store.Close()
		return nil, errors.New("erasure recovery key derivation failed")
	}
	recovery := &FileErasureRecoveryStore{store: store, name: filepath.Base(path), key: recoveryKey}
	return recovery, nil
}

func (s *FileErasureRecoveryStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.key {
		s.key[i] = 0
	}
	if s.store == nil {
		return nil
	}
	return s.store.Close()
}
func (s *FileErasureRecoveryStore) Load(ctx context.Context) (ErasureRecovery, error) {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	if s == nil || s.store == nil || ctx == nil || ctx.Err() != nil {
		return ErasureRecovery{}, ErrUnavailable
	}
	data, err := s.store.Read(ctx, s.name)
	if errors.Is(err, os.ErrNotExist) {
		return ErasureRecovery{}, ErrNotFound
	}
	if err != nil {
		return ErasureRecovery{}, ErrCorrupt
	}
	plain, err := s.open(data)
	if err != nil {
		return ErasureRecovery{}, ErrCorrupt
	}
	defer wipe(wipeStorePutPlaintext, plain)
	return DecodeErasureRecovery(plain)
}
func (s *FileErasureRecoveryStore) Save(ctx context.Context, value ErasureRecovery) error {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	if s == nil || s.store == nil || ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	plain, err := EncodeErasureRecovery(value)
	if err != nil {
		return err
	}
	defer wipe(wipeStorePutPlaintext, plain)
	sealed, err := s.seal(plain)
	if err != nil {
		return ErrUnavailable
	}
	return s.store.Update(ctx, s.name, func(current []byte, exists bool) ([]byte, error) {
		if exists {
			old, err := s.open(current)
			if err != nil {
				return nil, ErrCorrupt
			}
			defer wipe(wipeStorePutPlaintext, old)
			previous, err := DecodeErasureRecovery(old)
			if err != nil || previous != value {
				return nil, ErrConflict
			}
			return current, nil
		}
		return sealed, nil
	})
}
func (s *FileErasureRecoveryStore) Clear(ctx context.Context) error {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	if s == nil || s.store == nil || ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	return s.store.Update(ctx, s.name, func(_ []byte, exists bool) ([]byte, error) {
		if !exists {
			return nil, nil
		}
		return nil, nil
	})
}
func (s *FileErasureRecoveryStore) seal(plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(s.key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return append([]byte("PPER-FILE-2\x00"), gcm.Seal(nonce, nonce, plain, []byte("Plainpost.ErasureRecoveryFile.v2"))...), nil
}
func (s *FileErasureRecoveryStore) open(data []byte) ([]byte, error) {
	const prefix = "PPER-FILE-2\x00"
	if len(data) <= len(prefix) || string(data[:len(prefix)]) != prefix {
		return nil, errors.New("recovery envelope invalid")
	}
	block, err := aes.NewCipher(s.key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(data) < len(prefix)+gcm.NonceSize() {
		return nil, errors.New("recovery envelope invalid")
	}
	payload := data[len(prefix):]
	return gcm.Open(nil, payload[:gcm.NonceSize()], payload[gcm.NonceSize():], []byte("Plainpost.ErasureRecoveryFile.v2"))
}

var _ interface {
	Load(context.Context) (ErasureRecovery, error)
	Save(context.Context, ErasureRecovery) error
	Clear(context.Context) error
} = (*FileErasureRecoveryStore)(nil)
