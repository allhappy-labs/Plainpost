package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func outcomeCount(kind, outcome string) uint64 {
	for index, known := range metricOutcomes {
		if known == outcome {
			return runOutcomes[metricKindIndex(kind)][index].Load()
		}
	}
	return 0
}

// OPS-6: each recorded outcome is counted by kind, an unknown kind as "other",
// and the exposition names no job, account or tenant.
func TestWorkerCountsRunOutcomesByKind(t *testing.T) {
	completed, failed, other := outcomeCount(KindFollowUp, "completed"), outcomeCount(KindScheduledSend, "failed"), outcomeCount("mystery", "failed")
	store := newFakeStore(
		Claim{Job: Job{ID: "ok", Kind: KindFollowUp, Attempts: 1}},
		Claim{Job: Job{ID: "bad", Kind: KindScheduledSend, Attempts: 1}},
		Claim{Job: Job{ID: "odd", Kind: "mystery", Attempts: 1}},
	)
	w := worker(store, &fakeHandler{kind: KindFollowUp}, &fakeHandler{kind: KindScheduledSend, err: errors.New("draft gone")})
	if err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if outcomeCount(KindFollowUp, "completed") != completed+1 || outcomeCount(KindScheduledSend, "failed") != failed+1 || outcomeCount("other", "failed") != other+1 {
		t.Fatal("outcomes not counted by kind")
	}
	metrics := string(Metrics())
	for _, want := range []string{`plainpost_node_scheduled_job_runs_total{kind="follow_up",outcome="completed"}`, `plainpost_node_scheduled_jobs_in_progress{kind="scheduled_send"} 0`} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("metrics missing %s:\n%s", want, metrics)
		}
	}
	if strings.Contains(metrics, "mystery") || strings.Contains(metrics, "draft gone") {
		t.Fatal("metrics carry a job's own kind or reason")
	}
}
