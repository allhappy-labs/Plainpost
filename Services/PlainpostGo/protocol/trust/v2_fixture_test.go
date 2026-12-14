package trust

// Writes Protocol/account-v1/fixtures/trust-v2.json. Every expectation below
// is written by hand from the design (docs/plans/2026-11-19-team-foundations-design.md
// §2.3, §2.4, §7); this file only builds and signs the states. Signatures are
// RFC 6979 (deterministic), over test-only scalars, so the file is
// reproducible: TestTrustV2FixtureIsCurrent fails when it differs, and
// PLAINPOST_WRITE_TRUST_V2_FIXTURE=1 rewrites it.

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const trustV2FixtureEnv = "PLAINPOST_WRITE_TRUST_V2_FIXTURE"

func TestTrustV2FixtureIsCurrent(t *testing.T) {
	generated := generateTrustV2Fixture(t)
	path := trustV2FixturePath(t)
	if os.Getenv(trustV2FixtureEnv) == "1" {
		if err := os.WriteFile(path, generated, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(current, generated) {
		t.Fatalf("trust-v2.json is stale: run %s=1 go test ./protocol/trust -run TestTrustV2FixtureIsCurrent", trustV2FixtureEnv)
	}
}

func trustV2FixturePath(t *testing.T) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve fixture path")
	}
	return filepath.Join(filepath.Dir(filename), "../../../../Protocol/account-v1/fixtures/trust-v2.json")
}

// ---- building and signing ----

var (
	fixtureP256Order, _     = new(big.Int).SetString("FFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632551", 16)
	fixtureP256HalfOrder, _ = new(big.Int).SetString("7FFFFFFF800000007FFFFFFFFFFFFFFFDE737D56D38BCF4279DCE5617E3192A8", 16)
)

type genV2 struct {
	t       *testing.T
	scalar  int64
	keys    map[string]*ecdsa.PrivateKey
	account account.ID
}

func newGenV2(t *testing.T) *genV2 {
	accountID, err := identity.ParseAccountID("0a110000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	return &genV2{t: t, scalar: 0x7200, keys: map[string]*ecdsa.PrivateKey{}, account: accountID}
}

func (g *genV2) key() *ecdsa.PrivateKey {
	g.scalar++
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), big.NewInt(g.scalar).FillBytes(make([]byte, 32)))
	if err != nil {
		g.t.Fatal(err)
	}
	return key
}

func publicBytes(key *ecdsa.PrivateKey) []byte {
	encoded, err := key.PublicKey.Bytes()
	if err != nil {
		panic(err)
	}
	return encoded
}

func signFixture(key *ecdsa.PrivateKey, message []byte) []byte {
	digest := sha256.Sum256(message)
	der, err := key.Sign(nil, digest[:], crypto.SHA256)
	if err != nil {
		panic(err)
	}
	var signature struct{ R, S *big.Int }
	if _, err := asn1.Unmarshal(der, &signature); err != nil {
		panic(err)
	}
	if signature.S.Cmp(fixtureP256HalfOrder) > 0 {
		signature.S.Sub(fixtureP256Order, signature.S)
	}
	result := make([]byte, 64)
	signature.R.FillBytes(result[:32])
	signature.S.FillBytes(result[32:])
	return result
}

// dev and person name fixture identities: "A1" is person A's first device.
func dev(name string) identity.DeviceID {
	id, err := identity.ParseDeviceID(fmt.Sprintf("d0000000-0000-4000-8000-%012x", nameIndex(name)))
	if err != nil {
		panic(err)
	}
	return id
}

func person(name string) account.PersonID {
	if name == "" {
		return account.PersonID{}
	}
	id, err := identity.ParseDeviceID(fmt.Sprintf("e0000000-0000-4000-8000-%012x", nameIndex(name)))
	if err != nil {
		panic(err)
	}
	return account.PersonID(id)
}

// nameIndex maps a fixture name to a stable 48-bit number; the Node's is the largest.
func nameIndex(name string) uint64 {
	if name == "N" {
		return 0xffffffffffff
	}
	digest := sha256.Sum256([]byte(name))
	return uint64(digest[0])<<40 | uint64(digest[1])<<32 | uint64(digest[2])<<24 | uint64(digest[3])<<16 | uint64(digest[4])<<8 | uint64(digest[5])
}

func (g *genV2) record(name, personName, kind, platform, role string) account.DeviceTrustRecordV2 {
	signing := g.key()
	agreement := g.key()
	record := account.DeviceTrustRecordV2{
		AccountID: g.account, Epoch: 1, DeviceID: dev(name), PersonID: person(personName), Kind: kind, Platform: platform, Role: role,
		Suite: account.SuiteP256V1, PublicBundle: account.DeviceBundle{SigningKey: publicBytes(signing), AgreementKey: publicBytes(agreement)},
	}
	g.keys[string(record.PublicBundle.SigningKey)] = signing
	return record
}

func (g *genV2) device(name, personName, platform, role string) account.DeviceTrustRecordV2 {
	return g.record(name, personName, account.RecordKindDevice, platform, role)
}

func (g *genV2) recovery(name, personName, role string) account.DeviceTrustRecordV2 {
	return g.record(name, personName, account.RecordKindRecovery, "", role)
}

func (g *genV2) node() account.DeviceTrustRecordV2 {
	return g.record("N", "", account.RecordKindNode, "", "")
}

// foreign is a record of a key suite this verifier does not know, with opaque
// keys. Its holder signs with that suite; the fixture stands a P-256 key in for
// it, since a verifier refuses such a signer before it reads any signature.
func (g *genV2) foreign(name, personName, kind, platform, role, suite string, signingKey, agreementKey []byte) account.DeviceTrustRecordV2 {
	record := account.DeviceTrustRecordV2{
		AccountID: g.account, Epoch: 1, DeviceID: dev(name), PersonID: person(personName), Kind: kind, Platform: platform, Role: role,
		Suite: suite, PublicBundle: account.DeviceBundle{SigningKey: signingKey, AgreementKey: agreementKey},
	}
	// Its signing key's bytes may be another record's (the keys of an unknown
	// suite are never compared); that record keeps its own private key.
	if _, found := g.keys[string(signingKey)]; !found {
		g.keys[string(signingKey)] = g.key()
	}
	return record
}

// opaqueKey is length bytes standing for a key of an unknown suite.
func opaqueKey(label string, length int) []byte {
	result := make([]byte, 0, length)
	for counter := 0; len(result) < length; counter++ {
		digest := sha256.Sum256([]byte(fmt.Sprintf("%s/%d", label, counter)))
		result = append(result, digest[:]...)
	}
	return result[:length]
}

func (g *genV2) keyOf(record account.DeviceTrustRecordV2) *ecdsa.PrivateKey {
	key, found := g.keys[string(record.PublicBundle.SigningKey)]
	if !found {
		panic("no key for " + record.DeviceID.String())
	}
	return key
}

func (g *genV2) signRecord(record, signer account.DeviceTrustRecordV2, revision uint64) account.DeviceTrustRecordV2 {
	record.Revision = revision
	record.SignerDeviceID = signer.DeviceID
	record.Signature = signFixture(g.keyOf(signer), account.TrustRecordV2Transcript(record))
	return record
}

// resign signs state as its signer, found in head (or, for a genesis, in state).
func (g *genV2) resign(head, state account.TrustStateV2) account.TrustStateV2 {
	signer, found := memberV2(head.Members, state.SignerDeviceID)
	if !found {
		signer, found = memberV2(state.Members, state.SignerDeviceID)
	}
	if !found {
		panic("no signer " + state.SignerDeviceID.String())
	}
	state.Signature = signFixture(g.keyOf(signer), account.TrustStateV2Transcript(state))
	return state
}

func sortRecords(records []account.DeviceTrustRecordV2) {
	sort.Slice(records, func(left, right int) bool {
		return bytes.Compare(records[left].DeviceID[:], records[right].DeviceID[:]) < 0
	})
}

func evidence(label string) *[32]byte {
	digest := sha256.Sum256([]byte(label))
	return &digest
}

