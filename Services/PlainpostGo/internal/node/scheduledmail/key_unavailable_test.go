package scheduledmail

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/snooze"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// errKeyOutage is what a sealed read or write returns while the tenant's key
// provider is unreachable: the repository wraps the tenantkeys sentinel.
var errKeyOutage = fmt.Errorf("open sealed content: %w", tenantkeys.ErrUnavailable)

type unavailableDrafts struct{}

func (unavailableDrafts) ReadDraft(context.Context, identity.AccountID, mail.DraftID) (mail.Draft, error) {
	return mail.Draft{}, errKeyOutage
}

type unavailableEvents struct{}

func (unavailableEvents) PublishEvent(context.Context, notification.EventTx, string, notification.Event) error {
	return errKeyOutage
}

// snoozeStore answers the snooze reads a return makes; every other method is unused.
type snoozeStore struct {
	snooze.SnoozeStore
	row postgres.Snooze
}

func (s *snoozeStore) SnoozeByJob(context.Context, identity.AccountID, string) (postgres.Snooze, error) {
	return s.row, nil
}
func (s *snoozeStore) RefsStillInFolder(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, _ string, refs []postgres.SnoozeRef) ([]postgres.SnoozeRef, error) {
	return refs, nil
}
func (s *snoozeStore) SetSnoozeState(context.Context, scheduler.Tx, identity.AccountID, string, string, ...string) (bool, error) {
	return true, nil
}

// doneActions reports every move of the phase as applied.
type doneActions struct{}

func (doneActions) IngestActionStatus(context.Context, identity.AccountID, string, string) ([]postgres.IngestActionState, error) {
	return []postgres.IngestActionState{{ID: "a1", MessageID: "msg-1", State: "done", CompletedAt: testNow}}, nil
}

// noActions accepts every queued provider action.
type noActions struct{}

func (noActions) Enqueue(context.Context, ingest.Tx, ingest.Action) (string, error) { return "a1", nil }

// unavailableRules is a block-rule check over sealed mail rules.
type unavailableRules struct{}

func (unavailableRules) SnoozeReturnSilenced(context.Context, identity.AccountID, identity.LogicalMailboxID, string, string) (bool, error) {
	return false, errKeyOutage
}

// Every registered kind hands a key outage back to the worker with its cause intact, so
// the worker defers the job instead of spending an attempt or failing it (spec §7.2).
func TestScheduledHandlersPropagateUnavailable(t *testing.T) {
	snoozeJob := job("sjob-1", scheduler.KindSnoozeReturn, map[string]any{"message_id": "msg-1", "subject": "Plans", "sender": "Ada"}, testNow)
	snoozeRow := func(state string) postgres.Snooze {
		return postgres.Snooze{AccountID: testAccountID(), JobID: "sjob-1", LogicalMailbox: testLogical, ThreadID: "t1", FolderPath: "Snoozed",
			Refs: []postgres.SnoozeRef{{MessageID: "msg-1"}}, Subject: "Plans", Sender: "Ada", State: state}
	}
	cases := []struct {
		name    string
		kind    string
		handler scheduler.Handler
		job     scheduler.Job
	}{
		{name: "scheduled send reads its sealed draft", kind: scheduler.KindScheduledSend, handler: func() scheduler.Handler {
			f := newSendFixture()
			f.handler.Drafts = unavailableDrafts{}
			return f.handler
		}(), job: sendJob("drf_a")},
		{name: "scheduled send seals the sending draft", kind: scheduler.KindScheduledSend, handler: func() scheduler.Handler {
			f := newSendFixture(appendedDraft("drf_a"))
			f.sends.beginErr = errKeyOutage
			return f.handler
		}(), job: sendJob("drf_a")},
		{name: "scheduled send seals its sent push", kind: scheduler.KindScheduledSend, handler: func() scheduler.Handler {
			f := newSendFixture(appendedDraft("drf_a"))
			f.handler.Events = unavailableEvents{}
			return f.handler
		}(), job: job("job-1", scheduler.KindScheduledSend, map[string]any{"draft_id": "drf_a", "to": []string{"Ada <ada@example.test>"}, "subject": "Plans"}, testNow.Add(-time.Hour))},
		{name: "follow-up seals its push", kind: scheduler.KindFollowUp, handler: func() scheduler.Handler {
			handler, _, _, _ := newFollowUpHandler()
			if err := handler.OnScheduled(context.Background(), nil, followUpJob("fjob-1", true, true)); err != nil {
				t.Fatal(err)
			}
			handler.Events = unavailableEvents{}
			return handler
		}(), job: followUpJob("fjob-1", true, true)},
		{name: "snooze return reads sealed block rules", kind: scheduler.KindSnoozeReturn, handler: &snooze.ReturnHandler{
			Snoozes: &snoozeStore{row: snoozeRow(postgres.SnoozeActive)}, Status: doneActions{}, Tx: inlineTx{},
			// A working publisher: only the rules read can carry the outage back.
			Events: &fakeEvents{}, Actions: noActions{}, Silencer: unavailableRules{}, Now: func() time.Time { return testNow },
		}, job: snoozeJob},
		{name: "snooze return seals its push", kind: scheduler.KindSnoozeReturn, handler: &snooze.ReturnHandler{
			Snoozes: &snoozeStore{row: snoozeRow(postgres.SnoozeReturning)}, Status: doneActions{}, Tx: inlineTx{},
			Events: unavailableEvents{}, Now: func() time.Time { return testNow },
		}, job: snoozeJob},
	}
	covered := map[string]bool{}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if test.handler.Kind() != test.kind {
				t.Fatalf("kind = %q, want %q", test.handler.Kind(), test.kind)
			}
			err := test.handler.Run(context.Background(), test.job, scheduler.Outcome{})
			if !errors.Is(err, tenantkeys.ErrUnavailable) {
				t.Fatalf("Run() = %v, want the key outage kept as its cause", err)
			}
		})
		covered[test.kind] = true
	}
	for _, kind := range []string{scheduler.KindScheduledSend, scheduler.KindFollowUp, scheduler.KindSnoozeReturn} {
		if !covered[kind] {
			t.Errorf("registered kind %s has no key-outage case", kind)
		}
	}
}

// The schedule observers that read a sealed draft hand a key outage back as a
// Retryable error with its cause, which ApplyScheduledJobOperation turns into a
// failed operation with no receipt rather than a recorded rejection.
func TestScheduleObserversPropagateUnavailable(t *testing.T) {
	send := newSendFixture()
	send.handler.Drafts = unavailableDrafts{}
	scheduled := sendJob("drf_a")
	scheduled.DueAt = testNow.Add(time.Hour)
	followUp, _, _, _ := newFollowUpHandler()
	followUp.Drafts = unavailableDrafts{}
	for name, call := range map[string]func() error{
		"scheduled send OnScheduled": func() error { return send.handler.OnScheduled(context.Background(), nil, scheduled) },
		"scheduled send OnUpdated":   func() error { return send.handler.OnUpdated(context.Background(), nil, scheduled) },
		"follow-up OnScheduled": func() error {
			return followUp.OnScheduled(context.Background(), nil, followUpJob("fjob-1", true, true))
		},
	} {
		err := call()
		if !errors.Is(err, tenantkeys.ErrUnavailable) || !isRetryable(err) {
			t.Errorf("%s = %v, want a Retryable key outage", name, err)
		}
	}
}
