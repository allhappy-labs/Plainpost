package secrets

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func testKey(n byte) (k [32]byte) {
	for i := range k {
		k[i] = n + byte(i)
	}
	return
}

func TestPayloadAssociatedDataBindsIdentityKindRevisionAndAlgorithm(t *testing.T) {
	ref := testMailboxRef(t)
	key := testKey(1)
	original, err := sealEnvelope(ref, 1, []byte("synthetic plaintext"), 1, &key, nil)
	if err != nil {
		t.Fatal(err)
	}
	otherAccount, err := identity.ParseAccountID("00000000-0000-4000-8000-000000000002")
	if err != nil {
		t.Fatal(err)
	}
	otherMailbox, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		ref  SecretRef
		e    envelope
	}{
		{name: "account", ref: SecretRef{account: otherAccount, scope: ref.scope, mailbox: ref.mailbox, kind: ref.kind}, e: cloneEnvelope(original)},
		{name: "mailbox", ref: SecretRef{account: ref.account, scope: ref.scope, mailbox: otherMailbox, kind: ref.kind}, e: cloneEnvelope(original)},
		{name: "kind", ref: SecretRef{account: ref.account, scope: ref.scope, mailbox: ref.mailbox, kind: SecretKindProviderPassword}, e: cloneEnvelope(original)},
		{name: "revision", ref: ref, e: envelopeWithRevision(original, 2)},
		{name: "algorithm", ref: ref, e: envelopeWithAlgorithm(original, "different")},
		// Scope itself is invalid for the closed kind map; it must still fail
		// before an envelope can be opened under a different scope.
		{name: "scope", ref: SecretRef{account: ref.account, scope: "account", kind: ref.kind}, e: cloneEnvelope(original)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := openEnvelope(tc.ref, tc.e, &key); !errors.Is(err, ErrCorrupt) || got != nil {
				t.Fatalf("open mutated %s = %q, %v", tc.name, got, err)
			}
		})
	}
}
func TestWrapAssociatedDataBindsPayloadAndKeyVersion(t *testing.T) {
	r := testMailboxRef(t)
	k := testKey(1)
	e, err := sealEnvelope(r, 1, []byte("synthetic plaintext"), 1, &k, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*envelope)
	}{
		{name: "key version", mutate: func(e *envelope) { e.keyVersion++ }},
		{name: "payload nonce", mutate: func(e *envelope) { e.payloadNonce[0] ^= 1 }},
		{name: "payload ciphertext", mutate: func(e *envelope) { e.payloadCiphertext[0] ^= 1 }},
		{name: "wrap nonce", mutate: func(e *envelope) { e.wrapNonce[0] ^= 1 }},
		{name: "wrapped data key", mutate: func(e *envelope) { e.wrappedDataKey[0] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := cloneEnvelope(e)
			tc.mutate(&mutated)
			if got, err := openEnvelope(r, mutated, &k); !errors.Is(err, ErrCorrupt) || got != nil {
				t.Fatalf("open mutated %s = %q, %v", tc.name, got, err)
			}
		})
	}
}
func TestOpenRejectsWrongMasterKeyAndMalformedEnvelope(t *testing.T) {
	r := testMailboxRef(t)
	k := testKey(1)
	e, err := sealEnvelope(r, 1, []byte("synthetic plaintext"), 1, &k, nil)
	if err != nil {
		t.Fatal(err)
	}
	wrong := testKey(2)
	if _, err := openEnvelope(r, e, &wrong); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("wrong key = %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*envelope)
	}{
		{name: "empty payload nonce", mutate: func(e *envelope) { e.payloadNonce = nil }},
		{name: "short payload nonce", mutate: func(e *envelope) { e.payloadNonce = e.payloadNonce[:11] }},
		{name: "long payload nonce", mutate: func(e *envelope) { e.payloadNonce = append(e.payloadNonce, 0) }},
		{name: "short payload ciphertext", mutate: func(e *envelope) { e.payloadCiphertext = make([]byte, 16) }},
		{name: "long payload ciphertext", mutate: func(e *envelope) { e.payloadCiphertext = make([]byte, 65553) }},
		{name: "empty wrap nonce", mutate: func(e *envelope) { e.wrapNonce = nil }},
		{name: "short wrap nonce", mutate: func(e *envelope) { e.wrapNonce = e.wrapNonce[:11] }},
		{name: "long wrap nonce", mutate: func(e *envelope) { e.wrapNonce = append(e.wrapNonce, 0) }},
		{name: "short wrapped key", mutate: func(e *envelope) { e.wrappedDataKey = make([]byte, 47) }},
		{name: "long wrapped key", mutate: func(e *envelope) { e.wrappedDataKey = make([]byte, 49) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := cloneEnvelope(e)
			tc.mutate(&mutated)
			if got, err := openEnvelope(r, mutated, &k); !errors.Is(err, ErrCorrupt) || got != nil {
				t.Fatalf("open malformed %s = %q, %v", tc.name, got, err)
			}
		})
	}
}
func TestRewrapPreservesPayloadBytesAndChangesOnlyWrapFields(t *testing.T) {
	r := testMailboxRef(t)
	old, new := testKey(1), testKey(2)
	e, err := sealEnvelope(r, 1, []byte("synthetic plaintext"), 1, &old, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := cloneEnvelope(e)
	got, err := rewrapEnvelope(r, e, &old, 2, &new, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.revision != before.revision || !bytes.Equal(got.payloadNonce, before.payloadNonce) || !bytes.Equal(got.payloadCiphertext, before.payloadCiphertext) {
		t.Fatal("rewrap changed a payload field")
	}
	if got.keyVersion != 2 || bytes.Equal(got.wrapNonce, before.wrapNonce) || bytes.Equal(got.wrappedDataKey, before.wrappedDataKey) {
		t.Fatal("rewrap did not change only the wrapping fields")
	}
	if got, err := openEnvelope(r, got, &old); !errors.Is(err, ErrCorrupt) || got != nil {
		t.Fatalf("old master key opened rewrapped envelope: %q, %v", got, err)
	}
	if opened, err := openEnvelope(r, got, &new); err != nil || !bytes.Equal(opened, []byte("synthetic plaintext")) {
		t.Fatalf("new master key open = %q, %v", opened, err)
	}
}
func TestKeyCheckSeparatesPurposeAndVersion(t *testing.T) {
	k := testKey(1)
	n, c, err := sealKeyCheck(&k, 1)
	if err != nil {
		t.Fatal(err)
	}
	wrap, err := derive(&k, "Plainpost.NodeSecret.WrapKey.v1", 1)
	if err != nil {
		t.Fatal(err)
	}
	check, err := derive(&k, "Plainpost.NodeSecret.KeyCheckKey.v1", 1)
	if err != nil {
		t.Fatal(err)
	}
	other := testKey(2)
	if bytes.Equal(wrap[:], check[:]) || !validKeyCheck(&k, 1, n, c) || validKeyCheck(&k, 2, n, c) || validKeyCheck(&wrap, 1, n, c) || validKeyCheck(&other, 1, n, c) {
		t.Fatal("key check did not bind purpose/version/key")
	}
	for index := range wrap {
		wrap[index] = 0
	}
	for index := range check {
		check[index] = 0
	}
}
func testMailboxRef(t *testing.T) SecretRef {
	t.Helper()
	a, err := identity.ParseAccountID("00000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	m, err := identity.NewLogicalMailboxID(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewMailboxSecretRef(a, m, SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestEnvelopeRoundTripUsesFreshDataKeyAndNonces(t *testing.T) {
	ref := testMailboxRef(t)
	key := testKey(1)
	// Reusing both nonce values would make this comparison meaningless: the
	// controlled entropy keeps them equal so different ciphertext proves the
	// data keys were fresh, then both envelopes must authenticate independently.
	firstEntropy := bytes.NewReader(append(append(bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{9}, 12)...), bytes.Repeat([]byte{10}, 12)...))
	secondEntropy := bytes.NewReader(append(append(bytes.Repeat([]byte{2}, 32), bytes.Repeat([]byte{9}, 12)...), bytes.Repeat([]byte{10}, 12)...))
	first, err := sealEnvelope(ref, 1, []byte("synthetic plaintext"), 1, &key, firstEntropy)
	if err != nil {
		t.Fatal(err)
	}
	second, err := sealEnvelope(ref, 1, []byte("synthetic plaintext"), 1, &key, secondEntropy)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.payloadNonce, second.payloadNonce) || !bytes.Equal(first.wrapNonce, second.wrapNonce) || bytes.Equal(first.payloadCiphertext, second.payloadCiphertext) || bytes.Equal(first.wrappedDataKey, second.wrappedDataKey) {
		t.Fatal("envelopes did not prove fresh data keys under fixed nonces")
	}
	for name, value := range map[string]envelope{"first": first, "second": second} {
		opened, err := openEnvelope(ref, value, &key)
		if err != nil || string(opened) != "synthetic plaintext" {
			t.Fatalf("open %s = %q, %v", name, opened, err)
		}
	}
}

func TestEnvelopeRoundTripUsesDistinctFreshDataKeysAndNonces(t *testing.T) {
	ref := testMailboxRef(t)
	key := testKey(3)
	firstEntropy := bytes.NewReader(append(append(bytes.Repeat([]byte{11}, 32), bytes.Repeat([]byte{12}, 12)...), bytes.Repeat([]byte{13}, 12)...))
	secondEntropy := bytes.NewReader(append(append(bytes.Repeat([]byte{14}, 32), bytes.Repeat([]byte{15}, 12)...), bytes.Repeat([]byte{16}, 12)...))
	first, err := sealEnvelope(ref, 1, []byte("two-seal-synthetic-plaintext"), 1, &key, firstEntropy)
	if err != nil {
		t.Fatal(err)
	}
	second, err := sealEnvelope(ref, 1, []byte("two-seal-synthetic-plaintext"), 1, &key, secondEntropy)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first.payloadNonce, second.payloadNonce) || bytes.Equal(first.wrapNonce, second.wrapNonce) || bytes.Equal(first.payloadCiphertext, second.payloadCiphertext) || bytes.Equal(first.wrappedDataKey, second.wrappedDataKey) {
		t.Fatal("two independently sealed envelopes reused material")
	}
	for name, value := range map[string]envelope{"first": first, "second": second} {
		opened, err := openEnvelope(ref, value, &key)
		if err != nil || string(opened) != "two-seal-synthetic-plaintext" {
			t.Fatalf("open %s = %q, %v", name, opened, err)
		}
	}
}

