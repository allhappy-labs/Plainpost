package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// errKeyProviderExpired stops a single-mode Node whose installation key
// expired (OpenBao unreachable past the cache bound) or was destroyed. main
// exits 75 (EX_TEMPFAIL) so the restart policy starts a process that waits
// for the key.
var errKeyProviderExpired = errors.New("node key provider: the data key expired or was destroyed")

// errTenantKeyRotated reports a tenant whose data key was rotated (operations
// tenant-key rotate) since its secret store was opened: the store holds the
// replaced key only, so the tenant restarts to open it under the new one. A
// single-mode Node exits 75 for it, a multi-mode tenant restarts on its tenure.
var errTenantKeyRotated = errors.New("node key provider: the tenant's data key was rotated")

// keyProviderExitCode is EX_TEMPFAIL.
const keyProviderExitCode = 75

// nodeExitCode is the serving process's exit status for err.
func nodeExitCode(err error) int {
	if errors.Is(err, errKeyProviderExpired) || errors.Is(err, errTenantKeyRotated) {
		return keyProviderExitCode
	}
	return 1
}

// openedKeyVersions is the data key version each tenant's long-lived secret
// store was opened under (the single-mode installation's, each multi-mode
// tenant node's). The key checks compare it with the provider's current
// version: a rotated key restarts the tenant (errTenantKeyRotated).
var openedKeyVersions sync.Map // tenant.ID → uint64

// tenantKeyRotatedSince reports whether key is newer than the version id's
// secret store was opened under.
func tenantKeyRotatedSince(id tenant.ID, key tenantkeys.DataKey) bool {
	opened, ok := openedKeyVersions.Load(id)
	return ok && opened.(uint64) != key.Version()
}

// checkTenantKey is a running tenant's key check: the provider's error, or
// errTenantKeyRotated when its key is not the one its secret store holds.
func checkTenantKey(ctx context.Context, keys tenantkeys.Provider, id tenant.ID) error {
	key, err := keys.DataKey(ctx, id)
	if err != nil {
		return err
	}
	if tenantKeyRotatedSince(id, key) {
		return errTenantKeyRotated
	}
	return nil
}

// Decision 10: an installation's secrets stay under the provider that first
// sealed them.
const (
	keyProviderSealedByFile    = "node secrets are sealed by the master key file; changing PLAINPOST_NODE_KEY_PROVIDER is not supported"
	keyProviderSealedByOpenBao = "node secrets are sealed by OpenBao; changing PLAINPOST_NODE_KEY_PROVIDER is not supported"
	// keyProviderTenantKeyMissing: the installation's Transit key exists but
	// its wrapped data key row (node_tenant_keys) is gone, so the secrets
	// sealed under it cannot be opened until the row is restored.
	keyProviderTenantKeyMissing = "node tenant key is missing: OpenBao holds the installation's Transit key but the database has no wrapped data key; restore node_tenant_keys from a backup"
)

// transitKeyChecker is the OpenBao provider's Transit key existence check.
type transitKeyChecker interface {
	TransitKeyExists(ctx context.Context, id tenant.ID) (bool, error)
}

// newKeyProvider builds the configured tenant key provider. KeyProvider ""
// is "file": the master key files, read once, the data key of every tenant,
// as today. Multi mode refuses it. "openbao" wraps each tenant's key with its
// own Transit key, stored in repository (node_tenant_keys), and hardens the
// process's key memory first.
func newKeyProvider(ctx context.Context, cfg config.Config, repository *nodepostgres.Repository) (tenantkeys.Provider, error) {
	_ = ctx // the providers contact nothing until the first key is asked for
	switch cfg.KeyProvider {
	case "", config.KeyProviderFile:
		if cfg.Tenancy == tenant.Multi {
			return nil, errors.New("node key provider: multi mode requires PLAINPOST_NODE_KEY_PROVIDER=openbao")
		}
		keys, err := tenantkeys.NewFileProvider(secrets.FileMasterKeySource{CurrentPath: cfg.MasterKeyFile, CurrentVersion: secrets.KeyVersion(cfg.MasterKeyVersion), PreviousPath: cfg.PreviousMasterKeyFile, PreviousVersion: secrets.KeyVersion(cfg.PreviousMasterKeyVersion)})
		if err != nil {
			// A missing or bad key file fails as the secret store reports it
			// today (secrets.ErrKeyUnavailable), and is never waited out.
			return nil, fmt.Errorf("%w: %w", secrets.ErrKeyUnavailable, err)
		}
		return keys, nil
	case config.KeyProviderOpenBao:
		if repository == nil {
			return nil, errors.New("node key provider: the wrapped key store is unavailable")
		}
		addr, err := url.Parse(cfg.OpenBaoAddr)
		if err != nil {
			return nil, errors.New("node key provider: PLAINPOST_NODE_OPENBAO_ADDR is invalid")
		}
		if err := hardenKeyMemory(cfg.Production, tenantkeys.KeyMemoryLocked()); err != nil {
			return nil, err
		}
		mount := cfg.OpenBaoTransitMount
		if mount == "" {
			mount = config.DefaultOpenBaoTransitMount
		}
		return tenantkeys.NewOpenBaoProvider(tenantkeys.OpenBaoConfig{Addr: addr, Mount: mount, TokenFile: cfg.OpenBaoTokenFile, CAFile: cfg.OpenBaoCAFile}, repository)
	default:
		return nil, errors.New("node key provider: PLAINPOST_NODE_KEY_PROVIDER is unknown")
	}
}

