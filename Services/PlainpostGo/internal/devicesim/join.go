package devicesim

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// JoinCode is what the owner shows a joining device: the Node, the offer
// and the offer's secret.
type JoinCode struct {
	Origin    string
	AccountID identity.AccountID
	NodeID    identity.DeviceID
	OfferID   string
	Secret    []byte
}

type joinCodeWire struct {
	AccountID string `json:"accountID"`
	NodeID    string `json:"nodeID"`
	OfferID   string `json:"offerID"`
	Origin    string `json:"origin"`
	Secret    string `json:"secret"`
}

// MarshalJSON is {accountID, nodeID, offerID, origin, secret (base64url)}.
func (c JoinCode) MarshalJSON() ([]byte, error) {
	return json.Marshal(joinCodeWire{AccountID: c.AccountID.String(), NodeID: c.NodeID.String(), OfferID: c.OfferID, Origin: c.Origin, Secret: b64.EncodeToString(c.Secret)})
}

// UnmarshalJSON is the inverse of MarshalJSON.
func (c *JoinCode) UnmarshalJSON(raw []byte) error {
	var wire joinCodeWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	accountID, accountErr := identity.ParseAccountID(wire.AccountID)
	nodeID, nodeErr := identity.ParseDeviceID(wire.NodeID)
	secret, secretErr := b64.DecodeString(wire.Secret)
	if accountErr != nil || nodeErr != nil || secretErr != nil {
		return errors.New("devicesim: the join code is invalid")
	}
	*c = JoinCode{Origin: wire.Origin, AccountID: accountID, NodeID: nodeID, OfferID: wire.OfferID, Secret: secret}
	return nil
}

