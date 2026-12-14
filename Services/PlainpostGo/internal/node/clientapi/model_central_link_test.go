package clientapi

import (
	"bytes"
	"testing"
)

// /v1/status carries the optional centralLink member (Batch 7) and only a
// valid one.
func TestStatusResultCarriesTheCentralLink(t *testing.T) {
	value := StatusResult{Revision: "1", State: "ready", Version: "v", Reachability: "ok", SyncLag: "none", Storage: "ok", Assignments: []DiscoveredMailbox{}, Backup: "verified", Endpoint: "https://node.example", UpdateStatus: "ready", CentralLink: []byte(`{"features":["push"],"state":"on"}`)}
	encoded, err := EncodeStatusResultV1(value)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoded, []byte(`"centralLink":{"features":["push"],"state":"on"}`)) {
		t.Fatalf("status = %s", encoded)
	}
	decoded, err := DecodeStatusResultV1(encoded)
	if err != nil || !bytes.Equal(decoded.CentralLink, value.CentralLink) {
		t.Fatalf("decoded = %s %v", decoded.CentralLink, err)
	}
	value.CentralLink = []byte(`{"features":["push"],"state":"maybe"}`)
	if _, err := EncodeStatusResultV1(value); err == nil {
		t.Fatal("invalid centralLink encoded")
	}
	value.CentralLink = nil
	encoded, _ = EncodeStatusResultV1(value)
	if bytes.Contains(encoded, []byte("centralLink")) {
		t.Fatal("status without a link names one")
	}
}
