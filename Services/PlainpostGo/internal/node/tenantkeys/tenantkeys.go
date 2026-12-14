// Package tenantkeys provides each tenant's 256-bit data key. The key becomes
// the tenant's secret-store master key and the root of its content sealing.
//
// Keys live in 64-byte cells of an mmapped arena that is mlocked and, on Linux,
// excluded from core dumps: the data key, then the one key derived from it
// (DataKey.WithDerived), wiped together. That is defence in depth only: Go cannot lock every
// derived copy (cipher key schedules, the secret store's working copy), so
// hosts must also run without swap. Key bytes, wrapped keys and tenant IDs are
// never logged and never appear in errors.
package tenantkeys

import (
	"context"
	"encoding/binary"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

var (
	ErrDestroyed      = errors.New("tenantkeys: key destroyed")
	ErrUnavailable    = errors.New("tenantkeys: key provider unavailable")
	ErrNotProvisioned = errors.New("tenantkeys: tenant has no key")
	ErrCorrupt        = errors.New("tenantkeys: wrapped key does not open")
	ErrUnsupported    = errors.New("tenantkeys: operation not supported by this provider")
)

const (
	// CacheTTL bounds how long an unwrapped key is kept in memory.
	CacheTTL = 4 * time.Hour
	// RefreshAfter starts one background refresh on a hit this old.
	RefreshAfter = 3 * time.Hour
	// DestroyedRecheck is how often a cached key's destroyed state is re-read.
	DestroyedRecheck = time.Minute
)

// Provider returns tenant data keys.
type Provider interface {
	// Create provisions the tenant's key. It is idempotent.
	Create(ctx context.Context, id tenant.ID) error
	// DataKey returns the tenant's key, unwrapping it on a cache miss.
	DataKey(ctx context.Context, id tenant.ID) (DataKey, error)
	// Destroy makes the tenant's key permanently unusable.
	Destroy(ctx context.Context, id tenant.ID) error
	// Forget wipes the tenant's cached key from memory.
	Forget(id tenant.ID)
}

// ArchiveKeys wraps the random key of a tenant-move archive under the
// tenant's own Transit key (tenantexport's node-admin.tenant-archive.v2), so
// only a cell that reaches that key opens the archive, and destroying it (the
// erase) makes every archive copy unreadable. binding is the archive's own
// nonce prefix, bound into the wrap's associated data (ArchiveKeyAAD) so a
// wrap cannot be moved to another archive. UnwrapArchiveKey writes the key
// into out, wiped on any error: ErrDestroyed when the Transit key is gone,
// ErrCorrupt when the wrap does not open under it, ErrUnavailable when
// Transit cannot be reached.
type ArchiveKeys interface {
	WrapArchiveKey(ctx context.Context, id tenant.ID, key *[32]byte, binding []byte) (string, error)
	UnwrapArchiveKey(ctx context.Context, id tenant.ID, wrapped string, binding []byte, out *[32]byte) error
}

// ArchiveKeyAAD is the Transit associated data of an archive key wrap:
// lp("Plainpost.TenantArchiveKey.v1") ‖ lp(tenant UUID, 16 raw bytes) ‖
// lp(binding). Its label differs from every data key wrap's, so an archive
// wrap never opens as a tenant data key, nor the reverse.
func ArchiveKeyAAD(id tenant.ID, binding []byte) []byte {
	const label = "Plainpost.TenantArchiveKey.v1"
	out := make([]byte, 0, 4+len(label)+4+16+4+len(binding))
	out = binary.BigEndian.AppendUint32(out, uint32(len(label)))
	out = append(out, label...)
	out = binary.BigEndian.AppendUint32(out, 16)
	out = append(out, id[:]...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(binding)))
	return append(out, binding...)
}

// DataKey is a handle to a cached key slot. It holds no key bytes: With reads
// them under the slot lock, and fails once the slot was evicted or reused.
type DataKey struct {
	version    uint64
	slot       *slot
	generation uint64

	previousVersion    uint64
	previous           *slot
	previousGeneration uint64
}

// Version is the key version, which secret envelopes record.
func (k DataKey) Version() uint64 { return k.version }

// Previous returns the previous key version, if one is configured.
func (k DataKey) Previous() (DataKey, bool) {
	if k.previous == nil {
		return DataKey{}, false
	}
	return DataKey{version: k.previousVersion, slot: k.previous, generation: k.previousGeneration}, true
}

// With calls fn with the key bytes. fn must not retain key, and must not call
// into any Provider, because it runs under the slot's read lock. It returns
// ErrUnavailable, without calling fn, once the slot was evicted or reused.
func (k DataKey) With(fn func(key *[32]byte) error) error {
	if k.slot == nil {
		return ErrUnavailable
	}
	return k.slot.with(k.generation, fn)
}

// WithDerived calls fn with the key derive computes from the data key and
// its version for label, the derivation's fixed name. The derived key is
// computed on first use and kept beside the data key in the same locked arena
// cell, so it is wiped exactly when the data key is: on eviction, expiry or
// Forget. Each key slot holds one derived key; a call with another label
// recomputes it. derive must be a pure function of its arguments and label.
// fn and derive must not retain their arguments or call into any Provider;
// they run under the slot's lock. It returns ErrUnavailable, calling
// neither, once the slot was evicted or reused.
func (k DataKey) WithDerived(label string, derive func(key *[32]byte, version uint64, out *[32]byte) error, fn func(derived *[32]byte) error) error {
	if k.slot == nil || label == "" {
		return ErrUnavailable
	}
	return k.slot.withDerived(k.generation, label, func(key, out *[32]byte) error {
		return derive(key, k.version, out)
	}, fn)
}

// KeyMemoryLocked reports whether the key arena is mlocked (and, on Linux,
// excluded from core dumps). It maps the first arena if none exists yet, so
// startup can refuse an unlocked arena before any key is loaded.
func KeyMemoryLocked() bool { return arenaLocked() }

// TransitKeyName is the tenant's OpenBao Transit key name.
func TransitKeyName(id tenant.ID) string { return "plainpost-tenant-" + id.String() }

// MasterKeySource adapts key as a secret-store master key source. Each
// LoadMasterKeys call copies the current and previous keys into a fresh KeySet.
func MasterKeySource(key DataKey) secrets.MasterKeySource { return dataKeySource{key: key} }

type dataKeySource struct{ key DataKey }

func (s dataKeySource) LoadMasterKeys() (secrets.KeySet, error) {
	var out secrets.KeySet
	if err := s.key.With(func(key *[32]byte) error {
		out.Current = *key
		return nil
	}); err != nil {
		return secrets.KeySet{}, err
	}
	out.CurrentVersion = secrets.KeyVersion(s.key.version)
	if previous, ok := s.key.Previous(); ok {
		if err := previous.With(func(key *[32]byte) error {
			out.Previous = *key
			return nil
		}); err != nil {
			wipeKeySet(&out)
			return secrets.KeySet{}, err
		}
		out.PreviousVersion = secrets.KeyVersion(previous.version)
		out.HasPrevious = true
	}
	return out, nil
}

func wipeKeySet(keys *secrets.KeySet) {
	wipe32(&keys.Current)
	wipe32(&keys.Previous)
}

func wipe32(b *[32]byte) {
	clear(b[:])
}
