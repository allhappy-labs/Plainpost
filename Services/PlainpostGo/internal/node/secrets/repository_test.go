package secrets

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type staticSource struct{ keys KeySet }

func (s staticSource) LoadMasterKeys() (KeySet, error) { return s.keys, nil }

type repeatingByteReader byte

func (value repeatingByteReader) Read(dst []byte) (int, error) {
	for index := range dst {
		dst[index] = byte(value)
	}
	return len(dst), nil
}

var _ SecretStore = (*PostgresSecretStore)(nil)

func TestOpenPostgresSecretStoreReadOnlyDoesNotAdvanceKeyRotation(t *testing.T) {
	store, pool, _ := liveStore(t, keys(1, 0))
	store.Close()
	var before string
	if err := pool.QueryRow(context.Background(), "SELECT state || ':' || active_version::text || ':' || coalesce(target_version::text, '') FROM node_secret_key_state WHERE singleton").Scan(&before); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenPostgresSecretStoreReadOnly(context.Background(), pool, staticSource{keys(2, 1)})
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	var after string
	if err := pool.QueryRow(context.Background(), "SELECT state || ':' || active_version::text || ':' || coalesce(target_version::text, '') FROM node_secret_key_state WHERE singleton").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("read-only open advanced key state: before=%q after=%q", before, after)
	}
}

func TestSecretRefConstructorsRejectInvalidKindsAndScopesBeforeStoreIO(t *testing.T) {
	account, err := identity.ParseAccountID("00000000-0000-4000-8000-000000000010")
	if err != nil {
		t.Fatal(err)
	}
	mailbox := testMailbox(t, 10)
	for _, tc := range []struct {
		name string
		fn   func() error
	}{
		{name: "unknown account kind", fn: func() error { _, err := NewAccountSecretRef(account, SecretKind("unknown")); return err }},
		{name: "provider at account scope", fn: func() error { _, err := NewAccountSecretRef(account, SecretKindProviderPassword); return err }},
		{name: "identity at mailbox scope", fn: func() error {
			_, err := NewMailboxSecretRef(account, mailbox, SecretKindNodeSigningPrivateKey)
			return err
		}},
		{name: "zero account", fn: func() error {
			_, err := NewAccountSecretRef(identity.AccountID{}, SecretKindNodeSigningPrivateKey)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.fn(); !errors.Is(err, ErrInvalid) {
				t.Fatalf("constructor = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestSecretRefConstructorsAcceptEveryClosedKindAndScope(t *testing.T) {
	account, err := identity.ParseAccountID("00000000-0000-4000-8000-000000000011")
	if err != nil {
		t.Fatal(err)
	}
	mailbox := testMailbox(t, 11)
	for _, tc := range []struct {
		name string
		make func() (SecretRef, error)
	}{
		{name: "mailbox oauth", make: func() (SecretRef, error) {
			return NewMailboxSecretRef(account, mailbox, SecretKindProviderOAuthCredential)
		}},
		{name: "mailbox password", make: func() (SecretRef, error) { return NewMailboxSecretRef(account, mailbox, SecretKindProviderPassword) }},
		{name: "mailbox draft key", make: func() (SecretRef, error) { return NewMailboxSecretRef(account, mailbox, SecretKindDraftContentKey) }},
		{name: "account signing key", make: func() (SecretRef, error) { return NewAccountSecretRef(account, SecretKindNodeSigningPrivateKey) }},
		{name: "account agreement key", make: func() (SecretRef, error) { return NewAccountSecretRef(account, SecretKindNodeAgreementPrivateKey) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.make(); err != nil {
				t.Fatalf("valid closed ref = %v", err)
			}
		})
	}
}

func TestStateLoadErrorTaxonomyPreservesContextAndDatabaseAvailability(t *testing.T) {
	// This fails if a failed state query is misdiagnosed as persisted envelope
	// corruption. The operation sites share this mapping before touching keys.
	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelDeadline()
	cases := []struct {
		name  string
		err   error
		found bool
		want  error
	}{
		{name: "canceled", err: context.Canceled, found: true, want: context.Canceled},
		{name: "deadline", err: deadlineCtx.Err(), found: true, want: context.DeadlineExceeded},
		{name: "database unavailable", err: errors.New("database disconnected"), found: true, want: ErrUnavailable},
		{name: "missing state row", found: false, want: ErrCorrupt},
		{name: "impossible state row", err: errImpossibleState, found: true, want: ErrCorrupt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeStateLoad(tc.err, tc.found); !errors.Is(got, tc.want) {
				t.Fatalf("normalizeStateLoad(%v, %t) = %v, want %v", tc.err, tc.found, got, tc.want)
			}
		})
	}
}

func TestRotationBatchRetryExhaustionIncludesSerializationConflict(t *testing.T) {
	// The transaction wrapper emits errTransactionRetry for PostgreSQL SQLSTATE
	// 40001. A batch must share the nonce retry budget rather than retrying it
	// forever at the outer rotation loop.
	calls := 0
	err := retryRotationBatch(context.Background(), func() error {
		calls++
		return errTransactionRetry
	})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("retryRotationBatch() = %v, want ErrUnavailable", err)
	}
	if calls != 8 {
		t.Fatalf("serialization attempts = %d, want 8", calls)
	}
}

func TestPublicOperationErrorsNeverExposeTransactionRetry(t *testing.T) {
	if got := publicOperationError(errTransactionRetry); !errors.Is(got, ErrUnavailable) {
		t.Fatalf("public transaction retry = %v, want ErrUnavailable", got)
	}
}

type fakeSecretStore struct{ values map[SecretRef][]byte }

func (store *fakeSecretStore) Put(_ context.Context, ref SecretRef, value []byte) error {
	if store.values == nil {
		store.values = map[SecretRef][]byte{}
	}
	store.values[ref] = append([]byte(nil), value...)
	return nil
}
func (store *fakeSecretStore) Get(_ context.Context, ref SecretRef) ([]byte, error) {
	value, ok := store.values[ref]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), value...), nil
}
func (store *fakeSecretStore) Delete(_ context.Context, ref SecretRef) error {
	delete(store.values, ref)
	return nil
}
func (*fakeSecretStore) Rotate(context.Context, KeyVersion) error { return nil }

func TestSecretStoreExposesOnlyCallerOperations(t *testing.T) {
	var store SecretStore = &fakeSecretStore{}
	ref := testMailboxRef(t)
	if err := store.Put(context.Background(), ref, []byte("fake-store-value")); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Get(context.Background(), ref); err != nil || !bytes.Equal(got, []byte("fake-store-value")) {
		t.Fatalf("fake through SecretStore = %q, %v", got, err)
	}
	if err := store.Delete(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background(), ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("fake deletion = %v", err)
	}
}

func TestLivePutGetDeleteAndScopeIsolation(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0))
	mailbox := secretMailbox(t, pool, account, 1)
	ref, err := NewMailboxSecretRef(account, mailbox, SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), ref, []byte("fixture-value")); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(context.Background(), ref)
	if err != nil || !bytes.Equal(got, []byte("fixture-value")) {
		t.Fatalf("Get = %q, %v", got, err)
	}
	got[0] = 'X'
	again, err := store.Get(context.Background(), ref)
	if err != nil || !bytes.Equal(again, []byte("fixture-value")) {
		t.Fatalf("Get allocation = %q, %v", again, err)
	}
	if err := store.Put(context.Background(), ref, []byte("replacement")); err != nil {
		t.Fatal(err)
	}
	var revision uint64
	if err := pool.QueryRow(context.Background(), "SELECT secret_revision FROM node_secrets").Scan(&revision); err != nil || revision != 2 {
		t.Fatalf("revision = %d, %v", revision, err)
	}
	otherMailbox, _ := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 2), SecretKindProviderOAuthCredential)
	sameMailboxDifferentKind, _ := NewMailboxSecretRef(account, mailbox, SecretKindProviderPassword)
	accountSigning, _ := NewAccountSecretRef(account, SecretKindNodeSigningPrivateKey)
	accountAgreement, _ := NewAccountSecretRef(account, SecretKindNodeAgreementPrivateKey)
	for name, isolated := range map[string]SecretRef{
		"other mailbox":     otherMailbox,
		"same mailbox kind": sameMailboxDifferentKind,
		"account signing":   accountSigning,
		"account agreement": accountAgreement,
	} {
		if _, err := store.Get(context.Background(), isolated); !errors.Is(err, ErrNotFound) {
			t.Fatalf("isolated %s Get = %v", name, err)
		}
	}
	values := map[SecretRef][]byte{
		otherMailbox:             []byte("other-mailbox"),
		sameMailboxDifferentKind: []byte("different-kind"),
		accountSigning:           testP256Scalar(1),
		accountAgreement:         testP256Scalar(2),
	}
	for isolated, value := range values {
		if err := store.Put(context.Background(), isolated, value); err != nil {
			t.Fatalf("Put isolated secret = %v", err)
		}
	}
	if _, err := pool.Exec(context.Background(), "INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch,cursor,projection_revision) VALUES($1,$2,'inbox',1,'provider-snapshot',9)", account.String(), mailbox.Bytes()); err != nil {
		t.Fatal(err)
	}
	var providerBefore, providerAfter string
	if err := pool.QueryRow(context.Background(), "SELECT provider_mailbox_id || ':' || epoch::text || ':' || active::text || ':' || cursor || ':' || projection_revision::text FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2", account.String(), mailbox.Bytes()).Scan(&providerBefore); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background(), ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted Get = %v", err)
	}
	for isolated, value := range values {
		got, err := store.Get(context.Background(), isolated)
		if err != nil || !bytes.Equal(got, value) {
			t.Fatalf("Delete crossed secret identity boundary: got %q, %v", got, err)
		}
	}
	if err := pool.QueryRow(context.Background(), "SELECT provider_mailbox_id || ':' || epoch::text || ':' || active::text || ':' || cursor || ':' || projection_revision::text FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2", account.String(), mailbox.Bytes()).Scan(&providerAfter); err != nil {
		t.Fatal(err)
	}
	if providerAfter != providerBefore {
		t.Fatalf("secret Delete changed provider projection: before=%q after=%q", providerBefore, providerAfter)
	}
}

