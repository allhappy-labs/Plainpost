package calendar

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestBatchResetRequiresCompleteEnumeration(t *testing.T) {
	if err := ValidateBatch(Batch{Reset: true}); !errors.Is(err, ErrIncompleteBatch) {
		t.Fatal("incomplete reset accepted")
	}
	if err := ValidateBatch(Batch{Complete: true, Reset: true}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(Batch{Complete: true, Reset: true})
	if err != nil || !strings.Contains(string(raw), `"reset":true`) {
		t.Fatalf("%s %v", raw, err)
	}
}

func TestEventKeyKeepsConnectionAndRecurrenceIdentity(t *testing.T) {
	a := EventKey{Connection: "c1", Calendar: "cal", UID: "u", RecurrenceID: "20261025T090000"}
	b := a
	b.Connection = "c2"
	if a == b {
		t.Fatal("cross-connection event collision")
	}
	b = a
	b.RecurrenceID = "20261101T090000"
	if a == b {
		t.Fatal("recurrence identity collision")
	}
}

func TestCalendarValidationRejectsEmptyEventID(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000001")
	event := validEvent(account)
	event.ID = ""

	if err := ValidateEvent(event, account); err == nil || !strings.Contains(err.Error(), "event_id") {
		t.Fatalf("ValidateEvent() = %v, want event_id error", err)
	}
}

func TestCalendarValidationRejectsForeignEventAccount(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000001")
	foreign := testAccount(t, "20000000-0000-4000-8000-000000000002")

	if err := ValidateEvent(validEvent(foreign), account); err == nil || !strings.Contains(err.Error(), "foreign_account") {
		t.Fatalf("ValidateEvent() = %v, want foreign_account error", err)
	}
}

func TestCalendarValidationAllowsDateOnlyExclusiveEnd(t *testing.T) {
	window := Window{Start: time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC), Timezone: "Europe/Zurich"}
	if err := ValidateWindow(window); err != nil {
		t.Fatalf("ValidateWindow() = %v", err)
	}

	account := testAccount(t, "10000000-0000-4000-8000-000000000001")
	event := validEvent(account)
	event.Start = CalendarTime{Kind: "date", Value: "2026-10-25", Timezone: "Europe/Zurich"}
	event.End = CalendarTime{Kind: "date", Value: "2026-10-26", Timezone: "Europe/Zurich"}
	if err := ValidateEvent(event, account); err != nil {
		t.Fatalf("ValidateEvent() = %v", err)
	}
}

func TestCalendarValidationRejectsInclusiveDateOnlyEnd(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000001")
	event := validEvent(account)
	event.Start = CalendarTime{Kind: "date", Value: "2026-10-25", Timezone: "Europe/Zurich"}
	event.End = CalendarTime{Kind: "date", Value: "2026-10-25", Timezone: "Europe/Zurich"}

	if err := ValidateEvent(event, account); err == nil || !strings.Contains(err.Error(), "interval") {
		t.Fatalf("ValidateEvent() = %v, want interval error", err)
	}
}

func TestCalendarValidationRejectsInvalidLocalDate(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000001")
	event := validEvent(account)
	event.Start.Value = "2026-02-30T09:00:00"

	if err := ValidateEvent(event, account); err == nil || !strings.Contains(err.Error(), "start") {
		t.Fatalf("ValidateEvent() = %v, want start error", err)
	}
}

func TestCalendarValidationRejectsInvalidTimezone(t *testing.T) {
	window := Window{Start: time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC), Timezone: "Mars/Olympus"}
	if err := ValidateWindow(window); err == nil || !strings.Contains(err.Error(), "timezone") {
		t.Fatalf("ValidateWindow() = %v, want timezone error", err)
	}
}

func TestCalendarValidationRejectsReversedInterval(t *testing.T) {
	window := Window{Start: time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC), Timezone: "Europe/Zurich"}
	if err := ValidateWindow(window); err == nil || !strings.Contains(err.Error(), "interval") {
		t.Fatalf("ValidateWindow() = %v, want interval error", err)
	}
}

func TestCalendarValidationRejectsWindowOverThirtyOneLocalDays(t *testing.T) {
	location, err := time.LoadLocation("Europe/Zurich")
	if err != nil {
		t.Fatal(err)
	}
	window := Window{Start: time.Date(2026, 10, 1, 0, 0, 0, 0, location), End: time.Date(2026, 11, 2, 0, 0, 0, 0, location), Timezone: "Europe/Zurich"}
	if err := ValidateWindow(window); err == nil || !strings.Contains(err.Error(), "31_days") {
		t.Fatalf("ValidateWindow() = %v, want 31_days error", err)
	}
}

