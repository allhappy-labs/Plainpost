package switcher

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
)

// Direct Send Later and follow-ups on a switch (core-account-registry design §3.1, CR-11): handed to the Node on
// join (the draft saved first, then a scheduled_send or follow_up under the job's ID), failed or kept when the Node
// won't take them, retried when it can't be reached, and pulled back on leave.

type fakeDeviceJobs struct {
	mu       sync.Mutex
	local    map[string][]DeviceJob
	save     NodeDraftSave
	saves    int
	handed   []string
	refused  []string
	adopted  []AdoptedDeviceJob
	removed  []string
	adoptErr error
}

func newFakeDeviceJobs() *fakeDeviceJobs {
	return &fakeDeviceJobs{local: map[string][]DeviceJob{}, save: NodeDraftSave{Saved: true, Digest: "dGVzdA", Revision: "7"}}
}

func (f *fakeDeviceJobs) set(account string, jobs ...DeviceJob) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.local[account] = jobs
}

func (f *fakeDeviceJobs) ids(account string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, job := range f.local[account] {
		out = append(out, job.JobID)
	}
	return out
}

func (f *fakeDeviceJobs) drop(account, jobID string) {
	f.local[account] = slices.DeleteFunc(f.local[account], func(j DeviceJob) bool { return j.JobID == jobID })
	// A follow-up waits on its send only while the send is here.
	for i, job := range f.local[account] {
		if job.Kind == DirectFollowUp && !slices.ContainsFunc(f.local[account], func(s DeviceJob) bool {
			return s.Kind == DirectSendLater && s.DraftID == job.DraftID
		}) {
			f.local[account][i].HeldLocally = false
		}
	}
}

func (f *fakeDeviceJobs) Pending(_ context.Context, account string) ([]DeviceJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.local[account]), nil
}

func (f *fakeDeviceJobs) SaveForNode(context.Context, string, DeviceJob) (NodeDraftSave, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saves++
	return f.save, nil
}

func (f *fakeDeviceJobs) HandedOff(_ context.Context, account, jobID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handed = append(f.handed, jobID)
	f.drop(account, jobID)
	return nil
}

func (f *fakeDeviceJobs) NotHandedOff(_ context.Context, account, jobID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refused = append(f.refused, jobID)
	for _, job := range f.local[account] {
		if job.JobID == jobID && job.Kind == DirectSendLater {
			f.drop(account, jobID)
			break
		}
	}
	return nil
}

func (f *fakeDeviceJobs) Adopt(_ context.Context, account string, job AdoptedDeviceJob) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.adoptErr != nil {
		return f.adoptErr
	}
	f.adopted = append(f.adopted, job)
	f.local[account] = append(f.local[account], DeviceJob{JobID: job.JobID, Kind: job.Kind, DueAt: job.DueAt, DraftID: job.DraftID})
	return nil
}

func (f *fakeDeviceJobs) Remove(_ context.Context, account, jobID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, jobID)
	f.drop(account, jobID)
	return nil
}

func (h *harness) withDeviceJobs() *fakeDeviceJobs {
	jobs := newFakeDeviceJobs()
	h.sw = h.newSwitcher(func(cfg *Config) { cfg.DeviceJobs = jobs })
	return jobs
}

func (h *harness) sendLaterJob(id string, in time.Duration) DeviceJob {
	return DeviceJob{JobID: id, Kind: DirectSendLater, DueAt: h.clock.Now().Add(in).Truncate(time.Second), DraftID: "drf-" + id,
		To: []string{"ada@example.test"}, Subject: "Plans"}
}

func (h *harness) followUpJob(id, draftID string, in time.Duration, held, sent bool) DeviceJob {
	return DeviceJob{JobID: id, Kind: DirectFollowUp, DueAt: h.clock.Now().Add(in).Truncate(time.Second), DraftID: draftID,
		To: []string{"ada@example.test"}, Subject: "Plans", Alerts: true, HeldLocally: held, Sent: sent}
}

