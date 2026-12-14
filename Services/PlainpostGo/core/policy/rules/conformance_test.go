package rules

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

type vectorFile struct {
	Kind             string `json:"kind"`
	SchemaVersion    int    `json:"schemaVersion"`
	StableAccountIDs []struct {
		Email     string `json:"email"`
		AccountID string `json:"accountID"`
	} `json:"stableAccountIDs"`
	Records []struct {
		Name      string          `json:"name"`
		Valid     bool            `json:"valid"`
		Record    json.RawMessage `json:"record"`
		Canonical string          `json:"canonical"`
	} `json:"records"`
	Evaluations []struct {
		Name      string `json:"name"`
		AccountID string `json:"accountID"`
		Message   struct {
			From         string   `json:"from"`
			To           []string `json:"to"`
			CC           []string `json:"cc"`
			Subject      string   `json:"subject"`
			RFCMessageID string   `json:"rfcMessageID"`
			InReplyTo    string   `json:"inReplyTo"`
			References   []string `json:"references"`
		} `json:"message"`
		Rules  []json.RawMessage `json:"rules"`
		Expect struct {
			Actions        []string `json:"actions"`
			MatchedRuleIDs []string `json:"matchedRuleIDs"`
		} `json:"expect"`
	} `json:"evaluations"`
}

func loadVectors(t *testing.T) vectorFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "mail-rules-v1", "fixtures", "rules-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors vectorFile
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if vectors.Kind != "mail-rules-v1.vectors" || vectors.SchemaVersion != 1 {
		t.Fatalf("unexpected vector file %q v%d", vectors.Kind, vectors.SchemaVersion)
	}
	return vectors
}

func TestStableAccountIDv1Vectors(t *testing.T) {
	for _, vector := range loadVectors(t).StableAccountIDs {
		if got := StableAccountIDv1(vector.Email); got != vector.AccountID {
			t.Errorf("StableAccountIDv1(%q) = %q, want %q", vector.Email, got, vector.AccountID)
		}
	}
}

func TestRecordVectors(t *testing.T) {
	for _, vector := range loadVectors(t).Records {
		rule, err := DecodeRecord(vector.Record)
		if vector.Valid && err != nil {
			t.Errorf("%s: DecodeRecord() = %v, want valid", vector.Name, err)
		}
		if !vector.Valid && err == nil {
			t.Errorf("%s: DecodeRecord() accepted an invalid record", vector.Name)
		}
		if vector.Valid && err == nil {
			// The canonical form is what Swift writes after normalizing: both
			// sides must read it as the same rule as the original.
			canonical, canonicalErr := DecodeRecord([]byte(vector.Canonical))
			if canonicalErr != nil || !reflect.DeepEqual(canonical, rule) {
				t.Errorf("%s: canonical form decodes to %+v (%v), want %+v", vector.Name, canonical, canonicalErr, rule)
			}
			// And writes it byte for byte, as MailRuleConformanceTests pins MailRuleRecordV1.encode (P6-u2's
			// EncodeRecord: the core stores and uploads these bytes).
			if vector.Canonical != "" {
				if encoded, err := EncodeRecord(rule); err != nil || string(encoded) != vector.Canonical {
					t.Errorf("%s: EncodeRecord() = %s (%v), want %s", vector.Name, encoded, err, vector.Canonical)
				}
			}
		}
	}
}

func TestEvaluationVectors(t *testing.T) {
	for _, vector := range loadVectors(t).Evaluations {
		var rules []Rule
		for _, raw := range vector.Rules {
			rule, err := DecodeRecord(raw)
			if err != nil {
				t.Fatalf("%s: rule did not decode: %v", vector.Name, err)
			}
			rules = append(rules, rule)
		}
		message := Message{
			From: vector.Message.From, To: vector.Message.To, CC: vector.Message.CC, Subject: vector.Message.Subject,
			RFCMessageID: vector.Message.RFCMessageID, References: vector.Message.References,
		}
		if vector.Message.InReplyTo != "" {
			message.InReplyTo = []string{vector.Message.InReplyTo}
		}
		result := Evaluate(message, vector.AccountID, rules)
		actions := make([]string, 0, len(result.Actions))
		for _, action := range result.Actions {
			actions = append(actions, string(action))
		}
		if !slices.Equal(actions, vector.Expect.Actions) {
			t.Errorf("%s: actions = %v, want %v", vector.Name, actions, vector.Expect.Actions)
		}
		if !slices.Equal(result.MatchedRuleIDs, vector.Expect.MatchedRuleIDs) && !(len(result.MatchedRuleIDs) == 0 && len(vector.Expect.MatchedRuleIDs) == 0) {
			t.Errorf("%s: matched = %v, want %v", vector.Name, result.MatchedRuleIDs, vector.Expect.MatchedRuleIDs)
		}
	}
}