func TestCalendarValidationRejectsCommandWithEditAndResponse(t *testing.T) {
	command := validCommand()
	response := Participation("accepted")
	command.Response = &response

	if err := ValidateCommand(command); err == nil || !strings.Contains(err.Error(), "exactly_one") {
		t.Fatalf("ValidateCommand() = %v, want exactly_one error", err)
	}
}

// A response without its invitation answers a provider event as its own attendee (ResponseService decides whether
// the provider allows it); it never makes an attendee copy, so it can't name a destination.
func TestCalendarValidationResponseWithoutInvitationNamesNoDestination(t *testing.T) {
	command := validCommand()
	command.Edit = nil
	response := Participation("accepted")
	command.Response = &response

	if err := ValidateCommand(command); err != nil {
		t.Fatalf("ValidateCommand() = %v, want an attendee's own answer", err)
	}
	target := CalendarID("calendar")
	command.TargetCalendar = &target
	if err := ValidateCommand(command); err == nil || !strings.Contains(err.Error(), "invitation") {
		t.Fatalf("ValidateCommand() = %v, want invitation error", err)
	}
}

func TestCalendarValidationRejectsEditWithInvitation(t *testing.T) {
	command := validCommand()
	command.Invitation = "invitation-1"

	if err := ValidateCommand(command); err == nil || !strings.Contains(err.Error(), "invitation") {
		t.Fatalf("ValidateCommand() = %v, want invitation error", err)
	}
}

func TestCalendarSchemaBindsInvitationToCommandVariant(t *testing.T) {
	for name, wire := range map[string][]byte{
		"response without invitation naming a destination": []byte(`{"command":{"connectionID":"connection-1","eventID":"event-1","generation":1,"invitationID":"","operationID":"operation-1","response":"accepted","revision":"revision-1","scope":"occurrence","targetCalendarID":"calendar-1"},"kind":"node-calendar.command-request.v1"}`),
		"edit with invitation":                             []byte(`{"command":{"connectionID":"connection-1","edit":{"end":{"kind":"date_time","timezone":"Europe/Zurich","value":"2026-10-25T10:00:00"},"location":"","notes":"","start":{"kind":"date_time","timezone":"Europe/Zurich","value":"2031-10-25T09:00:00"},"title":""},"eventID":"event-1","generation":1,"invitationID":"invitation-1","operationID":"operation-1","revision":"revision-1","scope":"occurrence"},"kind":"node-calendar.command-request.v1"}`),
	} {
		t.Run(name, func(t *testing.T) {
			rejectCalendarSchema(t, "invalid-command", wire)
		})
	}
}

func TestCalendarValidationRejectsUnsupportedCommandScope(t *testing.T) {
	command := validCommand()
	command.Scope = "this_and_future"

	if err := ValidateCommand(command); err == nil || !strings.Contains(err.Error(), "unsupported_scope") {
		t.Fatalf("ValidateCommand() = %v, want unsupported_scope error", err)
	}
}

func TestCalendarValidationHonorsExplicitProviderAttendeeEditCapability(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000001")
	event := validEvent(account)
	event.AttendeeAddress = "attendee@example.test"
	event.CanRespond = true
	event.CanEditOccurrence = true

	if err := ValidateEvent(event, account); err != nil {
		t.Fatalf("ValidateEvent() rejected explicit provider capability: %v", err)
	}
	if !CanEdit(event, "occurrence") || CanEdit(event, "series") {
		t.Fatal("provider occurrence capability did not retain its scope")
	}
	event.CanEditOccurrence = false
	if CanEdit(event, "occurrence") || CanEdit(event, "series") {
		t.Fatal("ordinary attendee gained edit permission")
	}
}

func TestCalendarValidationCanEditRespectsScopeAndCancellation(t *testing.T) {
	event := Event{CanEditOccurrence: true, CanEditSeries: true}
	if !CanEdit(event, "occurrence") || !CanEdit(event, "series") {
		t.Fatal("editable event lost scope permissions")
	}
	event.Cancelled = true
	if CanEdit(event, "occurrence") || CanEdit(event, "series") {
		t.Fatal("cancelled event remained editable")
	}
}