func (g *genV2) genesis(policy account.TrustPolicyV2, admin, node account.DeviceTrustRecordV2) account.TrustStateV2 {
	members := []account.DeviceTrustRecordV2{g.signRecord(admin, admin, 1), g.signRecord(node, admin, 1)}
	sortRecords(members)
	state := account.TrustStateV2{
		AccountID: g.account, Epoch: 1, Revision: 1, Policy: policy, Members: members, SignerDeviceID: admin.DeviceID,
		Transition: account.TrustTransitionV2{Kind: account.TransitionV2Genesis, TargetDeviceIDs: memberIDs(members), EvidenceDigest: evidence("node genesis presentation")},
	}
	return g.resign(state, state)
}

type changeV2 struct {
	add      []account.DeviceTrustRecordV2
	remove   []string
	roles    map[string]string
	evidence *[32]byte
}

// step builds the successor of head that kind, signed by signer, makes.
func (g *genV2) step(head account.TrustStateV2, kind, signer string, change changeV2) account.TrustStateV2 {
	revision := head.Revision + 1
	signerRecord, found := memberV2(head.Members, dev(signer))
	if !found {
		panic("signer " + signer + " is no member")
	}
	roles := map[identity.DeviceID]string{}
	for name, role := range change.roles {
		roles[dev(name)] = role
	}
	removed := map[identity.DeviceID]bool{}
	for _, name := range change.remove {
		removed[dev(name)] = true
	}
	var members []account.DeviceTrustRecordV2
	var touched []identity.DeviceID
	var priors []account.PriorRecordDigest
	for _, member := range head.Members {
		if removed[member.DeviceID] {
			touched = append(touched, member.DeviceID)
			priors = append(priors, account.PriorRecordDigest{DeviceID: member.DeviceID, RecordDigest: account.TrustRecordV2Digest(member)})
			continue
		}
		if role, found := roles[member.DeviceID]; found {
			priors = append(priors, account.PriorRecordDigest{DeviceID: member.DeviceID, RecordDigest: account.TrustRecordV2Digest(member)})
			touched = append(touched, member.DeviceID)
			member.Role = role
			member = g.signRecord(member, signerRecord, revision)
		}
		members = append(members, member)
	}
	for _, added := range change.add {
		members = append(members, g.signRecord(added, signerRecord, revision))
		if kind == account.TransitionV2Admission {
			touched = append(touched, added.DeviceID)
		}
	}
	sortRecords(members)
	sort.Slice(touched, func(left, right int) bool { return bytes.Compare(touched[left][:], touched[right][:]) < 0 })
	sort.Slice(priors, func(left, right int) bool {
		return bytes.Compare(priors[left].DeviceID[:], priors[right].DeviceID[:]) < 0
	})
	previous := account.TrustCommitV2Digest(head)
	state := account.TrustStateV2{
		AccountID: head.AccountID, Epoch: head.Epoch, Revision: revision, PreviousCommitDigest: &previous, Policy: head.Policy, Members: members, SignerDeviceID: dev(signer),
		Transition: account.TrustTransitionV2{Kind: kind, TargetDeviceIDs: touched, PriorRecordDigests: priors, EvidenceDigest: change.evidence},
	}
	return g.resign(head, state)
}

// ---- the file ----

type fixtureCase struct {
	ID      string `json:"id"`
	Doc     string `json:"doc"`
	Input   any    `json:"input"`
	Expect  any    `json:"expect"`
	Pending any    `json:"pending,omitempty"`
}

// nodeAppendInputV2 is a node-append case: the Sync Node's rule
// (ValidateNodeSuccessorV2) on one history entry against its head.
type nodeAppendInputV2 struct {
	Op    string          `json:"op"`
	Head  json.RawMessage `json:"head"`
	Entry string          `json:"entry"`
}

func nodeAppend(t *testing.T, head account.TrustStateV2, entry HistoryEntryV2) nodeAppendInputV2 {
	t.Helper()
	encoded, err := EncodeHistoryEntryV2(entry)
	if err != nil {
		t.Fatal(err)
	}
	return nodeAppendInputV2{Op: "node-append", Head: wireOf(t, head), Entry: string(encoded)}
}

type verifyInputV2 struct {
	Op     string            `json:"op"`
	From   any               `json:"from"`
	States []json.RawMessage `json:"states"`
}

type fromCheckpointV2 struct {
	Checkpoint json.RawMessage `json:"checkpoint"`
	Head       json.RawMessage `json:"head"`
}

type acceptedV2 struct {
	Result  string          `json:"result"`
	Head    headV2          `json:"head"`
	Acts    []string        `json:"acts"`
	Notices []noticeV2Entry `json:"notices"`
	Members []memberV2Entry `json:"members"`
}

type headV2 struct {
	CommitDigest string `json:"commitDigest"`
	Epoch        string `json:"epoch"`
	Revision     string `json:"revision"`
}

type noticeV2Entry struct {
	Act            string `json:"act"`
	CommitDigest   string `json:"commitDigest"`
	DeviceID       string `json:"deviceID"`
	Kind           string `json:"kind"`
	PersonID       string `json:"personID"`
	Platform       string `json:"platform"`
	Revision       string `json:"revision"`
	SignerDeviceID string `json:"signerDeviceID"`
}

type memberV2Entry struct {
	Authority string `json:"authority"`
	DeviceID  string `json:"deviceID"`
}

type rejectedV2 struct {
	Result string `json:"result"`
	Index  int    `json:"index"`
	Reason string `json:"reason"`
}

type transcriptExpectV2 struct {
	Digest     string `json:"digest"`
	Transcript string `json:"transcript"`
}

