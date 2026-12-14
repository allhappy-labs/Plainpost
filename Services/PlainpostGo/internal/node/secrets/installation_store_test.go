package secrets

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestRequireSingleInstallationStateUpdateRejectsZeroOrMultipleRows(t *testing.T) {
	if err := requireSingleInstallationStateUpdate(pgconn.NewCommandTag("UPDATE 1")); err != nil {
		t.Fatalf("one-row update = %v", err)
	}
	for _, tag := range []string{"UPDATE 0", "UPDATE 2"} {
		if err := requireSingleInstallationStateUpdate(pgconn.NewCommandTag(tag)); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s = %v, want ErrConflict", tag, err)
		}
	}
}

func TestLiveInstallationStateFirstBootCASAndActivationAreAtomic(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0))
	if _, err := pool.Exec(context.Background(), "DELETE FROM node_accounts"); err != nil {
		t.Fatal(err)
	}
	first, err := store.LoadOrInitializeInstallation(context.Background(), []byte(`{"kind":"identity_ready"}`))
	if err != nil || first.Revision != 1 || !bytes.Equal(first.Plaintext, []byte(`{"kind":"identity_ready"}`)) {
		t.Fatalf("first installation state = %#v, %v", first, err)
	}
	second, err := store.LoadOrInitializeInstallation(context.Background(), []byte(`{"kind":"replacement"}`))
	if err != nil || second.Revision != 1 || !bytes.Equal(second.Plaintext, first.Plaintext) {
		t.Fatalf("restart installation state = %#v, %v", second, err)
	}
	pending, err := store.CompareAndSwapInstallation(context.Background(), 1, []byte(`{"kind":"pending"}`))
	if err != nil || pending.Revision != 2 || !bytes.Equal(pending.Plaintext, []byte(`{"kind":"pending"}`)) {
		t.Fatalf("pending CAS = %#v, %v", pending, err)
	}
	if _, err := store.CompareAndSwapInstallation(context.Background(), 1, []byte(`{"kind":"stale"}`)); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale CAS = %v, want ErrConflict", err)
	}
	for _, checkpoint := range []installationCheckpoint{afterInstallationAccountInsert, afterInstallationStateRewrite} {
		checkpoint := checkpoint
		t.Run(string(checkpoint), func(t *testing.T) {
			store.opts.installationFailpoint = func(got installationCheckpoint) error {
				if got == checkpoint {
					return errors.New("synthetic installation commit failure")
				}
				return nil
			}
			err := store.CommitInstallation(context.Background(), 2, account, []byte(`{"kind":"active"}`))
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("commit failpoint = %v, want ErrUnavailable", err)
			}
			var accounts int
			if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_accounts").Scan(&accounts); err != nil || accounts != 0 {
				t.Fatalf("failed activation account count = %d, %v", accounts, err)
			}
			current, err := store.LoadOrInitializeInstallation(context.Background(), []byte(`{"kind":"replacement"}`))
			if err != nil || current.Revision != 2 || !bytes.Equal(current.Plaintext, []byte(`{"kind":"pending"}`)) {
				t.Fatalf("failed activation state = %#v, %v", current, err)
			}
		})
	}
	store.opts.installationFailpoint = nil
	if err := store.CommitInstallation(context.Background(), 2, account, []byte(`{"kind":"active"}`)); err != nil {
		t.Fatal(err)
	}
	var accounts int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_accounts").Scan(&accounts); err != nil || accounts != 1 {
		t.Fatalf("activation account count = %d, %v", accounts, err)
	}
}