func cloneEnvelope(value envelope) envelope {
	value.payloadNonce = append([]byte(nil), value.payloadNonce...)
	value.payloadCiphertext = append([]byte(nil), value.payloadCiphertext...)
	value.wrapNonce = append([]byte(nil), value.wrapNonce...)
	value.wrappedDataKey = append([]byte(nil), value.wrappedDataKey...)
	return value
}

func envelopeWithRevision(value envelope, revision uint64) envelope {
	value = cloneEnvelope(value)
	value.revision = revision
	return value
}

func envelopeWithAlgorithm(value envelope, algorithm string) envelope {
	value = cloneEnvelope(value)
	value.algorithm = algorithm
	return value
}

func TestCryptorWipesOwnedScratchOnSuccessAndFailure(t *testing.T) {
	caller := []byte("caller-owned-synthetic")
	before := append([]byte(nil), caller...)
	ref, key := testMailboxRef(t), testKey(22)

	var envelope envelope
	observeExactWipes(t, []wipeBuffer{wipeSealDataKey, wipeSealWrappingKey}, func() {
		var err error
		envelope, err = sealEnvelope(ref, 1, caller, 1, &key, nil)
		if err != nil {
			t.Fatal(err)
		}
	})
	observeExactWipes(t, []wipeBuffer{wipeOpenWrappingKey}, func() {
		wrong := testKey(23)
		if _, err := openEnvelope(ref, envelope, &wrong); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("authentication failure = %v", err)
		}
	})
	observeExactWipes(t, []wipeBuffer{wipeOpenWrappingKey, wipeOpenDataKey}, func() {
		opened, err := openEnvelope(ref, envelope, &key)
		if err != nil || !bytes.Equal(opened, caller) {
			t.Fatalf("successful open = %q, %v", opened, err)
		}
	})
	payloadFailure := payloadAuthenticatedFailureEnvelope(t, ref, envelope, &key)
	observeExactWipes(t, []wipeBuffer{wipeOpenWrappingKey, wipeOpenDataKey}, func() {
		if _, err := openEnvelope(ref, payloadFailure, &key); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("payload authentication failure = %v", err)
		}
	})
	observeExactWipes(t, []wipeBuffer{wipeSealDataKey}, func() {
		if _, err := sealEnvelope(ref, 1, caller, 1, &key, io.LimitReader(bytes.NewReader(nil), 0)); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("entropy failure = %v", err)
		}
	})
	observeExactWipes(t, []wipeBuffer{wipeRewrapOldWrappingKey, wipeRewrapDataKey, wipeRewrapNewWrappingKey}, func() {
		newKey := testKey(24)
		if _, err := rewrapEnvelope(ref, envelope, &key, 2, &newKey, nil); err != nil {
			t.Fatalf("rewrap = %v", err)
		}
	})
	if !bytes.Equal(caller, before) {
		t.Fatal("seal mutated caller plaintext")
	}
}

