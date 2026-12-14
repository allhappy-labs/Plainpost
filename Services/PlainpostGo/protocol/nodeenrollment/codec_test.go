package nodeenrollment

import (
	"bytes"
	"crypto/elliptic"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/accountlifecycle"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func testEvidence(t *testing.T, action Action, replaced *identity.DeviceID) AdmissionEvidenceV1 {
	t.Helper()
	signingX, signingY := elliptic.P256().ScalarBaseMult([]byte{1})
	agreementX, agreementY := elliptic.P256().ScalarBaseMult([]byte{2})
	claimID, nodeID := mustClaimID(t, "11111111-1111-4111-8111-111111111111"), mustDeviceID(t, "22222222-2222-4222-8222-222222222222")
	createdAt := time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC)
	stepUpTarget := nodeID
	stepUpAction := accountlifecycle.ActionEnrollSyncNode
	if action == ActionReplace && replaced != nil {
		stepUpAction = accountlifecycle.ActionReplaceSyncNode
		stepUpTarget = *replaced
	} else if action == ActionReplace {
		stepUpAction = accountlifecycle.ActionReplaceSyncNode
	}
	auth := accountlifecycle.StepUpAuthorization{AuthorizationID: mustAccountID(t, "44444444-4444-4444-8444-444444444444"), AccountID: mustAccountID(t, "55555555-5555-4555-8555-555555555555"), ActorDeviceID: mustDeviceID(t, "66666666-6666-4666-8666-666666666666"), TargetDeviceID: &stepUpTarget, Action: stepUpAction, CurrentCommitDigest: [32]byte{7}, RequestDigest: [32]byte{8}, IssuedAt: createdAt, ExpiresAt: createdAt.Add(5 * time.Minute), ServerKeyID: "recovery-authorization-2026-08", ServerSignature: bytes.Repeat([]byte{9}, 64)}
	return AdmissionEvidenceV1{AccountID: auth.AccountID, TrustEpoch: 1, ApproverDeviceID: auth.ActorDeviceID, ClaimID: claimID, NodeDeviceID: nodeID, Action: action, ReplacedNodeID: replaced, SigningPublicKey: elliptic.Marshal(elliptic.P256(), signingX, signingY), AgreementPublicKey: elliptic.Marshal(elliptic.P256(), agreementX, agreementY), NoiseStaticPublicKey: bytes.Repeat([]byte{3}, 32), EndpointDigest: [32]byte{6}, MatchingTranscriptDigest: [32]byte{10}, StepUp: auth}
}
func mustAccountID(t *testing.T, value string) account.ID {
	t.Helper()
	result, err := account.ParseID(value)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func mustDeviceID(t *testing.T, value string) identity.DeviceID {
	t.Helper()
	result, err := identity.ParseDeviceID(value)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func mustClaimID(t *testing.T, value string) identity.ClaimID {
	t.Helper()
	result, err := identity.ParseClaimID(value)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestAdmissionEvidenceCodecRejectsNonCanonicalActionDependentEvidence(t *testing.T) {
	evidence := testEvidence(t, ActionEnroll, nil)
	wire, err := EncodeAdmissionEvidence(evidence)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err := DecodeAdmissionEvidence(wire); err != nil || !reflect.DeepEqual(decoded, evidence) {
		t.Fatalf("evidence round trip = %#v, %v", decoded, err)
	}
	if _, err := DecodeAdmissionEvidence(append([]byte(" "), wire...)); err == nil {
		t.Fatal("accepted noncanonical whitespace")
	}
	if _, err := DecodeAdmissionEvidence(append(wire[:len(wire)-1], []byte(`,"unexpected":true}`)...)); err == nil {
		t.Fatal("accepted unknown field")
	}
	duplicate := bytes.Replace(wire, []byte(`"kind":`), []byte(`"kind":"account.sync-node-admission-evidence.v1","kind":`), 1)
	if _, err := DecodeAdmissionEvidence(duplicate); err == nil {
		t.Fatal("accepted duplicate field")
	}

	old := mustDeviceID(t, "33333333-3333-4333-8333-333333333333")
	if _, err := EncodeAdmissionEvidence(testEvidence(t, ActionEnroll, &old)); err == nil {
		t.Fatal("enroll accepted replaced node")
	}
	if _, err := EncodeAdmissionEvidence(testEvidence(t, ActionReplace, nil)); err == nil {
		t.Fatal("replace accepted missing replaced node")
	}
	zeroNoise := testEvidence(t, ActionEnroll, nil)
	zeroNoise.NoiseStaticPublicKey = make([]byte, 32)
	if _, err := EncodeAdmissionEvidence(zeroNoise); err == nil {
		t.Fatal("admission evidence accepted all-zero X25519 public key")
	}
}

func TestCleanupCapabilityV1IsClosedAndCanonical(t *testing.T) {
	capability := CleanupCapabilityV1{
		AccountID:    mustAccountID(t, "88888888-8888-4888-8888-888888888888"),
		ClaimID:      mustClaimID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc"),
		NodeDeviceID: mustDeviceID(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd"),
		TargetHandle: [32]byte{1}, CleanupCredential: [32]byte{2}, DeletionGeneration: 1,
		IssuedAt: time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC),
	}
	capabilityWire, err := EncodeCleanupCapability(capability)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecodeCleanupCapability(capabilityWire); err != nil || !reflect.DeepEqual(got, capability) {
		t.Fatalf("capability round trip = %#v, %v", got, err)
	}
	if _, err := DecodeCleanupCapability(append(capabilityWire, ' ')); err == nil {
		t.Fatal("accepted noncanonical capability")
	}
}