// errKeyMemoryUnlocked refuses a production OpenBao Node whose key arena
// could not be mlocked.
var errKeyMemoryUnlocked = errors.New("PLAINPOST_NODE_OPENBAO: cannot lock key memory; raise RLIMIT_MEMLOCK")

// hardenKeyMemory prepares the process to hold OpenBao-unwrapped keys: on
// Linux no core dumps (RLIMIT_CORE=0) and not dumpable (PR_SET_DUMPABLE=0).
// A key arena that is not locked refuses a production start; elsewhere it is
// one warning.
func hardenKeyMemory(production bool, arenaLocked bool) error {
	if err := restrictKeyMemoryDumps(); err != nil {
		if production {
			return fmt.Errorf("PLAINPOST_NODE_OPENBAO: cannot disable core dumps: %w", err)
		}
		slog.Warn("node key memory: core dumps could not be disabled", "code", "key_memory_dumpable")
	}
	if !arenaLocked {
		if production {
			return errKeyMemoryUnlocked
		}
		slog.Warn("node key memory is not locked; raise RLIMIT_MEMLOCK", "code", "key_memory_unlocked")
	}
	// The first arena is only the first 1,024 keys: in production every later
	// arena must lock too, or the key it would hold is refused (SEC-4).
	tenantkeys.RequireLockedKeyMemory(production)
	return nil
}

// masterKeySourceFor is the tenant's secret-store master key source: its
// data key. DataKey runs first, so a provider failure keeps its own error
// (ErrUnavailable, ErrDestroyed, ErrNotProvisioned): the secret store would
// report any LoadMasterKeys failure as a generic unavailable key. The file
// provider serves the same key files to every tenant, so in file mode id
// selects nothing.
func masterKeySourceFor(ctx context.Context, keys tenantkeys.Provider, id tenant.ID) (secrets.MasterKeySource, error) {
	source, _, err := masterKeySourceAndVersion(ctx, keys, id)
	return source, err
}

