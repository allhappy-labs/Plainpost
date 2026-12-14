package wire_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire/wiretest"
)

func TestCalendarReceiptCodec(t *testing.T) {
	raw := []byte(`{"operationID":"op-1","owner":"email","calendar":"confirmed","delivery":"pending","code":"","eventID":"e1","revision":"r2"}`)
	var receipt wire.CalendarReceipt
	if err := wire.DecodeCalendarJSON(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Calendar != "confirmed" || receipt.Delivery != "pending" {
		t.Fatal("step states collapsed")
	}
	for _, bad := range []string{strings.Replace(string(raw), "{", `{"code":"duplicate",`, 1), strings.Replace(string(raw), "{", `{"secret":true,`, 1)} {
		if wire.DecodeCalendarJSON([]byte(bad), &receipt) == nil {
			t.Fatal("accepted open JSON")
		}
	}
	encoded, err := wire.EncodeCalendarJSON(receipt)
	if err != nil || !json.Valid(encoded) {
		t.Fatal(err)
	}
}

func TestCalendarSharedVectors(t *testing.T) {
	raw, err := os.ReadFile("../../../../../Protocol/node-calendar-v1/fixtures/protocol-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Families map[string]string
		Failures map[string]string
	}
	if err = json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Families) != 23 {
		t.Fatalf("fixture count=%d", len(vectors.Families))
	}
	for name, raw := range vectors.Families {
		t.Run(name, func(t *testing.T) {
			kind, value := wiretest.Target(name)
			if value == nil {
				t.Fatal("fixture family has no codec")
			}
			decode := func(raw string) error {
				if kind == "" {
					return wire.DecodeCalendarJSON([]byte(raw), value)
				}
				return wire.DecodeFamily([]byte(raw), kind, value)
			}
			if err := decode(raw); err != nil {
				t.Fatal(err)
			}
			var encoded []byte
			var err error
			if kind == "" {
				encoded, err = wire.EncodeCalendarJSON(value)
			} else {
				encoded, err = wire.EncodeFamily(kind, value)
			}
			if err != nil || string(encoded) != raw {
				t.Fatal("canonical bytes differ", err)
			}
			for _, suffix := range []string{"UnknownField", "DuplicateField", "MissingNullable", "MissingUnknown"} {
				if _, ok := vectors.Failures[name+suffix]; !ok && (suffix == "MissingNullable" || suffix == "MissingUnknown") {
					continue
				}
				if err := decode(vectors.Failures[name+suffix]); err == nil {
					t.Fatal("negative fixture accepted", suffix)
				}
			}
		})
	}
}
func TestCalendarCodecRejectsUnsafeCountersAndClosedStates(t *testing.T) {
	for _, raw := range []string{
		`{"operationID":"op","owner":"email","calendar":"success","delivery":"pending","code":"","eventID":"e","revision":"r"}`,
		`{"operationID":"op","owner":"smtp","calendar":"confirmed","delivery":"pending","code":"","eventID":"e","revision":"r"}`,
	} {
		var receipt wire.CalendarReceipt
		if wire.DecodeCalendarJSON([]byte(raw), &receipt) == nil {
			t.Fatal("invalid closed enum accepted")
		}
	}
	var command wire.CalendarDisconnectCommand
	if wire.DecodeCalendarJSON([]byte(`{"operationID":"op","connectionID":"c","expectedGeneration":9007199254740992}`), &command) == nil {
		t.Fatal("unsafe counter accepted")
	}
}
