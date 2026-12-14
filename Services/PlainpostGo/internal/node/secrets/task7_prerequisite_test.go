package secrets

import (
	"bytes"
	"context"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestTask7SecretKindsAreAccountScopedAndExactlyBounded freezes G2's
// persistence seam without parsing, enrolling, or using its credentials.
func TestTask7SecretKindsAreAccountScopedAndExactlyBounded(t *testing.T) {
	account, err := identity.ParseAccountID("00000000-0000-4000-8000-000000000097")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		kind SecretKind
		wire string
		min  int
		max  int
	}{
		{name: "node signing private key", kind: SecretKindNodeSigningPrivateKey, wire: "node_signing_private_key", min: 32, max: 32},
		{name: "node agreement private key", kind: SecretKindNodeAgreementPrivateKey, wire: "node_agreement_private_key", min: 32, max: 32},
		{name: "node Noise static private key", kind: SecretKindNodeNoiseStaticPrivateKey, wire: "node_noise_static_private_key", min: 32, max: 32},
		{name: "node Central session credentials", kind: SecretKindNodeCentralSessionCredentials, wire: "node_central_session_credentials", min: 1, max: 40960},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if string(tc.kind) != tc.wire {
				t.Fatalf("SecretKind = %q, want %q", tc.kind, tc.wire)
			}
			ref, err := NewAccountSecretRef(account, tc.kind)
			if err != nil {
				t.Fatalf("NewAccountSecretRef() = %v", err)
			}
			for _, length := range []int{tc.min - 1, tc.min, tc.max, tc.max + 1} {
				value := make([]byte, length)
				if (tc.kind == SecretKindNodeSigningPrivateKey || tc.kind == SecretKindNodeAgreementPrivateKey) && length == 32 {
					value[31] = 1
				}
				err := validateSecretValue(ref, value)
				valid := length >= tc.min && length <= tc.max
				if valid && err != nil {
					t.Fatalf("validateSecretValue(%d) = %v", length, err)
				}
				if !valid && !errors.Is(err, ErrInvalid) {
					t.Fatalf("validateSecretValue(%d) = %v, want ErrInvalid", length, err)
				}
			}
			if _, err := NewMailboxSecretRef(account, testMailbox(t, 97), tc.kind); !errors.Is(err, ErrInvalid) {
				t.Fatalf("NewMailboxSecretRef() = %v, want ErrInvalid", err)
			}
		})
	}
}

// TestTask7P256SecretsRejectNonCanonicalScalars makes the existing identity
// kinds safe to retain beside the new distinct Noise static key. A 32-byte
// zero or curve-order value is not a canonical P-256 private scalar.
func TestTask7P256SecretsRejectNonCanonicalScalars(t *testing.T) {
	account, err := identity.ParseAccountID("00000000-0000-4000-8000-000000000098")
	if err != nil {
		t.Fatal(err)
	}
	order := elliptic.P256().Params().N.FillBytes(make([]byte, 32))
	for _, kind := range []SecretKind{SecretKindNodeSigningPrivateKey, SecretKindNodeAgreementPrivateKey} {
		ref, err := NewAccountSecretRef(account, kind)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range [][]byte{make([]byte, 32), order} {
			if err := validateSecretValue(ref, value); !errors.Is(err, ErrInvalid) {
				t.Fatalf("validateSecretValue(%s, noncanonical scalar) = %v, want ErrInvalid", kind, err)
			}
		}
		valid := make([]byte, 32)
		valid[31] = 1
		if err := validateSecretValue(ref, valid); err != nil {
			t.Fatalf("validateSecretValue(%s, scalar one) = %v", kind, err)
		}
	}
}

