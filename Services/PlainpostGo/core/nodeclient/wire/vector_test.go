package wire

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Go readers of node-sync-v1's status and capability vectors, as the device reads them: where a
// vector has a `reader` (the app's reading, Protocol/node-sync-v1/errors.md "Reader tolerance"), that is
// the expectation; else its `expect` (the strict codec's). Their Swift twins are NodeSyncPlatformCodec's
// and NodeSyncReaderToleranceTests' readers.

func protocolFile(t *testing.T, name string) []byte {
	t.Helper()
	dir, _ := os.Getwd()
	for {
		candidate := filepath.Join(dir, "Protocol", "node-sync-v1", "fixtures", name)
		if raw, err := os.ReadFile(candidate); err == nil {
			return raw
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no Protocol/node-sync-v1/fixtures/%s above the test", name)
		}
		dir = parent
	}
}

func TestVectorPlatformCapabilities(t *testing.T) {
	var file struct {
		Vectors []struct {
			Family, Expect, Reader, JSON, Note string
		}
	}
	if err := json.Unmarshal(protocolFile(t, "platform-v1.json"), &file); err != nil {
		t.Fatal(err)
	}
	ran := 0
	for index, vector := range file.Vectors {
		if vector.Family != "capabilities" {
			continue
		}
		ran++
		want := vector.Expect
		if vector.Reader != "" {
			want = vector.Reader
		}
		_, err := DecodeCapabilities([]byte(vector.JSON))
		if got := map[bool]string{true: "valid", false: "invalid"}[err == nil]; got != want {
			t.Errorf("vector %d %s: got %s, want %s", index, vector.JSON, got, want)
		}
		if err == nil && want == "valid" && vector.Expect == "valid" {
			decoded, _ := DecodeCapabilities([]byte(vector.JSON))
			if encoded, err := EncodeCapabilities(decoded); err != nil || string(encoded) != vector.JSON {
				t.Errorf("vector %d: re-encodes as %s (%v)", index, encoded, err)
			}
		}
	}
	if ran == 0 {
		t.Fatal("no capabilities vector")
	}
}

func TestVectorProtocolStatus(t *testing.T) {
	var file struct {
		Families      map[string]string
		ReaderVectors []struct {
			Name, Family, Expect, Reader, Reason, Wire string
		}
	}
	if err := json.Unmarshal(protocolFile(t, "protocol-v1.json"), &file); err != nil {
		t.Fatal(err)
	}
	if got := string(StatusRequest()); got != file.Families["statusRequest"] {
		t.Errorf("status request %s, want %s", got, file.Families["statusRequest"])
	}
	status, err := DecodeStatusResult([]byte(file.Families["statusResult"]))
	if err != nil || status.Revision != "2" || !status.Ready() || len(status.Assignments) != 1 || status.ProviderIdentity != "identity-001" ||
		status.Assignments[0].AuthorityEpoch == nil || *status.Assignments[0].AuthorityEpoch != 12 || status.Endpoint != "session-scoped" {
		t.Errorf("canonical status: %+v %v", status, err)
	}
	ran := 0
	for _, vector := range file.ReaderVectors {
		if vector.Family != "statusResult" {
			continue
		}
		ran++
		want := vector.Reader
		if want == "" {
			want = vector.Expect
		}
		result, err := DecodeStatusResult([]byte(vector.Wire))
		if got := map[bool]string{true: "accept", false: "reject"}[err == nil]; got != want {
			t.Errorf("%s (%s): got %s, want %s", vector.Name, vector.Reason, got, want)
			continue
		}
		switch vector.Name {
		case "statusResult.hosted":
			if result.Hosted == nil || result.Hosted.State != "paused" || result.Hosted.ErasesAt == nil {
				t.Errorf("%s: hosted %+v", vector.Name, result.Hosted)
			}
		case "statusResult.hostedUnknown":
			if result.Hosted == nil || !result.Hosted.Unknown() {
				t.Errorf("%s: hosted %+v", vector.Name, result.Hosted)
			}
		case "statusResult.hostedUnreadable":
			if result.Hosted != nil {
				t.Errorf("%s: an unreadable hosted member was kept", vector.Name)
			}
		case "statusResult.unknownState":
			if result.Ready() {
				t.Errorf("%s: an unknown state reads as ready", vector.Name)
			}
		}
	}
	if ran == 0 {
		t.Fatal("no statusResult reader vector")
	}
}