// signedDocument is a Node-signed document's kind and payload.
type signedDocument struct {
	Kind      string `json:"kind"`
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

// openDocument decodes a Node-signed document; with nodeSigning it also
// verifies the Node's signature.
func openDocument(raw, nodeSigning []byte) (string, []byte, error) {
	var document signedDocument
	if err := json.Unmarshal(raw, &document); err != nil {
		return "", nil, fmt.Errorf("devicesim: not a Node document: %s", raw)
	}
	payload, payloadErr := b64.DecodeString(document.Payload)
	signature, signatureErr := b64.DecodeString(document.Signature)
	if payloadErr != nil || signatureErr != nil {
		return "", nil, fmt.Errorf("devicesim: not a Node document: %s", raw)
	}
	if nodeSigning != nil && !account.VerifyProtocolSignature(account.OperationNodeDocumentVerify, account.RoleDeviceSigning, nodeSigning, trust.NodeDocumentTranscript(document.Kind, payload), signature) {
		return "", nil, fmt.Errorf("devicesim: %s does not verify under the Node's key", document.Kind)
	}
	return document.Kind, payload, nil
}

// trustChain is the account's verified chain from genesis.
type trustChain struct {
	entries []trust.HistoryEntryV2
	head    trust.TrustCheckpoint
}

// last is the chain's head state.
func (chain trustChain) last() account.TrustStateV2 { return chain.entries[len(chain.entries)-1].State }

// chain reads GET /v1/trust/chain?after=genesis and verifies it with
// trust.ChainV2 from genesis, and the page with the Node's key (nil: the key
// the chain's Node record names, checked by the page's own signature).
func (d *Device) chain(ctx context.Context, nodeSigning []byte) (trustChain, []byte, error) {
	var chain trustChain
	verifier := trust.NewChainV2()
	path := "/v1/trust/chain?after=genesis"
	var bodies [][]byte
	for {
		response, err := d.expect(ctx, http.StatusOK, http.MethodGet, path, nil)
		if err != nil {
			return trustChain{}, nil, err
		}
		_, payload, err := openDocument(response.Body, nil)
		if err != nil {
			return trustChain{}, nil, err
		}
		var fields struct {
			Entries []json.RawMessage `json:"entries"`
			Head    json.RawMessage   `json:"head"`
			More    bool              `json:"more"`
		}
		if err := json.Unmarshal(payload, &fields); err != nil || len(fields.Entries) == 0 {
			return trustChain{}, nil, fmt.Errorf("devicesim: trust chain page: %s", payload)
		}
		for _, raw := range fields.Entries {
			entry, err := trust.DecodeHistoryEntryV2(raw)
			if err != nil {
				return trustChain{}, nil, fmt.Errorf("devicesim: trust chain entry: %w", err)
			}
			if _, err := verifier.Append(entry.State); err != nil {
				return trustChain{}, nil, fmt.Errorf("devicesim: trust chain does not verify: %w", err)
			}
			chain.entries = append(chain.entries, entry)
		}
		if chain.head, err = trust.DecodeTrustCheckpointWire(fields.Head); err != nil {
			return trustChain{}, nil, fmt.Errorf("devicesim: trust chain head: %w", err)
		}
		bodies = append(bodies, response.Body)
		if !fields.More {
			break
		}
		last := chain.entries[len(chain.entries)-1].Checkpoint()
		path = "/v1/trust/chain?afterEpoch=" + strconv.FormatUint(last.Epoch.Uint64(), 10) + "&afterRevision=" + strconv.FormatUint(last.Revision, 10) + "&afterCommitDigest=" + b64.EncodeToString(last.CommitDigest[:])
	}
	if chain.entries[len(chain.entries)-1].Checkpoint() != chain.head {
		return trustChain{}, nil, errors.New("devicesim: the trust chain does not end at its head")
	}
	if nodeSigning == nil {
		node, err := identity.ParseDeviceID(d.state.NodeID)
		if err != nil {
			return trustChain{}, nil, err
		}
		if record, found := trust.NodeRecordV2(chain.last().Members); found && record.DeviceID == node {
			nodeSigning = record.PublicBundle.SigningKey
		}
		if nodeSigning == nil {
			return trustChain{}, nil, errors.New("devicesim: the trust chain has no Node member")
		}
	}
	for _, body := range bodies {
		if _, _, err := openDocument(body, nodeSigning); err != nil {
			return trustChain{}, nil, err
		}
	}
	return chain, nodeSigning, nil
}

// CreateJoinOffer registers a join offer (ten minutes) and returns the
// code a joining device needs.
func (d *Device) CreateJoinOffer(ctx context.Context) (JoinCode, error) {
	membership := d.Membership()
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return JoinCode{}, err
	}
	macKey, err := trust.DeriveNodeJoinMACKey(secret)
	if err != nil {
		return JoinCode{}, err
	}
	offerID := account.ID(uuid.New())
	now := d.now().UTC().Truncate(time.Second)
	offer := trust.NodeJoinOffer{OfferID: offerID, AccountID: membership.AccountID, NodeID: membership.NodeID, CreatorDeviceID: membership.DeviceID, MACKeyDigest: trust.NodeJoinMACKeyDigest(macKey[:]), CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute)}
	if offer.Signature, err = lowSSignature(d.keys.signing, trust.NodeJoinOfferTranscript(offer)); err != nil {
		return JoinCode{}, err
	}
	offerWire, err := trust.EncodeNodeJoinOffer(offer)
	if err != nil {
		return JoinCode{}, fmt.Errorf("devicesim: join offer: %w", err)
	}
	registration, _ := json.Marshal(map[string]any{"kind": "node.join-offer-registration.v1", "offer": json.RawMessage(offerWire), "macKey": b64.EncodeToString(macKey[:])})
	if _, err := d.expect(ctx, http.StatusOK, http.MethodPost, "/v1/trust/join-offers", registration); err != nil {
		return JoinCode{}, err
	}
	d.mu.Lock()
	if d.state.Offers == nil {
		d.state.Offers = map[string]offerState{}
	}
	d.state.Offers[offerID.String()] = offerState{Offer: offerWire, MACKey: b64.EncodeToString(macKey[:])}
	err = d.saveLocked()
	d.mu.Unlock()
	if err != nil {
		return JoinCode{}, err
	}
	return JoinCode{Origin: membership.Origin, AccountID: membership.AccountID, NodeID: membership.NodeID, OfferID: offerID.String(), Secret: secret}, nil
}

