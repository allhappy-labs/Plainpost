package codegenselftest_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/codegenselftest"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/codegenselftestactions"
)

// TestVectorCodegenSelftest decodes each case of Protocol/codegen-selftest-v1/fixtures/roundtrip.json into the
// generated type it names, re-encodes it and compares the JSON values. The Swift twin is
// Tests/PlainpostProtocolTypesTests/CodegenSelftestVectorTests.swift.
func TestVectorCodegenSelftest(t *testing.T) {
	result := contracttest.Run(t, "codegen-selftest-v1", "roundtrip.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			Type string          `json:"type"`
			JSON json.RawMessage `json:"json"`
		}
		var expect struct {
			JSON     json.RawMessage `json:"json"`
			Rejected bool            `json:"rejected"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		encoded, err := roundTrip(input.Type, input.JSON)
		if expect.Rejected {
			if err == nil {
				t.Fatalf("[%s] decoded %s, want an error; re-encoded %s", c.ID, input.JSON, encoded)
			}
			return
		}
		if err != nil {
			t.Fatalf("[%s] %v", c.ID, err)
		}
		if !sameJSON(t, encoded, expect.JSON) {
			t.Fatalf("[%s] re-encoded %s, want %s", c.ID, encoded, expect.JSON)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no cases ran")
	}
}

func roundTrip(typeName string, raw json.RawMessage) ([]byte, error) {
	switch typeName {
	case "Envelope":
		return decodeEncode[codegenselftest.Envelope](raw)
	case "Shape":
		return decodeEncode[codegenselftest.Shape](raw)
	case "Priority":
		return decodeEncode[codegenselftest.Priority](raw)
	case "Status":
		return decodeEncode[codegenselftest.Status](raw)
	case "Address":
		return decodeEncode[codegenselftest.Address](raw)
	case "Keywords":
		return decodeEncode[codegenselftest.Keywords](raw)
	case "Notice":
		return decodeEncode[codegenselftest.Notice](raw)
	case "Perform":
		return decodeEncode[codegenselftest.Perform](raw)
	}
	panic("roundtrip.json names a type this test doesn't map: " + typeName)
}

func decodeEncode[T any](raw json.RawMessage) ([]byte, error) {
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var left, right any
	if err := json.Unmarshal(a, &left); err != nil {
		t.Fatalf("re-encoded JSON doesn't parse: %v", err)
	}
	if err := json.Unmarshal(b, &right); err != nil {
		t.Fatalf("expected JSON doesn't parse: %v", err)
	}
	return reflect.DeepEqual(left, right)
}

// TestGeneratedEnumsListSchemaValues pins the enum helpers against the generated constants.
func TestGeneratedEnumsListSchemaValues(t *testing.T) {
	if got, want := codegenselftest.StatusValues(), []string{"draft", "queued", "sent", "delivery_failed"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("StatusValues() = %v, want %v", got, want)
	}
	for _, value := range codegenselftest.StatusValues() {
		if !codegenselftest.Status(value).Known() {
			t.Fatalf("Status(%q).Known() = false", value)
		}
	}
	if codegenselftest.Priority("urgent").Known() {
		t.Fatal(`Priority("urgent").Known() = true`)
	}
	if codegenselftest.EnvelopeRetryAttemptsMaximum != 10 || codegenselftest.LabelMaxUTF8Bytes != 128 {
		t.Fatal("bound constants don't match selftest.schema.json")
	}
}

// TestVectorCodegenSelftestCatalog checks the action catalogue generated from actions.schema.json's
// x-plainpost-action annotations against Protocol/codegen-selftest-v1/fixtures/catalog.json. The Swift twin is
// CodegenSelftestVectorTests.testCatalogVectors.
func TestVectorCodegenSelftestCatalog(t *testing.T) {
	result := contracttest.Run(t, "codegen-selftest-v1", "catalog.json", func(t *testing.T, c contracttest.Case) {
		var expect struct {
			Entries json.RawMessage `json:"entries"`
		}
		c.DecodeExpect(t, &expect)
		encoded, err := json.Marshal(codegenselftestactions.Catalog())
		if err != nil {
			t.Fatalf("[%s] %v", c.ID, err)
		}
		if !sameJSON(t, encoded, expect.Entries) {
			t.Fatalf("[%s] Catalog() encodes as %s, want %s", c.ID, encoded, expect.Entries)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no cases ran")
	}
}

// TestCatalogIsAFreshSlice pins that a caller can't change the catalogue another caller sees.
func TestCatalogIsAFreshSlice(t *testing.T) {
	first := codegenselftestactions.Catalog()
	first[0].ID = "changed"
	first[1].Qualifiers[0] = codegenselftestactions.ActionReadQualifierAttachments
	again := codegenselftestactions.Catalog()
	if again[0].ID != "mail.archive" || again[1].Qualifiers[0] != codegenselftestactions.ActionReadQualifierBody {
		t.Fatalf("Catalog() returned shared state: %+v", again[:2])
	}
}

// TestForwardCompatibleUnionKeepsUnknownKind pins the Go shape of an unknown variant: its kind and its JSON, and
// that the known variants stay unset.
func TestForwardCompatibleUnionKeepsUnknownKind(t *testing.T) {
	var notice codegenselftest.Notice
	if err := json.Unmarshal([]byte(`{"kind": "poll", "question": "Lunch?"}`), &notice); err != nil {
		t.Fatal(err)
	}
	if notice.Unknown == nil || notice.Unknown.Kind != "poll" || notice.Mention != nil || notice.Reminder != nil {
		t.Fatalf("decoded %+v, want only Unknown with kind poll", notice)
	}
	if !sameJSON(t, notice.Unknown.Raw, []byte(`{"kind":"poll","question":"Lunch?"}`)) {
		t.Fatalf("Unknown.Raw = %s", notice.Unknown.Raw)
	}
	// Decoding a known kind into a value that held an unknown one clears it.
	if err := json.Unmarshal([]byte(`{"kind": "mention", "by": {"mailbox": "ann@example.com"}}`), &notice); err != nil {
		t.Fatal(err)
	}
	if notice.Unknown != nil || notice.Mention == nil {
		t.Fatalf("decoded %+v, want only Mention", notice)
	}
	if _, err := json.Marshal(codegenselftest.Notice{}); err == nil {
		t.Fatal("encoding a Notice with no variant set succeeded")
	}
}
