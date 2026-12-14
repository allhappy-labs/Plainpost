package tenantkeys

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// WrappedKey is a tenant's data key as Transit wrapped it, and the name of
// the Transit key that wraps it.
type WrappedKey struct {
	TransitKey, Ciphertext string
	// Version is the data key's version; 0 reads as 1 (every key stored
	// before rotation existed, and every key PutTenantKey stores).
	Version uint64
	// Previous is the data key a rotation replaced, kept while content and
	// secrets sealed under it are resealed (SEC-5); nil otherwise.
	Previous  *PreviousWrappedKey
	CreatedAt time.Time
	// RotatedAt is when the current key became current by a rotation.
	RotatedAt   *time.Time
	DestroyedAt *time.Time
}

// PreviousWrappedKey is the data key a rotation replaced.
type PreviousWrappedKey struct {
	Ciphertext string
	Version    uint64
}

// KeyVersion is the row's current data key version (Version, or 1).
func (k WrappedKey) KeyVersion() uint64 {
	if k.Version == 0 {
		return 1
	}
	return k.Version
}

// WrappedKeyRotator stores a rotated tenant data key (SEC-5). The tenant
// comes from ctx.
type WrappedKeyRotator interface {
	// RotateTenantKey stores next, a new data key wrapped for nextVersion, as
	// the current key and the row's current key as the previous one, only
	// while the row still holds current at currentVersion, holds no previous
	// key and is not destroyed; ErrConflict otherwise. It sets rotated_at.
	RotateTenantKey(ctx context.Context, current string, currentVersion uint64, next string, nextVersion uint64) error
	// RetirePreviousTenantKey drops the previous key, only while the row's
	// current key is at version and the previous key is previous;
	// ErrConflict otherwise.
	RetirePreviousTenantKey(ctx context.Context, version uint64, previous string) error
}

// KeyRotation is the state RotateTenantKey leaves.
type KeyRotation struct {
	// Version is the current data key's version, PreviousVersion the one it
	// replaced.
	Version, PreviousVersion uint64
	// Started is true when this call stored the new key, false when it found
	// a rotation still holding its previous key (a resumed rotation).
	Started bool
	// RotatedAt is when the current key became current (the database clock).
	RotatedAt time.Time
}

// RotationPropagation bounds how long after a rotation a process may still
// seal with the replaced key: a cached key's row is read again at least every
// DestroyedRecheck while it is used, and a process that cannot read it drops
// the key after verifiedBound. The rotation waits this long before it reseals,
// so no write sealed under the replaced key can follow the reseal.
const RotationPropagation = verifiedBound + time.Minute

// WrappedKeyReplacer replaces a tenant's wrapped key with the same data key
// wrapped again (a rewrap), only while the row still holds old, as its
// current or its previous key, and is not destroyed; ErrConflict otherwise.
// The tenant comes from ctx.
type WrappedKeyReplacer interface {
	ReplaceTenantKey(ctx context.Context, old, rewrapped string) error
}

// ErrConflict is ReplaceTenantKey's refusal: the row changed since it was read.
var ErrConflict = errors.New("tenantkeys: wrapped key changed concurrently")

// WrappedKeyStore keeps each tenant's wrapped key (node_tenant_keys). The
// tenant comes from ctx (tenant.WithID).
type WrappedKeyStore interface {
	// TenantKey returns the tenant's row, and false when it has none.
	TenantKey(ctx context.Context) (WrappedKey, bool, error)
	// PutTenantKey stores the row unless the tenant already has one.
	PutTenantKey(ctx context.Context, key WrappedKey) error
	// MarkTenantKeyDestroyed sets destroyed_at once; no row is a no-op.
	MarkTenantKeyDestroyed(ctx context.Context, at time.Time) error
}

// OpenBaoConfig configures the OpenBao Transit provider.
type OpenBaoConfig struct {
	Addr                     *url.URL
	Mount, TokenFile, CAFile string
	HTTPClient               *http.Client     // tests only; nil = built from CAFile
	Now                      func() time.Time // tests only
	CacheTTL, RefreshAfter   time.Duration    // tests only; 0 = CacheTTL, RefreshAfter
}

