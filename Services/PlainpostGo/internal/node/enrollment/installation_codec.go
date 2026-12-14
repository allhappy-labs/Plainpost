package enrollment

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var errInstallationCorrupt = errors.New("installation state is corrupt")

// installationDocument is intentionally an internal, closed canonical form.
// The SQL row owns the revision; plaintext never duplicates it.
type installationDocument struct {
	Active            *installationActive    `json:"active,omitempty"`
	AgreementScalar   string                 `json:"agreementScalar"`
	Bootstrap         *installationBootstrap `json:"bootstrap,omitempty"`
	Kind              string                 `json:"kind"`
	NodeID            string                 `json:"nodeID"`
	NoiseStaticScalar string                 `json:"noiseStaticScalar"`
	SetupSeed         string                 `json:"setupSeed"`
	SigningScalar     string                 `json:"signingScalar"`
}

type installationBootstrap struct {
	CapabilityID     string `json:"capabilityID"`
	NodeDeviceID     string `json:"nodeDeviceID"`
	SigningKeyDigest string `json:"signingKeyDigest"`
	Consumed         bool   `json:"consumed"`
}

// installationActive is a v4 (Node account) active state.
type installationActive struct {
	AccountID                  string `json:"accountID"`
	ActivationTranscriptDigest string `json:"activationTranscriptDigest"`
	ActivationVersion          uint16 `json:"activationVersion"`
	CleanupCapabilityWire      string `json:"cleanupCapabilityWire"`
	EvidenceWire               string `json:"evidenceWire"`
	NodeID                     string `json:"nodeID"`
	TrustCommitDigest          string `json:"trustCommitDigest"`
	TrustCommitWire            string `json:"trustCommitWire"`
	TrustEpoch                 uint64 `json:"trustEpoch"`
}

// preCleanupDocument reports whether wire is an installation document an
// earlier version wrote: a pending Central claim, a Central activation, or a
// Node account with the Central fields earlier versions kept. It reads only
// the kind and the active state's keys.
func preCleanupDocument(wire []byte) bool {
	var document struct {
		Kind   string                     `json:"kind"`
		Active map[string]json.RawMessage `json:"active"`
	}
	if json.Unmarshal(wire, &document) != nil {
		return false
	}
	if document.Kind == "pending" {
		return true
	}
	if document.Kind != "active" || document.Active == nil {
		return false
	}
	var version uint16
	if raw, ok := document.Active["activationVersion"]; !ok || json.Unmarshal(raw, &version) != nil || version != ActivationVersionNodeAccount {
		return true
	}
	for _, key := range []string{"centralAudience", "leaseWire", "refreshWire", "resultWire"} {
		if _, ok := document.Active[key]; ok {
			return true
		}
	}
	return false
}

func encodeInstallationState(state InstallationState) ([]byte, error) {
	if !validState(state) || state.Revision == 0 {
		return nil, errInstallationCorrupt
	}
	document := installationDocument{
		AgreementScalar:   b64(state.Identity.AgreementScalar[:]),
		NodeID:            state.Identity.NodeID.String(),
		NoiseStaticScalar: b64(state.Identity.NoiseStaticScalar[:]),
		SetupSeed:         b64(state.Identity.SetupSeed[:]),
		SigningScalar:     b64(state.Identity.SigningScalar[:]),
	}
	if state.Bootstrap != nil {
		document.Bootstrap = &installationBootstrap{CapabilityID: state.Bootstrap.CapabilityID.String(), Consumed: state.Bootstrap.Consumed, NodeDeviceID: state.Bootstrap.NodeDeviceID.String(), SigningKeyDigest: b64(state.Bootstrap.SigningKeyDigest[:])}
	}
	switch {
	case state.Active != nil:
		active, err := encodeActive(state.Identity, state.Active)
		if err != nil {
			return nil, errInstallationCorrupt
		}
		document.Kind, document.Active = "active", active
	default:
		document.Kind = "identity_ready"
	}
	wire, err := json.Marshal(document)
	if err != nil || len(wire) == 0 || len(wire) > 131072 {
		return nil, errInstallationCorrupt
	}
	return wire, nil
}

func decodeInstallationState(revision uint64, wire []byte) (InstallationState, error) {
	if revision == 0 || len(wire) == 0 || len(wire) > 131072 || !strictJSONObject(wire) {
		return InstallationState{}, errInstallationCorrupt
	}
	if preCleanupDocument(wire) {
		return InstallationState{}, ErrPreCleanupInstallation
	}
	var document installationDocument
	decoder := json.NewDecoder(bytes.NewReader(wire))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return InstallationState{}, errInstallationCorrupt
	}
	canonical, err := json.Marshal(document)
	if err != nil || !bytes.Equal(canonical, wire) {
		return InstallationState{}, errInstallationCorrupt
	}
	node, err := identity.ParseDeviceID(document.NodeID)
	if err != nil {
		return InstallationState{}, errInstallationCorrupt
	}
	value := InstallationState{Revision: revision, Identity: Identity{NodeID: node}}
	if !decode32(document.SigningScalar, &value.Identity.SigningScalar) || !decode32(document.AgreementScalar, &value.Identity.AgreementScalar) || !decode32(document.NoiseStaticScalar, &value.Identity.NoiseStaticScalar) || !decode32(document.SetupSeed, &value.Identity.SetupSeed) || !validIdentity(value.Identity) {
		return InstallationState{}, errInstallationCorrupt
	}
	if document.Bootstrap != nil {
		capabilityID, capabilityErr := ParseBootstrapCapabilityID(document.Bootstrap.CapabilityID)
		bootstrapNode, nodeErr := identity.ParseDeviceID(document.Bootstrap.NodeDeviceID)
		bootstrap := BootstrapState{CapabilityID: capabilityID, NodeDeviceID: bootstrapNode, Consumed: document.Bootstrap.Consumed}
		if capabilityErr != nil || nodeErr != nil || !decode32(document.Bootstrap.SigningKeyDigest, &bootstrap.SigningKeyDigest) || !validBootstrapState(bootstrap, value.Identity) {
			return InstallationState{}, errInstallationCorrupt
		}
		value.Bootstrap = &bootstrap
	}
	switch document.Kind {
	case "identity_ready":
		if document.Active != nil {
			return InstallationState{}, errInstallationCorrupt
		}
	case "active":
		if document.Active == nil {
			return InstallationState{}, errInstallationCorrupt
		}
		active, err := decodeActive(value.Identity, document.Active)
		if err != nil {
			return InstallationState{}, errInstallationCorrupt
		}
		value.Active = active
	default:
		return InstallationState{}, errInstallationCorrupt
	}
	if !validState(value) {
		return InstallationState{}, errInstallationCorrupt
	}
	return value, nil
}

