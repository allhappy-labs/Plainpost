package features

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// CaseExpect answers one Protocol/feature-availability-v1 availability-v1.json case's input through Resolve: the
// expect the case should carry, as JSON (state; reason for unavailable and hidden; definite for hidden). It is what
// core-api-v1's DebugFeatureAvailabilityVector answers, so the Swift reader of the family checks the core's policy
// through the bridge on macOS and iOS (CR-8); TestCaseExpectMatchesEveryFixture holds it to the fixture. An input
// with an unknown member, or a feature, source, mode or membership outside the family's enums, is an error.
func CaseExpect(input []byte) (json.RawMessage, error) {
	var in struct {
		Feature          string   `json:"feature"`
		Source           string   `json:"source"`
		Mode             string   `json:"mode"`
		NodeCapabilities []string `json:"nodeCapabilities"`
		DeviceJobs       []string `json:"deviceJobs"`
		Membership       string   `json:"membership"`
	}
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&in); err != nil {
		return nil, err
	}
	feature := Feature(in.Feature)
	if !feature.Known() {
		return nil, fmt.Errorf("feature-availability-v1 has no feature %q", in.Feature)
	}
	switch SourceKind(in.Source) {
	case SourceDirect, SourceUnknown:
		if in.Mode != "" {
			return nil, fmt.Errorf("a %s source has no mode", in.Source)
		}
	case SourceNodeBacked:
		if Mode(in.Mode) != ModeNode && Mode(in.Mode) != ModeFallback {
			return nil, fmt.Errorf("a nodeBacked source's mode is node or fallback, not %q", in.Mode)
		}
	default:
		return nil, fmt.Errorf("feature-availability-v1 has no source %q", in.Source)
	}
	switch Membership(in.Membership) {
	case MembershipNone, MembershipMember, MembershipUnknown:
	default:
		return nil, fmt.Errorf("feature-availability-v1 has no membership %q", in.Membership)
	}
	jobs := make([]DeviceJob, 0, len(in.DeviceJobs))
	for _, job := range in.DeviceJobs {
		jobs = append(jobs, DeviceJob(job))
	}
	got := Resolve(feature, Inputs{Source: SourceKind(in.Source), Mode: Mode(in.Mode), NodeCapabilities: in.NodeCapabilities,
		DeviceJobs: jobs, Membership: Membership(in.Membership)})
	out := map[string]any{"state": got.State}
	if got.Reason != "" {
		out["reason"] = got.Reason
	}
	if got.State == Hidden {
		out["definite"] = got.Definite
	}
	return json.Marshal(out)
}