func TestStatusShapes(t *testing.T) {
	legacy, err := DecodeStatusResult([]byte(`{"kind":"node-sync.status-result.v1","revision":"0","state":"ready"}`))
	if err != nil || legacy.Version != "unknown" || legacy.Assignments != nil || legacy.Hosted != nil {
		t.Fatalf("legacy %+v %v", legacy, err)
	}
	for name, raw := range map[string]string{
		"legacy with providerIdentity": `{"kind":"node-sync.status-result.v1","providerIdentity":"x","revision":"0","state":"ready"}`,
		"no state":                     `{"kind":"node-sync.status-result.v1","revision":"0"}`,
		"revision not canonical":       `{"kind":"node-sync.status-result.v1","revision":"01","state":"ready"}`,
		"whitespace":                   `{"kind": "node-sync.status-result.v1","revision":"0","state":"ready"}`,
		"unsorted":                     `{"revision":"0","kind":"node-sync.status-result.v1","state":"ready"}`,
		"duplicate":                    `{"kind":"node-sync.status-result.v1","revision":"0","revision":"0","state":"ready"}`,
		"other kind":                   `{"kind":"node-sync.capabilities.v1","revision":"0","state":"ready"}`,
		"null known member":            `{"kind":"node-sync.status-result.v1","revision":"0","state":"ready","trustHead":null}`,
		"empty state":                  `{"kind":"node-sync.status-result.v1","revision":"0","state":""}`,
	} {
		if _, err := DecodeStatusResult([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	head, err := DecodeStatusResult([]byte(`{"kind":"node-sync.status-result.v1","revision":"3","state":"ready","trustHead":{"commitDigest":"` +
		strings.Repeat("A", 43) + `","epoch":"1","revision":"2"}}`))
	if err != nil || head.TrustHead == nil || head.TrustHead.Epoch != "1" {
		t.Fatalf("trust head %+v %v", head, err)
	}
	// A schedule with one of its members reads as no schedule; the hosted state stays.
	hosted, err := DecodeStatusResult([]byte(`{"hosted":{"eraseScheduledAt":"2026-11-30T00:00:00Z","state":"active"},"kind":"node-sync.status-result.v1","revision":"0","state":"ready"}`))
	if err != nil || hosted.Hosted == nil || hosted.Hosted.State != "active" || hosted.Hosted.EraseScheduledAt != nil {
		t.Fatalf("half schedule %+v %v", hosted.Hosted, err)
	}
	scheduled, err := DecodeStatusResult([]byte(`{"hosted":{"eraseScheduleReason":"start_over","eraseScheduledAt":"2026-11-30T00:00:00Z","state":"active"},"kind":"node-sync.status-result.v1","revision":"0","state":"ready"}`))
	if err != nil || scheduled.Hosted == nil || scheduled.Hosted.EraseScheduleReason != "start_over" || scheduled.Hosted.EraseScheduledAt == nil {
		t.Fatalf("schedule %+v %v", scheduled.Hosted, err)
	}
}

func TestCapabilitiesHas(t *testing.T) {
	capabilities, err := DecodeCapabilities([]byte(`{"features":["mail_deltas_wait.v1","mail_unread_counts.v1"],"kind":"node-sync.capabilities.v1"}`))
	if err != nil || !capabilities.Has(FeatureMailDeltasWait) || !capabilities.Has(FeatureMailUnreadCounts) || capabilities.Has(FeatureHosted) {
		t.Fatalf("%+v %v", capabilities, err)
	}
}

func TestRelayHeaders(t *testing.T) {
	header := http.Header{}
	for index := range 70 {
		header.Set("X-H"+string(rune('a'+index/26))+string(rune('a'+index%26)), "v")
	}
	header["Content-Type"] = []string{"application/json"}
	header["Set-Cookie"] = []string{"a=1", "b=2"}
	header.Set("Aaa-Oversize", strings.Repeat("x", MaxRelayedHeaderFieldBytes+1))
	header.Set("Aab-Exact", strings.Repeat("x", MaxRelayedHeaderFieldBytes))
	header[""] = []string{"empty"}
	relayed := RelayHeaders(header)
	if len(relayed) != MaxRelayedHeaders {
		t.Fatalf("%d headers kept", len(relayed))
	}
	if _, ok := relayed["aaa-oversize"]; ok {
		t.Fatal("an oversize value was relayed")
	}
	if len(relayed["aab-exact"]) != MaxRelayedHeaderFieldBytes || relayed["content-type"] != "application/json" || relayed["set-cookie"] != "a=1, b=2" {
		t.Fatalf("relayed %v", relayed["content-type"])
	}
	// Sorted: the last names past 64 are the ones left out.
	if _, ok := relayed["x-hcr"]; ok {
		t.Fatal("kept a header past the first 64 in order")
	}
	if !ValidProxyMethod("GET") || ValidProxyMethod("get") || ValidProxyMethod("") || !ValidProxyPath("/v1/status?x=1") || ValidProxyPath("v1") || ValidProxyPath("/a b") {
		t.Fatal("proxy request checks")
	}
}
