package mirror

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorBackoff is the mirror half of node-client-v1's backoff-v1 (P6-m): NodeMailMirrorBackoff's schedule
// (mirrorBackoff), the mirror loop's constants, and the loop's failure streak (mirrorLoop: one pass, the rows'
// status and the wait it asks for, with the long-poll off as the capture ran it). The router's kinds
// (directDeferral, its constants and its scenarios) are core/nodeclient/router's reader's (P6-r1).
func TestVectorBackoff(t *testing.T) {
	ran := 0
	contracttest.Run(t, "node-client-v1", "backoff-v1.json", func(t *testing.T, c contracttest.Case) {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(c.Input, &head); err != nil {
			t.Fatal(err)
		}
		switch head.Kind {
		case "mirrorBackoff":
			runMirrorBackoff(t, c)
		case "constants":
			runMirrorConstants(t, c)
		case "mirrorLoop":
			runMirrorLoop(t, c)
		case "directDeferral", "scenario":
			t.Skip("the router's (core/nodeclient/router, P6-r1)")
		default:
			t.Fatalf("unknown kind %q", head.Kind)
		}
		ran++
	})
	if ran == 0 {
		t.Fatal("no mirror backoff case ran")
	}
}

func runMirrorBackoff(t *testing.T, c contracttest.Case) {
	var input struct {
		Kind     string  `json:"kind"`
		Failures int     `json:"failures"`
		Random   float64 `json:"random"`
	}
	var expect struct {
		DelayMs int64 `json:"delayMs"`
	}
	c.DecodeInput(t, &input)
	c.DecodeExpect(t, &expect)
	backoff := DefaultBackoff()
	backoff.Random = func() float64 { return input.Random }
	if got := backoff.Delay(input.Failures).Milliseconds(); got != expect.DelayMs {
		t.Fatalf("delay %d ms, want %d", got, expect.DelayMs)
	}
}

func runMirrorConstants(t *testing.T, c contracttest.Case) {
	var expect map[string]int64
	if err := json.Unmarshal(c.Expect, &expect); err != nil {
		t.Fatal(err)
	}
	backoff := DefaultBackoff()
	got := map[string]int64{
		"mirrorBackoffBaseMs": backoff.Base.Milliseconds(), "mirrorBackoffMaximumMs": backoff.Maximum.Milliseconds(),
		"mirrorChangeWaitMs": ChangeWaitMilliseconds, "mirrorHydrationBatch": HydrationBatch, "mirrorHydrationChunk": HydrationChunk,
		"mirrorMinimumQuietPollMs": MinimumQuietPoll.Milliseconds(), "mirrorTickMs": Tick.Milliseconds(),
		"mirrorUnreachableAfterFailures": UnreachableAfterFailures,
	}
	for key, value := range got {
		want, ok := expect[key]
		if !ok {
			t.Fatalf("constants case has no %s", key)
		}
		if want != value {
			t.Fatalf("%s = %d, want %d", key, value, want)
		}
	}
}

func runMirrorLoop(t *testing.T, c contracttest.Case) {
	var input struct {
		Kind  string `json:"kind"`
		Setup struct {
			Random float64 `json:"random"`
		} `json:"setup"`
		Steps []struct {
			Op      string `json:"op"`
			Outcome string `json:"outcome"`
		} `json:"steps"`
	}
	var expect struct {
		Trace []struct {
			Outcome            string `json:"outcome"`
			ReportsUnreachable bool   `json:"reportsUnreachable"`
			StatusChanged      bool   `json:"statusChanged"`
			WaitMs             int64  `json:"waitMs"`
		} `json:"trace"`
	}
	c.DecodeInput(t, &input)
	c.DecodeExpect(t, &expect)
	h := newHarness(t, []string{"node"})
	fail := false
	statusChanged := false
	backoff := DefaultBackoff()
	backoff.Random = func() float64 { return input.Setup.Random }
	loop := NewLoop(LoopConfig{Store: h.db, Clock: h.clock, Backoff: backoff, NoLongPoll: true,
		Sessions: func(context.Context) (string, nodeclient.Session, error) {
			if fail {
				return "", nil, errors.New("no session: the Node is unreachable")
			}
			return h.nodeID, h.session, nil
		},
		StatusChanged: func(bool) { statusChanged = true }})
	for index, step := range input.Steps {
		if step.Op != "pass" {
			t.Fatalf("step %d: unknown op %q", index, step.Op)
		}
		switch step.Outcome {
		case "fail":
			fail = true
		case "ok":
			fail = false
		default:
			t.Fatalf("step %d: outcome %q", index, step.Outcome)
		}
		statusChanged = false
		outcome := loop.cycle(context.Background(), false)
		wait := loop.settle(outcome)
		want := expect.Trace[index]
		reports := loop.ReportsUnreachable()
		if string(outcome) != want.Outcome || reports == nil || *reports != want.ReportsUnreachable ||
			statusChanged != want.StatusChanged || wait.delay/time.Millisecond != time.Duration(want.WaitMs) {
			t.Fatalf("step %d: outcome %s reports %v changed %v wait %v; want %+v", index, outcome, reports, statusChanged, wait.delay, want)
		}
	}
}
