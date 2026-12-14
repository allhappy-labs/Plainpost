package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
)

const CalendarCommandBytes = 256 << 10
const CalendarConnectionBytes = 64 << 10
const CalendarWindowBytes = 8 << 20

type CalendarReceipt = calendar.Receipt
type CalendarProblem struct {
	Category ProblemCategory `json:"category"`
	// Code is an optional bounded refinement of a conflict.
	Code string `json:"code,omitempty"`
}

// Public projections deliberately omit account IDs, EventKey and resource URLs.
type CalendarEvent struct {
	ID                string                 `json:"id"`
	ConnectionID      string                 `json:"connectionID"`
	CalendarID        string                 `json:"calendarID"`
	RecurrenceID      string                 `json:"recurrenceID"`
	Organizer         string                 `json:"organizer"`
	Revision          string                 `json:"revision"`
	Sequence          uint64                 `json:"sequence"`
	Stamp             string                 `json:"stamp"`
	Title             string                 `json:"title"`
	Location          string                 `json:"location"`
	Notes             string                 `json:"notes"`
	Start             calendar.CalendarTime  `json:"start"`
	End               calendar.CalendarTime  `json:"end"`
	Recurring         bool                   `json:"recurring"`
	Cancelled         bool                   `json:"cancelled"`
	AttendeeAddress   string                 `json:"attendeeAddress"`
	Response          calendar.Participation `json:"response"`
	CanEditOccurrence bool                   `json:"canEditOccurrence"`
	CanEditSeries     bool                   `json:"canEditSeries"`
	CanRespond        bool                   `json:"canRespond"`
	DisabledReason    string                 `json:"disabledReason"`
	ThreadID          string                 `json:"threadID"`
	MessageID         string                 `json:"messageID"`
	ProviderLink      string                 `json:"providerLink"`
	ConferenceURL     string                 `json:"conferenceURL"`
}
type CalendarCollection struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Color      string `json:"color"`
	Timezone   string `json:"timezone"`
	Writable   bool   `json:"writable"`
	Scheduling bool   `json:"scheduling"`
	Meet       bool   `json:"meet"`
}
type CalendarConnection struct {
	Calendars       []CalendarCollection   `json:"calendars"`
	ID              string                 `json:"id"`
	Generation      uint64                 `json:"generation"`
	Kind            calendar.ProviderKind  `json:"kind"`
	SendingMailbox  string                 `json:"sendingMailbox"`
	AttendeeAddress string                 `json:"attendeeAddress"`
	Delivery        calendar.DeliveryOwner `json:"delivery"`
	Enabled         bool                   `json:"enabled"`
}
type CalendarCapabilities struct {
	Version   uint64                     `json:"version"`
	Providers []string                   `json:"providers"`
	Enabled   bool                       `json:"enabled"`
	Google    CalendarGoogleAvailability `json:"google"`
}

