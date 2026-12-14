package provider

import (
	"reflect"
	"testing"
)

func TestParseCopyUID(t *testing.T) {
	code := parseCopyUID([]string{"* 3 EXPUNGE", "* OK [COPYUID 38505 304,319:320 3956:3958] Done"})
	if code.validity != 38505 || !reflect.DeepEqual(code.source, []uint32{304, 319, 320}) || !reflect.DeepEqual(code.destination, []uint32{3956, 3957, 3958}) {
		t.Fatalf("parsed %+v", code)
	}
	for raw, want := range map[string]string{"304": "3956", "320": "3958", "999": ""} {
		if got := code.destinationOf(raw, 38505); got != want {
			t.Fatalf("destinationOf(%s) = %q, want %q", raw, got, want)
		}
	}
	if got := code.destinationOf("304", 1); got != "" {
		t.Fatalf("another UIDVALIDITY answered %q", got)
	}
	if got := code.destinationOf("304", 0); got != "3956" {
		t.Fatalf("unbound UIDVALIDITY answered %q", got)
	}
	// A range written high to low runs low to high.
	if code := parseCopyUID([]string{"* OK [copyuid 7 5:4 11:10]"}); !reflect.DeepEqual(code.source, []uint32{4, 5}) || code.destinationOf("5", 7) != "11" {
		t.Fatalf("reversed ranges %+v", code)
	}
	for _, lines := range [][]string{
		nil,
		{"* OK done"},
		{"* OK [COPYUID 1 1:2 5]"},        // sets of different lengths
		{"* OK [COPYUID 0 1 5]"},          // no UIDVALIDITY
		{"* OK [COPYUID 1 * 5]"},          // a wildcard
		{"* OK [COPYUID 1 1 5"},           // unterminated
		{"* OK [COPYUID 1 1:99999999 5]"}, // past the bound
	} {
		if code := parseCopyUID(lines); code.validity != 0 || code.destinationOf("1", 0) != "" {
			t.Fatalf("%q parsed %+v", lines, code)
		}
	}
}