func TestLivePutSerializesConcurrentRevisionAndFailure(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0))
	ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 6), SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, value := range [][]byte{[]byte("concurrent-alpha"), []byte("concurrent-bravo")} {
		value := value
		go func() {
			<-start
			errs <- store.Put(context.Background(), ref, value)
		}()
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent Put() = %v", err)
		}
	}
	var revision uint64
	if err := pool.QueryRow(context.Background(), "SELECT secret_revision FROM node_secrets").Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if revision != 2 {
		t.Fatalf("concurrent revision = %d, want 2", revision)
	}
	got, err := store.Get(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte("concurrent-alpha")) && !bytes.Equal(got, []byte("concurrent-bravo")) {
		t.Fatalf("current secret = %q, want one committed value", got)
	}
	store.opts.entropy = bytes.NewReader(nil)
	if err := store.Put(context.Background(), ref, []byte("failed-third")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("failed Put() = %v, want ErrUnavailable", err)
	}
	if err := pool.QueryRow(context.Background(), "SELECT secret_revision FROM node_secrets").Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if revision != 2 {
		t.Fatalf("failed Put consumed revision %d, want 2", revision)
	}
}

func TestLivePutEnforcesExactPlaintextBounds(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0))
	ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 64), SecretKindProviderPassword)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		len  int
		want error
	}{
		{name: "empty", len: 0, want: ErrInvalid},
		{name: "minimum", len: 1},
		{name: "maximum", len: 65536},
		{name: "over maximum", len: 65537, want: ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := bytes.Repeat([]byte{'x'}, tc.len)
			err := store.Put(context.Background(), ref, value)
			if tc.want != nil {
				if !errors.Is(err, tc.want) {
					t.Fatalf("Put(%d) = %v, want %v", tc.len, err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("Put(%d) = %v", tc.len, err)
			}
			got, err := store.Get(context.Background(), ref)
			if err != nil || !bytes.Equal(got, value) {
				t.Fatalf("Get(%d) = len %d, %v", tc.len, len(got), err)
			}
		})
	}
}

func TestLiveRotateClassifiesInvalidAndConflictingTargets(t *testing.T) {
	store, _, _ := liveStore(t, keys(1, 0))
	for _, target := range []struct {
		name string
		key  KeyVersion
		want error
	}{
		{name: "zero", key: 0, want: ErrInvalid},
		{name: "maximum valid but non-next", key: ^KeyVersion(0), want: ErrConflict},
		{name: "non next", key: 2, want: ErrConflict},
	} {
		t.Run(target.name, func(t *testing.T) {
			if err := store.Rotate(context.Background(), target.key); !errors.Is(err, target.want) {
				t.Fatalf("Rotate(%d) = %v, want %v", target.key, err, target.want)
			}
		})
	}
}

func TestLivePutWipesOwnedPlaintextOnSuccessAndFailure(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0))
	ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 66), SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	caller := []byte("caller-owned-put-plaintext")
	before := append([]byte(nil), caller...)
	success := observeWipes(t, func() {
		if err := store.Put(context.Background(), ref, caller); err != nil {
			t.Fatalf("successful Put = %v", err)
		}
	})
	assertObservedWipe(t, success, wipeStorePutPlaintext)
	if !bytes.Equal(caller, before) {
		t.Fatal("successful Put modified caller plaintext")
	}
	store.opts.entropy = bytes.NewReader(nil)
	failure := observeWipes(t, func() {
		if err := store.Put(context.Background(), ref, caller); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("failed Put = %v, want ErrUnavailable", err)
		}
	})
	assertObservedWipe(t, failure, wipeStorePutPlaintext)
	if !bytes.Equal(caller, before) {
		t.Fatal("failed Put modified caller plaintext")
	}
}

func TestLiveNonceConstraintRetriesAndFailsClosed(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0))
	ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 7), SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), ref, []byte("nonce-original")); err != nil {
		t.Fatal(err)
	}
	var originalPayload, originalWrap, beforeCipher []byte
	var beforeRevision uint64
	if err := pool.QueryRow(context.Background(), "SELECT payload_nonce,wrap_nonce,payload_ciphertext,secret_revision FROM node_secrets").Scan(&originalPayload, &originalWrap, &beforeCipher, &beforeRevision); err != nil {
		t.Fatal(err)
	}

	store.opts.entropy = bytes.NewReader(append(append(append(bytes.Repeat([]byte{1}, 32), originalPayload...), bytes.Repeat([]byte{2}, 12)...), append(append(bytes.Repeat([]byte{3}, 32), bytes.Repeat([]byte{4}, 12)...), bytes.Repeat([]byte{5}, 12)...)...))
	if err := store.Put(context.Background(), ref, []byte("nonce-retry-same-row")); err != nil {
		t.Fatalf("same-row nonce retry = %v", err)
	}
	var replacementPayload, replacementWrap []byte
	if err := pool.QueryRow(context.Background(), "SELECT payload_nonce,wrap_nonce FROM node_secrets").Scan(&replacementPayload, &replacementWrap); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(replacementPayload, originalPayload) {
		t.Fatal("same-row payload nonce was reused")
	}
	preflightWrap := append([]byte(nil), replacementWrap...)
	// Keep a new payload nonce but replay the row's wrap nonce. This bypasses
	// the global payload constraint and proves the same-row preflight rejects a
	// wrapping nonce collision before an UPSERT can hide it.
	store.opts.entropy = bytes.NewReader(append(append(append(bytes.Repeat([]byte{21}, 32), bytes.Repeat([]byte{22}, 12)...), replacementWrap...), append(append(bytes.Repeat([]byte{23}, 32), bytes.Repeat([]byte{24}, 12)...), bytes.Repeat([]byte{25}, 12)...)...))
	if err := store.Put(context.Background(), ref, []byte("nonce-retry-same-row-wrap")); err != nil {
		t.Fatalf("same-row wrap nonce retry = %v", err)
	}
	if err := pool.QueryRow(context.Background(), "SELECT wrap_nonce FROM node_secrets").Scan(&replacementWrap); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(replacementWrap, preflightWrap) {
		t.Fatal("same-row wrap nonce was reused")
	}

	otherRef, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 8), SecretKindProviderPassword)
	if err != nil {
		t.Fatal(err)
	}
	store.opts.entropy = nil
	if err := store.Put(context.Background(), otherRef, []byte("other-nonce")); err != nil {
		t.Fatal(err)
	}
	var otherPayload, otherWrap []byte
	if err := pool.QueryRow(context.Background(), "SELECT payload_nonce,wrap_nonce FROM node_secrets WHERE secret_kind=$1", string(SecretKindProviderPassword)).Scan(&otherPayload, &otherWrap); err != nil {
		t.Fatal(err)
	}
	// Force each cross-row unique index independently: PostgreSQL reports only
	// one 23505 per attempt, so colliding both values would not prove both paths.
	// Each retry starts again with a new DEK and a fresh nonce pair.
	store.opts.entropy = bytes.NewReader(append(append(append(bytes.Repeat([]byte{6}, 32), otherPayload...), bytes.Repeat([]byte{26}, 12)...), append(append(bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{27}, 12)...), bytes.Repeat([]byte{28}, 12)...)...))
	if err := store.Put(context.Background(), ref, []byte("nonce-retry-cross-row-payload")); err != nil {
		t.Fatalf("cross-row payload nonce retry = %v", err)
	}
	store.opts.entropy = bytes.NewReader(append(append(append(bytes.Repeat([]byte{8}, 32), bytes.Repeat([]byte{29}, 12)...), otherWrap...), append(append(bytes.Repeat([]byte{9}, 32), bytes.Repeat([]byte{30}, 12)...), bytes.Repeat([]byte{31}, 12)...)...))
	if err := store.Put(context.Background(), ref, []byte("nonce-retry-cross-row-wrap")); err != nil {
		t.Fatalf("cross-row wrap nonce retry = %v", err)
	}

	var stablePayload, stableCipher []byte
	if err := pool.QueryRow(context.Background(), "SELECT payload_nonce,payload_ciphertext FROM node_secrets WHERE account_id=$1 AND logical_mailbox=$2 AND secret_kind=$3", account.String(), mailboxValue(ref), string(ref.kind)).Scan(&stablePayload, &stableCipher); err != nil {
		t.Fatal(err)
	}
	store.opts.entropy = &repeatingEntropy{cycle: append(append(bytes.Repeat([]byte{11}, 32), stablePayload...), bytes.Repeat([]byte{12}, 12)...)}
	if err := store.Put(context.Background(), ref, []byte("nonce-exhaustion")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("nonce exhaustion = %v, want ErrUnavailable", err)
	}
	var afterCipher []byte
	var afterRevision uint64
	if err := pool.QueryRow(context.Background(), "SELECT payload_ciphertext,secret_revision FROM node_secrets WHERE account_id=$1 AND logical_mailbox=$2 AND secret_kind=$3", account.String(), mailboxValue(ref), string(ref.kind)).Scan(&afterCipher, &afterRevision); err != nil {
		t.Fatal(err)
	}
	if afterRevision != 5 || !bytes.Equal(afterCipher, stableCipher) || bytes.Equal(afterCipher, beforeCipher) {
		t.Fatalf("nonce exhaustion changed the persisted envelope: revision=%d", afterRevision)
	}
}

