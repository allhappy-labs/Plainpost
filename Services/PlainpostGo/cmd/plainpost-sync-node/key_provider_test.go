package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
)

// The file provider's secret-store master keys are exactly the ones today's
// FileMasterKeySource reads, current and previous; multi mode refuses it.
func TestFileProviderAssemblyIsTodaysSecretStore(t *testing.T) {
	ctx := context.Background()
	directory := t.TempDir()
	current, previous := filepath.Join(directory, "current"), filepath.Join(directory, "previous")
	writeStartupKey(t, current, startupKey(3))
	writeStartupKey(t, previous, startupKey(4))
	for _, provider := range []string{"", config.KeyProviderFile} {
		cfg := config.Config{KeyProvider: provider, MasterKeyFile: current, MasterKeyVersion: 7, PreviousMasterKeyFile: previous, PreviousMasterKeyVersion: 6}
		keys, err := newKeyProvider(ctx, cfg, nil)
		if err != nil {
			t.Fatalf("newKeyProvider(%q) = %v", provider, err)
		}
		source, err := masterKeySourceFor(ctx, keys, tenant.NewID())
		if err != nil {
			t.Fatal(err)
		}
		got, err := source.LoadMasterKeys()
		if err != nil {
			t.Fatal(err)
		}
		want, err := secrets.FileMasterKeySource{CurrentPath: current, CurrentVersion: 7, PreviousPath: previous, PreviousVersion: 6}.LoadMasterKeys()
		if err != nil {
			t.Fatal(err)
		}
		if got != want || !got.HasPrevious {
			t.Fatalf("provider %q: the data key's master keys differ from the key files'", provider)
		}
	}
	if _, err := newKeyProvider(ctx, config.Config{Tenancy: tenant.Multi, MasterKeyFile: current, MasterKeyVersion: 7}, nil); err == nil {
		t.Fatal("newKeyProvider accepted the file provider in multi mode")
	}
}

// masterKeySourceFor reports the provider's own error, which the secret
// store would otherwise mask as a generic key failure.
func TestMasterKeySourceForReportsTheProviderError(t *testing.T) {
	keys := tenantkeystest.NewEphemeral()
	id := tenant.NewID()
	if err := keys.Destroy(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := masterKeySourceFor(context.Background(), keys, id); !errors.Is(err, tenantkeys.ErrDestroyed) {
		t.Fatalf("masterKeySourceFor(destroyed) = %v, want ErrDestroyed", err)
	}
}

func TestHardenKeyMemoryRefusesUnlockedInProduction(t *testing.T) {
	err := hardenKeyMemory(true, false)
	if err == nil || err.Error() != "PLAINPOST_NODE_OPENBAO: cannot lock key memory; raise RLIMIT_MEMLOCK" {
		t.Fatalf("hardenKeyMemory(production, unlocked) = %v", err)
	}
	if err := hardenKeyMemory(false, false); err != nil {
		t.Fatalf("hardenKeyMemory(development, unlocked) = %v, want a warning only", err)
	}
	if err := hardenKeyMemory(true, true); err != nil {
		t.Fatalf("hardenKeyMemory(production, locked) = %v", err)
	}
}

func TestKeyProviderExpiredExitsTempFail(t *testing.T) {
	for _, err := range []error{errKeyProviderExpired, fmt.Errorf("sync node: %w", errKeyProviderExpired)} {
		if got := nodeExitCode(err); got != 75 {
			t.Fatalf("nodeExitCode(%v) = %d, want 75 (EX_TEMPFAIL)", err, got)
		}
	}
	if got := nodeExitCode(errors.New("other")); got != 1 {
		t.Fatalf("nodeExitCode(other) = %d, want 1", got)
	}
	// The expiry stops the process like a lost process lock: runNode's
	// restart signal accepts it.
	signal := newProcessRestartSignal()
	signal.report(errKeyProviderExpired)
	select {
	case err := <-signal:
		if !errors.Is(err, errKeyProviderExpired) {
			t.Fatalf("restart signal = %v", err)
		}
	default:
		t.Fatal("the restart signal dropped the key expiry")
	}
}

// scriptedKeys answers DataKey from a script of errors (nil: the ephemeral
// key) and counts Forget calls per tenant.
type scriptedKeys struct {
	tenantkeys.Provider
	mu      sync.Mutex
	errs    []error
	calls   int
	forgets map[tenant.ID]int
	block   chan struct{}
}

func newScriptedKeys(errs ...error) *scriptedKeys {
	return &scriptedKeys{Provider: tenantkeystest.NewEphemeral(), errs: errs, forgets: map[tenant.ID]int{}}
}

func (k *scriptedKeys) DataKey(ctx context.Context, id tenant.ID) (tenantkeys.DataKey, error) {
	k.mu.Lock()
	k.calls++
	var err error
	if len(k.errs) > 0 {
		err, k.errs = k.errs[0], k.errs[1:]
	}
	block := k.block
	k.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return tenantkeys.DataKey{}, tenantkeys.ErrUnavailable
		}
	}
	if err != nil {
		return tenantkeys.DataKey{}, err
	}
	return k.Provider.DataKey(ctx, id)
}

