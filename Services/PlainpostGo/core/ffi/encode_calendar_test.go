package ffi

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// G5: the hand-written calendar window response is json.Marshal's bytes: every member set, hostile strings, optional
// members absent, nil and empty events.

func TestCalendarWindowEncodesAsJSONMarshal(t *testing.T) {
	hostile := "Q\"uote\\ <b>&amp;</b>    \x01\x1f\t\n\r\b\f é 😀 \xff\xfe end"
	day, response, refreshed, coverage := "2026-11-16", api.CalendarWireResponseDeclined, "2026-11-16T09:00:00Z", "complete"
	code := api.CalendarWireProblemCode("rate_limited")
	event := api.CalendarWireEvent{ID: hostile, Revision: hostile, Sequence: -3, Stamp: hostile, Title: hostile, Location: hostile,
		Notes: strings.Repeat(hostile, 40), Start: api.CalendarWireEventTime{Kind: "date_time", Value: hostile, Timezone: hostile},
		End: api.CalendarWireEventTime{Kind: "date"}, Recurring: true, AttendeeAddress: hostile, Response: &response,
		CanEditSeries: true, DisabledReason: hostile, ThreadID: hostile, MessageID: hostile, ProviderLink: hostile,
		ConnectionID: hostile, CalendarID: hostile, RecurrenceID: hostile, Organizer: hostile, ConferenceURL: hostile}
	plain := api.CalendarWireEvent{ID: "e", Start: api.CalendarWireEventTime{Kind: "date"}, End: api.CalendarWireEventTime{Kind: "date"}}
	for name, result := range map[string]*api.CalendarWindowResult{
		"hostile": {Events: []api.CalendarWindowEvent{
			{AccountID: hostile, Color: hostile, StartInstant: -1, EndInstant: 1 << 62, StartDay: &day, EndDay: &day, Event: event},
			{AccountID: "a", Color: "#3366ff", Event: plain},
		}, Accounts: []api.CalendarAccountState{
			{AccountID: hostile, Route: api.CalendarRouteDirect, Stale: true, RefreshedAt: &refreshed, Coverage: &coverage,
				Problem: &api.CalendarWireProblem{Category: api.CalendarWireProblemCategoryUnavailable, Code: &code}},
			{AccountID: "b", Route: api.CalendarRouteNode},
		}},
		"empty":     {Events: []api.CalendarWindowEvent{}, Accounts: []api.CalendarAccountState{}},
		"nil":       {},
		"no states": {Events: []api.CalendarWindowEvent{{AccountID: "a", Event: plain}}},
	} {
		requireMarshalBytes(t, name, api.ResponseEnvelope{Ok: true, Result: &api.Result{CalendarWindowResult: result}})
	}
}

func TestCalendarInvitationsEncodeAsJSONMarshal(t *testing.T) {
	hostile := "Q\"uote\\ <b>&amp;</b> \u2028\u2029 \x01\x1f\t\n\r\b\f é 😀 \xff\xfe end"
	link, event := hostile, hostile
	full := api.CalendarWireInvitation{ID: hostile, EventID: hostile, MessageID: hostile, UID: hostile, Organizer: hostile, AttendeeAddress: hostile,
		RecurrenceID: hostile, Method: "REQUEST", Revision: hostile, State: api.CalendarWireInvitationStateActionable, Sequence: 1 << 40, Stamp: hostile,
		Title: strings.Repeat(hostile, 30), Location: hostile, Start: &api.CalendarWireEventTime{Kind: "date_time", Value: hostile, Timezone: hostile},
		End: &api.CalendarWireEventTime{Kind: "date"}, MeetingURL: &link, CalendarEventID: &event}
	for name, result := range map[string]*api.CalendarInvitationsResult{
		"hostile":       {Invitations: []api.CalendarWireInvitation{full, {ID: "a", State: "informational"}}, IngestPending: []string{hostile, "m"}},
		"empty pending": {Invitations: []api.CalendarWireInvitation{}, IngestPending: []string{}},
		"nil":           {},
	} {
		requireMarshalBytes(t, name, api.ResponseEnvelope{Ok: true, Result: &api.Result{CalendarInvitationsResult: result}})
	}
	var every api.CalendarInvitationsResult
	fillEvery(t, reflect.ValueOf(&every).Elem(), nil)
	response := api.ResponseEnvelope{Ok: true, Result: &api.Result{CalendarInvitationsResult: &every}}
	requireMarshalBytes(t, "every member", response)
	page := encodeResponse(response)
	for _, typ := range []reflect.Type{reflect.TypeFor[api.CalendarInvitationsResult](), reflect.TypeFor[api.CalendarWireInvitation]()} {
		for i := range typ.NumField() {
			name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
			if !bytes.Contains(page, []byte(`"`+name+`":`)) {
				t.Errorf("%s.%s (%q) is not on the encoded invitations", typ.Name(), typ.Field(i).Name, name)
			}
		}
	}
}

// TestCalendarWindowEncoderWritesEveryMember: a member added to the window's generated types that the hand-written
// encoder doesn't write fails here.
func TestCalendarWindowEncoderWritesEveryMember(t *testing.T) {
	var result api.CalendarWindowResult
	fillEvery(t, reflect.ValueOf(&result).Elem(), nil)
	response := api.ResponseEnvelope{Ok: true, Result: &api.Result{CalendarWindowResult: &result}}
	requireMarshalBytes(t, "every member", response)
	page := encodeResponse(response)
	for _, typ := range []reflect.Type{reflect.TypeFor[api.CalendarWindowResult](), reflect.TypeFor[api.CalendarWindowEvent](),
		reflect.TypeFor[api.CalendarWireEvent](), reflect.TypeFor[api.CalendarWireEventTime]()} {
		for i := range typ.NumField() {
			name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
			if !bytes.Contains(page, []byte(`"`+name+`":`)) {
				t.Errorf("%s.%s (%q) is not on the encoded window", typ.Name(), typ.Field(i).Name, name)
			}
		}
	}
}
