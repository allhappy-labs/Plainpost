package secrets

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantdb"
)

// countingDB counts the statements and transactions a store sends.
type countingDB struct {
	tenantdb.DB
	statements, transactions atomic.Int64
}

func (db *countingDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	db.statements.Add(1)
	return db.DB.Exec(ctx, sql, args...)
}

func (db *countingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	db.statements.Add(1)
	return db.DB.Query(ctx, sql, args...)
}

func (db *countingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	db.statements.Add(1)
	return db.DB.QueryRow(ctx, sql, args...)
}

func (db *countingDB) BeginTx(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	db.transactions.Add(1)
	return db.DB.BeginTx(ctx, options)
}

func (db *countingDB) reset() { db.statements.Store(0); db.transactions.Store(0) }

// followedStore opens a second store over pool, counting what it sends, that
// keeps its state for a tenant whose notices the test drives.
func followedStore(t *testing.T, pool *pgxpool.Pool, keySet KeySet) (*PostgresSecretStore, *countingDB, *StateNotices, context.Context) {
	t.Helper()
	db := &countingDB{DB: pool}
	store, err := NewPostgresSecretStore(context.Background(), db, staticSource{keySet}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	notices := NewStateNotices()
	id := tenant.NewID()
	store.SetStateNotices(notices, id)
	return store, db, notices, tenant.WithID(context.Background(), id)
}

// allowCursorKey lifts the fixture's historical kind constraints so an
// account-scoped cursor key can be stored.
func allowCursorKey(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `DO $$
DECLARE c record;
BEGIN
  FOR c IN SELECT conname FROM pg_constraint WHERE conrelid = 'node_secrets'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%secret_kind%' LOOP
    EXECUTE format('ALTER TABLE node_secrets DROP CONSTRAINT %I', c.conname);
  END LOOP;
END $$`); err != nil {
		t.Fatal(err)
	}
}

func TestLiveKeptKeyStateIsUsedOnlyWhileNoticesAreFollowed(t *testing.T) {
	writer, pool, account := liveStore(t, keys(1, 0))
	ref := mustMailboxRef(t, account, secretMailbox(t, pool, account, 3), SecretKindProviderPassword)
	if err := writer.Put(context.Background(), ref, []byte("password")); err != nil {
		t.Fatal(err)
	}
	store, db, notices, ctx := followedStore(t, pool, keys(1, 0))
	read := func(want string) {
		t.Helper()
		value, err := store.Get(ctx, ref)
		if err != nil || string(value) != want {
			t.Fatalf("Get() = %q, %v, want %q", value, err, want)
		}
	}

	// Not following: every read loads the key state in its transaction.
	db.reset()
	read("password")
	read("password")
	if got := db.transactions.Load(); got != 2 {
		t.Fatalf("not following: %d transactions for two reads, want 2", got)
	}

	notices.StartFollowing()
	read("password") // reads and keeps the state
	db.reset()
	read("password")
	if tx, statements := db.transactions.Load(), db.statements.Load(); tx != 0 || statements != 1 {
		t.Fatalf("following: a read sent %d transactions and %d statements, want only the envelope", tx, statements)
	}

	// A notice for another tenant keeps the state; one for this tenant drops it.
	notices.Notice(tenant.NewID().String())
	db.reset()
	read("password")
	if db.transactions.Load() != 0 {
		t.Fatal("another tenant's notice dropped the kept key state")
	}
	notices.Notice(store.tenant.String())
	db.reset()
	read("password")
	if db.transactions.Load() != 1 {
		t.Fatal("the tenant's notice did not drop the kept key state")
	}

	// A context for another tenant never uses (or keeps) it.
	db.reset()
	if _, err := store.Get(tenant.WithID(context.Background(), tenant.NewID()), ref); err != nil {
		t.Fatal(err)
	}
	if db.transactions.Load() != 1 {
		t.Fatal("a context for another tenant used the kept key state")
	}

	// Losing the listen drops it.
	notices.StopFollowing()
	db.reset()
	read("password")
	read("password")
	if db.transactions.Load() != 2 {
		t.Fatal("a kept key state was used while not following")
	}
}