// ApproveJoin admits the device that asked to join with offerID for this
// device's own person, with its role: the approver checks the request's MAC
// with the offer's key and commits the admission (an admin or a member may,
// for their own person; Q1 c).
func (d *Device) ApproveJoin(ctx context.Context, offerID string) error {
	d.mu.Lock()
	stored, found := d.state.Offers[offerID]
	nodeSigning := mustDecode(d.state.NodeSigningPublicKey)
	d.mu.Unlock()
	if !found {
		return fmt.Errorf("devicesim: no join offer %s", offerID)
	}
	offer, err := trust.DecodeNodeJoinOffer(stored.Offer)
	if err != nil {
		return fmt.Errorf("devicesim: stored join offer: %w", err)
	}
	macKeyRaw, err := b64.DecodeString(stored.MACKey)
	if err != nil || len(macKeyRaw) != 32 {
		return errors.New("devicesim: stored join offer key is invalid")
	}
	macKey := [32]byte(macKeyRaw)
	response, err := d.expect(ctx, http.StatusOK, http.MethodGet, "/v1/trust/join-offers/"+offerID, nil)
	if err != nil {
		return err
	}
	var state struct {
		State      string          `json:"state"`
		Pending    json.RawMessage `json:"pending"`
		Request    json.RawMessage `json:"request"`
		RequestMAC string          `json:"requestMAC"`
	}
	if err := json.Unmarshal(response.Body, &state); err != nil || state.State != accounttrust.OfferRequested {
		return fmt.Errorf("devicesim: the join offer is not requested: %s", response.Body)
	}
	request, err := trust.DecodeNodeJoinRequest(state.Request)
	if err != nil {
		return fmt.Errorf("devicesim: join request: %w", err)
	}
	mac := trust.NodeJoinRequestMAC(macKey, request)
	if base64.RawURLEncoding.EncodeToString(mac[:]) != state.RequestMAC {
		return errors.New("devicesim: the join request's MAC does not match the offer")
	}
	pending, err := trust.DecodeNodeJoinPending(state.Pending)
	if err != nil {
		return fmt.Errorf("devicesim: pending device: %w", err)
	}
	chain, _, err := d.chain(ctx, nodeSigning)
	if err != nil {
		return err
	}
	commit, err := d.admissionCommit(chain, trust.NodeJoinEvidenceV2{Offer: offer, Request: request, Pending: pending})
	if err != nil {
		return err
	}
	if _, err := d.expect(ctx, http.StatusOK, http.MethodPost, "/v1/trust/commits", commit); err != nil {
		return err
	}
	d.mu.Lock()
	delete(d.state.Offers, offerID)
	err = d.saveLocked()
	d.mu.Unlock()
	return err
}

