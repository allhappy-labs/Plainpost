package actionpolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// The Go readers of Protocol/mail-actions-v1. The Swift reader (MailActionsBridgeVectorTests) sends each case to these
// rules through the bridge (DebugMailActionVector → CaseExpect, agent-actions slice 5).

const family = "mail-actions-v1"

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

// entryOf reads a case's entry: a catalogue ID of this build, or an entry of a later slice written out, which must
// not shadow a catalogued one (so a vector can't drift from the generated catalogue).
func entryOf(t *testing.T, raw json.RawMessage) mailactionsv1.ActionCatalogEntry {
	t.Helper()
	var id string
	if json.Unmarshal(raw, &id) == nil {
		entry, ok := Entry(id)
		if !ok {
			t.Fatalf("entry %q is not in the catalogue; write it out", id)
		}
		return entry
	}
	var entry mailactionsv1.ActionCatalogEntry
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entry); err != nil {
		t.Fatalf("entry: %v", err)
	}
	if _, ok := Entry(entry.ID); ok {
		t.Fatalf("entry %q is in the catalogue; name it by ID", entry.ID)
	}
	return entry
}

func TestVectorMailActionValidate(t *testing.T) {
	result := contracttest.Run(t, family, "validate.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			JSON json.RawMessage `json:"json"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Accepted json.RawMessage `json:"accepted"`
			Refused  *struct {
				Reason string `json:"reason"`
				Field  string `json:"field"`
			} `json:"refused"`
		}
		c.DecodeExpect(t, &expect)
		action, err := Validate(in.JSON)
		if expect.Refused != nil {
			var got *ValidationError
			if !errors.As(err, &got) {
				t.Fatalf("accepted (%v), want %s %q", err, expect.Refused.Reason, expect.Refused.Field)
			}
			if got.Reason != expect.Refused.Reason || got.Field != expect.Refused.Field {
				t.Fatalf("refused %s %q (%v), want %s %q", got.Reason, got.Field, got, expect.Refused.Reason, expect.Refused.Field)
			}
			return
		}
		if err != nil {
			t.Fatalf("refused: %v", err)
		}
		if encoded := mustMarshal(t, action); !jsonEqual(t, encoded, expect.Accepted) {
			t.Fatalf("encoded %s\nwant %s", encoded, expect.Accepted)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no validate case ran")
	}
}

func TestVectorMailActionPolicy(t *testing.T) {
	result := contracttest.Run(t, family, "policy.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Entry   json.RawMessage `json:"entry"`
			Actor   Actor           `json:"actor"`
			Grant   *Grant          `json:"grant"`
			Context Context         `json:"context"`
			Facts   Facts           `json:"facts"`
			Now     *time.Time      `json:"now"`
		}
		c.DecodeInput(t, &in)
		var expect json.RawMessage
		c.DecodeExpect(t, &expect)
		input := Input{Entry: entryOf(t, in.Entry), Actor: in.Actor, Grant: in.Grant, Context: in.Context, Facts: in.Facts}
		if in.Now != nil {
			input.Now = *in.Now
		} else if in.Grant != nil {
			t.Fatal("a case with a grant needs now")
		}
		if got := mustMarshal(t, Decide(input)); !jsonEqual(t, got, expect) {
			t.Fatalf("decided %s\nwant %s", got, expect)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no policy case ran")
	}
}

func TestVectorMailActionUndo(t *testing.T) {
	result := contracttest.Run(t, family, "undo.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Action json.RawMessage `json:"action"`
			Before Before          `json:"before"`
			Now    time.Time       `json:"now"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Inverse   json.RawMessage `json:"inverse"`
			ExpiresAt *time.Time      `json:"expiresAt"`
			Error     string          `json:"error"`
		}
		c.DecodeExpect(t, &expect)
		action, err := Validate(in.Action)
		if err != nil {
			t.Fatalf("the case's action is invalid: %v", err)
		}
		undo, err := Inverse(action, in.Before, in.Now)
		if expect.Error != "" {
			if expect.Error != "missing_role" || !errors.Is(err, ErrMissingRole) {
				t.Fatalf("got %+v, %v; want error %s", undo, err, expect.Error)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := mustMarshal(t, undo.Inverse); !jsonEqual(t, got, expect.Inverse) {
			t.Fatalf("inverse %s\nwant %s", got, expect.Inverse)
		}
		if !undo.ExpiresAt.Equal(*expect.ExpiresAt) {
			t.Fatalf("expires %s, want %s", undo.ExpiresAt, expect.ExpiresAt)
		}
		// Every inverse is itself a valid action.
		for _, inverse := range undo.Inverse {
			if _, err := Validate(mustMarshal(t, inverse)); err != nil {
				t.Fatalf("inverse %s is invalid: %v", mustMarshal(t, inverse), err)
			}
		}
	})
	if result.Ran == 0 {
		t.Fatal("no undo case ran")
	}
}

func TestVectorMailActionTaint(t *testing.T) {
	result := contracttest.Run(t, family, "taint.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Actor   Actor `json:"actor"`
			Tainted bool  `json:"tainted"`
			Steps   []struct {
				Entry  json.RawMessage `json:"entry"`
				Status ResultStatus    `json:"status"`
			} `json:"steps"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Steps []struct {
				Untrusted bool `json:"untrusted"`
				Tainted   bool `json:"tainted"`
			} `json:"steps"`
		}
		c.DecodeExpect(t, &expect)
		if len(expect.Steps) != len(in.Steps) {
			t.Fatalf("%d steps, %d expects", len(in.Steps), len(expect.Steps))
		}
		tainted := in.Tainted
		for i, step := range in.Steps {
			untrusted := ResultUntrusted(entryOf(t, step.Entry), step.Status)
			tainted = RunTainted(tainted, in.Actor, untrusted)
			if want := expect.Steps[i]; untrusted != want.Untrusted || tainted != want.Tainted {
				t.Fatalf("step %d: untrusted %v tainted %v, want %v %v", i, untrusted, tainted, want.Untrusted, want.Tainted)
			}
		}
	})
	if result.Ran == 0 {
		t.Fatal("no taint case ran")
	}
}
