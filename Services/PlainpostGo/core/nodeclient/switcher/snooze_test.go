package switcher

import (
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
)

// Snooze on a switch (decision 19; owner 2026-11-11: handed to the Node on join, pulled back on leave).

func payload(mode string) []byte {
	return []byte(`{"manual":false,"message_id":"m2","mode":"` + mode + `","sender":"Ada","subject":"Plans"}`)
}

func (h *harness) snooze(id string, in time.Duration, kind SnoozeKind) LocalSnooze {
	mode := "standard"
	if kind == DirectRemind {
		mode = "if_no_reply"
	}
	return LocalSnooze{JobID: id, Kind: kind, DueAt: h.clock.Now().Add(in).Truncate(time.Second), Payload: payload(mode)}
}

func (h *harness) nodeJobs() map[string]string {
	out := map[string]string{}
	for _, job := range h.node.ScheduledJobs() {
		out[job.ID] = job.State
	}
	return out
}

func TestTheSnoozeHandOffIsAcceptedByANodeWithTheCapability(t *testing.T) {
	h := newHarness(t)
	h.node.SetFeatures(wire.SnoozeCapability)
	h.direct("pat", userA)
	h.snoozes.set("pat", h.snooze("job-1", 24*time.Hour, DirectSnooze), h.snooze("job-2", 48*time.Hour, DirectRemind))
	if result, err := h.sw.Attach(h.ctx, testSide, "pat"); err != nil || result.Outcome != AttachMoved {
		t.Fatalf("attach %+v %v", result, err)
	}
	if jobs := h.nodeJobs(); jobs["job-1"] != "scheduled" || jobs["job-2"] != "scheduled" || len(jobs) != 2 {
		t.Fatalf("node jobs %v", jobs)
	}
	for _, job := range h.node.ScheduledJobs() {
		if job.Kind != wire.SnoozeReturnJobKind || job.Logical != nodetest.AccountA {
			t.Fatalf("job %+v", job)
		}
	}
	if len(h.snoozes.jobs("pat")) != 0 || len(h.snoozes.returned) != 0 {
		t.Fatalf("local jobs and their notifications go: %v %v", h.snoozes.jobs("pat"), h.snoozes.returned)
	}
	if _, ok := h.node.Accepted(handOffKeyPrefix + "job-1"); !ok {
		t.Fatal("idempotent by job ID")
	}
}

func TestARefusedHandOffReturnsTheMessageNow(t *testing.T) {
	h := newHarness(t)
	h.node.SetFeatures(wire.SnoozeCapability)
	h.node.RejectScheduledJobs(true)
	h.direct("pat", userA)
	h.snoozes.set("pat", h.snooze("job-1", time.Hour, DirectSnooze))
	h.sw.Attach(h.ctx, testSide, "pat")
	if strings.Join(h.snoozes.returned, ",") != "pat/job-1" || len(h.snoozes.jobs("pat")) != 0 {
		t.Fatalf("back in the Inbox with its reminder now: %v", h.snoozes.returned)
	}
}

func TestANodeWithoutTheCapabilityGetsNoSnoozeAndTheMessageReturnsNow(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.snoozes.set("pat", h.snooze("job-1", time.Hour, DirectSnooze), h.snooze("job-2", time.Hour, DirectRemind))
	h.sw.Attach(h.ctx, testSide, "pat")
	if strings.Join(h.snoozes.returned, ",") != "pat/job-1,pat/job-2" || len(h.nodeJobs()) != 0 {
		t.Fatalf("returned %v, node %v", h.snoozes.returned, h.nodeJobs())
	}
}

func TestAHandOffThatCantReachTheNodeKeepsTheLocalJobAndRetries(t *testing.T) {
	h := newHarness(t)
	h.node.SetFeatures(wire.SnoozeCapability)
	h.direct("pat", userA)
	h.snoozes.set("pat", h.snooze("job-1", time.Hour, DirectSnooze))
	h.node.FailBeforeDispatch("/v1/mutations", 1)
	h.sw.Attach(h.ctx, testSide, "pat")
	if h.kind("pat") != "node_backed" || strings.Join(h.snoozes.jobs("pat"), ",") != "job-1" || len(h.snoozes.returned) != 0 {
		t.Fatalf("kept: %v %v", h.snoozes.jobs("pat"), h.snoozes.returned)
	}
	h.sw.Pass(h.ctx)
	if h.nodeJobs()["job-1"] != "scheduled" || len(h.snoozes.jobs("pat")) != 0 {
		t.Fatalf("the next pass hands it over: %v %v", h.nodeJobs(), h.snoozes.jobs("pat"))
	}
}

// A hand-off that reached the Node but whose local removal didn't happen (a crash in between): the retry's key is
// bound to other bytes (a later issuedAt), and the Node's list settles it without a second job.
func TestARepeatedHandOffIsSettledByTheNodesList(t *testing.T) {
	h := newHarness(t)
	h.node.SetFeatures(wire.SnoozeCapability)
	h.direct("pat", userA)
	job := h.snooze("job-1", time.Hour, DirectSnooze)
	h.snoozes.set("pat", job)
	h.sw.Attach(h.ctx, testSide, "pat")
	h.snoozes.set("pat", job)
	h.clock.Advance(2 * time.Second)
	h.sw.Pass(h.ctx)
	if jobs := h.node.ScheduledJobs(); len(jobs) != 1 || len(h.snoozes.jobs("pat")) != 0 || len(h.snoozes.returned) != 0 {
		t.Fatalf("node %+v local %v returned %v", jobs, h.snoozes.jobs("pat"), h.snoozes.returned)
	}
}

