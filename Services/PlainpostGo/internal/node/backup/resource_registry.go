package backup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/internal/node/durable"
	"github.com/allhappy-labs/plainpost/services/internal/node/keyderivation"
)

// ManagedResourceRegistry is the durable ownership list used by both restore
// and erase.  It is intentionally a list of opaque resource names: paths,
// connection strings, credentials, and mail data never enter the registry.
type ManagedResourceRegistry interface {
	Register(context.Context, ActiveReferences) error
	Remove(context.Context, ActiveReferences) error
	List(context.Context) ([]ActiveReferences, error)
}

type fixedManagedResourceRegistry interface {
	RegisterFixed(context.Context, ActiveReferences) error
	PurgeAll(context.Context) error
}

type fileResourceRegistryRecord struct {
	Resources []ActiveReferences `json:"resources"`
	Tag       string             `json:"tag"`
}

// FileResourceRegistry is a private, HMAC-authenticated ownership registry.
// The parent is created by the production assembler; this constructor refuses
// a missing or non-private parent so a failed erase cannot widen its scope.
type FileResourceRegistry struct {
	store    *durable.Store
	name     string
	key      [32]byte
	purgeKey [32]byte
	mu       sync.RWMutex
}

func NewFileResourceRegistry(path string, key [32]byte) (*FileResourceRegistry, error) {
	defer wipeBytes(key[:])
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) == "." || filepath.Base(path) == ".." || key == [32]byte{} {
		return nil, errors.New("resource registry configuration is invalid")
	}
	registryKey, err := keyderivation.DerivePurposeKey(key, keyderivation.PurposeRestoreRegistry)
	if err != nil {
		return nil, errors.New("resource registry key derivation failed")
	}
	purgeKey, err := keyderivation.DerivePurposeKey(key, keyderivation.PurposePurgeJournal)
	if err != nil {
		wipeBytes(registryKey[:])
		return nil, errors.New("resource purge journal key derivation failed")
	}
	store, err := durable.Open(filepath.Dir(path))
	if err != nil {
		wipeBytes(registryKey[:])
		wipeBytes(purgeKey[:])
		return nil, errors.New("resource registry parent is unavailable")
	}
	registry := &FileResourceRegistry{store: store, name: filepath.Base(path), key: registryKey, purgeKey: purgeKey}
	return registry, nil
}

func (registry *FileResourceRegistry) Register(ctx context.Context, refs ActiveReferences) error {
	refs.Fixed = false
	return registry.mutate(ctx, func(resources []ActiveReferences) ([]ActiveReferences, error) {
		if !validRegistryReference(refs) {
			return nil, errors.New("resource registry reference is invalid")
		}
		for _, current := range resources {
			if current == refs {
				return resources, nil
			}
		}
		return append(resources, refs), nil
	})
}

func (registry *FileResourceRegistry) RegisterFixed(ctx context.Context, refs ActiveReferences) error {
	refs.Fixed = true
	return registry.mutate(ctx, func(resources []ActiveReferences) ([]ActiveReferences, error) {
		if !validFixedRegistryReference(refs) || !canonicalFixedRegistryReference(refs) {
			return nil, errors.New("resource registry reference is invalid")
		}
		for _, current := range resources {
			if current.Fixed {
				if current != refs {
					return nil, errors.New("fixed resource registry configuration drifted")
				}
				return resources, nil
			}
			// A fixed installation may never be inferred from a legacy or
			// generated entry. Re-registering it with a different shape would
			// widen terminal deletion authority.
			if current.Database == refs.Database && current.Attachments == refs.Attachments {
				return nil, errors.New("fixed resource registry configuration drifted")
			}
		}
		return append(resources, refs), nil
	})
}

func (registry *FileResourceRegistry) Remove(ctx context.Context, refs ActiveReferences) error {
	return registry.mutate(ctx, func(resources []ActiveReferences) ([]ActiveReferences, error) {
		if !validRegistryReference(refs) {
			return nil, errors.New("resource registry reference is invalid")
		}
		if refs.Fixed {
			return nil, errors.New("fixed resource registry entry requires terminal purge")
		}
		result := resources[:0]
		for _, current := range resources {
			if current != refs {
				result = append(result, current)
			}
		}
		return result, nil
	})
}

func (registry *FileResourceRegistry) PurgeAll(ctx context.Context) error {
	return registry.mutate(ctx, func(resources []ActiveReferences) ([]ActiveReferences, error) { return []ActiveReferences{}, nil })
}

func (registry *FileResourceRegistry) List(ctx context.Context) ([]ActiveReferences, error) {
	if registry != nil {
		registry.mu.RLock()
		defer registry.mu.RUnlock()
	}
	if registry == nil || ctx == nil || ctx.Err() != nil || registry.store == nil {
		return nil, errors.New("resource registry unavailable")
	}
	resources, err := registry.load(ctx)
	if err != nil {
		return nil, err
	}
	return append([]ActiveReferences(nil), resources...), nil
}

func (registry *FileResourceRegistry) mutate(ctx context.Context, fn func([]ActiveReferences) ([]ActiveReferences, error)) error {
	if registry != nil {
		registry.mu.Lock()
		defer registry.mu.Unlock()
	}
	if registry == nil || ctx == nil || ctx.Err() != nil || fn == nil || registry.store == nil {
		return errors.New("resource registry unavailable")
	}
	return registry.store.Update(ctx, registry.name, func(data []byte, exists bool) ([]byte, error) {
		var resources []ActiveReferences
		if exists {
			var stored fileResourceRegistryRecord
			if json.Unmarshal(data, &stored) != nil || len(stored.Resources) > 4096 {
				return nil, errors.New("resource registry is corrupt")
			}
			expected := registry.tag(stored.Resources)
			if stored.Tag != hex.EncodeToString(expected[:]) {
				return nil, errors.New("resource registry authentication failed")
			}
			for _, resource := range stored.Resources {
				if !validRegistryReference(resource) {
					return nil, errors.New("resource registry reference is invalid")
				}
			}
			if err := validateRegistryState(stored.Resources); err != nil {
				return nil, err
			}
			resources = stored.Resources
		}
		next, err := fn(resources)
		if err != nil {
			return nil, err
		}
		if next == nil {
			return nil, nil
		}
		if err := validateRegistryState(next); err != nil {
			return nil, err
		}
		tag := registry.tag(next)
		return json.Marshal(fileResourceRegistryRecord{Resources: next, Tag: hex.EncodeToString(tag[:])})
	})
}

