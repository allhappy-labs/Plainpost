package ffi

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// P6-e (phase 6 plan, decision 7) through the ABI: a source flip is logged as a sourceChanged change that
// ChangesSince answers with its flip, and a write decided under the old generation is refused
// (store_refused generationConflict) after it.
func TestSourceFlipThroughTheABI(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"debugHooks": true}, events.host()) // ReplaceMailSource is JournalIntent's (P6-f)
	mustOK := func(request string) api.ResponseEnvelope {
		t.Helper()
		response := nodeCall(t, handle, request)
		if !response.Ok {
			t.Fatalf("%s: %+v", request, response.Error)
		}
		return response
	}
	mustOK(`{"kind":"AccountStoreWrite","ops":[{"kind":"CacheAccountSetup","accountID":"acc","directSource":true,
		"inbox":{"id":"mbx_acc_inbox","name":"INBOX","path":"INBOX","specialUse":"\\Inbox"}}]}`)
	draft := `{"id":"drf","accountID":"acc","from":"me@example.com","to":["you@example.com"],"subject":"S","bodyPlain":"B","createdBy":"user","aiGenerated":false}`
	mustOK(`{"kind":"SaveDraft","draft":` + draft + `,"expectedSourceGeneration":1}`)
	mustOK(`{"kind":"JournalIntent","ops":[{"kind":"ReplaceMailSource","expectedGeneration":1,"deliveryJobsUnresolved":false,
		"jobsUnresolved":false,"deletionPending":false,"source":{"accountID":"acc","kind":"node_backed","mode":"node",
		"nodeID":"6f1c2a8e-4b7d-4c1e-9a3f-2d5e8b9c0a1f","logicalMailboxID":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"providerIdentity":"imap:me@example.com","generation":2}}]}`)

	// The flip wakes the hosts' replay: a MailboxChanged for the account at the log's last seq (its sourceChanged).
	last := readOK(t, handle, `{"kind":"ChangesSince","seq":0,"limit":100}`).ChangesSinceResult.Changes
	events.waitFor(t, "MailboxChanged after the flip", func(e api.EventEnvelope) bool {
		m := e.Event.MailboxChanged
		return m != nil && m.AccountID == "acc" && m.Seq == last[len(last)-1].Seq && last[len(last)-1].Change == "sourceChanged"
	})

	refused := nodeCall(t, handle, `{"kind":"SaveDraft","draft":`+draft+`,"expectedSourceGeneration":1}`)
	if refused.Ok || refused.Error.Code != api.CoreErrorCodeStoreRefused || refused.Error.StoreRefusal == nil ||
		*refused.Error.StoreRefusal != api.StoreRefusalGenerationConflict {
		t.Fatalf("a save under the old generation: %+v", refused.Error)
	}

	var flips []api.CoreSourceChange
	for _, change := range readOK(t, handle, `{"kind":"ChangesSince","seq":0,"limit":100}`).ChangesSinceResult.Changes {
		if change.Change == "sourceChanged" {
			if change.Source == nil || len(change.Ids) != 1 || change.Ids[0] != "acc" || change.Detail != nil {
				t.Fatalf("sourceChanged entry %+v", change)
			}
			flips = append(flips, *change.Source)
		} else if change.Source != nil {
			t.Fatalf("a %s entry carries a source: %+v", change.Change, change)
		}
	}
	if len(flips) != 2 || flips[0].To != "direct" || flips[0].From != nil || flips[0].Generation != 1 || flips[0].EndDirectWork ||
		flips[1].To != "node" || flips[1].From == nil || *flips[1].From != "direct" || flips[1].Generation != 2 || !flips[1].EndDirectWork {
		t.Fatalf("flips = %+v", flips)
	}
}
