package notifyfilter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type vectors struct {
	Kind      string                     `json:"kind"`
	Records   map[string]json.RawMessage `json:"records"`
	Canonical []struct {
		Input  string `json:"input"`
		Output string `json:"output"`
	} `json:"canonical"`
	ReplyOrForward []struct {
		Subject string `json:"subject"`
		Output  bool   `json:"output"`
	} `json:"replyOrForward"`
	Classify []struct {
		From            string `json:"from"`
		Subject         string `json:"subject"`
		Preview         string `json:"preview"`
		ListUnsubscribe bool   `json:"listUnsubscribe"`
		PrecedenceBulk  bool   `json:"precedenceBulk"`
		AutoSubmitted   bool   `json:"autoSubmitted"`
		Category        string `json:"category"`
	} `json:"classify"`
	Alert []struct {
		Name            string  `json:"name"`
		Record          *string `json:"record"`
		Account         string  `json:"account"`
		From            string  `json:"from"`
		Subject         string  `json:"subject"`
		Preview         string  `json:"preview"`
		ListUnsubscribe bool    `json:"listUnsubscribe"`
		Alert           bool    `json:"alert"`
	} `json:"alert"`
}

// The iPhone's tests run the same file
// (Tests/PlainpostAccountProtocolTests/NotificationMailFilterConformanceTests.swift).
func loadVectors(t *testing.T) vectors {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-notification-v1", "fixtures", "mail-filter-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if v.Kind != "node-notification-v1.mail-filter-vectors" {
		t.Fatalf("kind = %q", v.Kind)
	}
	return v
}

func TestCanonicalVectors(t *testing.T) {
	for _, vector := range loadVectors(t).Canonical {
		if got := Canonical(vector.Input); got != vector.Output {
			t.Errorf("Canonical(%q) = %q, want %q", vector.Input, got, vector.Output)
		}
	}
}

func TestReplyOrForwardVectors(t *testing.T) {
	for _, vector := range loadVectors(t).ReplyOrForward {
		if got := IsReplyOrForward(vector.Subject); got != vector.Output {
			t.Errorf("IsReplyOrForward(%q) = %v, want %v", vector.Subject, got, vector.Output)
		}
	}
}

func TestClassifyVectors(t *testing.T) {
	for _, vector := range loadVectors(t).Classify {
		headers := map[string]string{}
		if vector.ListUnsubscribe {
			headers["List-Unsubscribe"] = "yes"
		}
		if vector.PrecedenceBulk {
			headers["Precedence"] = "bulk"
		}
		if vector.AutoSubmitted {
			headers["Auto-Submitted"] = "auto-generated"
		}
		if got := Classify(vector.From, vector.Subject, headers, vector.Preview); string(got) != vector.Category {
			t.Errorf("Classify(%q, %q) = %q, want %q", vector.From, vector.Subject, got, vector.Category)
		}
	}
}

func TestAlertVectors(t *testing.T) {
	v := loadVectors(t)
	for _, vector := range v.Alert {
		var record *Record
		if vector.Record != nil {
			payload, ok := v.Records[*vector.Record]
			if !ok {
				t.Fatalf("%s: no record %q", vector.Name, *vector.Record)
			}
			if decoded, err := Decode(payload); err == nil {
				record = &decoded
			}
		}
		facts := Facts{AccountAddress: vector.Account, FromAddress: vector.From, Subject: vector.Subject, Preview: vector.Preview, ListUnsubscribe: vector.ListUnsubscribe}
		if got := ShouldAlert(facts, record); got != vector.Alert {
			t.Errorf("%s: ShouldAlert = %v, want %v", vector.Name, got, vector.Alert)
		}
	}
}

func TestDecodeRefusesWhatThePhoneRefuses(t *testing.T) {
	v := loadVectors(t)
	for name, wantValid := range map[string]bool{"main": true, "extraFields": true, "unknownPolicy": false, "missingField": false, "nullAccounts": false, "notAnObject": false} {
		_, err := Decode(v.Records[name])
		if (err == nil) != wantValid {
			t.Errorf("Decode(%s) error = %v, want valid %v", name, err, wantValid)
		}
	}
	if _, err := Decode([]byte("not json")); err == nil {
		t.Error("Decode accepted malformed JSON")
	}
}

func TestLowercasedUsesFullMapping(t *testing.T) {
	if got := lowercased("İnvoice"); got != "i̇nvoice" {
		t.Errorf("lowercased = %q", got)
	}
}
