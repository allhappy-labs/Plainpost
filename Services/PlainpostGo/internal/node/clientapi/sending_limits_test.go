package clientapi

import (
	"context"
	"testing"
	"time"

	limitpkg "github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type fakeCounts struct {
	created, existsCalls, createdCalls int
	exists                             bool
	since                              time.Time
}

func (c *fakeCounts) ScheduledSendsCreatedSince(_ context.Context, _ identity.AccountID, since time.Time) (int, error) {
	c.createdCalls++
	c.since = since
	return c.created, nil
}

func (c *fakeCounts) ScheduledJobExists(context.Context, identity.AccountID, string) (bool, error) {
	c.existsCalls++
	return c.exists, nil
}

type capFixture struct {
	applier   *scheduledJobApplier
	store     *recordingJobStore
	counts    *fakeCounts
	principal sessionauth.Principal
}

func newCapFixture(limit, created int, exists bool) capFixture {
	store := &recordingJobStore{state: scheduler.ResultApplied}
	counts := &fakeCounts{created: created, exists: exists}
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	return capFixture{
		applier: &scheduledJobApplier{store: store, authority: recordingAuthority{}, registry: scheduler.NewRegistry(),
			limits: SendingLimits{ScheduledSendsPerDay: limitpkg.Fixed(limit)}, counts: counts, now: func() time.Time { return now }},
		store: store, counts: counts, principal: clientAPIHTTPPrincipalForPolicy(),
	}
}

func (f capFixture) apply(t *testing.T, kind, jobKind string) (MutationResult, error) {
	t.Helper()
	operation := signedScheduleOperation(t, f.principal)
	operation.Unsigned.Variant.Kind, operation.Unsigned.Variant.JobKind = kind, jobKind
	return f.applier.apply(context.Background(), f.principal, operation)
}

func TestDailyCapRefusesTheScheduleOverTheLimit(t *testing.T) {
	f := newCapFixture(2, 2, false)
	_, err := f.apply(t, "schedule_job", scheduler.KindScheduledSend)
	if ProblemCategory(err) != ProblemConflict || ProblemReasonOf(err) != ReasonSendingLimitReached {
		t.Fatalf("over the cap = %v", err)
	}
	if f.store.last.IdempotencyKey != "" {
		t.Fatal("a refused schedule reached the store")
	}
	if want := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC); !f.counts.since.Equal(want) {
		t.Fatalf("counted since %v, want %v", f.counts.since, want)
	}
	under := newCapFixture(2, 1, false)
	if result, err := under.apply(t, "schedule_job", scheduler.KindScheduledSend); err != nil || result.State != "applied" {
		t.Fatalf("under the cap = %#v, %v", result, err)
	}
}

func TestDailyCapDoesNotRefuseAReplayOfAnAppliedSchedule(t *testing.T) {
	f := newCapFixture(2, 2, true)
	result, err := f.apply(t, "schedule_job", scheduler.KindScheduledSend)
	if err != nil || result.State != "applied" || f.store.last.IdempotencyKey == "" {
		t.Fatalf("replay = %#v, %v", result, err)
	}
}

func TestDailyCapCountsOnlyScheduledSendSchedules(t *testing.T) {
	for _, tc := range []struct{ kind, jobKind string }{
		{"schedule_job", scheduler.KindFollowUp},
		{"update_scheduled_job", scheduler.KindScheduledSend},
		{"cancel_scheduled_job", scheduler.KindScheduledSend},
	} {
		f := newCapFixture(1, 5, false)
		if _, err := f.apply(t, tc.kind, tc.jobKind); err != nil {
			t.Fatalf("%s %s = %v", tc.kind, tc.jobKind, err)
		}
		if f.counts.createdCalls != 0 || f.counts.existsCalls != 0 {
			t.Fatalf("%s %s was counted", tc.kind, tc.jobKind)
		}
	}
}

func TestDailyCapOffNeverCounts(t *testing.T) {
	f := newCapFixture(0, 99, false)
	if _, err := f.apply(t, "schedule_job", scheduler.KindScheduledSend); err != nil {
		t.Fatal(err)
	}
	if f.counts.createdCalls != 0 || f.counts.existsCalls != 0 {
		t.Fatal("an off cap counted")
	}
}

func TestMutationErrorMapsSendingLimitReached(t *testing.T) {
	err := mapMutationError(mutation.ErrSendingLimitReached)
	if ProblemCategory(err) != ProblemConflict || ProblemReasonOf(err) != ReasonSendingLimitReached {
		t.Fatalf("mapMutationError = %v", err)
	}
}

func TestSendingLimitReachedIsNotAnAccountReason(t *testing.T) {
	if !ReasonSendingLimitReached.valid() || ReasonSendingLimitReached.validForAccount() {
		t.Fatal("sending_limit_reached must be a problem reason and not an account reason")
	}
}
