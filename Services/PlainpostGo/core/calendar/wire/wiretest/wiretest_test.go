package wiretest

import "testing"

func TestExpandAppliesOrderedExpansionsWithHexUnits(t *testing.T) {
	got := Expand(t, Case{Wire: `["A","B"]`, Expand: []Expansion{
		{Token: "A", Unit: "x{i}", Count: 2, Separator: ","},
		{Token: "B", UnitHex: "c3a9", Count: 3},
	}})
	if string(got) != `["x00000,x00001","ééé"]` {
		t.Fatalf("expanded = %q", got)
	}
}

func TestEveryNamedFamilyHasACodecTarget(t *testing.T) {
	for _, name := range []string{"receipt", "capabilities", "connectionsRequest", "connectionsResult", "connectionRequest",
		"caldavConnectionRequest", "disconnectRequest", "connectionResult", "eventRequest", "eventResult", "windowRequest",
		"windowResult", "commandRequest", "createCommandRequest", "commandResult", "operationReadRequest",
		"operationReadResult", "invitationReadRequest", "invitationReadResult", "receiptRequest", "receiptResult",
		"invitationRequest", "invitationResult"} {
		if _, value := Target(name); value == nil {
			t.Errorf("%s has no target", name)
		}
	}
	if _, value := Target("unknown"); value != nil {
		t.Fatal("unknown family has a target")
	}
}