// openBaoProvider wraps each tenant's 256-bit data key with the tenant's own
// Transit key and keeps the unwrapped key only in the cache. A data key starts
// at version 1; RotateTenantKey (operations tenant-key rotate) replaces it with
// a fresh one at the next version and keeps the replaced key as the previous
// one until content and secrets are resealed, when RetirePreviousKey drops it.
// A cached key whose row's versions changed is reloaded at its next
// destroyed-state read (DataKey), so every process loads a rotated key within
// RotationPropagation.
//
// Rotating the Transit key (the KEK) does not touch the stored ciphertext by
// itself: node_tenant_keys keeps its vault:v<n> wraps until RewrapTenantKey
// (operations tenant-key rewrap) re-encrypts the same data keys (current and
// previous) under the latest version. Raise min_decryption_version only after
// every row was rewrapped, or those tenants' keys stop opening (ErrCorrupt).
type openBaoProvider struct {
	transit *transitClient
	store   WrappedKeyStore
	now     func() time.Time
	cache   *cache

	mu sync.Mutex
	// checked is when each tenant's destroyed_at read was last attempted for
	// its cached key, and verified when one last succeeded on a live row.
	checked  map[tenant.ID]time.Time
	verified map[tenant.ID]time.Time
}

// NewOpenBaoProvider builds the Transit provider over store.
func NewOpenBaoProvider(cfg OpenBaoConfig, store WrappedKeyStore) (Provider, error) {
	if store == nil {
		return nil, errors.New("tenantkeys: wrapped key store is required")
	}
	transit, err := newTransitClient(cfg.Addr, cfg.Mount, cfg.TokenFile, cfg.CAFile, cfg.HTTPClient)
	if err != nil {
		return nil, err
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	ttl, refreshAfter := cfg.CacheTTL, cfg.RefreshAfter
	if ttl <= 0 {
		ttl = CacheTTL
	}
	if refreshAfter <= 0 {
		refreshAfter = RefreshAfter
	}
	p := &openBaoProvider{transit: transit, store: store, now: now, checked: map[tenant.ID]time.Time{}, verified: map[tenant.ID]time.Time{}}
	p.cache = newCache(p.unwrap, ttl, refreshAfter, now)
	return p, nil
}

// tenantKeyAAD is the Transit associated data that binds a version-1 wrapped
// key to its tenant: lp("Plainpost.TenantDataKey.v1") ‖ lp(tenant UUID, 16 raw
// bytes).
func tenantKeyAAD(id tenant.ID) []byte {
	const label = "Plainpost.TenantDataKey.v1"
	out := make([]byte, 0, 4+len(label)+4+16)
	out = binary.BigEndian.AppendUint32(out, uint32(len(label)))
	out = append(out, label...)
	out = binary.BigEndian.AppendUint32(out, 16)
	return append(out, id[:]...)
}

// tenantKeyVersionAAD binds a wrapped key to its tenant and data key version:
// tenantKeyAAD for version 1 (every key stored before rotation), otherwise
// lp("Plainpost.TenantDataKey.v2") ‖ lp(tenant UUID) ‖ lp(u64be(version)). A
// row whose current and previous keys were swapped, or whose version was
// changed, then does not open: the replaced (possibly exposed) key can never
// be served as the current one.
func tenantKeyVersionAAD(id tenant.ID, version uint64) []byte {
	if version <= 1 {
		return tenantKeyAAD(id)
	}
	const label = "Plainpost.TenantDataKey.v2"
	out := make([]byte, 0, 4+len(label)+4+16+4+8)
	out = binary.BigEndian.AppendUint32(out, uint32(len(label)))
	out = append(out, label...)
	out = binary.BigEndian.AppendUint32(out, 16)
	out = append(out, id[:]...)
	out = binary.BigEndian.AppendUint32(out, 8)
	return binary.BigEndian.AppendUint64(out, version)
}

// storeError classifies a store failure. A permanent refusal, which the store
// reports wrapping ErrCorrupt (a row naming another tenant's key, a tenant
// whose directory row is gone), stays ErrCorrupt so it is not retried for
// ever; anything else is ErrUnavailable, so a database outage defers work
// instead of failing it.
func storeError(op string, err error) error {
	if errors.Is(err, ErrCorrupt) {
		return fmt.Errorf("tenantkeys: %s: %w", op, err)
	}
	return fmt.Errorf("tenantkeys: %s: %w: %w", op, ErrUnavailable, err)
}

// row reads the tenant's wrapped key in the tenant's context.
func (p *openBaoProvider) row(ctx context.Context, id tenant.ID) (WrappedKey, bool, error) {
	key, found, err := p.store.TenantKey(tenant.WithID(ctx, id))
	if err != nil {
		return WrappedKey{}, false, storeError("read wrapped key", err)
	}
	return key, found, nil
}

// Create provisions the tenant's Transit key and wrapped data key. It is
// idempotent, and refuses a tenant whose key was destroyed.
func (p *openBaoProvider) Create(ctx context.Context, id tenant.ID) error {
	existing, found, err := p.row(ctx, id)
	if err != nil {
		return err
	}
	if found {
		return checkRow(existing, id)
	}
	name := TransitKeyName(id)
	if err := p.transit.createKey(ctx, name); err != nil {
		return err
	}
	wrapped, err := p.transit.wrappedDataKey(ctx, name, tenantKeyAAD(id))
	if err != nil {
		return err
	}
	if err := p.store.PutTenantKey(tenant.WithID(ctx, id), WrappedKey{TransitKey: name, Ciphertext: wrapped}); err != nil {
		return storeError("store wrapped key", err)
	}
	// A concurrent Create may have stored its row first; that row stands.
	stored, found, err := p.row(ctx, id)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("tenantkeys: wrapped key missing after store: %w", ErrUnavailable)
	}
	return checkRow(stored, id)
}

