package trust

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Sync Node's trust v2 documents, pinned for the Swift half of TF-9
// (Protocol/account-v1/fixtures/node-account-v2.json; trust-transcript.md,
// "Trust v2 on the Sync Node"). PLAINPOST_WRITE_NODE_ACCOUNT_V2_FIXTURE=1
// rewrites it (signatures are fresh each time); TestVectorNodeAccountV2 reads
// it: every document decodes to its exact bytes, and every flow passes, or
// is refused by, the Node's own rules.

type nodeV2Key struct {
	Name            string `json:"name"`
	DeviceID        string `json:"deviceID"`
	PersonID        string `json:"personID,omitempty"`
	Kind            string `json:"kind"`
	Platform        string `json:"platform,omitempty"`
	Role            string `json:"role,omitempty"`
	SigningScalar   string `json:"signingScalar"`
	AgreementScalar string `json:"agreementScalar"`
	SigningKey      string `json:"signingKey"`
	AgreementKey    string `json:"agreementKey"`
}

type nodeV2Step struct {
	Name string `json:"name"`
	Note string `json:"note"`
	Now  string `json:"now"`
	// Evidence is the evidence document's exact bytes (null: none).
	Evidence *string `json:"evidence"`
	// EvidenceDigest is SHA-256 of the evidence's bytes (null: none).
	EvidenceDigest *string `json:"evidenceDigest"`
	// Entry is the account.trust-history-entry.v2's exact bytes.
	Entry        string `json:"entry"`
	CommitDigest string `json:"commitDigest"`
	// Request is the route body that carries the entry (null: the Node
	// makes it itself).
	Request *string `json:"request"`
	// Expect is "accepted" or the Node's refusal: "refused", "node-target",
	// "recovery-refused", "update-required".
	Expect string `json:"expect"`
	// Act is the accepted state's act (trust-transcript.md, Verification).
	Act string `json:"act,omitempty"`
	// Notices is the accepted state's admin notice count.
	Notices int `json:"notices"`
}

type nodeV2Join struct {
	// Offer, Request and Pending are the documents' exact bytes.
	Offer                string `json:"offer"`
	OfferTranscriptHex   string `json:"offerTranscriptHex"`
	Secret               string `json:"secret"`
	MACKey               string `json:"macKey"`
	MACKeyDigest         string `json:"macKeyDigest"`
	Request              string `json:"request"`
	RequestTranscriptHex string `json:"requestTranscriptHex"`
	RequestDigest        string `json:"requestDigest"`
	RequestMAC           string `json:"requestMAC"`
	Pending              string `json:"pending"`
}

type nodeV2Fixture struct {
	Kind          string       `json:"kind"`
	SchemaVersion int          `json:"schemaVersion"`
	Description   string       `json:"description"`
	AccountID     string       `json:"accountID"`
	CapabilityID  string       `json:"capabilityID"`
	Origin        string       `json:"origin"`
	NoiseKey      string       `json:"noiseStaticPublicKey"`
	Keys          []nodeV2Key  `json:"keys"`
	Join          nodeV2Join   `json:"join"`
	Steps         []nodeV2Step `json:"steps"`
}

const nodeV2FixtureKind = "account-v1.node-account-v2-vectors"

func nodeV2FixturePath() string {
	_, filename, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(filename), "../../../../Protocol/account-v1/fixtures/node-account-v2.json")
}

// nodeV2Holder is a fixture key holder.
type nodeV2Holder struct {
	key                nodeV2Key
	id                 identity.DeviceID
	person             account.PersonID
	signing, agreement *ecdsa.PrivateKey
}

func nodeV2ScalarKey(scalar []byte) *ecdsa.PrivateKey {
	x, y := elliptic.P256().ScalarBaseMult(scalar)
	return &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, D: new(big.Int).SetBytes(scalar)}
}