func (k *scriptedKeys) Forget(id tenant.ID) {
	k.mu.Lock()
	k.forgets[id]++
	k.mu.Unlock()
	k.Provider.Forget(id)
}

func (k *scriptedKeys) forgotten(id tenant.ID) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.forgets[id]
}

func (k *scriptedKeys) setErrs(errs ...error) {
	k.mu.Lock()
	k.errs = errs
	k.mu.Unlock()
}

// Single-mode start-up waits out an unavailable key with backoff (1 s
// doubling to 1 min) and fails at once on a permanent key error.
func TestInstallationKeyWaitBacksOff(t *testing.T) {
	id := tenant.NewID()
	keys := newScriptedKeys(tenantkeys.ErrUnavailable, tenantkeys.ErrUnavailable, tenantkeys.ErrUnavailable)
	var sleeps []time.Duration
	sleep := func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	if _, err := waitForInstallationKey(context.Background(), keys, id, sleep); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}; fmt.Sprint(sleeps) != fmt.Sprint(want) {
		t.Fatalf("sleeps = %v, want %v", sleeps, want)
	}
	if got := installationKeyRetry.delay(20); got != time.Minute {
		t.Fatalf("delay cap = %v, want 1m", got)
	}
	destroyed := newScriptedKeys(tenantkeys.ErrDestroyed)
	if _, err := waitForInstallationKey(context.Background(), destroyed, id, sleep); !errors.Is(err, tenantkeys.ErrDestroyed) {
		t.Fatalf("waitForInstallationKey(destroyed) = %v", err)
	}
}

// In openbao mode the single-mode watch reports errKeyProviderExpired once
// DataKey fails with an expired, destroyed or missing key. Each tick is
// bounded like a multi-mode key check.
func TestInstallationKeyWatchReportsExpiry(t *testing.T) {
	for _, cause := range []error{tenantkeys.ErrUnavailable, tenantkeys.ErrDestroyed, tenantkeys.ErrNotProvisioned} {
		keys := newScriptedKeys(nil, nil, cause)
		reported := make(chan error, 1)
		ctx, cancel := context.WithCancel(context.Background())
		go watchInstallationKey(ctx, keys, tenant.NewID(), time.Millisecond, func(err error) { reported <- err })
		select {
		case err := <-reported:
			if !errors.Is(err, errKeyProviderExpired) || !errors.Is(err, cause) {
				t.Fatalf("reported %v for %v", err, cause)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no expiry reported for %v", cause)
		}
		cancel()
	}
	if deadline := watchTickDeadline(t); deadline <= 0 || deadline > tenantKeyCheckBound {
		t.Fatalf("watch tick bound = %v, want within %v", deadline, tenantKeyCheckBound)
	}
}

// A corrupt wrapped key is not an expiry (the watch keeps running), and a
// cancelled watch returns without reporting.
func TestInstallationKeyWatchIgnoresCorruptAndCancel(t *testing.T) {
	keys := newScriptedKeys(tenantkeys.ErrCorrupt, tenantkeys.ErrCorrupt, tenantkeys.ErrCorrupt)
	reported := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchInstallationKey(ctx, keys, tenant.NewID(), time.Millisecond, func(err error) { reported <- err })
	}()
	waitForTenant(t, 5*time.Second, "several watch ticks", func() bool {
		keys.mu.Lock()
		defer keys.mu.Unlock()
		return keys.calls >= 5
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled watch did not return")
	}
	select {
	case err := <-reported:
		t.Fatalf("watch reported %v for a corrupt key or a cancel", err)
	default:
	}
	// A watch cancelled while DataKey is in flight does not report the
	// cancellation's ErrUnavailable either.
	blocked := newScriptedKeys()
	blocked.block = make(chan struct{})
	ctx, cancel = context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() {
		defer close(done)
		watchInstallationKey(ctx, blocked, tenant.NewID(), time.Millisecond, func(err error) { reported <- err })
	}()
	waitForTenant(t, 5*time.Second, "a tick in flight", func() bool {
		blocked.mu.Lock()
		defer blocked.mu.Unlock()
		return blocked.calls >= 1
	})
	cancel()
	<-done
	select {
	case err := <-reported:
		t.Fatalf("watch reported %v after its cancel", err)
	default:
	}
}

// watchTickDeadline is the time left on the context of the watch's first
// DataKey call.
func watchTickDeadline(t *testing.T) time.Duration {
	t.Helper()
	got := make(chan time.Duration, 1)
	keys := &deadlineKeys{Provider: tenantkeystest.NewEphemeral(), got: got}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchInstallationKey(ctx, keys, tenant.NewID(), time.Millisecond, func(error) {})
	select {
	case d := <-got:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("no watch tick")
		return 0
	}
}

type deadlineKeys struct {
	tenantkeys.Provider
	got chan time.Duration
}

func (k *deadlineKeys) DataKey(ctx context.Context, id tenant.ID) (tenantkeys.DataKey, error) {
	var left time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline)
	}
	select {
	case k.got <- left:
	default:
	}
	return k.Provider.DataKey(ctx, id)
}

