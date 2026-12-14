// Package calendar defines the provider-neutral calendar domain contract.
package calendar

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	maxCreateTitle = 1024
	// Text the iCalendar line limit can always carry: 4 bytes a code point, 64 KiB.
	maxCreateLocation = 4096
	maxCreateNotes    = 16000
	// A new event starts within these years and lasts at most a year.
	minCreateYear       = 1970
	maxCreateYear       = 2100
	maxCreateGuestBytes = 320
	// MaxCreateGuests bounds one event's guests, as the closed schema does.
	MaxCreateGuests = 100
)

type ConnectionID string
type CalendarID string
type EventID string
type InvitationID string
type ProviderKind string
type DeliveryOwner string
type Participation string
type Scope string
type StepState string

type CalendarTime struct {
	Kind     string `json:"kind"`
	Value    string `json:"value"`
	Timezone string `json:"timezone"`
}

type EventKey struct {
	Account      identity.AccountID `json:"accountID"`
	Connection   ConnectionID       `json:"connectionID"`
	Calendar     CalendarID         `json:"calendarID"`
	ProviderID   string             `json:"providerID"`
	UID          string             `json:"uid"`
	Organizer    string             `json:"organizer"`
	RecurrenceID string             `json:"recurrenceID"`
}

type Event struct {
	// Projection-only source metadata never crosses the native wire. It correlates
	// a generated Google slot with its separately stored exception/tombstone.
	SeriesID       string `json:"-"`
	Exception      bool   `json:"-"`
	projectionOnly bool
	// OccurrenceOfSeries marks a resolved generated occurrence of a stored
	// series master; provider-owned instances must be resolved before a write.
	OccurrenceOfSeries bool `json:"-"`

	ID                EventID       `json:"id"`
	Key               EventKey      `json:"key"`
	Revision          string        `json:"revision"`
	Sequence          uint64        `json:"sequence"`
	Stamp             string        `json:"stamp"`
	Title             string        `json:"title"`
	Location          string        `json:"location"`
	Notes             string        `json:"notes"`
	Start             CalendarTime  `json:"start"`
	End               CalendarTime  `json:"end"`
	Recurring         bool          `json:"recurring"`
	Cancelled         bool          `json:"cancelled"`
	AttendeeAddress   string        `json:"attendeeAddress"`
	Response          Participation `json:"response"`
	CanEditOccurrence bool          `json:"canEditOccurrence"`
	CanEditSeries     bool          `json:"canEditSeries"`
	CanRespond        bool          `json:"canRespond"`
	DisabledReason    string        `json:"disabledReason"`
	ThreadID          string        `json:"threadID"`
	MessageID         string        `json:"messageID"`
	ProviderLink      string        `json:"providerLink"`
	// ConferenceURL is the event's video link: Google's hangoutLink or first video
	// entry point. CalDAV events have none.
	ConferenceURL string `json:"conferenceURL"`
}

type Connection struct {
	ID              ConnectionID              `json:"id"`
	Account         identity.AccountID        `json:"accountID"`
	Generation      uint64                    `json:"generation"`
	Kind            ProviderKind              `json:"kind"`
	Endpoint        string                    `json:"endpoint"`
	Username        string                    `json:"username"`
	SendingMailbox  identity.LogicalMailboxID `json:"sendingMailbox"`
	AttendeeAddress string                    `json:"attendeeAddress"`
	Delivery        DeliveryOwner             `json:"delivery"`
	Enabled         bool                      `json:"enabled"`
	// SetupFailed marks the visible, disabled row of a connection-creation
	// attempt that settled failed or uncertain. It is never an identity.
	SetupFailed bool `json:"-"`
}

type Collection struct {
	ID             CalendarID   `json:"id"`
	Connection     ConnectionID `json:"connectionID"`
	ProviderID     string       `json:"providerID"`
	Name           string       `json:"name"`
	Color          string       `json:"color"`
	Timezone       string       `json:"timezone"`
	Writable       bool         `json:"writable"`
	Scheduling     bool         `json:"scheduling"`
	SyncCollection bool         `json:"syncCollection"`
	// Unreadable marks a calendar whose events the account cannot read (a
	// free/busy-only share); the Node never synchronizes or indexes it.
	Unreadable bool `json:"unreadable,omitempty"`
	// Meet marks a Google calendar whose allowed conference solutions include
	// hangoutsMeet. Always false on CalDAV.
	Meet bool `json:"meet,omitempty"`
}

type Window struct {
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	Timezone string    `json:"timezone"`
}