func (registry *FileResourceRegistry) load(ctx context.Context) ([]ActiveReferences, error) {
	data, err := registry.store.Read(ctx, registry.name)
	if err != nil {
		return nil, err
	}
	var stored fileResourceRegistryRecord
	if json.Unmarshal(data, &stored) != nil || len(stored.Resources) > 4096 {
		return nil, errors.New("resource registry is corrupt")
	}
	tag, err := hex.DecodeString(stored.Tag)
	expected := registry.tag(stored.Resources)
	if err != nil || len(tag) != sha256.Size || !hmac.Equal(tag, expected[:]) {
		return nil, errors.New("resource registry authentication failed")
	}
	for _, resource := range stored.Resources {
		if !validRegistryReference(resource) {
			return nil, errors.New("resource registry reference is invalid")
		}
	}
	if err := validateRegistryState(stored.Resources); err != nil {
		return nil, err
	}
	return append([]ActiveReferences(nil), stored.Resources...), nil
}

func (registry *FileResourceRegistry) Close() error {
	if registry == nil {
		return nil
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	for i := range registry.key {
		registry.key[i] = 0
		registry.purgeKey[i] = 0
	}
	if registry.store == nil {
		return nil
	}
	return registry.store.Close()
}

// PurgePlanJournal returns a journal sharing the registry's pinned private
// parent, but not its authentication key. Keeping both records under the same
// durable lock makes a purge plan survive process/database loss without
// introducing a second deletion authority.
func (registry *FileResourceRegistry) PurgePlanJournal() purgePlanJournal {
	if registry == nil || registry.store == nil {
		return nil
	}
	return &filePurgePlanJournal{store: registry.store, name: registry.name + ".purge", owner: registry}
}

func (registry *FileResourceRegistry) tag(resources []ActiveReferences) [32]byte {
	return registryTag(resources, registry.key)
}

func registryTag(resources []ActiveReferences, key [32]byte) [32]byte {
	data, _ := json.Marshal(resources)
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte("Plainpost.SyncNodeManagedResources.v1\x00"))
	_, _ = mac.Write(data)
	var result [32]byte
	copy(result[:], mac.Sum(nil))
	return result
}

func validRegistryReference(refs ActiveReferences) bool {
	if refs.Fixed {
		return validFixedRegistryReference(refs)
	}
	return validGeneratedResource(refs)
}

// validGeneratedResource accepts only the pair shape emitted by StagePlan.
// The shared nonce is the binding between the database and attachment owners;
// independently plausible names are not an erasure authority.
func validGeneratedResource(refs ActiveReferences) bool {
	if !validPostgresStageID(refs.Database) || !validStageID(refs.Attachments) {
		return false
	}
	return strings.TrimPrefix(refs.Database, "restore_") == strings.TrimPrefix(refs.Attachments, "restore-")
}

func validFixedRegistryReference(refs ActiveReferences) bool {
	if !validReference(refs.Database) || refs.Database == "active" || refs.Attachments == "active" || !filepath.IsAbs(refs.Attachments) || filepath.Clean(refs.Attachments) != refs.Attachments || refs.Attachments == "/" {
		return false
	}
	for _, component := range strings.Split(strings.TrimPrefix(refs.Attachments, string(filepath.Separator)), string(filepath.Separator)) {
		if component == "" || component == "." || component == ".." {
			return false
		}
	}
	return true
}

func canonicalFixedRegistryReference(refs ActiveReferences) bool {
	resolved, err := filepath.EvalSymlinks(refs.Attachments)
	return err == nil && filepath.IsAbs(resolved) && filepath.Clean(resolved) == refs.Attachments
}

// validateRegistryState is deliberately a whole-record check. The registry
// is an erasure authority, so returning after finding one plausible fixed
// entry would let a later legacy or conflicting entry silently widen (or
// redirect) deletion. An empty record is the terminal state after purge; any
// non-empty record must contain exactly one canonical fixed installation pair.
func validateRegistryState(resources []ActiveReferences) error {
	if len(resources) == 0 {
		return nil
	}
	var fixed ActiveReferences
	fixedCount := 0
	seen := make(map[ActiveReferences]struct{}, len(resources))
	for _, resource := range resources {
		if _, ok := seen[resource]; ok {
			return errors.New("resource registry contains duplicate entries")
		}
		seen[resource] = struct{}{}
		if resource.Fixed {
			fixed = resource
			fixedCount++
		}
	}
	if fixedCount != 1 || !canonicalFixedRegistryReference(fixed) {
		return errors.New("resource registry fixed installation is incomplete")
	}
	for _, resource := range resources {
		if resource.Fixed {
			continue
		}
		// A legacy record may have retained one half of the fixed pair while
		// dropping the Fixed bit. Treat that as ambiguous rather than trying to
		// infer which entry should be erased.
		if resource.Database == fixed.Database || resource.Attachments == fixed.Attachments {
			return errors.New("resource registry contains a legacy fixed alias")
		}
	}
	return nil
}
