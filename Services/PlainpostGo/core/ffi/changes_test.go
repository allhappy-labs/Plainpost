package ffi

import (
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// Client-runtime B1 through the ABI, beside calls-changes.json: what its cases can't pin, because the entries carry
// wall-clock times or need a writer's file.

// TestJournaledIntentReachesTheChangeSet: a JournalIntent write logs its message's mailbox entry and intentChanged,
// both with the account and thread, and ChangeSetSince names the intent, the message and its conversation.
func TestJournaledIntentReachesTheChangeSet(t *testing.T) {
	writer, _ := openCore(t, map[string]any{"debugHooks": true}, Host{})
	const operation = "10000000-0000-4000-8000-000000000b01"
	for _, request := range []string{
		`{"kind":"DebugSeedChanges","messages":[{"id":"m1","accountID":"acc-a","threadID":"t1"}]}`,
		`{"kind":"JournalIntent","ops":[{"kind":"JournalMailIntent","operationID":"` + operation +
			`","accountID":"acc-a","intentKind":"mark_read","messageID":"m1","now":1795000090}]}`,
	} {
		readOK(t, writer, request)
	}
	changes := readOK(t, writer, `{"kind":"ChangesSince","seq":0,"limit":10}`).ChangesSinceResult.Changes
	if len(changes) != 2 || changes[0].Change != "mailbox" || changes[1].Change != "intentChanged" ||
		!reflect.DeepEqual(changes[1].Ids, []string{operation}) {
		t.Fatalf("changes = %+v", changes)
	}
	for _, change := range changes {
		if !reflect.DeepEqual(change.AccountIDs, []string{"acc-a"}) || !reflect.DeepEqual(change.ThreadIDs, []string{"t1"}) ||
			change.Overflow != nil {
			t.Errorf("%s: accounts %v, threads %v, overflow %v", change.Change, change.AccountIDs, change.ThreadIDs, change.Overflow)
		}
	}
	set := readOK(t, writer, `{"kind":"ChangeSetSince","seq":0,"limit":10}`).ChangeSetSinceResult
	account, thread := "acc-a", "t1"
	if set.ThroughSeq != 2 || set.More || set.Reset || len(set.Unnamed) != 0 ||
		!reflect.DeepEqual(set.Intents, []string{operation}) ||
		!reflect.DeepEqual(set.Kinds, []string{"intentChanged", "mailbox"}) ||
		!reflect.DeepEqual(set.Messages, []api.ChangedMessage{{MessageID: "m1", AccountID: &account, ThreadID: &thread, Change: api.ChangeActionUpsert}}) ||
		!reflect.DeepEqual(set.Conversations, []api.ChangedConversation{{ThreadID: "t1", AccountID: &account, Change: api.ChangeActionUpsert}}) ||
		set.OldestCreated == nil || set.NewestCreated == nil || *set.OldestCreated > *set.NewestCreated {
		t.Fatalf("set = %+v", set)
	}
}

// TestReaderCoreAnswersChangeSetSince: the Mac app replays on its reader core, so ChangeSetSince answers there, from
// the writer's file.
func TestReaderCoreAnswersChangeSetSince(t *testing.T) {
	writer, dir := openCore(t, map[string]any{"debugHooks": true}, Host{})
	readOK(t, writer, `{"kind":"DebugSeedChanges","messages":[{"id":"m1","accountID":"acc-a","threadID":"t1"}],
        "changes":[{"change":"mailboxChanged","ids":["m1"],"created":1795000000}]}`)
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	set := readOK(t, reader, `{"kind":"ChangeSetSince","seq":0,"limit":10}`).ChangeSetSinceResult
	if set.ThroughSeq != 1 || len(set.Messages) != 1 || len(set.Conversations) != 1 ||
		set.Epoch != readOK(t, writer, `{"kind":"ChangeSetSince","seq":0,"limit":1}`).ChangeSetSinceResult.Epoch {
		t.Fatalf("reader set = %+v", set)
	}
}
