package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduledmail"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Node registers Send Later and follow-up reminders at startup: each job kind resolves to
// its handler, the scheduled send runs on the platform's action queue, and the reply hook is
// in the ingest registry. The features are not advertised yet (Task 14).
func TestNodeRegistersTheScheduledMailHandlersForTheirKinds(t *testing.T) {
	platform := newNodePlatform(nil)
	send, ok := platform.Scheduler.Handler(scheduler.KindScheduledSend)
	handler, isSend := send.(*scheduledmail.ScheduledSendHandler)
	if !ok || !isSend {
		t.Fatalf("scheduled_send resolves to %T, %t", send, ok)
	}
	if runner, isQueue := handler.Runner.(ingest.ActionQueue); !isQueue || runner.Lane == nil {
		t.Fatalf("the scheduled send runs on %T, want the platform's action queue", handler.Runner)
	}
	if handler.Cleanup != mutation.DraftCleanup(platform) || handler.Events == nil || handler.Now == nil {
		t.Fatalf("scheduled send dependencies = %#v", handler)
	}
	if followUp, ok := platform.Scheduler.Handler(scheduler.KindFollowUp); !ok {
		t.Fatal("follow_up has no handler")
	} else if _, isFollowUp := followUp.(*scheduledmail.FollowUpHandler); !isFollowUp {
		t.Fatalf("follow_up resolves to %T", followUp)
	}
	hooks := platform.Ingest.Hooks()
	if len(hooks) == 0 || hooks[0].Name() != "follow_up_replies" {
		t.Fatalf("ingest hooks = %v", hooks)
	}
	// Task 14 advertises them, now that the clients' acceptance test passes.
	for _, capability := range scheduledmail.Capabilities {
		if !slices.Contains(nodeFeatures(tenant.Single), capability) {
			t.Fatalf("%s is registered but not advertised", capability)
		}
	}
}

// A scheduled send runs on the action queue before the runtime has started its workers: the
// lane reports that nothing started, so the draft is handed back and retried, never reported
// as possibly sent.
func TestNodeScheduledSendRunnerIsUnavailableUntilWorkersStart(t *testing.T) {
	platform := newNodePlatform(nil)
	send, _ := platform.Scheduler.Handler(scheduler.KindScheduledSend)
	account, box := laneTestIDs(t)
	_, err := send.(*scheduledmail.ScheduledSendHandler).Runner.Run(context.Background(), account, box, provider.Operation{ID: "scheduled_send:job-1", Kind: provider.OperationSubmit})
	if !errors.Is(err, ingest.ErrMailboxUnavailable) {
		t.Fatalf("runner before workers = %v", err)
	}
}

type recordingCleanup struct{ drafts []mail.DraftID }

func (r *recordingCleanup) EnsureDraftCleanup(_ context.Context, _ identity.AccountID, draft mail.DraftID, _ mutation.DraftCleanupExpectation) error {
	r.drafts = append(r.drafts, draft)
	return nil
}

// The sync runtime exists only after the platform registered its handlers, so a sent
// message's Drafts copy is cleaned through the runtime the workers were started with.
func TestNodePlatformDraftCleanupUsesTheStartedRuntime(t *testing.T) {
	platform := newNodePlatform(nil)
	account, _ := laneTestIDs(t)
	if err := platform.EnsureDraftCleanup(context.Background(), account, "drf_a", mutation.DraftCleanupAppliedTerminal); err == nil {
		t.Fatal("cleanup before the runtime started succeeded")
	}
	cleanup := &recordingCleanup{}
	platform.setDraftCleanup(cleanup)
	if err := platform.EnsureDraftCleanup(context.Background(), account, "drf_a", mutation.DraftCleanupAppliedTerminal); err != nil || len(cleanup.drafts) != 1 {
		t.Fatalf("cleanup = %v, drafts %v", err, cleanup.drafts)
	}
}
