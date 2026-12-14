package features

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/feature-availability-v1/fixtures/availability-v1.json: Resolve. The Swift reader comes
// with CR-8 (the gate asks the core), so every case is pending on Swift only and runs here.

type availabilityInput struct {
	Feature          string   `json:"feature"`
	Source           string   `json:"source"`
	Mode             string   `json:"mode"`
	NodeCapabilities []string `json:"nodeCapabilities"`
	DeviceJobs       []string `json:"deviceJobs"`
	Membership       string   `json:"membership"`
}

type availabilityExpect struct {
	State    string  `json:"state"`
	Reason   *string `json:"reason"`
	Definite *bool   `json:"definite"`
}

func TestVectorFeatureAvailability(t *testing.T) {
	result := contracttest.Run(t, "feature-availability-v1", "availability-v1.json", func(t *testing.T, c contracttest.Case) {
		var in availabilityInput
		c.DecodeInput(t, &in)
		var want availabilityExpect
		c.DecodeExpect(t, &want)
		jobs := make([]DeviceJob, 0, len(in.DeviceJobs))
		for _, job := range in.DeviceJobs {
			jobs = append(jobs, DeviceJob(job))
		}
		got := Resolve(Feature(in.Feature), Inputs{
			Source:           SourceKind(in.Source),
			Mode:             Mode(in.Mode),
			NodeCapabilities: in.NodeCapabilities,
			DeviceJobs:       jobs,
			Membership:       Membership(in.Membership),
		})
		wantReason := ""
		if want.Reason != nil {
			wantReason = *want.Reason
		}
		wantDefinite := want.Definite != nil && *want.Definite
		if string(got.State) != want.State || string(got.Reason) != wantReason || got.Definite != wantDefinite {
			t.Fatalf("[%s] Resolve = %+v, want state %q reason %q definite %v", c.ID, got, want.State, wantReason, wantDefinite)
		}
		if (want.Definite != nil) != (got.State == Hidden) {
			t.Fatalf("[%s] definite is pinned exactly for hidden answers", c.ID)
		}
	})
	if result.Ran != 45 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 45 run and none pending on Go", result)
	}
}
