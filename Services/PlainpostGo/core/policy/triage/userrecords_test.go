package triage

import (
	"testing"
)

// The user-record codecs against the bytes Swift's encoders write (Tests/PlainpostCoreTests/InboxSplitRecordsTests.swift,
// ReminderRecordsTests.swift pin them on the Swift side).

const at2027 = 1_800_000_000 // 2027-01-15T08:00:00Z

func TestSplitRecordsEncodeAsSwiftDoes(t *testing.T) {
	for _, c := range []struct {
		split Split
		want  string
	}{
		{Split{ID: "newsletters", Title: "Newsletters", Position: 2, Source: Source{Kind: SourceCategory, Categories: []string{"newsletter", "finance"}}},
			`{"alsoShowInImportant":false,"id":"newsletters","kind":"inbox_split.v1","position":2,"source":{"categories":["finance","newsletter"],"type":"category"},"title":"Newsletters","updatedAt":"2027-01-15T08:00:00Z"}`},
		{Split{ID: "label.trips", Title: "Trips", Position: 0.5, AlsoShowInImportant: true, Source: Source{Kind: SourceLabel, LabelID: "trips"}},
			`{"alsoShowInImportant":true,"id":"label.trips","kind":"inbox_split.v1","position":0.5,"source":{"labelID":"trips","type":"label"},"title":"Trips","updatedAt":"2027-01-15T08:00:00Z"}`},
		{Split{ID: "f_1", Title: "Anna", Position: -1.25, Source: Source{Kind: SourceFilter, Criteria: []Criterion{
			{FieldSender, "anna@x.com"}, {FieldSubjectContains, "a/b"}, {FieldQuery, "from:anna has:attachment"}}}},
			`{"alsoShowInImportant":false,"id":"f_1","kind":"inbox_split.v1","position":-1.25,"source":{"criteria":[{"field":"sender","value":"anna@x.com"},{"field":"subjectContains","value":"a/b"},{"field":"query","value":"from:anna has:attachment"}],"type":"filter"},"title":"Anna","updatedAt":"2027-01-15T08:00:00Z"}`},
	} {
		got, err := EncodeSplitRecord(c.split, at2027+0.9) // the fraction goes
		if err != nil || string(got) != c.want {
			t.Errorf("%s:\n got %s (%v)\nwant %s", c.split.ID, got, err, c.want)
		}
		split, updated, err := DecodeSplitRecord(got)
		if err != nil || updated != at2027 {
			t.Fatalf("%s: decode %v, %v", c.split.ID, updated, err)
		}
		again, _ := EncodeSplitRecord(split, updated)
		if string(again) != c.want {
			t.Errorf("%s: not byte exact after a round trip: %s", c.split.ID, again)
		}
	}
}

