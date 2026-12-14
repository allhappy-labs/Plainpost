package tenantkeys

import (
	"context"
	"fmt"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// fileProvider serves the configured master key files as the data key of
// every tenant, so a file-mode Node seals exactly as it does today. The files
// are read once; the keys never expire.
type fileProvider struct {
	keys  DataKey // the provider's own copy; never released
	cache *cache
}

// NewFileProvider reads source once. A bad or missing key file returns
// ErrUnavailable.
func NewFileProvider(source secrets.FileMasterKeySource) (Provider, error) {
	return newFileProvider(source, time.Now)
}

func newFileProvider(source secrets.FileMasterKeySource, now func() time.Time) (*fileProvider, error) {
	set, err := source.LoadMasterKeys()
	defer wipeKeySet(&set)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	var previous *[32]byte
	if set.HasPrevious {
		previous = &set.Previous
	}
	keys, err := storeKey(&set.Current, uint64(set.CurrentVersion), previous, uint64(set.PreviousVersion))
	if err != nil {
		return nil, ErrUnavailable
	}
	p := &fileProvider{keys: keys}
	p.cache = newCache(p.unwrap, 0, 0, now)
	return p, nil
}

func (p *fileProvider) unwrap(context.Context, tenant.ID) (current [32]byte, version uint64, previous *[32]byte, previousVersion uint64, err error) {
	if err = p.keys.With(func(key *[32]byte) error {
		current = *key
		return nil
	}); err != nil {
		return
	}
	version = p.keys.version
	if prev, ok := p.keys.Previous(); ok {
		var buf [32]byte
		if err = prev.With(func(key *[32]byte) error {
			buf = *key
			return nil
		}); err != nil {
			wipe32(&current)
			return
		}
		previous, previousVersion = &buf, prev.version
	}
	return
}

// Create is a no-op: the file keys already exist.
func (p *fileProvider) Create(context.Context, tenant.ID) error { return nil }

func (p *fileProvider) DataKey(ctx context.Context, id tenant.ID) (DataKey, error) {
	return p.cache.get(ctx, id)
}

// Destroy is not supported: the master key files are shared and operator-owned.
func (p *fileProvider) Destroy(context.Context, tenant.ID) error { return ErrUnsupported }

func (p *fileProvider) Forget(id tenant.ID) { p.cache.evict(id) }
