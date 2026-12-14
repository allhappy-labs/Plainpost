package scheduledmail

import (
	"sort"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
)

func TestRegisterAddsBothHandlersAndTheHook(t *testing.T) {
	jobs := scheduler.NewRegistry()
	hooks := ingest.NewRegistry()
	runner, cleanup, events := &fakeRunner{}, &fakeCleanup{}, &fakeEvents{}
	Register(jobs, hooks, Dependencies{Runner: runner, Cleanup: cleanup, Events: events, Now: time.Now})
	send, ok := jobs.Handler(scheduler.KindScheduledSend)
	if handler, isSend := send.(*ScheduledSendHandler); !ok || !isSend || handler.Runner != runner || handler.Cleanup != cleanup || handler.Events != events {
		t.Fatalf("scheduled_send handler = %#v", send)
	}
	if followUp, ok := jobs.Handler(scheduler.KindFollowUp); !ok {
		t.Fatal("no handler for follow_up")
	} else if _, isFollowUp := followUp.(*FollowUpHandler); !isFollowUp {
		t.Fatalf("follow_up handler = %T", followUp)
	}
	if len(hooks.Hooks()) != 1 || hooks.Hooks()[0].Name() != "follow_up_replies" {
		t.Fatal("follow-up reply hook not registered")
	}
	if !sort.StringsAreSorted(Capabilities) || len(Capabilities) != 2 {
		t.Fatalf("Capabilities = %v", Capabilities)
	}
}
