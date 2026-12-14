package clientapi

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// calendarFlags (node-sync.schema.json deltaRequest, POST /v1/mail/deltas on a Node listing
// mail_deltas_calendar.v1) is present only as true; hasCalendarPart is a mail delta page upsert's alone. The Node's
// clientapi and the core's mailmode codec pin the same bytes.
func TestDeltaRequestCalendarFlagsWire(t *testing.T) {
	const wire = `{"after":"opaque","calendarFlags":true,"kind":"node-sync.delta-request.v1","limit":1}`
	request, err := DecodeDeltaRequestV1([]byte(wire))
	if err != nil || !request.CalendarFlags {
		t.Fatalf("decode = %+v, %v", request, err)
	}
	if encoded, err := EncodeDeltaRequestV1(request); err != nil || string(encoded) != wire {
		t.Fatalf("encode = %s, %v", encoded, err)
	}
	if encoded, _ := EncodeDeltaRequestV1(DeltaRequest{After: "opaque", Limit: 1}); string(encoded) != `{"after":"opaque","kind":"node-sync.delta-request.v1","limit":1}` {
		t.Fatalf("a request without calendarFlags = %s; want the legacy bytes", encoded)
	}
	for _, rejected := range []string{
		`{"after":"opaque","calendarFlags":false,"kind":"node-sync.delta-request.v1","limit":1}`,
		`{"after":"opaque","calendarFlags":null,"kind":"node-sync.delta-request.v1","limit":1}`,
		`{"after":"opaque","calendarFlags":1,"kind":"node-sync.delta-request.v1","limit":1}`,
		`{"after":"opaque","kind":"node-sync.delta-request.v1","calendarFlags":true,"limit":1}`,
	} {
		if _, err := DecodeDeltaRequestV1([]byte(rejected)); err == nil {
			t.Fatalf("%s accepted", rejected)
		}
	}
}

func TestOnlyTheMailDeltaPageCarriesHasCalendarPart(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(make32(7))
	if err != nil {
		t.Fatal(err)
	}
	id, thread := "m1", "t1"
	marked := []Change{{HasCalendarPart: true, Kind: "upsert", LogicalMailboxID: logical, MessageID: &id, ThreadID: &thread}}
	if _, err := EncodeMailDeltaPageV1(MailDeltaPage{Changes: marked, NextCursor: "n", Revision: "1", WaitingAccounts: []identity.LogicalMailboxID{}}); err != nil {
		t.Fatalf("mail delta page with a marked upsert: %v", err)
	}
	if _, err := EncodeDeltaPageV1(DeltaPage{Changes: marked, NextCursor: "n", Revision: "1"}); err == nil {
		t.Fatal("the legacy delta page carried hasCalendarPart")
	}
	tombstone := []Change{{HasCalendarPart: true, Kind: "tombstoned", LogicalMailboxID: logical, MessageID: &id}}
	if _, err := EncodeMailDeltaPageV1(MailDeltaPage{Changes: tombstone, NextCursor: "n", Revision: "1", WaitingAccounts: []identity.LogicalMailboxID{}}); err == nil {
		t.Fatal("a marked tombstone was encoded")
	}
}

func make32(fill byte) []byte {
	out := make([]byte, 32)
	for index := range out {
		out[index] = fill
	}
	return out
}
