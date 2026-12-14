package window

import (
	"encoding/base64"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The native (node-calendar-v1) forms of the engine's rows, redacted for the wire: the Node's routes and the device
// engine (P7-e1) answer with the same mappers (moved from clientapi's redact* functions, bodies unchanged).

// Connection is a connection's wire form, without its calendars.
func Connection(c calendar.Connection) wire.CalendarConnection {
	mailbox := ""
	if c.SendingMailbox != (identity.LogicalMailboxID{}) {
		mailbox = base64.RawURLEncoding.EncodeToString(c.SendingMailbox.Bytes())
	}
	return wire.CalendarConnection{Calendars: []wire.CalendarCollection{}, ID: string(c.ID), Generation: c.Generation, Kind: c.Kind, SendingMailbox: mailbox, AttendeeAddress: c.AttendeeAddress, Delivery: c.Delivery, Enabled: c.Enabled}
}

// Event is an event's wire form.
func Event(e calendar.Event) wire.CalendarEvent {
	return wire.CalendarEvent{ID: string(e.ID), ConnectionID: string(e.Key.Connection), CalendarID: string(e.Key.Calendar), RecurrenceID: e.Key.RecurrenceID, Organizer: e.Key.Organizer, Revision: e.Revision, Sequence: e.Sequence, Stamp: e.Stamp, Title: e.Title, Location: e.Location, Notes: e.Notes, Start: e.Start, End: e.End, Recurring: e.Recurring, Cancelled: e.Cancelled, AttendeeAddress: e.AttendeeAddress, Response: e.Response, CanEditOccurrence: e.CanEditOccurrence, CanEditSeries: e.CanEditSeries, CanRespond: e.CanRespond, DisabledReason: e.DisabledReason, ThreadID: e.ThreadID, MessageID: e.MessageID, ProviderLink: e.ProviderLink, ConferenceURL: FittedConferenceURL(e.ConferenceURL)}
}

// Collection fits display-only provider metadata to the closed nativeCollection schema: names are truncated to 512
// code points, colors longer than 64 code points are omitted, and a timezone is emitted only as a syntactically
// valid IANA-style name (a CalDAV VTIMEZONE contributes its TZID).
func Collection(c calendar.Collection) wire.CalendarCollection {
	return wire.CalendarCollection{ID: string(c.ID), Name: FittedCollectionName(c.Name), Color: FittedCollectionColor(c.Color), Timezone: CollectionZone(c.Timezone), Writable: c.Writable, Scheduling: c.Scheduling, Meet: c.Meet}
}