// WindowRequest and WindowResult are the shared Go wire DTOs. Cursor values
// are Node-issued opaque strings; empty cursor starts a new window read.
type WindowRequest struct {
	Window Window `json:"window"`
	Cursor string `json:"cursor"`
}

func (request WindowRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Kind   string `json:"kind"`
		Window Window `json:"window"`
		Cursor string `json:"cursor"`
	}{
		Kind:   "node-calendar.window-request.v1",
		Window: request.Window,
		Cursor: request.Cursor,
	})
}

type WindowResult struct {
	Events      []Event                 `json:"events"`
	Window      Window                  `json:"window"`
	Coverage    string                  `json:"coverage"`
	RefreshedAt time.Time               `json:"refreshedAt"`
	Failures    map[ConnectionID]string `json:"failures"`
	NextCursor  string                  `json:"nextCursor"`
}

func (result WindowResult) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Kind        string                  `json:"kind"`
		Events      []Event                 `json:"events"`
		Window      Window                  `json:"window"`
		Coverage    string                  `json:"coverage"`
		RefreshedAt time.Time               `json:"refreshedAt"`
		Failures    map[ConnectionID]string `json:"failures"`
		NextCursor  string                  `json:"nextCursor"`
	}{
		Kind:        "node-calendar.window-result.v1",
		Events:      result.Events,
		Window:      result.Window,
		Coverage:    result.Coverage,
		RefreshedAt: result.RefreshedAt,
		Failures:    result.Failures,
		NextCursor:  result.NextCursor,
	})
}

type Resource struct {
	Account     identity.AccountID `json:"accountID"`
	Connection  ConnectionID       `json:"connectionID"`
	Kind        ProviderKind       `json:"kind"`
	Calendar    CalendarID         `json:"calendarID"`
	ProviderID  string             `json:"providerID"`
	Revision    string             `json:"revision"`
	ScheduleTag string             `json:"scheduleTag"`
	Data        []byte             `json:"data"`
	Deleted     bool               `json:"deleted"`
}

type Batch struct {
	// Reset replaces the collection generation atomically with this complete
	// snapshot. An incomplete batch must never reset data or advance checkpoints.
	Reset      bool       `json:"reset,omitempty"`
	Resources  []Resource `json:"resources"`
	Checkpoint string     `json:"checkpoint"`
	Complete   bool       `json:"complete"`
}

func ValidateBatch(batch Batch) error {
	if !batch.Complete {
		return ErrIncompleteBatch
	}
	return nil
}

type Edit struct {
	Title    string       `json:"title"`
	Location string       `json:"location"`
	Notes    string       `json:"notes"`
	Start    CalendarTime `json:"start"`
	End      CalendarTime `json:"end"`
}

// Create is a new event. Start and End are the same kind and name their zone;
// an all-day End is exclusive, as in iCalendar. Guests are lowercase.
type Create struct {
	Calendar   CalendarID   `json:"calendarID"`
	Title      string       `json:"title"`
	Location   string       `json:"location"`
	Notes      string       `json:"notes"`
	Start      CalendarTime `json:"start"`
	End        CalendarTime `json:"end"`
	Repeat     string       `json:"repeat"`
	Guests     []string     `json:"guests"`
	Conference string       `json:"conference"`
}

type Command struct {
	OperationID string         `json:"operationID"`
	Connection  ConnectionID   `json:"connectionID"`
	Generation  uint64         `json:"generation"`
	Event       EventID        `json:"eventID"`
	Invitation  InvitationID   `json:"invitationID"`
	Revision    string         `json:"revision"`
	Scope       Scope          `json:"scope"`
	Edit        *Edit          `json:"edit,omitempty"`
	Response    *Participation `json:"response,omitempty"`
	Create      *Create        `json:"create,omitempty"`
	// TargetCalendar chooses the destination calendar of a new attendee copy
	// when the connection has more than one eligible writable calendar.
	TargetCalendar *CalendarID `json:"targetCalendarID,omitempty"`
}

type Receipt struct {
	// SentCopy is durable journal progress kept separate from SMTP acceptance.
	// The closed node-calendar-v1 receipt schema does not carry it.
	SentCopy    string        `json:"-"`
	OperationID string        `json:"operationID"`
	Owner       DeliveryOwner `json:"owner"`
	Calendar    StepState     `json:"calendar"`
	Delivery    StepState     `json:"delivery"`
	Code        string        `json:"code"`
	Event       EventID       `json:"eventID"`
	Revision    string        `json:"revision"`
}

