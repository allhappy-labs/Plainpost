package activity

import (
	"bytes"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestVectorActivity is the Go reader of Protocol/node-sync-v1/fixtures/activity-v1.json.
func TestVectorActivity(t *testing.T) {
	result := contracttest.Run(t, "node-sync-v1", "activity-v1.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			JSON string `json:"json"`
		}
		var expect struct {
			Error string `json:"error"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		entry, err := Decode([]byte(input.JSON))
		switch expect.Error {
		case "invalid":
			if err == nil {
				t.Fatalf("[%s] took %+v", c.ID, entry)
			}
		case "none":
			if err != nil {
				t.Fatalf("[%s] refused: %v", c.ID, err)
			}
			encoded, err := Encode(entry)
			if err != nil || !bytes.Equal(encoded, []byte(input.JSON)) {
				t.Fatalf("[%s] wrote %s, %v", c.ID, encoded, err)
			}
		default:
			t.Fatalf("[%s] unknown expect %q", c.ID, expect.Error)
		}
	})
	if result.Ran == 0 || result.Skipped != 0 {
		t.Fatalf("ran %d, skipped %d", result.Ran, result.Skipped)
	}
}

func TestPermits(t *testing.T) {
	for _, test := range []struct {
		kind  PrincipalKind
		actor OperationActor
		want  bool
	}{
		{SignerDevice, Human(), true},
		{SignerDevice, OperationActor{Origin: OriginAgent, RunID: "run-1"}, true},
		{SignerDevice, OperationActor{Origin: OriginRule}, true},
		{SignerDevice, OperationActor{Origin: OriginSchedule}, false},
		{SignerDevice, OperationActor{Origin: OriginAgent}, false},
		{SignerAgent, OperationActor{Origin: OriginAgent, RunID: "run-1", Surface: "mcp"}, true},
		{SignerAgent, Human(), false},
		{SignerAgent, OperationActor{Origin: OriginRule}, false},
		{0, Human(), false},
	} {
		if got := Permits(test.kind, test.actor); got != test.want {
			t.Errorf("Permits(%d, %+v) = %v", test.kind, test.actor, got)
		}
	}
}

func TestActorConstructorsTakeThePrincipalNotTheBody(t *testing.T) {
	device, _ := identity.ParseDeviceID("22222222-2222-4222-8222-222222222222")
	person := [16]byte{4}
	actor, err := AgentActor([16]byte{5}, device, person, OperationActor{Origin: OriginAgent, RunID: "run-1"})
	if err != nil || actor.Principal != PrincipalAgent || actor.GrantID != ([16]byte{5}) {
		t.Fatalf("agent actor %+v, %v", actor, err)
	}
	if _, err := AgentActor([16]byte{5}, device, person, Human()); err == nil {
		t.Fatal("a grant passed as its person")
	}
	if _, err := NodeActor(device, [16]byte{}, OriginRule, "", "rule"); err == nil {
		t.Fatal("a Node rule without its creator")
	}
	entry := Entry{Seq: 1, At: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC), Action: "mail.archive", Result: ResultApplied,
		Target: Target{Kind: "message", ID: "m1"}}
	entry.Actor, _ = DeviceActor(device, person, Human())
	if _, err := Encode(entry); err != nil {
		t.Fatal(err)
	}
	entry.At = entry.At.Add(time.Millisecond)
	if _, err := Encode(entry); err == nil {
		t.Fatal("a sub-second time encoded")
	}
}