// checkRow refuses a destroyed row and a row naming another Transit key.
func checkRow(row WrappedKey, id tenant.ID) error {
	if row.DestroyedAt != nil {
		return ErrDestroyed
	}
	if row.TransitKey != TransitKeyName(id) {
		return ErrCorrupt
	}
	return nil
}

// verifiedBound is how long a cached key is served without a successful read
// of its row. A store outage longer than this stops the key, so a Destroy in
// another process during the outage cannot be missed for the whole TTL.
const verifiedBound = 5 * DestroyedRecheck

// recheckTimeout bounds one destroyed-state read on a cache hit. The caller
// may already hold a pool connection in a transaction, so in multi mode many
// such reads could otherwise wait for a connection none of them frees; a read
// that times out is tolerated up to verifiedBound like any failed read. A
// variable so tests can shorten it.
var recheckTimeout = 2 * time.Second

// DataKey returns the tenant's key through the cache. A hit whose destroyed
// state was last read DestroyedRecheck ago or more reads it again, so a
// Destroy in another process takes effect here within about a minute. The
// read is bounded by recheckTimeout. A read that fails keeps the key until
// verifiedBound after the last good read; past that the key is forgotten and
// DataKey reports ErrUnavailable.
func (p *openBaoProvider) DataKey(ctx context.Context, id tenant.ID) (DataKey, error) {
	key, err := p.cache.get(ctx, id)
	if err != nil {
		return key, err
	}
	if p.recheckDue(id) {
		readCtx, cancel := context.WithTimeout(ctx, recheckTimeout)
		row, found, err := p.row(readCtx, id)
		cancel()
		switch {
		case err != nil:
			// Checked against verifiedBound below.
		case !found:
			p.Forget(id)
			return DataKey{}, ErrNotProvisioned
		case row.DestroyedAt != nil:
			p.Forget(id)
			return DataKey{}, ErrDestroyed
		case !sameKeyVersions(key, row):
			// A rotation (or the retirement of its previous key) changed
			// the row: load it now rather than at the cache's refresh.
			p.Forget(id)
			return p.cache.get(ctx, id)
		default:
			p.markVerified(id)
		}
	}
	if !p.verifiedWithin(id, verifiedBound) {
		p.Forget(id)
		return DataKey{}, fmt.Errorf("tenantkeys: key state not verified recently: %w", ErrUnavailable)
	}
	return key, nil
}

// sameKeyVersions reports whether key holds the versions row names: its
// current version and, when it has one, its previous version.
func sameKeyVersions(key DataKey, row WrappedKey) bool {
	if key.Version() != row.KeyVersion() {
		return false
	}
	previous, has := key.Previous()
	if row.Previous == nil {
		return !has
	}
	return has && previous.Version() == row.Previous.Version
}

// recheckDue claims the tenant's next destroyed-state read when it is due.
func (p *openBaoProvider) recheckDue(id tenant.ID) bool {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if last, ok := p.checked[id]; ok && now.Sub(last) < DestroyedRecheck {
		return false
	}
	p.checked[id] = now
	return true
}

