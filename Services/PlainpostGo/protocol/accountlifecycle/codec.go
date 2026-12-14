package accountlifecycle

import (
	"bytes"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	ActionAddDevice       Action = "add_device"
	maxLifecycleWireBytes        = 64 * 1024
)

type Action string

const (
	ActionRevokeDevice               Action = "revoke_device"
	ActionSuspendDevice              Action = "suspend_device"
	ActionDeleteAccount              Action = "delete_account"
	ActionRecoverAccount             Action = "recover_account"
	ActionEnrollSyncNode             Action = "enroll_sync_node"
	ActionReplaceSyncNode            Action = "replace_sync_node"
	ActionChangeNotificationProducer Action = "change_notification_producer"
	// ActionMoveTrustToNode authorizes the one-time handoff of a
	// Central-rooted account's trust ordering to its Sync Node, the target.
	ActionMoveTrustToNode Action = "move_trust_to_node"
)

type StepUpAuthorization struct {
	AuthorizationID     account.ID
	AccountID           account.ID
	ActorDeviceID       identity.DeviceID
	TargetDeviceID      *identity.DeviceID
	Action              Action
	CurrentCommitDigest [32]byte
	RequestDigest       [32]byte
	IssuedAt            time.Time
	ExpiresAt           time.Time
	ServerKeyID         string
	ServerSignature     []byte
}

type stepUpAuthorizationWire struct {
	Kind                string  `json:"kind"`
	AuthorizationID     string  `json:"authorizationID"`
	AccountID           string  `json:"accountID"`
	ActorDeviceID       string  `json:"actorDeviceID"`
	TargetDeviceID      *string `json:"targetDeviceID"`
	Action              Action  `json:"action"`
	CurrentCommitDigest string  `json:"currentCommitDigest"`
	RequestDigest       string  `json:"requestDigest"`
	IssuedAt            string  `json:"issuedAt"`
	ExpiresAt           string  `json:"expiresAt"`
	ServerKeyID         string  `json:"serverKeyID"`
	ServerSignature     string  `json:"serverSignature"`
}

func EncodeStepUpAuthorization(value StepUpAuthorization) ([]byte, error) {
	wire, err := encodeStepUpAuthorizationWire(value)
	if err != nil {
		return nil, err
	}
	document, err := json.Marshal(stepUpAuthorizationObject(wire))
	if err != nil || len(document) > maxLifecycleWireBytes {
		return nil, errors.New("step-up authorization is invalid")
	}
	return document, nil
}

func DecodeStepUpAuthorization(document []byte) (StepUpAuthorization, error) {
	if !validDocument(document) {
		return StepUpAuthorization{}, errors.New("step-up authorization is invalid")
	}
	value, err := decodeStepUpAuthorizationWire(document)
	if err != nil {
		return StepUpAuthorization{}, err
	}
	canonical, err := EncodeStepUpAuthorization(value)
	if err != nil || !bytes.Equal(canonical, document) {
		return StepUpAuthorization{}, errors.New("step-up authorization is not canonical")
	}
	return value, nil
}

func stepUpAuthorizationObject(value stepUpAuthorizationWire) map[string]any {
	return map[string]any{
		"kind": value.Kind, "authorizationID": value.AuthorizationID, "accountID": value.AccountID, "actorDeviceID": value.ActorDeviceID,
		"targetDeviceID": value.TargetDeviceID, "action": value.Action, "currentCommitDigest": value.CurrentCommitDigest, "requestDigest": value.RequestDigest,
		"issuedAt": value.IssuedAt, "expiresAt": value.ExpiresAt, "serverKeyID": value.ServerKeyID, "serverSignature": value.ServerSignature,
	}
}

func encodeStepUpAuthorizationWire(value StepUpAuthorization) (stepUpAuthorizationWire, error) {
	requiresTarget := actionRequiresTarget(value.Action)
	if value.AuthorizationID.IsZero() || value.AccountID.IsZero() || value.ActorDeviceID.IsZero() || !validAction(value.Action) || value.Action == ActionRecoverAccount || requiresTarget != (value.TargetDeviceID != nil) || !validWholeSecond(value.IssuedAt) || !validWholeSecond(value.ExpiresAt) || !value.IssuedAt.Before(value.ExpiresAt) || value.ExpiresAt.Sub(value.IssuedAt) > 5*time.Minute || !validKeyID(value.ServerKeyID) || !validLowSP256Signature(value.ServerSignature) {
		return stepUpAuthorizationWire{}, errors.New("step-up authorization is invalid")
	}
	var target *string
	if value.TargetDeviceID != nil {
		encoded := value.TargetDeviceID.String()
		target = &encoded
	}
	return stepUpAuthorizationWire{
		Kind:                "account.step-up-authorization.v1",
		AuthorizationID:     value.AuthorizationID.String(),
		AccountID:           value.AccountID.String(),
		ActorDeviceID:       value.ActorDeviceID.String(),
		TargetDeviceID:      target,
		Action:              value.Action,
		CurrentCommitDigest: encode32(value.CurrentCommitDigest),
		RequestDigest:       encode32(value.RequestDigest),
		IssuedAt:            encodeTime(value.IssuedAt),
		ExpiresAt:           encodeTime(value.ExpiresAt),
		ServerKeyID:         value.ServerKeyID,
		ServerSignature:     base64.RawURLEncoding.EncodeToString(value.ServerSignature),
	}, nil
}

