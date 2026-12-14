// Package wiretest reads Protocol/node-calendar-v1's fixture for the codec's
// own readers (core/calendar/wire) and for the Node's route-body reader
// (internal/node/clientapi): the case shape, the byte expansions and each
// fixture family's codec target.
package wiretest

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
)

// Expansion is one ordered byte expansion of a case's wire.
type Expansion struct {
	Token     string `json:"token"`
	Unit      string `json:"unit"`
	UnitHex   string `json:"unitHex"`
	Count     int    `json:"count"`
	Separator string `json:"separator"`
}

// Case is one protocol-v1.json case.
type Case struct {
	Name      string      `json:"name"`
	Family    string      `json:"family"`
	Expect    string      `json:"expect"`
	Reason    string      `json:"reason"`
	Wire      string      `json:"wire"`
	Expand    []Expansion `json:"expand"`
	Canonical bool        `json:"canonical"`
}

// Expand applies the fixture's ordered byte expansions.
func Expand(t testing.TB, c Case) []byte {
	t.Helper()
	raw := []byte(c.Wire)
	for _, e := range c.Expand {
		unit := []byte(e.Unit)
		if e.UnitHex != "" {
			decoded, err := hex.DecodeString(e.UnitHex)
			if err != nil {
				t.Fatal(err)
			}
			unit = decoded
		}
		var joined bytes.Buffer
		for i := 0; i < e.Count; i++ {
			if i > 0 {
				joined.WriteString(e.Separator)
			}
			joined.Write(bytes.ReplaceAll(unit, []byte("{i}"), []byte(fmt.Sprintf("%05d", i))))
		}
		raw = bytes.ReplaceAll(raw, []byte(e.Token), joined.Bytes())
	}
	return raw
}

// Target names a fixture family's kind ("" for the untagged receipt) and a
// fresh value to decode it into; a nil value means the family has no codec.
// The table is wire.FamilyTarget, which the core's DebugCalendarWireCheck
// shares.
func Target(name string) (string, any) { return wire.FamilyTarget(name) }