// TestLiveTask7MigrationKeepsSecretKindsClosed exercises the actual SQL
// constraints after every node migration. It accepts the G2 account kinds and
// existing account kinds, while an undeclared kind remains impossible to
// persist even through a direct SQL write.
func TestLiveTask7MigrationKeepsSecretKindsClosed(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0), task6SecretConstraintMigrations...)
	defer store.Close()
	for index, kind := range []string{
		"node_signing_private_key",
		"node_agreement_private_key",
		"search_cursor_authentication_key",
		"attachment_blob_root_key",
		"node_noise_static_private_key",
		"account_matching_key",
		"account_metadata_key",
		"node_central_session_credentials",
	} {
		t.Run(kind, func(t *testing.T) {
			marker := byte(index + 1)
			if _, err := pool.Exec(context.Background(), `INSERT INTO node_secrets(
				account_id,scope,logical_mailbox,secret_kind,secret_revision,algorithm,
				payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key
			) VALUES($1,'account',NULL,$2,1,'aes-256-gcm+hkdf-sha256-envelope-v1',$3,$4,1,$5,$6)`,
				account.String(), kind, bytes.Repeat([]byte{marker}, 12), bytes.Repeat([]byte{marker}, 17), bytes.Repeat([]byte{marker + 32}, 12), bytes.Repeat([]byte{marker + 64}, 48)); err != nil {
				t.Fatalf("INSERT account kind %q = %v", kind, err)
			}
		})
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO node_secrets(
		account_id,scope,logical_mailbox,secret_kind,secret_revision,algorithm,
		payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key
	) VALUES($1,'account',NULL,'undeclared_task7_secret_kind',1,'aes-256-gcm+hkdf-sha256-envelope-v1',$2,$3,2,$4,$5)`,
		account.String(), bytes.Repeat([]byte{'u'}, 12), bytes.Repeat([]byte{'u'}, 17), bytes.Repeat([]byte{'v'}, 12), bytes.Repeat([]byte{'w'}, 48)); err == nil {
		t.Fatal("INSERT accepted undeclared secret kind")
	} else {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("INSERT undeclared secret kind = %v, want check violation 23514", err)
		}
	}
}

// task6SecretConstraintMigrations run after the hand-picked liveStore schema
// and before its tenancy migrations.
var task6SecretConstraintMigrations = []string{
	"0009_continuous_sync_ledger.sql",
	"0010_attachment_blobs.sql",
}

// TestLiveGetClassifiesSemanticallyInvalidDecryptedTask7PlaintextAsCorrupt
// distinguishes a bad caller value from a stored row that is structurally and
// cryptographically valid but violates the closed Task 7 value contract.
func TestLiveGetClassifiesSemanticallyInvalidDecryptedTask7PlaintextAsCorrupt(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0), task6SecretConstraintMigrations...)
	order := elliptic.P256().Params().N.FillBytes(make([]byte, 32))
	for _, tc := range []struct {
		name  string
		kind  SecretKind
		valid []byte
		bad   []byte
	}{
		{
			name:  "P-256 private scalar",
			kind:  SecretKindNodeSigningPrivateKey,
			valid: testP256Scalar(1),
			bad:   order,
		},
		{
			name:  "new exact 32-byte key",
			kind:  SecretKindNodeNoiseStaticPrivateKey,
			valid: bytes.Repeat([]byte{'n'}, 32),
			bad:   bytes.Repeat([]byte{'n'}, 31),
		},
		{
			name:  "Central credential",
			kind:  SecretKindNodeCentralSessionCredentials,
			valid: []byte("valid-central-credential"),
			bad:   bytes.Repeat([]byte{'c'}, 40961),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := mustAccountRef(t, account, tc.kind)
			if err := store.Put(context.Background(), ref, tc.valid); err != nil {
				t.Fatalf("Put(valid) = %v", err)
			}
			if err := store.Put(context.Background(), ref, tc.bad); !errors.Is(err, ErrInvalid) {
				t.Fatalf("Put(semantic invalid) = %v, want ErrInvalid", err)
			}
			writeSemanticallyInvalidEnvelope(t, pool, ref, tc.bad)

			wipes := observeWipes(t, func() {
				got, err := store.Get(context.Background(), ref)
				if !errors.Is(err, ErrCorrupt) || got != nil {
					t.Fatalf("Get(semantic invalid) = %q, %v; want ErrCorrupt and no plaintext", got, err)
				}
			})
			assertObservedWipe(t, wipes, wipeStoreGetPlaintext)
		})
	}
}

func writeSemanticallyInvalidEnvelope(t *testing.T, pool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, ref SecretRef, plaintext []byte) {
	t.Helper()
	key := testKey(1)
	sealed, err := sealEnvelope(ref, 1, plaintext, 1, &key, cryptorand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(wipeStorePutPayloadNonce, sealed.payloadNonce)
	defer wipe(wipeStorePutPayloadCiphertext, sealed.payloadCiphertext)
	defer wipe(wipeStorePutWrapNonce, sealed.wrapNonce)
	defer wipe(wipeStorePutWrappedKey, sealed.wrappedDataKey)
	if _, err := pool.Exec(context.Background(), "UPDATE node_secrets SET payload_nonce=$1,payload_ciphertext=$2,wrap_nonce=$3,wrapped_data_key=$4 WHERE account_id=$5 AND scope=$6 AND logical_mailbox IS NOT DISTINCT FROM $7 AND secret_kind=$8", sealed.payloadNonce, sealed.payloadCiphertext, sealed.wrapNonce, sealed.wrappedDataKey, ref.account.String(), ref.scope, mailboxValue(ref), string(ref.kind)); err != nil {
		t.Fatal(err)
	}
}

// TestLiveTask7KindsRoundTripCorruptionRedactionAndRotation exercises the
// closed G2 kinds through the real PostgreSQL envelope store. The Central
// credentials are intentionally opaque bytes here: their parser belongs to
// the later Task 7 Central-session adapter.
func TestLiveTask7KindsRoundTripCorruptionRedactionAndRotation(t *testing.T) {
	store, pool, account := liveStore(t, keys(1, 0), task6SecretConstraintMigrations...)
	credentials := bytes.Repeat([]byte{'c'}, 40960)
	values := map[SecretRef][]byte{
		mustAccountRef(t, account, SecretKindNodeSigningPrivateKey):         testP256Scalar(1),
		mustAccountRef(t, account, SecretKindNodeAgreementPrivateKey):       testP256Scalar(2),
		mustAccountRef(t, account, SecretKindNodeNoiseStaticPrivateKey):     bytes.Repeat([]byte{'n'}, 32),
		mustAccountRef(t, account, SecretKindNodeCentralSessionCredentials): credentials,
	}
	for ref, want := range values {
		if err := store.Put(context.Background(), ref, want); err != nil {
			t.Fatalf("Put(%s) = %v", ref.kind, err)
		}
		got, err := store.Get(context.Background(), ref)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("Get(%s) = length %d, %v", ref.kind, len(got), err)
		}
	}

	forbidden := make([][]byte, 0, len(values))
	for _, value := range values {
		forbidden = append(forbidden, value)
	}
	assertRowsExcludeValues(t, pool, forbidden)

	store.Close()
	rotated, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(2, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rotated.Rotate(context.Background(), 2); err != nil {
		t.Fatalf("Rotate() = %v", err)
	}
	for ref, want := range values {
		got, err := rotated.Get(context.Background(), ref)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("Get(%s) after rotation = length %d, %v", ref.kind, len(got), err)
		}
	}

	corrupted := mustAccountRef(t, account, SecretKindNodeCentralSessionCredentials)
	if _, err := pool.Exec(context.Background(), "UPDATE node_secrets SET payload_ciphertext=set_byte(payload_ciphertext,0,get_byte(payload_ciphertext,0)#1) WHERE secret_kind=$1", string(corrupted.kind)); err != nil {
		t.Fatal(err)
	}
	if got, err := rotated.Get(context.Background(), corrupted); !errors.Is(err, ErrCorrupt) || got != nil {
		t.Fatalf("Get(corrupted %s) = length %d, %v; want ErrCorrupt and no plaintext", corrupted.kind, len(got), err)
	}
	rotated.Close()
	corruptRotated, err := NewPostgresSecretStore(context.Background(), pool, staticSource{keys(3, 2)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer corruptRotated.Close()
	if err := corruptRotated.Rotate(context.Background(), 3); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Rotate(corrupted) = %v, want ErrCorrupt", err)
	}
}

func assertRowsExcludeValues(t *testing.T, pool interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, values [][]byte) {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT payload_ciphertext,wrapped_data_key FROM node_secrets")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var payload, wrapped []byte
		if err := rows.Scan(&payload, &wrapped); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if bytes.Contains(payload, value) || bytes.Contains(wrapped, value) {
				t.Fatal("persisted envelope contains a Task 7 plaintext marker")
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
