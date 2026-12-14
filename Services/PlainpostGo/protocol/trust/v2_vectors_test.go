package trust

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// canonicalV2 is a vector's state object as its wire: json.Marshal of a
// generic value sorts the keys and adds no whitespace.
func canonicalV2(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// documentV2 is a vector's state document: a JSON string is its exact bytes,
// fed to the decoder unchanged; an object is its canonical wire.
func documentV2(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var exact string
	if json.Unmarshal(raw, &exact) == nil {
		return []byte(exact)
	}
	return canonicalV2(t, raw)
}

func TestVectorTrustV2(t *testing.T) {
	result := contracttest.Run(t, "account-v1", "trust-v2.json", func(t *testing.T, c contracttest.Case) {
		var op struct {
			Op string `json:"op"`
		}
		if err := json.Unmarshal(c.Input, &op); err != nil {
			t.Fatal(err)
		}
		var actual any
		switch op.Op {
		case "record-transcript":
			var input struct {
				Op     string          `json:"op"`
				Record json.RawMessage `json:"record"`
			}
			c.DecodeInput(t, &input)
			var wire recordV2Wire
			if err := json.Unmarshal(canonicalV2(t, input.Record), &wire); err != nil {
				t.Fatal(err)
			}
			record, ok := wire.record()
			if !ok {
				t.Fatal("record does not decode")
			}
			digest := account.TrustRecordV2Digest(record)
			actual = transcriptExpectV2{Transcript: hex.EncodeToString(account.TrustRecordV2Transcript(record)), Digest: hex.EncodeToString(digest[:])}
		case "state-transcript":
			var input struct {
				Op    string          `json:"op"`
				State json.RawMessage `json:"state"`
			}
			c.DecodeInput(t, &input)
			state, err := DecodeTrustStateV2(canonicalV2(t, input.State))
			if err != nil {
				t.Fatal(err)
			}
			digest := account.TrustCommitV2Digest(state)
			actual = transcriptExpectV2{Transcript: hex.EncodeToString(account.TrustStateV2Transcript(state)), Digest: hex.EncodeToString(digest[:])}
		case "checkpoint-wire":
			var input struct {
				Op         string          `json:"op"`
				Checkpoint json.RawMessage `json:"checkpoint"`
			}
			c.DecodeInput(t, &input)
			checkpoint, err := DecodeTrustCheckpointV2(canonicalV2(t, input.Checkpoint))
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := EncodeTrustCheckpointV2(checkpoint)
			if err != nil {
				t.Fatal(err)
			}
			actual = map[string]string{"wire": string(encoded)}
		case "verify":
			actual = runVerifyV2(t, c.Input)
		case "node-append":
			actual = runNodeAppendV2(t, c)
		default:
			t.Fatalf("unknown op %q", op.Op)
		}
		got, err := json.Marshal(actual)
		if err != nil {
			t.Fatal(err)
		}
		var gotValue, wantValue any
		if err := json.Unmarshal(got, &gotValue); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(c.Expect, &wantValue); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotValue, wantValue) {
			t.Fatalf("got  %s\nwant %s", got, c.Expect)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no trust-v2 case ran")
	}
}

func runVerifyV2(t *testing.T, raw json.RawMessage) any {
	var input struct {
		Op     string            `json:"op"`
		From   json.RawMessage   `json:"from"`
		States []json.RawMessage `json:"states"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	var chain *ChainV2
	var genesis string
	if json.Unmarshal(input.From, &genesis) == nil {
		if genesis != "genesis" {
			t.Fatalf("from %q", genesis)
		}
		chain = NewChainV2()
	} else {
		var from struct {
			Checkpoint json.RawMessage `json:"checkpoint"`
			Head       json.RawMessage `json:"head"`
		}
		if err := json.Unmarshal(input.From, &from); err != nil {
			t.Fatal(err)
		}
		checkpoint, err := DecodeTrustCheckpointV2(canonicalV2(t, from.Checkpoint))
		if err != nil {
			t.Fatal(err)
		}
		head, err := DecodeTrustStateV2(canonicalV2(t, from.Head))
		if err != nil {
			t.Fatal(err)
		}
		if chain, err = ResumeChainV2(checkpoint, head); err != nil {
			return rejectedV2{Result: "rejected", Index: -1, Reason: string(ReasonOfV2(err))}
		}
	}
	acts := []string{}
	notices := []noticeV2Entry{}
	for index, document := range input.States {
		state, err := DecodeTrustStateV2(documentV2(t, document))
		if err == nil {
			var verified VerifiedStateV2
			if verified, err = chain.Append(state); err == nil {
				acts = append(acts, string(verified.Act))
				for _, notice := range verified.Notices {
					notices = append(notices, noticeV2Entry{Act: string(notice.Act), CommitDigest: b64(notice.CommitDigest[:]), DeviceID: notice.DeviceID.String(), Kind: notice.Kind,
						PersonID: identity.DeviceID(notice.PersonID).String(), Platform: notice.Platform, Revision: formatUInt64(notice.Revision), SignerDeviceID: notice.SignerDeviceID.String()})
				}
				continue
			}
		}
		return rejectedV2{Result: "rejected", Index: index, Reason: string(ReasonOfV2(err))}
	}
	head, digest, _ := chain.Head()
	result := acceptedV2{Result: "accepted", Head: headV2{CommitDigest: b64(digest[:]), Epoch: formatUInt64(head.Epoch.Uint64()), Revision: formatUInt64(head.Revision)}, Acts: acts, Notices: notices}
	for _, member := range head.Members {
		result.Members = append(result.Members, memberV2Entry{Authority: AuthorityV2(member), DeviceID: member.DeviceID.String()})
	}
	return result
}

// runNodeAppendV2 applies the Sync Node's rule (ValidateNodeSuccessorV2) to
// one history entry, given as its exact bytes, on the case's head. A case
// pins a refusal: update-required, or the chain's rejection at index 0.
func runNodeAppendV2(t *testing.T, c contracttest.Case) any {
	t.Helper()
	var input struct {
		Op    string          `json:"op"`
		Head  json.RawMessage `json:"head"`
		Entry string          `json:"entry"`
	}
	c.DecodeInput(t, &input)
	head, err := DecodeTrustStateV2(canonicalV2(t, input.Head))
	if err != nil {
		t.Fatal(err)
	}
	entry, err := DecodeHistoryEntryV2([]byte(input.Entry))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ValidateNodeSuccessorV2(NodeValidationV2{Head: head, RecoveryUse: entry.State.Transition.Kind == account.TransitionV2Recovery}, entry)
	switch {
	case err == nil:
		t.Fatal("node-append accepted the entry; its cases pin refusals")
	case errors.Is(err, ErrSuiteUnknown):
		return map[string]string{"result": "update-required"}
	}
	var rejection *RejectionV2
	if !errors.As(err, &rejection) {
		t.Fatalf("node-append refusal %v is no chain rejection", err)
	}
	return rejectedV2{Result: "rejected", Index: 0, Reason: string(rejection.Reason)}
}
