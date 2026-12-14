package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

const operationsTenantKeyUsage = "usage: operations tenant-key rewrap|rotate [--tenant ID]"

// parseOperationsTenantKey parses `tenant-key rewrap|rotate [--tenant ID]`;
// the tenant is nil without --tenant.
func parseOperationsTenantKey(args []string) (string, *tenant.ID, error) {
	if len(args) == 0 || (args[0] != "rewrap" && args[0] != "rotate") {
		return "", nil, errors.New(operationsTenantKeyUsage)
	}
	switch {
	case len(args) == 1:
		return args[0], nil, nil
	case len(args) == 3 && args[1] == "--tenant":
		id, err := tenant.ParseID(args[2])
		if err != nil || id.IsZero() {
			return "", nil, errors.New(operationsTenantKeyUsage)
		}
		return args[0], &id, nil
	default:
		return "", nil, errors.New(operationsTenantKeyUsage)
	}
}

// tenantKeyRewrapper is the OpenBao provider's rewrap (SEC-5).
type tenantKeyRewrapper interface {
	RewrapTenantKey(ctx context.Context, id tenant.ID) (bool, error)
}

// tenantDataKeyRotator is the OpenBao provider's data key rotation (SEC-5).
type tenantDataKeyRotator interface {
	RotateTenantKey(ctx context.Context, id tenant.ID) (tenantkeys.KeyRotation, error)
	RetirePreviousKey(ctx context.Context, id tenant.ID, version uint64) (bool, error)
}

// openTenantKeyOperation is the tenant-key commands' start: the OpenBao
// configuration, the repository, the tenant (multi mode names it; single mode
// is the installation's) and the key provider. The caller closes the
// repository.
func openTenantKeyOperation(ctx context.Context, command string, id *tenant.ID) (*nodepostgres.Repository, tenant.ID, tenantkeys.Provider, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, tenant.ID{}, nil, err
	}
	if cfg.KeyProvider != config.KeyProviderOpenBao {
		return nil, tenant.ID{}, nil, errors.New("tenant-key " + command + " requires PLAINPOST_NODE_KEY_PROVIDER=openbao")
	}
	if (cfg.Tenancy == tenant.Multi) != (id != nil) {
		return nil, tenant.ID{}, nil, errors.New("tenant-key " + command + " takes --tenant exactly when PLAINPOST_NODE_TENANCY=multi")
	}
	rawURL, err := readOperationsDatabaseURL(cfg.DatabaseURLFile, "PLAINPOST_NODE_DATABASE_URL_FILE")
	if err != nil {
		return nil, tenant.ID{}, nil, err
	}
	var repository *nodepostgres.Repository
	if cfg.Production {
		repository, err = nodepostgres.OpenProductionTenancy(ctx, rawURL, cfg.Tenancy)
	} else {
		repository, err = nodepostgres.OpenTenancy(ctx, rawURL, cfg.Tenancy)
	}
	if err != nil {
		return nil, tenant.ID{}, nil, errors.New("node database is unavailable")
	}
	fail := func(err error) (*nodepostgres.Repository, tenant.ID, tenantkeys.Provider, error) {
		repository.Close()
		return nil, tenant.ID{}, nil, err
	}
	if err := repository.Ready(ctx); err != nil {
		return fail(errors.New("node database is not migrated to this release"))
	}
	target := tenant.ID{}
	if id != nil {
		target = *id
	} else {
		installation, err := repository.InstallationTenant(ctx)
		if err != nil {
			return fail(errors.New("node installation tenant is unavailable"))
		}
		target = installation.ID
	}
	keys, err := newKeyProvider(ctx, cfg, repository)
	if err != nil {
		return fail(err)
	}
	return repository, target, keys, nil
}

// runLocalTenantKeyRewrap is `operations tenant-key rewrap [--tenant ID]`: it
// re-encrypts a tenant's data keys under the latest version of its Transit
// key, after the operator rotated that key (POST transit/keys/<name>/rotate),
// so the old version can be retired with min_decryption_version. Multi mode
// names the tenant; single mode rewraps the installation's key. The data keys
// are unchanged, so the Node may keep running. Output and errors name no
// tenant.
func runLocalTenantKeyRewrap(ctx context.Context, id *tenant.ID, stdout io.Writer) error {
	repository, target, keys, err := openTenantKeyOperation(ctx, "rewrap", id)
	if err != nil {
		return err
	}
	defer repository.Close()
	return rewrapTenantKey(ctx, keys, target, stdout)
}

// runLocalTenantKeyRotate is `operations tenant-key rotate [--tenant ID]`
// (SEC-5): it replaces a tenant's data key with a fresh one and reseals the
// tenant's secrets and content under it (rotateTenantDataKey). The Node keeps
// running; every process must run a release that knows key versions (0104).
func runLocalTenantKeyRotate(ctx context.Context, id *tenant.ID, stdout io.Writer) error {
	repository, target, keys, err := openTenantKeyOperation(ctx, "rotate", id)
	if err != nil {
		return err
	}
	defer repository.Close()
	defer keys.Forget(target)
	repository.SetContentSealer(contentseal.New(keys, repository.TenantOf))
	return rotateTenantDataKey(ctx, keys, repository, target, stdout, sleepWithContext)
}

// tenantKeyRotationPropagation is how long after a rotation the reseal of
// content waits, so no process still seals with the replaced key
// (tenantkeys.RotationPropagation); a variable so tests can shorten it.
var tenantKeyRotationPropagation = tenantkeys.RotationPropagation

