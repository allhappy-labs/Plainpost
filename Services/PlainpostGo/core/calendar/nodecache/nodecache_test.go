package nodecache

import (
	"testing"
	"time"
)

func TestIntentStates(t *testing.T) {
	now := time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name                 string
		intent               Intent
		followed, unadmitted bool
	}{
		{"scheduled", Intent{State: Following, NextCheck: now}, true, false},
		{"following but unscheduled", Intent{State: Following}, false, false},
		{"settled", Intent{State: Settled, Receipt: []byte(`{}`)}, false, false},
		{"unknown, never read", Intent{State: Unknown}, false, true},
		// A receipt was read before: "unknown" afterwards is a prune, never "not received".
		{"unknown after a receipt", Intent{State: Unknown, Receipt: []byte(`{}`)}, false, false},
		{"abandoned", Intent{State: Abandoned}, false, false},
	}
	for _, c := range cases {
		if got := c.intent.Followed(); got != c.followed {
			t.Errorf("%s: Followed %v", c.name, got)
		}
		if got := c.intent.Unadmitted(); got != c.unadmitted {
			t.Errorf("%s: Unadmitted %v", c.name, got)
		}
	}
}
