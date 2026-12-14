package wire

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorMutationV2 is the core's reader of Protocol/node-sync-v1/fixtures/mutation-v2.json:
// DecodeOperation takes exactly the v2 envelopes the Node does, reads their actor, and
// UnsignedOperation gives the bytes the transcript frames. The authorize cases are the
// Node's policy point; here their (valid) bytes must decode.
func TestVectorMutationV2(t *testing.T) {
	result := contracttest.Run(t, "node-sync-v1", "mutation-v2.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			Op        string `json:"op"`
			Operation string `json:"operation"`
			Principal string `json:"principal"`
		}
		var expect struct {
			Transcript      string          `json:"transcript"`
			Actor           json.RawMessage `json:"actor"`
			VariantKind     string          `json:"variantKind"`
			MutationRequest string          `json:"mutationRequest"`
			Error           string          `json:"error"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		raw := []byte(input.Operation)
		operation, err := DecodeOperation(raw)
		if input.Op == "authorize" {
			if err != nil {
				t.Fatalf("[%s] refused: %v", c.ID, err)
			}
			return
		}
		if expect.Error == "invalid" {
			if err == nil {
				t.Fatalf("[%s] took %+v", c.ID, operation)
			}
			return
		}
		if err != nil {
			t.Fatalf("[%s] refused: %v", c.ID, err)
		}
		var actor struct{ Origin, RunID, Surface string }
		if err := json.Unmarshal(expect.Actor, &actor); err != nil {
			t.Fatal(err)
		}
		if operation.Actor != (activity.OperationActor{Origin: activity.Origin(actor.Origin), RunID: actor.RunID, Surface: actor.Surface}) || operation.VariantKind != expect.VariantKind || operation.Kind != OperationKind {
			t.Fatalf("[%s] read %+v", c.ID, operation)
		}
		unsigned, err := UnsignedOperation(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := operationTranscript(unsigned); base64.RawURLEncoding.EncodeToString(got) != expect.Transcript {
			t.Fatalf("[%s] transcript %x", c.ID, got)
		}
		if expect.MutationRequest != "" && string(MutationRequestBody(raw)) != expect.MutationRequest {
			t.Fatalf("[%s] mutation request %s", c.ID, MutationRequestBody(raw))
		}
	})
	if result.Ran == 0 || result.Skipped != 0 {
		t.Fatalf("ran %d, skipped %d", result.Ran, result.Skipped)
	}
}

// operationTranscript frames unsigned as the signer does (Protocol/node-sync-v1/errors.md,
// "Signed mutation operation").
func operationTranscript(unsigned []byte) []byte {
	var out bytes.Buffer
	for _, part := range [][]byte{[]byte("Plainpost.NodeSyncOperation.v2"), {0, 1}, unsigned} {
		_ = binary.Write(&out, binary.BigEndian, uint32(len(part)))
		out.Write(part)
	}
	return out.Bytes()
}