// payloadAuthenticatedFailureEnvelope keeps the wrap AAD coherent after a
// payload mutation, so openEnvelope must unwrap the DEK before payload AEAD
// authentication fails. A simple ciphertext mutation is rejected at the wrap
// layer because the payload digest is deliberately bound there.
func payloadAuthenticatedFailureEnvelope(t *testing.T, ref SecretRef, value envelope, key *[32]byte) envelope {
	t.Helper()
	wrap, err := derive(key, "Plainpost.NodeSecret.WrapKey.v1", value.keyVersion)
	if err != nil {
		t.Fatal(err)
	}
	dataKey, err := openGCM(wrap[:], value.wrapNonce, value.wrappedDataKey, refAAD("Plainpost.NodeSecret.Wrap.v1", ref, value.revision, &value.keyVersion, &value))
	if err != nil {
		t.Fatal(err)
	}
	result := cloneEnvelope(value)
	result.payloadCiphertext[0] ^= 1
	result.wrapNonce = bytes.Repeat([]byte{31}, 12)
	result.wrappedDataKey, err = aesGCM(wrap[:], result.wrapNonce, dataKey, refAAD("Plainpost.NodeSecret.Wrap.v1", ref, result.revision, &result.keyVersion, &result))
	for index := range wrap {
		wrap[index] = 0
	}
	for index := range dataKey {
		dataKey[index] = 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func observeExactWipes(t *testing.T, want []wipeBuffer, operation func()) {
	t.Helper()
	observed := observeWipes(t, operation)
	assertExactWipes(t, observed, want)
}

func observeWipes(t *testing.T, operation func()) map[wipeBuffer][]byte {
	t.Helper()
	observed := map[wipeBuffer][]byte{}
	wipeObserver = func(name wipeBuffer, value []byte) {
		observed[name] = append([]byte(nil), value...)
	}
	t.Cleanup(func() { wipeObserver = nil })
	operation()
	return observed
}

func assertExactWipes(t *testing.T, observed map[wipeBuffer][]byte, want []wipeBuffer) {
	t.Helper()
	if len(observed) != len(want) {
		t.Fatalf("identified wipe set = %v, want %v", wipeNames(observed), want)
	}
	for _, name := range want {
		value, ok := observed[name]
		if !ok {
			t.Fatalf("missing wipe for %q; observed %v", name, wipeNames(observed))
		}
		if bytes.IndexFunc(value, func(r rune) bool { return r != 0 }) >= 0 {
			t.Fatalf("wipe %q retained non-zero bytes", name)
		}
	}
}

func assertObservedWipe(t *testing.T, observed map[wipeBuffer][]byte, want wipeBuffer) {
	t.Helper()
	value, ok := observed[want]
	if !ok {
		t.Fatalf("missing wipe for %q; observed %v", want, wipeNames(observed))
	}
	if bytes.IndexFunc(value, func(r rune) bool { return r != 0 }) >= 0 {
		t.Fatalf("wipe %q retained non-zero bytes", want)
	}
}

func wipeNames(observed map[wipeBuffer][]byte) []wipeBuffer {
	names := make([]wipeBuffer, 0, len(observed))
	for name := range observed {
		names = append(names, name)
	}
	return names
}
