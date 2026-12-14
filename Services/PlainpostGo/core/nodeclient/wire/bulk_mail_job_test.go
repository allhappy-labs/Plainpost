package wire

import (
	"encoding/json"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Go device reader of platform-v1.json's bulk mail job families (#46): the request it sends and the answer it reads.
func TestVectorPlatformBulkMailJob(t *testing.T) {
	var file struct {
		Vectors []struct{ Family, Expect, Reader, JSON, Note string }
	}
	if err := json.Unmarshal(protocolFile(t, "platform-v1.json"), &file); err != nil {
		t.Fatal(err)
	}
	requests, results := 0, 0
	for index, vector := range file.Vectors {
		switch vector.Family {
		case "bulkMailJobReadRequest":
			if vector.Expect != "valid" {
				continue
			}
			requests++
			var w struct{ JobID, Kind, LogicalMailboxID string }
			if err := json.Unmarshal([]byte(vector.JSON), &w); err != nil {
				t.Fatal(err)
			}
			logical, err := identity.ParseLogicalMailboxID(w.LogicalMailboxID)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := EncodeBulkMailJobRead(logical, w.JobID); err != nil || string(got) != vector.JSON {
				t.Errorf("vector %d: encodes %s (%v), want %s", index, got, err, vector.JSON)
			}
		case "bulkMailJobResult":
			results++
			_, err := DecodeBulkMailJob([]byte(vector.JSON))
			if got := map[bool]string{true: "valid", false: "invalid"}[err == nil]; got != vector.Expect {
				t.Errorf("vector %d %s: %s (%v), want %s", index, vector.JSON, got, err, vector.Expect)
			}
		}
	}
	if requests == 0 || results < 4 {
		t.Fatalf("bulk mail job vectors: %d requests, %d results", requests, results)
	}
	if _, err := EncodeBulkMailJobRead(identity.LogicalMailboxID{}, ".."); err == nil {
		t.Fatal("encoded a job ID the schema refuses")
	}
}
