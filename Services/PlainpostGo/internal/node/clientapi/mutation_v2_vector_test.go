package clientapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/authz"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type mutationV2Input struct {
	Op        string `json:"op"`
	Operation string `json:"operation"`
	Principal string `json:"principal"`
}

type mutationV2Expect struct {
	Transcript      string          `json:"transcript"`
	Actor           json.RawMessage `json:"actor"`
	VariantKind     string          `json:"variantKind"`
	MutationRequest string          `json:"mutationRequest"`
	Error           string          `json:"error"`
}

// TestVectorMutationV2 is the Node's reader of Protocol/node-sync-v1/fixtures/mutation-v2.json:
// the v2 codec, its transcript, and the policy point's actor check.
func TestVectorMutationV2(t *testing.T) {
	result := contracttest.Run(t, "node-sync-v1", "mutation-v2.json", func(t *testing.T, c contracttest.Case) {
		var input mutationV2Input
		var expect mutationV2Expect
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		raw := []byte(input.Operation)
		operation, err := DecodeOperationV2(raw)
		switch input.Op {
		case "decode":
			if expect.Error == "invalid" {
				if err == nil {
					t.Fatalf("[%s] took %+v", c.ID, operation.Unsigned)
				}
				return
			}
			if err != nil {
				t.Fatalf("[%s] refused: %v", c.ID, err)
			}
			if encoded, err := EncodeOperationV2(operation); err != nil || !bytes.Equal(encoded, raw) {
				t.Fatalf("[%s] re-encoded %s, %v", c.ID, encoded, err)
			}
			transcript, err := OperationTranscriptV2(operation.Unsigned)
			if err != nil || !bytes.Equal(transcript, vectorBase64URL(t, expect.Transcript)) {
				t.Fatalf("[%s] transcript %x, %v", c.ID, transcript, err)
			}
			var actor struct {
				Origin  string `json:"origin"`
				RunID   string `json:"runID"`
				Surface string `json:"surface"`
			}
			if err := json.Unmarshal(expect.Actor, &actor); err != nil {
				t.Fatal(err)
			}
			if got := operation.Unsigned.Actor; string(got.Origin) != actor.Origin || got.RunID != actor.RunID || got.Surface != actor.Surface {
				t.Fatalf("[%s] actor %+v", c.ID, got)
			}
			if operation.Unsigned.Variant.Kind != expect.VariantKind {
				t.Fatalf("[%s] variant %q", c.ID, operation.Unsigned.Variant.Kind)
			}
			if expect.MutationRequest != "" {
				if got := mustCanonicalMutationRequest(t, raw); string(got) != expect.MutationRequest {
					t.Fatalf("[%s] mutation request %s", c.ID, got)
				}
			}
		case "authorize":
			if err != nil {
				t.Fatalf("[%s] refused: %v", c.ID, err)
			}
			principal := authz.Principal{Kind: authz.KindDevice, DeviceID: mustDeviceID(t, operation.Unsigned.ClientID), PersonID: [16]byte{4}}
			if input.Principal == "agent" {
				principal.Kind, principal.GrantID = authz.KindAgent, [16]byte{5}
			}
			actor, err := authorizeOperationActor(principal, operation.Unsigned.Actor)
			switch expect.Error {
			case "none":
				if err != nil {
					t.Fatalf("[%s] refused: %v", c.ID, err)
				}
				if actor.PrincipalID != principal.DeviceID || actor.PersonID != principal.PersonID || actor.GrantID != principal.GrantID {
					t.Fatalf("[%s] actor %+v is not the verified principal's", c.ID, actor)
				}
			case "unauthorized":
				if !errors.Is(err, mutation.ErrUnauthorized) {
					t.Fatalf("[%s] answered %+v, %v", c.ID, actor, err)
				}
			default:
				t.Fatalf("[%s] unknown expect %q", c.ID, expect.Error)
			}
		default:
			t.Fatalf("[%s] unknown op %q", c.ID, input.Op)
		}
	})
	if result.Ran == 0 || result.Skipped != 0 {
		t.Fatalf("ran %d, skipped %d", result.Ran, result.Skipped)
	}
}

func mustDeviceID(t *testing.T, value string) identity.DeviceID {
	t.Helper()
	id, err := identity.ParseDeviceID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestOperationActivityNamesEveryObject pins what the log records per variant.
func TestOperationActivityNamesEveryObject(t *testing.T) {
	read := false
	for _, test := range []struct {
		variant OperationVariant
		actions []string
	}{
		{OperationVariant{Kind: "set_read", MessageIDs: []string{"a", "b"}, Read: &read}, []string{"mail.mark_unread", "mail.mark_unread"}},
		{OperationVariant{Kind: "set_labels", MessageIDs: []string{"a"}, AddLabelIDs: []string{"x"}, RemoveLabelIDs: []string{"y"}}, []string{"mail.label_add", "mail.label_remove"}},
		{OperationVariant{Kind: "save_draft", DraftID: "d", ExpectedRevision: "0"}, []string{"draft.create"}},
		{OperationVariant{Kind: "send", DraftID: "d", ExpectedRevision: "2"}, []string{"draft.send"}},
		{OperationVariant{Kind: "cancel_scheduled_job", JobID: "j"}, []string{"job.cancel"}},
	} {
		items, err := operationActivity(UnsignedOperation{Variant: test.variant})
		if err != nil || len(items) != len(test.actions) {
			t.Fatalf("%s: %+v, %v", test.variant.Kind, items, err)
		}
		for index, item := range items {
			if item.Action != test.actions[index] || item.Target.ID == "" {
				t.Fatalf("%s: item %d = %+v", test.variant.Kind, index, item)
			}
		}
	}
	if _, err := operationActivity(UnsignedOperation{Variant: OperationVariant{Kind: "unknown"}}); err == nil {
		t.Fatal("an unknown variant planned")
	}
	_ = activity.Human()
}
