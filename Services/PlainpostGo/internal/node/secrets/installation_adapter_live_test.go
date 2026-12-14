package secrets_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type adapterKeySource struct{ keys secrets.KeySet }

func (source adapterKeySource) LoadMasterKeys() (secrets.KeySet, error) { return source.keys, nil }

func TestLiveInstallationAdapterPersistsStateAndRotationMatrix(t *testing.T) {
	pool := liveAdapterPool(t)
	keys1 := adapterKeys(1, 0)
	store, err := secrets.NewPostgresSecretStore(context.Background(), pool, adapterKeySource{keys1}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := enrollment.NewPostgresInstallationStateStore(store)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := adapter.LoadOrInitialize(context.Background())
	if err != nil || ready.Revision != 1 || ready.Bootstrap != nil || ready.Active != nil || ready.Identity.SetupSeed == [32]byte{} {
		t.Fatalf("identity-ready = %#v, %v", ready, err)
	}
	firstIdentity := ready.Identity
	restarted, err := adapter.LoadOrInitialize(context.Background())
	if err != nil || restarted.Identity != firstIdentity || restarted.Revision != 1 {
		t.Fatalf("stable restart = %#v, %v", restarted, err)
	}
	binding := adapterBinding(firstIdentity)
	state, err := adapter.BindBootstrap(context.Background(), 1, binding)
	if err != nil || state.Bootstrap == nil || state.Identity != firstIdentity || state.Revision != 2 {
		t.Fatalf("bootstrap bind = %#v, %v", state, err)
	}
	other := binding
	other.CapabilityID[0] ^= 1
	if _, err := adapter.BindBootstrap(context.Background(), 2, other); err != enrollment.ErrConflict {
		t.Fatalf("second bootstrap bind = %v", err)
	}
	store.Close()
	store, err = secrets.NewPostgresSecretStore(context.Background(), pool, adapterKeySource{keys1}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	adapter, _ = enrollment.NewPostgresInstallationStateStore(store)
	state, err = adapter.LoadOrInitialize(context.Background())
	if err != nil || state.Bootstrap == nil || *state.Bootstrap != binding || state.Identity != firstIdentity || state.Revision != 2 {
		t.Fatalf("bound restart = %#v, %v", state, err)
	}
	accountID, err := identity.ParseAccountID("55555555-5555-4555-8555-555555555555")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), "INSERT INTO node_accounts(id) VALUES($1)", accountID.String()); err != nil {
		t.Fatal(err)
	}
	ref, err := secrets.NewAccountSecretRef(accountID, secrets.SecretKindNodeSigningPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	key[31] = 1
	if err := store.Put(context.Background(), ref, key); err != nil {
		t.Fatal(err)
	}
	store.Close()
	store, err = secrets.NewPostgresSecretStore(context.Background(), pool, adapterKeySource{adapterKeys(2, 1)}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Rotate(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	var stateName string
	var oldRows int
	if err := pool.QueryRow(context.Background(), "SELECT state FROM node_secret_key_state WHERE singleton").Scan(&stateName); err != nil || stateName != "stable" {
		t.Fatalf("stable rotation state = %q, %v", stateName, err)
	}
	if err := pool.QueryRow(context.Background(), "SELECT (SELECT count(*) FROM node_secrets WHERE key_version=1) + (SELECT count(*) FROM node_installation_state WHERE key_version=1)").Scan(&oldRows); err != nil {
		t.Fatal(err)
	}
	if oldRows != 0 {
		t.Fatalf("predecessor rows after stable promotion = %d", oldRows)
	}
	store.Close()
	store, err = secrets.NewPostgresSecretStore(context.Background(), pool, adapterKeySource{adapterKeys(2, 0)}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	adapter, _ = enrollment.NewPostgresInstallationStateStore(store)
	state, err = adapter.LoadOrInitialize(context.Background())
	if err != nil || state.Bootstrap == nil || *state.Bootstrap != binding || state.Identity != firstIdentity {
		t.Fatalf("retired predecessor restart = %#v, %v", state, err)
	}
	if _, err := pool.Exec(context.Background(), "UPDATE node_installation_state SET payload_ciphertext=payload_ciphertext || decode('00','hex')"); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.LoadOrInitialize(context.Background()); err != secrets.ErrCorrupt {
		t.Fatalf("semantic/structural corruption = %v", err)
	}
}

func TestLiveInstallationAdapterRotatesEachCurrentState(t *testing.T) {
	for _, phase := range []string{"identity_ready", "bound"} {
		phase := phase
		t.Run(phase, func(t *testing.T) {
			pool := liveAdapterPool(t)
			store, err := secrets.NewPostgresSecretStore(context.Background(), pool, adapterKeySource{adapterKeys(1, 0)}, secrets.StoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			adapter, _ := enrollment.NewPostgresInstallationStateStore(store)
			before, err := adapter.LoadOrInitialize(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if phase == "bound" {
				before, err = adapter.BindBootstrap(context.Background(), before.Revision, adapterBinding(before.Identity))
				if err != nil {
					t.Fatal(err)
				}
			}
			store.Close()
			store, err = secrets.NewPostgresSecretStore(context.Background(), pool, adapterKeySource{adapterKeys(2, 1)}, secrets.StoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Rotate(context.Background(), 2); err != nil {
				t.Fatal(err)
			}
			var name string
			var oldRows int
			if err := pool.QueryRow(context.Background(), "SELECT state FROM node_secret_key_state WHERE singleton").Scan(&name); err != nil || name != "stable" {
				t.Fatalf("promotion = %q, %v", name, err)
			}
			if err := pool.QueryRow(context.Background(), "SELECT (SELECT count(*) FROM node_secrets WHERE key_version=1) + (SELECT count(*) FROM node_installation_state WHERE key_version=1)").Scan(&oldRows); err != nil || oldRows != 0 {
				t.Fatalf("predecessor rows = %d, %v", oldRows, err)
			}
			store.Close()
			store, err = secrets.NewPostgresSecretStore(context.Background(), pool, adapterKeySource{adapterKeys(2, 0)}, secrets.StoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			adapter, _ = enrollment.NewPostgresInstallationStateStore(store)
			after, err := adapter.LoadOrInitialize(context.Background())
			if err != nil || after.Identity != before.Identity || after.Revision != before.Revision || (after.Bootstrap != nil) != (before.Bootstrap != nil) {
				t.Fatalf("%s restart = %#v, %v", phase, after, err)
			}
		})
	}
}

func TestLiveInstallationAdapterRejectsValidEnvelopeSemanticCorruptionWithoutMutation(t *testing.T) {
	pool := liveAdapterPool(t)
	store, err := secrets.NewPostgresSecretStore(context.Background(), pool, adapterKeySource{adapterKeys(1, 0)}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	adapter, _ := enrollment.NewPostgresInstallationStateStore(store)
	state, err := adapter.LoadOrInitialize(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// This uses the existing low-level mutation API to create a valid encrypted
	// envelope with a canonical-JSON but semantically impossible plaintext.
	if _, err := store.CompareAndSwapInstallation(context.Background(), state.Revision, []byte(`{"kind":"identity_ready"}`)); err != nil {
		t.Fatal(err)
	}
	var beforeRevision uint64
	var beforeCiphertext []byte
	var beforeAccounts int
	if err := pool.QueryRow(context.Background(), "SELECT state_revision,payload_ciphertext FROM node_installation_state").Scan(&beforeRevision, &beforeCiphertext); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_accounts").Scan(&beforeAccounts); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.LoadOrInitialize(context.Background()); err != secrets.ErrCorrupt {
		t.Fatalf("semantic envelope load = %v, want ErrCorrupt", err)
	}
	var afterRevision uint64
	var afterCiphertext []byte
	var afterAccounts int
	if err := pool.QueryRow(context.Background(), "SELECT state_revision,payload_ciphertext FROM node_installation_state").Scan(&afterRevision, &afterCiphertext); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_accounts").Scan(&afterAccounts); err != nil {
		t.Fatal(err)
	}
	if beforeRevision != afterRevision || !bytes.Equal(beforeCiphertext, afterCiphertext) || beforeAccounts != afterAccounts {
		t.Fatal("failed semantic load mutated persisted state")
	}
}

// adapterBinding binds a v3 verifier to the installation identity.
func adapterBinding(value enrollment.Identity) enrollment.BootstrapState {
	return enrollment.BootstrapState{CapabilityID: enrollment.BootstrapCapabilityID{1, 2, 3}, NodeDeviceID: value.NodeID, SigningKeyDigest: sha256.Sum256(value.Public().SigningPublic)}
}

func liveAdapterPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL is required")
	}
	base, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("node_adapter_%d", time.Now().UnixNano())
	if _, err = base.Exec(context.Background(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = base.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		base.Close()
	})
	for _, name := range []string{"0001_node.sql", "0002_projection_integrity.sql", "0003_projection_bounds.sql", "0004_projection_review_hardening.sql", "0005_round3_projection_closure.sql", "0006_unconfirmed_tombstone_deadline.sql", "0007_thread_projection_cleanup.sql", "0008_secrets.sql", "0011_node_activation.sql", "0014_current_authority_state.sql", "0062_notification_session.sql", "0063_node_trust_chain.sql", "0066_central_link.sql", "0028_calendar.sql", "0070_tenants.sql", "0071_tenant_leading_keys.sql"} {
		body, err := os.ReadFile(filepath.Join("..", "postgres", "migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(context.Background(), string(body)); err != nil {
			t.Fatal(err)
		}
		if name == "0001_node.sql" {
			_, err = pool.Exec(context.Background(), "ALTER TABLE node_schema_migrations ADD COLUMN name TEXT; ALTER TABLE node_schema_migrations ADD COLUMN checksum BYTEA")
			if err != nil {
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

func adapterKeys(current, previous byte) secrets.KeySet {
	var result secrets.KeySet
	for i := range result.Current {
		result.Current[i] = current + byte(i)
	}
	result.CurrentVersion = secrets.KeyVersion(current)
	if previous != 0 {
		for i := range result.Previous {
			result.Previous[i] = previous + byte(i)
		}
		result.PreviousVersion = secrets.KeyVersion(previous)
		result.HasPrevious = true
	}
	return result
}

// Two stores stand for two processes: a write based on what was read loses to one
// that landed since.
func TestLivePutIfRevisionLosesToAWriteSinceTheRead(t *testing.T) {
	pool := liveAdapterPool(t)
	ctx := context.Background()
	open := func() *secrets.PostgresSecretStore {
		store, err := secrets.NewPostgresSecretStore(ctx, pool, adapterKeySource{adapterKeys(1, 0)}, secrets.StoreOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(store.Close)
		return store
	}
	first, second := open(), open()
	adapter, err := enrollment.NewPostgresInstallationStateStore(first)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.LoadOrInitialize(ctx); err != nil {
		t.Fatal(err)
	}
	accountID, err := identity.ParseAccountID("55555555-5555-4555-8555-555555555556")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", accountID.String()); err != nil {
		t.Fatal(err)
	}
	ref, err := secrets.NewAccountSecretRef(accountID, secrets.SecretKindNodeSigningPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	key := func(last byte) []byte {
		value := make([]byte, 32)
		value[31] = last
		return value
	}
	if err := first.PutIfRevision(ctx, ref, key(9), 0); !errors.Is(err, secrets.ErrConflict) {
		t.Fatalf("over nothing = %v", err)
	}
	if err := first.Put(ctx, ref, key(1)); err != nil {
		t.Fatal(err)
	}
	_, revision, err := first.GetRevision(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Put(ctx, ref, key(2)); err != nil {
		t.Fatal(err)
	}
	if err := first.PutIfRevision(ctx, ref, key(3), revision); !errors.Is(err, secrets.ErrConflict) {
		t.Fatalf("stale = %v", err)
	}
	stored, revision, err := first.GetRevision(ctx, ref)
	if err != nil || stored[31] != 2 {
		t.Fatalf("stored = %v, %v", stored, err)
	}
	if err := first.PutIfRevision(ctx, ref, key(4), revision); err != nil {
		t.Fatal(err)
	}
	if stored, _ := second.Get(ctx, ref); stored[31] != 4 {
		t.Fatalf("after a current write = %v", stored)
	}
}