func TestLiveRotationNonceConstraintRetriesAreBounded(t *testing.T) {
	// Two old-version rows rewrap with the same target nonce. PostgreSQL accepts
	// the first update then returns SQLSTATE 23505 for the second; the complete
	// batch must stop after eight retries rather than spinning until cancellation.
	oldStore, pool, account := liveStore(t, keys(1, 0))
	for _, seed := range []byte{70, 71} {
		ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, seed), SecretKindProviderOAuthCredential)
		if err != nil {
			t.Fatal(err)
		}
		if err := oldStore.Put(context.Background(), ref, []byte{seed}); err != nil {
			t.Fatal(err)
		}
	}
	before := rowsForRotation(t, pool)
	oldStore.Close()
	rotated, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{batchSize: 2, entropy: repeatingByteReader(0)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rotated.Close)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := rotated.Rotate(ctx, 2); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Rotate() = %v, want bounded ErrUnavailable", err)
	}
	after := rowsForRotation(t, pool)
	if !bytes.Equal(before, after) {
		t.Fatal("nonce retry exhaustion mutated an envelope row")
	}
}

func TestLiveGetRejectsEveryAlteredEnvelopeField(t *testing.T) {
	type expectedOutcome int
	const (
		wantCorrupt expectedOutcome = iota
		wantConstraint
	)
	for _, mutation := range []struct {
		name    string
		query   string
		outcome expectedOutcome
		code    string
		ref     func(*testing.T, *pgxpool.Pool, identity.AccountID, SecretRef) (SecretRef, error)
	}{
		{name: "algorithm", query: "UPDATE node_secrets SET algorithm='unsupported'", outcome: wantConstraint, code: "23514"},
		{name: "revision", query: "UPDATE node_secrets SET secret_revision=2", outcome: wantCorrupt},
		{name: "payload nonce", query: "UPDATE node_secrets SET payload_nonce=set_byte(payload_nonce,0,get_byte(payload_nonce,0)#1)", outcome: wantCorrupt},
		{name: "payload ciphertext", query: "UPDATE node_secrets SET payload_ciphertext=set_byte(payload_ciphertext,0,get_byte(payload_ciphertext,0)#1)", outcome: wantCorrupt},
		{name: "key version", query: "UPDATE node_secrets SET key_version=2", outcome: wantCorrupt},
		{name: "wrap nonce", query: "UPDATE node_secrets SET wrap_nonce=set_byte(wrap_nonce,0,get_byte(wrap_nonce,0)#1)", outcome: wantCorrupt},
		{name: "wrapped key", query: "UPDATE node_secrets SET wrapped_data_key=set_byte(wrapped_data_key,0,get_byte(wrapped_data_key,0)#1)", outcome: wantCorrupt},
		{name: "kind", query: "UPDATE node_secrets SET secret_kind='provider_password'", outcome: wantCorrupt, ref: func(t *testing.T, _ *pgxpool.Pool, account identity.AccountID, _ SecretRef) (SecretRef, error) {
			return NewMailboxSecretRef(account, testMailbox(t, 40), SecretKindProviderPassword)
		}},
		{name: "account", query: "UPDATE node_secrets SET account_id='00000000-0000-4000-8000-000000000041'", outcome: wantConstraint, code: "23503"},
		{name: "scope", outcome: wantCorrupt, ref: func(_ *testing.T, pool *pgxpool.Pool, account identity.AccountID, _ SecretRef) (SecretRef, error) {
			if _, err := pool.Exec(context.Background(), "UPDATE node_secrets SET scope='account',logical_mailbox=NULL,secret_kind='node_signing_private_key'"); err != nil {
				return SecretRef{}, err
			}
			return NewAccountSecretRef(account, SecretKindNodeSigningPrivateKey)
		}},
		{name: "mailbox", outcome: wantCorrupt, ref: func(t *testing.T, pool *pgxpool.Pool, account identity.AccountID, _ SecretRef) (SecretRef, error) {
			other := secretMailbox(t, pool, account, 41)
			if _, err := pool.Exec(context.Background(), "UPDATE node_secrets SET logical_mailbox=$1", other.Bytes()); err != nil {
				return SecretRef{}, err
			}
			return NewMailboxSecretRef(account, other, SecretKindProviderOAuthCredential)
		}},
		{name: "short payload nonce", query: "UPDATE node_secrets SET payload_nonce=decode(repeat('00',11),'hex')", outcome: wantConstraint, code: "23514"},
		{name: "short payload ciphertext", query: "UPDATE node_secrets SET payload_ciphertext=decode(repeat('00',16),'hex')", outcome: wantConstraint, code: "23514"},
		{name: "long payload ciphertext", query: "UPDATE node_secrets SET payload_ciphertext=decode(repeat('00',65553),'hex')", outcome: wantConstraint, code: "23514"},
		{name: "short wrap nonce", query: "UPDATE node_secrets SET wrap_nonce=decode(repeat('00',11),'hex')", outcome: wantConstraint, code: "23514"},
		{name: "short wrapped key", query: "UPDATE node_secrets SET wrapped_data_key=decode(repeat('00',47),'hex')", outcome: wantConstraint, code: "23514"},
	} {
		mutation := mutation
		t.Run(mutation.name, func(t *testing.T) {
			store, pool, account := liveStore(t, keys(1, 0))
			mailbox := secretMailbox(t, pool, account, 40)
			ref, err := NewMailboxSecretRef(account, mailbox, SecretKindProviderOAuthCredential)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Put(context.Background(), ref, []byte("altered-envelope-marker")); err != nil {
				t.Fatal(err)
			}
			target := ref
			var mutationErr error
			if mutation.query != "" {
				_, mutationErr = pool.Exec(context.Background(), mutation.query)
			}
			if mutationErr == nil && mutation.ref != nil {
				target, mutationErr = mutation.ref(t, pool, account, ref)
			}
			switch mutation.outcome {
			case wantConstraint:
				assertMigrationConstraint(t, mutationErr, mutation.code)
				return
			case wantCorrupt:
				if mutationErr != nil {
					t.Fatalf("apply %s mutation = %v, want persisted altered row", mutation.name, mutationErr)
				}
			}
			if got, err := store.Get(context.Background(), target); !errors.Is(err, ErrCorrupt) || got != nil {
				t.Fatalf("Get after %s mutation = %q, %v; want no plaintext and ErrCorrupt", mutation.name, got, err)
			}
		})
	}
}

func assertMigrationConstraint(t *testing.T, err error, wantCode string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != wantCode {
		t.Fatalf("altered row error = %v, want SQLSTATE %s", err, wantCode)
	}
}

type repeatingEntropy struct {
	cycle []byte
	off   int
}

func (reader *repeatingEntropy) Read(dst []byte) (int, error) {
	for index := range dst {
		dst[index] = reader.cycle[reader.off%len(reader.cycle)]
		reader.off++
	}
	return len(dst), nil
}

type countingEntropy struct {
	mu   sync.Mutex
	read int
}

func (reader *countingEntropy) Read(dst []byte) (int, error) {
	n, err := cryptorand.Read(dst)
	reader.mu.Lock()
	reader.read += n
	reader.mu.Unlock()
	return n, err
}

func (reader *countingEntropy) bytes() int {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	return reader.read
}