func TestLiveInstallationExactCASRejectsRevisionABA(t *testing.T) {
	store, pool, _ := liveStore(t, keys(1, 0))
	first, err := store.LoadOrInitializeInstallation(context.Background(), []byte(`{"kind":"original-one"}`))
	if err != nil {
		t.Fatal(err)
	}
	original, err := store.CompareAndSwapInstallation(context.Background(), first.Revision, []byte(`{"kind":"original-two"}`))
	if err != nil || original.Revision != 2 {
		t.Fatalf("original revision = %d, %v", original.Revision, err)
	}
	if _, err := pool.Exec(context.Background(), "DELETE FROM node_installation_state"); err != nil {
		t.Fatal(err)
	}
	replacement, err := store.LoadOrInitializeInstallation(context.Background(), []byte(`{"kind":"replacement-one"}`))
	if err != nil {
		t.Fatal(err)
	}
	replacement, err = store.CompareAndSwapInstallation(context.Background(), replacement.Revision, []byte(`{"kind":"replacement-two"}`))
	if err != nil || replacement.Revision != original.Revision {
		t.Fatalf("replacement revision = %d, want ABA revision %d: %v", replacement.Revision, original.Revision, err)
	}
	if _, err := store.CompareAndSwapInstallationExact(context.Background(), original, []byte(`{"kind":"forbidden"}`)); !errors.Is(err, ErrConflict) {
		t.Fatalf("exact CAS across revision ABA = %v, want conflict", err)
	}
	current, err := store.LoadInstallation(context.Background())
	if err != nil || !bytes.Equal(current.Plaintext, []byte(`{"kind":"replacement-two"}`)) {
		t.Fatalf("replacement changed after rejected ABA: %#v, %v", current, err)
	}
}

func TestLiveRotationRewrapsInstallationBeforeStablePromotionAndResumes(t *testing.T) {
	oldStore, pool, _ := liveStore(t, keys(1, 0))
	if _, err := oldStore.LoadOrInitializeInstallation(context.Background(), []byte(`{"kind":"identity_ready"}`)); err != nil {
		t.Fatal(err)
	}
	oldStore.Close()
	rotating, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rotating.opts.failpoint = func(checkpoint rotationCheckpoint) error {
		if checkpoint == afterFirstBatch {
			return errors.New("synthetic rotation interruption")
		}
		return nil
	}
	if err := rotating.Rotate(context.Background(), 2); err == nil {
		t.Fatal("rotation interruption unexpectedly succeeded")
	}
	rotating.Close()
	var version uint64
	var state string
	if err := pool.QueryRow(context.Background(), "SELECT key_version FROM node_installation_state").Scan(&version); err != nil || version != 2 {
		t.Fatalf("installation wrap after interruption = %d, %v", version, err)
	}
	if err := pool.QueryRow(context.Background(), "SELECT state FROM node_secret_key_state WHERE singleton").Scan(&state); err != nil || state != "rewrapping" {
		t.Fatalf("rotation state after interruption = %q, %v", state, err)
	}
	resumed, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if err := pool.QueryRow(context.Background(), "SELECT state FROM node_secret_key_state WHERE singleton").Scan(&state); err != nil || state != "stable" {
		t.Fatalf("rotation state after restart = %q, %v", state, err)
	}
	stateRecord, err := resumed.LoadOrInitializeInstallation(context.Background(), []byte(`{"kind":"replacement"}`))
	if err != nil || stateRecord.Revision != 1 || !bytes.Equal(stateRecord.Plaintext, []byte(`{"kind":"identity_ready"}`)) {
		t.Fatalf("resumed installation state = %#v, %v", stateRecord, err)
	}
}

// A store without installation state says so with ErrInstallationMissing,
// which is still an ErrUnavailable for every existing caller; a database
// failure is only ErrUnavailable.
func TestLiveLoadInstallationNamesAMissingState(t *testing.T) {
	store, _, _ := liveStore(t, keys(1, 0))
	_, err := store.LoadInstallation(context.Background())
	if !errors.Is(err, ErrInstallationMissing) || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("LoadInstallation without state = %v, want ErrInstallationMissing (an ErrUnavailable)", err)
	}
	if errors.Is(unavailable(errors.New("connection refused")), ErrInstallationMissing) {
		t.Fatal("a database failure must not read as a missing installation state")
	}
}
