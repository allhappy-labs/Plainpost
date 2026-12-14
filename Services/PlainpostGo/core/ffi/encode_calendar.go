package ffi

import (
	"strconv"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The calendar window's response, written by hand (G5, phase 7 plan "Performance gates"). A 2,000-event month went
// through json.Marshal's reflection and then its re-validation of CalendarWindowResult's MarshalJSON output: more
// than half of the call. These writers produce exactly json.Marshal's bytes (encode_calendar_test.go compares them,
// with every member set and on hostile strings), so nothing on the wire changes.

// encodeCalendarWindowResponse is encodeResponse for an ok CalendarWindowResult.
func encodeCalendarWindowResponse(result *api.CalendarWindowResult) []byte {
	b := make([]byte, 0, 256+640*len(result.Events))
	b = append(b, `{"ok":true,"result":{"kind":"CalendarWindowResult","events":`...)
	if result.Events == nil {
		b = append(b, "null"...)
	} else {
		b = append(b, '[')
		for i := range result.Events {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendCalendarWindowEvent(b, &result.Events[i])
		}
		b = append(b, ']')
	}
	b = append(b, `,"accounts":`...)
	b = appendMarshal(b, result.Accounts) // a few small states
	return append(b, "}}"...)
}

func appendCalendarWindowEvent(b []byte, e *api.CalendarWindowEvent) []byte {
	b = append(b, `{"accountID":`...)
	b = appendJSONString(b, e.AccountID)
	b = append(b, `,"color":`...)
	b = appendJSONString(b, e.Color)
	b = append(b, `,"startInstant":`...)
	b = strconv.AppendInt(b, e.StartInstant, 10)
	b = append(b, `,"endInstant":`...)
	b = strconv.AppendInt(b, e.EndInstant, 10)
	if e.StartDay != nil {
		b = append(b, `,"startDay":`...)
		b = appendJSONString(b, *e.StartDay)
	}
	if e.EndDay != nil {
		b = append(b, `,"endDay":`...)
		b = appendJSONString(b, *e.EndDay)
	}
	b = append(b, `,"event":`...)
	b = appendCalendarWireEvent(b, &e.Event)
	return append(b, '}')
}

func appendCalendarWireEvent(b []byte, e *api.CalendarWireEvent) []byte {
	b = append(b, `{"id":`...)
	b = appendJSONString(b, e.ID)
	b = append(b, `,"revision":`...)
	b = appendJSONString(b, e.Revision)
	b = append(b, `,"sequence":`...)
	b = strconv.AppendInt(b, e.Sequence, 10)
	b = append(b, `,"stamp":`...)
	b = appendJSONString(b, e.Stamp)
	b = append(b, `,"title":`...)
	b = appendJSONString(b, e.Title)
	b = append(b, `,"location":`...)
	b = appendJSONString(b, e.Location)
	b = append(b, `,"notes":`...)
	b = appendJSONString(b, e.Notes)
	b = append(b, `,"start":`...)
	b = appendCalendarWireEventTime(b, e.Start)
	b = append(b, `,"end":`...)
	b = appendCalendarWireEventTime(b, e.End)
	b = append(b, `,"recurring":`...)
	b = strconv.AppendBool(b, e.Recurring)
	b = append(b, `,"cancelled":`...)
	b = strconv.AppendBool(b, e.Cancelled)
	b = append(b, `,"attendeeAddress":`...)
	b = appendJSONString(b, e.AttendeeAddress)
	if e.Response != nil {
		b = append(b, `,"response":`...)
		b = appendJSONString(b, string(*e.Response))
	}
	b = append(b, `,"canEditOccurrence":`...)
	b = strconv.AppendBool(b, e.CanEditOccurrence)
	b = append(b, `,"canEditSeries":`...)
	b = strconv.AppendBool(b, e.CanEditSeries)
	b = append(b, `,"canRespond":`...)
	b = strconv.AppendBool(b, e.CanRespond)
	b = append(b, `,"disabledReason":`...)
	b = appendJSONString(b, e.DisabledReason)
	b = append(b, `,"threadID":`...)
	b = appendJSONString(b, e.ThreadID)
	b = append(b, `,"messageID":`...)
	b = appendJSONString(b, e.MessageID)
	b = append(b, `,"providerLink":`...)
	b = appendJSONString(b, e.ProviderLink)
	b = append(b, `,"connectionID":`...)
	b = appendJSONString(b, e.ConnectionID)
	b = append(b, `,"calendarID":`...)
	b = appendJSONString(b, e.CalendarID)
	b = append(b, `,"recurrenceID":`...)
	b = appendJSONString(b, e.RecurrenceID)
	b = append(b, `,"organizer":`...)
	b = appendJSONString(b, e.Organizer)
	b = append(b, `,"conferenceURL":`...)
	b = appendJSONString(b, e.ConferenceURL)
	return append(b, '}')
}

func appendCalendarWireEventTime(b []byte, t api.CalendarWireEventTime) []byte {
	b = append(b, `{"kind":`...)
	b = appendJSONString(b, string(t.Kind))
	b = append(b, `,"value":`...)
	b = appendJSONString(b, t.Value)
	b = append(b, `,"timezone":`...)
	b = appendJSONString(b, t.Timezone)
	return append(b, '}')
}

// encodeCalendarInvitationsResponse is encodeResponse for an ok CalendarInvitationsResult (200 invitations a read).
func encodeCalendarInvitationsResponse(result *api.CalendarInvitationsResult) []byte {
	b := make([]byte, 0, 128+640*len(result.Invitations))
	b = append(b, `{"ok":true,"result":{"kind":"CalendarInvitationsResult","invitations":`...)
	if result.Invitations == nil {
		b = append(b, "null"...)
	} else {
		b = append(b, '[')
		for i := range result.Invitations {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendCalendarWireInvitation(b, &result.Invitations[i])
		}
		b = append(b, ']')
	}
	if result.IngestPending != nil { // omitzero: a nil slice is left out, an empty one isn't
		b = append(b, `,"ingestPending":`...)
		b = appendStrings(b, result.IngestPending)
	}
	return append(b, "}}"...)
}

func appendCalendarWireInvitation(b []byte, v *api.CalendarWireInvitation) []byte {
	b = append(b, `{"id":`...)
	b = appendJSONString(b, v.ID)
	b = append(b, `,"eventID":`...)
	b = appendJSONString(b, v.EventID)
	b = append(b, `,"messageID":`...)
	b = appendJSONString(b, v.MessageID)
	b = append(b, `,"uid":`...)
	b = appendJSONString(b, v.UID)
	b = append(b, `,"organizer":`...)
	b = appendJSONString(b, v.Organizer)
	b = append(b, `,"attendeeAddress":`...)
	b = appendJSONString(b, v.AttendeeAddress)
	b = append(b, `,"recurrenceID":`...)
	b = appendJSONString(b, v.RecurrenceID)
	b = append(b, `,"method":`...)
	b = appendJSONString(b, v.Method)
	b = append(b, `,"revision":`...)
	b = appendJSONString(b, v.Revision)
	b = append(b, `,"state":`...)
	b = appendJSONString(b, string(v.State))
	b = append(b, `,"sequence":`...)
	b = strconv.AppendInt(b, v.Sequence, 10)
	b = append(b, `,"stamp":`...)
	b = appendJSONString(b, v.Stamp)
	b = append(b, `,"title":`...)
	b = appendJSONString(b, v.Title)
	b = append(b, `,"location":`...)
	b = appendJSONString(b, v.Location)
	if v.Start != nil {
		b = append(b, `,"start":`...)
		b = appendCalendarWireEventTime(b, *v.Start)
	}
	if v.End != nil {
		b = append(b, `,"end":`...)
		b = appendCalendarWireEventTime(b, *v.End)
	}
	if v.MeetingURL != nil {
		b = append(b, `,"meetingURL":`...)
		b = appendJSONString(b, *v.MeetingURL)
	}
	if v.CalendarEventID != nil {
		b = append(b, `,"calendarEventID":`...)
		b = appendJSONString(b, *v.CalendarEventID)
	}
	return append(b, '}')
}
