package calendarical

import (
	"context"
	"fmt"
	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const invitationFixture = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:invite-1\r\nDTSTAMP:20260913T080000Z\r\nSEQUENCE:1\r\nDTSTART:20260914T090000Z\r\nORGANIZER:mailto:organizer@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.test\r\nSUMMARY:Meeting\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestInvitationParseSemanticRevisionAndRecurrence(t *testing.T) {
	a, err := ParseInvitations([]byte(invitationFixture))
	if err != nil || len(a) != 1 {
		t.Fatalf("%v %v", a, err)
	}
	b, err := ParseInvitations([]byte(strings.Replace(invitationFixture, "SUMMARY:Meeting", "SUMMARY:Meet\r\n ing", 1)))
	if err != nil || a[0].Revision != b[0].Revision {
		t.Fatal("folding changes semantic revision", err)
	}
	if a[0].Stamp != "2026-09-13T08:00:00Z" || a[0].Attendees[0] != "me@example.test" {
		t.Fatalf("%+v", a)
	}
	c, err := ParseInvitations([]byte(strings.Replace(invitationFixture, "UID:invite-1", "UID:invite-1\r\nRECURRENCE-ID:20260914T090000Z", 1)))
	if err != nil || c[0].RecurrenceID != "2026-09-14T09:00:00Z" {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := ParseInvitations([]byte("broken")); err == nil {
		t.Fatal("malformed accepted")
	}
}

func TestInvitationReconcilePreservesResponseAndCancellation(t *testing.T) {
	existing := strings.Replace(invitationFixture, "NEEDS-ACTION", "ACCEPTED", 1)
	update := strings.Replace(strings.Replace(invitationFixture, "SEQUENCE:1", "SEQUENCE:2", 1), "SUMMARY:Meeting", "SUMMARY:Changed", 1)
	invitations, err := ParseInvitations([]byte(update))
	if err != nil {
		t.Fatal(err)
	}
	v := invitations[0]
	v.AttendeeAddress = "me@example.test"
	data, err := ReconcileInvitation(calendar.Resource{Data: []byte(existing)}, v)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Decode(data)
	if err != nil || doc.Calendar.Events()[0].Props.Get("ATTENDEE").Params.Get("PARTSTAT") != "ACCEPTED" || textProp(doc.Calendar.Events()[0].Component, "SUMMARY") != "Changed" {
		t.Fatalf("response lost %s %v", data, err)
	}
	cancel := strings.Replace(update, "METHOD:REQUEST", "METHOD:CANCEL", 1)
	invitations, err = ParseInvitations([]byte(cancel))
	if err != nil {
		t.Fatal(err)
	}
	v = invitations[0]
	v.AttendeeAddress = "me@example.test"
	data, err = ReconcileInvitation(calendar.Resource{Data: data}, v)
	if err != nil || !strings.Contains(string(data), "STATUS:CANCELLED") {
		t.Fatalf("cancel %s %v", data, err)
	}
	v.Organizer = "impostor"
	if _, err := ReconcileInvitation(calendar.Resource{Data: []byte(existing)}, v); err == nil {
		t.Fatal("organizer mismatch applied")
	}
}

func TestInvitationRejectsInvalidRecurrenceIdentity(t *testing.T) {
	raw := strings.Replace(invitationFixture, "UID:invite-1", "UID:invite-1\r\nRECURRENCE-ID:garbage", 1)
	if _, err := ParseInvitations([]byte(raw)); err == nil {
		t.Fatal("invalid recurrence identity accepted")
	}
}
func TestInvitationSameRevisionTimezoneConflict(t *testing.T) {
	raw := strings.Replace(invitationFixture, "BEGIN:VEVENT", "BEGIN:VTIMEZONE\r\nTZID:Custom\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT", 1)
	a, err := ParseInvitations([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseInvitations([]byte(strings.ReplaceAll(raw, "+0100", "+0200")))
	if err != nil {
		t.Fatal(err)
	}
	if a[0].Revision == b[0].Revision {
		t.Fatal("timezone semantics omitted from revision")
	}
}

func TestInvitationFirstDetachedOccurrenceFromLinkedMaster(t *testing.T) {
	master := strings.Replace(invitationFixture, "DTSTART:20260914T090000Z", "DTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRRULE:FREQ=DAILY;COUNT=3", 1)
	for _, method := range []string{"REQUEST", "CANCEL"} {
		t.Run(method, func(t *testing.T) {
			payload := strings.ReplaceAll(strings.ReplaceAll(invitationFixture, "METHOD:REQUEST", "METHOD:"+method), "SEQUENCE:1", "SEQUENCE:2")
			payload = strings.Replace(payload, "DTSTART:20260914T090000Z", "RECURRENCE-ID:20260915T090000Z\r\nDTSTART:20260915T110000Z\r\nDTEND:20260915T120000Z", 1)
			rows, err := ParseInvitations([]byte(payload))
			if err != nil {
				t.Fatal(err)
			}
			v := rows[0]
			v.AttendeeAddress = "me@example.test"
			result, err := ReconcileInvitation(calendar.Resource{Data: []byte(master)}, v)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := Decode(result)
			if err != nil {
				t.Fatal(err)
			}
			if len(doc.Calendar.Events()) != 2 || textProp(doc.Calendar.Events()[0].Component, "RRULE") != "FREQ=DAILY;COUNT=3" || textProp(doc.Calendar.Events()[0].Component, "DTSTART") != "20260914T090000Z" {
				t.Fatalf("master changed: %s", result)
			}
			exception := doc.Calendar.Events()[1].Component
			if textProp(exception, "RECURRENCE-ID") != "20260915T090000Z" || exception.Props.Get("RRULE") != nil {
				t.Fatalf("bad exception: %s", result)
			}
			if method == "REQUEST" && textProp(exception, "DTSTART") != "20260915T110000Z" {
				t.Fatalf("update lost: %s", result)
			}
			if method == "CANCEL" && textProp(exception, "STATUS") != "CANCELLED" {
				t.Fatalf("tombstone missing: %s", result)
			}
			// A separate detached occurrence must survive materializing this one.
			other := strings.ReplaceAll(payload, "20260915", "20260916")
			other = strings.ReplaceAll(other, "METHOD:"+method, "METHOD:REQUEST")
			otherDoc, _ := Decode([]byte(other))
			oldDoc, _ := Decode([]byte(master))
			oldDoc.Calendar.Children = append(oldDoc.Calendar.Children, otherDoc.Calendar.Events()[0].Component)
			withOther, _ := encode(oldDoc.Calendar)
			preserved, e := ReconcileInvitation(calendar.Resource{Data: withOther}, v)
			if e != nil {
				t.Fatal(e)
			}
			preservedDoc, _ := Decode(preserved)
			if len(preservedDoc.Calendar.Events()) != 3 || textProp(preservedDoc.Calendar.Events()[1].Component, "RECURRENCE-ID") != "20260916T090000Z" {
				t.Fatalf("other exception lost: %s", preserved)
			}
			bad := strings.ReplaceAll(payload, "20260915", "20260920")
			invalid, _ := ParseInvitations([]byte(bad))
			invalid[0].AttendeeAddress = v.AttendeeAddress
			if _, err := ReconcileInvitation(calendar.Resource{Data: []byte(master)}, invalid[0]); err == nil {
				t.Fatal("nonmember occurrence imported")
			}
		})
	}
}
func invitationZone(id, offset string) string {
	return "BEGIN:VTIMEZONE\r\nTZID:" + id + "\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:" + offset + "\r\nTZOFFSETTO:" + offset + "\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n"
}
func TestInvitationRequestReconcilesRequiredTimezoneDefinitions(t *testing.T) {
	for _, existingZone := range []bool{false, true} {
		t.Run(fmt.Sprint(existingZone), func(t *testing.T) {
			old := invitationFixture
			if existingZone {
				old = strings.Replace(old, "BEGIN:VEVENT", invitationZone("Custom", "+0100")+"BEGIN:VEVENT", 1)
				old = strings.Replace(old, "DTSTART:20260914T090000Z", "DTSTART;TZID=Custom:20260914T090000", 1)
			}
			old = strings.Replace(old, "BEGIN:VEVENT", invitationZone("Unrelated", "+0400")+"BEGIN:VEVENT", 1)
			payload := strings.Replace(invitationFixture, "BEGIN:VEVENT", invitationZone("Custom", "+0200")+"BEGIN:VEVENT", 1)
			payload = strings.Replace(payload, "DTSTART:20260914T090000Z", "DTSTART;TZID=Custom:20260914T090000\r\nDTEND;TZID=Custom:20260914T100000", 1)
			payload = strings.Replace(payload, "SEQUENCE:1", "SEQUENCE:2", 1)
			rows, err := ParseInvitations([]byte(payload))
			if err != nil {
				t.Fatal(err)
			}
			v := rows[0]
			v.AttendeeAddress = "me@example.test"
			result, err := ReconcileInvitation(calendar.Resource{Data: []byte(old)}, v)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := Decode(result)
			if err != nil {
				t.Fatal(err)
			}
			window := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
			events, err := Project(context.Background(), doc, calendar.EventKey{}, window)
			if err != nil || len(events) != 1 || events[0].Start.Value != "2026-09-14T07:00:00Z" {
				t.Fatalf("wrong effective instant %+v %v", events, err)
			}
			if !strings.Contains(string(result), "TZID:Unrelated") {
				t.Fatal("unrelated zone lost")
			}
			if existingZone {
				oldDoc, _ := Decode([]byte(old))
				other := cloneComponent(oldDoc.Calendar.Events()[0].Component)
				other.Props.SetText("UID", "other")
				oldDoc.Calendar.Children = append(oldDoc.Calendar.Children, other)
				shared, _ := encode(oldDoc.Calendar)
				if _, e := ReconcileInvitation(calendar.Resource{Data: shared}, v); e == nil {
					t.Fatal("zone replacement changed retained component")
				}
			}
			collision := strings.Replace(payload, "BEGIN:VEVENT", invitationZone("Custom", "+0300")+"BEGIN:VEVENT", 1)
			bad, _ := ParseInvitations([]byte(collision))
			bad[0].AttendeeAddress = v.AttendeeAddress
			if _, err := ReconcileInvitation(calendar.Resource{Data: []byte(old)}, bad[0]); err == nil {
				t.Fatal("ambiguous TZID accepted")
			}
		})
	}
}

func TestInvitationDetailsSelectOwnOccurrenceAndBoundLinks(t *testing.T) {
	raw := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:series\r\nDTSTAMP:20260913T080000Z\r\nDTSTART;TZID=Europe/Zurich:20260917T093000\r\nDTEND;TZID=Europe/Zurich:20260917T103000\r\nRRULE:FREQ=WEEKLY;COUNT=3\r\nORGANIZER:mailto:anna@example.test\r\nATTENDEE:mailto:me@example.test\r\nSUMMARY:Weekly sync\r\nLOCATION:Room 4 http://insecure.example.test\r\nX-GOOGLE-CONFERENCE:https://meet.example.test/abc\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:series\r\nDTSTAMP:20260913T080000Z\r\nRECURRENCE-ID;TZID=Europe/Zurich:20260924T093000\r\nDTSTART;TZID=Europe/Zurich:20260924T140000\r\nDURATION:PT45M\r\nORGANIZER:mailto:anna@example.test\r\nATTENDEE:mailto:me@example.test\r\nSUMMARY:Moved sync\r\nLOCATION:https://user:secret@evil.example.test/x https://video.example.test/moved\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	rows, err := ParseInvitations(raw)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	master, err := InvitationDetails(rows[0])
	if err != nil || master.Title != "Weekly sync" || master.Start == nil || master.Start.Value != "2026-09-17T09:30:00+02:00" || master.Start.Timezone != "Europe/Zurich" || master.MeetingURL == nil || *master.MeetingURL != "https://meet.example.test/abc" {
		t.Fatalf("master details = %+v %v", master, err)
	}
	moved, err := InvitationDetails(rows[1])
	if err != nil || moved.Title != "Moved sync" || moved.End == nil || moved.End.Value != "2026-09-24T14:45:00+02:00" || moved.MeetingURL == nil || *moved.MeetingURL != "https://video.example.test/moved" {
		t.Fatalf("occurrence details = %+v %v", moved, err)
	}
	other := rows[1]
	other.RecurrenceID = "2026-10-01T07:30:00Z"
	if _, err := InvitationDetails(other); err == nil {
		t.Fatal("details for an occurrence the payload does not carry")
	}
	// Display fields fit the closed nativeInvitation schema: title and
	// location at most 512 code points, meeting URLs at most 1024.
	if got := displayText(strings.Repeat("é", 600) + "\x00"); utf8.RuneCountInString(got) != 512 || !utf8.ValidString(got) || strings.Contains(got, "\x00") {
		t.Fatal("display text not bounded to 512 code points", utf8.RuneCountInString(got))
	}
	if got := displayText(strings.Repeat("😀", 512)); utf8.RuneCountInString(got) != 512 {
		t.Fatal("display text at the bound was truncated")
	}
	long := "https://meet.example.test/" + strings.Repeat("a", 1024-len("https://meet.example.test/"))
	if got := meetingURL(long); got != long {
		t.Fatal("meeting URL at the 1024 code point bound rejected")
	}
	if got := meetingURL(long + "a"); got != "" {
		t.Fatal("meeting URL over the 1024 code point bound accepted")
	}
}