// A key check that fails with an expired key restarts the tenant on its
// tenure (no release, no Forget); one that finds the key destroyed also
// forgets it. A lost or planned stop forgets the key; a runtime restart does
// not.
func TestTenantRegistryKeyCheckRestartsAndForgets(t *testing.T) {
	shortenTenantRestart(t)
	a := registryTestRecord(t, "a-key.tail0000.ts.net")
	b := registryTestRecord(t, "b-key.tail0000.ts.net")
	lease := newRegistryTestLease()
	nodes := &registryTestNodes{}
	keys := newScriptedKeys()
	var checksMu sync.Mutex
	checks := map[tenant.ID]error{}
	released := 0
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a, b.Origin: b}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
		settings.Release = func(context.Context, tenant.ID, nodesync.ProcessLease) error {
			released++
			return nil
		}
		settings.Forget = keys.Forget
		settings.KeyCheck = func(_ context.Context, id tenant.ID) error {
			checksMu.Lock()
			defer checksMu.Unlock()
			return checks[id]
		}
	})
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}, {Tenant: b.ID, Fence: 1}})
	registry.reconcileOnce(ctx)
	first, _ := registry.Local(a.ID)
	if first == nil {
		t.Fatal("A is not local")
	}
	// An expired key: A stops gracefully and restarts on its tenure.
	checksMu.Lock()
	checks[a.ID] = fmt.Errorf("check: %w", tenantkeys.ErrUnavailable)
	checksMu.Unlock()
	waitForTenant(t, 5*time.Second, "the key check to stop A", func() bool {
		registry.reconcileOnce(ctx)
		node, local := registry.Local(a.ID)
		return !local || node != first
	})
	registry.waitStopped(a.ID)
	if _, bLocal := registry.Local(b.ID); !bLocal {
		t.Fatal("B stopped with A's key")
	}
	if lost := nodes.lossStops(); len(lost) != 1 || lost[0] {
		t.Fatalf("stop paths = %v; want one graceful (restart) stop", lost)
	}
	if released != 0 || keys.forgotten(a.ID) != 0 {
		t.Fatalf("released = %d, forgotten = %d; an expired key keeps the tenure and the cache", released, keys.forgotten(a.ID))
	}
	checksMu.Lock()
	checks[a.ID] = nil
	checksMu.Unlock()
	var second *tenantNode
	waitForTenant(t, 5*time.Second, "A's restart on its tenure", func() bool {
		registry.reconcileOnce(ctx)
		second, _ = registry.Local(a.ID)
		return second != nil && second != first
	})
	// A runtime restart keeps the key.
	second.fail(errors.New("runtime failed"))
	var third *tenantNode
	waitForTenant(t, 5*time.Second, "A's runtime restart", func() bool {
		registry.reconcileOnce(ctx)
		third, _ = registry.Local(a.ID)
		return third != nil && third != second
	})
	if keys.forgotten(a.ID) != 0 {
		t.Fatal("a runtime restart forgot the key")
	}
	// A destroyed key forgets it.
	checksMu.Lock()
	checks[a.ID] = tenantkeys.ErrDestroyed
	checksMu.Unlock()
	waitForTenant(t, 5*time.Second, "the destroyed key to stop A and forget it", func() bool {
		registry.reconcileOnce(ctx)
		return keys.forgotten(a.ID) == 1
	})
	// A planned stop forgets B's key.
	if err := registry.Deactivate(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if keys.forgotten(b.ID) != 1 {
		t.Fatalf("B forgotten %d times after a planned stop, want 1", keys.forgotten(b.ID))
	}
}