func TestLiveRotationRewrapsWithoutReencryptingPayloads(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0))
	mailbox := secretMailbox(t, pool, account, 3)
	otherMailbox := secretMailbox(t, pool, account, 4)
	refs := map[SecretRef][]byte{}
	for ref, value := range map[SecretRef][]byte{
		mustMailboxRef(t, account, mailbox, SecretKindProviderOAuthCredential): []byte("rotation-oauth"),
		mustMailboxRef(t, account, mailbox, SecretKindProviderPassword):        []byte("rotation-password"),
		mustMailboxRef(t, account, otherMailbox, SecretKindDraftContentKey):    []byte("rotation-draft"),
		mustAccountRef(t, account, SecretKindNodeSigningPrivateKey):            testP256Scalar(3),
		mustAccountRef(t, account, SecretKindNodeAgreementPrivateKey):          testP256Scalar(4),
	} {
		if err := store.Put(context.Background(), ref, value); err != nil {
			t.Fatal(err)
		}
		refs[ref] = value
	}
	payloadBefore := payloadRows(t, pool)
	wrapBefore := wrappingRows(t, pool)
	store.Close()
	store, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Rotate(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if after := payloadRows(t, pool); !samePayloadRows(payloadBefore, after) {
		t.Fatal("rotation changed a payload nonce, ciphertext, or revision")
	}
	wrapAfter := wrappingRows(t, pool)
	for id, before := range wrapBefore {
		after, ok := wrapAfter[id]
		if !ok || after.version != 2 || after.nonce == before.nonce || after.wrappedKey == before.wrappedKey {
			t.Fatalf("rotation did not rewrap row %d exactly once", id)
		}
	}
	var state string
	var active uint64
	var oldRows, newRows int
	var target *uint64
	if err := pool.QueryRow(context.Background(), "SELECT state,active_version,target_version FROM node_secret_key_state WHERE singleton").Scan(&state, &active, &target); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FILTER (WHERE key_version=1),count(*) FILTER (WHERE key_version=2) FROM node_secrets").Scan(&oldRows, &newRows); err != nil {
		t.Fatal(err)
	}
	if state != "stable" || active != 2 || target != nil || oldRows != 0 || newRows != len(refs) {
		t.Fatalf("rotation state=%s active=%d target=%v rows old/new=%d/%d", state, active, target, oldRows, newRows)
	}
	for ref, want := range refs {
		got, err := store.Get(context.Background(), ref)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("Get after rotation = %q, %v", got, err)
		}
	}
	afterFirst := rowsForRotation(t, pool)
	if err := store.Rotate(context.Background(), 2); err != nil {
		t.Fatalf("repeated Rotate = %v", err)
	}
	if afterSecond := rowsForRotation(t, pool); !bytes.Equal(afterFirst, afterSecond) {
		t.Fatal("repeated stable rotation rewrapped a row")
	}
}

func TestLiveRotationResumesAfterEveryCommittedCrashPoint(t *testing.T) {
	for _, point := range []rotationCheckpoint{afterStateBegin, afterFirstBatch, afterFinalBatch, beforeStablePromotion} {
		point := point
		t.Run(string(point), func(t *testing.T) {
			oldStore, pool, account := liveStore(t, keys(1, 0))
			refs := make([]SecretRef, 0, 3)
			for index := byte(0); index < 3; index++ {
				ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 20+index), SecretKindProviderOAuthCredential)
				if err != nil {
					t.Fatal(err)
				}
				value := []byte(fmt.Sprintf("rotation-crash-%d", index))
				if err := oldStore.Put(context.Background(), ref, value); err != nil {
					t.Fatal(err)
				}
				refs = append(refs, ref)
			}
			node, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000097")
			if err != nil {
				t.Fatal(err)
			}
			authorityPlaintext := []byte("central-link-rotation-crash-state-v1")
			if record, err := oldStore.CompareAndSwapCentralLink(context.Background(), account, node, 0, authorityPlaintext); err != nil || record.Revision != 1 || !bytes.Equal(record.Plaintext, authorityPlaintext) {
				t.Fatalf("seed bound singleton = %#v, %v", record, err)
			}
			oldStore.Close()
			crash := errors.New("simulated rotation crash")
			staged := keys(2, 1)
			store, err := NewPostgresSecretStore(context.Background(), pool, staticSource{staged}, StoreOptions{
				batchSize: 1,
				failpoint: func(checkpoint rotationCheckpoint) error {
					if checkpoint == point {
						return crash
					}
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Rotate(context.Background(), 2); !errors.Is(err, crash) {
				t.Fatalf("Rotate() at %s = %v, want crash", point, err)
			}
			store.Close()
			resumed, err := NewPostgresSecretStore(context.Background(), pool, staticSource{staged}, StoreOptions{batchSize: 1})
			if err != nil {
				t.Fatalf("resume after %s = %v", point, err)
			}
			var state string
			var active uint64
			if err := pool.QueryRow(context.Background(), "SELECT state,active_version FROM node_secret_key_state").Scan(&state, &active); err != nil {
				t.Fatal(err)
			}
			if state != "stable" || active != 2 {
				t.Fatalf("resume after %s left %s/%d, want stable/2", point, state, active)
			}
			for index, ref := range refs {
				got, err := resumed.Get(context.Background(), ref)
				if err != nil || !bytes.Equal(got, []byte(fmt.Sprintf("rotation-crash-%d", index))) {
					t.Fatalf("resume after %s Get(%d) = %q, %v", point, index, got, err)
				}
			}
			if record, found, err := resumed.LoadCentralLink(context.Background(), account, node); err != nil || !found || record.Revision != 1 || !bytes.Equal(record.Plaintext, authorityPlaintext) {
				t.Fatalf("resume after %s bound singleton = %#v, %v", point, record, err)
			}
			var authorityVersion uint64
			if err := pool.QueryRow(context.Background(), "SELECT key_version FROM node_central_link WHERE singleton").Scan(&authorityVersion); err != nil {
				t.Fatal(err)
			}
			if authorityVersion != 2 {
				t.Fatalf("resume after %s bound singleton key version = %d, want successor 2", point, authorityVersion)
			}
			var authorityRowsOnPredecessor int
			if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_central_link WHERE key_version <> $1", 2).Scan(&authorityRowsOnPredecessor); err != nil {
				t.Fatal(err)
			}
			if authorityRowsOnPredecessor != 0 {
				t.Fatalf("resume after %s left %d bound singleton row(s) on predecessor material", point, authorityRowsOnPredecessor)
			}
			resumed.Close()
			resumed, err = NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 0)}, StoreOptions{batchSize: 1})
			if err != nil {
				t.Fatalf("successor-only restart after %s = %v", point, err)
			}
			defer resumed.Close()
			if record, found, err := resumed.LoadCentralLink(context.Background(), account, node); err != nil || !found || record.Revision != 1 || !bytes.Equal(record.Plaintext, authorityPlaintext) {
				t.Fatalf("successor-only restart after %s bound singleton = %#v, %v", point, record, err)
			}
		})
	}
}

func TestLiveRotationWritesUseTargetAndDeletesRemainIdempotent(t *testing.T) {
	oldStore, pool, account := liveStore(t, keys(1, 0))
	deletedRef, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 30), SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := oldStore.Put(context.Background(), deletedRef, []byte("delete-during-rotation")); err != nil {
		t.Fatal(err)
	}
	oldStore.Close()
	pause := errors.New("pause after state commit")
	staged := keys(2, 1)
	store, err := NewPostgresSecretStore(context.Background(), pool, staticSource{staged}, StoreOptions{failpoint: func(point rotationCheckpoint) error {
		if point == afterStateBegin {
			return pause
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Rotate(context.Background(), 2); !errors.Is(err, pause) {
		t.Fatalf("Rotate() = %v, want pause", err)
	}
	newRef, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 31), SecretKindProviderPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), newRef, []byte("target-version-write")); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(context.Background(), deletedRef); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(context.Background(), deletedRef); err != nil {
		t.Fatal(err)
	}
	var version uint64
	if err := pool.QueryRow(context.Background(), "SELECT key_version FROM node_secrets WHERE secret_kind=$1", string(SecretKindProviderPassword)).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 2 {
		t.Fatalf("write during rewrapping used key version %d, want 2", version)
	}
	store.Close()
	resumed, err := NewPostgresSecretStore(context.Background(), pool, staticSource{staged}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if _, err := resumed.Get(context.Background(), deletedRef); !errors.Is(err, ErrNotFound) {
		t.Fatalf("resumed deleted secret = %v", err)
	}
	if got, err := resumed.Get(context.Background(), newRef); err != nil || !bytes.Equal(got, []byte("target-version-write")) {
		t.Fatalf("resumed target write = %q, %v", got, err)
	}
}

func TestLiveRotationRejectsMissingKeyWrongTargetAndCorruptRow(t *testing.T) {
	t.Run("missing-old-key", func(t *testing.T) {
		store, pool, _ := liveStore(t, keys(1, 0))
		store.Close()
		if _, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 0)}, StoreOptions{}); !errors.Is(err, ErrKeyUnavailable) {
			t.Fatalf("missing old key = %v", err)
		}
	})
	t.Run("wrong-target", func(t *testing.T) {
		oldStore, pool, _ := liveStore(t, keys(1, 0))
		oldStore.Close()
		store, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		for _, target := range []KeyVersion{1, 3} {
			if err := store.Rotate(context.Background(), target); !errors.Is(err, ErrConflict) {
				t.Fatalf("Rotate(%d) = %v, want ErrConflict", target, err)
			}
		}
	})
	t.Run("missing-target-key", func(t *testing.T) {
		oldStore, pool, _ := liveStore(t, keys(1, 0))
		oldStore.Close()
		staged, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
		if err != nil {
			t.Fatal(err)
		}
		stop := errors.New("stop after persisted rotation start")
		staged.opts.failpoint = func(point rotationCheckpoint) error {
			if point == afterStateBegin {
				return stop
			}
			return nil
		}
		if err := staged.Rotate(context.Background(), 2); !errors.Is(err, stop) {
			t.Fatalf("Rotate() = %v, want persisted start stop", err)
		}
		staged.Close()
		if _, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(1, 0)}, StoreOptions{}); !errors.Is(err, ErrKeyUnavailable) {
			t.Fatalf("resume without target key = %v, want ErrKeyUnavailable", err)
		}
		var state string
		var target uint64
		if err := pool.QueryRow(context.Background(), "SELECT state,target_version FROM node_secret_key_state").Scan(&state, &target); err != nil {
			t.Fatal(err)
		}
		if state != "rewrapping" || target != 2 {
			t.Fatalf("missing target key changed persisted rotation state to %q/%d", state, target)
		}
	})
	t.Run("corrupt-wrapped-key", func(t *testing.T) {
		oldStore, pool, account := liveStore(t, keys(1, 0))
		ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 32), SecretKindProviderOAuthCredential)
		if err != nil {
			t.Fatal(err)
		}
		if err := oldStore.Put(context.Background(), ref, []byte("corrupt-before-rotation")); err != nil {
			t.Fatal(err)
		}
		oldStore.Close()
		if _, err := pool.Exec(context.Background(), "UPDATE node_secrets SET wrapped_data_key=set_byte(wrapped_data_key,0,get_byte(wrapped_data_key,0)#1)"); err != nil {
			t.Fatal(err)
		}
		store, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if err := store.Rotate(context.Background(), 2); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Rotate(corrupt) = %v, want ErrCorrupt", err)
		}
		var rows int
		if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_secrets").Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("corrupt rotation rows = %d, %v", rows, err)
		}
	})
}