// keptHere says whether account's job is in the kept list (a Node that won't take it; its hand-offs stop).
func (h *harness) keptHere(account, jobID string) bool {
	for entry := range h.sw.keptJobs(h.ctx) {
		if len(entry) > len(account+"/"+jobID) && entry[len(entry)-len(account+"/"+jobID):] == account+"/"+jobID {
			return true
		}
	}
	return false
}

func (h *harness) nodeJob(id string) (kind, state string, payload map[string]any) {
	h.t.Helper()
	for _, job := range h.node.ScheduledJobs() {
		if job.ID != id {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(job.Payload)
		if err != nil {
			h.t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			h.t.Fatal(err)
		}
		return job.Kind, job.State, payload
	}
	return "", "", nil
}

func TestASendLaterAndItsFollowUpAreHandedToTheNodeOnJoin(t *testing.T) {
	h := newHarness(t)
	jobs := h.withDeviceJobs()
	h.direct("pat", userA)
	send := h.sendLaterJob("sl-1", 3*time.Hour)
	jobs.set("pat", send, h.followUpJob("fu-1", send.DraftID, 72*time.Hour, true, false))
	if result, err := h.sw.Attach(h.ctx, testSide, "pat"); err != nil || result.Outcome != AttachMoved {
		t.Fatalf("attach %+v %v", result, err)
	}
	kind, state, payload := h.nodeJob("sl-1")
	if kind != scheduledSendJobKind || state != "scheduled" || payload["draft_id"] != send.DraftID || payload["draft_digest"] != "dGVzdA" ||
		payload["draft_revision"] != "7" || payload["subject"] != "Plans" {
		t.Fatalf("node scheduled_send %s %s %v", kind, state, payload)
	}
	kind, state, payload = h.nodeJob("fu-1")
	if kind != followUpJobKind || state != "scheduled" || payload["follow_up_id"] != "fu-1" || payload["draft_id"] != send.DraftID ||
		payload["sent"] != false || payload["alerts"] != true {
		t.Fatalf("node follow_up %s %s %v", kind, state, payload)
	}
	if len(jobs.ids("pat")) != 0 || !slices.Equal(jobs.handed, []string{"sl-1", "fu-1"}) || jobs.saves != 1 {
		t.Fatalf("local %v handed %v saves %d", jobs.ids("pat"), jobs.handed, jobs.saves)
	}
	if _, ok := h.node.Accepted(sendLaterHandOffKeyPrefix + "sl-1"); !ok {
		t.Fatal("the send is idempotent by its job ID")
	}
}

// A follow-up of a message this device already sent stays here: the Node has no draft of it.
func TestAFollowUpOfASentMessageStaysOnTheDevice(t *testing.T) {
	h := newHarness(t)
	jobs := h.withDeviceJobs()
	h.direct("pat", userA)
	jobs.set("pat", h.followUpJob("fu-sent", "drf-sent", 48*time.Hour, false, true))
	h.sw.Attach(h.ctx, testSide, "pat")
	h.sw.Pass(h.ctx)
	if kind, _, _ := h.nodeJob("fu-sent"); kind != "" || !slices.Equal(jobs.ids("pat"), []string{"fu-sent"}) {
		t.Fatalf("node %q, local %v", kind, jobs.ids("pat"))
	}
}

// #96: a follow-up that came due and waits in Follow-ups here ends at the switch (the account's Follow-ups are the
// Node's from then on); nothing goes to the Node.
func TestAParkedFollowUpEndsAtTheSwitch(t *testing.T) {
	h := newHarness(t)
	jobs := h.withDeviceJobs()
	h.direct("pat", userA)
	parked := h.followUpJob("fu-parked", "drf-sent", -time.Hour, false, true)
	parked.Parked = true
	jobs.set("pat", parked)
	h.sw.Attach(h.ctx, testSide, "pat")
	h.sw.Pass(h.ctx)
	if kind, _, _ := h.nodeJob("fu-parked"); kind != "" || len(jobs.ids("pat")) != 0 || !slices.Equal(jobs.handed, []string{"fu-parked"}) {
		t.Fatalf("node %q, local %v, handed %v", kind, jobs.ids("pat"), jobs.handed)
	}
}

// A Node that refuses the schedule (a cap) or the draft: the Send Later fails here (not sent, the draft kept, the
// user told) and its follow-up stays here, its hand-offs stopped.
func TestARefusedSendLaterHandOffFailsTheLocalJob(t *testing.T) {
	h := newHarness(t)
	jobs := h.withDeviceJobs()
	h.node.RejectScheduledJobs(true)
	h.direct("pat", userA)
	send := h.sendLaterJob("sl-r", 3*time.Hour)
	jobs.set("pat", send, h.followUpJob("fu-r", send.DraftID, 72*time.Hour, true, false))
	h.sw.Attach(h.ctx, testSide, "pat")
	if !slices.Equal(jobs.refused, []string{"sl-r"}) || !slices.Equal(jobs.ids("pat"), []string{"fu-r"}) {
		t.Fatalf("refused %v local %v", jobs.refused, jobs.ids("pat"))
	}
	// The next pass offers the follow-up (its send is gone from here); the Node refuses it, so it stays here and
	// isn't offered again.
	h.sw.Pass(h.ctx)
	if !slices.Equal(jobs.ids("pat"), []string{"fu-r"}) || !h.keptHere("pat", "fu-r") {
		t.Fatalf("local %v, kept %v", jobs.ids("pat"), h.sw.keptJobs(h.ctx))
	}
	h.sw.Pass(h.ctx)
	if !slices.Equal(jobs.ids("pat"), []string{"fu-r"}) || len(h.node.ScheduledJobs()) != 0 {
		t.Fatalf("local %v, node %v", jobs.ids("pat"), h.node.ScheduledJobs())
	}

	h2 := newHarness(t)
	jobs2 := h2.withDeviceJobs()
	jobs2.save = NodeDraftSave{Refused: true, Message: "too large"}
	h2.direct("pat", userA)
	jobs2.set("pat", h2.sendLaterJob("sl-big", time.Hour))
	h2.sw.Attach(h2.ctx, testSide, "pat")
	if !slices.Equal(jobs2.refused, []string{"sl-big"}) || len(h2.node.ScheduledJobs()) != 0 {
		t.Fatalf("a draft the Node refused: refused %v, node %v", jobs2.refused, h2.node.ScheduledJobs())
	}
}

// The Node unreachable, or the draft not filed yet: the job stays and the next pass hands it over.
func TestASendLaterHandOffThatCantReachTheNodeRetries(t *testing.T) {
	h := newHarness(t)
	jobs := h.withDeviceJobs()
	h.direct("pat", userA)
	jobs.save = NodeDraftSave{} // not filed yet
	jobs.set("pat", h.sendLaterJob("sl-wait", 3*time.Hour))
	h.sw.Attach(h.ctx, testSide, "pat")
	if h.kind("pat") != "node_backed" || !slices.Equal(jobs.ids("pat"), []string{"sl-wait"}) || len(h.node.ScheduledJobs()) != 0 {
		t.Fatalf("local %v node %v", jobs.ids("pat"), h.node.ScheduledJobs())
	}
	jobs.save = NodeDraftSave{Saved: true, Revision: "3"}
	h.node.FailBeforeDispatch("/v1/mutations", 1)
	h.sw.Pass(h.ctx)
	if !slices.Equal(jobs.ids("pat"), []string{"sl-wait"}) {
		t.Fatalf("an unreachable Node: local %v", jobs.ids("pat"))
	}
	h.sw.Pass(h.ctx)
	if _, state, _ := h.nodeJob("sl-wait"); state != "scheduled" || len(jobs.ids("pat")) != 0 || len(jobs.refused) != 0 {
		t.Fatalf("node %q local %v refused %v", state, jobs.ids("pat"), jobs.refused)
	}
}

// A hand-off that reached the Node but whose local end didn't happen: the retry's key is bound, the Node's list
// settles it, and nothing is scheduled twice.
func TestARepeatedSendLaterHandOffIsSettledByTheNodesList(t *testing.T) {
	h := newHarness(t)
	jobs := h.withDeviceJobs()
	h.direct("pat", userA)
	send := h.sendLaterJob("sl-rep", 3*time.Hour)
	jobs.set("pat", send)
	h.sw.Attach(h.ctx, testSide, "pat")
	jobs.set("pat", send)
	jobs.save = NodeDraftSave{Saved: true, Revision: "9"} // a later save: other bytes under the same key
	h.clock.Advance(2 * time.Second)
	h.sw.Pass(h.ctx)
	if len(h.node.ScheduledJobs()) != 1 || len(jobs.ids("pat")) != 0 || len(jobs.refused) != 0 {
		t.Fatalf("node %+v local %v refused %v", h.node.ScheduledJobs(), jobs.ids("pat"), jobs.refused)
	}
}

// A Send Later already due at the join stays for this device's runner (whose fence fails it, the draft kept).
func TestADueSendLaterIsNotHandedOff(t *testing.T) {
	h := newHarness(t)
	jobs := h.withDeviceJobs()
	h.direct("pat", userA)
	jobs.set("pat", h.sendLaterJob("sl-due", -time.Minute))
	h.sw.Attach(h.ctx, testSide, "pat")
	if len(h.node.ScheduledJobs()) != 0 || jobs.saves != 0 || !slices.Equal(jobs.ids("pat"), []string{"sl-due"}) {
		t.Fatalf("node %v saves %d local %v", h.node.ScheduledJobs(), jobs.saves, jobs.ids("pat"))
	}
}

// Join → leave: the Node's Send Later and follow-up come back here once each, the send fenced on the release's
// generation, and are cancelled on the Node.
func TestJoinThenLeavePullsTheSendLaterAndFollowUpBack(t *testing.T) {
	h := newHarness(t)
	jobs := h.withDeviceJobs()
	h.direct("pat", userA)
	send := h.sendLaterJob("sl-b", 3*time.Hour)
	jobs.set("pat", send, h.followUpJob("fu-b", send.DraftID, 72*time.Hour, true, false))
	h.sw.Attach(h.ctx, testSide, "pat")
	source, _ := h.source("pat")
	h.clock.Advance(time.Hour)
	if result, err := h.sw.ReleaseNode(h.ctx, nodetest.VectorNode); err != nil || result.Released["pat"] != ReleaseKeptDirect {
		t.Fatalf("release %+v %v", result, err)
	}
	if len(jobs.adopted) != 2 {
		t.Fatalf("adopted %+v", jobs.adopted)
	}
	byKind := map[DeviceJobKind]AdoptedDeviceJob{}
	for _, adopted := range jobs.adopted {
		byKind[adopted.Kind] = adopted
	}
	sl, fu := byKind[DirectSendLater], byKind[DirectFollowUp]
	if sl.JobID != pulledBackDeviceJobID("sl-b") || sl.DraftID != send.DraftID || !sl.DueAt.Equal(send.DueAt) ||
		sl.ExpectedSourceGeneration != source.Generation+1 {
		t.Fatalf("pulled-back send %+v (source generation %d)", sl, source.Generation)
	}
	if fu.JobID != pulledBackDeviceJobID("fu-b") || fu.DraftID != send.DraftID || !fu.Alerts {
		t.Fatalf("pulled-back follow-up %+v", fu)
	}
	if after, _ := h.source("pat"); after.Generation != sl.ExpectedSourceGeneration {
		t.Fatalf("the release's generation %d, the send's fence %d", after.Generation, sl.ExpectedSourceGeneration)
	}
	for _, id := range []string{"sl-b", "fu-b"} {
		if _, state, _ := h.nodeJob(id); state != "cancelled" {
			t.Fatalf("%s on the Node: %q", id, state)
		}
	}
}

// A Send Later whose draft this device doesn't hold stays on the Node; a cancel that never reached the Node
// removes the adoption (the job stays there): no duplicate send.
func TestAPullBackThatCantTakeTheSendLaterLeavesItOnTheNode(t *testing.T) {
	h := newHarness(t)
	jobs := h.withDeviceJobs()
	h.direct("pat", userA)
	jobs.set("pat", h.sendLaterJob("sl-x", 3*time.Hour))
	h.sw.Attach(h.ctx, testSide, "pat")
	jobs.adoptErr = errors.New("its draft isn't here")
	h.sw.ReleaseNode(h.ctx, nodetest.VectorNode)
	if _, state, _ := h.nodeJob("sl-x"); state != "scheduled" || len(jobs.adopted) != 0 {
		t.Fatalf("node %q adopted %v", state, jobs.adopted)
	}

	h2 := newHarness(t)
	jobs2 := h2.withDeviceJobs()
	h2.direct("pat", userA)
	jobs2.set("pat", h2.sendLaterJob("sl-y", 3*time.Hour))
	h2.sw.Attach(h2.ctx, testSide, "pat")
	h2.node.FailBeforeDispatch("/v1/mutations", 1)
	h2.sw.ReleaseNode(h2.ctx, nodetest.VectorNode)
	if _, state, _ := h2.nodeJob("sl-y"); state != "scheduled" || !slices.Equal(jobs2.removed, []string{pulledBackDeviceJobID("sl-y")}) ||
		len(jobs2.ids("pat")) != 0 {
		t.Fatalf("node %q removed %v local %v", state, jobs2.removed, jobs2.ids("pat"))
	}
}

// Without the port (a platform that declared no device jobs) a switch hands and pulls nothing of the kind.
func TestWithoutDeviceJobsNothingIsHandedOrPulled(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.sw.Attach(h.ctx, testSide, "pat")
	if _, err := h.sw.ReleaseNode(h.ctx, nodetest.VectorNode); err != nil || h.kind("pat") != "direct" || len(h.node.ScheduledJobs()) != 0 {
		t.Fatalf("release %v, node %v", err, h.node.ScheduledJobs())
	}
}

// SendLaterHold (the runner asks it when the source fence stopped a due Send Later): the Node's copy under the job's
// ID is held, however the local end went; no copy is absent; a direct account holds nothing; a Node that can't be
// read is unknown.
func TestSendLaterHoldReadsTheNodesCopy(t *testing.T) {
	h := newHarness(t)
	jobs := h.withDeviceJobs()
	h.direct("pat", userA)
	if hold := h.sw.SendLaterHold(h.ctx, "pat", "sl-held"); hold != schedule.NodeHoldAbsent {
		t.Fatalf("a direct account holds %q", hold)
	}
	jobs.set("pat", h.sendLaterJob("sl-held", 3*time.Hour))
	if result, err := h.sw.Attach(h.ctx, testSide, "pat"); err != nil || result.Outcome != AttachMoved {
		t.Fatalf("attach %+v %v", result, err)
	}
	if hold := h.sw.SendLaterHold(h.ctx, "pat", "sl-held"); hold != schedule.NodeHoldHeld {
		t.Fatalf("the Node's scheduled_send = %q", hold)
	}
	if hold := h.sw.SendLaterHold(h.ctx, "pat", "sl-other"); hold != schedule.NodeHoldAbsent {
		t.Fatalf("a job the Node doesn't list = %q", hold)
	}
	h.node.FailBeforeDispatch("/v1/scheduled-jobs/read", 1)
	if hold := h.sw.SendLaterHold(h.ctx, "pat", "sl-held"); hold != schedule.NodeHoldUnknown {
		t.Fatalf("an unreadable Node = %q", hold)
	}
	h.sw.RemoveSide(testSide)
	if hold := h.sw.SendLaterHold(h.ctx, "pat", "sl-held"); hold != schedule.NodeHoldUnknown {
		t.Fatalf("no Node side = %q", hold)
	}
}
