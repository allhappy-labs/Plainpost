package trust

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The codec's own refusals: JSON spelling, which each language reads itself
// (the Swift twin is TrustV2VectorTests.testNonCanonicalStatesAreMalformed).

func genesisV2Document(t *testing.T) []byte {
	t.Helper()
	file, err := contracttest.Load("account-v1", "trust-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range file.Cases {
		if item.ID == "state-v2-transcript-bytes" {
			var input struct {
				Op    string          `json:"op"`
				State json.RawMessage `json:"state"`
			}
			item.DecodeInput(t, &input)
			return canonicalV2(t, input.State)
		}
	}
	t.Fatal("no genesis case")
	return nil
}

func TestTrustStateV2RoundTrips(t *testing.T) {
	document := genesisV2Document(t)
	state, err := DecodeTrustStateV2(document)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := EncodeTrustStateV2(state)
	if err != nil || !bytes.Equal(encoded, document) {
		t.Fatalf("round trip differs: %v", err)
	}
}

func TestTrustStateV2RefusesNonCanonical(t *testing.T) {
	document := string(genesisV2Document(t))
	variants := []string{
		strings.Replace(document, `{"accountID"`, `{ "accountID"`, 1),
		strings.Replace(document, `"epoch":"1","kind"`, `"epoch":"1","extra":1,"kind"`, 1),
		strings.Replace(document, `"epoch":"1","kind"`, `"epoch":"1","epoch":"1","kind"`, 1),
		strings.Replace(document, `"epoch":"1","kind"`, `"Epoch":"1","kind"`, 1),
		strings.Replace(document, `"revision":"1","signature"`, `"revision":"01","signature"`, 1),
		strings.Replace(document, `"suite":"p256-v1"`, `"suite":"P256-v1"`, 1),
		strings.Replace(document, `"kind":"device"`, `"kind":"Device"`, 1),
	}
	for _, variant := range variants {
		if variant == document {
			t.Fatalf("variant did not change the document")
		}
		if _, err := DecodeTrustStateV2([]byte(variant)); ReasonOfV2(err) != ReasonMalformed || err == nil {
			t.Fatalf("variant %q: got %v, want malformed", variant[:60], err)
		}
	}
}

func TestTrustStateV2CapsDocumentLength(t *testing.T) {
	_, err := DecodeTrustStateV2(bytes.Repeat([]byte(" "), account.MaxTrustStateV2WireBytes+1))
	if ReasonOfV2(err) != ReasonCap {
		t.Fatalf("got %v, want cap", err)
	}
}

// A 512-member state with every kind, platform and role at its longest fits
// stateWireMaxBytes, and the commit row (trust-transcript.md, "Sizes").
func TestTrustStateV2LongestFitsWireCap(t *testing.T) {
	g := newGenV2(t)
	long := "abcdefghijklmnop"
	var members []account.DeviceTrustRecordV2
	for index := 0; index < account.MaxTrustMembersV2; index++ {
		record := g.record(fmt.Sprintf("L%d", index), "L", long, long, long)
		record.Revision, record.SignerDeviceID, record.Signature = 18446744073709551615, record.DeviceID, bytes.Repeat([]byte{0x7f}, 64)
		members = append(members, record)
	}
	sortRecords(members)
	digest := [32]byte{1}
	state := account.TrustStateV2{
		AccountID: g.account, Epoch: 18446744073709551615, Revision: 18446744073709551615, PreviousCommitDigest: &digest, Members: members, SignerDeviceID: members[0].DeviceID,
		Policy:     account.TrustPolicyV2{Audience: account.AudiencePersonal, NoOperatorAdmission: false},
		Signature:  bytes.Repeat([]byte{0x7f}, 64),
		Transition: account.TrustTransitionV2{Kind: strings.Repeat("a", 32), TargetDeviceIDs: memberIDs(members), EvidenceDigest: &digest},
	}
	for _, member := range members {
		state.Transition.PriorRecordDigests = append(state.Transition.PriorRecordDigests, account.PriorRecordDigest{DeviceID: member.DeviceID, RecordDigest: digest})
	}
	for index := range state.Members {
		state.Members[index].Epoch = state.Epoch
	}
	encoded, err := EncodeTrustStateV2(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("longest 512-member state: %d bytes", len(encoded))
	if len(encoded) > account.MaxTrustStateV2WireBytes {
		t.Fatalf("longest state is %d bytes", len(encoded))
	}
}

// Append holds an in-memory state to the decoder's shape rules: members out of
// order (which would break the verifier's binary search) or duplicated are
// malformed, as on the wire.
func TestTrustChainV2AppendChecksInMemoryShape(t *testing.T) {
	state, err := DecodeTrustStateV2(genesisV2Document(t))
	if err != nil {
		t.Fatal(err)
	}
	swapped := state
	swapped.Members = []account.DeviceTrustRecordV2{state.Members[1], state.Members[0]}
	duplicated := state
	duplicated.Members = []account.DeviceTrustRecordV2{state.Members[0], state.Members[0]}
	zeroPerson := state
	zeroPerson.Members = append([]account.DeviceTrustRecordV2(nil), state.Members...)
	for index := range zeroPerson.Members {
		if zeroPerson.Members[index].Kind == account.RecordKindDevice {
			zeroPerson.Members[index].PersonID = account.PersonID{}
		}
	}
	for name, variant := range map[string]account.TrustStateV2{"unsorted": swapped, "duplicate": duplicated, "zero person": zeroPerson} {
		if _, err := NewChainV2().Append(variant); ReasonOfV2(err) != ReasonMalformed || err == nil {
			t.Fatalf("%s: got %v, want malformed", name, err)
		}
	}
	if _, err := NewChainV2().Append(state); err != nil {
		t.Fatalf("the decoded genesis: %v", err)
	}
}
