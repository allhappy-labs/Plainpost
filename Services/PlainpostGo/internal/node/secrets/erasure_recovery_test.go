package secrets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestErasureRecoveryCodecIsCanonicalAndRejectsTampering(t *testing.T) {
	value := ErasureRecovery{AccountID: identity.AccountID([16]byte{8}), TargetHandle: [32]byte{1}, Credential: [32]byte{2}, Generation: 3}
	wire, err := EncodeErasureRecovery(value)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeErasureRecovery(wire)
	if err != nil || got != value {
		t.Fatalf("decode exact match=%t err=%v", got == value, err)
	}
	for _, index := range []int{0, 4} {
		mutated := append([]byte(nil), wire...)
		mutated[index] ^= 1
		if _, err := DecodeErasureRecovery(mutated); err == nil {
			t.Fatalf("tamper at %d accepted", index)
		}
	}
	if _, err := DecodeErasureRecovery(wire[:len(wire)-1]); err == nil {
		t.Fatal("truncation accepted")
	}
}

func FuzzDecodeErasureRecovery(f *testing.F) {
	seed, err := EncodeErasureRecovery(ErasureRecovery{AccountID: identity.AccountID([16]byte{8}), TargetHandle: [32]byte{1}, Credential: [32]byte{2}, Generation: 3})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed)
	f.Add([]byte("PPER"))
	f.Fuzz(func(t *testing.T, wire []byte) {
		decoded, err := DecodeErasureRecovery(wire)
		if err != nil {
			return
		}
		canonical, err := EncodeErasureRecovery(decoded)
		if err != nil {
			t.Fatalf("accepted recovery is not re-encodable: %v", err)
		}
		if !bytes.Equal(canonical, wire) {
			t.Fatal("accepted non-canonical recovery wire")
		}
	})
}

func TestLiveErasureRecoveryReplacesAndReloadsExactEnvelope(t *testing.T) {
	store, _, account := liveStore(t, keys(1, 0))
	active := []byte(`{"kind":"active-v3"}`)
	record, err := store.LoadOrInitializeInstallation(context.Background(), active)
	if err != nil {
		t.Fatal(err)
	}
	recovery := ErasureRecovery{AccountID: account, TargetHandle: [32]byte{1}, Credential: [32]byte{2}, Generation: 3}
	if err := store.ReplaceInstallationDigestBoundErasureRecovery(context.Background(), record.Revision, sha256.Sum256(active), recovery); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LoadErasureRecovery(context.Background())
	if err != nil || loaded != recovery {
		t.Fatalf("recovery exact match=%t err=%v", loaded == recovery, err)
	}
	if err := store.ReplaceInstallationDigestBoundErasureRecovery(context.Background(), record.Revision, sha256.Sum256(active), recovery); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale retry = %v", err)
	}
}

