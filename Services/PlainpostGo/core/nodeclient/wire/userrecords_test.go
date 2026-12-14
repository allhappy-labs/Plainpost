package wire

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// TestVectorPlatformUserRecords reads node-sync-v1's user-record platform cases as the device does: the Node's
// answers (changes page, write result) through the forward-compatible readers, which must re-encode a valid case's
// bytes; the requests through the encoders, which write each valid case byte for byte and can't write an invalid one
// (Swift's twin: NodeSyncPlatformCodec's encoders and decoders, NodeSyncPlatformCodecTests).
func TestVectorPlatformUserRecords(t *testing.T) {
	var file struct {
		Vectors []struct {
			Family, Expect, Reader, JSON string
		}
	}
	if err := json.Unmarshal(protocolFile(t, "platform-v1.json"), &file); err != nil {
		t.Fatal(err)
	}
	ran := map[string]int{}
	for index, vector := range file.Vectors {
		if !strings.HasPrefix(vector.Family, "userRecord") {
			continue
		}
		ran[vector.Family]++
		want := vector.Expect
		if vector.Reader != "" {
			want = vector.Reader
		}
		raw := []byte(vector.JSON)
		var encoded []byte
		var err error
		switch vector.Family {
		case "userRecordChangesResult":
			var page UserRecordChanges
			if page, err = ReadUserRecordChanges(raw); err == nil {
				encoded = encodeChangesForTest(t, page)
			}
		case "userRecordConflict":
			var conflict UserRecordConflict
			if conflict, err = ReadUserRecordConflict(raw); err == nil {
				encoded = encodeConflictForTest(t, conflict)
			}
		case "userRecordResult":
			var result UserRecordResult
			if result, err = ReadUserRecordResult(raw); err == nil {
				encoded, _ = canonical(map[string]any{"deleted": result.Deleted, "kind": userRecordResultKind, "recordID": result.RecordID,
					"recordKind": result.Kind, "revision": strconv.FormatUint(result.Revision, 10)})
			}
		case "userRecordChangesRequest":
			encoded, err = reencodeRequest(raw, func(m map[string]any) ([]byte, error) {
				since, ok := decimal(asString(m["since"]), true)
				limit, isNumber := m["limit"].(json.Number)
				n, numberErr := limit.Int64()
				if !ok || !isNumber || numberErr != nil || m["kind"] != userRecordChangesRequestKind {
					return nil, ErrInvalid
				}
				return EncodeUserRecordChangesRequest(asString(m["scope"]), since, int(n))
			})
		case "userRecordPutRequest":
			encoded, err = reencodeRequest(raw, func(m map[string]any) ([]byte, error) {
				payload, err := decodeBase64URL(asString(m["payload"]))
				options, ok := writeOptionsForTest(m)
				if err != nil || !ok || m["kind"] != userRecordPutRequestKind {
					return nil, ErrInvalid
				}
				return EncodeUserRecordPutRequest(asString(m["operationID"]), payload, options)
			})
		case "userRecordDeleteRequest":
			encoded, err = reencodeRequest(raw, func(m map[string]any) ([]byte, error) {
				options, ok := writeOptionsForTest(m)
				if !ok || m["kind"] != userRecordDeleteRequestKind {
					return nil, ErrInvalid
				}
				return EncodeUserRecordDeleteRequest(asString(m["operationID"]), options)
			})
		default:
			t.Fatalf("vector %d: a user-record family this reader doesn't know: %s", index, vector.Family)
		}
		if got := map[bool]string{true: "valid", false: "invalid"}[err == nil]; got != want {
			t.Errorf("vector %d %s: got %s, want %s (%v)", index, vector.JSON, got, want, err)
			continue
		}
		if err == nil && vector.Expect == "valid" && !bytes.Equal(encoded, raw) {
			t.Errorf("vector %d: re-encodes as %s", index, encoded)
		}
	}
	for _, family := range []string{"userRecordChangesRequest", "userRecordChangesResult", "userRecordPutRequest",
		"userRecordDeleteRequest", "userRecordResult", "userRecordConflict"} {
		if ran[family] == 0 {
			t.Errorf("no %s vector ran", family)
		}
	}
}

