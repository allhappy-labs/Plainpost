package scheduledmail

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/bulkmail"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/scheduled-mail-v1/fixtures/payload-v1.json. Its Swift twin is
// Tests/PlainpostCoreTests/ScheduledMailVectorTests.swift.

type payloadVectorInput struct {
	Op        string          `json:"op"`
	Kind      string          `json:"kind"`
	Fields    json.RawMessage `json:"fields"`
	JSON      string          `json:"json"`
	SizeBytes int             `json:"sizeBytes"`
	Action    string          `json:"action"`
	Count     int             `json:"count"`
	Pad       int             `json:"pad"`
}

type payloadVectorExpect struct {
	Known        *bool           `json:"known"`
	JSON         *string         `json:"json"`
	Fields       json.RawMessage `json:"fields"`
	NodeAccepts  *bool           `json:"nodeAccepts"`
	WithinCap    *bool           `json:"withinCap"`
	PartCounts   []int           `json:"partCounts"`
	MaxPartBytes int             `json:"maxPartBytes"`
}

type sendVectorFields struct {
	DraftID       string   `json:"draftID"`
	To            []string `json:"to"`
	Subject       string   `json:"subject"`
	UndoSend      bool     `json:"undoSend"`
	DraftDigest   string   `json:"draftDigest,omitempty"`
	DraftRevision string   `json:"draftRevision,omitempty"`
}

type followUpVectorFields struct {
	FollowUpID string   `json:"followUpID"`
	DraftID    string   `json:"draftID"`
	Alerts     bool     `json:"alerts"`
	Sent       bool     `json:"sent"`
	To         []string `json:"to"`
	Subject    string   `json:"subject"`
	Due        bool     `json:"due"`
}

type bulkVectorSweep struct {
	Cutoff      string `json:"cutoff"`
	KeepUnread  bool   `json:"keepUnread"`
	KeepStarred bool   `json:"keepStarred"`
}

type bulkVectorFields struct {
	Action          string           `json:"action"`
	DestinationPath string           `json:"destinationPath,omitempty"`
	Sweep           *bulkVectorSweep `json:"sweep,omitempty"`
	MessageIDs      []string         `json:"messageIDs,omitempty"`
}

// mailJobKinds are the job kinds the app's NodeScheduledJobKind names.
var mailJobKinds = map[string]bool{
	scheduler.KindScheduledSend: true, scheduler.KindFollowUp: true, scheduler.KindSnoozeReturn: true, bulkmail.Kind: true,
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// decodedFields is what the Node reads from a payload of kind, as the vectors spell it, or
// ok false when it refuses the payload.
func decodedFields(t *testing.T, kind string, raw []byte) (any, bool) {
	t.Helper()
	switch kind {
	case scheduler.KindScheduledSend:
		payload, err := decodeSendPayload(raw)
		if err != nil {
			return nil, false
		}
		return sendVectorFields{DraftID: payload.DraftID, To: nonNil(payload.To), Subject: payload.Subject, UndoSend: payload.UndoSend, DraftDigest: payload.DraftDigest, DraftRevision: payload.DraftRevision}, true
	case scheduler.KindFollowUp:
		payload, err := decodeFollowUpPayload(raw)
		if err != nil {
			return nil, false
		}
		return followUpFieldsOf(payload), true
	case bulkmail.Kind:
		payload, err := bulkmail.ParsePayload(raw)
		if err != nil {
			return nil, false
		}
		fields := bulkVectorFields{Action: payload.Action, DestinationPath: payload.DestinationPath, MessageIDs: payload.MessageIDs}
		if payload.Sweep != nil {
			fields.Sweep = &bulkVectorSweep{Cutoff: payload.Sweep.Cutoff.UTC().Format(time.RFC3339), KeepUnread: payload.Sweep.KeepUnread, KeepStarred: payload.Sweep.KeepStarred}
		}
		return fields, true
	}
	t.Fatalf("unknown payload kind %q", kind)
	return nil, false
}

func followUpFieldsOf(payload followUpPayload) followUpVectorFields {
	return followUpVectorFields{FollowUpID: payload.FollowUpID, DraftID: payload.DraftID, Alerts: payload.Alerts, Sent: payload.Sent, To: nonNil(payload.To), Subject: payload.Subject, Due: payload.Due}
}

// expectFields decodes the case's fields into the same type got has.
func expectFields(t *testing.T, c contracttest.Case, kind string, raw json.RawMessage) any {
	t.Helper()
	var target any
	switch kind {
	case scheduler.KindScheduledSend:
		target = &sendVectorFields{}
	case scheduler.KindFollowUp:
		target = &followUpVectorFields{}
	case bulkmail.Kind:
		target = &bulkVectorFields{}
	default:
		t.Fatalf("[%s] unknown payload kind %q", c.ID, kind)
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		t.Fatalf("[%s] can't decode fields: %v", c.ID, err)
	}
	return reflect.ValueOf(target).Elem().Interface()
}

func splitVectorIDs(count, pad int) []string {
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("message-%d-", i) + strings.Repeat("x", pad)
	}
	return ids
}