func encodeActive(identity Identity, active *ActiveState) (*installationActive, error) {
	if active == nil || active.ActivationVersion != ActivationVersionNodeAccount || active.AccountID.IsZero() || active.NodeID != identity.NodeID || active.TrustEpoch == 0 || active.TrustCommitDigest == [32]byte{} || active.ActivationTranscriptDigest == [32]byte{} || !validWire(active.TrustCommitWire) || !validWire(active.EvidenceWire) || !validStoredNodeAccount(active) {
		return nil, errInstallationCorrupt
	}
	return &installationActive{AccountID: active.AccountID.String(), ActivationTranscriptDigest: b64(active.ActivationTranscriptDigest[:]), EvidenceWire: b64(active.EvidenceWire), NodeID: active.NodeID.String(), TrustCommitDigest: b64(active.TrustCommitDigest[:]), TrustCommitWire: b64(active.TrustCommitWire), TrustEpoch: uint64(active.TrustEpoch), ActivationVersion: active.ActivationVersion, CleanupCapabilityWire: b64(active.CleanupCapabilityWire)}, nil
}

func decodeActive(local Identity, document *installationActive) (*ActiveState, error) {
	if document == nil || document.ActivationVersion != ActivationVersionNodeAccount {
		return nil, errInstallationCorrupt
	}
	return decodeNodeAccountActive(local, document)
}

// decodeNodeAccountActive decodes a v4 active state: no Central audience,
// result, refresh, lease or cleanup capability; the Node admission commit
// and its evidence only.
func decodeNodeAccountActive(local Identity, document *installationActive) (*ActiveState, error) {
	if document.NodeID != local.NodeID.String() || document.TrustEpoch == 0 {
		return nil, errInstallationCorrupt
	}
	accountID, err := identity.ParseAccountID(document.AccountID)
	if err != nil {
		return nil, errInstallationCorrupt
	}
	value := &ActiveState{AccountID: accountID, NodeID: local.NodeID, TrustEpoch: identity.TrustEpoch(document.TrustEpoch), ActivationVersion: ActivationVersionNodeAccount}
	if !decode32(document.TrustCommitDigest, &value.TrustCommitDigest) || value.TrustCommitDigest == [32]byte{} || !decode32(document.ActivationTranscriptDigest, &value.ActivationTranscriptDigest) || value.ActivationTranscriptDigest == [32]byte{} {
		return nil, errInstallationCorrupt
	}
	var ok bool
	if value.TrustCommitWire, ok = decodeB64(document.TrustCommitWire, 1, 65536); !ok {
		return nil, errInstallationCorrupt
	}
	if value.EvidenceWire, ok = decodeB64(document.EvidenceWire, 1, 65536); !ok {
		return nil, errInstallationCorrupt
	}
	if value.CleanupCapabilityWire, ok = decodeB64(document.CleanupCapabilityWire, 1, 65536); !ok {
		return nil, errInstallationCorrupt
	}
	if !validStoredNodeAccount(value) {
		return nil, errInstallationCorrupt
	}
	return value, nil
}

func strictJSONObject(wire []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(wire))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return false
	}
	if !scanObject(decoder) {
		return false
	}
	_, err = decoder.Token()
	return err == io.EOF
}
func scanObject(decoder *json.Decoder) bool {
	seen := map[string]struct{}{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		key, ok := token.(string)
		if !ok {
			return false
		}
		if _, duplicate := seen[key]; duplicate {
			return false
		}
		seen[key] = struct{}{}
		if !scanJSONValue(decoder) {
			return false
		}
	}
	token, err := decoder.Token()
	return err == nil && token == json.Delim('}')
}
func scanJSONValue(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delimiter, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		return true
	}
	switch delimiter {
	case '{':
		return scanObject(decoder)
	case '[':
		for decoder.More() {
			if !scanJSONValue(decoder) {
				return false
			}
		}
		token, err := decoder.Token()
		return err == nil && token == json.Delim(']')
	default:
		return false
	}
}

func b64(value []byte) string { return base64.RawURLEncoding.EncodeToString(value) }
func decode32(value string, destination *[32]byte) bool {
	decoded, ok := decodeB64(value, 32, 32)
	if !ok {
		return false
	}
	copy(destination[:], decoded)
	return true
}
func decodeB64(value string, minimum, maximum int) ([]byte, bool) {
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	return decoded, err == nil && b64(decoded) == value && len(decoded) >= minimum && len(decoded) <= maximum
}
func validWire(value []byte) bool { return len(value) > 0 && len(value) <= 65536 }