func wireOf(t *testing.T, state account.TrustStateV2) json.RawMessage {
	encoded, err := EncodeTrustStateV2(state)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func wires(t *testing.T, states ...account.TrustStateV2) []json.RawMessage {
	result := make([]json.RawMessage, 0, len(states))
	for _, state := range states {
		result = append(result, wireOf(t, state))
	}
	return result
}

// fixtureAuthority is the expected authority, written independently of AuthorityV2.
func fixtureAuthority(record account.DeviceTrustRecordV2) string {
	if record.Suite != "p256-v1" {
		return "none"
	}
	switch record.Kind {
	case "node":
		return "node"
	case "device":
		if record.Role == "admin" || record.Role == "member" {
			return record.Role
		}
	case "recovery":
		if record.Role == "admin" || record.Role == "member" {
			return "recovery"
		}
	}
	return "none"
}

// noticeAt names a state of the case's list and the added (or, for an
// operator removal, removed) member admins are shown.
type noticeAt struct {
	index    int
	act      string
	signer   string
	deviceID string
}

func accepted(states []account.TrustStateV2, acts []string, notices ...noticeAt) acceptedV2 {
	head := states[len(states)-1]
	digest := account.TrustCommitV2Digest(head)
	result := acceptedV2{Result: "accepted", Head: headV2{CommitDigest: b64(digest[:]), Epoch: formatUInt64(head.Epoch.Uint64()), Revision: formatUInt64(head.Revision)}, Acts: acts, Notices: []noticeV2Entry{}}
	for _, member := range head.Members {
		result.Members = append(result.Members, memberV2Entry{Authority: fixtureAuthority(member), DeviceID: member.DeviceID.String()})
	}
	for _, notice := range notices {
		state := states[notice.index]
		added, found := memberV2(state.Members, dev(notice.deviceID))
		if !found {
			// A removal notice names a record of the state before.
			added, _ = memberV2(states[notice.index-1].Members, dev(notice.deviceID))
		}
		stateDigest := account.TrustCommitV2Digest(state)
		result.Notices = append(result.Notices, noticeV2Entry{Act: notice.act, CommitDigest: b64(stateDigest[:]), DeviceID: added.DeviceID.String(), Kind: added.Kind, PersonID: identity.DeviceID(added.PersonID).String(), Platform: added.Platform, Revision: formatUInt64(state.Revision), SignerDeviceID: dev(notice.signer).String()})
	}
	return result
}

func rejected(index int, reason ReasonV2) rejectedV2 {
	return rejectedV2{Result: "rejected", Index: index, Reason: string(reason)}
}

func checkpointV2Doc(t *testing.T, head account.TrustStateV2, policy account.TrustPolicyV2) json.RawMessage {
	encoded, err := EncodeTrustCheckpointV2(TrustCheckpointV2{AccountID: head.AccountID, Epoch: head.Epoch, Revision: head.Revision, CommitDigest: account.TrustCommitV2Digest(head), Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// exactDocument is a state given as its exact bytes: a JSON string a reader
// feeds to its decoder unchanged, for refusals that depend on spelling.
func exactDocument(document string) json.RawMessage {
	encoded, err := json.Marshal(document)
	if err != nil {
		panic(err)
	}
	return encoded
}

func fromGenesis(states ...json.RawMessage) verifyInputV2 {
	return verifyInputV2{Op: "verify", From: "genesis", States: states}
}

func fromCheckpoint(checkpoint, head json.RawMessage, states ...json.RawMessage) verifyInputV2 {
	return verifyInputV2{Op: "verify", From: fromCheckpointV2{Checkpoint: checkpoint, Head: head}, States: states}
}

func v1CommitDocument(t *testing.T) json.RawMessage {
	_, filename, _, _ := runtime.Caller(0)
	document, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "../../../../Protocol/account-v1/fixtures/crypto-vectors-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		GenesisTrustCommit struct {
			Commit json.RawMessage `json:"commit"`
		} `json:"genesisTrustCommit"`
	}
	if err := json.Unmarshal(document, &fixture); err != nil {
		t.Fatal(err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, fixture.GenesisTrustCommit.Commit); err != nil {
		t.Fatal(err)
	}
	return compact.Bytes()
}

func generateTrustV2Fixture(t *testing.T) []byte {
	g := newGenV2(t)
	hosted := account.TrustPolicyV2{Audience: account.AudienceTeam, NoOperatorAdmission: true}
	operated := account.TrustPolicyV2{Audience: account.AudienceTeam, NoOperatorAdmission: false}
	personal := account.TrustPolicyV2{Audience: account.AudiencePersonal, NoOperatorAdmission: true}
	admit := account.TransitionV2Admission
	revoke := account.TransitionV2Revocation
	join := evidence("join evidence")

	var cases []fixtureCase
	add := func(id, doc string, input, expect any) {
		cases = append(cases, fixtureCase{ID: id, Doc: doc, Input: input, Expect: expect})
	}

	// The team chain the most cases grow: A is admin, B a member.
	a1, nodeRecord := g.device("A1", "A", "macos", "admin"), g.node()
	t1 := g.genesis(hosted, a1, nodeRecord)
	t2 := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("B1", "B", "ios", "member")}, evidence: join})
	b2 := g.device("B2", "B", "macos", "member")
	t3 := g.step(t2, admit, "B1", changeV2{add: []account.DeviceTrustRecordV2{b2}, evidence: join})

	// Transcripts.
	recordWire, err := json.Marshal(encodeRecordV2(t1.Members[0]))
	if err != nil {
		t.Fatal(err)
	}
	recordDigest := account.TrustRecordV2Digest(t1.Members[0])
	add("record-v2-transcript-bytes", "The genesis admin's record: Plainpost.DeviceTrustRecord.v2 with person, kind, platform, role and suite; digest is SHA-256 of the signed record.",
		map[string]any{"op": "record-transcript", "record": json.RawMessage(recordWire)},
		transcriptExpectV2{Transcript: hex.EncodeToString(account.TrustRecordV2Transcript(t1.Members[0])), Digest: hex.EncodeToString(recordDigest[:])})
	commitDigest := account.TrustCommitV2Digest(t1)
	add("state-v2-transcript-bytes", "A team genesis: Plainpost.TrustState.v2 with the policy and no key generation, commitment or packages; the commit digest is SHA-256 of the signed state.",
		map[string]any{"op": "state-transcript", "state": wireOf(t, t1)},
		transcriptExpectV2{Transcript: hex.EncodeToString(account.TrustStateV2Transcript(t1)), Digest: hex.EncodeToString(commitDigest[:])})

	// Genesis.
	p1 := g.genesis(personal, g.device("A1", "A", "macos", "admin"), g.node())
	add("genesis-personal-one-admin", "A personal genesis: one person, who is admin, and the Node.", fromGenesis(wireOf(t, p1)), accepted([]account.TrustStateV2{p1}, []string{"genesis"}))
	add("genesis-team-admin", "A team genesis by its first admin, with the Node and an evidence digest the verifier carries but does not read.", fromGenesis(wireOf(t, t1)), accepted([]account.TrustStateV2{t1}, []string{"genesis"}))
	memberGenesis := g.genesis(hosted, g.device("A1", "A", "macos", "member"), g.node())
	add("genesis-member-role-rejected", "A genesis signed by a member: the first device is an admin.", fromGenesis(wireOf(t, memberGenesis)), rejected(0, ReasonUnauthorized))
	noNode := g.genesis(hosted, g.device("A1", "A", "macos", "admin"), g.device("A2", "A", "ios", "admin"))
	add("genesis-without-node-rejected", "A genesis of two devices and no Node: a state has exactly one Node.", fromGenesis(wireOf(t, noNode)), rejected(0, ReasonTransitionMismatch))
	sharedNode := g.node()
	sharedAdmin := g.device("A1", "A", "macos", "admin")
	sharedNode.PublicBundle.AgreementKey = sharedAdmin.PublicBundle.AgreementKey
	sharedGenesis := g.genesis(hosted, sharedAdmin, sharedNode)
	add("genesis-shared-key-rejected", "A genesis whose Node record reuses the admin device's agreement key.", fromGenesis(wireOf(t, sharedGenesis)), rejected(0, ReasonTransitionMismatch))
	add("chain-must-start-with-genesis", "From genesis, the first state is an admission.", fromGenesis(wireOf(t, t2)), rejected(0, ReasonLink))

	// Personal audience.
	p2 := g.step(p1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("B1", "B", "ios", "member")}})
	add("personal-second-person-rejected", "An admin admits a second person into a personal chain.", fromGenesis(wires(t, p1, p2)...), rejected(1, ReasonConsistency))
	p2own := g.step(p1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("A2", "A", "ios", "admin")}, evidence: join})
	add("personal-own-device-accepted", "The one person of a personal chain adds their iPhone with their role.", fromGenesis(wires(t, p1, p2own)...), accepted([]account.TrustStateV2{p1, p2own}, []string{"genesis", "admission-own-person"}))

	// Admission (Q1 c).
	add("admit-new-person-by-admin", "An admin admits a new person as a member.", fromGenesis(wires(t, t1, t2)...), accepted([]account.TrustStateV2{t1, t2}, []string{"genesis", "admission-new-person"}))
	t3newPerson := g.step(t2, admit, "B1", changeV2{add: []account.DeviceTrustRecordV2{g.device("C1", "C", "ios", "member")}})
	add("admit-new-person-by-member-rejected", "A member admits a new person.", fromGenesis(wires(t, t1, t2, t3newPerson)...), rejected(2, ReasonUnauthorized))
	add("admit-own-device-by-member", "A member admits a device of their own person with their role; admins are shown it (Q1 c).", fromGenesis(wires(t, t1, t2, t3)...),
		accepted([]account.TrustStateV2{t1, t2, t3}, []string{"genesis", "admission-new-person", "admission-own-person"}, noticeAt{index: 2, act: "admission-own-person", signer: "B1", deviceID: "B2"}))
	t3above := g.step(t2, admit, "B1", changeV2{add: []account.DeviceTrustRecordV2{g.device("B2", "B", "macos", "admin")}})
	add("admit-role-above-signer-rejected", "A member admits their own device as an admin.", fromGenesis(wires(t, t1, t2, t3above)...), rejected(2, ReasonUnauthorized))
	t3wrongRole := g.step(t2, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("B2", "B", "macos", "admin")}})
	add("admit-existing-person-other-role-rejected", "An admin admits a device for an existing member with another role: every record of a person carries one role.", fromGenesis(wires(t, t1, t2, t3wrongRole)...), rejected(2, ReasonConsistency))
	t3otherPerson := g.step(t2, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("B2", "B", "macos", "member")}})
	add("admit-other-person-device-by-admin", "An admin admits a device for another existing person, with that person's role.", fromGenesis(wires(t, t1, t2, t3otherPerson)...),
		accepted([]account.TrustStateV2{t1, t2, t3otherPerson}, []string{"genesis", "admission-new-person", "admission-other-person"}))
	secondNode := g.record("C1", "", account.RecordKindNode, "", "")
	t2node := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{secondNode}})
	add("admit-second-node-rejected", "An admission of a second Node: the Node is fixed for the chain's life (node-move is reserved).", fromGenesis(wires(t, t1, t2node)...), rejected(1, ReasonTransitionMismatch))
	shared := g.device("C1", "C", "ios", "member")
	shared.PublicBundle.AgreementKey = t1.Members[0].PublicBundle.AgreementKey
	t2shared := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{shared}})
	add("admit-shared-key-rejected", "A new member reuses a member's agreement key.", fromGenesis(wires(t, t1, t2shared)...), rejected(1, ReasonTransitionMismatch))

	// Removal.
	t4own := g.step(t3, revoke, "B1", changeV2{remove: []string{"B2"}})
	add("remove-own-device-by-member", "A member removes a device of their own person.", fromGenesis(wires(t, t1, t2, t3, t4own)...),
		accepted([]account.TrustStateV2{t1, t2, t3, t4own}, []string{"genesis", "admission-new-person", "admission-own-person", "removal-own-person"}, noticeAt{index: 2, act: "admission-own-person", signer: "B1", deviceID: "B2"}))
	t3self := g.step(t2, revoke, "B1", changeV2{remove: []string{"B1"}})
	add("device-removes-itself", "A device signs its own removal; the signer need not survive the state it signs.", fromGenesis(wires(t, t1, t2, t3self)...),
		accepted([]account.TrustStateV2{t1, t2, t3self}, []string{"genesis", "admission-new-person", "removal-own-person"}))
	t3a2 := g.step(t2, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("A2", "A", "ios", "admin")}})
	t4other := g.step(t3a2, revoke, "B1", changeV2{remove: []string{"A2"}})
	add("remove-other-person-by-member-rejected", "A member removes an admin's device.", fromGenesis(wires(t, t1, t2, t3a2, t4other)...), rejected(3, ReasonUnauthorized))
	t4person := g.step(t3, revoke, "A1", changeV2{remove: []string{"B1", "B2"}})
	add("remove-person-by-admin", "An admin removes a person: every one of their records in one revocation.", fromGenesis(wires(t, t1, t2, t3, t4person)...),
		accepted([]account.TrustStateV2{t1, t2, t3, t4person}, []string{"genesis", "admission-new-person", "admission-own-person", "removal-other-person"}, noticeAt{index: 2, act: "admission-own-person", signer: "B1", deviceID: "B2"}))
	t3lastAdmin := g.step(t2, revoke, "A1", changeV2{remove: []string{"A1"}})
	add("remove-last-admin-rejected", "The only admin removes their only device: no state leaves zero admins.", fromGenesis(wires(t, t1, t2, t3lastAdmin)...), rejected(2, ReasonConsistency))
	t2node2 := g.step(t1, revoke, "A1", changeV2{remove: []string{"N"}})
	add("remove-node-rejected", "An admin removes the Node.", fromGenesis(wires(t, t1, t2node2)...), rejected(1, ReasonUnauthorized))
	t3suspend := g.step(t2, account.TransitionV2Suspension, "A1", changeV2{remove: []string{"B1"}})
	add("suspension-single-target", "An admin suspends one device of another person.", fromGenesis(wires(t, t1, t2, t3suspend)...),
		accepted([]account.TrustStateV2{t1, t2, t3suspend}, []string{"genesis", "admission-new-person", "removal-other-person"}))
	t4suspendTwo := g.step(t3, account.TransitionV2Suspension, "A1", changeV2{remove: []string{"B1", "B2"}})
	add("suspension-two-targets-rejected", "A suspension names exactly one member.", fromGenesis(wires(t, t1, t2, t3, t4suspendTwo)...), rejected(3, ReasonTransitionMismatch))

	// Role change.
	roleChange := account.TransitionV2RoleChange
	t4role := g.step(t3, roleChange, "A1", changeV2{roles: map[string]string{"B1": "admin", "B2": "admin"}})
	add("role-change-resigns-all-person-records", "An admin makes B an admin: both of B's records are re-signed in one transition.", fromGenesis(wires(t, t1, t2, t3, t4role)...),
		accepted([]account.TrustStateV2{t1, t2, t3, t4role}, []string{"genesis", "admission-new-person", "admission-own-person", "role-change"}, noticeAt{index: 2, act: "admission-own-person", signer: "B1", deviceID: "B2"}))
	t4partial := g.step(t3, roleChange, "A1", changeV2{roles: map[string]string{"B1": "admin"}})
	add("role-change-partial-rejected", "A role change that re-signs one of B's two records.", fromGenesis(wires(t, t1, t2, t3, t4partial)...), rejected(3, ReasonTransitionMismatch))
	t3memberRole := g.step(t2, roleChange, "B1", changeV2{roles: map[string]string{"B1": "admin"}})
	add("role-change-by-member-rejected", "A member makes themselves an admin.", fromGenesis(wires(t, t1, t2, t3memberRole)...), rejected(2, ReasonUnauthorized))
	t3demote := g.step(t2, roleChange, "A1", changeV2{roles: map[string]string{"A1": "member"}})
	add("role-change-last-admin-demoted-rejected", "The only admin demotes themselves.", fromGenesis(wires(t, t1, t2, t3demote)...), rejected(2, ReasonConsistency))
	t5demote := g.step(t4role, roleChange, "B1", changeV2{roles: map[string]string{"A1": "member"}})
	add("role-change-demotes-other-admin", "With B an admin, B demotes A: one admin remains.", fromGenesis(wires(t, t1, t2, t3, t4role, t5demote)...),
		accepted([]account.TrustStateV2{t1, t2, t3, t4role, t5demote}, []string{"genesis", "admission-new-person", "admission-own-person", "role-change", "role-change"}, noticeAt{index: 2, act: "admission-own-person", signer: "B1", deviceID: "B2"}))

	// Platforms, unknown kinds and roles.
	t2android := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("B1", "B", "android", "member")}})
	add("platform-android-accepted", "An Android device is a device like any other.", fromGenesis(wires(t, t1, t2android)...), accepted([]account.TrustStateV2{t1, t2android}, []string{"genesis", "admission-new-person"}))
	t2otherPlatform := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("B1", "B", "visionos", "member")}})
	add("platform-unknown-is-a-device", "A platform this verifier does not know is a device with its person's role (shown as Other device).", fromGenesis(wires(t, t1, t2otherPlatform)...),
		accepted([]account.TrustStateV2{t1, t2otherPlatform}, []string{"genesis", "admission-new-person"}))
	relay := g.record("X1", "A", "relay", "", "admin")
	t2relay := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{relay}})
	t3afterRelay := g.step(t2relay, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("A2", "A", "ios", "admin")}})
	add("unknown-kind-kept-no-authority", "A record of a kind this verifier does not know is kept with no authority, and the chain goes on verifying.", fromGenesis(wires(t, t1, t2relay, t3afterRelay)...),
		accepted([]account.TrustStateV2{t1, t2relay, t3afterRelay}, []string{"genesis", "admission-own-person", "admission-own-person"}))
	t2zeroPerson := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.record("X1", "", "relay", "", "admin")}})
	add("unknown-kind-zero-person-malformed", "A record of a kind this verifier does not know with the zero person ID: only the Node record carries it.", fromGenesis(wires(t, t1, t2zeroPerson)...), rejected(1, ReasonMalformed))
	t3relaySigns := g.step(t2relay, admit, "X1", changeV2{add: []account.DeviceTrustRecordV2{g.device("A2", "A", "ios", "admin")}})
	add("unknown-kind-signer-rejected", "A transition signed by a member of an unknown kind.", fromGenesis(wires(t, t1, t2relay, t3relaySigns)...), rejected(2, ReasonUnauthorized))
	t2auditor := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("C1", "C", "web", "auditor")}})
	add("unknown-role-no-authority", "A person of a role this verifier does not know is kept with no authority.", fromGenesis(wires(t, t1, t2auditor)...),
		accepted([]account.TrustStateV2{t1, t2auditor}, []string{"genesis", "admission-new-person"}))
	t3auditorSigns := g.step(t2auditor, admit, "C1", changeV2{add: []account.DeviceTrustRecordV2{g.device("C2", "C", "web", "auditor")}})
	add("unknown-role-signer-rejected", "A transition signed by a device of an unknown role.", fromGenesis(wires(t, t1, t2auditor, t3auditorSigns)...), rejected(2, ReasonUnauthorized))

	// Caps, from checkpoints whose head A has ten devices.
	tenHead := t1
	for number := 2; number <= 10; number++ {
		tenHead = g.step(tenHead, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device(fmt.Sprintf("A%d", number), "A", "ios", "admin")}})
	}
	tenCheckpoint := checkpointV2Doc(t, tenHead, hosted)
	eleventh := g.step(tenHead, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("A11", "A", "ios", "admin")}})
	add("person-device-cap-11-rejected", "An eleventh device for one person.", fromCheckpoint(tenCheckpoint, wireOf(t, tenHead), wireOf(t, eleventh)), rejected(0, ReasonCap))
	relayEleventh := g.step(tenHead, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.record("X1", "A", "relay", "", "admin")}})
	add("unknown-kind-counts-against-person-cap", "A record of an unknown kind counts as one of its person's ten devices.", fromCheckpoint(tenCheckpoint, wireOf(t, tenHead), wireOf(t, relayEleventh)), rejected(0, ReasonCap))
	withRecovery := g.step(tenHead, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.recovery("RA", "A", "admin")}})
	add("recovery-key-is-not-a-device", "A person with ten devices still adds their one recovery key.", fromCheckpoint(tenCheckpoint, wireOf(t, tenHead), wireOf(t, withRecovery)),
		accepted([]account.TrustStateV2{withRecovery}, []string{"admission-own-person"}))
	secondRecovery := g.step(withRecovery, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.recovery("RA2", "A", "admin")}})
	add("person-recovery-cap-2-rejected", "A second recovery key for one person.", fromCheckpoint(tenCheckpoint, wireOf(t, tenHead), wireOf(t, withRecovery), wireOf(t, secondRecovery)), rejected(1, ReasonCap))

	// The state ceiling: a 511-member head, then 512 accepted and 513 refused.
	bigHead := g.bigState(t, 511, hosted)
	bigCheckpoint := checkpointV2Doc(t, bigHead, hosted)
	big512 := g.step(bigHead, admit, "P1D1", changeV2{add: []account.DeviceTrustRecordV2{g.device("P47D5", "P47", "ios", "member")}})
	big513 := g.step(big512, admit, "P1D1", changeV2{add: []account.DeviceTrustRecordV2{g.device("P47D6", "P47", "ios", "member")}})
	add("state-cap-513-rejected", "From a 511-member checkpoint: the 512th member is accepted, a 513th refused (Q2: 512 members).", fromCheckpoint(bigCheckpoint, wireOf(t, bigHead), wireOf(t, big512), wireOf(t, big513)), rejected(1, ReasonCap))

	// Recovery.
	recoverKind := account.TransitionV2Recovery
	t3rb := g.step(t2, admit, "B1", changeV2{add: []account.DeviceTrustRecordV2{g.recovery("RB", "B", "member")}})
	t4use := g.step(t3rb, recoverKind, "RB", changeV2{remove: []string{"RB"}, add: []account.DeviceTrustRecordV2{g.device("B3", "B", "ios", "member")}})
	add("recovery-use-adds-own-person-device", "B's recovery key adds one device for B, with B's role, and is used up.", fromGenesis(wires(t, t1, t2, t3rb, t4use)...),
		accepted([]account.TrustStateV2{t1, t2, t3rb, t4use}, []string{"genesis", "admission-new-person", "admission-own-person", "recovery"},
			noticeAt{index: 2, act: "admission-own-person", signer: "B1", deviceID: "RB"}, noticeAt{index: 3, act: "recovery", signer: "RB", deviceID: "B3"}))
	t4useOther := g.step(t3rb, recoverKind, "RB", changeV2{remove: []string{"RB"}, add: []account.DeviceTrustRecordV2{g.device("A2", "A", "ios", "admin")}})
	add("recovery-use-own-person-only", "B's recovery key adds a device for A.", fromGenesis(wires(t, t1, t2, t3rb, t4useOther)...), rejected(3, ReasonUnauthorized))
	t4useKeep := g.step(t3rb, recoverKind, "RB", changeV2{remove: []string{"B1"}, add: []account.DeviceTrustRecordV2{g.device("B3", "B", "ios", "member")}})
	add("recovery-use-keeps-key-rejected", "A recovery that does not remove its own key.", fromGenesis(wires(t, t1, t2, t3rb, t4useKeep)...), rejected(3, ReasonTransitionMismatch))
	t4useBelowCap := g.step(t3rb, recoverKind, "RB", changeV2{remove: []string{"B1", "RB"}, add: []account.DeviceTrustRecordV2{g.device("B3", "B", "ios", "member")}})
	add("recovery-use-below-cap-cannot-remove", "A recovery removes one of its person's devices while they have fewer than ten.", fromGenesis(wires(t, t1, t2, t3rb, t4useBelowCap)...), rejected(3, ReasonUnauthorized))
	bTen := t3rb
	for number := 2; number <= 10; number++ {
		bTen = g.step(bTen, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device(fmt.Sprintf("B%d", number), "B", "ios", "member")}})
	}
	atCap := g.step(bTen, recoverKind, "RB", changeV2{remove: []string{"B3", "RB"}, add: []account.DeviceTrustRecordV2{g.device("B11", "B", "ios", "member")}})
	add("recovery-use-at-cap-replaces-one-device", "At ten devices, a recovery replaces one of its person's devices with the new one.", fromCheckpoint(checkpointV2Doc(t, bTen, hosted), wireOf(t, bTen), wireOf(t, atCap)),
		accepted([]account.TrustStateV2{atCap}, []string{"recovery"}, noticeAt{index: 0, act: "recovery", signer: "RB", deviceID: "B11"}))
	t4bLeaves := g.step(t3rb, revoke, "B1", changeV2{remove: []string{"B1"}})
	t5escalate := g.step(t4bLeaves, recoverKind, "RB", changeV2{remove: []string{"RB"}, add: []account.DeviceTrustRecordV2{g.device("B9", "B", "ios", "admin")}})
	t6demote := g.step(t5escalate, roleChange, "B9", changeV2{roles: map[string]string{"A1": "member"}})
	add("recovery-use-role-above-key-rejected", "B's member recovery key, used once B has no device, adds B's device as an admin (which would then demote A): a recovery adds a device with its key's role.",
		fromGenesis(wires(t, t1, t2, t3rb, t4bLeaves, t5escalate, t6demote)...), rejected(4, ReasonUnauthorized))
	t4recoveryAdmits := g.step(t3rb, admit, "RB", changeV2{add: []account.DeviceTrustRecordV2{g.device("B3", "B", "ios", "member")}})
	add("recovery-key-cannot-sign-admission", "A recovery key signs an admission.", fromGenesis(wires(t, t1, t2, t3rb, t4recoveryAdmits)...), rejected(3, ReasonUnauthorized))
	t4deviceRecovers := g.step(t3rb, recoverKind, "B1", changeV2{remove: []string{"RB"}, add: []account.DeviceTrustRecordV2{g.device("B3", "B", "ios", "member")}})
	add("recovery-by-device-rejected", "A device signs a recovery.", fromGenesis(wires(t, t1, t2, t3rb, t4deviceRecovers)...), rejected(3, ReasonUnauthorized))

	// The operator (the Node's setup tool).
	t2op := g.step(t1, admit, "N", changeV2{add: []account.DeviceTrustRecordV2{g.device("B1", "B", "ios", "member")}})
	add("operator-admission-refused-by-policy", "The Node admits a device on a chain whose genesis sets noOperatorAdmission.", fromGenesis(wires(t, t1, t2op)...), rejected(1, ReasonPolicy))
	o1 := g.genesis(operated, g.device("A1", "A", "macos", "admin"), g.node())
	o2 := g.step(o1, admit, "N", changeV2{add: []account.DeviceTrustRecordV2{g.device("A2", "A", "ios", "admin")}})
	add("operator-admission-keeps-person-role", "Where the policy allows, the Node admits a device for an existing person with that person's role; admins are shown it.", fromGenesis(wires(t, o1, o2)...),
		accepted([]account.TrustStateV2{o1, o2}, []string{"genesis", "operator-admission"}, noticeAt{index: 1, act: "operator-admission", signer: "N", deviceID: "A2"}))
	o2member := g.step(o1, admit, "N", changeV2{add: []account.DeviceTrustRecordV2{g.device("B1", "B", "linux", "member")}})
	o3remove := g.step(o2member, revoke, "N", changeV2{remove: []string{"B1"}})
	add("operator-admission-new-person-as-member", "The Node admits a new person as a member, then removes them.", fromGenesis(wires(t, o1, o2member, o3remove)...),
		accepted([]account.TrustStateV2{o1, o2member, o3remove}, []string{"genesis", "operator-admission", "operator-removal"},
			noticeAt{index: 1, act: "operator-admission", signer: "N", deviceID: "B1"}, noticeAt{index: 2, act: "operator-removal", signer: "N", deviceID: "B1"}))
	o2recovery := g.step(o1, admit, "N", changeV2{add: []account.DeviceTrustRecordV2{g.recovery("RA", "A", "admin")}})
	add("operator-admission-recovery-rejected", "The Node admits a recovery key for an existing admin: the operator admits devices only.", fromGenesis(wires(t, o1, o2recovery)...), rejected(1, ReasonUnauthorized))
	o2relay := g.step(o1, admit, "N", changeV2{add: []account.DeviceTrustRecordV2{g.record("X1", "B", "relay", "", "member")}})
	add("operator-admission-unknown-kind-rejected", "The Node admits a record of a kind the verifier does not know for a new person: the operator admits devices only.", fromGenesis(wires(t, o1, o2relay)...), rejected(1, ReasonUnauthorized))
	o2admin := g.step(o1, admit, "N", changeV2{add: []account.DeviceTrustRecordV2{g.device("B1", "B", "linux", "admin")}})
	add("operator-admission-new-person-as-admin-rejected", "The Node admits a new person as an admin.", fromGenesis(wires(t, o1, o2admin)...), rejected(1, ReasonUnauthorized))
	o2role := g.step(o1, roleChange, "N", changeV2{roles: map[string]string{"A1": "member"}})
	add("operator-role-change-rejected", "The Node changes a role.", fromGenesis(wires(t, o1, o2role)...), rejected(1, ReasonUnauthorized))

	// Reserved and unknown transitions.
	for _, kind := range []string{account.TransitionV2Rekey, account.TransitionV2PolicyAmendment, account.TransitionV2NodeMove, "merge"} {
		reserved := g.step(t1, kind, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("A2", "A", "ios", "admin")}})
		reserved.Transition.TargetDeviceIDs = []identity.DeviceID{dev("A2")}
		reserved = g.resign(t1, reserved)
		id := "reserved-transitions-refused-" + kind
		doc := "The reserved " + kind + " transition is refused until it is specified."
		if kind == "merge" {
			id, doc = "unknown-transition-refused", "A transition kind no verifier knows is refused like a reserved one."
		}
		add(id, doc, fromGenesis(wires(t, t1, reserved)...), rejected(1, ReasonRefusedTransition))
	}

	// The decoder's order (cap, version, malformed, cap, malformed), on exact
	// bytes: each language reads JSON itself, so these pin the spelling rules.
	add("decode-kind-key-case-malformed", "A top-level key spelled Kind is not kind: the document has no kind (malformed), though its value is a v1 kind.",
		fromGenesis(exactDocument(`{"Kind":"account.trust-state-commit.v1"}`)), rejected(0, ReasonMalformed))
	add("decode-duplicate-kind-malformed", "A duplicate top-level key is refused before the kind is read, whichever kind comes last.",
		fromGenesis(exactDocument(`{"kind":"account.trust-state.v2","kind":"account.trust-state-commit.v1"}`)), rejected(0, ReasonMalformed))
	add("decode-v1-kind-before-fields", "A v1 kind is version even when another field has the wrong type.",
		fromGenesis(exactDocument(`{"epoch":{},"kind":"account.trust-state-commit.v1"}`)), rejected(0, ReasonVersion))
	add("decode-lone-surrogate-malformed", "A key escaping half a surrogate pair is not JSON text either reader accepts: malformed before the kind is read.",
		fromGenesis(exactDocument(`{"kind":"account.trust-state-commit.v1","\ud800":1}`)), rejected(0, ReasonMalformed))
	add("decode-nesting-too-deep-malformed", "A value nested 64 deep is past either reader's limit: malformed before the kind is read.",
		fromGenesis(exactDocument(`{"kind":"account.trust-state-commit.v1","x":`+strings.Repeat("[", 64)+strings.Repeat("]", 64)+`}`)), rejected(0, ReasonMalformed))
	add("decode-nesting-at-limit-version", "A value nested 63 deep is within both readers' limit: a v1 kind is version.",
		fromGenesis(exactDocument(`{"kind":"account.trust-state-commit.v1","x":`+strings.Repeat("[", 63)+strings.Repeat("]", 63)+`}`)), rejected(0, ReasonVersion))
	tooMany := `{"extra":1,"kind":"account.trust-state.v2","members":[0` + strings.Repeat(",0", account.MaxTrustMembersV2) + `]}`
	add("decode-member-count-before-fields", "A v2 kind with 513 members is cap, counted before the field set or any member is read.",
		fromGenesis(exactDocument(tooMany)), rejected(0, ReasonCap))
	// Keys are one key when their unescaped Unicode scalars are equal, never by
	// canonical equivalence: U+00E9 and e U+0301 are two keys, as are K and the
	// Kelvin sign U+212A.
	const v1Kind = `{"kind":"account.trust-state-commit.v1"`
	const precomposed, decomposed = "\u00e9", "e\u0301" // raw UTF-8 in the document
	add("decode-equivalent-keys-version", "Two top-level keys that are canonically equivalent but not the same scalars (U+00E9 and e U+0301, raw UTF-8) are two keys, not a duplicate: a v1 kind is version.",
		fromGenesis(exactDocument(v1Kind+`,"`+precomposed+`":1,"`+decomposed+`":1}`)), rejected(0, ReasonVersion))
	add("decode-equivalent-nested-keys-version", "Two nested keys K and the Kelvin sign U+212A, canonically equivalent but not the same scalars, are two keys: a v1 kind is version.",
		fromGenesis(exactDocument(v1Kind+`,"x":{"K":1,"\u212a":1}}`)), rejected(0, ReasonVersion))
	add("decode-equivalent-keys-member-count-cap", "Canonically equivalent top-level keys beside 513 members of a v2 kind: not a duplicate, so the count decides (cap).",
		fromGenesis(exactDocument(`{"`+decomposed+`":1,"kind":"account.trust-state.v2","members":[0`+strings.Repeat(",0", account.MaxTrustMembersV2)+`],"`+precomposed+`":1}`)), rejected(0, ReasonCap))
	add("decode-escaped-duplicate-key-malformed", "A key spelled once raw and once as a \\u escape is one key after unescaping: a duplicate, malformed before the kind is read.",
		fromGenesis(exactDocument(v1Kind+`,"`+precomposed+`":1,"\u00e9":1}`)), rejected(0, ReasonMalformed))
	// Each of the scanner's rules on its own: every document below has a v1
	// kind, so a reader that drops the rule reads version instead of malformed.
	for _, item := range []struct{ id, doc, document string }{
		{"decode-nested-duplicate-key-malformed", "A duplicate key in a nested object.", v1Kind + `,"x":{"a":1,"a":1}}`},
		{"decode-lone-low-surrogate-malformed", "A \\u escape of a low surrogate alone.", v1Kind + `,"x":"\udc00"}`},
		{"decode-high-surrogate-without-low-malformed", "A \\u escape of a high surrogate followed by a character, not a low surrogate's escape.", v1Kind + `,"x":"\ud800A"}`},
		{"decode-fraction-without-digits-malformed", "A number with no digit after its decimal point.", v1Kind + `,"x":1.}`},
		{"decode-exponent-without-digits-malformed", "A number with no digit in its exponent.", v1Kind + `,"x":1e}`},
		{"decode-raw-control-character-malformed", "A raw tab (U+0009) inside a string.", v1Kind + `,"x":"a` + "\t" + `b"}`},
		{"decode-unknown-escape-malformed", "An escape RFC 8259 does not define (\\x).", v1Kind + `,"x":"\x"}`},
		{"decode-trailing-content-malformed", "A second object after the document.", v1Kind + `}{}`},
	} {
		add(item.id, item.doc+" Malformed before the kind is read.", fromGenesis(exactDocument(item.document)), rejected(0, ReasonMalformed))
	}

	// Versions, signatures, links.
	add("v1-record-refused", "A v1 trust commit given to a v2 verifier.", verifyInputV2{Op: "verify", From: "genesis", States: []json.RawMessage{v1CommitDocument(t)}}, rejected(0, ReasonVersion))
	v1Signed := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("B1", "B", "ios", "member")}})
	for index := range v1Signed.Members {
		if v1Signed.Members[index].DeviceID == dev("B1") {
			legacy := v1Signed.Members[index]
			v1Signed.Members[index].Signature = signFixture(g.keyOf(t1.Members[0]), v1RecordTranscript(legacy, "ios"))
		}
	}
	v1Signed = g.resign(t1, v1Signed)
	add("v1-transcript-signature-refused", "A record signed over the v1 record transcript: the v2 domain never accepts it.", fromGenesis(wires(t, t1, v1Signed)...), rejected(1, ReasonSignature))
	badState := t2
	b1, _ := memberV2(t2.Members, dev("B1"))
	badState.Signature = signFixture(g.keyOf(b1), account.TrustStateV2Transcript(t2))
	add("bad-state-signature-rejected", "A state signed by another member's key than its signer's.", fromGenesis(wires(t, t1, badState)...), rejected(1, ReasonSignature))
	badRecord := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("B1", "B", "ios", "member")}})
	for index := range badRecord.Members {
		if badRecord.Members[index].DeviceID == dev("B1") {
			badRecord.Members[index].Signature = signFixture(g.keyOf(badRecord.Members[index]), account.TrustRecordV2Transcript(badRecord.Members[index]))
		}
	}
	badRecord = g.resign(t1, badRecord)
	add("bad-record-signature-rejected", "An admitted record self-signed instead of signed by the state's signer.", fromGenesis(wires(t, t1, badRecord)...), rejected(1, ReasonSignature))
	wrongLink := t3
	other := sha256.Sum256([]byte("another commit"))
	wrongLink.PreviousCommitDigest = &other
	wrongLink = g.resign(t2, wrongLink)
	add("previous-digest-mismatch-rejected", "A successor whose previous commit digest is not the head's.", fromGenesis(wires(t, t1, t2, wrongLink)...), rejected(2, ReasonLink))
	mutated := t3
	mutated.Members = append([]account.DeviceTrustRecordV2(nil), t3.Members...)
	for index := range mutated.Members {
		if mutated.Members[index].DeviceID == dev("B1") {
			mutated.Members[index].Platform = "android"
		}
	}
	mutated = g.resign(t2, mutated)
	add("survivor-mutated-rejected", "An admission that also changes a survivor's bytes.", fromGenesis(wires(t, t1, t2, mutated)...), rejected(2, ReasonTransitionMismatch))

	// Checkpoints.
	t5 := g.step(t4role, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("C1", "C", "windows", "member")}, evidence: join})
	fullChain := []account.TrustStateV2{t1, t2, t3, t4role, t5}
	add("chain-from-genesis", "Five states verified from genesis; checkpoint-resume-same-head reaches the same head.", fromGenesis(wires(t, fullChain...)...),
		accepted(fullChain, []string{"genesis", "admission-new-person", "admission-own-person", "role-change", "admission-new-person"}, noticeAt{index: 2, act: "admission-own-person", signer: "B1", deviceID: "B2"}))
	add("checkpoint-resume-same-head", "Resumed from the checkpoint at revision 3, the last two states verify to the same head as from genesis.", fromCheckpoint(checkpointV2Doc(t, t3, hosted), wireOf(t, t3), wires(t, t4role, t5)...),
		accepted([]account.TrustStateV2{t4role, t5}, []string{"role-change", "admission-new-person"}))
	add("checkpoint-head-digest-mismatch-rejected", "A checkpoint naming revision 3 with the revision 2 state as its head.", fromCheckpoint(checkpointV2Doc(t, t3, hosted), wireOf(t, t2), wireOf(t, t4role)), rejected(-1, ReasonCheckpoint))
	add("checkpoint-policy-carried", "The checkpoint carries the chain's policy, which its head signs: a resumed verifier still refuses the operator.", fromCheckpoint(checkpointV2Doc(t, t1, hosted), wireOf(t, t1), wireOf(t, t2op)), rejected(0, ReasonPolicy))
	add("checkpoint-policy-mismatch-rejected", "A checkpoint naming a policy its head did not sign (operator admission allowed, over a head that refuses it).", fromCheckpoint(checkpointV2Doc(t, t1, operated), wireOf(t, t1), wireOf(t, t2op)), rejected(-1, ReasonCheckpoint))
	policyChanged := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("B1", "B", "ios", "member")}})
	policyChanged.Policy = operated
	policyChanged = g.resign(t1, policyChanged)
	add("successor-policy-changed-rejected", "An admission that also signs a different policy: the policy is the chain's for its life (policy-amendment is reserved).", fromGenesis(wires(t, t1, policyChanged)...), rejected(1, ReasonLink))
	checkpointObject := checkpointV2Doc(t, t3, hosted)
	add("checkpoint-wire-bytes", "The canonical checkpoint wire: keys sorted, no whitespace.", map[string]any{"op": "checkpoint-wire", "checkpoint": checkpointObject}, map[string]string{"wire": string(checkpointObject)})

	// Key suites this verifier does not know (crypto-ops hygiene O2 A): the
	// record is kept and counted, its keys are opaque bytes never parsed or
	// compared, and it has no authority.
	const ed25519 = "ed25519-v1"
	b2foreign := g.foreign("B2", "B", account.RecordKindDevice, "linux", "member", ed25519, opaqueKey("B2 signing", account.MaxSuiteKeyBytesV2), opaqueKey("B2 agreement", 32))
	u3 := g.step(t2, admit, "B1", changeV2{add: []account.DeviceTrustRecordV2{b2foreign}, evidence: join})
	u4 := g.step(u3, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("C1", "C", "ios", "member")}})
	add("unknown-suite-member-has-no-authority", "B admits a device of a suite this verifier does not know (a 4096-byte signing key, the longest it keeps): it is kept with no authority, admins are shown it, and the chain goes on verifying.",
		fromGenesis(wires(t, t1, t2, u3, u4)...),
		accepted([]account.TrustStateV2{t1, t2, u3, u4}, []string{"genesis", "admission-new-person", "admission-own-person", "admission-new-person"}, noticeAt{index: 2, act: "admission-own-person", signer: "B1", deviceID: "B2"}))
	u4signs := g.step(u3, admit, "B2", changeV2{add: []account.DeviceTrustRecordV2{g.device("B3", "B", "ios", "member")}})
	add("unknown-suite-signer-rejected", "A transition signed by the member of an unknown suite: it cannot sign on this verifier.", fromGenesis(wires(t, t1, t2, u3, u4signs)...), rejected(3, ReasonUnauthorized))
	// The Sync Node's rule: a linked entry from an unknown-suite signer asks
	// for an update; an unlinked one is an untrusted chain first. Swift reads
	// these on AccountTrustCoordinator.append (NodeAccountVectorTests).
	add("node-append-unknown-suite-signer-update-required", "On the Node, a change that follows the head and is signed by a member of an unknown suite: a newer client made it, so the answer is update-required, not a refusal.",
		nodeAppend(t, u3, HistoryEntryV2{State: u4signs}), map[string]string{"result": "update-required"})
	forged := u4signs
	forgedPrevious := account.TrustCommitV2Digest(t2)
	forged.Revision, forged.PreviousCommitDigest = u3.Revision+2, &forgedPrevious
	forged = g.resign(u3, forged)
	add("node-append-unlinked-unknown-suite-signer-rejected", "On the Node, a forged entry that names an unknown-suite member as signer but does not follow the head (revision head+2, another previous digest): the link is checked first, so it is an untrusted chain (link), never update-required.",
		nodeAppend(t, u3, HistoryEntryV2{State: forged}), rejected(0, ReasonLink))
	foreignEleventh := g.step(tenHead, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.foreign("A11", "A", account.RecordKindDevice, "ios", "admin", ed25519, opaqueKey("A11 signing", 32), opaqueKey("A11 agreement", 32))}})
	add("unknown-suite-counts-against-person-cap", "A device of an unknown suite counts as one of its person's ten devices.", fromCheckpoint(tenCheckpoint, wireOf(t, tenHead), wireOf(t, foreignEleventh)), rejected(0, ReasonCap))
	freshPoint := publicBytes(g.key())
	a1record, _ := memberV2(t1.Members, dev("A1"))
	sameBytes := g.foreign("U1", "A", account.RecordKindDevice, "web", "admin", ed25519, a1record.PublicBundle.AgreementKey, freshPoint)
	k2 := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{sameBytes}})
	reuses := g.device("C1", "C", "ios", "member")
	reuses.PublicBundle.AgreementKey = freshPoint
	k3 := g.step(k2, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{reuses}})
	add("unknown-suite-keys-never-compared", "An unknown suite's key bytes are opaque: a record whose signing key has the bytes of A1's P-256 agreement key is admitted, and so is a P-256 device whose agreement key has the bytes of that record's agreement key.",
		fromGenesis(wires(t, t1, k2, k3)...), accepted([]account.TrustStateV2{t1, k2, k3}, []string{"genesis", "admission-own-person", "admission-new-person"}))
	foreignGenesis := g.genesis(hosted, g.foreign("A1", "A", account.RecordKindDevice, "macos", "admin", ed25519, opaqueKey("A1 signing", 32), opaqueKey("A1 agreement", 32)), g.node())
	add("genesis-unknown-suite-admin-rejected", "A genesis whose admin device is of an unknown suite: the first admin must be able to sign on this verifier.", fromGenesis(wireOf(t, foreignGenesis)), rejected(0, ReasonUnauthorized))
	tooLong := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.foreign("U1", "A", account.RecordKindDevice, "web", "admin", ed25519, opaqueKey("U1 signing", account.MaxSuiteKeyBytesV2+1), opaqueKey("U1 agreement", 32))}})
	add("unknown-suite-key-too-long-malformed", "An unknown suite's key of 4097 bytes, past suiteKeyMaxBytes.", fromGenesis(wires(t, t1, tooLong)...), rejected(1, ReasonMalformed))
	emptyKey := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.foreign("U1", "A", account.RecordKindDevice, "web", "admin", ed25519, opaqueKey("U1 signing", 32), []byte{})}})
	add("unknown-suite-empty-key-malformed", "An unknown suite's empty agreement key.", fromGenesis(wires(t, t1, emptyKey)...), rejected(1, ReasonMalformed))
	badSuite := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.foreign("U1", "A", account.RecordKindDevice, "web", "admin", "ed25519_v1", opaqueKey("U1 signing", 32), opaqueKey("U1 agreement", 32))}})
	add("suite-pattern-malformed", "A suite outside ^[a-z][a-z0-9-]{0,15}$ (an underscore).", fromGenesis(wires(t, t1, badSuite)...), rejected(1, ReasonMalformed))
	badPoint := g.device("U1", "A", "web", "admin")
	badPoint.PublicBundle.AgreementKey = opaqueKey("not a point", 65)
	badPoint.PublicBundle.AgreementKey[0] = 4
	notPoint := g.step(t1, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{badPoint}})
	add("p256-key-not-a-point-malformed", "A p256-v1 record's 65-byte agreement key that is no P-256 point: a known suite's keys are parsed.", fromGenesis(wires(t, t1, notPoint)...), rejected(1, ReasonMalformed))
	// A suite added after trust v2 never makes a state refused because of its
	// keys: a verifier that knows it gives a record whose keys fail its checks,
	// or equal another record's, no authority. These states stay valid for every
	// verifier, old or new.
	copied := g.foreign("B2", "B", account.RecordKindDevice, "linux", "member", ed25519, a1record.PublicBundle.SigningKey, a1record.PublicBundle.AgreementKey)
	c3 := g.step(t2, admit, "B1", changeV2{add: []account.DeviceTrustRecordV2{copied}, evidence: join})
	c4 := g.step(c3, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{g.device("C1", "C", "ios", "member")}})
	add("unknown-suite-other-record-keys-kept", "A member admits, for their own person, a record of an unknown suite carrying A1's exact signing and agreement key bytes: it is kept, counted and has no authority, admins are shown it, and the chain goes on verifying.",
		fromGenesis(wires(t, t1, t2, c3, c4)...),
		accepted([]account.TrustStateV2{t1, t2, c3, c4}, []string{"genesis", "admission-new-person", "admission-own-person", "admission-new-person"}, noticeAt{index: 2, act: "admission-own-person", signer: "B1", deviceID: "B2"}))
	twin := g.foreign("U2", "A", account.RecordKindDevice, "web", "admin", ed25519, a1record.PublicBundle.SigningKey, a1record.PublicBundle.SigningKey)
	c5 := g.step(c4, admit, "A1", changeV2{add: []account.DeviceTrustRecordV2{twin}})
	add("unknown-suite-equal-keys-kept", "A record of an unknown suite whose agreement key is its own signing key and both are A1's signing key, beside B2 carrying the same bytes: kept with no authority.",
		fromGenesis(wires(t, t1, t2, c3, c4, c5)...),
		accepted([]account.TrustStateV2{t1, t2, c3, c4, c5}, []string{"genesis", "admission-new-person", "admission-own-person", "admission-new-person", "admission-own-person"}, noticeAt{index: 2, act: "admission-own-person", signer: "B1", deviceID: "B2"}))

	var out bytes.Buffer
	out.WriteString("{\n  \"kind\": \"account-v1.vectors\",\n  \"schemaVersion\": 1,\n")
	out.WriteString("  \"description\": \"Trust v2 beside v1 (docs/plans/2026-11-19-team-foundations-design.md §2.3, §2.4, §7; Protocol/account-v1/trust-transcript.md, Trust v2). Readers: Go protocol/trust/v2_vectors_test.go, Swift Tests/PlainpostAccountProtocolTests/TrustV2VectorTests.swift. Written by protocol/trust/v2_fixture_test.go from test-only keys with RFC 6979 signatures; each expectation is the design's. A state object is its canonical wire: a reader serialises it with sorted keys and no whitespace. A state given as a JSON string is the document's exact bytes, which a reader feeds to its decoder unchanged.\",\n")
	out.WriteString("  \"source\": \"spec\",\n  \"cases\": [\n")
	for index, item := range cases {
		encoded, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString("    ")
		out.Write(encoded)
		if index < len(cases)-1 {
			out.WriteString(",")
		}
		out.WriteString("\n")
	}
	out.WriteString("  ]\n}\n")
	return out.Bytes()
}

