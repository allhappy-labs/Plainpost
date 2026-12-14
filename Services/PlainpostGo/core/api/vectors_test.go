package api_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorCoreAPIMessages decodes each case of Protocol/core-api-v1/fixtures/messages.json into the
// generated type it names, re-encodes it and compares the JSON values. The Swift twin is
// Tests/PlainpostProtocolTypesTests/CoreAPIV1VectorTests.swift.
func TestVectorCoreAPIMessages(t *testing.T) {
	result := contracttest.Run(t, "core-api-v1", "messages.json", func(t *testing.T, c contracttest.Case) {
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
	case "Config":
		return decodeEncode[api.Config](raw)
	case "RequestEnvelope":
		return decodeEncode[api.RequestEnvelope](raw)
	case "ResponseEnvelope":
		return decodeEncode[api.ResponseEnvelope](raw)
	case "EventEnvelope":
		return decodeEncode[api.EventEnvelope](raw)
	case "HostRequest":
		return decodeEncode[api.HostRequest](raw)
	case "HostResponse":
		return decodeEncode[api.HostResponse](raw)
	case "MailRuleRecord":
		return decodeEncode[api.MailRuleRecord](raw)
	}
	panic("messages.json names a type this test doesn't map: " + typeName)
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
