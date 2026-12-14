package accounttrust

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

type liveKeys struct{ keys secrets.KeySet }

func (source liveKeys) LoadMasterKeys() (secrets.KeySet, error) { return source.keys, nil }

func liveKeySet(version byte) secrets.KeySet {
	var keys secrets.KeySet
	for index := range keys.Current {
		keys.Current[index] = version + byte(index)
	}
	keys.CurrentVersion = secrets.KeyVersion(version)
	return keys
}

// liveDatabase is a fully migrated Node schema on TEST_POSTGRES_URL.
type liveDatabase struct {
	pool *pgxpool.Pool
	url  string
}

func newLiveDatabase(t testing.TB) *liveDatabase {
	t.Helper()
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("node_trust_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		base.Close()
		t.Fatal(err)
	}
	separator := "?"
	if strings.Contains(url, "?") {
		separator = "&"
	}
	schemaURL := url + separator + "search_path=" + schema
	repository, err := nodepostgres.Open(ctx, schemaURL)
	if err != nil {
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	if err := repository.Migrate(ctx); err != nil {
		repository.Close()
		t.Fatal(err)
	}
	repository.Close()
	pool, err := pgxpool.New(ctx, schemaURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = base.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		base.Close()
	})
	return &liveDatabase{pool: pool, url: schemaURL}
}

