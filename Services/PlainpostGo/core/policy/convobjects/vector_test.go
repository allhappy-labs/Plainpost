package convobjects

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go readers of Protocol/conversation-objects-v1. Swift has none yet: the apps read objects through core-api-v1.

// jsonEqual compares two JSON documents as values.
func jsonEqual(t *testing.T, got, want []byte) bool {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatalf("got is not JSON: %v", err)
	}
	if err := json.Unmarshal(want, &b); err != nil {
		t.Fatalf("want is not JSON: %v", err)
	}
	return reflect.DeepEqual(a, b)
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestVectorConversationObjectEnvelope(t *testing.T) {
	result := contracttest.Run(t, "conversation-objects-v1", "envelope-v1.json", func(t *testing.T, c contracttest.Case) {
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
		var encoded []byte
		var err error
		switch in.Op {
		case "decodeObject":
			var o Object
			if o, err = DecodeObject(in.JSON); err == nil {
				encoded = mustMarshal(t, o)
			}
		case "decodeWrite":
			var w Write
			if w, err = DecodeWrite(in.JSON); err == nil {
				encoded = mustMarshal(t, w)
			}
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
		if !jsonEqual(t, encoded, expect.Accepted) {
			t.Fatalf("encoded %s\nwant %s", encoded, expect.Accepted)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no envelope-v1 case ran")
	}
}

func TestVectorConversationObjectIDs(t *testing.T) {
	result := contracttest.Run(t, "conversation-objects-v1", "object-id-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Op              string `json:"op"`
			Scope           string `json:"scope"`
			ObjectKind      string `json:"objectKind"`
			Owner           string `json:"owner"`
			ConversationKey string `json:"conversationKey"`
			RandomHex       string `json:"randomHex"`
			ObjectID        string `json:"objectID"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			ObjectID string `json:"objectID"`
			Valid    *bool  `json:"valid"`
		}
		c.DecodeExpect(t, &expect)
		switch in.Op {
		case "single":
			if got := SingleObjectID(in.Scope, in.ObjectKind, in.Owner, in.ConversationKey); got != expect.ObjectID {
				t.Fatalf("ID %s, want %s", got, expect.ObjectID)
			}
		case "appendFromRandom":
			random, err := hex.DecodeString(in.RandomHex)
			if err != nil {
				t.Fatal(err)
			}
			got, err := NewAppendObjectID(bytes.NewReader(random))
			if err != nil {
				t.Fatal(err)
			}
			if got != expect.ObjectID {
				t.Fatalf("ID %s, want %s", got, expect.ObjectID)
			}
			if !ValidAppendObjectID(got) {
				t.Fatalf("generated ID %s is not valid", got)
			}
		case "validAppend":
			if got := ValidAppendObjectID(in.ObjectID); got != *expect.Valid {
				t.Fatalf("valid %v, want %v", got, *expect.Valid)
			}
		default:
			t.Fatalf("op %q", in.Op)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no object-id-v1 case ran")
	}
}

func TestVectorConversationObjectFold(t *testing.T) {
	result := contracttest.Run(t, "conversation-objects-v1", "fold-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Seed  []json.RawMessage `json:"seed"`
			Steps []struct {
				Principal string          `json:"principal"`
				At        string          `json:"at"`
				Write     json.RawMessage `json:"write"`
			} `json:"steps"`
			Views []struct {
				Principal string   `json:"principal"`
				Scope     string   `json:"scope"`
				KeySet    []string `json:"keySet"`
			} `json:"views"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Results []json.RawMessage `json:"results"`
			Records []json.RawMessage `json:"records"`
			Views   [][]string        `json:"views"`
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
		if len(expect.Results) != len(in.Steps) {
			t.Fatalf("%d results for %d steps", len(expect.Results), len(in.Steps))
		}
		for i, step := range in.Steps {
			at, err := time.Parse(time.RFC3339, step.At)
			if err != nil {
				t.Fatal(err)
			}
			got := applyStep(t, store, step.Principal, at, step.Write)
			if !jsonEqual(t, got, expect.Results[i]) {
				t.Fatalf("step %d: %s\nwant %s", i, got, expect.Results[i])
			}
		}
		records := store.Records()
		if !jsonEqual(t, mustMarshal(t, records), mustMarshal(t, expect.Records)) {
			t.Fatalf("records %s\nwant %s", mustMarshal(t, records), mustMarshal(t, expect.Records))
		}
		if len(expect.Views) != len(in.Views) {
			t.Fatalf("%d view results for %d views", len(expect.Views), len(in.Views))
		}
		for i, view := range in.Views {
			ids := []string{}
			for _, o := range View(records, view.Principal, view.Scope, view.KeySet) {
				ids = append(ids, o.ObjectID)
			}
			if !reflect.DeepEqual(ids, expect.Views[i]) {
				t.Fatalf("view %d: %v, want %v", i, ids, expect.Views[i])
			}
		}
	})
	if result.Ran == 0 {
		t.Fatal("no fold-v1 case ran")
	}
}

// applyStep decodes a write as the store's caller would (a refusal there is the step's answer) and applies it.
func applyStep(t *testing.T, store *Store, principal string, at time.Time, raw json.RawMessage) []byte {
	t.Helper()
	type answer struct {
		Status   Status          `json:"status"`
		Revision string          `json:"revision,omitempty"`
		Current  json.RawMessage `json:"current,omitempty"`
		Error    *Error          `json:"error,omitempty"`
	}
	w, err := DecodeWrite(raw)
	if err != nil {
		var refusal *Error
		if !errors.As(err, &refusal) {
			t.Fatal(err)
		}
		return mustMarshal(t, answer{Status: StatusRefused, Error: refusal})
	}
	result := store.Apply(principal, at, w)
	a := answer{Status: result.Status, Revision: result.Revision, Error: result.Err}
	if result.Status == StatusConflict {
		a.Current = json.RawMessage("null")
		if result.Current != nil {
			a.Current = mustMarshal(t, result.Current)
		}
	}
	return mustMarshal(t, a)
}