// markVerified records a successful read of a live row.
func (p *openBaoProvider) markVerified(id tenant.ID) {
	now := p.now()
	p.mu.Lock()
	p.checked[id] = now
	p.verified[id] = now
	p.mu.Unlock()
}

func (p *openBaoProvider) verifiedWithin(id tenant.ID, bound time.Duration) bool {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	last, ok := p.verified[id]
	return ok && now.Sub(last) <= bound
}

// unwrap reads the tenant's row and decrypts its wrapped key. A wrapped key
// that Transit rejects is ErrDestroyed when the Transit key is gone (a
// restored backup of a destroyed tenant) and ErrCorrupt otherwise.
func (p *openBaoProvider) unwrap(ctx context.Context, id tenant.ID) (current [32]byte, version uint64, previous *[32]byte, previousVersion uint64, err error) {
	row, found, err := p.row(ctx, id)
	if err != nil {
		return current, 0, nil, 0, err
	}
	if !found {
		return current, 0, nil, 0, ErrNotProvisioned
	}
	if err := checkRow(row, id); err != nil {
		return current, 0, nil, 0, err
	}
	p.markVerified(id)
	version = row.KeyVersion()
	if err := p.openWrapped(ctx, id, row.Ciphertext, version, &current); err != nil {
		return current, 0, nil, 0, err
	}
	if row.Previous == nil {
		return current, version, nil, 0, nil
	}
	if row.Previous.Version == 0 || row.Previous.Version >= version {
		wipe32(&current)
		return current, 0, nil, 0, ErrCorrupt
	}
	previous = new([32]byte)
	if err := p.openWrapped(ctx, id, row.Previous.Ciphertext, row.Previous.Version, previous); err != nil {
		wipe32(&current)
		wipe32(previous)
		return current, 0, nil, 0, err
	}
	return current, version, previous, row.Previous.Version, nil
}

// openWrapped decrypts one of the tenant's wrapped keys, made for version,
// into out. A wrapped key that Transit rejects is ErrDestroyed when the
// Transit key is gone and ErrCorrupt otherwise.
func (p *openBaoProvider) openWrapped(ctx context.Context, id tenant.ID, ciphertext string, version uint64, out *[32]byte) error {
	name := TransitKeyName(id)
	err := p.transit.decrypt(ctx, name, ciphertext, tenantKeyVersionAAD(id, version), out)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errDecryptRejected) {
		return err
	}
	exists, existsErr := p.transit.keyExists(ctx, name)
	switch {
	case existsErr != nil:
		return existsErr
	case !exists:
		return ErrDestroyed
	default:
		return ErrCorrupt
	}
}

// WrapArchiveKey wraps key under the tenant's Transit key (ArchiveKeys),
// ErrDestroyed when that key is gone. It reads no row: a move's destination holds no row for the tenant until the
// import commits.
func (p *openBaoProvider) WrapArchiveKey(ctx context.Context, id tenant.ID, key *[32]byte, binding []byte) (string, error) {
	if id.IsZero() || key == nil || len(binding) == 0 {
		return "", ErrCorrupt
	}
	// Transit's encrypt can create a missing key (upsert), so a tenant whose
	// key is gone is refused first, never given a new one.
	name := TransitKeyName(id)
	exists, err := p.transit.keyExists(ctx, name)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", ErrDestroyed
	}
	wrapped, err := p.transit.encrypt(ctx, name, key, ArchiveKeyAAD(id, binding))
	if err != nil {
		return "", err
	}
	return wrapped, nil
}

// UnwrapArchiveKey opens an archive key wrap (ArchiveKeys).
func (p *openBaoProvider) UnwrapArchiveKey(ctx context.Context, id tenant.ID, wrapped string, binding []byte, out *[32]byte) error {
	if out == nil {
		return ErrCorrupt
	}
	wipe32(out)
	if id.IsZero() || len(binding) == 0 || !strings.HasPrefix(wrapped, "vault:v") {
		return ErrCorrupt
	}
	name := TransitKeyName(id)
	err := p.transit.decrypt(ctx, name, wrapped, ArchiveKeyAAD(id, binding), out)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errDecryptRejected) {
		return err
	}
	exists, existsErr := p.transit.keyExists(ctx, name)
	switch {
	case existsErr != nil:
		return existsErr
	case !exists:
		return ErrDestroyed
	default:
		return ErrCorrupt
	}
}

var _ ArchiveKeys = (*openBaoProvider)(nil)

