package mailmode

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The base node-sync families this package ports are read here from the same
// fixtures the Node's clientapi reads: snapshot-v1.json, protocol-v1.json and
// platform-v1.json. Families of those files this package does NOT port are
// skipped on purpose: searchRequestV2 / searchPageV2 (search), googleProvision*
// and mailboxAssignments* (legacy provisioning), status* (status),
// mutationResult and the mutation vectors (mutations), and every platform
// family but capabilities and mailUnreadCounts (user records, scheduled jobs,
// held drafts, draft uploads, ...). The deltaPage/deltaRequest vectors cover
// the delta request the mail delta wait is encoded with.

func loadNodeSyncFixture(t *testing.T, name string, destination any) {
	t.Helper()
	raw, err := os.ReadFile(nodeSyncFixturePath(t, "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, destination); err != nil {
		t.Fatal(err)
	}
}

func roundTripBase[T any](t *testing.T, name string, wire []byte, decode func([]byte) (T, error), encode func(T) ([]byte, error)) {
	t.Helper()
	value, err := decode(wire)
	if err != nil {
		t.Fatalf("%s: decode: %v", name, err)
	}
	got, err := encode(value)
	if err != nil || !bytes.Equal(got, wire) {
		t.Fatalf("%s: did not round-trip: %q, %v", name, got, err)
	}
}

func TestVectorNodeSyncBaseProtocolFamilies(t *testing.T) {
	var fixture struct {
		Families      map[string]string
		Kind          string
		SchemaVersion int
		Problems      []string
	}
	loadNodeSyncFixture(t, "protocol-v1.json", &fixture)
	if fixture.Kind != "node-sync-v1.protocol-vectors" || fixture.SchemaVersion != 1 || len(fixture.Families) != 18 || len(fixture.Problems) != 5 {
		t.Fatal("protocol vector header is invalid")
	}
	wire := func(name string) []byte {
		value, ok := fixture.Families[name]
		if !ok {
			t.Fatalf("protocol family %q missing", name)
		}
		return []byte(value)
	}
	roundTripBase(t, "snapshotRequest", wire("snapshotRequest"), DecodeSnapshotRequestV1, EncodeSnapshotRequestV1)
	roundTripBase(t, "deltaRequest", wire("deltaRequest"), DecodeDeltaRequestV1, EncodeDeltaRequestV1)
	roundTripBase(t, "messageRequest", wire("messageRequest"), DecodeMessageRequestV1, EncodeMessageRequestV1)
	roundTripBase(t, "attachmentRequest", wire("attachmentRequest"), DecodeAttachmentRequestV1, EncodeAttachmentRequestV1)
	roundTripBase(t, "snapshotPage", wire("snapshotPage"), DecodeSnapshotPageV1, EncodeSnapshotPageV1)
	roundTripBase(t, "deltaPage", wire("deltaPage"), DecodeDeltaPageV1, EncodeDeltaPageV1)
	roundTripBase(t, "messageResult", wire("messageResult"), DecodeMessageResultV1, EncodeMessageResultV1)
	roundTripBase(t, "problem", wire("problem"), DecodeProblemV1, EncodeProblemV1)
	for index, problem := range fixture.Problems {
		roundTripBase(t, "problems["+string(rune('0'+index))+"]", []byte(problem), DecodeProblemV1, EncodeProblemV1)
	}
}

func TestVectorNodeSyncBaseSnapshot(t *testing.T) {
	var fixture struct {
		Kind, SnapshotPage, SnapshotRequest string
		SchemaVersion                       int
	}
	loadNodeSyncFixture(t, "snapshot-v1.json", &fixture)
	if fixture.Kind != "node-sync-v1.snapshot-vector" || fixture.SchemaVersion != 1 {
		t.Fatal("snapshot vector header is invalid")
	}
	decode := func(value string) []byte {
		raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
		if err != nil || base64.RawURLEncoding.EncodeToString(raw) != value {
			t.Fatal("vector value is not canonical raw base64url")
		}
		return raw
	}
	request, page := decode(fixture.SnapshotRequest), decode(fixture.SnapshotPage)
	roundTripBase(t, "snapshot request", request, DecodeSnapshotRequestV1, EncodeSnapshotRequestV1)
	roundTripBase(t, "snapshot page", page, DecodeSnapshotPageV1, EncodeSnapshotPageV1)

	rejections := []struct {
		name string
		wire []byte
		read func([]byte) error
	}{
		{"unknown snapshot field", []byte(`{"after":"","extra":true,"kind":"node-sync.snapshot-request.v1","limit":2}`), func(raw []byte) error { _, err := DecodeSnapshotRequestV1(raw); return err }},
		{"duplicate snapshot field", []byte(`{"after":"","after":"","kind":"node-sync.snapshot-request.v1","limit":2}`), func(raw []byte) error { _, err := DecodeSnapshotRequestV1(raw); return err }},
		{"noncanonical whitespace", append(append([]byte(nil), request...), '\n'), func(raw []byte) error { _, err := DecodeSnapshotRequestV1(raw); return err }},
		{"invalid utf8", []byte{'{', '"', 'a', 'f', 't', 'e', 'r', '"', ':', '"', 0xff, '"', '}'}, func(raw []byte) error { _, err := DecodeSnapshotRequestV1(raw); return err }},
		{"nul identifier", bytes.Replace(page, []byte(`"id":"message-001"`), []byte(`"id":"message\u0000-001"`), 1), func(raw []byte) error { _, err := DecodeSnapshotPageV1(raw); return err }},
		{"overlong identifier", bytes.Replace(page, []byte(`"id":"message-001"`), []byte(`"id":"`+strings.Repeat("m", 513)+`"`), 1), func(raw []byte) error { _, err := DecodeSnapshotPageV1(raw); return err }},
		{"zero revision", bytes.Replace(page, []byte(`"revision":"7"`), []byte(`"revision":"0"`), 1), func(raw []byte) error { _, err := DecodeSnapshotPageV1(raw); return err }},
		{"fractional timestamp", bytes.Replace(page, []byte(`"receivedAt":"2026-08-20T12:34:56Z"`), []byte(`"receivedAt":"2026-08-20T12:34:56.1Z"`), 1), func(raw []byte) error { _, err := DecodeSnapshotPageV1(raw); return err }},
		{"unsorted flags", bytes.Replace(page, []byte(`"flags":["answered","seen"]`), []byte(`"flags":["seen","answered"]`), 1), func(raw []byte) error { _, err := DecodeSnapshotPageV1(raw); return err }},
		{"oversized cursor", bytes.Replace(request, []byte(`"after":""`), []byte(`"after":"`+strings.Repeat("c", 4097)+`"`), 1), func(raw []byte) error { _, err := DecodeSnapshotRequestV1(raw); return err }},
	}
	for _, test := range rejections {
		if bytes.Equal(test.wire, request) || bytes.Equal(test.wire, page) {
			t.Fatalf("%s: the rejection vector did not change the wire", test.name)
		}
		if err := test.read(test.wire); err == nil {
			t.Fatalf("%s: out-of-contract wire accepted", test.name)
		}
	}
}

// TestVectorNodeSyncBaseReaderVectors reads protocol-v1.json's readerVectors
// as Swift's NodeSyncCodecTests do: `expect` is the strict codec's answer (an
// accept round-trips byte for byte) and `reader`, where present, the device's
// forward-compatible reader's (ReadProblemV1); without one, the reader answers
// as the strict codec. Delta pages and message results stay strict, so their
// reader is the strict codec. mutationResult and statusResult are not ported (mutations, status).
func TestVectorNodeSyncBaseReaderVectors(t *testing.T) {
	var fixture struct {
		ReaderVectors []struct{ Name, Family, Expect, Reader, Wire string }
	}
	loadNodeSyncFixture(t, "protocol-v1.json", &fixture)
	type codec struct {
		strict func([]byte) ([]byte, error)
		reader func([]byte) error
	}
	codecs := map[string]codec{
		"problem": {
			strict: func(raw []byte) ([]byte, error) {
				value, err := DecodeProblemV1(raw)
				if err != nil {
					return nil, err
				}
				return EncodeProblemV1(value)
			},
			reader: func(raw []byte) error { _, err := ReadProblemV1(raw); return err },
		},
		"messageResult": {
			strict: func(raw []byte) ([]byte, error) {
				value, err := DecodeMessageResultV1(raw)
				if err != nil {
					return nil, err
				}
				return EncodeMessageResultV1(value)
			},
			reader: func(raw []byte) error { _, err := DecodeMessageResultV1(raw); return err },
		},
		"deltaPage": {
			strict: func(raw []byte) ([]byte, error) {
				value, err := DecodeDeltaPageV1(raw)
				if err != nil {
					return nil, err
				}
				return EncodeDeltaPageV1(value)
			},
			reader: func(raw []byte) error { _, err := DecodeDeltaPageV1(raw); return err },
		},
	}
	seen := map[string]int{}
	for _, vector := range fixture.ReaderVectors {
		c, ported := codecs[vector.Family]
		if !ported {
			if vector.Family != "mutationResult" && vector.Family != "statusResult" {
				t.Fatalf("%s: unknown reader family %q", vector.Name, vector.Family)
			}
			continue
		}
		seen[vector.Family]++
		wire := []byte(vector.Wire)
		encoded, err := c.strict(wire)
		if strictAccepted := err == nil && bytes.Equal(encoded, wire); strictAccepted != (vector.Expect == "accept") {
			t.Fatalf("%s: strict codec = %s, %v; want %s", vector.Name, encoded, err, vector.Expect)
		}
		want := vector.Reader
		if want == "" {
			want = vector.Expect
		}
		if err := c.reader(wire); (err == nil) != (want == "accept") {
			t.Fatalf("%s: reader = %v; want %s", vector.Name, err, want)
		}
	}
	if seen["problem"] < 15 || seen["deltaPage"] == 0 || seen["messageResult"] < 10 {
		t.Fatalf("reader vectors = %v, want every problem vector, the delta page and the message's conversation key", seen)
	}
}

// The reader's readings of what it doesn't know.
func TestReadProblemReadsTheUnknownAsUnknown(t *testing.T) {
	for _, test := range []struct {
		wire string
		want Problem
	}{
		{`{"category":"rate_limited","kind":"node-sync.problem.v1"}`, Problem{Category: ProblemUnknown}},
		{`{"category":"rate_limited","kind":"node-sync.problem.v1","reason":"provider_rate_limited"}`, Problem{Category: ProblemUnknown, Reason: ReasonProviderRateLimited}},
		{`{"category":"unavailable","kind":"node-sync.problem.v1","reason":"provider_on_fire"}`, Problem{Category: ProblemUnavailable, Reason: ReasonUnknown}},
		{`{"category":"unavailable","kind":"node-sync.problem.v1","reason":""}`, Problem{Category: ProblemUnavailable, Reason: ReasonUnknown}},
		{`{"category":"conflict","detail":{"code":7.5},"kind":"node-sync.problem.v1","reason":"draft_upload_quota"}`, Problem{Category: ProblemConflict, Reason: ReasonDraftUploadQuota}},
	} {
		got, err := ReadProblemV1([]byte(test.wire))
		if err != nil || got != test.want {
			t.Fatalf("ReadProblemV1(%s) = %#v, %v; want %#v", test.wire, got, err, test.want)
		}
	}
	for _, wire := range []string{
		`{"category":"conflict","kind":"node-sync.problem.v2"}`,                    // the kind is never relaxed
		`{"category":"conflict","detail":1e3,"kind":"node-sync.problem.v1"}`,       // not a plain number
		`{"category":"conflict","detail":"a\u0000","kind":"node-sync.problem.v1"}`, // not text
		`{"kind":"node-sync.problem.v1"}`,                                          // a known member missing
		`{"category":7,"kind":"node-sync.problem.v1"}`,
	} {
		if got, err := ReadProblemV1([]byte(wire)); err == nil {
			t.Fatalf("ReadProblemV1(%s) = %#v; want rejected", wire, got)
		}
	}
	if _, err := EncodeProblemV1(Problem{Category: ProblemUnknown}); err == nil {
		t.Fatal("EncodeProblemV1 wrote an unknown category")
	}
	if _, err := EncodeProblemV1(Problem{Category: ProblemUnavailable, Reason: ReasonUnknown}); err == nil {
		t.Fatal("EncodeProblemV1 wrote an unknown reason")
	}
}

// TestVectorNodeSyncBasePlatform reads the capabilities and mailUnreadCounts
// families of platform-v1.json; the other platform families are not ported.
func TestVectorNodeSyncBasePlatform(t *testing.T) {
	var fixture struct {
		Kind          string
		SchemaVersion int
		Vectors       []struct{ Family, Expect, Reader, JSON string }
	}
	loadNodeSyncFixture(t, "platform-v1.json", &fixture)
	if fixture.Kind != "node-sync-v1.platform-vectors" || fixture.SchemaVersion != 1 {
		t.Fatal("platform vector header is invalid")
	}
	codecs := map[string]func([]byte) ([]byte, error){
		"capabilities": func(raw []byte) ([]byte, error) {
			value, err := DecodeNodeCapabilitiesV1(raw)
			if err != nil {
				return nil, err
			}
			return EncodeNodeCapabilitiesV1(value)
		},
		"mailUnreadCounts": func(raw []byte) ([]byte, error) {
			value, err := DecodeMailUnreadCountsV1(raw)
			if err != nil {
				return nil, err
			}
			return EncodeMailUnreadCountsV1(value)
		},
	}
	checked, readerChecked := map[string]int{}, 0
	for index, vector := range fixture.Vectors {
		codec, ported := codecs[vector.Family]
		if !ported {
			continue
		}
		got, err := codec([]byte(vector.JSON))
		switch vector.Expect {
		case "valid":
			if err != nil || !bytes.Equal(got, []byte(vector.JSON)) {
				t.Fatalf("vector %d (%s) = %q, %v", index, vector.Family, got, err)
			}
		case "invalid":
			if err == nil {
				t.Fatalf("vector %d (%s) decoded: %s", index, vector.Family, vector.JSON)
			}
		default:
			t.Fatalf("vector %d: expect %q", index, vector.Expect)
		}
		if vector.Family == "capabilities" {
			// The device reads capabilities forward-compatibly: `reader`, where present, is its answer.
			want := vector.Reader
			if want == "" {
				want = vector.Expect
			}
			if _, err := ReadNodeCapabilitiesV1([]byte(vector.JSON)); (err == nil) != (want == "valid") {
				t.Fatalf("vector %d (capabilities reader) = %v; want %s", index, err, want)
			}
			if vector.Reader != "" {
				readerChecked++
			}
		}
		checked[vector.Family]++
	}
	if readerChecked == 0 {
		t.Fatal("no capabilities reader vector checked")
	}
	if checked["capabilities"] == 0 || checked["mailUnreadCounts"] == 0 {
		t.Fatalf("platform vectors checked = %v", checked)
	}
}

func TestVectorPlatformSchemaMatchesProtocol(t *testing.T) {
	authoritative, err := os.ReadFile(nodeSyncFixturePath(t, "node-sync-platform.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(authoritative, platformSchemaJSON) {
		t.Fatal("mailmode/platform_schema.json differs from Protocol/node-sync-v1/node-sync-platform.schema.json")
	}
	if nodeSync, err := os.ReadFile(nodeSyncFixturePath(t, "node-sync.schema.json")); err != nil || !bytes.Equal(nodeSync, nodeSyncSchemaJSON) {
		t.Fatalf("mailmode/node_sync_schema.json differs from Protocol/node-sync-v1/node-sync.schema.json (%v)", err)
	}
	if loadedPlatformSchema.families["node-sync.capabilities.v1"] != "capabilities" {
		t.Fatalf("platform families = %v", loadedPlatformSchema.families)
	}
}
