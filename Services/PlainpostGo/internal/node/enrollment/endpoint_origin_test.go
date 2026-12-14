package enrollment

import (
	"encoding/json"
	"os"
	"testing"
)

// originVectorsPath is the vector file Go, Swift and the provisioning script
// share. The test fails, never skips, when it is missing.
const originVectorsPath = "../../../../../Protocol/node-sync-v1/fixtures/origin-v1.json"

func TestCanonicalEndpointOriginVectors(t *testing.T) {
	wire, err := os.ReadFile(originVectorsPath)
	if err != nil {
		t.Fatalf("read origin vectors: %v", err)
	}
	var vectors struct {
		Accept []struct {
			Input     string `json:"input"`
			Canonical string `json:"canonical"`
		} `json:"accept"`
		Reject []string `json:"reject"`
	}
	if err := json.Unmarshal(wire, &vectors); err != nil {
		t.Fatalf("decode origin vectors: %v", err)
	}
	if len(vectors.Accept) == 0 || len(vectors.Reject) == 0 {
		t.Fatal("origin vectors are empty")
	}
	for _, vector := range vectors.Accept {
		got, err := CanonicalEndpoint(vector.Input)
		if err != nil || got != vector.Canonical {
			t.Errorf("CanonicalEndpoint(%q) = %q, %v; want %q", vector.Input, got, err, vector.Canonical)
		}
	}
	for _, input := range vectors.Reject {
		if got, err := CanonicalEndpoint(input); err == nil {
			t.Errorf("CanonicalEndpoint(%q) = %q, want an error", input, got)
		}
	}
}