type Invitation struct {
	ReviewReason string `json:"-"`
	// Private parsed evidence never crosses the Task 7 JSON boundary.
	Attendees []string `json:"-"`
	Trusted   bool     `json:"-"`
	Payload   []byte   `json:"-"`

	ID              InvitationID `json:"id"`
	Event           EventID      `json:"eventID"`
	MessageID       string       `json:"messageID"`
	UID             string       `json:"uid"`
	Organizer       string       `json:"organizer"`
	AttendeeAddress string       `json:"attendeeAddress"`
	RecurrenceID    string       `json:"recurrenceID"`
	Method          string       `json:"method"`
	Revision        string       `json:"revision"`
	State           string       `json:"state"`
	Sequence        uint64       `json:"sequence"`
	Stamp           string       `json:"stamp"`
}

type WindowSnapshot struct {
	Events      []Event                 `json:"events"`
	Window      Window                  `json:"window"`
	Coverage    string                  `json:"coverage"`
	RefreshedAt time.Time               `json:"refreshedAt"`
	Failures    map[ConnectionID]string `json:"failures"`
	NextCursor  string                  `json:"nextCursor"`
}

func ValidateWindow(window Window) error {
	location, err := calendarLocation(window.Timezone)
	if err != nil {
		return err
	}
	if window.Start.IsZero() || window.End.IsZero() {
		return errors.New("missing_window_boundary")
	}
	start := window.Start.In(location)
	end := window.End.In(location)
	if !end.After(start) {
		return errors.New("invalid_interval")
	}
	if end.After(start.AddDate(0, 0, 31)) {
		return errors.New("window_exceeds_31_days")
	}
	return nil
}

func ValidateEvent(event Event, expectedAccount identity.AccountID) error {
	if event.ID == "" {
		return errors.New("missing_event_id")
	}
	if expectedAccount.IsZero() || event.Key.Account.IsZero() {
		return errors.New("missing_account_id")
	}
	if event.Key.Account != expectedAccount {
		return errors.New("foreign_account")
	}
	if event.Key.Connection == "" {
		return errors.New("missing_connection_id")
	}
	if event.Key.Calendar == "" {
		return errors.New("missing_calendar_id")
	}
	if event.Key.ProviderID == "" {
		return errors.New("missing_provider_id")
	}
	if event.Key.UID == "" {
		return errors.New("missing_uid")
	}
	start, startDateOnly, err := parseCalendarTime(event.Start)
	if err != nil {
		return errors.New("invalid_start: " + err.Error())
	}
	end, endDateOnly, err := parseCalendarTime(event.End)
	if err != nil {
		return errors.New("invalid_end: " + err.Error())
	}
	if startDateOnly != endDateOnly {
		return errors.New("incompatible_time_kinds")
	}
	// Zero-duration timed events are valid; all-day events span at least a day.
	if end.Before(start) || startDateOnly && !end.After(start) {
		return errors.New("invalid_interval")
	}
	// Edit flags come from trusted provider capability mapping. Some providers
	// expressly permit guest edits; the adapter revalidates that grant on write.
	return nil
}

func ValidateCommand(command Command) error {
	if command.OperationID == "" {
		return errors.New("missing_operation_id")
	}
	if command.Connection == "" {
		return errors.New("missing_connection_id")
	}
	if command.Generation == 0 {
		return errors.New("unsafe_generation")
	}
	if command.Create != nil {
		if command.Edit != nil || command.Response != nil {
			return errors.New("exactly_one_edit_response_or_create")
		}
		if command.Event != "" || command.Revision != "" || command.Invitation != "" || command.TargetCalendar != nil || command.Scope != "occurrence" {
			return errors.New("create_names_existing_event")
		}
		return ValidateCreate(*command.Create)
	}
	if command.Event == "" {
		return errors.New("missing_event_id")
	}
	if command.Revision == "" {
		return errors.New("missing_revision")
	}
	if command.Scope != "occurrence" && command.Scope != "series" {
		return errors.New("unsupported_scope")
	}
	if (command.Edit == nil) == (command.Response == nil) {
		return errors.New("exactly_one_edit_or_response")
	}
	if command.Edit != nil && command.Invitation != "" {
		return errors.New("unexpected_invitation_id")
	}
	// A response without an invitation answers a provider event the provider itself lets this attendee answer
	// (Google's own attendee): it never makes an attendee copy, so it names no destination.
	if command.Response != nil && command.Invitation == "" && command.TargetCalendar != nil {
		return errors.New("missing_invitation_id")
	}
	if command.Response != nil && !validParticipation(*command.Response) {
		return errors.New("invalid_response")
	}
	if command.TargetCalendar != nil && (command.Response == nil || *command.TargetCalendar == "" || len(*command.TargetCalendar) > 512) {
		return errors.New("invalid_target_calendar")
	}
	if command.Edit != nil {
		if err := validateEdit(*command.Edit); err != nil {
			return err
		}
	}
	return nil
}