func TestLiveKeptKeyStateRereadsAnEnvelopeItDoesNotAccept(t *testing.T) {
	// Another process rotates the key while this store keeps the old state
	// and its notice has not arrived: the rewrapped envelope is read again
	// with the current state, not refused.
	initial, pool, account := liveStore(t, keys(1, 0))
	ref := mustMailboxRef(t, account, secretMailbox(t, pool, account, 3), SecretKindProviderPassword)
	if err := initial.Put(context.Background(), ref, []byte("password")); err != nil {
		t.Fatal(err)
	}
	initial.Close()
	store, db, notices, ctx := followedStore(t, pool, keys(2, 1))
	notices.StartFollowing()
	if _, err := store.Get(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if kept := store.keptState.Load(); kept == nil || kept.st.active != 1 {
		t.Fatalf("kept state = %+v, want active 1", kept)
	}
	other, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.Rotate(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	db.reset()
	if value, err := store.Get(ctx, ref); err != nil || string(value) != "password" {
		t.Fatalf("Get() with a stale kept state = %q, %v", value, err)
	}
	if db.transactions.Load() != 1 {
		t.Fatal("an envelope the kept state does not accept was not read again in a transaction")
	}
	if kept := store.keptState.Load(); kept == nil || kept.st.active != 2 {
		t.Fatalf("kept state after the re-read = %+v, want active 2", kept)
	}
}

func TestLiveWriteOnceEnvelopeFollowsNoticesAndKeepsNoPlaintext(t *testing.T) {
	writer, pool, account := liveStore(t, keys(1, 0))
	allowCursorKey(t, pool)
	ref := mustAccountRef(t, account, SecretKindSearchCursorAuthenticationKey)
	first := bytes.Repeat([]byte{1}, 32)
	if err := writer.Put(context.Background(), ref, first); err != nil {
		t.Fatal(err)
	}
	store, db, notices, ctx := followedStore(t, pool, keys(1, 0))
	read := func(want []byte) {
		t.Helper()
		value, err := store.GetWriteOnce(ctx, ref)
		if err != nil || !bytes.Equal(value, want) {
			t.Fatalf("GetWriteOnce() = %x, %v, want %x", value, err, want)
		}
		// The caller owns (and wipes) the value: wiping it changes nothing kept.
		clear(value)
	}
	if _, err := store.GetWriteOnce(ctx, mustAccountRef(t, account, SecretKindAttachmentBlobLocatorKey)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("GetWriteOnce(another kind) = %v, want ErrInvalid", err)
	}

	// Not following: a read each time.
	db.reset()
	read(first)
	read(first)
	if db.transactions.Load() != 2 {
		t.Fatal("not following: the envelope was kept")
	}

	notices.StartFollowing()
	read(first)
	db.reset()
	read(first)
	read(first)
	if statements := db.statements.Load() + db.transactions.Load(); statements != 0 {
		t.Fatalf("following: %d statements for kept reads, want 0", statements)
	}
	store.keptMu.Lock()
	kept := store.keptEnvelopes[ref]
	store.keptMu.Unlock()
	if bytes.Contains(kept.envelope.payloadCiphertext, first) || bytes.Contains(kept.envelope.wrappedDataKey, first) {
		t.Fatal("the kept envelope holds the plaintext")
	}

	// Another process replaces the secret: until its notice arrives the kept
	// envelope is served; the notice drops it.
	second := bytes.Repeat([]byte{2}, 32)
	if err := writer.Put(context.Background(), ref, second); err != nil {
		t.Fatal(err)
	}
	read(first)
	notices.Notice(store.tenant.String())
	read(second)

	// Its own write drops it at once.
	third := bytes.Repeat([]byte{3}, 32)
	if err := store.Put(ctx, ref, third); err != nil {
		t.Fatal(err)
	}
	read(third)
	if err := store.Delete(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetWriteOnce(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetWriteOnce() after Delete = %v, want ErrNotFound", err)
	}
	if err := writer.Put(context.Background(), ref, first); err != nil {
		t.Fatal(err)
	}
	read(first)

	// Close drops what it kept.
	store.Close()
	store.keptMu.Lock()
	left := len(store.keptEnvelopes)
	store.keptMu.Unlock()
	if left != 0 || store.keptState.Load() != nil {
		t.Fatal("Close kept an envelope or a key state")
	}
}

func TestLiveAdmissionReadyFollowsNotices(t *testing.T) {
	writer, pool, account := liveStore(t, keys(1, 0))
	ref := mustMailboxRef(t, account, secretMailbox(t, pool, account, 4), SecretKindProviderOAuthCredential)
	if err := writer.Put(context.Background(), ref, []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	store, db, notices, ctx := followedStore(t, pool, keys(1, 0))
	notices.StartFollowing()
	if err := store.AdmissionReady(ctx); err != nil {
		t.Fatal(err)
	}
	// Past the unfollowed one-minute reuse, a followed pass is still reused.
	store.admissionReadyUntil.Store(store.admissionReadyUntil.Load() - int64(admissionReadyReuse))
	db.reset()
	if err := store.AdmissionReady(ctx); err != nil || db.transactions.Load() != 0 {
		t.Fatalf("AdmissionReady() = %v with %d transactions, want the reused pass", err, db.transactions.Load())
	}
	// A stranded envelope another process left (in production its write
	// notifies): the notice ends the reuse.
	if _, err := pool.Exec(context.Background(), "UPDATE node_secrets SET key_version=99"); err != nil {
		t.Fatal(err)
	}
	if err := store.AdmissionReady(ctx); err != nil {
		t.Fatalf("AdmissionReady() before the notice = %v, want the reused pass", err)
	}
	notices.Notice(store.tenant.String())
	if err := store.AdmissionReady(ctx); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("AdmissionReady() after the notice = %v, want ErrCorrupt", err)
	}
	if _, err := pool.Exec(context.Background(), "UPDATE node_secrets SET key_version=1"); err != nil {
		t.Fatal(err)
	}
	if err := store.AdmissionReady(ctx); err != nil {
		t.Fatal(err)
	}
	// Losing the listen ends the followed reuse too.
	notices.StopFollowing()
	if _, err := pool.Exec(context.Background(), "UPDATE node_secrets SET key_version=99"); err != nil {
		t.Fatal(err)
	}
	if err := store.AdmissionReady(ctx); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("AdmissionReady() after the listen was lost = %v, want ErrCorrupt", err)
	}
}

// TestKeyStateFollowLivesAreSpread: each keep draws its own life in
// [keyStateFollowMin, keyStateFollowMin+keyStateFollowSpread), so the stores
// a process activated together do not all read again in the same second.
func TestKeyStateFollowLivesAreSpread(t *testing.T) {
	seen := map[time.Duration]bool{}
	lowest, highest := time.Duration(1<<62), time.Duration(0)
	for range 1000 {
		ttl := keyStateFollowTTL()
		if ttl < keyStateFollowMin || ttl >= keyStateFollowMin+keyStateFollowSpread {
			t.Fatalf("life %v outside [%v, %v)", ttl, keyStateFollowMin, keyStateFollowMin+keyStateFollowSpread)
		}
		seen[ttl.Truncate(time.Second)] = true
		lowest, highest = min(lowest, ttl), max(highest, ttl)
	}
	if len(seen) < 100 || highest-lowest < keyStateFollowSpread/2 {
		t.Fatalf("lives not spread: %d distinct seconds over %v", len(seen), highest-lowest)
	}
}
