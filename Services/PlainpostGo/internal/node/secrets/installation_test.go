package secrets

import (
	"bytes"
	"errors"
	"testing"
)

func TestInstallationEnvelopeBindsSingletonRevisionAndEnvelopeFields(t *testing.T) {
	master := testKey(1)
	sealed, err := sealInstallationEnvelope(1, []byte(`{"kind":"identity_ready"}`), 1, &master, bytes.NewReader(bytes.Repeat([]byte{7}, 56)))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*installationEnvelope)
	}{
		{name: "revision", mutate: func(value *installationEnvelope) { value.revision++ }},
		{name: "algorithm", mutate: func(value *installationEnvelope) { value.algorithm = "wrong" }},
		{name: "payload nonce", mutate: func(value *installationEnvelope) { value.payloadNonce[0] ^= 1 }},
		{name: "payload ciphertext", mutate: func(value *installationEnvelope) { value.payloadCiphertext[0] ^= 1 }},
		{name: "key version", mutate: func(value *installationEnvelope) { value.keyVersion++ }},
		{name: "wrap nonce", mutate: func(value *installationEnvelope) { value.wrapNonce[0] ^= 1 }},
		{name: "wrapped data key", mutate: func(value *installationEnvelope) { value.wrappedDataKey[0] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := cloneInstallationEnvelope(sealed)
			tc.mutate(&mutated)
			if got, err := openInstallationEnvelope(mutated, &master); !errors.Is(err, ErrCorrupt) || got != nil {
				t.Fatalf("open mutated envelope = %q, %v", got, err)
			}
		})
	}
}

func TestInstallationEnvelopeRewrapPreservesPayload(t *testing.T) {
	oldMaster, newMaster := testKey(1), testKey(2)
	sealed, err := sealInstallationEnvelope(4, []byte(`{"kind":"pending"}`), 1, &oldMaster, bytes.NewReader(bytes.Repeat([]byte{8}, 56)))
	if err != nil {
		t.Fatal(err)
	}
	next, err := rewrapInstallationEnvelope(sealed, &oldMaster, 2, &newMaster, bytes.NewReader(bytes.Repeat([]byte{9}, 12)))
	if err != nil {
		t.Fatal(err)
	}
	if next.revision != sealed.revision || !bytes.Equal(next.payloadNonce, sealed.payloadNonce) || !bytes.Equal(next.payloadCiphertext, sealed.payloadCiphertext) {
		t.Fatal("rewrap changed installation payload")
	}
	if next.keyVersion != 2 || bytes.Equal(next.wrapNonce, sealed.wrapNonce) || bytes.Equal(next.wrappedDataKey, sealed.wrappedDataKey) {
		t.Fatal("rewrap did not replace only installation wrapping material")
	}
	if got, err := openInstallationEnvelope(next, &newMaster); err != nil || !bytes.Equal(got, []byte(`{"kind":"pending"}`)) {
		t.Fatalf("open rewrapped installation envelope = %q, %v", got, err)
	}
}
