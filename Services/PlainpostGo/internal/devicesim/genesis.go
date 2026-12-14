package devicesim

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

const (
	bootstrapProfileKind = "sync-node.bootstrap-profile.v3"
	presentationPath     = "/v1/bootstrap/enrollment-presentation"
	genesisPath          = "/v1/bootstrap/genesis"
)

// bootstrapProfile is a genesis Server Setup file
// (sync-node.bootstrap-profile.v3).
type bootstrapProfile struct {
	capabilityID     [16]byte
	capability       [32]byte
	origin           string
	nodeID           identity.DeviceID
	signingKeyDigest [32]byte
}

func decodeBootstrapProfile(raw []byte) (bootstrapProfile, error) {
	var wire struct {
		Capability       string `json:"capability"`
		CapabilityID     string `json:"capabilityID"`
		CanonicalOrigin  string `json:"canonicalOrigin"`
		Kind             string `json:"kind"`
		NodeDeviceID     string `json:"nodeDeviceID"`
		Purpose          string `json:"purpose"`
		SigningKeyDigest string `json:"signingKeyDigest"`
	}
	invalid := errors.New("devicesim: the bootstrap is not a genesis Server Setup file")
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil || decoder.More() || wire.Kind != bootstrapProfileKind || wire.Purpose != enrollment.BootstrapPurposeGenesis {
		return bootstrapProfile{}, invalid
	}
	capabilityID, idErr := b64.DecodeString(wire.CapabilityID)
	capability, capabilityErr := b64.DecodeString(wire.Capability)
	digest, digestErr := b64.DecodeString(wire.SigningKeyDigest)
	nodeID, nodeErr := identity.ParseDeviceID(wire.NodeDeviceID)
	if idErr != nil || capabilityErr != nil || digestErr != nil || nodeErr != nil || len(capabilityID) != 16 || len(capability) != 32 || len(digest) != 32 {
		return bootstrapProfile{}, invalid
	}
	if _, err := originAudience(wire.CanonicalOrigin); err != nil {
		return bootstrapProfile{}, err
	}
	return bootstrapProfile{capabilityID: [16]byte(capabilityID), capability: [32]byte(capability), origin: wire.CanonicalOrigin, nodeID: nodeID, signingKeyDigest: [32]byte(digest)}, nil
}

// authorization is the profile's bootstrap Authorization header.
func (p bootstrapProfile) authorization() string {
	return "Plainpost-Bootstrap-v1 " + b64.EncodeToString(p.capabilityID[:]) + "." + b64.EncodeToString(p.capability[:])
}

// presentation is the Node's answer to the enrollment presentation.
type presentation struct {
	signing, agreement, noise, signature []byte
}

// checkPresentation decodes the Node's presentation and checks it against
// the profile, as the apps do: the Node ID, capability, origin and purpose
// match, the signing key is the one the profile pins, and the Node's low-S
// signature verifies.
func checkPresentation(profile bootstrapProfile, raw []byte) (presentation, error) {
	var wire struct {
		AgreementPublicKey    string `json:"agreementPublicKey"`
		CanonicalOrigin       string `json:"canonicalOrigin"`
		CapabilityID          string `json:"capabilityID"`
		Kind                  string `json:"kind"`
		NodeDeviceID          string `json:"nodeDeviceID"`
		NoiseStaticPublicKey  string `json:"noiseStaticPublicKey"`
		PresentationSignature string `json:"presentationSignature"`
		Purpose               string `json:"purpose"`
		SigningPublicKey      string `json:"signingPublicKey"`
	}
	untrusted := errors.New("devicesim: the Node's presentation does not match the bootstrap")
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil || wire.Kind != enrollment.NodePresentationKind {
		return presentation{}, untrusted
	}
	var value presentation
	var errs [4]error
	value.signing, errs[0] = b64.DecodeString(wire.SigningPublicKey)
	value.agreement, errs[1] = b64.DecodeString(wire.AgreementPublicKey)
	value.noise, errs[2] = b64.DecodeString(wire.NoiseStaticPublicKey)
	value.signature, errs[3] = b64.DecodeString(wire.PresentationSignature)
	if errors.Join(errs[:]...) != nil || len(value.noise) != 32 {
		return presentation{}, untrusted
	}
	if wire.NodeDeviceID != profile.nodeID.String() || wire.CapabilityID != b64.EncodeToString(profile.capabilityID[:]) || wire.CanonicalOrigin != profile.origin || wire.Purpose != enrollment.BootstrapPurposeGenesis {
		return presentation{}, untrusted
	}
	if sha256.Sum256(value.signing) != profile.signingKeyDigest {
		return presentation{}, errors.New("devicesim: the Node presented another signing key than the bootstrap pins")
	}
	transcript := trust.NodePresentationTranscript(profile.capabilityID, profile.nodeID, value.signing, value.agreement, value.noise, profile.origin, enrollment.BootstrapPurposeGenesis)
	if !verifyLowS(value.signing, transcript, value.signature) {
		return presentation{}, errors.New("devicesim: the Node's presentation signature does not verify")
	}
	return value, nil
}