func decodeStepUpAuthorizationWire(document []byte) (StepUpAuthorization, error) {
	fields, err := exactObject(document, "kind", "authorizationID", "accountID", "actorDeviceID", "targetDeviceID", "action", "currentCommitDigest", "requestDigest", "issuedAt", "expiresAt", "serverKeyID", "serverSignature")
	if err != nil || stringValue(fields["kind"]) != "account.step-up-authorization.v1" {
		return StepUpAuthorization{}, errors.New("step-up authorization is invalid")
	}
	authorizationID, err := decodeID(fields["authorizationID"])
	if err != nil {
		return StepUpAuthorization{}, err
	}
	accountID, err := decodeID(fields["accountID"])
	if err != nil {
		return StepUpAuthorization{}, err
	}
	actorID, err := decodeDeviceID(fields["actorDeviceID"])
	if err != nil {
		return StepUpAuthorization{}, err
	}
	var target *identity.DeviceID
	if !bytes.Equal(fields["targetDeviceID"], []byte("null")) {
		identifier, err := decodeDeviceID(fields["targetDeviceID"])
		if err != nil {
			return StepUpAuthorization{}, err
		}
		target = &identifier
	}
	current, err := decode32(fields["currentCommitDigest"])
	if err != nil {
		return StepUpAuthorization{}, err
	}
	request, err := decode32(fields["requestDigest"])
	if err != nil {
		return StepUpAuthorization{}, err
	}
	issued, err := decodeTime(fields["issuedAt"])
	if err != nil {
		return StepUpAuthorization{}, err
	}
	expires, err := decodeTime(fields["expiresAt"])
	if err != nil {
		return StepUpAuthorization{}, err
	}
	signature, err := decodeBytes(fields["serverSignature"], 64)
	if err != nil {
		return StepUpAuthorization{}, err
	}
	result := StepUpAuthorization{AuthorizationID: authorizationID, AccountID: accountID, ActorDeviceID: actorID, TargetDeviceID: target, Action: Action(stringValue(fields["action"])), CurrentCommitDigest: current, RequestDigest: request, IssuedAt: issued, ExpiresAt: expires, ServerKeyID: stringValue(fields["serverKeyID"]), ServerSignature: signature}
	if _, err := encodeStepUpAuthorizationWire(result); err != nil {
		return StepUpAuthorization{}, err
	}
	return result, nil
}

func validAction(value Action) bool {
	return value == ActionAddDevice || value == ActionRevokeDevice || value == ActionSuspendDevice || value == ActionDeleteAccount || value == ActionRecoverAccount || value == ActionEnrollSyncNode || value == ActionReplaceSyncNode || value == ActionChangeNotificationProducer || value == ActionMoveTrustToNode
}

func validLowSP256Signature(value []byte) bool {
	if len(value) != 64 {
		return false
	}
	n := elliptic.P256().Params().N
	half := new(big.Int).Rsh(new(big.Int).Set(n), 1)
	r := new(big.Int).SetBytes(value[:32])
	s := new(big.Int).SetBytes(value[32:])
	return r.Sign() > 0 && r.Cmp(n) < 0 && s.Sign() > 0 && s.Cmp(half) <= 0
}

func actionRequiresTarget(value Action) bool {
	return value == ActionAddDevice || value == ActionRevokeDevice || value == ActionSuspendDevice || value == ActionEnrollSyncNode || value == ActionReplaceSyncNode || value == ActionChangeNotificationProducer || value == ActionMoveTrustToNode
}

func validDocument(document []byte) bool {
	return len(document) > 0 && len(document) <= maxLifecycleWireBytes && rejectDuplicateJSON(document) == nil
}

func exactObject(document []byte, required ...string) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if json.Unmarshal(document, &object) != nil || len(object) != len(required) {
		return nil, errors.New("object shape is invalid")
	}
	for _, key := range required {
		if _, present := object[key]; !present {
			return nil, errors.New("object shape is invalid")
		}
	}
	return object, nil
}

func stringValue(document []byte) string {
	var result string
	if json.Unmarshal(document, &result) != nil {
		return ""
	}
	return result
}

func decodeID(document []byte) (account.ID, error) {
	return account.ParseID(stringValue(document))
}
func decodeDeviceID(document []byte) (identity.DeviceID, error) {
	return identity.ParseDeviceID(stringValue(document))
}

func encode32(value [32]byte) string { return base64.RawURLEncoding.EncodeToString(value[:]) }

func decode32(document []byte) ([32]byte, error) {
	decoded, err := decodeBytes(document, 32)
	if err != nil {
		return [32]byte{}, err
	}
	var result [32]byte
	copy(result[:], decoded)
	return result, nil
}

func decodeBytes(document []byte, count int) ([]byte, error) {
	value := stringValue(document)
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) != count || base64.RawURLEncoding.EncodeToString(decoded) != value {
		return nil, errors.New("binary field is invalid")
	}
	return decoded, nil
}

func encodeTime(value time.Time) string { return value.UTC().Format(time.RFC3339) }

func decodeTime(document []byte) (time.Time, error) {
	value := stringValue(document)
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil || parsed.Format(time.RFC3339) != value || parsed.Nanosecond() != 0 || value[len(value)-1] != 'Z' {
		return time.Time{}, errors.New("timestamp is invalid")
	}
	return parsed, nil
}

func validWholeSecond(value time.Time) bool {
	return !value.IsZero() && value.Location() == time.UTC && value.Nanosecond() == 0
}

func validKeyID(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z') && !(character >= 'A' && character <= 'Z') && !(character >= '0' && character <= '9') && character != '.' && character != '_' && character != '-' {
			return false
		}
	}
	return true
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
