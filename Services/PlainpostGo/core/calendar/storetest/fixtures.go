package storetest

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Connection IDs (canonical UUIDs) and the calendar the cases use.
const (
	connA     calendar.ConnectionID = "10000000-0000-4000-8000-000000000001"
	connB     calendar.ConnectionID = "10000000-0000-4000-8000-000000000002"
	connC     calendar.ConnectionID = "10000000-0000-4000-8000-000000000003"
	calOne    calendar.CalendarID   = "calendar-1"
	calTwo    calendar.CalendarID   = "calendar-2"
	eventUID                        = "u1@example.test"
	resource1                       = "/calendars/one/e1.ics"
)

// eventICS is one event with an organizer and an attendee: its UID index row resolves an invitation.
const eventICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost//storetest//EN\r\nBEGIN:VEVENT\r\nUID:" + eventUID +
	"\r\nDTSTAMP:20260913T080000Z\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nSUMMARY:Planning\r\n" +
	"ORGANIZER:mailto:org@example.test\r\nATTENDEE:mailto:me@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func connection(account identity.AccountID, id calendar.ConnectionID, owner calendar.DeliveryOwner) calendar.Connection {
	return calendar.Connection{ID: id, Account: account, Generation: 1, Kind: "caldav", Endpoint: "https://calendar.example.test", Username: "fixture", AttendeeAddress: "me@example.test", Delivery: owner, Enabled: true}
}

func collection(id calendar.CalendarID, conn calendar.ConnectionID) calendar.Collection {
	return calendar.Collection{ID: id, Connection: conn, ProviderID: "/calendars/" + string(id) + "/", Name: string(id), Color: "#336699", Timezone: "Europe/Berlin", Writable: true, SyncCollection: true}
}

func res(account identity.AccountID, conn calendar.ConnectionID, cal calendar.CalendarID, provider, etag, data string) calendar.Resource {
	return calendar.Resource{Account: account, Connection: conn, Calendar: cal, Kind: "caldav", ProviderID: provider, Revision: etag, ScheduleTag: "s-" + etag, Data: []byte(data)}
}

// connected stores an enabled connection with one calendar.
func connected(t *testing.T, s Store, account identity.AccountID, conn calendar.ConnectionID, owner calendar.DeliveryOwner, cals ...calendar.CalendarID) {
	t.Helper()
	if err := s.PutConnection(t.Context(), connection(account, conn, owner), 0); err != nil {
		t.Fatalf("PutConnection: %v", err)
	}
	var cols []calendar.Collection
	for _, c := range cals {
		cols = append(cols, collection(c, conn))
	}
	if err := s.PutCollections(t.Context(), account, conn, 1, cols); err != nil {
		t.Fatalf("PutCollections: %v", err)
	}
}

// synced commits one complete batch of resources to a calendar.
func synced(t *testing.T, s Store, account identity.AccountID, conn calendar.ConnectionID, cal calendar.CalendarID, checkpoint string, resources ...calendar.Resource) {
	t.Helper()
	if err := s.CommitBatch(t.Context(), account, conn, 1, cal, calendar.Batch{Resources: resources, Checkpoint: checkpoint, Complete: true}); err != nil {
		t.Fatalf("CommitBatch: %v", err)
	}
}

func event(account identity.AccountID, conn calendar.ConnectionID, cal calendar.CalendarID, id calendar.EventID, provider, etag string) calendar.Event {
	return calendar.Event{ID: id, Key: calendar.EventKey{Account: account, Connection: conn, Calendar: cal, ProviderID: provider, UID: eventUID}, Revision: etag, Title: "Planning",
		Start: calendar.CalendarTime{Kind: "dateTime", Value: "2026-09-14T09:00:00Z"}, End: calendar.CalendarTime{Kind: "dateTime", Value: "2026-09-14T10:00:00Z"}}
}

// operation is an admitted, unfrozen edit of an event.
func editOperation(account identity.AccountID, conn calendar.ConnectionID, id string, title string) calendar.OperationRecord {
	c := calendar.Command{OperationID: id, Connection: conn, Generation: 1, Event: "event-1", Revision: "etag-1", Scope: "series", Edit: &calendar.Edit{Title: title}}
	return withBody(calendar.OperationRecord{Account: account, Command: c, Generation: 1, Receipt: calendar.Receipt{OperationID: id, Owner: "email", Calendar: "pending", Delivery: "pending", Event: c.Event}})
}

func withBody(op calendar.OperationRecord) calendar.OperationRecord {
	body, _ := json.Marshal(op.Command)
	op.RequestBody, op.Digest = body, sha256.Sum256(body)
	return op
}

// responseOperation is a frozen RSVP owned by a scheduling CalDAV server (nothing to mail).
func responseOperation(account identity.AccountID, conn calendar.ConnectionID, id string, hidden bool) calendar.OperationRecord {
	accepted := calendar.Participation("accepted")
	if hidden {
		accepted = "declined"
	}
	c := calendar.Command{OperationID: id, Connection: conn, Generation: 1, Event: "event-1", Invitation: "inv-1", Revision: "etag-1", Scope: "series", Response: &accepted}
	source := res(account, conn, calOne, resource1, "etag-1", eventICS)
	prepared := source
	prepared.Data = []byte(eventICS + "\r\n")
	op := calendar.OperationRecord{Account: account, Command: c, Generation: 1,
		Receipt: calendar.Receipt{OperationID: id, Owner: "caldav_server", Calendar: "pending", Delivery: "not_needed", Event: c.Event},
		Frozen:  &calendar.FrozenOperation{Source: source, Prepared: prepared, Target: collection(calOne, conn), TrustEpoch: 1, Attendee: "me@example.test", InvitationRevision: "r1", Hidden: hidden},
	}
	return withBody(op)
}

// createOperation is a frozen new event whose invitation Plainpost mails to guests.
func createOperation(account identity.AccountID, conn calendar.ConnectionID, id string, guests ...string) calendar.OperationRecord {
	create := &calendar.Create{Calendar: calOne, Title: "Planning", Repeat: "none", Conference: "none", Guests: guests,
		Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-09-14T11:00:00+02:00", Timezone: "Europe/Berlin"},
		End:   calendar.CalendarTime{Kind: "date_time", Value: "2026-09-14T12:00:00+02:00", Timezone: "Europe/Berlin"}}
	c := calendar.Command{OperationID: id, Connection: conn, Generation: 1, Scope: "occurrence", Create: create}
	source := res(account, conn, calOne, "/calendars/one/"+id+".ics", "", "")
	prepared := source
	prepared.Data = []byte(eventICS)
	op := calendar.OperationRecord{Account: account, Command: c, Generation: 1,
		Receipt: calendar.Receipt{OperationID: id, Owner: "email", Calendar: "pending", Delivery: "pending"},
		Frozen: &calendar.FrozenOperation{Source: source, Prepared: prepared, Target: collection(calOne, conn), TrustEpoch: 1,
			Mail: calendar.MailSubmission{ID: id, MessageID: "<" + id + "@example.test>", From: "me@example.test", To: guests, MIME: []byte("MIME")}},
	}
	return withBody(op)
}

func invitation(messageID string, trusted bool) calendar.Invitation {
	return calendar.Invitation{ID: "inv-1", MessageID: messageID, UID: eventUID, Organizer: "org@example.test", AttendeeAddress: "me@example.test",
		Method: "REQUEST", Revision: "r1", State: "actionable", Sequence: 1, Stamp: "20260913T080000Z", Trusted: trusted, Attendees: []string{"me@example.test"}}
}

func wantErr(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: err = %v, want %v", what, err, want)
	}
}

func must(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}