// PreparedGenesis is an owner's genesis request built from the Node's
// verified presentation, not yet sent.
type PreparedGenesis struct {
	Body []byte // POST /v1/bootstrap/genesis body

	config  Config
	profile bootstrapProfile
	client  *http.Client
	state   deviceState
	sent    bool // a 200 answered p.Body
}

// PrepareGenesis fetches and checks the Node's presentation and builds the
// owner's (a macOS device) genesis and admission of the Node, with a fresh
// account and device ID and fresh keys.
func PrepareGenesis(ctx context.Context, config Config, profileWire []byte, label string) (*PreparedGenesis, error) {
	if err := checkStateDirectory(config.StateDir); err != nil {
		return nil, err
	}
	if !trust.ValidNodeDeviceLabel(label) {
		return nil, errors.New("devicesim: the device label is invalid")
	}
	profile, err := decodeBootstrapProfile(profileWire)
	if err != nil {
		return nil, err
	}
	client := httpClient(config)
	host, err := originHost(profile.origin)
	if err != nil {
		return nil, err
	}
	response, err := send(ctx, client, host, http.MethodPost, presentationPath, nil, http.Header{"Authorization": {profile.authorization()}})
	if err != nil {
		return nil, err
	}
	if response.Status != http.StatusOK {
		return nil, problem(response)
	}
	presented, err := checkPresentation(profile, response.Body)
	if err != nil {
		return nil, err
	}
	prepared, err := buildGenesis(profile, presented, label, !config.AllowOperatorAdmission)
	if err != nil {
		return nil, err
	}
	prepared.config, prepared.client = config, client
	return prepared, nil
}

// buildGenesis is the owner's trust v2 genesis: the owner device as the
// personal chain's admin and the Node, with the Node's own presentation as
// evidence.
func buildGenesis(profile bootstrapProfile, presented presentation, label string, noOperatorAdmission bool) (*PreparedGenesis, error) {
	signing, err := newKey()
	if err != nil {
		return nil, err
	}
	agreement, err := newKey()
	if err != nil {
		return nil, err
	}
	accountID := identity.AccountID(uuid.New())
	ownerID := identity.DeviceID(uuid.New())
	personID := account.PersonID(uuid.New())
	epoch, _ := identity.NewTrustEpoch(1)
	sign := func(transcript []byte) ([]byte, error) { return lowSSignature(signing, transcript) }

	evidenceWire, err := trust.EncodeNodeGenesisEvidenceV2(trust.NodeGenesisEvidenceV2{AccountID: accountID, NodeID: profile.nodeID, SigningKey: presented.signing, AgreementKey: presented.agreement, NoiseStaticPublicKey: presented.noise, CapabilityID: profile.capabilityID, CanonicalOrigin: profile.origin, PresentationSignature: presented.signature})
	if err != nil {
		return nil, fmt.Errorf("devicesim: genesis evidence: %w", err)
	}
	owner := account.DeviceTrustRecordV2{AccountID: accountID, Epoch: epoch, Revision: 1, DeviceID: ownerID, PersonID: personID, Kind: account.RecordKindDevice, Platform: PlatformMacOS, Role: account.RoleAdmin, Suite: account.SuiteP256V1, PublicBundle: account.DeviceBundle{SigningKey: publicOf(signing), AgreementKey: publicOf(agreement)}, SignerDeviceID: ownerID}
	node := account.DeviceTrustRecordV2{AccountID: accountID, Epoch: epoch, Revision: 1, DeviceID: profile.nodeID, Kind: account.RecordKindNode, Suite: account.SuiteP256V1, PublicBundle: account.DeviceBundle{SigningKey: presented.signing, AgreementKey: presented.agreement}, SignerDeviceID: ownerID}
	for _, record := range []*account.DeviceTrustRecordV2{&owner, &node} {
		if record.Signature, err = sign(account.TrustRecordV2Transcript(*record)); err != nil {
			return nil, err
		}
	}
	members := []account.DeviceTrustRecordV2{owner, node}
	sortMembers(members)
	targets := []identity.DeviceID{members[0].DeviceID, members[1].DeviceID}
	state := account.TrustStateV2{AccountID: accountID, Epoch: epoch, Revision: 1, Transition: account.TrustTransitionV2{Kind: account.TransitionV2Genesis, TargetDeviceIDs: targets, PriorRecordDigests: []account.PriorRecordDigest{}, EvidenceDigest: trust.EvidenceDigestV2(evidenceWire)}, Policy: account.TrustPolicyV2{Audience: account.AudiencePersonal, NoOperatorAdmission: noOperatorAdmission}, Members: members, SignerDeviceID: ownerID}
	if state.Signature, err = sign(account.TrustStateV2Transcript(state)); err != nil {
		return nil, err
	}
	body, err := enrollment.EncodeGenesisRequest(trust.HistoryEntryV2{State: state, Evidence: evidenceWire}, label)
	if err != nil {
		return nil, fmt.Errorf("devicesim: genesis request: %w", err)
	}
	return &PreparedGenesis{Body: body, profile: profile, state: deviceState{
		AccountID: accountID.String(), DeviceID: ownerID.String(), NodeID: profile.nodeID.String(), Origin: profile.origin, Platform: PlatformMacOS, TrustEpoch: 1,
		PersonID: identity.DeviceID(personID).String(), Role: account.RoleAdmin,
		SigningScalar: b64.EncodeToString(scalarSlice(signing)), AgreementScalar: b64.EncodeToString(scalarSlice(agreement)),
		NodeSigningPublicKey: b64.EncodeToString(presented.signing),
	}}, nil
}