// A lost tenure forgets the key.
func TestTenantRegistryLostStopForgetsTheKey(t *testing.T) {
	a := registryTestRecord(t, "a-lost.tail0000.ts.net")
	lease := newRegistryTestLease()
	nodes := &registryTestNodes{}
	keys := newScriptedKeys()
	holds := true
	var holdsMu sync.Mutex
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) {
			holdsMu.Lock()
			defer holdsMu.Unlock()
			return lease, holds
		}
		settings.Forget = keys.Forget
	})
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}})
	registry.reconcileOnce(ctx)
	if _, local := registry.Local(a.ID); !local {
		t.Fatal("A is not local")
	}
	holdsMu.Lock()
	holds = false
	holdsMu.Unlock()
	registry.apply(ctx, nil)
	registry.reconcileOnce(ctx)
	registry.waitStopped(a.ID)
	if lost := nodes.lossStops(); len(lost) != 1 {
		t.Fatalf("stops = %v", lost)
	}
	if keys.forgotten(a.ID) != 1 {
		t.Fatalf("forgotten = %d after a lost tenure, want 1", keys.forgotten(a.ID))
	}
}

// Key checks never block the reconcile round, and each is bounded.
func TestTenantRegistryKeyCheckNeverBlocksTheRound(t *testing.T) {
	a := registryTestRecord(t, "a-slow.tail0000.ts.net")
	lease := newRegistryTestLease()
	nodes := &registryTestNodes{}
	release := make(chan struct{})
	defer close(release)
	deadlines := make(chan bool, 4)
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
		settings.KeyCheck = func(ctx context.Context, _ tenant.ID) error {
			deadline, ok := ctx.Deadline()
			deadlines <- ok && time.Until(deadline) <= tenantKeyCheckBound
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		}
	})
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}})
	done := make(chan struct{})
	go func() {
		registry.reconcileOnce(ctx)
		registry.reconcileOnce(ctx)
		registry.reconcileOnce(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a hanging key check blocked the reconcile round")
	}
	select {
	case bounded := <-deadlines:
		if !bounded {
			t.Fatal("the key check has no bound")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no key check ran")
	}
	if len(deadlines) != 0 {
		t.Fatal("a second check started while the first was still running")
	}
}

// --- single mode, live PostgreSQL ---

func openBaoTestConfig(t *testing.T, cfg config.Config, transit *openbaotest.Transit) config.Config {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "openbao-token")
	if err := os.WriteFile(tokenFile, []byte(transit.Token()), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.KeyProvider = config.KeyProviderOpenBao
	cfg.OpenBaoAddr, cfg.OpenBaoTokenFile, cfg.OpenBaoTransitMount = transit.URL().String(), tokenFile, config.DefaultOpenBaoTransitMount
	cfg.MasterKeyFile, cfg.MasterKeyVersion, cfg.PreviousMasterKeyFile, cfg.PreviousMasterKeyVersion = "", 0, "", 0
	return cfg
}

// emptyStartupDatabase is cfg on a fresh, unmigrated schema: no secret
// store and no tenant key yet.
func emptyStartupDatabase(t *testing.T, cfg config.Config) config.Config {
	t.Helper()
	baseURL := os.Getenv("TEST_POSTGRES_URL")
	base, err := pgxpool.New(context.Background(), baseURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("node_keys_%d", time.Now().UnixNano())
	if _, err := base.Exec(context.Background(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		base.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = base.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		base.Close()
	})
	cfg.DatabaseURLFile = filepath.Join(t.TempDir(), "database-url")
	if err := os.WriteFile(cfg.DatabaseURLFile, []byte(schemaURL(t, baseURL, schema)), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func openSingleModeTestRepository(t *testing.T, cfg config.Config) *nodepostgres.Repository {
	t.Helper()
	value, err := os.ReadFile(cfg.DatabaseURLFile)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := nodepostgres.Open(context.Background(), strings.TrimSpace(string(value)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(repository.Close)
	if err := repository.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return repository
}

func TestSingleOpenBaoRefusesFileSealedDatabase(t *testing.T) {
	startup, _ := preparedStartupNode(t)
	cfg := emptyStartupDatabase(t, startup)
	ctx := context.Background()
	repository := openSingleModeTestRepository(t, cfg)
	store, err := repository.NewSecretStore(ctx, secrets.FileMasterKeySource{CurrentPath: cfg.MasterKeyFile, CurrentVersion: secrets.KeyVersion(cfg.MasterKeyVersion)}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	transit := openbaotest.NewTransit(t)
	openBao := openBaoTestConfig(t, cfg, transit)
	keys, err := newKeyProvider(ctx, openBao, repository)
	if err != nil {
		t.Fatal(err)
	}
	err = checkKeyProviderMatchesDatabase(ctx, openBao, repository, keys)
	if err == nil || err.Error() != "node secrets are sealed by the master key file; changing PLAINPOST_NODE_KEY_PROVIDER is not supported" {
		t.Fatalf("checkKeyProviderMatchesDatabase(openbao on a file database) = %v", err)
	}
	if transit.Calls("create") != 0 || transit.Calls("datakey") != 0 {
		t.Fatal("the refused start provisioned a Transit key")
	}
	// The same database still starts on the file provider.
	fileKeys, err := newKeyProvider(ctx, cfg, repository)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkKeyProviderMatchesDatabase(ctx, cfg, repository, fileKeys); err != nil {
		t.Fatalf("checkKeyProviderMatchesDatabase(file on a file database) = %v", err)
	}
}

func TestSingleFileRefusesOpenBaoSealedDatabase(t *testing.T) {
	startup, _ := preparedStartupNode(t)
	cfg := emptyStartupDatabase(t, startup)
	ctx := context.Background()
	repository := openSingleModeTestRepository(t, cfg)
	transit := openbaotest.NewTransit(t)
	openBao := openBaoTestConfig(t, cfg, transit)
	openBaoKeys, err := newKeyProvider(ctx, openBao, repository)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkKeyProviderMatchesDatabase(ctx, openBao, repository, openBaoKeys); err != nil {
		t.Fatalf("checkKeyProviderMatchesDatabase(openbao on an empty database) = %v", err)
	}
	fileKeys, err := newKeyProvider(ctx, cfg, repository)
	if err != nil {
		t.Fatal(err)
	}
	err = checkKeyProviderMatchesDatabase(ctx, cfg, repository, fileKeys)
	if err == nil || err.Error() != "node secrets are sealed by OpenBao; changing PLAINPOST_NODE_KEY_PROVIDER is not supported" {
		t.Fatalf("checkKeyProviderMatchesDatabase(file on an openbao database) = %v", err)
	}
}

func TestSingleOpenBaoCreatesInstallationKey(t *testing.T) {
	startup, _ := preparedStartupNode(t)
	cfg := emptyStartupDatabase(t, startup)
	ctx := context.Background()
	transit := openbaotest.NewTransit(t)
	openBao := openBaoTestConfig(t, cfg, transit)
	resources, err := initializeNode(ctx, openBao)
	if err != nil {
		t.Fatalf("initializeNode(openbao, empty database) = %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			resources.Close()
		}
	}()
	record, err := resources.repository.InstallationTenant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !transit.KeyExists(tenantkeys.TransitKeyName(record.ID)) {
		t.Fatal("start did not create the installation tenant's Transit key")
	}
	if err := resources.secretStore.Ready(ctx); err != nil {
		t.Fatalf("secret store under the tenant key: %v", err)
	}
	if version, err := resources.repository.ContentSealer().CurrentVersion(ctx); err != nil || version != 1 {
		t.Fatalf("content sealer version = %d, %v; want the tenant key (1)", version, err)
	}
	// A restart unwraps the same key: the secret store opens again.
	resources.Close()
	closed = true
	again, err := initializeNode(ctx, openBao)
	if err != nil {
		t.Fatalf("second initializeNode(openbao) = %v", err)
	}
	defer again.Close()
	if err := again.secretStore.Ready(ctx); err != nil {
		t.Fatalf("secret store after restart: %v", err)
	}
	if transit.Calls("create") != 1 {
		t.Fatalf("Transit creates = %d, want 1", transit.Calls("create"))
	}
}

// openBaoTestRepository is an empty single-mode database, migrated, with an
// OpenBao provider over fake Transit on clock now.
func openBaoTestProvider(t *testing.T, repository *nodepostgres.Repository, cfg config.Config, now func() time.Time) tenantkeys.Provider {
	t.Helper()
	addr, err := url.Parse(cfg.OpenBaoAddr)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := tenantkeys.NewOpenBaoProvider(tenantkeys.OpenBaoConfig{Addr: addr, Mount: cfg.OpenBaoTransitMount, TokenFile: cfg.OpenBaoTokenFile, Now: now}, repository)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// With OpenBao down, the watch keeps running while the cached key is within
// its bound, and reports the expiry once the bound passed.
func TestLiveInstallationKeyWatchWaitsForTheBound(t *testing.T) {
	startup, _ := preparedStartupNode(t)
	cfg := emptyStartupDatabase(t, startup)
	ctx := context.Background()
	repository := openSingleModeTestRepository(t, cfg)
	transit := openbaotest.NewTransit(t)
	openBao := openBaoTestConfig(t, cfg, transit)
	var clockMu sync.Mutex
	offset := time.Duration(0)
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return time.Now().Add(offset)
	}
	keys := openBaoTestProvider(t, repository, openBao, now)
	installation, err := repository.InstallationTenant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.Create(ctx, installation.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := keys.DataKey(ctx, installation.ID); err != nil {
		t.Fatal(err)
	}
	transit.SetDown(true)
	reported := make(chan error, 1)
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go watchInstallationKey(watchCtx, keys, installation.ID, 10*time.Millisecond, func(err error) { reported <- err })
	select {
	case err := <-reported:
		t.Fatalf("watch reported %v while the cached key is within its bound", err)
	case <-time.After(500 * time.Millisecond):
	}
	clockMu.Lock()
	offset = tenantkeys.CacheTTL + time.Minute
	clockMu.Unlock()
	select {
	case err := <-reported:
		if !errors.Is(err, errKeyProviderExpired) || !errors.Is(err, tenantkeys.ErrUnavailable) {
			t.Fatalf("reported %v, want the expired key", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no expiry reported past the bound")
	}
}

// A single-mode tool's throwaway provider (restore recovery runs inside the
// Node process) forgets its unwrapped key once the store is open.
func TestLiveInstallationToolForgetsItsKey(t *testing.T) {
	startup, _ := preparedStartupNode(t)
	cfg := emptyStartupDatabase(t, startup)
	ctx := context.Background()
	transit := openbaotest.NewTransit(t)
	openBao := openBaoTestConfig(t, cfg, transit)
	resources, err := initializeNode(ctx, openBao)
	if err != nil {
		t.Fatal(err)
	}
	resources.Close()
	var captured []*handleKeys
	previous := newInstallationKeyProvider
	newInstallationKeyProvider = func(ctx context.Context, cfg config.Config, repository *nodepostgres.Repository) (tenantkeys.Provider, error) {
		keys, err := previous(ctx, cfg, repository)
		if err != nil {
			return nil, err
		}
		wrapped := &handleKeys{Provider: keys}
		captured = append(captured, wrapped)
		return wrapped, nil
	}
	t.Cleanup(func() { newInstallationKeyProvider = previous })

	// The source works until release, then the key is gone.
	repository := openSingleModeTestRepository(t, openBao)
	source, release, err := installationMasterKeys(ctx, openBao, repository)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.LoadMasterKeys(); err != nil {
		t.Fatalf("LoadMasterKeys before release = %v", err)
	}
	release()
	if _, err := source.LoadMasterKeys(); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Fatalf("LoadMasterKeys after release = %v, want the key wiped", err)
	}

	// A tool run leaves its provider with nothing cached: every key handle it
	// gave out is wiped.
	_ = runInstallationIdentity(ctx, openBao, io.Discard)
	if len(captured) != 2 {
		t.Fatalf("providers built = %d, want 2", len(captured))
	}
	handles := captured[1].all()
	if len(handles) == 0 {
		t.Fatal("the tool never asked for its key")
	}
	for _, key := range handles {
		if err := key.With(func(*[32]byte) error { return nil }); !errors.Is(err, tenantkeys.ErrUnavailable) {
			t.Fatalf("the tool's provider still holds its unwrapped key (With = %v)", err)
		}
	}
}

// handleKeys records every DataKey handle it hands out.
type handleKeys struct {
	tenantkeys.Provider
	mu      sync.Mutex
	handles []tenantkeys.DataKey
}

func (k *handleKeys) DataKey(ctx context.Context, id tenant.ID) (tenantkeys.DataKey, error) {
	key, err := k.Provider.DataKey(ctx, id)
	if err == nil {
		k.mu.Lock()
		k.handles = append(k.handles, key)
		k.mu.Unlock()
	}
	return key, err
}

func (k *handleKeys) all() []tenantkeys.DataKey {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]tenantkeys.DataKey(nil), k.handles...)
}

// After the wrapped key row is lost (the key check exits with
// ErrNotProvisioned), the restart is refused as a missing tenant key, not as
// a file-sealed database.
func TestLiveSingleOpenBaoMissingTenantKeyRow(t *testing.T) {
	startup, _ := preparedStartupNode(t)
	cfg := emptyStartupDatabase(t, startup)
	ctx := context.Background()
	transit := openbaotest.NewTransit(t)
	openBao := openBaoTestConfig(t, cfg, transit)
	resources, err := initializeNode(ctx, openBao)
	if err != nil {
		t.Fatal(err)
	}
	resources.Close()
	value, err := os.ReadFile(cfg.DatabaseURLFile)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, strings.TrimSpace(string(value)))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "DELETE FROM node_tenant_keys"); err != nil {
		t.Fatal(err)
	}
	_, err = initializeNode(ctx, openBao)
	if err == nil || !strings.HasPrefix(err.Error(), keyProviderTenantKeyMissing) || !errors.Is(err, tenantkeys.ErrNotProvisioned) {
		t.Fatalf("initializeNode without the wrapped key row = %v; want the missing tenant key refusal", err)
	}
	if class := classifyStartupError(err); class != "key_not_provisioned" {
		t.Fatalf("error class = %q", class)
	}
}

// A key cached by an activation whose assembly then failed is forgotten: at
// once for a permanent failure, and, for an unavailable one (kept so the
// retry finds it), once the tenant leaves the held set with no local node. A
// tenant that leaves the held set while waiting out a restart is forgotten
// too.
func TestTenantRegistryForgetsKeyOfFailedActivation(t *testing.T) {
	a := registryTestRecord(t, "a-fail.tail0000.ts.net")
	b := registryTestRecord(t, "b-fail.tail0000.ts.net")
	c := registryTestRecord(t, "c-fail.tail0000.ts.net")
	lease := newRegistryTestLease()
	nodes := &registryTestNodes{}
	keys := newScriptedKeys()
	assembly := map[tenant.ID]error{
		a.ID: errors.New("installation state store failed"),
		b.ID: fmt.Errorf("assemble: %w", tenantkeys.ErrUnavailable),
	}
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a, b.Origin: b, c.Origin: c}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
		settings.Forget = keys.Forget
		settings.NewNode = func(ctx context.Context, dependencies tenantNodeDependencies) (*tenantNode, error) {
			id := dependencies.Record.ID
			// The secret store factory succeeds and caches the key.
			if _, err := keys.DataKey(ctx, id); err != nil {
				return nil, err
			}
			if err := assembly[id]; err != nil {
				return nil, err
			}
			return nodes.newNode(ctx, dependencies)
		}
	})
	ctx := context.Background()
	all := []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}, {Tenant: b.ID, Fence: 1}, {Tenant: c.ID, Fence: 1}}
	registry.apply(ctx, all)
	registry.reconcileOnce(ctx)
	if got := keys.forgotten(a.ID); got != 1 {
		t.Fatalf("A forgotten %d times after a failed assembly, want 1", got)
	}
	if got := keys.forgotten(b.ID); got != 0 {
		t.Fatalf("B forgotten %d times after an unavailable assembly, want 0 (its retry keeps the key)", got)
	}
	first, local := registry.Local(c.ID)
	if !local {
		t.Fatal("C is not local")
	}
	// C's runtime fails: it stops to restart on its tenure (after a 1 s
	// backoff), keeping its key.
	first.fail(errors.New("runtime failed"))
	registry.reconcileOnce(ctx)
	registry.waitStopped(c.ID)
	if _, local := registry.Local(c.ID); local {
		t.Fatal("C is still local after its restart stop")
	}
	if got := keys.forgotten(c.ID); got != 0 {
		t.Fatalf("C forgotten %d times after a runtime restart, want 0", got)
	}
	// Every lease is dropped: the tenants have no local node, so their
	// cached keys go.
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}})
	registry.reconcileOnce(ctx)
	if got := keys.forgotten(b.ID); got != 1 {
		t.Fatalf("B forgotten %d times after leaving the held set, want 1", got)
	}
	if got := keys.forgotten(c.ID); got != 1 {
		t.Fatalf("C forgotten %d times after leaving the held set, want 1", got)
	}
	registry.reconcileOnce(ctx)
	if b, c := keys.forgotten(b.ID), keys.forgotten(c.ID); b != 1 || c != 1 {
		t.Fatalf("forgotten B=%d C=%d after a second round, want 1 each", b, c)
	}
}

