package ffi

import (
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

const validDraft = `{"title":"Planning","guests":["Ann@Example.com"],"location":"","notes":"","startInstant":1762938000000,
	"endInstant":1762941600000,"allDay":false,"timeZone":"Europe/Berlin","repeat":"none","meeting":"none","calendarID":"cal_1",
	"calendar":{"id":"cal_1","name":"Work","color":"#000000","timezone":"Europe/Berlin","writable":true,"scheduling":true,"meet":false}}`

func validateDraft(t *testing.T, handle int64, draft string) []byte {
	t.Helper()
	return Call(handle, []byte(`{"request":{"kind":"ValidateCalendarDraft","draft":`+draft+`,"now":1762930000000}}`))
}

// P7-t1: ValidateCalendarDraft answers admission.ValidateDraft's create or problem, on a reader before any file.
func TestValidateCalendarDraftAnswersTheCreate(t *testing.T) {
	handle, _ := openCore(t, map[string]any{"role": "reader"}, Host{})
	result := mustOK(t, decodeResponse(t, validateDraft(t, handle, validDraft))).ValidateCalendarDraftResult
	if result == nil || result.Problem != nil || result.Create == nil {
		t.Fatalf("result %+v, want a create", result)
	}
	create := result.Create
	if create.CalendarID != "cal_1" || create.Title != "Planning" || !reflect.DeepEqual(create.Guests, []string{"ann@example.com"}) ||
		create.Start.Value != "2025-11-12T10:00:00+01:00" || create.Start.Timezone != "Europe/Berlin" || create.Conference != "none" {
		t.Errorf("create %+v", create)
	}
}

// Each problem maps field for field; a code without a field or a guest marshals neither.
func TestValidateCalendarDraftAnswersTheProblem(t *testing.T) {
	handle, _ := openCore(t, nil, Host{})
	for name, c := range map[string]struct{ from, to, want string }{
		"missing title":  {`"title":"Planning"`, `"title":"  "`, `{"code":"missingTitle"}`},
		"title too long": {`"title":"Planning"`, `"title":"` + strings.Repeat("a", 1025) + `"`, `{"code":"tooLong","field":"title"}`},
		"control":        {`"location":""`, `"location":"a\u0007"`, `{"code":"invalidCharacters","field":"location"}`},
		"guest":          {`"guests":["Ann@Example.com"]`, `"guests":["not an address"]`, `{"code":"invalidGuest","guest":"not an address"}`},
		"no calendar": {`,
	"calendar":{"id":"cal_1","name":"Work","color":"#000000","timezone":"Europe/Berlin","writable":true,"scheduling":true,"meet":false}`, ``, `{"code":"noCalendar"}`},
		"zone": {`"timeZone":"Europe/Berlin"`, `"timeZone":"UTC+1"`, `{"code":"invalidTimeZone"}`},
	} {
		draft := strings.Replace(validDraft, c.from, c.to, 1)
		raw := string(validateDraft(t, handle, draft))
		if !strings.Contains(raw, `"problem":`+c.want) || strings.Contains(raw, `"create"`) {
			t.Errorf("%s: %s, want problem %s", name, raw, c.want)
		}
	}
}

// P7-t1: ResolveCalendarTimes is calendar-time-v1's rule (ResolveTimes) in request order; an unknown view zone is
// the caller's mistake.
func TestResolveCalendarTimes(t *testing.T) {
	handle, _ := openCore(t, map[string]any{"role": "reader"}, Host{})
	request := `{"request":{"kind":"ResolveCalendarTimes","viewTimeZone":"America/New_York","spans":[
		{"start":{"kind":"date_time","value":"2026-03-10T09:00:00+01:00","timezone":"Europe/Berlin"},"end":{"kind":"date_time","value":"2026-03-10T10:00:00+01:00","timezone":"Europe/Berlin"}},
		{"start":{"kind":"date","value":"2026-03-10","timezone":"Europe/Berlin"},"end":{"kind":"date","value":"2026-03-11","timezone":"Europe/Berlin"}},
		{"start":{"kind":"date_time","value":"2026-03-10T09:00:00","timezone":"Europe/Berlin"},"end":{"kind":"date_time","value":"2026-03-10T25:00:00","timezone":"Europe/Berlin"}},
		{"start":{"kind":"date_time","value":"2026-03-10T09:00:00","timezone":"UTC+1"},"end":{"kind":"date_time","value":"2026-03-10T10:00:00","timezone":"UTC+1"}}]}}`
	raw := string(Call(handle, []byte(request)))
	want := `"spans":[{"startInstant":1773129600000,"endInstant":1773133200000},` +
		`{"startInstant":1773115200000,"endInstant":1773201600000,"startDay":"2026-03-10","endDay":"2026-03-11"},` +
		`{"refused":"end"},{"refused":"start"}]`
	if !strings.Contains(raw, want) {
		t.Errorf("got %s\nwant %s", raw, want)
	}
	bad := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"ResolveCalendarTimes","viewTimeZone":"Local","spans":[]}}`)))
	if bad.Ok || bad.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Errorf("Local view zone: %+v, want invalid_request", bad)
	}
}

// Decision 11's one date rule: the merged window's instants and days are ResolveTimes' in the window's zone, whatever
// the engine answered, and an event whose times don't resolve isn't drawn.
func TestCalendarWindowResolvesTheEventTimes(t *testing.T) {
	direct := &fakeCalendarEngine{}
	direct.answer = func(call CalendarCall) (api.Result, error) {
		if call.Kind != api.CalendarWindowKind {
			return direct.defaultAnswer(call)
		}
		allDay := fakeEvent("all-day", "cal")
		allDay.Start = api.CalendarWireEventTime{Kind: api.CalendarWireTimeKindDate, Value: "2026-11-11", Timezone: "Asia/Tokyo"}
		allDay.End = api.CalendarWireEventTime{Kind: api.CalendarWireTimeKindDate, Value: "2026-11-12", Timezone: "Asia/Tokyo"}
		wall := fakeEvent("wall", "cal") // 10:00 in Berlin
		refused := fakeEvent("refused", "cal")
		refused.Start.Value = "2026-11-11T10:00:00+05:00" // not Berlin's offset
		id := call.AccountIDs[0]
		return api.Result{CalendarWindowResult: &api.CalendarWindowResult{
			Events: []api.CalendarWindowEvent{
				{AccountID: id, StartInstant: 1, EndInstant: 2, Event: wall},
				{AccountID: id, StartInstant: 3, EndInstant: 4, Event: refused},
				{AccountID: id, StartInstant: 5, EndInstant: 6, Event: allDay},
			},
			Accounts: []api.CalendarAccountState{{AccountID: id}},
		}}, nil
	}
	withCalendar(t, &fakeCalendarEngine{}, direct, nil, nil)
	handle, _ := openCore(t, nil, newRecorder().host())
	seedMailSources(t, handle)
	window := mustOK(t, calendarCall(t, handle, `{"kind":"CalendarWindow","accountIDs":["acc_direct"],
		"window":{"start":"2026-11-09T00:00:00Z","end":"2026-11-16T00:00:00Z","timezone":"America/New_York"},"showDeclined":true}`)).CalendarWindowResult
	type got struct {
		id         string
		start, end int64
		days       string
	}
	var events []got
	for _, e := range window.Events {
		days := ""
		if e.StartDay != nil && e.EndDay != nil {
			days = *e.StartDay + ".." + *e.EndDay
		}
		events = append(events, got{e.Event.ID, e.StartInstant, e.EndInstant, days})
	}
	want := []got{
		// 2026-11-11 00:00 in New York (UTC-5), not Tokyo's day.
		{"all-day", 1794373200000, 1794459600000, "2026-11-11..2026-11-12"},
		// 10:00 in Berlin (UTC+1) is 09:00Z.
		{"wall", 1794387600000, 1794387600000, ""},
	}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("events %+v, want %+v", events, want)
	}
}