func sortMembers(members []account.DeviceTrustRecordV2) {
	slices.SortFunc(members, func(left, right account.DeviceTrustRecordV2) int {
		return bytes.Compare(left.DeviceID[:], right.DeviceID[:])
	})
}

// Send sends body (normally p.Body) to POST /v1/bootstrap/genesis with the
// bootstrap Authorization. A body that is p.Body re-encoded (another JSON
// escaping or spacing) is sent as p.Body, byte for byte, as the apps resend
// their exact request. Every status is an answer.
func (p *PreparedGenesis) Send(ctx context.Context, body []byte) (Response, error) {
	host, err := originHost(p.profile.origin)
	if err != nil {
		return Response{}, err
	}
	prepared := sameJSON(body, p.Body)
	if prepared {
		body = p.Body
	}
	response, err := send(ctx, p.client, host, http.MethodPost, genesisPath, body, http.Header{"Authorization": {p.profile.authorization()}})
	if err != nil {
		return Response{}, err
	}
	if response.Status == http.StatusOK && prepared {
		var result struct {
			NodeID string `json:"nodeID"`
		}
		if json.Unmarshal(response.Body, &result) == nil && result.NodeID == p.profile.nodeID.String() {
			p.sent = true
		}
	}
	return response, nil
}

// Commit persists the owner's membership; only after the Node answered
// p.Body with 200.
func (p *PreparedGenesis) Commit() (*Device, error) {
	if !p.sent {
		return nil, errors.New("devicesim: the genesis was not accepted")
	}
	return createState(p.config, p.state)
}

// Genesis is PrepareGenesis, Send(p.Body) and Commit: the device becomes
// the account's macOS owner.
func Genesis(ctx context.Context, config Config, profile []byte, label string) (*Device, error) {
	prepared, err := PrepareGenesis(ctx, config, profile, label)
	if err != nil {
		return nil, err
	}
	response, err := prepared.Send(ctx, prepared.Body)
	if err != nil {
		return nil, err
	}
	if response.Status != http.StatusOK {
		return nil, problem(response)
	}
	return prepared.Commit()
}

// sameJSON reports whether left and right are the same JSON value.
func sameJSON(left, right []byte) bool {
	if bytes.Equal(left, right) {
		return true
	}
	decode := func(raw []byte) (any, bool) {
		var value any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if decoder.Decode(&value) != nil || decoder.More() {
			return nil, false
		}
		return value, true
	}
	a, okA := decode(left)
	b, okB := decode(right)
	return okA && okB && reflect.DeepEqual(a, b)
}