// Join → leave keeps every snooze exactly once.
func TestJoinThenLeaveKeepsEverySnoozeExactlyOnce(t *testing.T) {
	h := newHarness(t)
	h.node.SetFeatures(wire.SnoozeCapability)
	h.direct("pat", userA)
	one, two := h.snooze("job-1", 24*time.Hour, DirectSnooze), h.snooze("job-2", 48*time.Hour, DirectRemind)
	h.snoozes.set("pat", one, two)
	h.sw.Attach(h.ctx, testSide, "pat")
	if len(h.snoozes.jobs("pat")) != 0 {
		t.Fatal("handed over")
	}
	h.clock.Advance(time.Hour)
	result, err := h.sw.ReleaseNode(h.ctx, nodetest.VectorNode)
	if err != nil || result.Released["pat"] != ReleaseKeptDirect {
		t.Fatalf("release %+v %v", result, err)
	}
	if got, want := strings.Join(h.snoozes.jobs("pat"), ","), pulledBackID("job-1")+","+pulledBackID("job-2"); got != want {
		t.Fatalf("pulled back: %q", got)
	}
	h.snoozes.mu.Lock()
	local := h.snoozes.local["pat"]
	h.snoozes.mu.Unlock()
	if local[0].Kind != DirectSnooze || local[1].Kind != DirectRemind || !local[0].DueAt.Equal(one.DueAt) || string(local[1].Payload) != string(two.Payload) {
		t.Fatalf("local jobs %+v", local)
	}
	if jobs := h.nodeJobs(); jobs["job-1"] != "cancelled" || jobs["job-2"] != "cancelled" {
		t.Fatalf("cancelled on the Node: %v", jobs)
	}
	if len(h.snoozes.returned) != 0 {
		t.Fatal("nothing returned early")
	}
}

// The Node unreachable mid-pull-back: no duplicate, no loss (the job stays on the Node).
func TestAPullBackTheNodeCantTakeLeavesTheJobOnTheNode(t *testing.T) {
	h := newHarness(t)
	h.node.SetFeatures(wire.SnoozeCapability)
	h.direct("pat", userA)
	h.snoozes.set("pat", h.snooze("job-1", 24*time.Hour, DirectSnooze), h.snooze("job-2", 24*time.Hour, DirectSnooze))
	h.sw.Attach(h.ctx, testSide, "pat")
	h.node.FailBeforeDispatch("/v1/mutations", 1)
	if _, err := h.sw.ReleaseNode(h.ctx, nodetest.VectorNode); err != nil {
		t.Fatal(err)
	}
	jobs := h.nodeJobs()
	local := h.snoozes.jobs("pat")
	for _, id := range []string{"job-1", "job-2"} {
		onNode := jobs[id] == "scheduled"
		here := slices_contains(local, pulledBackID(id))
		if onNode == here {
			t.Fatalf("%s: on the Node %t, here %t (node %v, local %v)", id, onNode, here, jobs, local)
		}
	}
	if h.kind("pat") != "direct" {
		t.Fatal("the release stands")
	}
}

func TestAPullBackOfADueJobReturnsItHereOnce(t *testing.T) {
	h := newHarness(t)
	h.node.SetFeatures(wire.SnoozeCapability)
	h.direct("pat", userA)
	h.snoozes.set("pat", h.snooze("job-1", time.Hour, DirectSnooze))
	h.sw.Attach(h.ctx, testSide, "pat")
	h.clock.Advance(2 * time.Hour) // due; the Node hasn't run it yet
	h.sw.ReleaseNode(h.ctx, nodetest.VectorNode)
	if strings.Join(h.snoozes.returned, ",") != "pat/"+pulledBackID("job-1") || h.nodeJobs()["job-1"] != "cancelled" || len(h.snoozes.jobs("pat")) != 0 {
		t.Fatalf("returned %v node %v local %v", h.snoozes.returned, h.nodeJobs(), h.snoozes.jobs("pat"))
	}
}

func TestWithoutLocalSnoozesNothingIsHandedOrPulled(t *testing.T) {
	h := newHarness(t)
	h.node.SetFeatures(wire.SnoozeCapability)
	h.direct("pat", userA)
	h.sw = h.newSwitcher(func(cfg *Config) { cfg.Snoozes = nil })
	h.sw.Attach(h.ctx, testSide, "pat")
	if _, err := h.sw.ReleaseNode(h.ctx, nodetest.VectorNode); err != nil || h.kind("pat") != "direct" {
		t.Fatal(err)
	}
}

func slices_contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// Join → leave → join again: the pulled-back snoozes go back to the Node scheduled, none returns early.
func TestARejoinHandsThePulledBackSnoozesOverAgain(t *testing.T) {
	h := newHarness(t)
	h.node.SetFeatures(wire.SnoozeCapability)
	h.direct("pat", userA)
	h.snoozes.set("pat", h.snooze("job-1", 24*time.Hour, DirectSnooze))
	h.sw.Attach(h.ctx, testSide, "pat")
	h.clock.Advance(time.Hour)
	if result, err := h.sw.ReleaseNode(h.ctx, nodetest.VectorNode); err != nil || result.Released["pat"] != ReleaseKeptDirect {
		t.Fatalf("release %+v %v", result, err)
	}
	h.clock.Advance(time.Hour)
	if result, err := h.sw.Attach(h.ctx, testSide, "pat"); err != nil || result.Outcome != AttachMoved {
		t.Fatalf("attach again %+v %v", result, err)
	}
	h.sw.Pass(h.ctx)
	scheduled := 0
	for _, state := range h.nodeJobs() {
		if state == "scheduled" {
			scheduled++
		}
	}
	if len(h.snoozes.returned) != 0 || len(h.snoozes.jobs("pat")) != 0 || scheduled != 1 {
		t.Fatalf("returned %v, local %v, node %v", h.snoozes.returned, h.snoozes.jobs("pat"), h.nodeJobs())
	}
}