func TestVectorScheduledMailPayload(t *testing.T) {
	result := contracttest.Run(t, "scheduled-mail-v1", "payload-v1.json", func(t *testing.T, c contracttest.Case) {
		var in payloadVectorInput
		c.DecodeInput(t, &in)
		var want payloadVectorExpect
		c.DecodeExpect(t, &want)
		switch in.Op {
		case "kind":
			if got := mailJobKinds[in.Kind] && scheduler.ValidKind(in.Kind); want.Known == nil || got != *want.Known {
				t.Fatalf("[%s] known = %v, want %v", c.ID, got, want.Known)
			}
		case "encode":
			// The app's bytes are what the Node reads: it takes them and reads the expected fields.
			got, ok := decodedFields(t, in.Kind, []byte(*want.JSON))
			if !ok || !scheduler.ValidPayloadFor(in.Kind, []byte(*want.JSON)) {
				t.Fatalf("[%s] the Node refuses the app's payload %s", c.ID, *want.JSON)
			}
			if fields := expectFields(t, c, in.Kind, want.Fields); !reflect.DeepEqual(got, fields) {
				t.Fatalf("[%s] the Node reads %+v, want %+v", c.ID, got, fields)
			}
		case "decode":
			got, ok := decodedFields(t, in.Kind, []byte(in.JSON))
			if want.NodeAccepts == nil || ok != *want.NodeAccepts {
				t.Fatalf("[%s] accepted = %v, want %v", c.ID, ok, want.NodeAccepts)
			}
			if ok {
				if fields := expectFields(t, c, in.Kind, want.Fields); !reflect.DeepEqual(got, fields) {
					t.Fatalf("[%s] the Node reads %+v, want %+v", c.ID, got, fields)
				}
			}
		case "park":
			payload, err := decodeFollowUpPayload([]byte(in.JSON))
			if err != nil {
				t.Fatalf("[%s] device payload refused: %v", c.ID, err)
			}
			raw, err := parkedPayload(payload)
			if err != nil {
				t.Fatal(err)
			}
			if want.JSON == nil || string(raw) != *want.JSON {
				t.Fatalf("[%s] parked payload = %s, want %v", c.ID, raw, want.JSON)
			}
			parked, _ := decodeFollowUpPayload(raw)
			if fields := expectFields(t, c, scheduler.KindFollowUp, want.Fields); !reflect.DeepEqual(followUpFieldsOf(parked), fields) {
				t.Fatalf("[%s] parked fields = %+v, want %+v", c.ID, followUpFieldsOf(parked), fields)
			}
		case "size":
			raw := []byte(`{"p":"` + strings.Repeat("x", in.SizeBytes-8) + `"}`)
			if len(raw) != in.SizeBytes {
				t.Fatalf("built %d bytes, want %d", len(raw), in.SizeBytes)
			}
			// No kind: the 16 KiB every kind keeps; a kind: its own cap (bulk_mail's is larger, #46).
			got := scheduler.ValidPayload(raw)
			if in.Kind != "" {
				got = scheduler.ValidPayloadFor(in.Kind, raw)
			}
			if want.WithinCap == nil || got != *want.WithinCap {
				t.Fatalf("[%s] within cap = %v, want %v", c.ID, got, want.WithinCap)
			}
		case "split":
			ids := splitVectorIDs(in.Count, in.Pad)
			total, largest := 0, 0
			for _, n := range want.PartCounts {
				if total+n > len(ids) {
					t.Fatalf("[%s] parts %v hold more than %d IDs", c.ID, want.PartCounts, len(ids))
				}
				// The app's canonical bytes: sorted keys, as a Go map marshals them.
				raw, err := json.Marshal(map[string]any{"action": in.Action, "message_ids": ids[total : total+n]})
				if err != nil {
					t.Fatal(err)
				}
				if !scheduler.ValidPayload(raw) {
					t.Fatalf("[%s] a part of %d bytes is over the Node's cap", c.ID, len(raw))
				}
				if payload, err := bulkmail.ParsePayload(raw); err != nil || len(payload.MessageIDs) != n {
					t.Fatalf("[%s] the Node refuses a part: %v", c.ID, err)
				}
				largest = max(largest, len(raw))
				total += n
			}
			if total != len(ids) || largest != want.MaxPartBytes {
				t.Fatalf("[%s] parts hold %d of %d IDs, largest %d bytes; want all, largest %d", c.ID, total, len(ids), largest, want.MaxPartBytes)
			}
		default:
			t.Fatalf("[%s] unknown op %q", c.ID, in.Op)
		}
	})
	if result.Ran != 54 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 54 run and none pending", result)
	}
}
