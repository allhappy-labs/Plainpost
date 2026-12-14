//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// The routed scheduling's store (CR-7): a Node's feature list in the meta table, and a device job's new due time.

func TestNodeFeaturesAreKeptPerNode(t *testing.T) {
	db := fenceStore(t)
	ctx := context.Background()
	if _, ok, err := db.NodeFeatures(ctx, "40000000-0000-4000-8000-000000000917"); err != nil || ok {
		t.Fatalf("before any read: ok %v, %v", ok, err)
	}
	changed, err := db.SetNodeFeatures(ctx, "40000000-0000-4000-8000-000000000917", []string{"snooze.v1", "hosted.v1", "snooze.v1"})
	if err != nil || !changed {
		t.Fatalf("set = %v, %v", changed, err)
	}
	// The ID is case-insensitive, the list sorted and without duplicates; the same list again changes nothing.
	got, ok, err := db.NodeFeatures(ctx, "40000000-0000-4000-8000-000000000917")
	if err != nil || !ok || !reflect.DeepEqual(got, []string{"hosted.v1", "snooze.v1"}) {
		t.Fatalf("features = %v %v %v", got, ok, err)
	}
	if changed, err := db.SetNodeFeatures(ctx, "40000000-0000-4000-8000-000000000917", []string{"hosted.v1", "snooze.v1"}); err != nil || changed {
		t.Fatalf("same list again = %v, %v", changed, err)
	}
	// A Node that lists nothing is read (empty), not unread; another Node has its own list.
	if _, err := db.SetNodeFeatures(ctx, "40000000-0000-4000-8000-000000000999", nil); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := db.NodeFeatures(ctx, "40000000-0000-4000-8000-000000000999"); err != nil || !ok || len(got) != 0 || got == nil {
		t.Fatalf("empty list = %v %v %v", got, ok, err)
	}
}

func TestRescheduleJobChangesOnlyAnUnclaimedJob(t *testing.T) {
	db := fenceStore(t) // cqAccount Direct at generation 1, draft "kept"
	ctx := context.Background()
	if _, _, err := db.ScheduleJob(ctx, undoJob(t, "job-r", "kept", "h", jobsEpoch.Add(time.Hour), 1), jobsEpoch); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.RescheduleJob(ctx, "job-r", "acc_other", jobsEpoch.Add(2*time.Hour)); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("another account's job = %v", err)
	}
	job, changed, err := db.RescheduleJob(ctx, "job-r", cqAccount, jobsEpoch.Add(2*time.Hour))
	if err != nil || !changed || !job.DueAt.Equal(jobsEpoch.Add(2*time.Hour)) || !job.RunAt.Equal(job.DueAt) {
		t.Fatalf("reschedule = %+v %v %v", job, changed, err)
	}
	if err := db.ExecForTest(ctx, `UPDATE core_jobs SET state = 'running', attempts = 1 WHERE id = 'job-r'`); err != nil {
		t.Fatal(err)
	}
	job, changed, err = db.RescheduleJob(ctx, "job-r", cqAccount, jobsEpoch.Add(3*time.Hour))
	if err != nil || changed || job.State != JobRunning || !job.DueAt.Equal(jobsEpoch.Add(2*time.Hour)) {
		t.Fatalf("a claimed job = %+v %v %v", job, changed, err)
	}
}