// CalendarGoogleAvailability names the Node-configured Google Desktop-app
// client. ClientID is non-secret and present exactly when Configured.
type CalendarGoogleAvailability struct {
	Configured bool    `json:"configured"`
	ClientID   *string `json:"clientID"`
}
type CalendarConnectionsResult struct {
	Connections []CalendarConnection `json:"connections"`
}
type CalendarGoogleConfiguration struct {
	AuthorizationCode string `json:"authorizationCode"`
	CodeVerifier      string `json:"codeVerifier"`
	ClientID          string `json:"clientID"`
	RedirectURI       string `json:"redirectURI"`
}
type CalendarCalDAVConfiguration struct {
	Endpoint                string   `json:"endpoint"`
	Username                string   `json:"username"`
	Password                string   `json:"password"`
	ApprovedRedirectOrigins []string `json:"approvedRedirectOrigins"`
}
type CalendarConfiguration struct {
	Google *CalendarGoogleConfiguration `json:"google,omitempty"`
	CalDAV *CalendarCalDAVConfiguration `json:"caldav,omitempty"`
}
type CalendarConnectionCommand struct {
	OperationID        string                `json:"operationID"`
	ConnectionID       *string               `json:"connectionID,omitempty"`
	ExpectedGeneration uint64                `json:"expectedGeneration"`
	Kind               calendar.ProviderKind `json:"kind"`
	Configuration      CalendarConfiguration `json:"configuration"`
	SendingMailboxID   *string               `json:"sendingMailboxID"`
	AttendeeAddress    *string               `json:"attendeeAddress"`
}
type CalendarDisconnectCommand struct {
	OperationID        string `json:"operationID"`
	ConnectionID       string `json:"connectionID"`
	ExpectedGeneration uint64 `json:"expectedGeneration"`
}
type CalendarConnectionRequest struct {
	Command CalendarConnectionCommand `json:"command"`
}
type CalendarConnectionsRequest struct{}
type CalendarConnectionResult struct {
	Connection  CalendarConnection `json:"connection"`
	OperationID string             `json:"operationID"`
	State       calendar.StepState `json:"state"`
	// Code is "" or a bounded failure code such as "calendar_limit".
	Code string `json:"code"`
	// ApprovalOrigin is, with Code origin_approval_required only, the origin the
	// CalDAV server keeps the calendars on: the person approves it, and the
	// setup is retried with it in approvedRedirectOrigins (CAL-5).
	ApprovalOrigin string `json:"approvalOrigin,omitempty"`
}
type CalendarWindowRequest struct {
	Window calendar.Window `json:"window"`
	Cursor string          `json:"cursor"`
	// Refresh asks a first page to synchronize stale connections first; it is
	// present only as true. Prefetches and continuation pages read.
	Refresh bool `json:"refresh,omitempty"`
}
type CalendarWindowResult struct {
	Events      []CalendarEvent   `json:"events"`
	Window      calendar.Window   `json:"window"`
	Coverage    string            `json:"coverage"`
	RefreshedAt string            `json:"refreshedAt"`
	Failures    map[string]string `json:"failures"`
	NextCursor  string            `json:"nextCursor"`
}
type CalendarEventRequest struct {
	EventID string `json:"eventID"`
}
type CalendarEventResult struct {
	Event CalendarEvent `json:"event"`
}
type CalendarCommandRequest struct {
	Command calendar.Command `json:"command"`
}
type CalendarCommandResult struct {
	Receipt CalendarReceipt `json:"receipt"`
}
type CalendarInvitationReadRequest struct {
	MessageIDs []string `json:"messageIDs"`
}
type CalendarInvitationReadResult struct {
	Invitations []CalendarInvitation `json:"invitations"`
}

// CalendarInvitation is the native invitation projection. Display fields come
// only from the invitation's own payload. CalendarEventID is the Node-resolved
// projected event, or null when absent or ambiguous; EventID remains the
// invitation identity that response commands name.
type CalendarInvitation struct {
	ID              calendar.InvitationID  `json:"id"`
	Event           calendar.EventID       `json:"eventID"`
	MessageID       string                 `json:"messageID"`
	UID             string                 `json:"uid"`
	Organizer       string                 `json:"organizer"`
	AttendeeAddress string                 `json:"attendeeAddress"`
	RecurrenceID    string                 `json:"recurrenceID"`
	Method          string                 `json:"method"`
	Revision        string                 `json:"revision"`
	State           string                 `json:"state"`
	Sequence        uint64                 `json:"sequence"`
	Stamp           string                 `json:"stamp"`
	Title           string                 `json:"title"`
	Location        string                 `json:"location"`
	Start           *calendar.CalendarTime `json:"start"`
	End             *calendar.CalendarTime `json:"end"`
	MeetingURL      *string                `json:"meetingURL"`
	CalendarEventID *calendar.EventID      `json:"calendarEventID"`
}
type CalendarOperationReadRequest struct {
	OperationIDs []string `json:"operationIDs"`
}
type CalendarOperationReadResult struct {
	Receipts []CalendarReceipt `json:"receipts"`
	// UnknownOperationIDs lists requested IDs this account has never admitted.
	// It is the only definitive "not received" signal; other failures are problems.
	UnknownOperationIDs []string `json:"unknownOperationIDs"`
}

