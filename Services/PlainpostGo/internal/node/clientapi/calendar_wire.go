package clientapi

import calendarwire "github.com/allhappy-labs/plainpost/services/core/calendar/wire"

// The node-calendar-v1 codec, its closed schema and the wire DTOs live in
// core/calendar/wire, shared with the device core (phase 7, decision 3; P7-w1).
// These aliases keep the Node's names for its routes, cmd/ and the tests.

const (
	CalendarCommandBytes    = calendarwire.CalendarCommandBytes
	CalendarConnectionBytes = calendarwire.CalendarConnectionBytes
	CalendarWindowBytes     = calendarwire.CalendarWindowBytes
)

type (
	CalendarReceipt               = calendarwire.CalendarReceipt
	CalendarProblem               = calendarwire.CalendarProblem
	CalendarEvent                 = calendarwire.CalendarEvent
	CalendarCollection            = calendarwire.CalendarCollection
	CalendarConnection            = calendarwire.CalendarConnection
	CalendarCapabilities          = calendarwire.CalendarCapabilities
	CalendarGoogleAvailability    = calendarwire.CalendarGoogleAvailability
	CalendarConnectionsResult     = calendarwire.CalendarConnectionsResult
	CalendarGoogleConfiguration   = calendarwire.CalendarGoogleConfiguration
	CalendarCalDAVConfiguration   = calendarwire.CalendarCalDAVConfiguration
	CalendarConfiguration         = calendarwire.CalendarConfiguration
	CalendarConnectionCommand     = calendarwire.CalendarConnectionCommand
	CalendarDisconnectCommand     = calendarwire.CalendarDisconnectCommand
	CalendarConnectionRequest     = calendarwire.CalendarConnectionRequest
	CalendarConnectionsRequest    = calendarwire.CalendarConnectionsRequest
	CalendarConnectionResult      = calendarwire.CalendarConnectionResult
	CalendarWindowRequest         = calendarwire.CalendarWindowRequest
	CalendarWindowResult          = calendarwire.CalendarWindowResult
	CalendarEventRequest          = calendarwire.CalendarEventRequest
	CalendarEventResult           = calendarwire.CalendarEventResult
	CalendarCommandRequest        = calendarwire.CalendarCommandRequest
	CalendarCommandResult         = calendarwire.CalendarCommandResult
	CalendarInvitationReadRequest = calendarwire.CalendarInvitationReadRequest
	CalendarInvitationReadResult  = calendarwire.CalendarInvitationReadResult
	CalendarInvitation            = calendarwire.CalendarInvitation
	CalendarOperationReadRequest  = calendarwire.CalendarOperationReadRequest
	CalendarOperationReadResult   = calendarwire.CalendarOperationReadResult
)

// DecodeCalendarJSON and EncodeCalendarJSON are the codec's untagged decode and
// canonical emission (calendar_setup.go stores its journal result with them).
func DecodeCalendarJSON(raw []byte, value any) error {
	return calendarwire.DecodeCalendarJSON(raw, value)
}

func EncodeCalendarJSON(value any) ([]byte, error) { return calendarwire.EncodeCalendarJSON(value) }

func decodeCalendarFamily(raw []byte, kind string, value any) error {
	return calendarwire.DecodeFamily(raw, kind, value)
}

func encodeCalendarFamily(kind string, value any) ([]byte, error) {
	return calendarwire.EncodeFamily(kind, value)
}

// calendarProblem is the wire problem for a node-sync category.
func calendarProblem(category NodeSyncProblem) CalendarProblem {
	return CalendarProblem{Category: calendarwire.ProblemCategory(category)}
}