// admissionCommit is the trust commit request admitting evidence's device
// after chain's head for this device's person, with its role, as the apps
// build it.
func (d *Device) admissionCommit(chain trustChain, evidence trust.NodeJoinEvidenceV2) ([]byte, error) {
	membership := d.Membership()
	previous := chain.last()
	self, found := trust.MemberV2(previous.Members, membership.DeviceID)
	if !found {
		return nil, errors.New("devicesim: this device is not in the account's chain")
	}
	evidenceWire, err := trust.EncodeNodeJoinEvidenceV2(evidence)
	if err != nil {
		return nil, fmt.Errorf("devicesim: join evidence: %w", err)
	}
	request := evidence.Request
	revision := previous.Revision + 1
	record := account.DeviceTrustRecordV2{AccountID: membership.AccountID, Epoch: previous.Epoch, Revision: revision, DeviceID: request.DeviceID, PersonID: self.PersonID, Kind: account.RecordKindDevice, Platform: request.Platform, Role: self.Role, Suite: account.SuiteP256V1, PublicBundle: request.PublicBundle, SignerDeviceID: membership.DeviceID}
	if record.Signature, err = lowSSignature(d.keys.signing, account.TrustRecordV2Transcript(record)); err != nil {
		return nil, err
	}
	members := append(append([]account.DeviceTrustRecordV2(nil), previous.Members...), record)
	sortMembers(members)
	parent := account.TrustCommitV2Digest(previous)
	next := account.TrustStateV2{AccountID: membership.AccountID, Epoch: previous.Epoch, Revision: revision, PreviousCommitDigest: &parent,
		Transition: account.TrustTransitionV2{Kind: account.TransitionV2Admission, TargetDeviceIDs: []identity.DeviceID{record.DeviceID}, PriorRecordDigests: []account.PriorRecordDigest{}, EvidenceDigest: trust.EvidenceDigestV2(evidenceWire)},
		Policy:     previous.Policy, Members: members, SignerDeviceID: membership.DeviceID}
	if next.Signature, err = lowSSignature(d.keys.signing, account.TrustStateV2Transcript(next)); err != nil {
		return nil, err
	}
	entryWire, err := trust.EncodeHistoryEntryV2(trust.HistoryEntryV2{State: next, Evidence: evidenceWire})
	if err != nil {
		return nil, fmt.Errorf("devicesim: history entry: %w", err)
	}
	parentWire, err := trust.EncodeTrustCheckpointWire(chain.head)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"kind": "node.trust-commit-request.v2", "parent": json.RawMessage(parentWire), "entry": json.RawMessage(entryWire)})
}

// PendingJoin is a joining device whose request the Node holds.
type PendingJoin struct {
	config    Config
	client    *http.Client
	code      JoinCode
	offerID   account.ID
	deviceID  identity.DeviceID
	platform  string
	signing   *ecdsa.PrivateKey
	agreement *ecdsa.PrivateKey
}

// SubmitJoin asks to join code's account as a new device with its own keys
// (unauthenticated POST /v1/join/requests, MAC'd with the code's secret).
func SubmitJoin(ctx context.Context, config Config, code JoinCode, label string, platform string) (*PendingJoin, error) {
	if err := checkStateDirectory(config.StateDir); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(config.StateDir, stateFileName)); err == nil {
		return nil, errors.New("devicesim: the state directory already holds a device")
	}
	if platform == "" || len(platform) > 16 {
		return nil, fmt.Errorf("devicesim: platform %q cannot join", platform)
	}
	offerID, err := account.ParseID(code.OfferID)
	if err != nil {
		return nil, errors.New("devicesim: the join code's offer ID is invalid")
	}
	macKey, err := trust.DeriveNodeJoinMACKey(code.Secret)
	if err != nil {
		return nil, errors.New("devicesim: the join code's secret is invalid")
	}
	signing, err := newKey()
	if err != nil {
		return nil, err
	}
	agreement, err := newKey()
	if err != nil {
		return nil, err
	}
	pending := &PendingJoin{config: config, client: httpClient(config), code: code, offerID: offerID, deviceID: identity.DeviceID(uuid.New()), platform: platform, signing: signing, agreement: agreement}
	request := trust.NodeJoinRequest{OfferID: offerID, AccountID: code.AccountID, NodeID: code.NodeID, DeviceID: pending.deviceID, Platform: platform, PublicBundle: account.DeviceBundle{SigningKey: publicOf(signing), AgreementKey: publicOf(agreement)}, Label: label, IssuedAt: clock(config)().UTC().Truncate(time.Second)}
	if request.Signature, err = lowSSignature(signing, trust.NodeJoinRequestTranscript(request)); err != nil {
		return nil, err
	}
	requestWire, err := trust.EncodeNodeJoinRequest(request)
	if err != nil {
		return nil, fmt.Errorf("devicesim: join request: %w", err)
	}
	mac := trust.NodeJoinRequestMAC(macKey, request)
	body, _ := json.Marshal(map[string]any{"kind": "node.join-request-submission.v1", "request": json.RawMessage(requestWire), "mac": b64.EncodeToString(mac[:])})
	host, err := originHost(code.Origin)
	if err != nil {
		return nil, err
	}
	response, err := send(ctx, pending.client, host, http.MethodPost, "/v1/join/requests", body, nil)
	if err != nil {
		return nil, err
	}
	if response.Status != http.StatusOK {
		return nil, problem(response)
	}
	return pending, nil
}

