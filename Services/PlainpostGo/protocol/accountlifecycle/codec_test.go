package accountlifecycle

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestStepUpAuthorizationCodecRejectsNonCanonicalP256Signatures(t *testing.T) {
	value := StepUpAuthorization{
		AuthorizationID: mustLifecycleID(t, "33333333-3333-4333-8333-333333333333"),
		AccountID:       mustLifecycleID(t, "11111111-1111-4111-8111-111111111111"),
		ActorDeviceID:   mustLifecycleDeviceID(t, "22222222-2222-4222-8222-222222222222"),
		Action:          ActionDeleteAccount, CurrentCommitDigest: [32]byte{1}, RequestDigest: [32]byte{2},
		IssuedAt: time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC), ExpiresAt: time.Date(2026, 8, 14, 12, 5, 0, 0, time.UTC),
		ServerKeyID: "recovery-authorization-2026-08", ServerSignature: bytes.Repeat([]byte{9}, 64),
	}
	wire, err := EncodeStepUpAuthorization(value)
	if err != nil {
		t.Fatal(err)
	}
	highS, err := hex.DecodeString("0000000000000000000000000000000000000000000000000000000000000001ffffffff00000000ffffffffffffffffbce6faada7179e84f3b9cac2fc632550")
	if err != nil {
		t.Fatal(err)
	}
	value.ServerSignature = highS
	if _, err := EncodeStepUpAuthorization(value); err == nil {
		t.Fatal("encoded high-S step-up signature")
	}
	mutated := bytes.Replace(wire, []byte(base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{9}, 64))), []byte(base64.RawURLEncoding.EncodeToString(highS)), 1)
	if _, err := DecodeStepUpAuthorization(mutated); err == nil {
		t.Fatal("decoded high-S step-up signature")
	}
}

func mustLifecycleID(t *testing.T, value string) account.ID {
	t.Helper()
	identifier, err := account.ParseID(value)
	if err != nil {
		t.Fatalf("ParseID(%q) error = %v", value, err)
	}
	return identifier
}
func mustLifecycleDeviceID(t *testing.T, value string) identity.DeviceID {
	t.Helper()
	result, err := identity.ParseDeviceID(value)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