// DecodeCalendarJSON accepts ordering/whitespace but rejects duplicate, unknown,
// missing and null fields. Canonical emission is shared with the native codec.
func DecodeCalendarJSON(raw []byte, value any) error {
	if len(raw) == 0 || len(raw) > CalendarWindowBytes || !utf8.Valid(raw) {
		return ErrInvalidWire
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := inspectJSON(d); err != nil {
		return ErrInvalidWire
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return ErrInvalidWire
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return ErrInvalidWire
	}
	// Round-trip shape comparison rejects missing/null fields and case aliases.
	var input, output any
	inputDecoder := json.NewDecoder(bytes.NewReader(raw))
	inputDecoder.UseNumber()
	if err := inputDecoder.Decode(&input); err != nil {
		return ErrInvalidWire
	}
	if !validCalendarJSON(input) {
		return ErrInvalidWire
	}
	encoded, err := EncodeCalendarJSON(value)
	if err != nil {
		return err
	}
	outputDecoder := json.NewDecoder(bytes.NewReader(encoded))
	outputDecoder.UseNumber()
	if err := outputDecoder.Decode(&output); err != nil {
		return ErrInvalidWire
	}
	a, _ := json.Marshal(input)
	b, _ := json.Marshal(output)
	if !bytes.Equal(a, b) {
		return ErrInvalidWire
	}
	return nil
}
func EncodeCalendarJSON(value any) ([]byte, error) {
	// Struct fields need not be manually sorted; normalize through a number-safe tree.
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var object any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err = d.Decode(&object); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	if err = e.Encode(object); err != nil {
		return nil, err
	}
	raw = bytes.TrimSuffix(out.Bytes(), []byte{'\n'})
	if len(raw) > CalendarWindowBytes {
		return nil, ErrInvalidWire
	}
	return raw, nil
}
func validCalendarJSON(v any) bool {
	switch value := v.(type) {
	case json.Number:
		n, err := strconv.ParseUint(string(value), 10, 64)
		return err == nil && n <= nodecalendarv1.CounterMaximum
	case map[string]any:
		if _, ok := value["calendar"]; ok {
			if !calendarEnum(value["calendar"], nodecalendarv1.ReceiptCalendarValues()...) || !calendarEnum(value["delivery"], nodecalendarv1.ReceiptDeliveryValues()...) || !calendarEnum(value["owner"], nodecalendarv1.ReceiptOwnerValues()...) {
				return false
			}
		}
		if _, ok := value["value"]; ok {
			if !calendarEnum(value["kind"], nodecalendarv1.CalendarTimeKindValues()...) {
				return false
			}
			zone, ok := value["timezone"].(string)
			if !ok {
				return false
			}
			if _, err := time.LoadLocation(zone); err != nil || zone == "" {
				return false
			}
		}
		if response, ok := value["response"]; ok && !calendarEnum(response, nodecalendarv1.EventResponseValues()...) {
			return false
		}
		if scope, ok := value["scope"]; ok && !calendarEnum(scope, nodecalendarv1.CommandScopeValues()...) {
			return false
		}
		if owner, ok := value["owner"]; ok && !calendarEnum(owner, nodecalendarv1.ReceiptOwnerValues()...) {
			return false
		}
		for key, child := range value {
			if text, ok := child.(string); ok {
				max := 512
				switch key {
				case "notes":
					max = 1048576
				case "title", "location":
					max = 65536
				case "cursor", "nextCursor", "authorizationCode":
					max = 4096
				case "endpoint", "redirectURI", "providerLink", "meetingURL", "conferenceURL":
					max = 2048
				case "password":
					max = 16384
				case "timezone":
					max = 255
				}
				if len(text) > max || strings.ContainsRune(text, 0) {
					return false
				}
			}
			if !validCalendarJSON(child) {
				return false
			}
		}
	case []any:
		if len(value) > 10000 {
			return false
		}
		for _, child := range value {
			if !validCalendarJSON(child) {
				return false
			}
		}
	}
	return true
}
func calendarEnum(v any, values ...string) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	for _, value := range values {
		if s == value {
			return true
		}
	}
	return false
}