// nodeV2Derive is a deterministic holder: its IDs and scalars come from name.
func nodeV2Derive(name, kind, platform, role string, person *account.PersonID) nodeV2Holder {
	digest := func(label string) [32]byte { return sha256.Sum256([]byte("node-account-v2/" + name + "/" + label)) }
	uuidOf := func(label string) [16]byte {
		d := digest(label)
		var id [16]byte
		copy(id[:], d[:16])
		id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
		return id
	}
	holder := nodeV2Holder{id: identity.DeviceID(uuidOf("device"))}
	signing, agreement := digest("signing"), digest("agreement")
	holder.signing, holder.agreement = nodeV2ScalarKey(signing[:]), nodeV2ScalarKey(agreement[:])
	if person != nil {
		holder.person = *person
	}
	holder.key = nodeV2Key{Name: name, DeviceID: holder.id.String(), Kind: kind, Platform: platform, Role: role, SigningScalar: b64(signing[:]), AgreementScalar: b64(agreement[:]), SigningKey: b64(elliptic.Marshal(elliptic.P256(), holder.signing.X, holder.signing.Y)), AgreementKey: b64(elliptic.Marshal(elliptic.P256(), holder.agreement.X, holder.agreement.Y))}
	if !holder.person.IsZero() {
		holder.key.PersonID = identity.DeviceID(holder.person).String()
	}
	return holder
}

func (holder nodeV2Holder) bundle() account.DeviceBundle {
	return account.DeviceBundle{SigningKey: elliptic.Marshal(elliptic.P256(), holder.signing.X, holder.signing.Y), AgreementKey: elliptic.Marshal(elliptic.P256(), holder.agreement.X, holder.agreement.Y)}
}

func (holder nodeV2Holder) sign(transcript []byte) []byte {
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(rand.Reader, holder.signing, digest[:])
	if err != nil {
		panic(err)
	}
	if half := new(big.Int).Rsh(elliptic.P256().Params().N, 1); s.Cmp(half) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature
}

func (holder nodeV2Holder) record(state account.TrustStateV2, revision uint64, signer nodeV2Holder) account.DeviceTrustRecordV2 {
	record := account.DeviceTrustRecordV2{AccountID: state.AccountID, Epoch: state.Epoch, Revision: revision, DeviceID: holder.id, PersonID: holder.person, Kind: holder.key.Kind, Platform: holder.key.Platform, Role: holder.key.Role, Suite: account.SuiteP256V1, PublicBundle: holder.bundle(), SignerDeviceID: signer.id}
	record.Signature = signer.sign(account.TrustRecordV2Transcript(record))
	return record
}

// nodeV2Next is previous's successor signed by signer, adding add and
// removing remove.
func nodeV2Next(previous account.TrustStateV2, signer nodeV2Holder, kind string, add []nodeV2Holder, remove []identity.DeviceID, evidence []byte) account.TrustStateV2 {
	revision := previous.Revision + 1
	parent := account.TrustCommitV2Digest(previous)
	next := account.TrustStateV2{AccountID: previous.AccountID, Epoch: previous.Epoch, Revision: revision, PreviousCommitDigest: &parent, Policy: previous.Policy, SignerDeviceID: signer.id, Transition: account.TrustTransitionV2{Kind: kind, PriorRecordDigests: []account.PriorRecordDigest{}}}
	for _, member := range previous.Members {
		if slices.Contains(remove, member.DeviceID) {
			next.Transition.TargetDeviceIDs = append(next.Transition.TargetDeviceIDs, member.DeviceID)
			next.Transition.PriorRecordDigests = append(next.Transition.PriorRecordDigests, account.PriorRecordDigest{DeviceID: member.DeviceID, RecordDigest: account.TrustRecordV2Digest(member)})
			continue
		}
		next.Members = append(next.Members, member)
	}
	for _, holder := range add {
		next.Members = append(next.Members, holder.record(next, revision, signer))
		if kind != account.TransitionV2Recovery {
			next.Transition.TargetDeviceIDs = append(next.Transition.TargetDeviceIDs, holder.id)
		}
	}
	slices.SortFunc(next.Members, func(left, right account.DeviceTrustRecordV2) int {
		return bytes.Compare(left.DeviceID[:], right.DeviceID[:])
	})
	slices.SortFunc(next.Transition.TargetDeviceIDs, func(left, right identity.DeviceID) int { return bytes.Compare(left[:], right[:]) })
	if evidence != nil {
		next.Transition.EvidenceDigest = EvidenceDigestV2(evidence)
	}
	next.Signature = signer.sign(account.TrustStateV2Transcript(next))
	return next
}

