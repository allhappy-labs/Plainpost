package postgres

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

type liveKeySource struct{ keys secrets.KeySet }

func (s liveKeySource) LoadMasterKeys() (secrets.KeySet, error) { return s.keys, nil }

func liveKeySet(current, previous byte) secrets.KeySet {
	set := secrets.KeySet{CurrentVersion: secrets.KeyVersion(current), Current: [32]byte(bytes.Repeat([]byte{current}, 32))}
	if previous != 0 {
		set.HasPrevious, set.PreviousVersion, set.Previous = true, secrets.KeyVersion(previous), [32]byte(bytes.Repeat([]byte{previous}, 32))
	}
	return set
}

// TestLiveSecretStoresFollowEveryProcessWrites: a store of a following
// process keeps the cursor key's envelope and its admission check, and
// another process's secret write and key rotation reach it through 0100's
// notices, without the store writing anything itself.
func TestLiveSecretStoresFollowEveryProcessWrites(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	record, err := f.runtime.CreateTenant(ctx, "https://secretnotices0000.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	tenantCtx := tenant.WithID(ctx, record.ID)
	account := mustAccountID("00000000-0000-4000-8000-0000000000a1")
	if err := f.runtime.EnsureAccount(tenantCtx, account); err != nil {
		t.Fatal(err)
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: not seen within 5 s", what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.runtime.FollowSecretNotices(ctx)
	}()
	defer func() { cancel(); <-done }()
	waitFor("following", f.runtime.SecretNotices().Following)

	store, err := f.runtime.NewSecretStore(tenantCtx, liveKeySource{liveKeySet(1, 0)}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// Another process: the migrator's repository, with its own store.
	other, err := f.owner.NewSecretStore(tenantCtx, liveKeySource{liveKeySet(1, 0)}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ref, err := secrets.NewAccountSecretRef(account, secrets.SecretKindSearchCursorAuthenticationKey)
	if err != nil {
		t.Fatal(err)
	}
	first, second := bytes.Repeat([]byte{0xa1}, 32), bytes.Repeat([]byte{0xb2}, 32)
	if err := other.Put(tenantCtx, ref, first); err != nil {
		t.Fatal(err)
	}
	read := func() []byte {
		t.Helper()
		value, err := store.GetWriteOnce(tenantCtx, ref)
		if err != nil {
			t.Fatalf("GetWriteOnce: %v", err)
		}
		return value
	}
	if got := read(); !bytes.Equal(got, first) {
		t.Fatalf("GetWriteOnce = %x, want %x", got, first)
	}
	if err := store.AdmissionReady(tenantCtx); err != nil {
		t.Fatal(err)
	}

	// The other process replaces the secret: its UPDATE notifies.
	if err := other.Put(tenantCtx, ref, second); err != nil {
		t.Fatal(err)
	}
	waitFor("the other process's secret write", func() bool { return bytes.Equal(read(), second) })

	// The other process rotates the master key to a version this store does
	// not hold: its key-state change ends the reused admission check and the
	// kept envelope.
	rotating, err := f.owner.NewSecretStore(tenantCtx, liveKeySource{liveKeySet(2, 1)}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer rotating.Close()
	if err := rotating.Rotate(tenantCtx, 2); err != nil {
		t.Fatal(err)
	}
	waitFor("the other process's rotation in admission", func() bool { return store.AdmissionReady(tenantCtx) != nil })
	if _, err := store.GetWriteOnce(tenantCtx, ref); err == nil {
		t.Fatal("GetWriteOnce opened the envelope after the rotation to a key the store does not hold")
	}
	// A store that holds the new key reads it.
	current, err := f.runtime.NewSecretStore(tenantCtx, liveKeySource{liveKeySet(2, 1)}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	if got, err := current.GetWriteOnce(tenantCtx, ref); err != nil || !bytes.Equal(got, second) {
		t.Fatalf("GetWriteOnce after the rotation = %x, %v", got, err)
	}

	// Losing the listen stops following.
	cancel()
	<-done
	done = make(chan struct{})
	close(done)
	if f.runtime.SecretNotices().Following() {
		t.Fatal("still following after the listen ended")
	}
}

// TestLiveSecretNoticesCoverEveryWriteKind sends each statement 0100 must
// notify for, as raw SQL (a tool, an erase), and sees one notice per tenant.
func TestLiveSecretNoticesCoverEveryWriteKind(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	record, err := f.runtime.CreateTenant(ctx, "https://secretnotices0001.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	tenantCtx := tenant.WithID(ctx, record.ID)
	account := mustAccountID("00000000-0000-4000-8000-0000000000a2")
	if err := f.runtime.EnsureAccount(tenantCtx, account); err != nil {
		t.Fatal(err)
	}
	listener, err := f.owner.raw.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Release()
	if _, err := listener.Exec(ctx, "LISTEN "+secretStateChannel); err != nil {
		t.Fatal(err)
	}
	expect := func(what, payload string) {
		t.Helper()
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		notification, err := listener.Conn().WaitForNotification(waitCtx)
		if err != nil {
			t.Fatalf("%s: no notice: %v", what, err)
		}
		if notification.Payload != payload {
			t.Fatalf("%s: notice %q, want %q", what, notification.Payload, payload)
		}
	}
	quiet := func(what string) {
		t.Helper()
		waitCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		if notification, err := listener.Conn().WaitForNotification(waitCtx); err == nil {
			t.Fatalf("%s: unexpected notice %q", what, notification.Payload)
		}
	}
	id := record.ID.String()
	store, err := f.runtime.NewSecretStore(tenantCtx, liveKeySource{liveKeySet(1, 0)}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ref, err := secrets.NewAccountSecretRef(account, secrets.SecretKindSearchCursorAuthenticationKey)
	if err != nil {
		t.Fatal(err)
	}
	// The store's construction inserted the key state.
	expect("key state insert", id)
	if err := store.Put(tenantCtx, ref, bytes.Repeat([]byte{1}, 32)); err != nil {
		t.Fatal(err)
	}
	quiet("a new secret")
	if err := store.Put(tenantCtx, ref, bytes.Repeat([]byte{2}, 32)); err != nil {
		t.Fatal(err)
	}
	expect("a replaced secret", id)
	if _, err := f.owner.raw.Exec(ctx, "UPDATE node_secret_key_state SET updated_at=clock_timestamp() WHERE tenant_id=$1", id); err != nil {
		t.Fatal(err)
	}
	expect("a key state update", id)
	if _, err := f.owner.raw.Exec(ctx, "DELETE FROM node_secrets WHERE tenant_id=$1", id); err != nil {
		t.Fatal(err)
	}
	expect("a secret delete", id)
	if _, err := f.owner.raw.Exec(ctx, "DELETE FROM node_secret_key_state WHERE tenant_id=$1", id); err != nil {
		t.Fatal(err)
	}
	expect("a key state delete", id)
	if _, err := f.owner.raw.Exec(ctx, "TRUNCATE node_secrets"); err != nil {
		t.Fatal(err)
	}
	expect("a truncate", "*")
}