func CanEdit(event Event, scope Scope) bool {
	if event.Cancelled {
		return false
	}
	return (scope == "occurrence" && event.CanEditOccurrence) ||
		(scope == "series" && event.CanEditSeries)
}

func calendarLocation(name string) (*time.Location, error) {
	if name == "" {
		return nil, errors.New("missing_timezone")
	}
	if !CanonicalTimeZone(name) {
		return nil, errors.New("invalid_timezone")
	}
	if cached, ok := calendarLocations.Load(name); ok {
		return cached.(*time.Location), nil
	}
	location, err := time.LoadLocation(name)
	if err != nil {
		return nil, errors.New("invalid_timezone")
	}
	calendarLocations.Store(name, location)
	return location, nil
}

// calendarLocations caches successful zone loads by exact name: LoadLocation
// reads the zoneinfo file on every call, and sorts and projections ask per
// event. Failures are not cached.
var calendarLocations sync.Map

// IsFloating reports a floating wall time: a date_time without a zone, which
// every viewer reads in their own zone.
func (t CalendarTime) IsFloating() bool {
	return t.Kind == "date_time" && t.Timezone == ""
}

// parseCalendarTime reads a floating time as its wall clock in UTC; callers
// that place it in a view use parseCalendarTimeIn.
func parseCalendarTime(value CalendarTime) (time.Time, bool, error) {
	return parseCalendarTimeIn(value, time.UTC)
}

func parseCalendarTimeIn(value CalendarTime, view *time.Location) (time.Time, bool, error) {
	if value.IsFloating() {
		parsed, err := time.Parse("2006-01-02T15:04:05", value.Value)
		if err != nil || parsed.Format("2006-01-02T15:04:05") != value.Value {
			return time.Time{}, false, errors.New("invalid_floating_date_time")
		}
		return WallInstant(parsed, view), false, nil
	}
	location, err := calendarLocation(value.Timezone)
	if err != nil {
		return time.Time{}, false, err
	}
	switch value.Kind {
	case "date":
		parsed, err := time.Parse("2006-01-02", value.Value)
		if err != nil || parsed.Format("2006-01-02") != value.Value {
			return time.Time{}, false, errors.New("invalid_date")
		}
		return WallDay(parsed.Year(), parsed.Month(), parsed.Day(), location), true, nil
	case "date_time":
		if parsed, err := time.Parse(time.RFC3339, value.Value); err == nil {
			_, encodedOffset := parsed.Zone()
			_, zoneOffset := parsed.In(location).Zone()
			if encodedOffset != zoneOffset {
				return time.Time{}, false, errors.New("invalid_timezone_offset")
			}
			return parsed.In(location), false, nil
		}
		parsed, err := time.Parse("2006-01-02T15:04:05", value.Value)
		if err != nil || parsed.Format("2006-01-02T15:04:05") != value.Value {
			return time.Time{}, false, errors.New("invalid_date_time")
		}
		local := WallInstant(parsed, location)
		if !wallClock(local).Equal(parsed) {
			// A wall time a DST gap skips.
			return time.Time{}, false, errors.New("invalid_local_date_time")
		}
		return local, false, nil
	default:
		return time.Time{}, false, errors.New("invalid_time_kind")
	}
}

// WallInstant reads wall's date and clock (its location ignored) as local time
// in loc, as RFC 5545 §3.3.5 does: a wall time a DST fold repeats is its first
// occurrence, and one a gap skips is read with the offset before the gap, so it
// lands as far past the gap's end as it was meant to be past its start (New
// York's 02:30 on a spring day is 03:30 EDT, Santiago's skipped midnight is
// 01:00). time.Date says neither and in practice differs east and west of UTC.
func WallInstant(wall time.Time, loc *time.Location) time.Time {
	naive := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), 0, time.UTC)
	t := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), 0, loc)
	if got := wallClock(t); !got.Equal(naive) {
		// A gap: t is one side of the transition. The offset before the gap is
		// t's own when t fell before it, else the one just before t's zone began.
		_, before := t.Zone()
		if got.After(naive) {
			start, _ := t.ZoneBounds()
			_, before = start.Add(-time.Second).Zone()
		}
		return naive.Add(-time.Duration(before) * time.Second).In(loc)
	}
	// Only a zone change within a day of t can repeat its wall time.
	if start, end := t.ZoneBounds(); (start.IsZero() || t.Sub(start) >= 24*time.Hour) && (end.IsZero() || end.Sub(t) > 24*time.Hour) {
		return t
	}
	first := t
	for _, probe := range []time.Time{t.Add(-24 * time.Hour), t.Add(24 * time.Hour)} {
		_, offset := probe.Zone()
		candidate := naive.Add(-time.Duration(offset) * time.Second).In(loc)
		if candidate.Before(first) && wallClock(candidate).Equal(naive) {
			first = candidate
		}
	}
	return first
}