// In multi mode a key check that finds the wrapped key corrupt ends the
// tenant too (it restarts on its tenure with backoff), so its secret store's
// copy of the key does not outlive the cache TTL. The single-mode watch still
// ignores a corrupt key.
func TestTenantRegistryKeyCheckEndsTenantOnCorruptKey(t *testing.T) {
	if keyEndsTenant(tenantkeys.ErrCorrupt) {
		t.Fatal("the single-mode watch now ends on a corrupt key")
	}
	a := registryTestRecord(t, "a-corrupt.tail0000.ts.net")
	lease := newRegistryTestLease()
	nodes := &registryTestNodes{}
	var checkMu sync.Mutex
	var checkErr error
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
		settings.KeyCheck = func(context.Context, tenant.ID) error {
			checkMu.Lock()
			defer checkMu.Unlock()
			return checkErr
		}
	})
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}})
	registry.reconcileOnce(ctx)
	first, _ := registry.Local(a.ID)
	if first == nil {
		t.Fatal("A is not local")
	}
	checkMu.Lock()
	checkErr = fmt.Errorf("check: %w", tenantkeys.ErrCorrupt)
	checkMu.Unlock()
	waitForTenant(t, 5*time.Second, "the corrupt key to stop A", func() bool {
		registry.reconcileOnce(ctx)
		node, local := registry.Local(a.ID)
		return !local || node != first
	})
	registry.waitStopped(a.ID)
	if lost := nodes.lossStops(); len(lost) != 1 || lost[0] {
		t.Fatalf("stop paths = %v; want one graceful (restart) stop", lost)
	}
}

