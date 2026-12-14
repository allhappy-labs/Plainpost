package nodeenrollment

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func decodePositiveUInt64(value []byte) (uint64, error) {
	parsed, err := strconv.ParseUint(stringValue(value), 10, 64)
	if err != nil || parsed == 0 || strconv.FormatUint(parsed, 10) != stringValue(value) {
		return 0, errors.New("invalid positive integer")
	}
	return parsed, nil
}

// CleanupCapabilityV1 is the recoverable, Node-only authority for the exact
// deletion target Central atomically registered during admission. It is never
// persisted by Central except in the encrypted admission replay value.
type CleanupCapabilityV1 struct {
	AccountID          account.ID
	ClaimID            identity.ClaimID
	NodeDeviceID       identity.DeviceID
	TargetHandle       [32]byte
	CleanupCredential  [32]byte
	DeletionGeneration uint64
	IssuedAt           time.Time
}

func validCleanupCapability(value CleanupCapabilityV1) bool {
	return !value.AccountID.IsZero() && !value.ClaimID.IsZero() && !value.NodeDeviceID.IsZero() && value.TargetHandle != [32]byte{} && value.CleanupCredential != [32]byte{} && value.TargetHandle != value.CleanupCredential && value.DeletionGeneration > 0 && validWholeSecond(value.IssuedAt)
}
func EncodeCleanupCapability(value CleanupCapabilityV1) ([]byte, error) {
	if !validCleanupCapability(value) {
		return nil, errors.New("cleanup capability is invalid")
	}
	return json.Marshal(map[string]any{"kind": "account.sync-node-cleanup-capability.v1", "accountID": value.AccountID.String(), "claimID": value.ClaimID.String(), "nodeDeviceID": value.NodeDeviceID.String(), "targetHandle": encode32(value.TargetHandle), "cleanupCredential": encode32(value.CleanupCredential), "deletionGeneration": strconv.FormatUint(value.DeletionGeneration, 10), "issuedAt": string(canonicalTime(value.IssuedAt))})
}
func DecodeCleanupCapability(document []byte) (CleanupCapabilityV1, error) {
	if !validDocument(document) {
		return CleanupCapabilityV1{}, errors.New("cleanup capability is invalid")
	}
	fields, err := exactObject(document, "kind", "accountID", "claimID", "nodeDeviceID", "targetHandle", "cleanupCredential", "deletionGeneration", "issuedAt")
	if err != nil || stringValue(fields["kind"]) != "account.sync-node-cleanup-capability.v1" {
		return CleanupCapabilityV1{}, errors.New("cleanup capability is invalid")
	}
	accountID, err := decodeAccountID(fields["accountID"])
	if err != nil {
		return CleanupCapabilityV1{}, errors.New("cleanup capability is invalid")
	}
	claimID, err := decodeClaimID(fields["claimID"])
	if err != nil {
		return CleanupCapabilityV1{}, errors.New("cleanup capability is invalid")
	}
	nodeID, err := decodeDeviceID(fields["nodeDeviceID"])
	if err != nil {
		return CleanupCapabilityV1{}, errors.New("cleanup capability is invalid")
	}
	handle, err := decode32(fields["targetHandle"])
	if err != nil {
		return CleanupCapabilityV1{}, errors.New("cleanup capability is invalid")
	}
	credential, err := decode32(fields["cleanupCredential"])
	if err != nil {
		return CleanupCapabilityV1{}, errors.New("cleanup capability is invalid")
	}
	generation, err := decodePositiveUInt64(fields["deletionGeneration"])
	if err != nil {
		return CleanupCapabilityV1{}, errors.New("cleanup capability is invalid")
	}
	issued, err := decodeTime(fields["issuedAt"])
	if err != nil {
		return CleanupCapabilityV1{}, errors.New("cleanup capability is invalid")
	}
	value := CleanupCapabilityV1{AccountID: accountID, ClaimID: claimID, NodeDeviceID: nodeID, TargetHandle: handle, CleanupCredential: credential, DeletionGeneration: generation, IssuedAt: issued}
	canonical, err := EncodeCleanupCapability(value)
	if err != nil || !bytes.Equal(canonical, document) {
		return CleanupCapabilityV1{}, errors.New("cleanup capability is not canonical")
	}
	return value, nil
}
