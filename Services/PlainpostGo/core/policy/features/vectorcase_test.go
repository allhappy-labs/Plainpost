package features

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// CaseExpect is what the Swift reader checks through the bridge: it must answer every case's expect exactly.
func TestCaseExpectMatchesEveryFixture(t *testing.T) {
	result := contracttest.Run(t, "feature-availability-v1", "availability-v1.json", func(t *testing.T, c contracttest.Case) {
		var input json.RawMessage
		c.DecodeInput(t, &input)
		var want any
		c.DecodeExpect(t, &want)
		raw, err := CaseExpect(input)
		if err != nil {
			t.Fatalf("[%s] CaseExpect: %v", c.ID, err)
		}
		var got any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("[%s] CaseExpect = %s, want %v", c.ID, raw, want)
		}
	})
	if result.Ran != 45 {
		t.Fatalf("result = %+v, want 45 run", result)
	}
}

func TestCaseExpectRefusesWhatTheFamilyDoesNotHave(t *testing.T) {
	for _, input := range []string{
		`{"feature":"autopilot","source":"direct","nodeCapabilities":null,"deviceJobs":[],"membership":"none"}`,
		`{"feature":"snooze","source":"cloud","nodeCapabilities":null,"deviceJobs":[],"membership":"none"}`,
		`{"feature":"snooze","source":"nodeBacked","mode":"away","nodeCapabilities":null,"deviceJobs":[],"membership":"none"}`,
		`{"feature":"snooze","source":"direct","mode":"node","nodeCapabilities":null,"deviceJobs":[],"membership":"none"}`,
		`{"feature":"snooze","source":"direct","nodeCapabilities":null,"deviceJobs":[],"membership":"maybe"}`,
		`{"feature":"snooze","source":"direct","nodeCapabilities":null,"deviceJobs":[],"membership":"none","extra":1}`,
	} {
		if _, err := CaseExpect([]byte(input)); err == nil {
			t.Errorf("CaseExpect(%s) = nil error, want a refusal", input)
		}
	}
}