// reencodeRequest decodes a request exactly (canonical bytes, no member the family lacks) and writes it again.
func reencodeRequest(raw []byte, encode func(map[string]any) ([]byte, error)) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var m map[string]any
	if err := decoder.Decode(&m); err != nil {
		return nil, ErrInvalid
	}
	encoded, err := encode(m)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(encoded, raw) {
		return nil, ErrInvalid
	}
	return encoded, nil
}

// writeOptionsForTest reads a request's optional members: a present expectedRevision must be a canonical decimal.
func writeOptionsForTest(m map[string]any) (UserRecordWriteOptions, bool) {
	options := UserRecordWriteOptions{Scope: asString(m["scope"])}
	if value, present := m["expectedRevision"]; present {
		expected, ok := decimal(asString(value), true)
		if !ok {
			return UserRecordWriteOptions{}, false
		}
		options.ExpectedRevision = &expected
	}
	return options, true
}

func asString(value any) string {
	s, _ := value.(string)
	return s
}

func encodeChangesForTest(t *testing.T, page UserRecordChanges) []byte {
	t.Helper()
	records := make([]map[string]any, 0, len(page.Records))
	for _, r := range page.Records {
		item := map[string]any{"deleted": r.Deleted, "recordID": r.RecordID, "recordKind": r.Kind, "revision": strconv.FormatUint(r.Revision, 10)}
		if r.Payload != nil {
			payload, _ := EncodeUserRecordPutRequest("x", r.Payload, UserRecordWriteOptions{}) // borrows the base64url writer
			var m map[string]string
			_ = json.Unmarshal(payload, &m)
			item["payload"] = m["payload"]
		}
		records = append(records, item)
	}
	fields := map[string]any{"kind": userRecordChangesResultKind, "more": page.More, "records": records,
		"revision": strconv.FormatUint(page.Revision, 10)}
	if page.Generation != nil {
		fields["generation"] = strconv.FormatUint(*page.Generation, 10)
	}
	out, err := canonical(fields)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func encodeConflictForTest(t *testing.T, conflict UserRecordConflict) []byte {
	t.Helper()
	value := map[string]any{"kind": userRecordConflictKind}
	if conflict.Current != nil {
		var page map[string]any
		raw := encodeChangesForTest(t, UserRecordChanges{Records: []UserRecord{*conflict.Current}})
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		value["userRecord"] = page["records"].([]any)[0]
	}
	out, err := canonical(value)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A newer Node's answers may carry members this reader doesn't know: set aside, never a failure.
func TestUserRecordReadersSetUnknownMembersAside(t *testing.T) {
	page := `{"extra":{"x":1},"kind":"node-sync.user-record-changes-result.v1","more":false,"records":[{"deleted":false,"payload":"eyJ2IjoxfQ","recordID":"rule-1","recordKind":"mail_rule.v1","revision":"3","tag":"new"}],"revision":"4"}`
	got, err := ReadUserRecordChanges([]byte(page))
	if err != nil || len(got.Records) != 1 || string(got.Records[0].Payload) != `{"v":1}` || got.Revision != 4 {
		t.Fatalf("got %+v, %v", got, err)
	}
	// A name known at one level is unknown at another: a top-level payload or deleted, a record's more.
	page = `{"deleted":true,"kind":"node-sync.user-record-changes-result.v1","more":false,"payload":{"v":2},"records":[{"deleted":false,"more":7,"payload":"eyJ2IjoxfQ","recordID":"rule-1","recordKind":"mail_rule.v1","revision":"3"}],"revision":"4"}`
	if got, err := ReadUserRecordChanges([]byte(page)); err != nil || len(got.Records) != 1 || got.Revision != 4 || got.More {
		t.Fatalf("members known at another level weren't set aside: %+v, %v", got, err)
	}
	result := `{"deleted":false,"future":true,"kind":"node-sync.user-record-result.v1","recordID":"r","recordKind":"mail_rule.v1","revision":"9"}`
	if r, err := ReadUserRecordResult([]byte(result)); err != nil || r.Revision != 9 {
		t.Fatalf("got %+v, %v", r, err)
	}
	conflict := `{"kind":"node-sync.user-record-conflict.v1","reason":"later","userRecord":{"deleted":true,"recordID":"r","recordKind":"mail_rule.v1","revision":"9","x":1}}`
	if c, err := ReadUserRecordConflict([]byte(conflict)); err != nil || c.Current == nil || c.Current.Revision != 9 || !c.Current.Deleted {
		t.Fatalf("conflict %+v, %v", c, err)
	}
	for _, bad := range []string{
		`{"kind":"node-sync.user-record-result.v1"}`,
		`{"kind":"node-sync.user-record-conflict.v1","userRecord":null}`,
		`{"kind":"node-sync.user-record-conflict.v1","userRecord":{"deleted":false,"recordID":"r","recordKind":"mail_rule.v1","revision":"9"}}`,
	} {
		if _, err := ReadUserRecordConflict([]byte(bad)); err == nil {
			t.Errorf("read conflict %s", bad)
		}
	}
	for _, bad := range []string{
		// not canonical (key order)
		`{"more":false,"kind":"node-sync.user-record-changes-result.v1","records":[],"revision":"4"}`,
		// a known member missing
		`{"kind":"node-sync.user-record-changes-result.v1","records":[],"revision":"4"}`,
		// padded base64
		`{"kind":"node-sync.user-record-changes-result.v1","more":false,"records":[{"deleted":false,"payload":"e30=","recordID":"r","recordKind":"mail_rule.v1","revision":"3"}],"revision":"4"}`,
		// a revision past Int64
		`{"kind":"node-sync.user-record-changes-result.v1","more":false,"records":[],"revision":"9223372036854775808"}`,
		// the wrong kind
		`{"deleted":false,"kind":"node-sync.user-record-changes-result.v1","recordID":"r","recordKind":"mail_rule.v1","revision":"9"}`,
	} {
		_, pageErr := ReadUserRecordChanges([]byte(bad))
		_, resultErr := ReadUserRecordResult([]byte(bad))
		if pageErr == nil || resultErr == nil {
			t.Errorf("read %s", bad)
		}
	}
}

func TestUserRecordRequestsAndPaths(t *testing.T) {
	if _, err := EncodeUserRecordPutRequest("op-1", make([]byte, MaxUserRecordPayloadBytes+1), UserRecordWriteOptions{}); err == nil {
		t.Error("a payload over 64 KiB was encoded")
	}
	if _, err := EncodeUserRecordPutRequest("op-1", []byte("x"), UserRecordWriteOptions{}); err == nil {
		t.Error("a 1-byte payload was encoded")
	}
	if _, err := EncodeUserRecordChangesRequest("", 0, 201); err == nil {
		t.Error("limit 201 was encoded")
	}
	if _, err := EncodeUserRecordChangesRequest("team", 0, 1); err == nil {
		t.Error("an unknown scope was encoded")
	}
	tooLarge := MaxUserRecordRevision + 1
	for name, options := range map[string]UserRecordWriteOptions{
		"unknown scope":       {Scope: "team"},
		"revision past Int64": {ExpectedRevision: &tooLarge},
	} {
		if _, err := EncodeUserRecordPutRequest("op-1", []byte("{}"), options); err == nil {
			t.Errorf("put with %s was encoded", name)
		}
		if _, err := EncodeUserRecordDeleteRequest("op-1", options); err == nil {
			t.Errorf("delete with %s was encoded", name)
		}
	}
	// The zero options write today's bytes: nothing a Node without user_records_cas.v1 would refuse.
	if body, err := EncodeUserRecordPutRequest("op-1", []byte("{}"), UserRecordWriteOptions{}); err != nil ||
		string(body) != `{"kind":"node-sync.user-record-put-request.v1","operationID":"op-1","payload":"e30"}` {
		t.Errorf("zero-option put %s %v", body, err)
	}
	zero := uint64(0)
	if body, err := EncodeUserRecordDeleteRequest("op-2", UserRecordWriteOptions{ExpectedRevision: &zero}); err != nil ||
		string(body) != `{"expectedRevision":"0","kind":"node-sync.user-record-delete-request.v1","operationID":"op-2"}` {
		t.Errorf("expected-zero delete %s %v", body, err)
	}
	if path, err := UserRecordPath("mail_rule.v1", "rule-1"); err != nil || path != "/v1/user-records/mail_rule.v1/rule-1" {
		t.Errorf("path %q %v", path, err)
	}
	for _, bad := range [][2]string{{"Mail.v1", "r"}, {"mail_rule.v1", ".."}, {"mail_rule.v1", "a/b"}, {"rule_v1", "r"}} {
		if _, err := UserRecordPath(bad[0], bad[1]); err == nil {
			t.Errorf("path for %v", bad)
		}
	}
}
