package clientapi

import "testing"

func TestDraftStateAcceptsTheReportedSendScheduledState(t *testing.T) {
	state := DraftState{DraftID: "drf_a", Revision: "4", State: "send_scheduled"}
	if err := state.validate(); err != nil {
		t.Fatalf("send_scheduled must be a valid reported draft state: %v", err)
	}
	encoded, err := EncodeDraftStateV1(state)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeDraftStateV1(encoded)
	if err != nil || decoded != state {
		t.Fatalf("round trip = %#v, %v", decoded, err)
	}
}
