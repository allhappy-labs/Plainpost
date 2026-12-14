package calendarical

import (
	"reflect"
	"testing"
)

func TestReplyPreservesSequenceAndOnlyTargetAttendee(t *testing.T) {
	doc, err := Decode([]byte(resource(vevent("UID:u\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nSEQUENCE:42\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;CN=Jane:mailto:jane@example.test\r\nATTENDEE;PARTSTAT=TENTATIVE:mailto:other@example.test\r\n"))))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Reply(doc, "", "JANE@example.test", "accepted")
	if err != nil {
		t.Fatal(err)
	}
	result, err := Decode(out)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(Values(result, "SEQUENCE"), []string{"42"}) || !reflect.DeepEqual(Values(result, "METHOD"), []string{"REPLY"}) {
		t.Fatal(string(out))
	}
	a := result.Calendar.Children[0].Props.Values("ATTENDEE")
	if len(a) != 1 || a[0].Params.Get("PARTSTAT") != "ACCEPTED" || a[0].Params.Get("CN") != "Jane" {
		t.Fatal(a)
	}
	if _, err := Reply(doc, "", "missing@example.test", "accepted"); err == nil {
		t.Fatal("missing attendee accepted")
	}
	if _, err := Reply(doc, "", "jane@example.test", "bad"); err == nil {
		t.Fatal("invalid status")
	}
}
func TestOccurrenceReplyRetainsOriginalID(t *testing.T) {
	doc, _ := Decode([]byte(resource(vevent("UID:u\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRRULE:FREQ=WEEKLY;COUNT=4\r\nSEQUENCE:2\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE:mailto:jane@example.test\r\n"))))
	out, err := Reply(doc, "20260921T090000Z", "jane@example.test", "declined")
	if err != nil {
		t.Fatal(err)
	}
	result, _ := Decode(out)
	if !reflect.DeepEqual(Values(result, "RECURRENCE-ID"), []string{"20260921T090000Z"}) || !reflect.DeepEqual(Values(result, "SEQUENCE"), []string{"2"}) || len(Values(result, "RRULE")) != 0 {
		t.Fatal(string(out))
	}
}

func TestMixedTimezoneRDATEReplyRoundTrip(t *testing.T) {
	for _, rdate := range []string{"RDATE:20260915T070000Z", "RDATE;TZID=America/New_York:20260915T030000"} {
		t.Run(rdate, func(t *testing.T) {
			raw := mixedTimezoneRDATEFixture(rdate)
			doc, err := Decode([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			events := project(t, raw, "2026-09-15T00:00:00Z", "2026-09-16T00:00:00Z", "UTC")
			if len(events) != 1 {
				t.Fatal(events)
			}
			if events[0].Key.RecurrenceID != "20260915T090000" {
				t.Errorf("identity=%q, want original slot in master timezone", events[0].Key.RecurrenceID)
			}
			reply, err := Reply(doc, events[0].Key.RecurrenceID, "jane@example.test", "accepted")
			if err != nil {
				t.Fatal(err)
			}
			result, err := Decode(reply)
			if err != nil {
				t.Fatal(err)
			}
			rid := result.Calendar.Events()[0].Props.Get("RECURRENCE-ID")
			if rid == nil || rid.Value != "20260915T090000" || rid.Params.Get("TZID") != "Europe/Zurich" || !reflect.DeepEqual(Values(result, "SEQUENCE"), []string{"5"}) {
				t.Fatal(string(reply))
			}
			projected := project(t, string(reply), "2026-09-15T00:00:00Z", "2026-09-16T00:00:00Z", "UTC")
			if len(projected) != 1 || projected[0].Start.Value != "2026-09-15T09:00:00+02:00" || projected[0].Key.RecurrenceID != "20260915T090000" {
				t.Fatal(projected)
			}
		})
	}
}

func TestReplyOccurrenceCopyChangesOnlySelectedAttendee(t *testing.T) {
	raw := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRRULE:FREQ=DAILY;COUNT=2\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	doc, e := Decode(raw)
	if e != nil {
		t.Fatal(e)
	}
	result, e := AttendeeOccurrenceCopy(doc, "20260915T090000Z", "me@example.test", "accepted")
	if e != nil {
		t.Fatal(e)
	}
	next, e := Decode(result)
	if e != nil {
		t.Fatal(e)
	}
	events := next.Calendar.Events()
	if len(events) != 2 {
		t.Fatal(string(result))
	}
	if events[0].Props.Get("ATTENDEE").Params.Get("PARTSTAT") != "NEEDS-ACTION" || events[1].Props.Get("ATTENDEE").Params.Get("PARTSTAT") != "ACCEPTED" {
		t.Fatal(string(result))
	}
}