// Wait polls GET /v1/join/requests/{offerID} until the device is admitted,
// then persists its membership (its epoch from the admitted head, the
// Node's key from the account's chain).
func (p *PendingJoin) Wait(ctx context.Context) (*Device, error) {
	host, err := originHost(p.code.Origin)
	if err != nil {
		return nil, err
	}
	var head trust.TrustCheckpoint
	err = poll(ctx, func() (bool, error) {
		issued := clock(p.config)().UTC().Truncate(time.Second)
		proof, err := lowSSignature(p.signing, trust.NodeJoinStatusTranscript(p.offerID, p.deviceID, issued))
		if err != nil {
			return false, err
		}
		header := http.Header{accounttrust.JoinProofHeader: {p.deviceID.String() + " " + issued.Format(time.RFC3339) + " " + b64.EncodeToString(proof)}}
		response, err := send(ctx, p.client, host, http.MethodGet, "/v1/join/requests/"+p.offerID.String(), nil, header)
		if err != nil {
			return false, err
		}
		if response.Status != http.StatusOK {
			return false, problem(response)
		}
		_, payload, err := openDocument(response.Body, nil)
		if err != nil {
			return false, err
		}
		var status struct {
			Head  json.RawMessage `json:"head"`
			State string          `json:"state"`
		}
		if err := json.Unmarshal(payload, &status); err != nil {
			return false, fmt.Errorf("devicesim: join status: %s", payload)
		}
		switch status.State {
		case accounttrust.JoinAdmitted:
			head, err = trust.DecodeTrustCheckpointWire(status.Head)
			return err == nil, err
		case accounttrust.JoinExpired:
			return false, errors.New("devicesim: the join offer expired")
		default:
			return false, nil
		}
	})
	if err != nil {
		return nil, err
	}
	state := deviceState{
		Kind: stateKind, AccountID: p.code.AccountID.String(), DeviceID: p.deviceID.String(), NodeID: p.code.NodeID.String(), Origin: p.code.Origin, Platform: p.platform, TrustEpoch: head.Epoch.Uint64(),
		SigningScalar: b64.EncodeToString(scalarSlice(p.signing)), AgreementScalar: b64.EncodeToString(scalarSlice(p.agreement)),
	}
	// The Node's key is not in the code: the device reads the account's
	// chain with its new membership, takes the key the head names for the
	// Node and checks the page's signature with it.
	// Nothing is persisted before the membership is known.
	probe := &Device{config: p.config, client: p.client, keys: deviceKeys{signing: p.signing, agreement: p.agreement}, state: state, ephemeral: true}
	chain, nodeSigning, err := probe.chain(ctx, nil)
	if err != nil {
		return nil, err
	}
	record, member := trust.MemberV2(chain.last().Members, p.deviceID)
	if !member {
		return nil, errors.New("devicesim: the account's chain does not hold this device")
	}
	state.PersonID, state.Role = identity.DeviceID(record.PersonID).String(), record.Role
	state.NodeSigningPublicKey = b64.EncodeToString(nodeSigning)
	state.Sequence = probe.state.Sequence
	return createState(p.config, state)
}