func TestLiveConcurrentRotationIsSerialized(t *testing.T) {
	oldStore, pool, account := liveStore(t, keys(1, 0))
	ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 33), SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := oldStore.Put(context.Background(), ref, []byte("concurrent-rotation")); err != nil {
		t.Fatal(err)
	}
	oldStore.Close()
	store, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, target := range []KeyVersion{2, 3} {
		target := target
		go func() {
			<-start
			errs <- store.Rotate(context.Background(), target)
		}()
	}
	close(start)
	var succeeded, conflicted int
	for range 2 {
		switch err := <-errs; {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrConflict):
			conflicted++
		default:
			t.Fatalf("concurrent different-target Rotate() = %v", err)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("concurrent different-target rotation success/conflict = %d/%d, want 1/1", succeeded, conflicted)
	}
	var state string
	var active uint64
	var oldRows int
	if err := pool.QueryRow(context.Background(), "SELECT state,active_version FROM node_secret_key_state").Scan(&state, &active); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_secrets WHERE key_version=1").Scan(&oldRows); err != nil {
		t.Fatal(err)
	}
	if state != "stable" || active != 2 || oldRows != 0 {
		t.Fatalf("concurrent rotation state = %s/%d with %d old rows", state, active, oldRows)
	}
}

func TestLiveRotationSameTargetConvergesAndPersistedDifferentTargetConflicts(t *testing.T) {
	oldStore, pool, account := liveStore(t, keys(1, 0))
	ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 37), SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := oldStore.Put(context.Background(), ref, []byte("persisted-rotation-target")); err != nil {
		t.Fatal(err)
	}
	oldStore.Close()
	stop := errors.New("leave persisted rewrapping state")
	first, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{failpoint: func(point rotationCheckpoint) error {
		if point == afterStateBegin {
			return stop
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	sameTarget, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer sameTarget.Close()
	// A test-only source provides a physically distinct process with a target 3
	// configuration while the database is still stable at 1. It must inspect
	// the persisted 1->2 transition, not be rejected before it reaches it.
	competing, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(3, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer competing.Close()
	if err := first.Rotate(context.Background(), 2); !errors.Is(err, stop) {
		t.Fatalf("first Rotate() = %v, want persisted stop", err)
	}
	if err := competing.Rotate(context.Background(), 3); !errors.Is(err, ErrConflict) {
		t.Fatalf("persisted different-target Rotate() = %v, want ErrConflict", err)
	}
	if err := sameTarget.Rotate(context.Background(), 2); err != nil {
		t.Fatalf("same-target resume = %v", err)
	}
	afterFirst := rowsForRotation(t, pool)
	if err := first.Rotate(context.Background(), 2); err != nil {
		t.Fatalf("same-target convergence = %v", err)
	}
	if afterSecond := rowsForRotation(t, pool); !bytes.Equal(afterFirst, afterSecond) {
		t.Fatal("an already-stable same target wrapped a row twice")
	}
}

func TestLiveConcurrentSameTargetRotationsConvergeWithoutDoubleWrap(t *testing.T) {
	oldStore, pool, account := liveStore(t, keys(1, 0))
	refs := make([]SecretRef, 0, 3)
	values := map[SecretRef][]byte{}
	for seed, kind := range map[byte]SecretKind{51: SecretKindProviderOAuthCredential, 52: SecretKindProviderPassword, 53: SecretKindDraftContentKey} {
		ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, seed), kind)
		if err != nil {
			t.Fatal(err)
		}
		value := []byte(fmt.Sprintf("same-target-%d", seed))
		if err := oldStore.Put(context.Background(), ref, value); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, ref)
		values[ref] = value
	}
	oldStore.Close()
	firstEntropy := &countingEntropy{}
	first, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{entropy: firstEntropy})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	secondEntropy := &countingEntropy{}
	second, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{entropy: secondEntropy})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, store := range []*PostgresSecretStore{first, second} {
		store := store
		go func() {
			<-start
			errs <- store.Rotate(context.Background(), 2)
		}()
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent same-target Rotate = %v", err)
		}
	}
	firstSnapshot := rowsForRotation(t, pool)
	var state string
	var active uint64
	var target *uint64
	var rows, distinctWraps, oldRows, newRows int
	if err := pool.QueryRow(context.Background(), "SELECT state,active_version,target_version FROM node_secret_key_state WHERE singleton").Scan(&state, &active, &target); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), "SELECT count(*),count(DISTINCT wrap_nonce),count(*) FILTER (WHERE key_version=1),count(*) FILTER (WHERE key_version=2) FROM node_secrets").Scan(&rows, &distinctWraps, &oldRows, &newRows); err != nil {
		t.Fatal(err)
	}
	if state != "stable" || active != 2 || target != nil || rows != len(refs) || distinctWraps != rows || oldRows != 0 || newRows != rows {
		t.Fatalf("same-target state=%s/%d target=%v rows/distinct/old/new=%d/%d/%d/%d", state, active, target, rows, distinctWraps, oldRows, newRows)
	}
	if got, want := firstEntropy.bytes()+secondEntropy.bytes(), len(refs)*12; got != want {
		t.Fatalf("same-target rotations consumed %d wrap-nonce bytes, want exactly %d for one rewrap per row", got, want)
	}
	for ref, want := range values {
		got, err := first.Get(context.Background(), ref)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("same-target Get = %q, %v", got, err)
		}
	}
	if err := second.Rotate(context.Background(), 2); err != nil {
		t.Fatalf("stable repeated same-target Rotate = %v", err)
	}
	if secondSnapshot := rowsForRotation(t, pool); !bytes.Equal(firstSnapshot, secondSnapshot) {
		t.Fatal("same-target convergence wrapped a row twice")
	}
}

func TestLiveRotateHonorsContextWhileAnotherRotationOwnsTheStore(t *testing.T) {
	oldStore, pool, account := liveStore(t, keys(1, 0))
	ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 36), SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := oldStore.Put(context.Background(), ref, []byte("rotation-owner")); err != nil {
		t.Fatal(err)
	}
	oldStore.Close()
	entered := make(chan struct{})
	release := make(chan struct{})
	store, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{failpoint: func(point rotationCheckpoint) error {
		if point == afterStateBegin {
			close(entered)
			<-release
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	first := make(chan error, 1)
	go func() { first <- store.Rotate(context.Background(), 2) }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() { second <- store.Rotate(ctx, 2) }()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued Rotate() = %v, want context deadline", err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued Rotate() ignored its context while rotation was owned")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("owning Rotate() = %v", err)
	}
}

