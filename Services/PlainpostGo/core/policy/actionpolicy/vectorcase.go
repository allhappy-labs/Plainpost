package actionpolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// CaseExpect answers one Protocol/mail-actions-v1 case's input through these rules: the expect the case should
// carry, as JSON. It is what core-api-v1's DebugMailActionVector answers, so the Swift reader of the family checks the
// core's rules through the bridge on macOS and iOS (agent-actions slice 5); TestCaseExpectMatchesEveryFixture holds it
// to the Go readers' fixtures. file is validate, policy, undo or taint. An input the readers would refuse (an entry
// not in this build's catalogue named by ID, a catalogued one written out, an invalid undo action, a grant without
// now) is an error.
func CaseExpect(file string, input []byte) (json.RawMessage, error) {
	switch file {
	case "validate":
		return validateCase(input)
	case "policy":
		return policyCase(input)
	case "undo":
		return undoCase(input)
	case "taint":
		return taintCase(input)
	}
	return nil, fmt.Errorf("mail-actions-v1 has no fixture %q", file)
}

func decodeCase(input []byte, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into)
}

func validateCase(input []byte) (json.RawMessage, error) {
	var in struct {
		JSON json.RawMessage `json:"json"`
	}
	if err := decodeCase(input, &in); err != nil {
		return nil, err
	}
	action, err := Validate(in.JSON)
	var refusal *ValidationError
	switch {
	case errors.As(err, &refusal):
		refused := map[string]string{"reason": refusal.Reason}
		if refusal.Field != "" {
			refused["field"] = refusal.Field
		}
		return json.Marshal(map[string]any{"refused": refused})
	case err != nil:
		return nil, err
	}
	return json.Marshal(map[string]any{"accepted": action})
}

// CaseEntry reads a case's entry: a catalogue ID of this build, or an entry of a later slice written out, which must
// not shadow a catalogued one (so a vector can't drift from the generated catalogue).
func CaseEntry(raw json.RawMessage) (mailactionsv1.ActionCatalogEntry, error) {
	var id string
	if json.Unmarshal(raw, &id) == nil {
		entry, ok := Entry(id)
		if !ok {
			return entry, fmt.Errorf("entry %q is not in the catalogue; write it out", id)
		}
		return entry, nil
	}
	var entry mailactionsv1.ActionCatalogEntry
	if err := decodeCase(raw, &entry); err != nil {
		return entry, fmt.Errorf("entry: %w", err)
	}
	if _, ok := Entry(entry.ID); ok {
		return entry, fmt.Errorf("entry %q is in the catalogue; name it by ID", entry.ID)
	}
	return entry, nil
}

func policyCase(input []byte) (json.RawMessage, error) {
	var in struct {
		Entry   json.RawMessage `json:"entry"`
		Actor   Actor           `json:"actor"`
		Grant   *Grant          `json:"grant"`
		Context Context         `json:"context"`
		Facts   Facts           `json:"facts"`
		Now     *time.Time      `json:"now"`
	}
	if err := decodeCase(input, &in); err != nil {
		return nil, err
	}
	entry, err := CaseEntry(in.Entry)
	if err != nil {
		return nil, err
	}
	decided := Input{Entry: entry, Actor: in.Actor, Grant: in.Grant, Context: in.Context, Facts: in.Facts}
	if in.Now != nil {
		decided.Now = *in.Now
	} else if in.Grant != nil {
		return nil, errors.New("a case with a grant needs now")
	}
	return json.Marshal(Decide(decided))
}

func undoCase(input []byte) (json.RawMessage, error) {
	var in struct {
		Action json.RawMessage `json:"action"`
		Before Before          `json:"before"`
		Now    time.Time       `json:"now"`
	}
	if err := decodeCase(input, &in); err != nil {
		return nil, err
	}
	action, err := Validate(in.Action)
	if err != nil {
		return nil, fmt.Errorf("the case's action is invalid: %w", err)
	}
	undo, err := Inverse(action, in.Before, in.Now)
	if errors.Is(err, ErrMissingRole) {
		return json.Marshal(map[string]string{"error": "missing_role"})
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"inverse": undo.Inverse, "expiresAt": undo.ExpiresAt.Format(time.RFC3339)})
}

func taintCase(input []byte) (json.RawMessage, error) {
	var in struct {
		Actor   Actor `json:"actor"`
		Tainted bool  `json:"tainted"`
		Steps   []struct {
			Entry  json.RawMessage `json:"entry"`
			Status ResultStatus    `json:"status"`
		} `json:"steps"`
	}
	if err := decodeCase(input, &in); err != nil {
		return nil, err
	}
	type step struct {
		Untrusted bool `json:"untrusted"`
		Tainted   bool `json:"tainted"`
	}
	steps := make([]step, 0, len(in.Steps))
	tainted := in.Tainted
	for _, s := range in.Steps {
		entry, err := CaseEntry(s.Entry)
		if err != nil {
			return nil, err
		}
		untrusted := ResultUntrusted(entry, s.Status)
		tainted = RunTainted(tainted, in.Actor, untrusted)
		steps = append(steps, step{Untrusted: untrusted, Tainted: tainted})
	}
	return json.Marshal(map[string]any{"steps": steps})
}
