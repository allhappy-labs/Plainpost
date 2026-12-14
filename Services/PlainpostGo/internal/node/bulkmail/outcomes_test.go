package bulkmail

import (
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
)

func TestReadJobListsEveryPayloadMessageInOrder(t *testing.T) {
	payload := []byte(`{"action":"archive","message_ids":["m3","m1","m2","m4"]}`)
	actions := []postgres.IngestActionState{{MessageID: "m1", State: "done"}, {MessageID: "m2", State: "failed"}, {MessageID: "m3", State: "running"}}
	for _, tc := range []struct {
		name    string
		state   string
		actions []postgres.IngestActionState
		want    []MessageOutcome
	}{
		{"before the first run", "scheduled", nil, []MessageOutcome{}},
		{"running, before it queued", "running", nil, []MessageOutcome{}},
		{"cancelled before it ran", "cancelled", nil, []MessageOutcome{}},
		{"queued", "running", actions, []MessageOutcome{{"m3", OutcomeQueued}, {"m1", OutcomeDone}, {"m2", OutcomeFailed}, {"m4", OutcomeSkipped}}},
		{"pending action", "scheduled", []postgres.IngestActionState{{MessageID: "m4", State: "pending"}}, []MessageOutcome{{"m3", OutcomeSkipped}, {"m1", OutcomeSkipped}, {"m2", OutcomeSkipped}, {"m4", OutcomeQueued}}},
		{"done with nothing owned", "done", nil, []MessageOutcome{{"m3", OutcomeSkipped}, {"m1", OutcomeSkipped}, {"m2", OutcomeSkipped}, {"m4", OutcomeSkipped}}},
		{"failed before it queued", "failed", nil, []MessageOutcome{{"m3", OutcomeFailed}, {"m1", OutcomeFailed}, {"m2", OutcomeFailed}, {"m4", OutcomeFailed}}},
	} {
		read, err := ReadJob(postgres.BulkMailJobRow{State: tc.state, Payload: payload, Actions: tc.actions})
		if err != nil || read.State != tc.state || !reflect.DeepEqual(read.Messages, tc.want) {
			t.Errorf("%s: %+v %v, want %+v", tc.name, read, err, tc.want)
		}
	}
}

func TestReadJobOfASweepListsNoMessages(t *testing.T) {
	read, err := ReadJob(postgres.BulkMailJobRow{State: "done", Payload: []byte(`{"action":"archive","sweep":{"cutoff":"2026-11-03T10:00:00Z","keep_unread":true,"keep_starred":true}}`),
		Actions: []postgres.IngestActionState{{MessageID: "m1", State: "done"}}})
	if err != nil || read.State != "done" || len(read.Messages) != 0 || read.Messages == nil {
		t.Fatalf("%+v %v", read, err)
	}
	if _, err := ReadJob(postgres.BulkMailJobRow{State: "done", Payload: []byte(`{}`)}); err == nil {
		t.Fatal("read an unreadable payload")
	}
}