// rotateTenantDataKey rotates the tenant's data key and reseals under it, in
// an order that is safe to stop and run again at any step:
//
//  1. RotateTenantKey stores a fresh key as the next version, keeping the
//     replaced one as the previous key (a rotation already under way is
//     resumed, not rotated again).
//  2. The tenant's secret store is opened under both keys and rotated to
//     the new version: every secret is rewrapped. A running process whose
//     store holds only the replaced key refuses secret work from here on;
//     its key check sees the new version and restarts the tenant.
//  3. It waits until tenantKeyRotationPropagation has passed since the
//     rotation, so every process seals new content under the new key.
//  4. The content backfill reseals every content row under the new version.
//  5. With nothing left under the previous key, it is retired.
//
// Output and errors name no tenant.
func rotateTenantDataKey(ctx context.Context, keys tenantkeys.Provider, repository *nodepostgres.Repository, id tenant.ID, stdout io.Writer, sleep func(context.Context, time.Duration) error) error {
	rotator, ok := keys.(tenantDataKeyRotator)
	if !ok {
		return errors.New("tenant-key rotate requires PLAINPOST_NODE_KEY_PROVIDER=openbao")
	}
	rotation, err := rotator.RotateTenantKey(ctx, id)
	if err != nil {
		return tenantKeyFailure(err)
	}
	if rotation.Started {
		_, err = fmt.Fprintf(stdout, "tenant data key rotated to version %d; resealing under it\n", rotation.Version)
	} else {
		_, err = fmt.Fprintf(stdout, "resuming the rotation to data key version %d\n", rotation.Version)
	}
	if err != nil {
		return err
	}
	tenantCtx := tenant.WithID(ctx, id)
	key, err := keys.DataKey(tenantCtx, id)
	if err != nil {
		return tenantKeyFailure(err)
	}
	if previous, has := key.Previous(); key.Version() != rotation.Version || !has || previous.Version() != rotation.PreviousVersion {
		return errors.New("the tenant's key changed during the rotation; run it again")
	}
	store, err := repository.NewSecretStore(tenantCtx, tenantkeys.MasterKeySource(key), secrets.StoreOptions{})
	if err != nil {
		return errors.New("the tenant's secret store does not open under the rotated key")
	}
	err = store.Rotate(tenantCtx, secrets.KeyVersion(rotation.Version))
	store.Close()
	if err != nil {
		return errors.New("the tenant's secrets could not be resealed; run it again")
	}
	if _, err := fmt.Fprintln(stdout, "secrets resealed under the new key"); err != nil {
		return err
	}
	since := tenantKeyRotationPropagation
	if !rotation.RotatedAt.IsZero() {
		since = time.Until(rotation.RotatedAt.Add(tenantKeyRotationPropagation))
	}
	if since > 0 {
		if _, err := fmt.Fprintf(stdout, "waiting %s for every Node process to load the new key\n", since.Round(time.Second)); err != nil {
			return err
		}
		if err := sleep(ctx, since); err != nil {
			return err
		}
	}
	backfill := &contentseal.Backfill{Store: repository, Sealer: repository.ContentSealer()}
	if err := backfill.Run(tenantCtx); err != nil {
		if errors.Is(err, contentseal.ErrRowsSkipped) {
			return fmt.Errorf("%d content rows could not be resealed; the previous key is kept (operations status counts them)", len(backfill.Skipped()))
		}
		return errors.New("the tenant's content could not be resealed; run it again")
	}
	pending, err := repository.PendingContentSeal(tenantCtx, rotation.Version)
	if err != nil {
		return errors.New("node database is unavailable")
	}
	if pending != 0 {
		return errors.New("content rows are still sealed under the previous key; run it again")
	}
	if _, err := fmt.Fprintln(stdout, "content resealed under the new key"); err != nil {
		return err
	}
	if _, err := rotator.RetirePreviousKey(ctx, id, rotation.Version); err != nil {
		return tenantKeyFailure(err)
	}
	_, err = fmt.Fprintf(stdout, "previous data key retired; the tenant's data key is version %d\n", rotation.Version)
	return err
}

// tenantKeyFailure maps a provider error onto the commands' fixed messages.
func tenantKeyFailure(err error) error {
	switch {
	case errors.Is(err, tenantkeys.ErrDestroyed):
		return errors.New("the tenant's key is destroyed")
	case errors.Is(err, tenantkeys.ErrNotProvisioned):
		return errors.New("the tenant has no key")
	case errors.Is(err, tenantkeys.ErrConflict):
		return errors.New("the tenant's key changed during the operation; run it again")
	case errors.Is(err, tenantkeys.ErrCorrupt):
		return errors.New("the tenant's wrapped key does not open")
	default:
		return errors.New("the key provider is unavailable")
	}
}

func rewrapTenantKey(ctx context.Context, keys tenantkeys.Provider, id tenant.ID, stdout io.Writer) error {
	rewrapper, ok := keys.(tenantKeyRewrapper)
	if !ok {
		return errors.New("tenant-key rewrap requires PLAINPOST_NODE_KEY_PROVIDER=openbao")
	}
	rewrapped, err := rewrapper.RewrapTenantKey(ctx, id)
	if err != nil {
		return tenantKeyFailure(err)
	}
	if rewrapped {
		_, err = fmt.Fprintln(stdout, "tenant key rewrapped under the latest Transit key version")
	} else {
		_, err = fmt.Fprintln(stdout, "tenant key already under the latest Transit key version")
	}
	return err
}
