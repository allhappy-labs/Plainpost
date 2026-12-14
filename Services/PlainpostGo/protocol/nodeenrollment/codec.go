package nodeenrollment

import (
	"bytes"
	"crypto/ecdh"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/accountlifecycle"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const maxWireBytes = 64 * 1024

func EncodeAdmissionEvidence(value AdmissionEvidenceV1) ([]byte, error) {
	if !validEvidence(value) {
		return nil, errors.New("node enrollment evidence is invalid")
	}
	stepUp, err := accountlifecycle.EncodeStepUpAuthorization(value.StepUp)
	if err != nil {
		return nil, errors.New("node enrollment evidence is invalid")
	}
	var replaced any = nil
	if value.ReplacedNodeID != nil {
		replaced = value.ReplacedNodeID.String()
	}
	var stepUpObject any
	if err := json.Unmarshal(stepUp, &stepUpObject); err != nil {
		return nil, errors.New("node enrollment evidence is invalid")
	}
	return json.Marshal(map[string]any{"kind": "account.sync-node-admission-evidence.v1", "accountID": value.AccountID.String(), "trustEpoch": strconv.FormatUint(value.TrustEpoch.Uint64(), 10), "approverDeviceID": value.ApproverDeviceID.String(), "claimID": value.ClaimID.String(), "nodeDeviceID": value.NodeDeviceID.String(), "action": value.Action, "replacedNodeID": replaced, "signingPublicKey": base64.RawURLEncoding.EncodeToString(value.SigningPublicKey), "agreementPublicKey": base64.RawURLEncoding.EncodeToString(value.AgreementPublicKey), "noiseStaticPublicKey": base64.RawURLEncoding.EncodeToString(value.NoiseStaticPublicKey), "endpointDigest": encode32(value.EndpointDigest), "matchingTranscriptDigest": encode32(value.MatchingTranscriptDigest), "stepUp": stepUpObject})
}

func DecodeAdmissionEvidence(document []byte) (AdmissionEvidenceV1, error) {
	if !validDocument(document) {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	fields, err := exactObject(document, "kind", "accountID", "trustEpoch", "approverDeviceID", "claimID", "nodeDeviceID", "action", "replacedNodeID", "signingPublicKey", "agreementPublicKey", "noiseStaticPublicKey", "endpointDigest", "matchingTranscriptDigest", "stepUp")
	if err != nil || string(fields["kind"]) != `"account.sync-node-admission-evidence.v1"` {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	accountID, err := decodeAccountID(fields["accountID"])
	if err != nil {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	epoch, err := decodeEpoch(fields["trustEpoch"])
	if err != nil {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	approver, err := decodeDeviceID(fields["approverDeviceID"])
	if err != nil {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	claim, err := decodeClaimID(fields["claimID"])
	if err != nil {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	node, err := decodeDeviceID(fields["nodeDeviceID"])
	if err != nil {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	var replaced *identity.DeviceID
	if !bytes.Equal(fields["replacedNodeID"], []byte("null")) {
		item, err := decodeDeviceID(fields["replacedNodeID"])
		if err != nil {
			return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
		}
		replaced = &item
	}
	signing, err := decodeBytes(fields["signingPublicKey"], 65, 65)
	if err != nil {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	agreement, err := decodeBytes(fields["agreementPublicKey"], 65, 65)
	if err != nil {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	noise, err := decodeBytes(fields["noiseStaticPublicKey"], 32, 32)
	if err != nil {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	endpoint, err := decode32(fields["endpointDigest"])
	if err != nil {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	matching, err := decode32(fields["matchingTranscriptDigest"])
	if err != nil {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	stepUp, err := accountlifecycle.DecodeStepUpAuthorization(fields["stepUp"])
	if err != nil {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is invalid")
	}
	value := AdmissionEvidenceV1{AccountID: accountID, TrustEpoch: epoch, ApproverDeviceID: approver, ClaimID: claim, NodeDeviceID: node, Action: Action(stringValue(fields["action"])), ReplacedNodeID: replaced, SigningPublicKey: signing, AgreementPublicKey: agreement, NoiseStaticPublicKey: noise, EndpointDigest: endpoint, MatchingTranscriptDigest: matching, StepUp: stepUp}
	canonical, err := EncodeAdmissionEvidence(value)
	if err != nil || !bytes.Equal(canonical, document) {
		return AdmissionEvidenceV1{}, errors.New("node enrollment evidence is not canonical")
	}
	return value, nil
}

func validWholeSecond(value time.Time) bool {
	return !value.IsZero() && value.Equal(value.UTC().Truncate(time.Second))
}

func validEvidence(value AdmissionEvidenceV1) bool {
	return !value.AccountID.IsZero() && value.TrustEpoch != 0 && !value.ApproverDeviceID.IsZero() && !value.ClaimID.IsZero() && !value.NodeDeviceID.IsZero() && validStepUpBinding(value) && validP256PublicKey(value.SigningPublicKey) && validP256PublicKey(value.AgreementPublicKey) && validX25519PublicKey(value.NoiseStaticPublicKey) && value.EndpointDigest != [32]byte{} && value.MatchingTranscriptDigest != [32]byte{} && value.StepUp.AuthorizationID != account.ID{} && value.StepUp.AccountID == value.AccountID && value.StepUp.ActorDeviceID == value.ApproverDeviceID && validTimes(value.StepUp.IssuedAt, value.StepUp.ExpiresAt)
}

func validStepUpBinding(value AdmissionEvidenceV1) bool {
	if value.StepUp.TargetDeviceID == nil {
		return false
	}
	if value.Action == ActionEnroll {
		return value.ReplacedNodeID == nil && value.StepUp.Action == accountlifecycle.ActionEnrollSyncNode && *value.StepUp.TargetDeviceID == value.NodeDeviceID
	}
	return value.Action == ActionReplace && value.ReplacedNodeID != nil && value.StepUp.Action == accountlifecycle.ActionReplaceSyncNode && *value.StepUp.TargetDeviceID == *value.ReplacedNodeID
}
func validP256PublicKey(value []byte) bool {
	x, y := elliptic.Unmarshal(elliptic.P256(), value)
	return x != nil && y != nil
}

// validX25519PublicKey accepts only the canonical 32-byte encoding of a
// non-low-order X25519 public key. crypto/ecdh owns curve parsing and the
// contributory-behavior check; the explicit field bound rejects alternate
// encodings that RFC 7748 decoders otherwise reduce modulo 2^255-19.
func validX25519PublicKey(value []byte) bool {
	if len(value) != 32 || !canonicalX25519FieldElement(value) {
		return false
	}
	curve := ecdh.X25519()
	public, err := curve.NewPublicKey(value)
	if err != nil {
		return false
	}
	validationScalar := [32]byte{1}
	private, err := curve.NewPrivateKey(validationScalar[:])
	if err != nil {
		return false
	}
	_, err = private.ECDH(public)
	return err == nil
}

func canonicalX25519FieldElement(value []byte) bool {
	// 2^255-19, little endian. A canonical field encoding is strictly less.
	modulus := [32]byte{0xed, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f}
	for index := len(value) - 1; index >= 0; index-- {
		if value[index] < modulus[index] {
			return true
		}
		if value[index] > modulus[index] {
			return false
		}
	}
	return false
}
func validTimes(created, expires time.Time) bool {
	return !created.IsZero() && !expires.IsZero() && created.Equal(created.UTC().Truncate(time.Second)) && expires.Equal(expires.UTC().Truncate(time.Second)) && created.Before(expires) && expires.Sub(created) <= 5*time.Minute
}
func validDocument(value []byte) bool {
	return len(value) > 0 && len(value) <= maxWireBytes && json.Valid(value) && rejectDuplicateJSON(value) == nil
}
func rejectDuplicateJSON(document []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	if err := scanJSONValue(decoder); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}
func scanJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, composite := token.(json.Delim)
	if !composite {
		return nil
	}
	switch delimiter {
	case '{':
		seen := map[string]struct{}{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("object key is invalid")
			}
			if _, duplicate := seen[key]; duplicate {
				return fmt.Errorf("duplicate object key %q", key)
			}
			seen[key] = struct{}{}
			if err := scanJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return errors.New("object is not closed")
		}
	case '[':
		for decoder.More() {
			if err := scanJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return errors.New("array is not closed")
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}
	return nil
}
func exactObject(value []byte, keys ...string) (map[string]json.RawMessage, error) {
	var output map[string]json.RawMessage
	if json.Unmarshal(value, &output) != nil || len(output) != len(keys) {
		return nil, errors.New("invalid object")
	}
	for _, key := range keys {
		if _, ok := output[key]; !ok {
			return nil, errors.New("invalid object")
		}
	}
	return output, nil
}
func stringValue(value []byte) string {
	var output string
	_ = json.Unmarshal(value, &output)
	return output
}
func decodeAccountID(value []byte) (account.ID, error) { return account.ParseID(stringValue(value)) }
func decodeDeviceID(value []byte) (identity.DeviceID, error) {
	return identity.ParseDeviceID(stringValue(value))
}
func decodeClaimID(value []byte) (identity.ClaimID, error) {
	return identity.ParseClaimID(stringValue(value))
}
func decodeEpoch(value []byte) (identity.TrustEpoch, error) {
	number, err := strconv.ParseUint(stringValue(value), 10, 64)
	if err != nil || strconv.FormatUint(number, 10) != stringValue(value) {
		return 0, errors.New("invalid epoch")
	}
	return identity.NewTrustEpoch(number)
}
func encode32(value [32]byte) string { return base64.RawURLEncoding.EncodeToString(value[:]) }
func decode32(value []byte) ([32]byte, error) {
	var output [32]byte
	raw, err := decodeBytes(value, 32, 32)
	if err != nil {
		return output, err
	}
	copy(output[:], raw)
	return output, nil
}
func decodeBytes(value []byte, min, max int) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(stringValue(value))
	if err != nil || len(raw) < min || len(raw) > max || base64.RawURLEncoding.EncodeToString(raw) != stringValue(value) {
		return nil, errors.New("invalid bytes")
	}
	return raw, nil
}
func decodeTime(value []byte) (time.Time, error) {
	raw := stringValue(value)
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil || string(canonicalTime(parsed)) != raw {
		return time.Time{}, errors.New("invalid timestamp")
	}
	return parsed, nil
}
