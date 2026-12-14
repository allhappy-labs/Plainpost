package trust

import (
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The recovery key vector the Swift apps made: the same seed derives the same
// keys here, so test chains exercise a real key.
func TestRecoveryKeyVectorDerivesTheSameKeys(t *testing.T) {
	raw, err := os.ReadFile("../../../../Protocol/account-v1/fixtures/recovery-key-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Seed, DeviceID, SigningScalar, AgreementScalar, SigningKey, AgreementKey string
	}
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	decode := func(value string) []byte {
		t.Helper()
		decoded, err := base64.RawURLEncoding.DecodeString(value)
		if err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	seed := decode(vector.Seed)
	scalar := func(info string) []byte {
		t.Helper()
		for counter := 0; counter < 256; counter++ {
			candidate, err := hkdf.Key(sha256.New, seed, nil, info+string([]byte{byte(counter)}), 32)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ecdh.P256().NewPrivateKey(candidate); err == nil {
				return candidate
			}
		}
		t.Fatal("no scalar")
		return nil
	}
	for _, check := range []struct{ info, wantScalar, wantPublic string }{
		{"Plainpost.RecoveryKey.v1.signing", vector.SigningScalar, vector.SigningKey},
		{"Plainpost.RecoveryKey.v1.agreement", vector.AgreementScalar, vector.AgreementKey},
	} {
		value := scalar(check.info)
		if b64(value) != check.wantScalar {
			t.Fatalf("%s scalar differs", check.info)
		}
		key, err := ecdh.P256().NewPrivateKey(value)
		if err != nil {
			t.Fatal(err)
		}
		if b64(key.PublicKey().Bytes()) != check.wantPublic {
			t.Fatalf("%s public key differs", check.info)
		}
	}
	idBytes, err := hkdf.Key(sha256.New, seed, nil, "Plainpost.RecoveryKey.v1.device", 16)
	if err != nil {
		t.Fatal(err)
	}
	idBytes[6] = idBytes[6]&0x0f | 0x40
	idBytes[8] = idBytes[8]&0x3f | 0x80
	id, err := identity.ParseDeviceID(vector.DeviceID)
	if err != nil || string(id[:]) != string(idBytes) {
		t.Fatalf("device ID differs: %v", err)
	}
}