// WallDay is the first instant of a date in loc: its midnight, or the gap's end
// where a DST change skips midnight.
func WallDay(year int, month time.Month, day int, loc *time.Location) time.Time {
	return WallInstant(time.Date(year, month, day, 0, 0, 0, 0, time.UTC), loc)
}

// SkippedWall reports a wall time loc's DST gap skips.
func SkippedWall(wall time.Time, loc *time.Location) bool {
	naive := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), 0, time.UTC)
	return !wallClock(WallInstant(wall, loc)).Equal(naive)
}

// wallClock is t's local date and clock as a UTC time, to the second.
func wallClock(t time.Time) time.Time {
	_, offset := t.Zone()
	return time.Unix(t.Unix()+int64(offset), 0).UTC()
}

func validateEdit(edit Edit) error {
	if (edit.Start.Kind == "" || edit.Start.Kind == "date_time") && edit.Start.Value == "" && edit.Start.Timezone == "" && (edit.End.Kind == "" || edit.End.Kind == "date_time") && edit.End.Value == "" && edit.End.Timezone == "" {
		return nil
	}
	if edit.Start.Timezone == "" || edit.End.Timezone == "" {
		// Edits always name the zone they were made in.
		return errors.New("invalid_edit_timezone")
	}
	start, startDateOnly, err := parseCalendarTime(edit.Start)
	if err != nil {
		return errors.New("invalid_edit_start: " + err.Error())
	}
	end, endDateOnly, err := parseCalendarTime(edit.End)
	if err != nil {
		return errors.New("invalid_edit_end: " + err.Error())
	}
	if startDateOnly != endDateOnly {
		return errors.New("incompatible_edit_time_kinds")
	}
	if !end.After(start) {
		return errors.New("invalid_edit_interval")
	}
	return nil
}

// ValidateCreate applies the rules the closed schema can't state: a real interval
// in a resolvable zone, and valid, lowercase, unique guest addresses.
func ValidateCreate(c Create) error {
	if c.Calendar == "" || len(c.Calendar) > 512 {
		return errors.New("invalid_create_calendar")
	}
	if strings.TrimSpace(c.Title) == "" || utf8.RuneCountInString(c.Title) > maxCreateTitle {
		return errors.New("invalid_create_title")
	}
	if utf8.RuneCountInString(c.Location) > maxCreateLocation || utf8.RuneCountInString(c.Notes) > maxCreateNotes {
		return errors.New("invalid_create_text")
	}
	if strings.ContainsFunc(c.Title+c.Location, unicode.IsControl) || strings.ContainsFunc(c.Notes, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
	}) {
		return errors.New("invalid_create_text")
	}
	if c.Start.Timezone == "" || c.End.Timezone == "" {
		return errors.New("invalid_create_timezone")
	}
	start, startDateOnly, err := parseCalendarTime(c.Start)
	if err != nil {
		return errors.New("invalid_create_start: " + err.Error())
	}
	end, endDateOnly, err := parseCalendarTime(c.End)
	if err != nil {
		return errors.New("invalid_create_end: " + err.Error())
	}
	if startDateOnly != endDateOnly {
		return errors.New("incompatible_create_time_kinds")
	}
	if !end.After(start) {
		return errors.New("invalid_create_interval")
	}
	if start.Year() < minCreateYear || start.Year() > maxCreateYear || end.After(start.AddDate(1, 0, 0)) {
		return errors.New("invalid_create_range")
	}
	switch c.Repeat {
	case "none", "daily", "weekdays", "weekly", "monthly", "yearly":
	default:
		return errors.New("invalid_create_repeat")
	}
	switch c.Conference {
	case "none", "google_meet":
	default:
		return errors.New("invalid_create_conference")
	}
	if len(c.Guests) > MaxCreateGuests {
		return errors.New("too_many_create_guests")
	}
	seen := make(map[string]bool, len(c.Guests))
	for _, guest := range c.Guests {
		if len(guest) > maxCreateGuestBytes || guest != strings.ToLower(guest) || !validMailAddress(guest) || seen[guest] {
			return errors.New("invalid_create_guest")
		}
		seen[guest] = true
	}
	return nil
}

func validParticipation(value Participation) bool {
	switch value {
	case "needsAction", "accepted", "tentative", "declined":
		return true
	default:
		return false
	}
}