func TestCalendarWindowWireCarriesOpaquePaginationCursors(t *testing.T) {
	window := Window{Start: time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC), Timezone: "Europe/Zurich"}
	request, err := json.Marshal(WindowRequest{Window: window, Cursor: "node-issued-cursor"})
	if err != nil || !strings.Contains(string(request), `"cursor":"node-issued-cursor"`) {
		t.Fatalf("window request wire = %s, %v", request, err)
	}
	result, err := json.Marshal(WindowResult{Events: []Event{}, Window: window, Coverage: "complete", RefreshedAt: time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC), Failures: map[ConnectionID]string{}, NextCursor: "node-issued-next-cursor"})
	if err != nil || !strings.Contains(string(result), `"nextCursor":"node-issued-next-cursor"`) {
		t.Fatalf("window result wire = %s, %v", result, err)
	}
	validateCalendarSchema(t, "window-request", request)
	validateCalendarSchema(t, "window-result", result)
	snapshot, err := json.Marshal(WindowSnapshot{NextCursor: "node-issued-snapshot-cursor"})
	if err != nil || !strings.Contains(string(snapshot), `"nextCursor":"node-issued-snapshot-cursor"`) {
		t.Fatalf("window snapshot wire = %s, %v", snapshot, err)
	}
}

func validateCalendarSchema(t *testing.T, name string, wire []byte) {
	t.Helper()
	root := calendarRepoRoot(t)
	path := filepath.Join(t.TempDir(), name+".json")
	if err := os.WriteFile(path, wire, 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("npx", "--yes", "ajv-cli@5", "validate", "--spec=draft2020", "--strict=false", "-s", filepath.Join(root, "Protocol/node-calendar-v1/node-calendar.schema.json"), "-d", path)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s does not validate against node-calendar-v1 schema: %v\n%s", name, err, output)
	}
}

func rejectCalendarSchema(t *testing.T, name string, wire []byte) {
	t.Helper()
	root := calendarRepoRoot(t)
	path := filepath.Join(t.TempDir(), name+".json")
	if err := os.WriteFile(path, wire, 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("npx", "--yes", "ajv-cli@5", "validate", "--spec=draft2020", "--strict=false", "-s", filepath.Join(root, "Protocol/node-calendar-v1/node-calendar.schema.json"), "-d", path)
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatalf("%s unexpectedly validates against node-calendar-v1 schema: %s", name, output)
	}
}

func calendarRepoRoot(t *testing.T) string {
	t.Helper()
	directory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(directory, "Protocol/node-calendar-v1/node-calendar.schema.json")); err == nil {
			return directory
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			t.Fatal("calendar repository root not found")
		}
		directory = parent
	}
}

func validEvent(account identity.AccountID) Event {
	return Event{
		ID:    "event-1",
		Key:   EventKey{Account: account, Connection: "connection-1", Calendar: "calendar-1", ProviderID: "provider-1", UID: "uid-1"},
		Start: CalendarTime{Kind: "date_time", Value: "2026-10-25T09:00:00", Timezone: "Europe/Zurich"},
		End:   CalendarTime{Kind: "date_time", Value: "2026-10-25T10:00:00", Timezone: "Europe/Zurich"},
	}
}

func validCommand() Command {
	return Command{
		OperationID: "operation-1", Connection: "connection-1", Generation: 1, Event: "event-1", Revision: "1", Scope: "occurrence",
		Edit: &Edit{Title: "Updated"},
	}
}