// bigState is a team head of count members: 46 people with ten devices and a
// recovery key each, the Node, and the 47th person's first devices. P1 is admin.
func (g *genV2) bigState(t *testing.T, count int, policy account.TrustPolicyV2) account.TrustStateV2 {
	var members []account.DeviceTrustRecordV2
	signer := g.device("P1D1", "P1", "macos", "admin")
	members = append(members, g.signRecord(signer, signer, 1))
	members = append(members, g.signRecord(g.node(), signer, 1))
	for index := 1; index <= 47 && len(members) < count; index++ {
		role := "member"
		if index == 1 {
			role = "admin"
		}
		for number := 1; number <= 11 && len(members) < count; number++ {
			if index == 1 && number == 1 {
				continue
			}
			name, personName := fmt.Sprintf("P%dD%d", index, number), fmt.Sprintf("P%d", index)
			var record account.DeviceTrustRecordV2
			if number == 11 {
				record = g.record(name, personName, account.RecordKindRecovery, "", role)
			} else {
				record = g.device(name, personName, "ios", role)
			}
			members = append(members, g.signRecord(record, signer, uint64(len(members))))
		}
	}
	sortRecords(members)
	previous := sha256.Sum256([]byte("the commit before the checkpoint"))
	state := account.TrustStateV2{
		AccountID: g.account, Epoch: 1, Revision: 600, PreviousCommitDigest: &previous, Policy: policy, Members: members, SignerDeviceID: dev("P1D1"),
		Transition: account.TrustTransitionV2{Kind: account.TransitionV2Admission, TargetDeviceIDs: []identity.DeviceID{members[len(members)-1].DeviceID}},
	}
	if len(members) != count {
		t.Fatalf("bigState built %d members", len(members))
	}
	return g.resign(state, state)
}

// v1RecordTranscript is the deleted v1 record transcript
// (Plainpost.DeviceTrustRecord.v1), kept here only to sign the case that
// proves a v2 verifier refuses it.
func v1RecordTranscript(record account.DeviceTrustRecordV2, platform string) []byte {
	var epoch, revision [8]byte
	binary.BigEndian.PutUint64(epoch[:], record.Epoch.Uint64())
	binary.BigEndian.PutUint64(revision[:], record.Revision)
	return parts([]byte("Plainpost.DeviceTrustRecord.v1"), u16(1), record.AccountID[:], epoch[:], revision[:], record.DeviceID[:], []byte(platform), record.PublicBundle.SigningKey, record.PublicBundle.AgreementKey, record.SignerDeviceID[:])
}
