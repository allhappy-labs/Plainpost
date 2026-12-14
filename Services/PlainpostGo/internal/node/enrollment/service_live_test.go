package enrollment

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodeenrollment"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type liveActivationKeySource struct{ keys secrets.KeySet }

func (source liveActivationKeySource) LoadMasterKeys() (secrets.KeySet, error) {
	return source.keys, nil
}

// activateLiveGenesis binds a v3 verifier to the installation and activates
// it with the owner's genesis (activation v4).
func activateLiveGenesis(t *testing.T, installation *PostgresInstallationStateStore) {
	t.Helper()
	state, err := installation.LoadOrInitialize(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fixture := newNodeAccountFixture(t, BootstrapPurposeGenesis)
	fixture.local = state.Identity
	verifier, _ := BootstrapCapabilityVerifier(fixture.descriptor.CapabilityID, fixture.credential.Capability[:])
	fixture.descriptor = BootstrapDescriptor{CapabilityID: fixture.descriptor.CapabilityID, CapabilityVerifier: verifier, CanonicalOrigin: nodeAccountOrigin, NodeDeviceID: state.Identity.NodeID, SigningKeyDigest: sha256.Sum256(state.Identity.Public().SigningPublic), Purpose: BootstrapPurposeGenesis}
	if _, err := installation.BindBootstrap(context.Background(), state.Revision, fixture.descriptor.Binding()); err != nil {
		t.Fatal(err)
	}
	fixture.service, err = newEnrollmentService(installation, nodeAccountOrigin, time.Now, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.activate(fixture.genesisBody(fixture.descriptor.CapabilityID, "Olha's iPhone")); err != nil {
		t.Fatalf("ActivateGenesis = %v", err)
	}
}

// A database a Central-enrolled Node (or an earlier version) wrote is refused
// with the operator's instruction, not a decode error.
func TestLivePreCleanupInstallationIsRefusedWithTheOperatorMessage(t *testing.T) {
	pool := liveActivationPool(t)
	store, err := secrets.NewPostgresSecretStore(context.Background(), pool, liveActivationKeySource{keys: liveActivationKeys()}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	identityValue, err := GenerateIdentity(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wire := preCleanupActiveDocument(t, identityValue)
	if _, err := store.LoadOrInitializeInstallation(context.Background(), wire); err != nil {
		t.Fatal(err)
	}
	installation, err := NewPostgresInstallationStateStore(store)
	if err != nil {
		t.Fatal(err)
	}
	for name, load := range map[string]func(context.Context) (InstallationState, error){"Load": installation.Load, "LoadOrInitialize": installation.LoadOrInitialize} {
		if _, err := load(context.Background()); !errors.Is(err, ErrPreCleanupInstallation) || err.Error() != ErrPreCleanupInstallation.Error() {
			t.Fatalf("%s = %v", name, err)
		}
	}
}

func TestLiveErasureRecoveryOwnerTransformsPurgesAndFinalizes(t *testing.T) {
	pool := liveActivationPool(t)
	store, err := secrets.NewPostgresSecretStore(context.Background(), pool, liveActivationKeySource{keys: liveActivationKeys()}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	installation, err := NewPostgresInstallationStateStore(store)
	if err != nil {
		t.Fatal(err)
	}
	activateLiveGenesis(t, installation)
	active, err := installation.Load(context.Background())
	if err != nil || active.Active == nil || active.Bootstrap == nil || !active.Bootstrap.Consumed {
		t.Fatalf("active installation present=%t revision=%d err=%v", active.Active != nil, active.Revision, err)
	}
	capability, err := nodeenrollment.DecodeCleanupCapability(active.Active.CleanupCapabilityWire)
	if err != nil {
		t.Fatal(err)
	}
	recoveryDigest, err := secrets.ErasureRecoveryDigest(secrets.ErasureRecovery{AccountID: capability.AccountID, TargetHandle: capability.TargetHandle, Credential: capability.CleanupCredential, Generation: capability.DeletionGeneration})
	if err != nil {
		t.Fatal(err)
	}
	wrongTarget := capability.TargetHandle
	wrongTarget[0] ^= 1
	wrongOwner, err := NewErasureRecoveryOwner(installation, &recordingErasureRootPurger{}, capability.AccountID, wrongTarget, capability.DeletionGeneration, recoveryDigest)
	if err != nil {
		t.Fatal(err)
	}
	if err := wrongOwner.PurgeAccount(context.Background(), capability.AccountID); err == nil {
		t.Fatal("wrong target transformed active installation")
	}
	stillActive, err := installation.Load(context.Background())
	if err != nil || stillActive.Active == nil || stillActive.Revision != active.Revision {
		t.Fatalf("wrong target active=%t revisionMatches=%t err=%v", stillActive.Active != nil, stillActive.Revision == active.Revision, err)
	}
	purger := &recordingErasureRootPurger{}
	owner, err := NewErasureRecoveryOwner(installation, purger, capability.AccountID, capability.TargetHandle, capability.DeletionGeneration, recoveryDigest)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.PurgeAccount(context.Background(), capability.AccountID); err != nil {
		t.Fatal(err)
	}
	if purger.calls != 1 || purger.account != capability.AccountID {
		t.Fatalf("purger calls=%d accountMatches=%t", purger.calls, purger.account == capability.AccountID)
	}
	// Model the recovery-owner side of a crash after its secrets/root effect:
	// restart bootstrap reloads PPER and retries the idempotent account purge
	// without retransforming active authority. RestoreGate outer-save failure
	// ordering is owned separately by lifecycle tests.
	restartedOwner, err := NewErasureRecoveryOwner(installation, purger, capability.AccountID, capability.TargetHandle, capability.DeletionGeneration, recoveryDigest)
	if err != nil {
		t.Fatal(err)
	}
	if err := restartedOwner.PurgeAccount(context.Background(), capability.AccountID); err != nil {
		t.Fatalf("recovery replay = %v", err)
	}
	if purger.calls != 2 {
		t.Fatalf("recovery replay purger calls=%d", purger.calls)
	}
	recovery, err := owner.LoadRecovery(context.Background())
	if err != nil || recovery.AccountID != capability.AccountID || recovery.TargetHandle != capability.TargetHandle || recovery.Generation != capability.DeletionGeneration || recovery.Credential != capability.CleanupCredential {
		t.Fatalf("recovery exact match=%t err=%v", err == nil && recovery.AccountID == capability.AccountID && recovery.TargetHandle == capability.TargetHandle && recovery.Generation == capability.DeletionGeneration && recovery.Credential == capability.CleanupCredential, err)
	}
	if err := owner.FinalizeAcknowledged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := installation.Load(context.Background()); err == nil {
		t.Fatal("finalized erasure retained the bootstrap installation")
	}
	if _, err := owner.LoadRecovery(context.Background()); err == nil {
		t.Fatal("finalized recovery reloaded")
	}
	if err := owner.FinalizeAcknowledged(context.Background()); err != nil {
		t.Fatalf("idempotent finalize = %v", err)
	}
}

// An erased Node set up again on the same database is a new Node: erasure's
// finalize deletes node_installation_state (FinalizeErasureRecovery), so the
// next start's LoadOrInitialize generates a new identity rather than reusing
// the erased one. Devices key what they queue for a Node by its Node ID (the
// core's conversation-object outbox, ConversationObjectWritesFor), so writes
// queued for the erased Node are never sent to the new one.
func TestLiveAnErasedNodeSetUpAgainGetsANewNodeID(t *testing.T) {
	pool := liveActivationPool(t)
	store, err := secrets.NewPostgresSecretStore(context.Background(), pool, liveActivationKeySource{keys: liveActivationKeys()}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	installation, err := NewPostgresInstallationStateStore(store)
	if err != nil {
		t.Fatal(err)
	}
	activateLiveGenesis(t, installation)
	erased, err := installation.Load(context.Background())
	if err != nil || erased.Active == nil {
		t.Fatalf("active installation present=%t err=%v", erased.Active != nil, err)
	}
	capability, err := nodeenrollment.DecodeCleanupCapability(erased.Active.CleanupCapabilityWire)
	if err != nil {
		t.Fatal(err)
	}
	recoveryDigest, err := secrets.ErasureRecoveryDigest(secrets.ErasureRecovery{AccountID: capability.AccountID, TargetHandle: capability.TargetHandle, Credential: capability.CleanupCredential, Generation: capability.DeletionGeneration})
	if err != nil {
		t.Fatal(err)
	}
	owner, err := NewErasureRecoveryOwner(installation, &recordingErasureRootPurger{}, capability.AccountID, capability.TargetHandle, capability.DeletionGeneration, recoveryDigest)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.PurgeAccount(context.Background(), capability.AccountID); err != nil {
		t.Fatal(err)
	}
	if err := owner.FinalizeAcknowledged(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.Close()

	// The operator sets the Node up again: a new process, the same database
	// (the erase runbook keeps the volume), whatever master key it is given.
	restarted, err := secrets.NewPostgresSecretStore(context.Background(), pool, liveActivationKeySource{keys: liveActivationKeys()}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	again, err := NewPostgresInstallationStateStore(restarted)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := again.LoadOrInitialize(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Identity.NodeID == erased.Identity.NodeID {
		t.Fatal("the Node set up again kept the erased Node's ID")
	}
	if string(fresh.Identity.Public().SigningPublic) == string(erased.Identity.Public().SigningPublic) {
		t.Fatal("the Node set up again kept the erased Node's signing key")
	}
	if fresh.Active != nil || fresh.Bootstrap != nil || fresh.Revision != 1 {
		t.Fatalf("a fresh installation is pending: active=%t bootstrap=%t revision=%d", fresh.Active != nil, fresh.Bootstrap != nil, fresh.Revision)
	}
	// The new identity is the one the Node keeps: a second start reads it back.
	reread, err := again.LoadOrInitialize(context.Background())
	if err != nil || reread.Identity.NodeID != fresh.Identity.NodeID {
		t.Fatalf("second start NodeID kept=%t err=%v", err == nil && reread.Identity.NodeID == fresh.Identity.NodeID, err)
	}
	// It activates as a new Node: a genesis on it succeeds.
	activateLiveGenesis(t, again)
}

type recordingErasureRootPurger struct {
	calls   int
	account identity.AccountID
}

func (purger *recordingErasureRootPurger) PurgeSecretsAndRoot(_ context.Context, account identity.AccountID) error {
	purger.calls++
	purger.account = account
	return nil
}

func liveActivationKeys() secrets.KeySet {
	var result secrets.KeySet
	for i := range result.Current {
		result.Current[i] = byte(i + 1)
	}
	result.CurrentVersion = 1
	return result
}

func liveActivationPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL is required")
	}
	base, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("node_activation_%d", time.Now().UnixNano())
	if _, err = base.Exec(context.Background(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = base.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		base.Close()
	})
	for _, name := range []string{"0001_node.sql", "0002_projection_integrity.sql", "0003_projection_bounds.sql", "0004_projection_review_hardening.sql", "0005_round3_projection_closure.sql", "0006_unconfirmed_tombstone_deadline.sql", "0007_thread_projection_cleanup.sql", "0008_secrets.sql", "0011_node_activation.sql", "0014_current_authority_state.sql", "0062_notification_session.sql", "0063_node_trust_chain.sql", "0066_central_link.sql", "0070_tenants.sql", "0071_tenant_leading_keys.sql"} {
		body, err := os.ReadFile(filepath.Join("..", "postgres", "migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(context.Background(), string(body)); err != nil {
			t.Fatal(err)
		}
		if name == "0001_node.sql" {
			if _, err = pool.Exec(context.Background(), "ALTER TABLE node_schema_migrations ADD COLUMN name TEXT; ALTER TABLE node_schema_migrations ADD COLUMN checksum BYTEA"); err != nil {
				t.Fatal(err)
			}
		}
	}
	// 0070 and 0071 lead every key with tenant_id; the conflict targets need
	// the installation tenant.
	if _, err = pool.Exec(context.Background(), "SELECT plainpost_installation_tenant()"); err != nil {
		t.Fatal(err)
	}
	return pool
}