// Destroy marks the row destroyed, wipes the cached key and deletes the
// Transit key, which makes every copy of the wrapped key (backups included)
// unopenable. It is idempotent; a tenant with no row still loses its Transit
// key by name. A failure after the mark leaves the tenant destroyed in the
// database, and a retry finishes the Transit side.
func (p *openBaoProvider) Destroy(ctx context.Context, id tenant.ID) error {
	if err := p.store.MarkTenantKeyDestroyed(tenant.WithID(ctx, id), p.now()); err != nil {
		return storeError("mark key destroyed", err)
	}
	p.Forget(id)
	defer p.Forget(id)
	name := TransitKeyName(id)
	if err := p.transit.destroyKey(ctx, name); err != nil {
		return err
	}
	exists, err := p.transit.keyExists(ctx, name)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("tenantkeys: transit key still exists after destroy: %w", ErrUnavailable)
	}
	return nil
}

// RewrapTenantKey re-encrypts the tenant's data keys (the current one and,
// during a rotation, the previous one) under the latest version of its
// Transit key, so a KEK rotation covers the stored row and
// min_decryption_version can be raised. The data keys themselves are
// unchanged, so nothing sealed under them needs resealing and no cache is
// invalidated. Each new wrap is opened and compared with the old before it is
// stored, and stored only over the exact wrap read (compare and swap).
// rewrapped is false when both were already under the latest version.
func (p *openBaoProvider) RewrapTenantKey(ctx context.Context, id tenant.ID) (rewrapped bool, err error) {
	replacer, ok := p.store.(WrappedKeyReplacer)
	if !ok {
		return false, ErrUnsupported
	}
	row, found, err := p.row(ctx, id)
	if err != nil {
		return false, err
	}
	if !found {
		return false, ErrNotProvisioned
	}
	if err := checkRow(row, id); err != nil {
		return false, err
	}
	latest, err := p.transit.latestVersion(ctx, TransitKeyName(id))
	if err != nil {
		return false, err
	}
	wraps := []struct {
		ciphertext string
		version    uint64
	}{{row.Ciphertext, row.KeyVersion()}}
	if row.Previous != nil {
		wraps = append(wraps, struct {
			ciphertext string
			version    uint64
		}{row.Previous.Ciphertext, row.Previous.Version})
	}
	for _, wrap := range wraps {
		changed, err := p.rewrapOne(ctx, replacer, id, wrap.ciphertext, wrap.version, latest)
		if err != nil {
			return false, err
		}
		rewrapped = rewrapped || changed
	}
	return rewrapped, nil
}

// rewrapOne rewraps one wrapped key made for version under the Transit key's
// latest version; false when it is under that version already.
func (p *openBaoProvider) rewrapOne(ctx context.Context, replacer WrappedKeyReplacer, id tenant.ID, ciphertext string, version uint64, latest int) (bool, error) {
	if strings.HasPrefix(ciphertext, "vault:v"+strconv.Itoa(latest)+":") {
		return false, nil
	}
	name := TransitKeyName(id)
	var current, reopened [32]byte
	defer wipe32(&current)
	defer wipe32(&reopened)
	aad := tenantKeyVersionAAD(id, version)
	if err := p.transit.decrypt(ctx, name, ciphertext, aad, &current); err != nil {
		if errors.Is(err, errDecryptRejected) {
			return false, ErrCorrupt
		}
		return false, err
	}
	wrapped, err := p.transit.encrypt(ctx, name, &current, aad)
	if err != nil {
		return false, err
	}
	if err := p.transit.decrypt(ctx, name, wrapped, aad, &reopened); err != nil || !constantTimeEqual(&current, &reopened) {
		return false, fmt.Errorf("tenantkeys: rewrapped key does not open to the same key: %w", ErrCorrupt)
	}
	if err := replacer.ReplaceTenantKey(tenant.WithID(ctx, id), ciphertext, wrapped); err != nil {
		if errors.Is(err, ErrConflict) {
			return false, err
		}
		return false, storeError("replace wrapped key", err)
	}
	return true, nil
}