// A round's key checks run a few at a time, not one goroutine per tenant at
// once: each check that is due its destroyed-state read takes a pool
// connection, and a round owes hundreds of them at scale. Every tenant is
// still checked.
func TestTenantRegistryKeyChecksRunAFewAtATime(t *testing.T) {
	const tenants = 12
	directory := registryTestDirectory{}
	var claims []nodepostgres.TenantRuntimeClaim
	for i := range tenants {
		record := registryTestRecord(t, fmt.Sprintf("k%02d.tail0000.ts.net", i))
		directory[record.Origin] = record
		claims = append(claims, nodepostgres.TenantRuntimeClaim{Tenant: record.ID, Fence: 1})
	}
	lease := newRegistryTestLease()
	nodes := &registryTestNodes{}
	var mu sync.Mutex
	running, most := 0, 0
	checked := map[tenant.ID]bool{}
	registry := newRegistryForTest(t, directory, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
		settings.KeyCheck = func(_ context.Context, id tenant.ID) error {
			mu.Lock()
			running++
			most = max(most, running)
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			running--
			checked[id] = true
			mu.Unlock()
			return nil
		}
	})
	ctx := context.Background()
	registry.apply(ctx, claims)
	registry.reconcileOnce(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		done := len(checked)
		mu.Unlock()
		if done == tenants {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d tenants checked", done, tenants)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if most > tenantKeyChecksAtOnce || most < 2 {
		t.Fatalf("at most %d key checks ran at once, want 2..%d", most, tenantKeyChecksAtOnce)
	}
}
