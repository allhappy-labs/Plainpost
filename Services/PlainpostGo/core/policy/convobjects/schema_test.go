package convobjects

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The envelope's hand-written checks follow Protocol/conversation-objects-v1/conversation-object.schema.json: its
// members, the patterns codegen doesn't emit, and one <kind>Payload $def per kind of v1.
func TestEnvelopeFollowsSchema(t *testing.T) {
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "conversation-objects-v1", "conversation-object.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs map[string]struct {
			Pattern  string   `json:"pattern"`
			Required []string `json:"required"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	for name, pattern := range patterns {
		if got := schema.Defs[name].Pattern; got != pattern {
			t.Fatalf("$defs/%s pattern %q, the Go code checks %q", name, got, pattern)
		}
	}
	if !reflect.DeepEqual(schema.Defs["object"].Required, objectFields) {
		t.Fatalf("object members %v, the Go code decodes %v", schema.Defs["object"].Required, objectFields)
	}
	if !reflect.DeepEqual(schema.Defs["write"].Required, writeFields) {
		t.Fatalf("write members %v, the Go code decodes %v", schema.Defs["write"].Required, writeFields)
	}
	var payloadDefs, kindDefs []string
	for name := range schema.Defs {
		if strings.HasSuffix(name, "Payload") {
			payloadDefs = append(payloadDefs, name)
		}
	}
	for kind := range kinds {
		parts := strings.Split(kind, "_")
		for i := 1; i < len(parts); i++ {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
		kindDefs = append(kindDefs, strings.Join(parts, "")+"Payload")
	}
	sort.Strings(payloadDefs)
	sort.Strings(kindDefs)
	if !reflect.DeepEqual(payloadDefs, kindDefs) {
		t.Fatalf("schema payloads %v, kinds %v", payloadDefs, kindDefs)
	}
}