// RotateTenantKey replaces the tenant's data key with a fresh one (SEC-5):
// Transit generates it, wrapped by the tenant's Transit key for the next
// version, and the store keeps the replaced key as the previous one, so
// content and secrets sealed under it still open. The new wrap is opened
// before it is stored, and stored only over the exact row read (compare and
// swap). A row that still holds a previous key is a rotation under way: it is
// returned as it stands (Started false), for the caller to finish resealing,
// and no third key is made. This process's cached key is forgotten; other
// processes load the new one within RotationPropagation.
func (p *openBaoProvider) RotateTenantKey(ctx context.Context, id tenant.ID) (KeyRotation, error) {
	rotator, ok := p.store.(WrappedKeyRotator)
	if !ok {
		return KeyRotation{}, ErrUnsupported
	}
	row, found, err := p.row(ctx, id)
	if err != nil {
		return KeyRotation{}, err
	}
	if !found {
		return KeyRotation{}, ErrNotProvisioned
	}
	if err := checkRow(row, id); err != nil {
		return KeyRotation{}, err
	}
	version := row.KeyVersion()
	if row.Previous != nil {
		return rotationOf(row), nil
	}
	if version == ^uint64(0) {
		return KeyRotation{}, ErrCorrupt
	}
	next := version + 1
	name := TransitKeyName(id)
	aad := tenantKeyVersionAAD(id, next)
	wrapped, err := p.transit.wrappedDataKey(ctx, name, aad)
	if err != nil {
		return KeyRotation{}, err
	}
	var fresh [32]byte
	err = p.transit.decrypt(ctx, name, wrapped, aad, &fresh)
	wipe32(&fresh)
	if err != nil {
		if errors.Is(err, errDecryptRejected) {
			return KeyRotation{}, fmt.Errorf("tenantkeys: the new data key does not open: %w", ErrCorrupt)
		}
		return KeyRotation{}, err
	}
	if err := rotator.RotateTenantKey(tenant.WithID(ctx, id), row.Ciphertext, version, wrapped, next); err != nil {
		if errors.Is(err, ErrConflict) {
			return KeyRotation{}, err
		}
		return KeyRotation{}, storeError("store rotated key", err)
	}
	p.Forget(id)
	stored, found, err := p.row(ctx, id)
	if err != nil {
		return KeyRotation{}, err
	}
	if !found || stored.KeyVersion() != next || stored.Previous == nil {
		return KeyRotation{}, fmt.Errorf("tenantkeys: rotated key missing after store: %w", ErrConflict)
	}
	rotation := rotationOf(stored)
	rotation.Started = true
	return rotation, nil
}

func rotationOf(row WrappedKey) KeyRotation {
	rotation := KeyRotation{Version: row.KeyVersion()}
	if row.Previous != nil {
		rotation.PreviousVersion = row.Previous.Version
	}
	if row.RotatedAt != nil {
		rotation.RotatedAt = *row.RotatedAt
	}
	return rotation
}

// RetirePreviousKey drops the previous data key of a rotation whose current
// key is at version, once nothing is sealed under the previous one any more
// (the caller resealed content and secrets). retired is false when the row
// holds no previous key already. This process's cached key is forgotten;
// other processes drop their copy of the previous key at their next reload.
func (p *openBaoProvider) RetirePreviousKey(ctx context.Context, id tenant.ID, version uint64) (retired bool, err error) {
	rotator, ok := p.store.(WrappedKeyRotator)
	if !ok {
		return false, ErrUnsupported
	}
	row, found, err := p.row(ctx, id)
	if err != nil {
		return false, err
	}
	if !found {
		return false, ErrNotProvisioned
	}
	if err := checkRow(row, id); err != nil {
		return false, err
	}
	if row.KeyVersion() != version {
		return false, ErrConflict
	}
	if row.Previous == nil {
		return false, nil
	}
	if err := rotator.RetirePreviousTenantKey(tenant.WithID(ctx, id), version, row.Previous.Ciphertext); err != nil {
		if errors.Is(err, ErrConflict) {
			return false, err
		}
		return false, storeError("retire previous key", err)
	}
	p.Forget(id)
	return true, nil
}

// Forget wipes the tenant's cached key.
func (p *openBaoProvider) Forget(id tenant.ID) {
	p.cache.evict(id)
	p.mu.Lock()
	delete(p.checked, id)
	delete(p.verified, id)
	p.mu.Unlock()
}

// TransitKeyExists reports whether the tenant's Transit key exists. Start-up
// uses it to tell a tenant whose wrapped key row is missing from a database
// that was never sealed by OpenBao.
func (p *openBaoProvider) TransitKeyExists(ctx context.Context, id tenant.ID) (bool, error) {
	return p.transit.keyExists(ctx, TransitKeyName(id))
}
