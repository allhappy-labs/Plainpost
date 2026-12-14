// Package tenantkeystest provides an in-memory tenantkeys.Provider for tests.
package tenantkeystest

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// NewEphemeral returns a provider that gives each tenant a random version-1
// key on its first Create or DataKey. Keys live only in this process. Destroy
// is supported: afterwards DataKey and Create return ErrDestroyed.
func NewEphemeral() tenantkeys.Provider {
	return &ephemeral{keys: map[tenant.ID]tenantkeys.Provider{}, destroyed: map[tenant.ID]bool{}}
}

type ephemeral struct {
	mu        sync.Mutex
	keys      map[tenant.ID]tenantkeys.Provider
	destroyed map[tenant.ID]bool
}

func (e *ephemeral) provider(id tenant.ID) (tenantkeys.Provider, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.destroyed[id] {
		return nil, tenantkeys.ErrDestroyed
	}
	if p, ok := e.keys[id]; ok {
		return p, nil
	}
	p, err := randomKeyProvider()
	if err != nil {
		return nil, err
	}
	e.keys[id] = p
	return p, nil
}

// randomKeyProvider loads a fresh random key through the file provider, which
// keeps it in the locked key arena, and removes the file at once.
func randomKeyProvider() (tenantkeys.Provider, error) {
	dir, err := os.MkdirTemp("", "plainpost-ephemeral-key-")
	if err != nil {
		return nil, tenantkeys.ErrUnavailable
	}
	defer os.RemoveAll(dir)
	key := make([]byte, 32)
	defer clear(key)
	if _, err := rand.Read(key); err != nil {
		return nil, tenantkeys.ErrUnavailable
	}
	path := filepath.Join(dir, "key")
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, tenantkeys.ErrUnavailable
	}
	return tenantkeys.NewFileProvider(secrets.FileMasterKeySource{CurrentPath: path, CurrentVersion: 1})
}

func (e *ephemeral) Create(_ context.Context, id tenant.ID) error {
	_, err := e.provider(id)
	return err
}

func (e *ephemeral) DataKey(ctx context.Context, id tenant.ID) (tenantkeys.DataKey, error) {
	p, err := e.provider(id)
	if err != nil {
		return tenantkeys.DataKey{}, err
	}
	return p.DataKey(ctx, id)
}

func (e *ephemeral) Destroy(_ context.Context, id tenant.ID) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p, ok := e.keys[id]; ok {
		p.Forget(id)
		delete(e.keys, id)
	}
	e.destroyed[id] = true
	return nil
}

func (e *ephemeral) Forget(id tenant.ID) {
	e.mu.Lock()
	p, ok := e.keys[id]
	e.mu.Unlock()
	if ok {
		p.Forget(id)
	}
}

// WrapArchiveKey seals key under the tenant's ephemeral data key with
// AES-256-GCM and tenantkeys.ArchiveKeyAAD, in Transit's "vault:v1:" form
// (tenantkeys.ArchiveKeys). A destroyed tenant is ErrDestroyed.
func (e *ephemeral) WrapArchiveKey(ctx context.Context, id tenant.ID, key *[32]byte, binding []byte) (string, error) {
	aead, err := e.archiveAEAD(ctx, id)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", tenantkeys.ErrUnavailable
	}
	sealed := aead.Seal(nonce, nonce, key[:], tenantkeys.ArchiveKeyAAD(id, binding))
	return "vault:v1:" + base64.StdEncoding.EncodeToString(sealed), nil
}

// UnwrapArchiveKey opens a WrapArchiveKey wrap: ErrDestroyed for a destroyed
// tenant, ErrCorrupt for a wrap that does not open.
func (e *ephemeral) UnwrapArchiveKey(ctx context.Context, id tenant.ID, wrapped string, binding []byte, out *[32]byte) error {
	clear(out[:])
	aead, err := e.archiveAEAD(ctx, id)
	if err != nil {
		return err
	}
	encoded, ok := strings.CutPrefix(wrapped, "vault:v1:")
	if !ok {
		return tenantkeys.ErrCorrupt
	}
	sealed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(sealed) < aead.NonceSize() {
		return tenantkeys.ErrCorrupt
	}
	plain, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], tenantkeys.ArchiveKeyAAD(id, binding))
	defer clear(plain)
	if err != nil || len(plain) != len(out) {
		return tenantkeys.ErrCorrupt
	}
	copy(out[:], plain)
	return nil
}

func (e *ephemeral) archiveAEAD(ctx context.Context, id tenant.ID) (cipher.AEAD, error) {
	key, err := e.DataKey(ctx, id)
	if err != nil {
		return nil, err
	}
	var aead cipher.AEAD
	err = key.With(func(key *[32]byte) error {
		block, err := aes.NewCipher(key[:])
		if err != nil {
			return err
		}
		aead, err = cipher.NewGCM(block)
		return err
	})
	if err != nil {
		return nil, tenantkeys.ErrUnavailable
	}
	return aead, nil
}

var _ tenantkeys.ArchiveKeys = (*ephemeral)(nil)