// masterKeySourceAndVersion is masterKeySourceFor with the key's version.
func masterKeySourceAndVersion(ctx context.Context, keys tenantkeys.Provider, id tenant.ID) (secrets.MasterKeySource, uint64, error) {
	if keys == nil {
		return nil, 0, fmt.Errorf("node key provider is unavailable: %w", tenantkeys.ErrUnavailable)
	}
	key, err := keys.DataKey(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	return tenantkeys.MasterKeySource(key), key.Version(), nil
}

// longLivedMasterKeySource is masterKeySourceFor for the secret store a
// tenant serves with: it records the version for the key checks.
func longLivedMasterKeySource(ctx context.Context, keys tenantkeys.Provider, id tenant.ID) (secrets.MasterKeySource, error) {
	source, version, err := masterKeySourceAndVersion(ctx, keys, id)
	if err == nil {
		openedKeyVersions.Store(id, version)
	}
	return source, err
}

// keyedSecretStoreFactory opens each tenant's secret store under its data
// key, in the tenant's context. It replaces P0-3's file-key default: a
// tenant whose key cannot be had gets no store, so its node is not built.
func keyedSecretStoreFactory(repository *nodepostgres.Repository, keys tenantkeys.Provider) tenantSecretStoreFactory {
	return func(ctx context.Context, id tenant.ID) (*secrets.PostgresSecretStore, error) {
		if repository == nil || keys == nil || id.IsZero() {
			return nil, errors.New("tenant secret store is unavailable")
		}
		ctx = tenant.WithID(ctx, id)
		source, err := longLivedMasterKeySource(ctx, keys, id)
		if err != nil {
			return nil, err
		}
		return repository.NewSecretStore(ctx, source, secrets.StoreOptions{})
	}
}

// checkKeyProviderMatchesDatabase refuses a single-mode start whose
// provider is not the one the installation's secrets are sealed under
// (Decision 10): openbao on a database whose secret store exists without a
// tenant key, and file on one that has a tenant key. On a database with
// neither, openbao provisions the installation tenant's key (Create) before
// the secret store is built. Multi mode always runs openbao and has no
// installation tenant: nothing to check.
func checkKeyProviderMatchesDatabase(ctx context.Context, cfg config.Config, repository *nodepostgres.Repository, keys tenantkeys.Provider) error {
	if cfg.Tenancy == tenant.Multi {
		return nil
	}
	if repository == nil || keys == nil {
		return errors.New("node key provider check is unavailable")
	}
	installation, err := repository.InstallationTenant(ctx)
	if err != nil {
		return err
	}
	tenantCtx := tenant.WithID(ctx, installation.ID)
	_, wrapped, err := repository.TenantKey(tenantCtx)
	if err != nil {
		return err
	}
	if cfg.KeyProvider != config.KeyProviderOpenBao {
		if wrapped {
			return errors.New(keyProviderSealedByOpenBao)
		}
		return nil
	}
	if wrapped {
		return nil
	}
	sealed, err := repository.SecretKeyStateExists(tenantCtx)
	if err != nil {
		return err
	}
	if sealed {
		// Either a file-sealed database, or an OpenBao one whose wrapped key
		// row was lost (the key check then exited with ErrNotProvisioned):
		// the Transit key tells them apart.
		if checker, ok := keys.(transitKeyChecker); ok {
			exists, err := checker.TransitKeyExists(tenantCtx, installation.ID)
			if err != nil {
				return err
			}
			if exists {
				return fmt.Errorf("%s: %w", keyProviderTenantKeyMissing, tenantkeys.ErrNotProvisioned)
			}
		}
		return errors.New(keyProviderSealedByFile)
	}
	return keys.Create(tenantCtx, installation.ID)
}

// installationKeyRetry paces a single-mode start-up waiting for its key:
// 1 s, doubling, then every minute (one process, so no jitter).
var installationKeyRetry = activationRetryPolicy{initial: time.Second, max: time.Minute, jitter: func(d time.Duration) time.Duration { return d }}

// waitForInstallationKey returns the installation tenant's master key
// source, waiting out an unavailable key (OpenBao unreachable) with backoff;
// meanwhile /readyz reports startup. Any other key error ends the start.
func waitForInstallationKey(ctx context.Context, keys tenantkeys.Provider, id tenant.ID, sleep func(context.Context, time.Duration) error) (secrets.MasterKeySource, error) {
	if sleep == nil {
		sleep = sleepWithContext
	}
	for failures := 1; ; failures++ {
		source, err := longLivedMasterKeySource(ctx, keys, id)
		if err == nil || !errors.Is(err, tenantkeys.ErrUnavailable) {
			return source, err
		}
		slog.Warn("node data key is unavailable; retrying", "attempt", failures, "error_class", classifyStartupError(err))
		if err := sleep(ctx, installationKeyRetry.delay(failures)); err != nil {
			return nil, err
		}
	}
}

// installationKeyCheckInterval is how often an openbao single-mode Node
// checks that its key is still usable.
const installationKeyCheckInterval = time.Minute

// watchInstallationKey asks for the installation key every interval and
// reports errKeyProviderExpired once it is unavailable (the cached copy
// expired with OpenBao unreachable), destroyed or gone, and
// errTenantKeyRotated once it was rotated past the secret store's key. The
// report stops the runtime and the process exits 75; the next process opens
// its secret store under the rotated key.
func watchInstallationKey(ctx context.Context, keys tenantkeys.Provider, id tenant.ID, interval time.Duration, report func(error)) {
	if keys == nil || report == nil || interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// Bounded like a multi-mode key check, so a hung database read
		// never stalls the watch.
		checkCtx, cancel := context.WithTimeout(ctx, tenantKeyCheckBound)
		err := checkTenantKey(checkCtx, keys, id)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errTenantKeyRotated) {
			slog.Info("node data key was rotated; restarting to load it", "code", "key_rotated")
			report(err)
			return
		}
		if keyEndsTenant(err) {
			slog.Error("node data key expired or was destroyed; stopping", "error_class", classifyStartupError(err))
			report(fmt.Errorf("%w: %w", errKeyProviderExpired, err))
			return
		}
	}
}

