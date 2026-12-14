package features

import "testing"

// What the vectors' schema can't express: an unknown feature, and a Node-backed source without a mode.

func TestUnknownFeatureIsCheckFailed(t *testing.T) {
	got := Resolve(Feature("translate"), Inputs{Source: SourceDirect, DeviceJobs: []DeviceJob{DeviceJobSendLater}})
	if got != (Answer{State: Hidden, Reason: ReasonCheckFailed}) {
		t.Fatalf("Resolve(unknown) = %+v, want hidden checkFailed, not definite", got)
	}
	if Feature("translate").Capability() != "" || Feature("translate").Known() {
		t.Fatal("an unknown feature has no capability and isn't known")
	}
}

func TestEmptySourceIsCheckFailed(t *testing.T) {
	for _, feature := range All() {
		if got := Resolve(feature, Inputs{}); got != (Answer{State: Hidden, Reason: ReasonCheckFailed}) {
			t.Fatalf("Resolve(%s, zero inputs) = %+v, want hidden checkFailed", feature, got)
		}
	}
}

func TestNodeBackedWithoutModeFollowsTheNode(t *testing.T) {
	got := Resolve(SendLater, Inputs{Source: SourceNodeBacked, NodeCapabilities: []string{"scheduled_send.v1"}})
	if got != (Answer{State: Available}) {
		t.Fatalf("Resolve = %+v, want available", got)
	}
}

func TestEveryFeatureHasACapability(t *testing.T) {
	for _, feature := range All() {
		if !feature.Known() || feature.Capability() == "" {
			t.Fatalf("%s: known %v, capability %q", feature, feature.Known(), feature.Capability())
		}
	}
}

func TestUsable(t *testing.T) {
	for state, usable := range map[State]bool{Available: true, AvailableOnDevice: true, Unavailable: false, Hidden: false} {
		if (Answer{State: state}).Usable() != usable {
			t.Fatalf("%s usable = %v", state, !usable)
		}
	}
}
