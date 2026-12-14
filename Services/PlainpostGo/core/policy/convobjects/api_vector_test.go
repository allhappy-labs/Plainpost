package convobjects

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

func TestVectorConversationObjectAPI(t *testing.T) {
	result := contracttest.Run(t, "conversation-objects-v1", "api-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Op   string          `json:"op"`
			JSON json.RawMessage `json:"json"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Accepted json.RawMessage `json:"accepted"`
			Error    *Error          `json:"error"`
		}
		c.DecodeExpect(t, &expect)
		var value json.Marshaler
		var err error
		switch in.Op {
		case "decodeChangesRequest":
			var v ChangesRequest
			v, err = DecodeChangesRequest(in.JSON)
			value = v
		case "decodeChangesResult":
			var v ChangesResult
			v, err = DecodeChangesResult(in.JSON)
			value = v
		case "decodeWriteRequest":
			var v WriteRequest
			v, err = DecodeWriteRequest(in.JSON)
			value = v
		case "decodeWriteResult":
			var v WriteResult
			v, err = DecodeWriteResult(in.JSON)
			value = v
		case "decodeConflict":
			var v Conflict
			v, err = DecodeConflict(in.JSON)
			value = v
		default:
			t.Fatalf("op %q", in.Op)
		}
		if expect.Error != nil {
			var got *Error
			if !errors.As(err, &got) {
				t.Fatalf("accepted (%v), want %s/%s", err, expect.Error.Category, expect.Error.Reason)
			}
			if *got != *expect.Error {
				t.Fatalf("refused %s/%s, want %s/%s", got.Category, got.Reason, expect.Error.Category, expect.Error.Reason)
			}
			return
		}
		if err != nil {
			t.Fatalf("refused: %v", err)
		}
		if encoded := mustMarshal(t, value); !jsonEqual(t, encoded, expect.Accepted) {
			t.Fatalf("encoded %s\nwant %s", encoded, expect.Accepted)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no api-v1 case ran")
	}
}

// ChangesCase is one changes-v1 case's input, decoded: what a store reader seeds, applies and asks.
type changesCase struct {
	Seed  []json.RawMessage `json:"seed"`
	Steps []struct {
		Principal string          `json:"principal"`
		At        string          `json:"at"`
		Write     json.RawMessage `json:"write"`
	} `json:"steps"`
	Requests []struct {
		Principal string          `json:"principal"`
		Request   json.RawMessage `json:"request"`
	} `json:"requests"`
}

func TestVectorConversationObjectChanges(t *testing.T) {
	result := contracttest.Run(t, "conversation-objects-v1", "changes-v1.json", func(t *testing.T, c contracttest.Case) {
		var in changesCase
		c.DecodeInput(t, &in)
		var expect struct {
			Pages []json.RawMessage `json:"pages"`
		}
		c.DecodeExpect(t, &expect)
		seed := make([]Object, len(in.Seed))
		for i, raw := range in.Seed {
			o, err := DecodeObject(raw)
			if err != nil {
				t.Fatalf("seed %d: %v", i, err)
			}
			seed[i] = o
		}
		store, err := NewStore(seed)
		if err != nil {
			t.Fatal(err)
		}
		for i, step := range in.Steps {
			at, err := time.Parse(time.RFC3339, step.At)
			if err != nil {
				t.Fatal(err)
			}
			w, err := DecodeWrite(step.Write)
			if err != nil {
				t.Fatalf("step %d: %v", i, err)
			}
			if got := store.Apply(step.Principal, at, w); got.Status != StatusSaved {
				t.Fatalf("step %d: %+v, want saved", i, got)
			}
		}
		if len(expect.Pages) != len(in.Requests) {
			t.Fatalf("%d pages for %d requests", len(expect.Pages), len(in.Requests))
		}
		for i, request := range in.Requests {
			decoded, err := DecodeChangesRequest(request.Request)
			if err != nil {
				t.Fatalf("request %d: %v", i, err)
			}
			page, err := store.Changes(request.Principal, decoded)
			if got := changesAnswer(t, page, err); !jsonEqual(t, got, expect.Pages[i]) {
				t.Fatalf("request %d: %s\nwant %s", i, got, expect.Pages[i])
			}
		}
	})
	if result.Ran == 0 {
		t.Fatal("no changes-v1 case ran")
	}
}

// changesAnswer is a changes-v1 page expectation: {"page": result} or {"error": refusal}.
func changesAnswer(t *testing.T, page ChangesResult, err error) []byte {
	t.Helper()
	if err != nil {
		var refusal *Error
		if !errors.As(err, &refusal) {
			t.Fatal(err)
		}
		return mustMarshal(t, map[string]any{"error": refusal})
	}
	return mustMarshal(t, map[string]any{"page": page})
}