func TestLiveRotateAndCloseDoNotDeadlockOnFinalReadiness(t *testing.T) {
	oldStore, pool, _ := liveStore(t, keys(1, 0))
	oldStore.Close()
	entered := make(chan struct{})
	release := make(chan struct{})
	store, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{failpoint: func(point rotationCheckpoint) error {
		if point == beforeStablePromotion {
			close(entered)
			<-release
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	rotated := make(chan error, 1)
	go func() { rotated <- store.Rotate(context.Background(), 2) }()
	<-entered
	closed := make(chan struct{})
	go func() {
		store.Close()
		close(closed)
	}()
	// Prove Close has rejected future operations before rotation reaches its
	// final readiness check; the former recursive Ready lease deadlocked here.
	waitForStoreClosing(t, store)
	close(release)
	select {
	case err := <-rotated:
		if err != nil {
			t.Fatalf("Rotate() = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Rotate deadlocked with Close at final readiness")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close remained blocked after rotation completed")
	}
}

func TestLiveClosingStoreRejectsNewDeadlineBoundOperationWithoutRWMutexStarvation(t *testing.T) {
	oldStore, pool, account := liveStore(t, keys(1, 0))
	ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 63), SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := oldStore.Put(context.Background(), ref, []byte("close-lifecycle")); err != nil {
		t.Fatal(err)
	}
	oldStore.Close()
	entered := make(chan struct{})
	release := make(chan struct{})
	store, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{failpoint: func(point rotationCheckpoint) error {
		if point == afterStateBegin {
			close(entered)
			<-release
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	rotated := make(chan error, 1)
	go func() { rotated <- store.Rotate(context.Background(), 2) }()
	<-entered
	closed := make(chan struct{})
	go func() {
		store.Close()
		close(closed)
	}()
	waitForStoreClosing(t, store)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := store.Get(ctx, ref)
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Get while close is pending = %v, want prompt ErrUnavailable", err)
		}
	case <-ctx.Done():
		t.Fatal("Get waited behind a queued Close writer instead of honoring lifecycle/context")
	}
	close(release)
	if err := <-rotated; err != nil {
		t.Fatalf("Rotate = %v", err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close did not finish after the admitted operation released")
	}
}

func TestLiveKeyRetirementLetsLaterRotationsHonorContext(t *testing.T) {
	oldStore, pool, account := liveStore(t, keys(1, 0))
	ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 65), SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := oldStore.Put(context.Background(), ref, []byte("retirement-lease")); err != nil {
		t.Fatal(err)
	}
	oldStore.Close()
	reader, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	entered := make(chan struct{})
	releaseReader := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseReader) })
	// A failing test still has to release the reader, or reader.Close waits for it for ever.
	defer release()
	blocked := true
	reader.opts.afterReadState = func() {
		if blocked {
			blocked = false
			close(entered)
			<-releaseReader
		}
	}
	got := make(chan struct {
		value []byte
		err   error
	}, 1)
	go func() {
		value, err := reader.Get(context.Background(), ref)
		got <- struct {
			value []byte
			err   error
		}{value, err}
	}()
	<-entered
	// Long enough for a loaded machine to reach key retirement before it expires.
	firstCtx, cancelFirst := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFirst()
	first := make(chan error, 1)
	go func() { first <- reader.Rotate(firstCtx, 2) }()
	waitForKeyRetirement(t, reader)
	if err := <-first; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first Rotate waiting for retirement = %v, want DeadlineExceeded", err)
	}
	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelSecond()
	if err := reader.Rotate(secondCtx, 2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second Rotate behind retirement = %v, want DeadlineExceeded", err)
	}
	release()
	result := <-got
	if result.err != nil || !bytes.Equal(result.value, []byte("retirement-lease")) {
		t.Fatalf("admitted Get during retirement = %q, %v", result.value, result.err)
	}
	if err := reader.Rotate(context.Background(), 2); err != nil {
		t.Fatalf("Rotate after key retirement = %v", err)
	}
}

func TestLiveCoherentReadSnapshotsSurviveConcurrentRotation(t *testing.T) {
	for _, operation := range []struct {
		name string
		run  func(context.Context, *PostgresSecretStore, SecretRef) ([]byte, error)
	}{
		{name: "get", run: func(ctx context.Context, store *PostgresSecretStore, ref SecretRef) ([]byte, error) {
			return store.Get(ctx, ref)
		}},
		{name: "ready", run: func(ctx context.Context, store *PostgresSecretStore, _ SecretRef) ([]byte, error) {
			return nil, store.Ready(ctx)
		}},
	} {
		operation := operation
		t.Run(operation.name, func(t *testing.T) {
			oldStore, pool, account := liveStore(t, keys(1, 0))
			ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 67), SecretKindProviderOAuthCredential)
			if err != nil {
				t.Fatal(err)
			}
			if err := oldStore.Put(context.Background(), ref, []byte("coherent-read")); err != nil {
				t.Fatal(err)
			}
			oldStore.Close()
			reader, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			mover, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer mover.Close()
			entered := make(chan struct{})
			release := make(chan struct{})
			paused := true
			reader.opts.afterReadState = func() {
				if paused {
					paused = false
					close(entered)
					<-release
				}
			}
			result := make(chan struct {
				value []byte
				err   error
			}, 1)
			go func() {
				value, err := operation.run(context.Background(), reader, ref)
				result <- struct {
					value []byte
					err   error
				}{value, err}
			}()
			<-entered
			if err := mover.Rotate(context.Background(), 2); err != nil {
				t.Fatalf("concurrent Rotate = %v", err)
			}
			close(release)
			got := <-result
			if got.err != nil || operation.name == "get" && !bytes.Equal(got.value, []byte("coherent-read")) {
				t.Fatalf("coherent %s after concurrent rotation = %q, %v", operation.name, got.value, got.err)
			}
		})
	}
}

func TestSecretErrorsAndLogsAreContentFree(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0))
	ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 34), SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	const marker = "synthetic-provider-value"
	if err := store.Put(context.Background(), ref, []byte(marker)); err != nil {
		t.Fatal(err)
	}
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	invalid := store.Put(context.Background(), SecretRef{}, []byte(marker))
	var payloadNonce, payloadCiphertext, wrapNonce, wrappedKey []byte
	if err := pool.QueryRow(context.Background(), "SELECT payload_nonce,payload_ciphertext,wrap_nonce,wrapped_data_key FROM node_secrets").Scan(&payloadNonce, &payloadCiphertext, &wrapNonce, &wrappedKey); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), "UPDATE node_secrets SET payload_ciphertext=set_byte(payload_ciphertext,0,get_byte(payload_ciphertext,0)#1)"); err != nil {
		t.Fatal(err)
	}
	_, corrupt := store.Get(context.Background(), ref)
	wrongKeys := keys(1, 0)
	wrongKeys.Current[0] ^= 0xff
	_, wrongKey := NewPostgresSecretStore(context.Background(), pool, staticSource{wrongKeys}, StoreOptions{})
	nonceRef, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 35), SecretKindProviderPassword)
	if err != nil {
		t.Fatal(err)
	}
	store.opts.entropy = bytes.NewReader(nil)
	nonceExhausted := store.Put(context.Background(), nonceRef, []byte(marker))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, canceled := store.Get(ctx, ref)
	pool.Close()
	_, unavailable := store.Get(context.Background(), ref)
	missingMount := "/tmp/plainpost-synthetic-mounted-key"
	_, mountFailure := NewPostgresSecretStore(context.Background(), pool, FileMasterKeySource{CurrentPath: missingMount, CurrentVersion: 1}, StoreOptions{})
	keyOne, keyTwo := testKey(1), testKey(2)
	forbidden := [][]byte{
		[]byte(marker), []byte(account.String()), []byte(ref.scope), ref.mailbox.Bytes(), []byte(ref.kind),
		keyOne[:], keyTwo[:], payloadNonce, payloadCiphertext, wrapNonce, wrappedKey, []byte(missingMount),
		[]byte("SELECT algorithm,secret_revision,payload_nonce"), []byte("UPDATE node_secrets SET payload_ciphertext"),
	}
	for name, got := range map[string]error{
		"invalid":              invalid,
		"corrupt":              corrupt,
		"wrong key":            wrongKey,
		"nonce exhaustion":     nonceExhausted,
		"canceled":             canceled,
		"database unavailable": unavailable,
		"mounted path":         mountFailure,
	} {
		if got == nil {
			t.Fatalf("%s diagnostic returned nil", name)
		}
		for _, value := range forbidden {
			for _, encoded := range [][]byte{value, []byte(hex.EncodeToString(value)), []byte("\\x" + hex.EncodeToString(value))} {
				if bytes.Contains(bytes.ToLower([]byte(got.Error())), bytes.ToLower(encoded)) {
					t.Fatalf("%s diagnostic leaked synthetic protected material or SQL", name)
				}
			}
		}
	}
	if !errors.Is(corrupt, ErrCorrupt) || !errors.Is(wrongKey, ErrKeyUnavailable) || !errors.Is(nonceExhausted, ErrUnavailable) || !errors.Is(canceled, context.Canceled) || !errors.Is(unavailable, ErrUnavailable) {
		t.Fatalf("diagnostic taxonomy corrupt=%v wrong-key=%v nonce-exhaustion=%v canceled=%v unavailable=%v", corrupt, wrongKey, nonceExhausted, canceled, unavailable)
	}
	if logs.Len() != 0 {
		t.Fatalf("secrets module emitted logs: %s", logs.String())
	}
}

func TestLiveStoreRejectsWrongOrMissingMasterKeyBeforeReady(t *testing.T) {
	store, pool, _ := liveStore(t, keys(1, 0))
	store.Close()
	bad := keys(1, 0)
	bad.Current[0] ^= 0xff
	if _, err := NewPostgresSecretStore(context.Background(), pool, staticSource{bad}, StoreOptions{}); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("wrong key = %v", err)
	}
	missing := KeySet{CurrentVersion: 2, Current: testKey(9)}
	if _, err := NewPostgresSecretStore(context.Background(), pool, staticSource{missing}, StoreOptions{}); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("missing key = %v", err)
	}
}