func TestSplitRecordsDecodeAsStrictlyAsSwift(t *testing.T) {
	// Kept: a query this build can't parse (trimmed), and criteria normalized as a local save.
	split, _, err := DecodeSplitRecord([]byte(`{"alsoShowInImportant":false,"id":"f_3","kind":"inbox_split.v1","position":1,"source":{"criteria":[{"field":"sender","value":" Anna@X.com "},{"field":"domain","value":"Shop.Example"},{"field":"subjectContains","value":"  sale "},{"field":"query","value":" newer:syntax(( "}],"type":"filter"},"title":" Odd ","updatedAt":"2027-01-15T08:00:00Z"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []Criterion{{FieldSender, "anna@x.com"}, {FieldDomain, "shop.example"}, {FieldSubjectContains, "sale"}, {FieldQuery, "newer:syntax(("}}
	for i, c := range split.Source.Criteria {
		if c != want[i] {
			t.Errorf("criterion %d = %+v", i, c)
		}
	}
	if split.Title != "Odd" {
		t.Errorf("title = %q", split.Title)
	}
	base := `"alsoShowInImportant":false,"kind":"inbox_split.v1","position":1,"title":"X","updatedAt":"2027-01-15T08:00:00Z"`
	for name, record := range map[string]string{
		"Important":           `{"id":"important",` + base + `,"source":{"type":"label","labelID":"a"}}`,
		"an offset":           `{"id":"x","alsoShowInImportant":false,"kind":"inbox_split.v1","position":1,"title":"X","updatedAt":"2027-01-15T08:00:00+01:00","source":{"type":"label","labelID":"a"}}`,
		"a fraction":          `{"id":"x","alsoShowInImportant":false,"kind":"inbox_split.v1","position":1,"title":"X","updatedAt":"2027-01-15T08:00:00.5Z","source":{"type":"label","labelID":"a"}}`,
		"an unknown type":     `{"id":"x",` + base + `,"source":{"type":"smart","labelID":"a"}}`,
		"an unknown category": `{"id":"x",` + base + `,"source":{"type":"category","categories":["newsletter","future"]}}`,
		"no categories":       `{"id":"x",` + base + `,"source":{"type":"category","categories":[]}}`,
		"two sources":         `{"id":"x",` + base + `,"source":{"type":"label","labelID":"a","categories":["newsletter"]}}`,
		"an unknown field":    `{"id":"x",` + base + `,"source":{"type":"filter","criteria":[{"field":"size","value":"1"}]}}`,
		"a bad sender":        `{"id":"x",` + base + `,"source":{"type":"filter","criteria":[{"field":"sender","value":"not an address"}]}}`,
		"nine criteria":       `{"id":"x",` + base + `,"source":{"type":"filter","criteria":[` + repeat(`{"field":"label","value":"a"}`, 9) + `]}}`,
		"another kind":        `{"id":"x","alsoShowInImportant":false,"kind":"inbox_split.v2","position":1,"title":"X","updatedAt":"2027-01-15T08:00:00Z","source":{"type":"label","labelID":"a"}}`,
		"a key's case":        `{"ID":"x",` + base + `,"source":{"type":"label","labelID":"a"}}`,
		"a missing member":    `{"id":"x","kind":"inbox_split.v1","position":1,"title":"X","updatedAt":"2027-01-15T08:00:00Z","source":{"type":"label","labelID":"a"}}`,
		"an empty title":      `{"id":"x","alsoShowInImportant":false,"kind":"inbox_split.v1","position":1,"title":"  ","updatedAt":"2027-01-15T08:00:00Z","source":{"type":"label","labelID":"a"}}`,
		"a string position":   `{"id":"x","alsoShowInImportant":false,"kind":"inbox_split.v1","position":"1","title":"X","updatedAt":"2027-01-15T08:00:00Z","source":{"type":"label","labelID":"a"}}`,
	} {
		if _, _, err := DecodeSplitRecord([]byte(record)); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
}

func repeat(element string, n int) string {
	out := element
	for i := 1; i < n; i++ {
		out += "," + element
	}
	return out
}

func TestOverrideRecordsMatchSwift(t *testing.T) {
	for _, c := range []struct{ address, target, want string }{
		{"Anna@X.com", ImportantID, `{"address":"anna@x.com","kind":"sender_split.v1","target":{"type":"important"},"updatedAt":"2027-01-15T08:00:00Z"}`},
		{"bob@y.org", "newsletters", `{"address":"bob@y.org","kind":"sender_split.v1","target":{"splitID":"newsletters","type":"split"},"updatedAt":"2027-01-15T08:00:00Z"}`},
	} {
		got, err := EncodeOverrideRecord(c.address, c.target, at2027)
		if err != nil || string(got) != c.want {
			t.Errorf("%s: %s (%v)", c.address, got, err)
		}
		o, updated, err := DecodeOverrideRecord(got)
		if err != nil || o.Target != c.target || updated != at2027 || o.Address != NormalizedAddress(c.address) {
			t.Errorf("%s: decoded %+v %v %v", c.address, o, updated, err)
		}
	}
	// SenderSplitOverride.recordID: "s_" and the SHA-256 of the normalized address.
	if id := OverrideRecordID(" Anna@X.com "); id != "s_4d48014862873f4bedbe7a2110543007e54d2fac0d452b8be525b4268b3b1bf1" {
		t.Errorf("record ID = %s", id)
	}
	for _, record := range []string{
		`{"address":"A@x.com","kind":"sender_split.v1","target":{"type":"important"},"updatedAt":"2027-01-15T08:00:00Z"}`,
		`{"address":"ax.com","kind":"sender_split.v1","target":{"type":"important"},"updatedAt":"2027-01-15T08:00:00Z"}`,
		`{"address":"a@x.com","kind":"sender_split.v1","target":{"type":"important","splitID":"x"},"updatedAt":"2027-01-15T08:00:00Z"}`,
		`{"address":"a@x.com","kind":"sender_split.v1","target":{"type":"split","splitID":"important"},"updatedAt":"2027-01-15T08:00:00Z"}`,
		`{"address":"a@x.com","kind":"sender_split.v1","target":{"type":"split"},"updatedAt":"2027-01-15T08:00:00Z"}`,
		`{"address":"a@x.com","kind":"sender_split.v1","target":{"type":"important","splitID":5},"updatedAt":"2027-01-15T08:00:00Z"}`,
	} {
		if _, _, err := DecodeOverrideRecord([]byte(record)); err == nil {
			t.Errorf("decoded %s", record)
		}
	}
}

func TestReminderRecordsDecodeAsSwift(t *testing.T) {
	r, err := DecodeReminderReturnRecord([]byte(`{"jobID":"job-1","kind":"reminder_return.v1","mailboxID":"mbx","returnedAt":"2026-10-30T15:00:00Z","rfcMessageIDs":["<a@x.test>","<b/c@x.test>"],"sender":"Ada","subject":"Plans","threadID":"t1"}`))
	if err != nil || r.JobID != "job-1" || r.MailboxID != "mbx" || len(r.RFCMessageIDs) != 2 || r.ReturnedAt != 1_793_372_400 {
		t.Fatalf("return = %+v, %v", r, err)
	}
	job, seen, err := DecodeReminderSeenRecord([]byte(`{"jobID":"job-1","kind":"reminder_seen.v1","seenAt":"2026-10-30T16:00:00Z"}`))
	if err != nil || job != "job-1" || seen != 1_793_376_000 {
		t.Fatalf("seen = %s %v %v", job, seen, err)
	}
	for _, record := range []string{
		`{"jobID":"","kind":"reminder_return.v1","mailboxID":"m","returnedAt":"2026-10-30T15:00:00Z","rfcMessageIDs":["<a@x>"],"sender":"","subject":"","threadID":""}`,
		`{"jobID":"j","kind":"reminder_return.v1","mailboxID":"m","returnedAt":"2026-10-30T15:00:00Z","rfcMessageIDs":[],"sender":"","subject":"","threadID":""}`,
		`{"jobID":"j","kind":"reminder_return.v1","mailboxID":"m","returnedAt":"2026-10-30T15:00:00Z","rfcMessageIDs":["<a@x>"],"sender":"","subject":""}`,
	} {
		if _, err := DecodeReminderReturnRecord([]byte(record)); err == nil {
			t.Errorf("decoded %s", record)
		}
	}
	if _, _, err := DecodeReminderSeenRecord([]byte(`{"jobID":"j","kind":"reminder_seen.v1","seenAt":"yesterday"}`)); err == nil {
		t.Error("a bad seenAt decoded")
	}
}

// auto_done.v1 (Auto Done in the core, decision 6) is the core's alone (no Swift encoder): its bytes and record ID are
// pinned here, since every device reads what another wrote. The record ID is "m_" + the hex SHA-256 of the Node
// message ID (any text up to 512 characters; a record ID allows [A-Za-z0-9._-]); the time is whole seconds.
func TestAutoDoneRecordBytesAndID(t *testing.T) {
	record := AutoDoneRecord{MessageID: "<node msg/1>", LabelID: "lbl-promo", Reason: AutoDoneReasonKept, At: at2027 + 0.7}
	raw, err := EncodeAutoDoneRecord(record)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"at":"2027-01-15T08:00:00Z","kind":"auto_done.v1","labelID":"lbl-promo","messageID":"<node msg/1>","reason":"kept"}`; string(raw) != want {
		t.Fatalf("payload %s, want %s", raw, want)
	}
	if id := AutoDoneRecordID("<node msg/1>"); id != "m_0884844d44bebbd9450914ec5776c7aa9229e38875d4a9d397a17df083c58dce" {
		t.Fatalf("record ID %s", id)
	}
	decoded, err := DecodeAutoDoneRecord(raw)
	if err != nil || decoded != (AutoDoneRecord{MessageID: "<node msg/1>", LabelID: "lbl-promo", Reason: AutoDoneReasonKept, At: at2027}) {
		t.Fatalf("decoded %+v, %v", decoded, err)
	}
	for _, bad := range []string{
		`{"at":"2027-01-15T08:00:00Z","kind":"auto_done.v1","labelID":"lbl-promo","messageID":"n","reason":"leftInbox"}`,
		`{"at":"2027-01-15T08:00:00Z","kind":"auto_done.v1","labelID":"","messageID":"n","reason":"done"}`,
		`{"at":"2027-01-15T08:00:00Z","kind":"reminder_seen.v1","labelID":"l","messageID":"n","reason":"done"}`,
	} {
		if _, err := DecodeAutoDoneRecord([]byte(bad)); err == nil {
			t.Fatalf("%s decoded: leftInbox stays on the device, and a record needs its label and kind", bad)
		}
	}
}