func testAccount(t *testing.T, value string) identity.AccountID {
	t.Helper()
	account, err := identity.ParseAccountID(value)
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func TestAttendeeCannotEditOrganizerFields(t *testing.T) {
	event := Event{CanRespond: true, CanEditOccurrence: false, CanEditSeries: false}
	if CanEdit(event, "occurrence") || CanEdit(event, "series") {
		t.Fatal("attendee gained organizer write access")
	}
}

func TestCalendarSchemaNativeInvitationAndUnknownOperations(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(calendarRepoRoot(t), "Protocol/node-calendar-v1/fixtures/protocol-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct{ Families, Failures map[string]string }
	if err = json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"invitationReadResult", "operationReadResult"} {
		validateCalendarSchema(t, name, []byte(vectors.Families[name]))
	}
	for _, name := range []string{"invitationReadResultMissingNullable", "operationReadResultMissingUnknown", "invitationReadResultUnknownField"} {
		rejectCalendarSchema(t, name, []byte(vectors.Failures[name]))
	}
}

// validCreateForTest's event is fixed; the workers that judge it against a clock run on createEpoch, a day before.
func validCreateForTest() Create {
	return Create{
		Calendar: "cal", Title: "Planning", Repeat: "none", Guests: []string{"ada@example.test"}, Conference: "none",
		Start: CalendarTime{Kind: "date_time", Value: "2031-10-25T09:30:00", Timezone: "Europe/Zurich"},
		End:   CalendarTime{Kind: "date_time", Value: "2031-10-25T10:00:00", Timezone: "Europe/Zurich"},
	}
}

func TestValidateCommandAcceptsExactlyOneOfEditResponseCreate(t *testing.T) {
	accepted := Participation("accepted")
	edit := &Edit{Title: "x"}
	create := validCreateForTest()
	base := Command{OperationID: "op", Connection: "c", Generation: 1, Scope: "occurrence"}
	named := base
	named.Event, named.Revision = "e", "r"
	responding := named
	responding.Invitation = "i"
	cases := []struct {
		name string
		q    Command
		fn   func(*Command)
		ok   bool
	}{
		{"edit", named, func(q *Command) { q.Edit = edit }, true},
		{"response", responding, func(q *Command) { q.Response = &accepted }, true},
		{"create", base, func(q *Command) { q.Create = &create }, true},
		{"none", named, func(*Command) {}, false},
		{"edit and create", base, func(q *Command) { q.Edit, q.Create = edit, &create }, false},
		{"response and create", base, func(q *Command) { q.Response, q.Create = &accepted, &create }, false},
		{"create naming an event", named, func(q *Command) { q.Create = &create }, false},
		{"create for a series", base, func(q *Command) { q.Create, q.Scope = &create, "series" }, false},
		{"create with a target", base, func(q *Command) { target := CalendarID("x"); q.Create, q.TargetCalendar = &create, &target }, false},
		{"edit without an event", base, func(q *Command) { q.Edit = edit }, false},
	}
	for _, c := range cases {
		q := c.q
		c.fn(&q)
		if err := ValidateCommand(q); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestValidateCreateRejectsEndBeforeStart(t *testing.T) {
	c := validCreateForTest()
	c.End.Value = "2026-10-25T09:00:00"
	if err := ValidateCreate(c); err == nil {
		t.Fatal("end before start accepted")
	}
	c.End.Value = c.Start.Value
	if err := ValidateCreate(c); err == nil {
		t.Fatal("empty interval accepted")
	}
}

func TestValidateCreateRules(t *testing.T) {
	many := make([]string, MaxCreateGuests+1)
	for i := range many {
		many[i] = "g" + strings.Repeat("x", i) + "@example.test"
	}
	bad := map[string]func(*Create){
		"blank title":    func(c *Create) { c.Title = "  " },
		"long title":     func(c *Create) { c.Title = strings.Repeat("é", 1025) },
		"unknown repeat": func(c *Create) { c.Repeat = "hourly" },
		"unknown link":   func(c *Create) { c.Conference = "zoom" },
		"mixed kinds":    func(c *Create) { c.End = CalendarTime{Kind: "date", Value: "2026-10-26", Timezone: "Europe/Zurich"} },
		"floating":       func(c *Create) { c.Start.Timezone = "" },
		"unknown zone":   func(c *Create) { c.Start.Timezone = "Mars/Olympus" },
		"uppercase":      func(c *Create) { c.Guests = []string{"Ada@example.test"} },
		"duplicate":      func(c *Create) { c.Guests = []string{"a@example.test", "a@example.test"} },
		"not an address": func(c *Create) { c.Guests = []string{"ada"} },
		"long location":  func(c *Create) { c.Location = strings.Repeat("a", 4097) },
		"long notes":     func(c *Create) { c.Notes = strings.Repeat("a", 16001) },
		"title newline":  func(c *Create) { c.Title = "a\nb" },
		"location tab":   func(c *Create) { c.Location = "a\tb" },
		"notes control":  func(c *Create) { c.Notes = "a\x01b" },
		"year 1":         func(c *Create) { c.Start.Value = "0001-01-01T00:00:00"; c.End.Value = "0001-01-01T01:00:00" },
		"year 1969":      func(c *Create) { c.Start.Value = "1969-12-31T00:00:00"; c.End.Value = "1969-12-31T01:00:00" },
		"year 2101":      func(c *Create) { c.Start.Value = "2101-01-01T00:00:00"; c.End.Value = "2101-01-01T01:00:00" },
		"over a year":    func(c *Create) { c.End.Value = "2032-10-25T10:00:00" },
		"too many":       func(c *Create) { c.Guests = many },
	}
	for name, mutate := range bad {
		c := validCreateForTest()
		mutate(&c)
		if ValidateCreate(c) == nil {
			t.Errorf("%s accepted", name)
		}
	}
	multiline := validCreateForTest()
	multiline.Notes = "one\r\ntwo\n\tthree"
	multiline.End.Value = "2032-10-25T09:30:00" // exactly a year
	if err := ValidateCreate(multiline); err != nil {
		t.Fatal(err)
	}
	allDay := validCreateForTest()
	allDay.Start = CalendarTime{Kind: "date", Value: "2026-10-25", Timezone: "Europe/Zurich"}
	allDay.End = CalendarTime{Kind: "date", Value: "2026-10-26", Timezone: "Europe/Zurich"}
	if err := ValidateCreate(allDay); err != nil {
		t.Fatal(err)
	}
}