func TestWriteNodeAccountV2Fixture(t *testing.T) {
	if os.Getenv("PLAINPOST_WRITE_NODE_ACCOUNT_V2_FIXTURE") != "1" {
		t.Skip("set PLAINPOST_WRITE_NODE_ACCOUNT_V2_FIXTURE=1 to rewrite the fixture")
	}
	mustJSON := func(value []byte, err error) json.RawMessage {
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	digestOf := func(evidence []byte) *string {
		if evidence == nil {
			return nil
		}
		value := b64(EvidenceDigestV2(evidence)[:])
		return &value
	}
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	ownerPerson := account.PersonID(nodeV2Derive("owner-person", "", "", "", nil).id)
	memberPerson := account.PersonID(nodeV2Derive("member-person", "", "", "", nil).id)
	owner := nodeV2Derive("owner-mac", account.RecordKindDevice, "macos", account.RoleAdmin, &ownerPerson)
	phone := nodeV2Derive("owner-iphone", account.RecordKindDevice, "ios", account.RoleAdmin, &ownerPerson)
	member := nodeV2Derive("member-android", account.RecordKindDevice, "android", account.RoleMember, &memberPerson)
	memberLaptop := nodeV2Derive("member-windows", account.RecordKindDevice, "windows", account.RoleMember, &memberPerson)
	recovery := nodeV2Derive("owner-recovery-key", account.RecordKindRecovery, "", account.RoleAdmin, &ownerPerson)
	recovered := nodeV2Derive("owner-recovered-iphone", account.RecordKindDevice, "ios", account.RoleAdmin, &ownerPerson)
	node := nodeV2Derive("node", account.RecordKindNode, "", "", nil)
	accountID := account.ID(nodeV2Derive("account", "", "", "", nil).id)
	capability := [16]byte(nodeV2Derive("capability", "", "", "", nil).id)
	noise := sha256.Sum256([]byte("node-account-v2/noise"))
	origin := "https://node.example.ts.net:18443"
	file := nodeV2Fixture{Kind: nodeV2FixtureKind, SchemaVersion: 1, AccountID: accountID.String(), CapabilityID: b64(capability[:]), Origin: origin, NoiseKey: b64(noise[:]),
		Description: "The Sync Node's trust v2 documents (trust-transcript.md, \"Trust v2 on the Sync Node\"): a team chain's genesis, a device-approved join, a member's own-device join, a member's refused admission of another person, a recovery key added and used, a removal, an operator removal and a refused change of an unknown suite. Every document is its exact canonical bytes. Written by PLAINPOST_WRITE_NODE_ACCOUNT_V2_FIXTURE=1 go test ./protocol/trust -run TestWriteNodeAccountV2Fixture; read by TestVectorNodeAccountV2."}
	for _, holder := range []nodeV2Holder{owner, phone, member, memberLaptop, recovery, recovered, node} {
		file.Keys = append(file.Keys, holder.key)
	}
	at := func(value time.Time) string { return value.UTC().Format(time.RFC3339) }
	add := func(name, note string, when time.Time, state account.TrustStateV2, evidence []byte, request func([]byte) []byte, expect string) {
		entry := mustJSON(EncodeHistoryEntryV2(HistoryEntryV2{State: state, Evidence: evidence}))
		step := nodeV2Step{Name: name, Note: note, Now: at(when), EvidenceDigest: digestOf(evidence), Entry: string(entry), CommitDigest: b64(func() []byte { d := account.TrustCommitV2Digest(state); return d[:] }()), Expect: expect}
		if evidence != nil {
			text := string(evidence)
			step.Evidence = &text
		}
		if request != nil {
			text := string(request(entry))
			step.Request = &text
		}
		file.Steps = append(file.Steps, step)
	}
	commitRequest := func(parent account.TrustStateV2) func([]byte) []byte {
		return func(entry []byte) []byte {
			parentWire := mustJSON(EncodeTrustCheckpointWire(CheckpointOfV2(parent)))
			return mustJSON(json.Marshal(struct {
				Entry  json.RawMessage `json:"entry"`
				Kind   string          `json:"kind"`
				Parent json.RawMessage `json:"parent"`
			}{entry, "node.trust-commit-request.v2", parentWire}))
		}
	}

	// Genesis: the owner's Mac (admin) and the Node, a team chain that allows
	// operator admission, with the Node's presentation as evidence.
	nodeSigning, nodeAgreement := elliptic.Marshal(elliptic.P256(), node.signing.X, node.signing.Y), elliptic.Marshal(elliptic.P256(), node.agreement.X, node.agreement.Y)
	genesisEvidence := NodeGenesisEvidenceV2{AccountID: accountID, NodeID: node.id, SigningKey: nodeSigning, AgreementKey: nodeAgreement, NoiseStaticPublicKey: noise[:], CapabilityID: capability, CanonicalOrigin: origin}
	genesisEvidence.PresentationSignature = node.sign(NodePresentationTranscript(capability, node.id, nodeSigning, nodeAgreement, noise[:], origin, NodePresentationPurposeGenesis))
	genesisWire := mustJSON(EncodeNodeGenesisEvidenceV2(genesisEvidence))
	epoch, _ := identity.NewTrustEpoch(1)
	genesis := account.TrustStateV2{AccountID: accountID, Epoch: epoch, Revision: 1, Policy: account.TrustPolicyV2{Audience: account.AudienceTeam, NoOperatorAdmission: false}, SignerDeviceID: owner.id, Transition: account.TrustTransitionV2{Kind: account.TransitionV2Genesis, PriorRecordDigests: []account.PriorRecordDigest{}, EvidenceDigest: EvidenceDigestV2(genesisWire)}}
	genesis.Members = []account.DeviceTrustRecordV2{owner.record(genesis, 1, owner), node.record(genesis, 1, owner)}
	slices.SortFunc(genesis.Members, func(left, right account.DeviceTrustRecordV2) int {
		return bytes.Compare(left.DeviceID[:], right.DeviceID[:])
	})
	genesis.Transition.TargetDeviceIDs = []identity.DeviceID{genesis.Members[0].DeviceID, genesis.Members[1].DeviceID}
	genesis.Signature = owner.sign(account.TrustStateV2Transcript(genesis))
	add("genesis", "POST /v1/bootstrap/genesis: the owner's Mac (admin) and the Node; the evidence is the Node's presentation for the capability", now, genesis, genesisWire, func(entry []byte) []byte {
		return mustJSON(json.Marshal(struct {
			Entry json.RawMessage `json:"entry"`
			Kind  string          `json:"kind"`
			Label string          `json:"label"`
		}{entry, "node.genesis-request.v2", "Owner's Mac"}))
	}, "accepted")

	// A device-approved join: the owner's Mac shows a code, the iPhone asks.
	secret := sha256.Sum256([]byte("node-account-v2/join-secret"))
	macKey, _ := DeriveNodeJoinMACKey(secret[:])
	offer := NodeJoinOffer{OfferID: account.ID(nodeV2Derive("offer", "", "", "", nil).id), AccountID: accountID, NodeID: node.id, CreatorDeviceID: owner.id, MACKeyDigest: NodeJoinMACKeyDigest(macKey[:]), CreatedAt: now, ExpiresAt: now.Add(MaxNodeJoinOfferLifetime)}
	offer.Signature = owner.sign(NodeJoinOfferTranscript(offer))
	request := NodeJoinRequest{OfferID: offer.OfferID, AccountID: accountID, NodeID: node.id, DeviceID: phone.id, Platform: "ios", PublicBundle: phone.bundle(), Label: "Owner's iPhone", IssuedAt: now.Add(time.Minute)}
	request.Signature = phone.sign(NodeJoinRequestTranscript(request))
	pending := NewNodeJoinPending(request, now.Add(time.Minute))
	mac := NodeJoinRequestMAC(macKey, request)
	requestDigest := NodeJoinRequestDigest(request)
	file.Join = nodeV2Join{Offer: string(mustJSON(EncodeNodeJoinOffer(offer))), OfferTranscriptHex: hex.EncodeToString(NodeJoinOfferTranscript(offer)), Secret: b64(secret[:]), MACKey: b64(macKey[:]), MACKeyDigest: b64(offer.MACKeyDigest[:]),
		Request: string(mustJSON(EncodeNodeJoinRequest(request))), RequestTranscriptHex: hex.EncodeToString(NodeJoinRequestTranscript(request)), RequestDigest: b64(requestDigest[:]), RequestMAC: b64(mac[:]), Pending: string(mustJSON(EncodeNodeJoinPending(pending)))}
	joinWire := mustJSON(EncodeNodeJoinEvidenceV2(NodeJoinEvidenceV2{Offer: offer, Request: request, Pending: pending}))
	joined := nodeV2Next(genesis, owner, account.TransitionV2Admission, []nodeV2Holder{phone}, nil, joinWire)
	add("join-own-device", "POST /v1/trust/commits: the owner's Mac admits its person's iPhone, with the join evidence (offer, request, the Node's pending record)", now.Add(2*time.Minute), joined, joinWire, commitRequest(genesis), "accepted")

	// The owner admits a member (new person) directly: no evidence, refused by the Node.
	bare := nodeV2Next(joined, owner, account.TransitionV2Admission, []nodeV2Holder{member}, nil, nil)
	add("admission-without-evidence-refused", "an admission with no evidence: the Node admits only a join or a recovery key", now.Add(2*time.Minute), bare, nil, commitRequest(joined), "refused")

	// The setup tool admits the member as a new person (operator admission).
	operatorOffer := NodeJoinOffer{OfferID: account.ID(nodeV2Derive("operator-offer", "", "", "", nil).id), AccountID: accountID, NodeID: node.id, CreatorDeviceID: node.id, MACKeyDigest: offer.MACKeyDigest, CreatedAt: now, ExpiresAt: now.Add(MaxNodeJoinOfferLifetime)}
	operatorOffer.Signature = node.sign(NodeJoinOfferTranscript(operatorOffer))
	memberRequest := NodeJoinRequest{OfferID: operatorOffer.OfferID, AccountID: accountID, NodeID: node.id, DeviceID: member.id, Platform: "android", PublicBundle: member.bundle(), Label: "Member's Pixel", IssuedAt: now.Add(time.Minute)}
	memberRequest.Signature = member.sign(NodeJoinRequestTranscript(memberRequest))
	memberPending := NewNodeJoinPending(memberRequest, now.Add(time.Minute))
	operatorWire := mustJSON(EncodeNodeJoinEvidenceV2(NodeJoinEvidenceV2{Offer: operatorOffer, Request: memberRequest, Pending: memberPending}))
	operated := nodeV2Next(joined, node, account.TransitionV2Admission, []nodeV2Holder{member}, nil, operatorWire)
	add("operator-admission-new-person", "the setup tool's admission of a new person as member, signed by the Node (an admin notice)", now.Add(2*time.Minute), operated, operatorWire, nil, "accepted")

	// The member admits their own laptop.
	laptopOffer := NodeJoinOffer{OfferID: account.ID(nodeV2Derive("laptop-offer", "", "", "", nil).id), AccountID: accountID, NodeID: node.id, CreatorDeviceID: member.id, MACKeyDigest: offer.MACKeyDigest, CreatedAt: now, ExpiresAt: now.Add(MaxNodeJoinOfferLifetime)}
	laptopOffer.Signature = member.sign(NodeJoinOfferTranscript(laptopOffer))
	laptopRequest := NodeJoinRequest{OfferID: laptopOffer.OfferID, AccountID: accountID, NodeID: node.id, DeviceID: memberLaptop.id, Platform: "windows", PublicBundle: memberLaptop.bundle(), Label: "Member's Surface", IssuedAt: now.Add(time.Minute)}
	laptopRequest.Signature = memberLaptop.sign(NodeJoinRequestTranscript(laptopRequest))
	laptopPending := NewNodeJoinPending(laptopRequest, now.Add(time.Minute))
	laptopWire := mustJSON(EncodeNodeJoinEvidenceV2(NodeJoinEvidenceV2{Offer: laptopOffer, Request: laptopRequest, Pending: laptopPending}))
	memberJoined := nodeV2Next(operated, member, account.TransitionV2Admission, []nodeV2Holder{memberLaptop}, nil, laptopWire)
	add("member-admits-own-device", "a member admits a device for their own person with their role (Q1 c: an admin notice)", now.Add(2*time.Minute), memberJoined, laptopWire, commitRequest(operated), "accepted")

	// The member's removal of the owner's iPhone is refused.
	memberRemoval := nodeV2Next(memberJoined, member, account.TransitionV2Revocation, nil, []identity.DeviceID{phone.id}, nil)
	add("member-removes-other-person-refused", "a member removes another person's device: refused", now.Add(3*time.Minute), memberRemoval, nil, commitRequest(memberJoined), "refused")

	// Removing the Node is the Node's own refusal.
	nodeRemoval := nodeV2Next(memberJoined, owner, account.TransitionV2Revocation, nil, []identity.DeviceID{node.id}, nil)
	add("node-target-refused", "a change that removes the Node", now.Add(3*time.Minute), nodeRemoval, nil, commitRequest(memberJoined), "node-target")

	// The owner adds a recovery key for their own person.
	recoveryEvidence := RecoveryMemberEvidenceV2{AccountID: accountID, DeviceID: recovery.id, PersonID: ownerPerson, Role: account.RoleAdmin, NodeID: node.id, NodeSigningKeyDigest: sha256.Sum256(nodeSigning), Bundle: recovery.bundle(), IssuedAt: now}
	recoveryEvidence.SelfSignature = recovery.sign(RecoveryMemberTranscriptV2(recoveryEvidence))
	recoveryWire := mustJSON(EncodeRecoveryMemberEvidenceV2(recoveryEvidence))
	withKey := nodeV2Next(memberJoined, owner, account.TransitionV2Admission, []nodeV2Holder{recovery}, nil, recoveryWire)
	add("recovery-key-added", "the owner's Mac adds a recovery key for its person; the key signs its own evidence", now.Add(3*time.Minute), withKey, recoveryWire, commitRequest(memberJoined), "accepted")

	// The owner's Mac removes the member's laptop... no: an admin removes any.
	removal := nodeV2Next(withKey, owner, account.TransitionV2Revocation, nil, []identity.DeviceID{memberLaptop.id}, nil)
	add("admin-removes-other-person", "an admin removes another person's device", now.Add(4*time.Minute), removal, nil, commitRequest(withKey), "accepted")

	// The recovery key is used: it signs the state that adds a new iPhone.
	useWire := mustJSON(EncodeRecoveryUseEvidenceV2(RecoveryUseEvidenceV2{AccountID: accountID, RecoveryDeviceID: recovery.id, NewDeviceID: recovered.id, IssuedAt: now.Add(5 * time.Minute)}))
	used := nodeV2Next(removal, recovery, account.TransitionV2Recovery, []nodeV2Holder{recovered}, []identity.DeviceID{recovery.id}, useWire)
	add("recovery-use", "POST /v1/recovery/use: the key signs the state that removes it and adds a device for its person", now.Add(5*time.Minute), used, useWire, func(entry []byte) []byte {
		parentWire := mustJSON(EncodeTrustCheckpointWire(CheckpointOfV2(removal)))
		return mustJSON(json.Marshal(struct {
			Entry  json.RawMessage `json:"entry"`
			Kind   string          `json:"kind"`
			Label  string          `json:"label"`
			Parent json.RawMessage `json:"parent"`
		}{entry, "node.recovery-use-request.v2", "Recovered iPhone", parentWire}))
	}, "accepted")

	// The setup tool removes the member's Pixel.
	removalWire := mustJSON(EncodeNodeOperatorRemovalEvidenceV2(NodeOperatorRemovalEvidenceV2{AccountID: accountID, NodeID: node.id, TargetDeviceID: member.id, IssuedAt: now.Add(6 * time.Minute)}))
	operatorRemoval := nodeV2Next(used, node, account.TransitionV2Revocation, nil, []identity.DeviceID{member.id}, removalWire)
	add("operator-removal", "the setup tool removes a device, signed by the Node with its evidence (an admin notice)", now.Add(6*time.Minute), operatorRemoval, removalWire, nil, "accepted")

	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nodeV2FixturePath(), buffer.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestVectorNodeAccountV2 reads node-account-v2.json: every document is
// canonical, every step's evidence digest is its transition's, and the
// Node's rules accept or refuse each step as the fixture says, from the
// genesis on, with the Node's own offers and pending records.
func TestVectorNodeAccountV2(t *testing.T) {
	raw, err := os.ReadFile(nodeV2FixturePath())
	if err != nil {
		t.Fatal(err)
	}
	var file nodeV2Fixture
	if err := json.Unmarshal(raw, &file); err != nil || file.Kind != nodeV2FixtureKind || file.SchemaVersion != 1 || len(file.Steps) == 0 {
		t.Fatalf("fixture: %v", err)
	}
	keys := map[string]nodeV2Key{}
	for _, key := range file.Keys {
		keys[key.Name] = key
		scalar, _ := base64.RawURLEncoding.DecodeString(key.SigningScalar)
		signing := nodeV2ScalarKey(scalar)
		if b64(elliptic.Marshal(elliptic.P256(), signing.X, signing.Y)) != key.SigningKey {
			t.Fatalf("%s: signing key is not its scalar's", key.Name)
		}
	}
	node := keys["node"]
	nodeID, _ := identity.ParseDeviceID(node.DeviceID)
	nodeSigning, _ := base64.RawURLEncoding.DecodeString(node.SigningKey)
	nodeAgreement, _ := base64.RawURLEncoding.DecodeString(node.AgreementKey)
	noise, _ := base64.RawURLEncoding.DecodeString(file.NoiseKey)
	capability, _ := base64.RawURLEncoding.DecodeString(file.CapabilityID)
	binding := NodeGenesisBindingV2{NodeID: nodeID, NodeSigningPublicKey: nodeSigning, NodeAgreementPublic: nodeAgreement, NodeNoisePublic: noise, CanonicalOrigin: file.Origin, CapabilityID: [16]byte(capability)}

	// The join documents are canonical and bind each other.
	offer, err := DecodeNodeJoinOffer([]byte(file.Join.Offer))
	if err != nil {
		t.Fatalf("offer: %v", err)
	}
	request, err := DecodeNodeJoinRequest([]byte(file.Join.Request))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	pending, err := DecodeNodeJoinPending([]byte(file.Join.Pending))
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	secret, _ := base64.RawURLEncoding.DecodeString(file.Join.Secret)
	macKey, _ := DeriveNodeJoinMACKey(secret)
	mac := NodeJoinRequestMAC(macKey, request)
	digest := NodeJoinRequestDigest(request)
	if b64(macKey[:]) != file.Join.MACKey || b64(offer.MACKeyDigest[:]) != file.Join.MACKeyDigest || offer.MACKeyDigest != NodeJoinMACKeyDigest(macKey[:]) || b64(mac[:]) != file.Join.RequestMAC || b64(digest[:]) != file.Join.RequestDigest || pending.RequestDigest != digest ||
		hex.EncodeToString(NodeJoinOfferTranscript(offer)) != file.Join.OfferTranscriptHex || hex.EncodeToString(NodeJoinRequestTranscript(request)) != file.Join.RequestTranscriptHex {
		t.Fatal("the join documents don't bind each other")
	}

	var head *account.TrustStateV2
	for _, step := range file.Steps {
		entry, err := DecodeHistoryEntryV2([]byte(step.Entry))
		if err != nil {
			t.Fatalf("%s: entry: %v", step.Name, err)
		}
		if again, _ := EncodeHistoryEntryV2(entry); string(again) != step.Entry || (step.Evidence == nil) != (entry.Evidence == nil) || step.Evidence != nil && *step.Evidence != string(entry.Evidence) {
			t.Fatalf("%s: entry is not canonical", step.Name)
		}
		if b64(func() []byte { d := entry.CommitDigest(); return d[:] }()) != step.CommitDigest {
			t.Fatalf("%s: commit digest", step.Name)
		}
		if (step.EvidenceDigest == nil) != (entry.Evidence == nil) || step.EvidenceDigest != nil && *step.EvidenceDigest != b64(EvidenceDigestV2(entry.Evidence)[:]) {
			t.Fatalf("%s: evidence digest", step.Name)
		}
		if step.Request != nil && !bytes.Contains([]byte(*step.Request), []byte(step.Entry)) {
			t.Fatalf("%s: the request does not carry the entry's exact bytes", step.Name)
		}
		now, _ := time.Parse(time.RFC3339, step.Now)
		var verified VerifiedStateV2
		if head == nil {
			verified, err = ValidateNodeGenesisV2(entry, binding)
		} else {
			validation := NodeValidationV2{Head: *head, RecoveryUse: entry.State.Transition.Kind == account.TransitionV2Recovery}
			if entry.EvidenceKind() == EvidenceNodeJoinV2 {
				evidence, decodeErr := DecodeNodeJoinEvidenceV2(entry.Evidence)
				if decodeErr != nil {
					t.Fatalf("%s: join evidence: %v", step.Name, decodeErr)
				}
				validation.Join = &NodeJoinContextV2{Offer: evidence.Offer, Pending: evidence.Pending, Now: now}
			}
			verified, err = ValidateNodeSuccessorV2(validation, entry)
		}
		got := "accepted"
		switch {
		case err == nil:
		case errors.Is(err, ErrNodeTarget):
			got = "node-target"
		case errors.Is(err, ErrRecoveryRefused):
			got = "recovery-refused"
		case errors.Is(err, ErrSuiteUnknown):
			got = "update-required"
		default:
			got = "refused"
		}
		if got != step.Expect {
			t.Fatalf("%s: %s (%v), want %s", step.Name, got, err, step.Expect)
		}
		if err == nil {
			state := verified.State
			head = &state
		}
	}
}