func TestLiveFileSourceIsReadOnceAfterStoreConstruction(t *testing.T) {
	initial, pool, _ := liveStore(t, keys(1, 0))
	initial.Close()
	path := filepath.Join(t.TempDir(), "current")
	key := testKey(1)
	writeKeyFile(t, path, key[:])
	store, err := NewPostgresSecretStore(context.Background(), pool, FileMasterKeySource{CurrentPath: path, CurrentVersion: 1}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	replacement := testKey(2)
	writeKeyFile(t, path, replacement[:])
	if err := store.Ready(context.Background()); err != nil {
		t.Fatalf("Ready() reread a replaced key file: %v", err)
	}
}

func TestPostgresSecretStoreCloseWipesKeysAndFailsClosed(t *testing.T) {
	var store *PostgresSecretStore
	var pool *pgxpool.Pool
	var account identity.AccountID
	wipes := observeWipes(t, func() {
		store, pool, account = liveStore(t, keys(1, 0))
		ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 4), SecretKindProviderOAuthCredential)
		if err != nil {
			t.Fatal(err)
		}
		store.Close()
		store.Close()
		if err := store.Put(context.Background(), ref, []byte("fixture")); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Put after Close = %v", err)
		}
		if _, err := store.Get(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Get after Close = %v", err)
		}
		if err := store.Delete(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Delete after Close = %v", err)
		}
		if err := store.Rotate(context.Background(), 1); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Rotate after Close = %v", err)
		}
	})
	assertExactWipes(t, wipes, []wipeBuffer{
		wipeStoreConstructorCurrent, wipeStoreConstructorPrevious,
		wipeKeyCheckSealDerived, wipeKeyCheckOpenDerived, wipeKeyCheckPlaintext,
		wipeStoreInitializeNonce, wipeStoreInitializeCiphertext,
		wipeStoreCloseCurrent, wipeStoreClosePrevious,
	})
	if store.keys.Current != [32]byte{} || store.keys.Previous != [32]byte{} {
		t.Fatal("Close retained key bytes")
	}
}

func TestPostgresSecretStoreWipesConstructorTransfersOnFailure(t *testing.T) {
	store, pool, _ := liveStore(t, keys(1, 0))
	store.Close()
	bad := keys(1, 0)
	bad.Current[0] ^= 0xff
	wipes := observeWipes(t, func() {
		if _, err := NewPostgresSecretStore(context.Background(), pool, staticSource{bad}, StoreOptions{}); !errors.Is(err, ErrKeyUnavailable) {
			t.Fatalf("failed constructor = %v", err)
		}
	})
	assertExactWipes(t, wipes, []wipeBuffer{
		wipeKeyCheckOpenDerived,
		wipeStoreConstructorCurrent, wipeStoreConstructorPrevious,
		wipeStoreCloseCurrent, wipeStoreClosePrevious,
	})
}

func TestPostgresSecretStoreWipesRetiredPreviousKeyAfterStablePromotion(t *testing.T) {
	oldStore, pool, _ := liveStore(t, keys(1, 0))
	oldStore.Close()
	store, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wipes := observeWipes(t, func() {
		if err := store.Rotate(context.Background(), 2); err != nil {
			t.Fatal(err)
		}
	})
	if value, ok := wipes[wipeStoreRetiredPrevious]; !ok || bytes.IndexFunc(value, func(r rune) bool { return r != 0 }) >= 0 {
		t.Fatal("stable promotion did not wipe the retired store-owned previous key")
	}
}

func TestLiveRowsContainOnlyEnvelopeMaterial(t *testing.T) {
	store, pool, account := liveStore(t, keys(2, 1))
	ref, _ := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 5), SecretKindProviderPassword)
	marker := "plain-marker-never-row"
	if err := store.Put(context.Background(), ref, []byte(marker)); err != nil {
		t.Fatal(err)
	}
	keyOne, keyTwo := testKey(1), testKey(2)
	forbidden := [][]byte{[]byte(marker), keyOne[:], keyTwo[:]}
	for _, table := range []string{"node_secrets", "node_secret_key_state"} {
		rows, err := pool.Query(context.Background(), "SELECT column_name,data_type FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=$1", table)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name, dataType string
			if err := rows.Scan(&name, &dataType); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if strings.Contains(strings.ToLower(name), "plaintext") || strings.Contains(strings.ToLower(name), "value") || strings.Contains(strings.ToLower(name), "token") || strings.Contains(strings.ToLower(name), "password") {
				rows.Close()
				t.Fatalf("secret-shaped %s column", table)
			}
			if dataType != "text" && dataType != "bytea" {
				continue
			}
			query := "SELECT " + pgx.Identifier{name}.Sanitize() + " FROM " + pgx.Identifier{table}.Sanitize() + " WHERE " + pgx.Identifier{name}.Sanitize() + " IS NOT NULL"
			values, err := pool.Query(context.Background(), query)
			if err != nil {
				rows.Close()
				t.Fatal(err)
			}
			for values.Next() {
				var raw []byte
				if err := values.Scan(&raw); err != nil {
					values.Close()
					rows.Close()
					t.Fatal(err)
				}
				for _, protected := range forbidden {
					for _, encoded := range [][]byte{protected, []byte(hex.EncodeToString(protected)), []byte("\\\\x" + hex.EncodeToString(protected))} {
						if bytes.Contains(bytes.ToLower(raw), bytes.ToLower(encoded)) {
							values.Close()
							rows.Close()
							t.Fatal("stored task-3 material matched raw or PostgreSQL byte encoding")
						}
					}
				}
			}
			if err := values.Err(); err != nil {
				values.Close()
				rows.Close()
				t.Fatal(err)
			}
			values.Close()
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
	}
}

func keys(current, previous byte) KeySet {
	result := KeySet{CurrentVersion: KeyVersion(current), Current: testKey(current)}
	if previous != 0 {
		result.PreviousVersion = KeyVersion(previous)
		result.Previous = testKey(previous)
		result.HasPrevious = true
	}
	return result
}

func testP256Scalar(value byte) []byte {
	result := make([]byte, 32)
	result[31] = value
	return result
}
func testMailbox(t *testing.T, seed byte) identity.LogicalMailboxID {
	t.Helper()
	b := bytes.Repeat([]byte{seed}, 32)
	m, err := identity.NewLogicalMailboxID(b)
	if err != nil {
		t.Fatal(err)
	}
	return m
}
func secretMailbox(t *testing.T, pool *pgxpool.Pool, account identity.AccountID, seed byte) identity.LogicalMailboxID {
	t.Helper()
	mailbox := testMailbox(t, seed)
	if _, err := pool.Exec(context.Background(), "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", account.String(), mailbox.Bytes()); err != nil {
		t.Fatal(err)
	}
	return mailbox
}

