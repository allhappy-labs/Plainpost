package wire_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire/wiretest"
)

const calendarProtocolRoot = "../../../../../Protocol/node-calendar-v1/"

// calendarContractDecode is wire.CheckFamily, the path the core's
// DebugCalendarWireCheck answers the Swift reader through (P7-b1), so both
// reports come from one decode.
func calendarContractDecode(family string, raw []byte) ([]byte, error) {
	return wire.CheckFamily(family, raw)
}

// TestCalendarContractVectors proves the Go codec's accept/reject decision and
// canonical bytes for every shared node-calendar-v1 vector. The contract runner
// compares the emitted digest list with the Swift codec's list.
func TestCalendarContractVectors(t *testing.T) {
	fixture, err := os.ReadFile(calendarProtocolRoot + "fixtures/protocol-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Cases []wiretest.Case `json:"cases"`
	}
	if err := json.Unmarshal(fixture, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Cases) < 1000 {
		t.Fatalf("contract vector corpus unexpectedly small: %d", len(vectors.Cases))
	}
	var report strings.Builder
	failures := 0
	for _, c := range vectors.Cases {
		raw := wiretest.Expand(t, c)
		canonical, err := calendarContractDecode(c.Family, raw)
		got := "accept"
		if err != nil {
			got = "reject"
		}
		line := c.Name + "\t" + got
		if err == nil {
			sum := sha256.Sum256(canonical)
			line += fmt.Sprintf("\t%x\t%d", sum, len(canonical))
		}
		report.WriteString(line + "\n")
		switch {
		case got != c.Expect:
			failures++
			t.Errorf("%s: got %s, want %s (%s): %v", c.Name, got, c.Expect, c.Reason, err)
		case got == "accept" && c.Canonical && !bytes.Equal(canonical, raw):
			failures++
			t.Errorf("%s: canonical bytes differ (%s)", c.Name, c.Reason)
		}
		if failures > 40 {
			t.Fatal("too many contract vector failures")
		}
	}
	if path := os.Getenv("PLAINPOST_CALENDAR_VECTOR_OUTPUT"); path != "" {
		if err := os.WriteFile(path, []byte(report.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// The codec embeds an exact copy of the authoritative closed schema.
func TestCalendarEmbeddedSchemaMatchesProtocol(t *testing.T) {
	authoritative, err := os.ReadFile(calendarProtocolRoot + "node-calendar.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(authoritative, wire.SchemaJSONForTest) {
		t.Fatal("core/calendar/wire/calendar_schema.json differs from Protocol/node-calendar-v1/node-calendar.schema.json")
	}
}