func TestLiveErasureRecoveryFinalizerIsExactAndFailClosed(t *testing.T) {
	create := func(t *testing.T) (*PostgresSecretStore, *pgxpool.Pool, ErasureRecovery, [32]byte) {
		t.Helper()
		store, pool, account := liveStore(t, keys(1, 0))
		active := []byte(`{"kind":"active-v3"}`)
		record, err := store.LoadOrInitializeInstallation(context.Background(), active)
		if err != nil {
			t.Fatal(err)
		}
		recovery := ErasureRecovery{AccountID: account, TargetHandle: [32]byte{1}, Credential: [32]byte{2}, Generation: 3}
		if err := store.ReplaceInstallationDigestBoundErasureRecovery(context.Background(), record.Revision, sha256.Sum256(active), recovery); err != nil {
			t.Fatal(err)
		}
		digest, err := ErasureRecoveryDigest(recovery)
		if err != nil {
			t.Fatal(err)
		}
		return store, pool, recovery, digest
	}
	t.Run("wrong digest preserves recovery", func(t *testing.T) {
		store, _, recovery, digest := create(t)
		digest[0] ^= 1
		if err := store.FinalizeErasureRecovery(context.Background(), digest); !errors.Is(err, ErrConflict) {
			t.Fatalf("wrong digest finalization = %v", err)
		}
		loaded, err := store.LoadErasureRecovery(context.Background())
		if err != nil || loaded != recovery {
			t.Fatalf("wrong digest preserved exact recovery=%t err=%v", loaded == recovery, err)
		}
	})
	t.Run("half state fails closed", func(t *testing.T) {
		store, pool, _, digest := create(t)
		if _, err := pool.Exec(context.Background(), "DELETE FROM node_secret_key_state WHERE singleton=true"); err != nil {
			t.Fatal(err)
		}
		if err := store.FinalizeErasureRecovery(context.Background(), digest); !errors.Is(err, ErrConflict) {
			t.Fatalf("half-state finalization = %v", err)
		}
		var count int
		if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_installation_state").Scan(&count); err != nil || count != 1 {
			t.Fatalf("half-state installation count = %d, %v", count, err)
		}
	})
	t.Run("missing active key preserves both records", func(t *testing.T) {
		store, pool, recovery, digest := create(t)
		store.keys = keys(2, 0)
		if err := store.FinalizeErasureRecovery(context.Background(), digest); !errors.Is(err, ErrKeyUnavailable) {
			t.Fatalf("missing key finalization = %v", err)
		}
		// Restore the mounted-key fixture only to inspect the preserved sealed
		// row; the finalizer itself ran with the active key unavailable.
		store.keys = keys(1, 0)
		loaded, err := store.LoadErasureRecovery(context.Background())
		if err != nil || loaded != recovery {
			t.Fatalf("missing key preserved exact recovery=%t err=%v", loaded == recovery, err)
		}
		var installation, state int
		if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_installation_state").Scan(&installation); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_secret_key_state").Scan(&state); err != nil {
			t.Fatal(err)
		}
		if installation != 1 || state != 1 {
			t.Fatalf("missing key records installation/state=%d/%d", installation, state)
		}
	})
	t.Run("key-state delete rollback preserves installation", func(t *testing.T) {
		store, pool, recovery, digest := create(t)
		if _, err := pool.Exec(context.Background(), `CREATE FUNCTION fail_erasure_key_state_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'finalizer failpoint'; END $$;
			CREATE TRIGGER fail_erasure_key_state_delete BEFORE DELETE ON node_secret_key_state FOR EACH ROW EXECUTE FUNCTION fail_erasure_key_state_delete()`); err != nil {
			t.Fatal(err)
		}
		if err := store.FinalizeErasureRecovery(context.Background(), digest); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("rollback finalization = %v", err)
		}
		if _, err := pool.Exec(context.Background(), "DROP TRIGGER fail_erasure_key_state_delete ON node_secret_key_state; DROP FUNCTION fail_erasure_key_state_delete()"); err != nil {
			t.Fatal(err)
		}
		loaded, err := store.LoadErasureRecovery(context.Background())
		if err != nil || loaded != recovery {
			t.Fatalf("rollback preserved exact recovery=%t err=%v", loaded == recovery, err)
		}
	})
	t.Run("concurrent exact finalization is idempotent", func(t *testing.T) {
		store, _, _, digest := create(t)
		start := make(chan struct{})
		results := make(chan error, 2)
		var group sync.WaitGroup
		for range 2 {
			group.Add(1)
			go func() {
				defer group.Done()
				<-start
				results <- store.FinalizeErasureRecovery(context.Background(), digest)
			}()
		}
		close(start)
		group.Wait()
		first, second := <-results, <-results
		if first != nil || second != nil {
			t.Fatalf("concurrent finalization = %v, %v", first, second)
		}
	})
	t.Run("exact replay and closed store", func(t *testing.T) {
		store, _, _, digest := create(t)
		if err := store.FinalizeErasureRecovery(context.Background(), digest); err != nil {
			t.Fatal(err)
		}
		if err := store.FinalizeErasureRecovery(context.Background(), digest); err != nil {
			t.Fatalf("exact replay = %v", err)
		}
		store.Close()
		if err := store.FinalizeErasureRecovery(context.Background(), digest); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("closed finalization = %v", err)
		}
	})
}