func mustMailboxRef(t *testing.T, account identity.AccountID, mailbox identity.LogicalMailboxID, kind SecretKind) SecretRef {
	t.Helper()
	ref, err := NewMailboxSecretRef(account, mailbox, kind)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func mustAccountRef(t *testing.T, account identity.AccountID, kind SecretKind) SecretRef {
	t.Helper()
	ref, err := NewAccountSecretRef(account, kind)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func payloadRows(t *testing.T, pool *pgxpool.Pool) map[int64]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT id,secret_revision,encode(payload_nonce,'hex'),encode(payload_ciphertext,'hex') FROM node_secrets ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	result := map[int64]string{}
	for rows.Next() {
		var id int64
		var revision uint64
		var nonce, ciphertext string
		if err := rows.Scan(&id, &revision, &nonce, &ciphertext); err != nil {
			t.Fatal(err)
		}
		result[id] = fmt.Sprintf("%d/%s/%s", revision, nonce, ciphertext)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

type wrappingRow struct {
	version    uint64
	nonce      string
	wrappedKey string
}

func wrappingRows(t *testing.T, pool *pgxpool.Pool) map[int64]wrappingRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT id,key_version,encode(wrap_nonce,'hex'),encode(wrapped_data_key,'hex') FROM node_secrets ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	result := map[int64]wrappingRow{}
	for rows.Next() {
		var id int64
		var value wrappingRow
		if err := rows.Scan(&id, &value.version, &value.nonce, &value.wrappedKey); err != nil {
			t.Fatal(err)
		}
		result[id] = value
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func samePayloadRows(left, right map[int64]string) bool {
	if len(left) != len(right) {
		return false
	}
	for id, value := range left {
		if right[id] != value {
			return false
		}
	}
	return true
}

func waitForStoreClosing(t *testing.T, store *PostgresSecretStore) {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		store.lifecycleMu.Lock()
		closing := store.closing
		store.lifecycleMu.Unlock()
		if closing {
			return
		}
		select {
		case <-deadline:
			t.Fatal("Close did not enter the lifecycle gate")
		case <-time.After(time.Millisecond):
		}
	}
}

func waitForKeyRetirement(t *testing.T, store *PostgresSecretStore) {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		store.keyMu.Lock()
		retiring := store.retiring
		store.keyMu.Unlock()
		if retiring {
			return
		}
		select {
		case <-deadline:
			t.Fatal("Rotate did not begin key retirement")
		case <-time.After(time.Millisecond):
		}
	}
}

func rowsForRotation(t *testing.T, pool *pgxpool.Pool) []byte {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT secret_revision,encode(payload_nonce,'hex'),encode(payload_ciphertext,'hex'),key_version,encode(wrap_nonce,'hex'),encode(wrapped_data_key,'hex') FROM node_secrets ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var snapshot bytes.Buffer
	for rows.Next() {
		var revision, version uint64
		var payloadNonce, payloadCiphertext, wrapNonce, wrappedKey string
		if err := rows.Scan(&revision, &payloadNonce, &payloadCiphertext, &version, &wrapNonce, &wrappedKey); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&snapshot, "%d/%s/%s/%d/%s/%s\n", revision, payloadNonce, payloadCiphertext, version, wrapNonce, wrappedKey)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return snapshot.Bytes()
}

// liveStore builds a hand-picked schema; extraMigrations are applied after it
// and before the tenancy migrations.
func liveStore(t *testing.T, keySet KeySet, extraMigrations ...string) (*PostgresSecretStore, *pgxpool.Pool, identity.AccountID) {
	t.Helper()
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required")
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("node_secret_%d", time.Now().UnixNano())
	if _, err = base.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		base.Close()
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = base.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		base.Close()
	})
	for i := 1; i <= 8; i++ {
		body, err := os.ReadFile(filepath.Join("..", "postgres", "migrations", fmt.Sprintf("%04d_%s.sql", i, migrationName(i))))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, string(body)); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			if _, err = pool.Exec(ctx, "ALTER TABLE node_schema_migrations ADD COLUMN name TEXT; ALTER TABLE node_schema_migrations ADD COLUMN checksum BYTEA"); err != nil {
				t.Fatal(err)
			}
		}
		{
			_, err = pool.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES($1,$2,$3)", i, fmt.Sprintf("%04d_%s.sql", i, migrationName(i)), []byte("test"))
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	installationMigration, err := os.ReadFile(filepath.Join("..", "postgres", "migrations", "0011_node_activation.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, string(installationMigration)); err != nil {
		t.Fatal(err)
	}
	currentAuthorityMigration, err := os.ReadFile(filepath.Join("..", "postgres", "migrations", "0014_current_authority_state.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, string(currentAuthorityMigration)); err != nil {
		t.Fatal(err)
	}
	notificationSessionMigration, err := os.ReadFile(filepath.Join("..", "postgres", "migrations", "0062_notification_session.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, string(notificationSessionMigration)); err != nil {
		t.Fatal(err)
	}
	trustChainMigration, err := os.ReadFile(filepath.Join("..", "postgres", "migrations", "0063_node_trust_chain.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, string(trustChainMigration)); err != nil {
		t.Fatal(err)
	}
	centralLinkMigration, err := os.ReadFile(filepath.Join("..", "postgres", "migrations", "0066_central_link.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, string(centralLinkMigration)); err != nil {
		t.Fatal(err)
	}
	// This fixture deliberately retains the historical 0008 kind constraints;
	// Task 7 tests apply their own subsequent migrations. Add only the nullable
	// lookup coordinate required by the current SecretStore.
	if _, err := pool.Exec(ctx, "ALTER TABLE node_secrets ADD COLUMN calendar_connection UUID"); err != nil {
		t.Fatal(err)
	}
	for _, name := range extraMigrations {
		body, err := os.ReadFile(filepath.Join("..", "postgres", "migrations", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if _, err := pool.Exec(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
	}
	applyTenantKeyMigrations(t, pool)
	account, err := identity.ParseAccountID("00000000-0000-4000-8000-000000000099")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", account.String()); err != nil {
		t.Fatal(err)
	}
	store, err := NewPostgresSecretStore(ctx, pool, staticSource{keySet}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store, pool, account
}

// applyTenantKeyMigrations adds tenant_id (0070) to the hand-picked schema,
// leads its keys with it (0071) and creates the installation tenant, so the
// store's tenant-leading conflict targets match.
func applyTenantKeyMigrations(t *testing.T, pool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}) {
	t.Helper()
	for _, name := range []string{"0070_tenants.sql", "0071_tenant_leading_keys.sql"} {
		body, err := os.ReadFile(filepath.Join("..", "postgres", "migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(context.Background(), string(body)); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
	}
	if _, err := pool.Exec(context.Background(), "SELECT plainpost_installation_tenant()"); err != nil {
		t.Fatal(err)
	}
}

func migrationName(n int) string {
	return map[int]string{1: "node", 2: "projection_integrity", 3: "projection_bounds", 4: "projection_review_hardening", 5: "round3_projection_closure", 6: "unconfirmed_tombstone_deadline", 7: "thread_projection_cleanup", 8: "secrets"}[n]
}

func TestCalendarSecretScopeAndEnvelopeConnectionAuthentication(t *testing.T) {
	account, _ := identity.ParseAccountID("00000000-0000-4000-8000-000000000099")
	first := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	second := uuid.MustParse("10000000-0000-0000-0000-000000000002")
	for _, kind := range []SecretKind{"calendar_oauth_credential", "calendar_password"} {
		ref, err := NewCalendarSecretRef(account, first, kind)
		if err != nil {
			t.Fatal(err)
		}
		other, err := NewCalendarSecretRef(account, second, kind)
		if err != nil {
			t.Fatal(err)
		}
		master := [32]byte{1}
		encrypted, err := sealEnvelope(ref, 1, []byte("calendar credential"), 1, &master, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := openEnvelope(other, encrypted, &master); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("moved connection decrypts: %v", err)
		}
		plain, err := openEnvelope(ref, encrypted, &master)
		if err != nil || string(plain) != "calendar credential" {
			t.Fatalf("roundtrip: %v", err)
		}
		for _, size := range []int{0, 65537} {
			if err := validateSecretValue(ref, make([]byte, size)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("length %d admitted", size)
			}
		}
		if _, err := NewAccountSecretRef(account, kind); !errors.Is(err, ErrInvalid) {
			t.Fatal("calendar kind accepted account scope")
		}
		if _, err := NewCalendarSecretRef(account, uuid.Nil, kind); !errors.Is(err, ErrInvalid) {
			t.Fatal("zero connection accepted")
		}
	}
	for _, kind := range []SecretKind{SecretKindProviderOAuthCredential, SecretKindProviderPassword, SecretKindNodeSigningPrivateKey, SecretKindDraftContentKey} {
		if _, err := NewCalendarSecretRef(account, first, kind); !errors.Is(err, ErrInvalid) {
			t.Fatalf("legacy kind %s admitted", kind)
		}
	}
}

func TestLiveAdmissionReadyReusesOnlyAPassUntilKeyStateChanges(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0))
	ctx := context.Background()
	ref, err := NewMailboxSecretRef(account, secretMailbox(t, pool, account, 4), SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, ref, []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	if err := store.AdmissionReady(ctx); err != nil {
		t.Fatalf("AdmissionReady() = %v", err)
	}
	// A stranded envelope another process left: Ready sees it at once,
	// admission within its reuse, and the secret's own read always.
	if _, err := pool.Exec(ctx, "UPDATE node_secrets SET key_version=99"); err != nil {
		t.Fatal(err)
	}
	if err := store.Ready(ctx); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Ready() = %v, want ErrCorrupt", err)
	}
	if err := store.AdmissionReady(ctx); err != nil {
		t.Fatalf("AdmissionReady() within its reuse = %v, want the reused pass", err)
	}
	if _, err := store.Get(ctx, ref); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Get() = %v, want ErrCorrupt whatever admission reused", err)
	}
	store.forgetAdmissionReady()
	if err := store.AdmissionReady(ctx); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("AdmissionReady() after the reuse = %v, want ErrCorrupt", err)
	}
	if until := store.admissionReadyUntil.Load(); until != 0 {
		t.Fatal("a failed check was kept for reuse")
	}
	if _, err := pool.Exec(ctx, "UPDATE node_secrets SET key_version=1"); err != nil {
		t.Fatal(err)
	}
	if err := store.AdmissionReady(ctx); err != nil {
		t.Fatalf("AdmissionReady() after repair = %v", err)
	}
	store.Close()
	if err := store.AdmissionReady(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("AdmissionReady() after Close = %v, want ErrUnavailable", err)
	}
}

func TestLiveRotateDropsTheReusedAdmissionCheck(t *testing.T) {
	initial, pool, _ := liveStore(t, keys(1, 0))
	initial.Close()
	store, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.AdmissionReady(ctx); err != nil {
		t.Fatalf("AdmissionReady() = %v", err)
	}
	if err := store.Rotate(ctx, 2); err != nil {
		t.Fatalf("Rotate() = %v", err)
	}
	if until := store.admissionReadyUntil.Load(); until != 0 {
		t.Fatal("Rotate kept the admission check it may have invalidated")
	}
}