// keyEndsTenant reports the key errors that stop a running tenant: the key
// is unavailable (a cached copy expired, or was forgotten), destroyed, or
// was never provisioned.
func keyEndsTenant(err error) bool {
	return errors.Is(err, tenantkeys.ErrUnavailable) || errors.Is(err, tenantkeys.ErrDestroyed) || errors.Is(err, tenantkeys.ErrNotProvisioned)
}

// keyEndsMultiTenant is keyEndsTenant for a multi-mode tenant's key check,
// which also ends the tenant on a corrupt key: the tenant restarts on its
// tenure with backoff, closing its secret store, so the store's heap copy of
// the key does not outlive the cache TTL.
func keyEndsMultiTenant(err error) bool {
	return keyEndsTenant(err) || errors.Is(err, tenantkeys.ErrCorrupt) || errors.Is(err, errTenantKeyRotated)
}

// newInstallationKeyProvider builds a single-mode tool's provider; tests
// replace it.
var newInstallationKeyProvider = newKeyProvider

// installationMasterKeys opens the configured provider for a single-mode
// tool (installation identity, operations, restore recovery) and returns the
// installation's master key source. The file provider needs no tenant, so a
// file-mode tool works on any schema as before. The caller defers release
// once it is done with the secret store built from the source: release
// forgets the provider's cached copy of the key, so a throwaway provider
// (restore recovery runs inside the long-lived Node process) leaves no
// unwrapped key behind.
func installationMasterKeys(ctx context.Context, cfg config.Config, repository *nodepostgres.Repository) (source secrets.MasterKeySource, release func(), err error) {
	keys, err := newInstallationKeyProvider(ctx, cfg, repository)
	if err != nil {
		return nil, nil, err
	}
	var id tenant.ID
	if cfg.KeyProvider == config.KeyProviderOpenBao {
		installation, err := repository.InstallationTenant(ctx)
		if err != nil {
			return nil, nil, err
		}
		id = installation.ID
	}
	release = func() { keys.Forget(id) }
	source, err = masterKeySourceFor(ctx, keys, id)
	if err != nil {
		release()
		return nil, nil, err
	}
	return source, release, nil
}

// openInstallationKeys is single mode's key start-up, after Migrate: it
// checks the session role (CheckTenancy), builds the provider, refuses a
// provider switch and provisions an empty database's key
// (checkKeyProviderMatchesDatabase), then returns the installation tenant's
// master key source. In openbao mode an unavailable key is waited out with
// backoff (waitForInstallationKey); the file provider reads its files once
// and fails at once, as today.
func openInstallationKeys(ctx context.Context, cfg config.Config, repository *nodepostgres.Repository) (tenantkeys.Provider, tenant.ID, secrets.MasterKeySource, error) {
	if err := repository.CheckTenancy(ctx); err != nil {
		return nil, tenant.ID{}, nil, err
	}
	keys, err := newKeyProvider(ctx, cfg, repository)
	if err != nil {
		return nil, tenant.ID{}, nil, err
	}
	installation, err := repository.InstallationTenant(ctx)
	if err != nil {
		return nil, tenant.ID{}, nil, err
	}
	if cfg.KeyProvider != config.KeyProviderOpenBao {
		if err := checkKeyProviderMatchesDatabase(ctx, cfg, repository, keys); err != nil {
			return nil, tenant.ID{}, nil, err
		}
		source, err := masterKeySourceFor(ctx, keys, installation.ID)
		return keys, installation.ID, source, err
	}
	for failures := 1; ; failures++ {
		err := checkKeyProviderMatchesDatabase(ctx, cfg, repository, keys)
		if err == nil {
			break
		}
		if !errors.Is(err, tenantkeys.ErrUnavailable) {
			return nil, tenant.ID{}, nil, err
		}
		slog.Warn("node data key cannot be provisioned yet; retrying", "attempt", failures, "error_class", classifyStartupError(err))
		if err := sleepWithContext(ctx, installationKeyRetry.delay(failures)); err != nil {
			return nil, tenant.ID{}, nil, err
		}
	}
	source, err := waitForInstallationKey(ctx, keys, installation.ID, nil)
	return keys, installation.ID, source, err
}