func (database *liveDatabase) secretStore(t testing.TB, keys secrets.KeySet) *secrets.PostgresSecretStore {
	t.Helper()
	store, err := secrets.NewPostgresSecretStore(context.Background(), database.pool, liveKeys{keys}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

func (w *world) livePostgresStore(t testing.TB, secretStore *secrets.PostgresSecretStore) *PostgresStore {
	t.Helper()
	store, err := NewPostgresStore(secretStore, w.accountID, w.node.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestLivePostgresStoreKeepsTheStoreRules(t *testing.T) {
	database := newLiveDatabase(t)
	w := newWorld(t)
	store := w.livePostgresStore(t, database.secretStore(t, liveKeySet(1)))
	storeContract(t, w, store)
}

// TestLiveTrustChainMigrationAndEncryptedHead covers migration 0063 on a
// fully migrated schema: the head is encrypted and bound to its account and
// Node, the chain table enforces its shape, a conflicting commit rolls the
// whole write back, and the head survives a restart and a master-key
// rotation.
func TestLiveTrustChainMigrationAndEncryptedHead(t *testing.T) {
	database := newLiveDatabase(t)
	ctx := context.Background()
	for _, table := range []string{"node_trust_commits", "node_trust_head"} {
		var exists bool
		if err := database.pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists); err != nil || !exists {
			t.Fatalf("table %s exists = %v/%v", table, exists, err)
		}
	}
	var head int
	if err := database.pool.QueryRow(ctx, "SELECT max(version) FROM node_schema_migrations").Scan(&head); err != nil || head < 63 {
		t.Fatalf("migration head = %d/%v", head, err)
	}
	accountID := mustAccountID(t, "50000000-0000-4000-8000-000000000001")
	for name, statement := range map[string]string{
		"short digest":        "INSERT INTO node_trust_commits(account_id,epoch,revision,commit_digest,commit_wire) VALUES($1,1,1,'\\x01','\\x01')",
		"zero epoch":          "INSERT INTO node_trust_commits(account_id,epoch,revision,commit_digest,commit_wire) VALUES($1,0,1,decode(repeat('01',32),'hex'),'\\x01')",
		"empty commit":        "INSERT INTO node_trust_commits(account_id,epoch,revision,commit_digest,commit_wire) VALUES($1,1,1,decode(repeat('01',32),'hex'),'')",
		"short previous":      "INSERT INTO node_trust_commits(account_id,epoch,revision,commit_digest,previous_commit_digest,commit_wire) VALUES($1,1,1,decode(repeat('01',32),'hex'),'\\x02','\\x01')",
		"second head":         "INSERT INTO node_trust_head(singleton,account_id,node_id,state_revision,algorithm,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key) VALUES(false,$1,$1,1,'aes-256-gcm+hkdf-sha256-trust-head-envelope-v1',decode(repeat('01',12),'hex'),decode(repeat('01',17),'hex'),1,decode(repeat('01',12),'hex'),decode(repeat('01',48),'hex'))",
		"another algorithm":   "INSERT INTO node_trust_head(singleton,account_id,node_id,state_revision,algorithm,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key) VALUES(true,$1,$1,1,'aes-256-gcm+hkdf-sha256-current-authority-envelope-v1',decode(repeat('01',12),'hex'),decode(repeat('01',17),'hex'),1,decode(repeat('01',12),'hex'),decode(repeat('01',48),'hex'))",
		"zero state revision": "INSERT INTO node_trust_head(singleton,account_id,node_id,state_revision,algorithm,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key) VALUES(true,$1,$1,0,'aes-256-gcm+hkdf-sha256-trust-head-envelope-v1',decode(repeat('01',12),'hex'),decode(repeat('01',17),'hex'),1,decode(repeat('01',12),'hex'),decode(repeat('01',48),'hex'))",
	} {
		if _, err := database.pool.Exec(ctx, statement, accountID.String()); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}

	w := newWorld(t)
	genesis := w.genesis()
	admitB := w.admit(genesis.State, w.a, w.b)
	secretStore := database.secretStore(t, liveKeySet(1))
	store := w.livePostgresStore(t, secretStore)
	seeded := w.seedStore(store)
	var payload []byte
	if err := database.pool.QueryRow(ctx, "SELECT payload_ciphertext FROM node_trust_head WHERE singleton").Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(payload, seeded.CommitWire[:32]) || bytes.Contains(payload, []byte(headKind)) {
		t.Fatal("trust head stored in the clear")
	}

	// A conflicting commit at a held position fails the whole write.
	conflicting := cloneHead(seeded)
	conflicting.Revision = 2
	admitWire, _ := trust.EncodeTrustStateV2(admitB.State)
	conflicting.Checkpoint, conflicting.CommitWire = admitB.Checkpoint(), admitWire
	fake := Commit{Checkpoint: genesis.Checkpoint(), CommitWire: seeded.CommitWire}
	fake.Checkpoint.CommitDigest[1] ^= 1
	if _, err := store.Write(ctx, 1, conflicting, []Commit{fake}); err == nil {
		t.Fatal("conflicting commit accepted")
	}
	if loaded := mustHead(t, store); loaded.Revision != 1 {
		t.Fatalf("head after a failed write = %#v", loaded)
	}

	followed := w.writeNext(store, admitB)
	if followed.Checkpoint != admitB.Checkpoint() {
		t.Fatalf("next head = %#v", followed)
	}

	// Rotation rewraps the head; a restart on the new key reads it.
	secretStore.Close()
	rotating, err := secrets.NewPostgresSecretStore(ctx, database.pool, liveKeys{secrets.KeySet{CurrentVersion: 2, Current: liveKeySet(2).Current, PreviousVersion: 1, Previous: liveKeySet(1).Current, HasPrevious: true}}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rotating.Rotate(ctx, 2); err != nil {
		t.Fatal(err)
	}
	rotating.Close()
	var version uint64
	if err := database.pool.QueryRow(ctx, "SELECT key_version FROM node_trust_head WHERE singleton").Scan(&version); err != nil || version != 2 {
		t.Fatalf("rotated head key version = %d/%v", version, err)
	}
	restarted := w.livePostgresStore(t, database.secretStore(t, liveKeySet(2)))
	if loaded := mustHead(t, restarted); loaded.Checkpoint != followed.Checkpoint || loaded.Revision != followed.Revision {
		t.Fatalf("head after restart = %#v", loaded)
	}
	commits, err := restarted.Commits(ctx)
	if err != nil || len(commits) != 2 || commits[1].EntryWire == nil {
		t.Fatalf("commits after restart = %d/%v", len(commits), err)
	}

	// A head bound to this Node is not this account's head for another Node.
	other, _ := NewPostgresStore(database.secretStore(t, liveKeySet(2)), w.accountID, mustDeviceID(t, "50000000-0000-4000-8000-0000000000ee"))
	if _, err := other.Load(ctx); !errors.Is(err, ErrNotSeeded) {
		t.Fatalf("foreign Node load = %v", err)
	}
}

// testContentKeys is the package tests' one content key provider: every
// repository a test opens seals under it.
var testContentKeys = tenantkeystest.NewEphemeral()

// TestLivePostgresStoreKeptHeadFollowsEveryWrite: a store keeps its decoded
// head only while the stored envelope is the one it decoded. A write by
// another store over the same database (another process) is seen by the
// next Load and the next Authorize, a changed envelope is reopened, and a
// removed head is no head.
func TestLivePostgresStoreKeptHeadFollowsEveryWrite(t *testing.T) {
	database := newLiveDatabase(t)
	ctx := context.Background()
	w := newWorld(t)
	genesis := w.genesis()
	admitB := w.admit(genesis.State, w.a, w.b)
	admitC := w.admit(admitB.State, w.a, w.c)
	serving := w.livePostgresStore(t, database.secretStore(t, liveKeySet(1)))
	other := w.livePostgresStore(t, database.secretStore(t, liveKeySet(1)))
	w.seedStore(serving)
	w.writeNext(serving, admitB)
	authorizer := w.authorizer(serving)
	if _, err := authorizer.Authorize(ctx, w.candidate(w.c, 1)); !errors.Is(err, ErrRejected) {
		t.Fatalf("c before its admission = %v", err)
	}
	kept := mustHead(t, serving)
	if again := mustHead(t, serving); again.Checkpoint != kept.Checkpoint || !bytes.Equal(again.CommitWire, kept.CommitWire) {
		t.Fatal("kept head differs from the loaded one")
	}
	// Callers own what Load returns.
	again := mustHead(t, serving)
	again.CommitWire[0] ^= 1
	if mustHead(t, serving).CommitWire[0] != kept.CommitWire[0] {
		t.Fatal("a caller's change reached the kept head")
	}

	// Another process admits c: the serving store sees it at once.
	written := w.writeNext(other, admitC)
	if loaded := mustHead(t, serving); loaded.Checkpoint != written.Checkpoint || loaded.Revision != written.Revision {
		t.Fatalf("head after another store's write = %#v, want %#v", loaded.Checkpoint, written.Checkpoint)
	}
	if _, err := authorizer.Authorize(ctx, w.candidate(w.c, 1)); err != nil {
		t.Fatalf("c after its admission elsewhere = %v", err)
	}

	// A changed envelope (same revision, another nonce) is reopened, and one
	// that no longer opens fails the load instead of serving the kept head.
	var nonce []byte
	if err := database.pool.QueryRow(ctx, "SELECT payload_nonce FROM node_trust_head WHERE singleton").Scan(&nonce); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, "UPDATE node_trust_head SET payload_nonce=decode(repeat('07',12),'hex') WHERE singleton"); err != nil {
		t.Fatal(err)
	}
	if _, err := serving.Load(ctx); err == nil {
		t.Fatal("kept head served for a changed envelope")
	}
	if _, err := database.pool.Exec(ctx, "UPDATE node_trust_head SET payload_nonce=$1 WHERE singleton", nonce); err != nil {
		t.Fatal(err)
	}
	if loaded := mustHead(t, serving); loaded.Checkpoint != written.Checkpoint {
		t.Fatal("restored envelope does not load")
	}

	// No stored head is no head, kept or not.
	if _, err := database.pool.Exec(ctx, "DELETE FROM node_trust_head WHERE singleton"); err != nil {
		t.Fatal(err)
	}
	if _, err := serving.Load(ctx); !errors.Is(err, ErrNotSeeded) {
		t.Fatalf("load of a removed head = %v", err)
	}
}

// TestLiveALargeHeadIsSealedAndRead: a head past the v1 runtime's 128 KiB
// sealed bound (about 480 members) is written, sealed, kept and read back.
func TestLiveALargeHeadIsSealedAndRead(t *testing.T) {
	database := newLiveDatabase(t)
	w := newWorld(t)
	store := w.livePostgresStore(t, database.secretStore(t, liveKeySet(1)))
	w.seedStore(store)
	w.largeMembers(store, 480)
	head := mustHead(t, store)
	if len(head.CommitWire) <= 128<<10 {
		t.Fatalf("head state is only %d bytes", len(head.CommitWire))
	}
	restarted := w.livePostgresStore(t, database.secretStore(t, liveKeySet(1)))
	if loaded := mustHead(t, restarted); loaded.Checkpoint != head.Checkpoint || !bytes.Equal(loaded.CommitWire, head.CommitWire) {
		t.Fatal("the large head did not round-trip")
	}
	if _, _, ok := VerifyHeadMembers(head.CommitWire, w.accountID, w.node.NodeID, w.node.SigningPublic(), w.node.AgreementPublic()); !ok {
		t.Fatal("the large head does not verify")
	}
}
