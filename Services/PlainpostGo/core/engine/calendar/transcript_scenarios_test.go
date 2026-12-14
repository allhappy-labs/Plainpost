package calendar

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/internal/transcripttest"
)

// The fakes the device Google transcripts are recorded from
// (TestCaptureGoogleCalendarDeviceTranscripts): a route table keyed by
// "METHOD host/path", where a handler sees how many times its route was called,
// shaped like core/calendar/google's. A request with no route is answered 404 and
// recorded like any other.

type deviceScenario struct {
	id, doc string
	// auth is the account's mail sign-in (password: an app password, oauthGoogle); grants the vault's Google grants.
	auth   string
	grants []string
	steps  []gdStep
	fake   transcripttest.RoundTripFunc
}

type gdRoute func(r *http.Request, call int) *http.Response

func gdReply(status int, body string, headers ...string) *http.Response {
	h := http.Header{}
	if body != "" {
		h.Set("Content-Type", "application/json; charset=UTF-8")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		h.Set(headers[i], headers[i+1])
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

func gdFixed(status int, body string, headers ...string) gdRoute {
	return func(*http.Request, int) *http.Response { return gdReply(status, body, headers...) }
}

// gdSequence answers its routes' calls in order; the last one repeats.
func gdSequence(routes ...gdRoute) gdRoute {
	return func(r *http.Request, call int) *http.Response {
		if call >= len(routes) {
			call = len(routes) - 1
		}
		return routes[call](r, call)
	}
}

// gdBearer answers 401 to every token but the accepted one.
func gdBearer(accepted string, next gdRoute) gdRoute {
	return func(r *http.Request, call int) *http.Response {
		if r.Header.Get("Authorization") != "Bearer "+accepted {
			return gdReply(401, `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`, "WWW-Authenticate", `Bearer realm="https://accounts.google.com/", error="invalid_token"`)
		}
		return next(r, call)
	}
}

func gdRouter(routes map[string]gdRoute) transcripttest.RoundTripFunc {
	var mu sync.Mutex
	calls := map[string]int{}
	return func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		key := r.Method + " " + r.URL.Host + r.URL.Path
		h, ok := routes[key]
		if !ok {
			return gdReply(404, `{"error":{"code":404,"message":"Not Found","errors":[{"reason":"notFound"}]}}`), nil
		}
		n := calls[key]
		calls[key]++
		resp := h(r, n)
		resp.Request = r
		return resp, nil
	}
}

func gdTokenAnswer(access, refresh, scope string) string {
	body := `{"access_token":"` + access + `","expires_in":3599,"token_type":"Bearer"`
	if scope != "" {
		body += `,"scope":"` + scope + `"`
	}
	if refresh != "" {
		body += `,"refresh_token":"` + refresh + `"`
	}
	return body + `}`
}

// gdByGrant answers the token endpoint by the grant a request names: its refresh token, or "code" for a code
// exchange. The mail's and the calendar's refreshes share the route, never a grant.
func gdByGrant(grants map[string]gdRoute) gdRoute {
	var mu sync.Mutex
	calls := map[string]int{}
	return func(r *http.Request, _ int) *http.Response {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		key := form.Get("refresh_token")
		if form.Get("grant_type") == "authorization_code" {
			key = "code"
		}
		mu.Lock()
		n := calls[key]
		calls[key]++
		mu.Unlock()
		route, ok := grants[key]
		if !ok {
			return gdReply(400, gdInvalidGrant)
		}
		return route(r, n)
	}
}

const (
	gdMailScope      = "https://mail.google.com/"
	gdCalendarScopes = "https://www.googleapis.com/auth/calendar.calendarlist.readonly https://www.googleapis.com/auth/calendar.events"
	gdFullGrant      = gdCalendarScopes + " " + gdMailScope
	gdList           = "GET www.googleapis.com/calendar/v3/users/me/calendarList"
	gdEvents         = "GET www.googleapis.com/calendar/v3/calendars/me@example.com/events"
	gdToken          = "POST oauth2.googleapis.com/token"
	gdPrimary        = `{"kind":"calendar#calendarList","items":[{"id":"me@example.com","summary":"me@example.com","timeZone":"Europe/Berlin","backgroundColor":"#9fe1e7","accessRole":"owner","primary":true,"conferenceProperties":{"allowedConferenceSolutionTypes":["hangoutsMeet"]}},{"id":"team@group.calendar.google.com","summary":"Team","timeZone":"Europe/Berlin","backgroundColor":"#f691b2","accessRole":"reader"}]}`
	gdEventsPage     = `{"kind":"calendar#events","items":[{"kind":"calendar#event","id":"own1","etag":"\"2001\"","status":"confirmed","iCalUID":"own1@google.com","summary":"Planning","organizer":{"email":"me@example.com","self":true},"start":{"dateTime":"2026-11-13T09:00:00+01:00","timeZone":"Europe/Berlin"},"end":{"dateTime":"2026-11-13T10:00:00+01:00","timeZone":"Europe/Berlin"}}],"nextSyncToken":"sync-token-1"}`
	gdInsufficient   = `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","errors":[{"message":"Insufficient Permission","domain":"global","reason":"insufficientPermissions"}],"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"googleapis.com","metadata":{"service":"calendar-json.googleapis.com","method":"calendar.v3.CalendarList.List"}}]}}`
	gdInvalidGrant   = `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`

	// The grants a case's vault starts with (gdInput.Grants).
	gdGrantMail     = "mail"     // google-refresh-token: the mail's Google sign-in (or one an app-password switch left)
	gdGrantCalendar = "calendar" // google-calendar-refresh-token: the calendar's own
	gdMailRefresh   = "synthetic-refresh-1"
	gdCalRefresh    = "synthetic-cal-refresh-1"
)

var (
	gdSetup       = gdStep{Op: "setup"}
	gdCollections = gdStep{Op: "collections"}
	gdMail        = gdStep{Op: "mail"}
	gdFetch       = gdStep{Op: "fetch"}
	gdInstall     = gdStep{Op: "install"}
	gdDisconnect  = gdStep{Op: "disconnect"}
)

func deviceScenarios() []deviceScenario {
	calendar := gdFixed(200, gdTokenAnswer("synthetic-access-1", "", gdCalendarScopes))
	mail := gdFixed(200, gdTokenAnswer("synthetic-mail-access-1", "", gdMailScope))
	list := gdBearer("synthetic-access-1", gdFixed(200, gdPrimary))
	both := []string{gdGrantMail, gdGrantCalendar}
	appPassword, google := "password", "oauthGoogle"
	return []deviceScenario{
		{id: "device-existing-grant-setup", doc: "Setup on the calendar grant the account holds (setup.ModeExistingGrant; SPEC-H 8.1: the calendar's own Google sign-in, here an app-password Gmail account's): one refresh of the calendar grant as the build's client (no client secret, no authorization code), then the calendar list with that token. The connection stores a credential naming the grant, with no token in it, so a disconnect has nothing to revoke.",
			auth: appPassword, grants: []string{gdGrantCalendar}, steps: []gdStep{gdSetup},
			fake: gdRouter(map[string]gdRoute{gdToken: calendar, gdList: list})},
		{id: "device-existing-grant-setup-then-sync-shares-the-token", doc: "After setup, the connection's calendar calls use the same access token: no second refresh.",
			auth: appPassword, grants: []string{gdGrantCalendar}, steps: []gdStep{gdSetup, gdCollections},
			fake: gdRouter(map[string]gdRoute{gdToken: calendar, gdList: list})},
		{id: "device-setup-without-a-calendar-grant", doc: "An app-password Gmail account with no calendar grant: setup fails access_not_granted (needsCalendarAccess) before any request; the app asks Google next (Connect Google Calendar).",
			auth: appPassword, steps: []gdStep{gdSetup}, fake: gdRouter(map[string]gdRoute{})},
		{id: "device-setup-never-adopts-the-mail-grant", doc: "A new setup for an account whose mail signs in with Google (its grant holding the calendar scopes from before SPEC-H 8.1) never runs on the mail grant: access_not_granted before any request, and the mail grant is left alone. Only a connection set up before adopts it (the migration).",
			auth: google, grants: []string{gdGrantMail}, steps: []gdStep{gdSetup}, fake: gdRouter(map[string]gdRoute{})},
		{id: "device-install-calendar-grant", doc: "Connect Google Calendar: the calendar-only consent's code is redeemed once as the build's client; Google granted both calendar scopes, and the new token's primary calendar is the mail account's address (the check before anything is kept), so the refresh token is kept as the calendar grant and its access token serves the calendar list without a refresh. The mail credential (an app password) is never read.",
			auth: appPassword, steps: []gdStep{gdInstall, gdCollections},
			fake: gdRouter(map[string]gdRoute{gdToken: gdByGrant(map[string]gdRoute{"code": gdFixed(200, gdTokenAnswer("synthetic-access-1", gdCalRefresh, gdCalendarScopes))}), gdList: list})},
		{id: "device-install-another-google-account", doc: "The calendar consent was answered by another Google account (its primary calendar is not the mail account's address): account_mismatch, nothing kept, and the calendar grant the account already held stays as it was.",
			auth: appPassword, grants: []string{gdGrantCalendar}, steps: []gdStep{gdInstall},
			fake: gdRouter(map[string]gdRoute{
				gdToken: gdByGrant(map[string]gdRoute{"code": gdFixed(200, gdTokenAnswer("synthetic-access-1", "synthetic-cal-refresh-2", gdCalendarScopes))}),
				gdList:  gdBearer("synthetic-access-1", gdFixed(200, strings.ReplaceAll(gdPrimary, "me@example.com", "someone@example.org"))),
			})},
		{id: "device-install-partial-grant-keeps-nothing", doc: "The user unticked the calendar list on Google's screen: the answer names calendar.events alone, nothing is kept, and the setup answers access_not_granted (needsCalendarAccess).",
			auth: appPassword, steps: []gdStep{gdInstall},
			fake: gdRouter(map[string]gdRoute{gdToken: gdByGrant(map[string]gdRoute{"code": gdFixed(200, gdTokenAnswer("synthetic-access-1", gdCalRefresh, "https://www.googleapis.com/auth/calendar.events"))})})},
		{id: "device-install-code-refused", doc: "Google refuses the code (expired or already used): the setup's code is the exchange's authorization_rejected, nothing is kept, and the calendar's access is not marked (consenting again fixes it).",
			auth: appPassword, steps: []gdStep{gdInstall},
			fake: gdRouter(map[string]gdRoute{gdToken: gdByGrant(map[string]gdRoute{"code": gdFixed(400, gdInvalidGrant)})})},
		{id: "device-migration-adopts-the-mail-grant-once", doc: "Migration: a connection set up before SPEC-H 8.1 ran on the mail grant. Its first sync finds no calendar grant and adopts the mail's refresh token (copied once to the calendar grant); Google's answer proves both calendar scopes. The mail then signs in on its own refresh: two refreshes, the two grants apart from now on.",
			auth: google, grants: []string{gdGrantMail}, steps: []gdStep{gdCollections, gdMail},
			fake: gdRouter(map[string]gdRoute{gdToken: gdSequence(gdFixed(200, gdTokenAnswer("synthetic-access-1", "", gdFullGrant)), mail), gdList: list})},
		{id: "device-migration-after-the-switch-to-an-app-password", doc: "Migration for an account whose mail moved to an app password: the switch left google-refresh-token in the vault, and the connection's first sync adopts it as the calendar grant.",
			auth: appPassword, grants: []string{gdGrantMail}, steps: []gdStep{gdCollections, gdFetch},
			fake: gdRouter(map[string]gdRoute{gdToken: gdFixed(200, gdTokenAnswer("synthetic-access-1", "", gdFullGrant)), gdList: list, gdEvents: gdBearer("synthetic-access-1", gdFixed(200, gdEventsPage))})},
		{id: "device-migration-mail-only-grant-is-not-adopted", doc: "Migration of a connection whose mail grant never allowed the calendar: nothing is copied, the calendar is decided to have no grant (noCalendarGrant: it needs its own sign-in, needsCalendarAccess), the mail grant is untouched, and the next sync makes no request.",
			auth: google, grants: []string{gdGrantMail}, steps: []gdStep{gdCollections, {Op: "reregister"}, gdCollections},
			fake: gdRouter(map[string]gdRoute{gdToken: gdFixed(200, gdTokenAnswer("synthetic-access-1", "", gdMailScope))})},
		{id: "device-migration-refused-is-decided", doc: "Migration whose mail token Google refuses as the calendar's (invalid_grant): signInAgain for the calendar, nothing copied, decided no grant; the mail's own state is the mail's refresh's, and after a new registration the next sync makes no request.",
			auth: google, grants: []string{gdGrantMail}, steps: []gdStep{gdCollections, {Op: "reregister"}, gdCollections},
			fake: gdRouter(map[string]gdRoute{gdToken: gdFixed(400, gdInvalidGrant)})},
		{id: "device-migration-transient-failure-tries-again", doc: "Migration whose refresh fails transiently (503): nothing is copied or decided, and the next sync adopts.",
			auth: appPassword, grants: []string{gdGrantMail}, steps: []gdStep{gdCollections, gdCollections},
			fake: gdRouter(map[string]gdRoute{
				gdToken: gdSequence(gdFixed(503, `{"error":"temporarily_unavailable"}`), gdFixed(200, gdTokenAnswer("synthetic-access-1", "", gdFullGrant))),
				gdList:  list,
			})},
		{id: "device-disconnect-before-migration-never-adopts", doc: "The last Google connection disconnected before its first sync: the calendar is decided to have no grant, so a later sync (one already under way) never copies the mail grant back, and connecting again asks Google.",
			auth: google, grants: []string{gdGrantMail}, steps: []gdStep{gdDisconnect, gdCollections, gdSetup},
			fake: gdRouter(map[string]gdRoute{})},
		{id: "device-mail-and-calendar-refresh-apart", doc: "An account with both grants: the mail sync and the calendar each refresh their own (two token requests, each with its refresh token), and neither uses the other's access token.",
			auth: google, grants: both, steps: []gdStep{gdMail, gdCollections},
			fake: gdRouter(map[string]gdRoute{gdToken: gdByGrant(map[string]gdRoute{gdMailRefresh: mail, gdCalRefresh: calendar}), gdList: list})},
		{id: "device-calendar-sync-on-the-calendar-grant", doc: "A calendar sync (calendar list, then the primary calendar's events) on the calendar grant, refreshed once.",
			auth: appPassword, grants: []string{gdGrantCalendar}, steps: []gdStep{gdCollections, gdFetch},
			fake: gdRouter(map[string]gdRoute{gdToken: calendar, gdList: list, gdEvents: gdBearer("synthetic-access-1", gdFixed(200, gdEventsPage))})},
		{id: "device-refresh-answer-names-no-scope", doc: "A calendar grant's refresh answer naming no scope proves no calendar: needsCalendarAccess without a Calendar API call.",
			auth: appPassword, grants: []string{gdGrantCalendar}, steps: []gdStep{gdCollections},
			fake: gdRouter(map[string]gdRoute{gdToken: gdFixed(200, gdTokenAnswer("synthetic-access-1", "", ""))})},
		{id: "device-calendar-401-refreshes-the-calendar-grant", doc: "The Calendar API refuses the cached token (401): the calendar grant is refreshed once and the request retried with the new token; a rotated refresh token is kept as the calendar grant first. The mail's grant is not touched.",
			auth: google, grants: both, steps: []gdStep{gdCollections, gdCollections},
			fake: gdRouter(map[string]gdRoute{
				gdToken: gdSequence(calendar, gdFixed(200, gdTokenAnswer("synthetic-access-2", "synthetic-cal-refresh-2", gdCalendarScopes))),
				gdList:  gdSequence(gdFixed(200, gdPrimary), gdBearer("synthetic-access-2", gdFixed(200, gdPrimary))),
			})},
		{id: "device-insufficient-scope-403-mid-sync", doc: "The person removed calendar access at Google: the Calendar API answers 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT, which is needsCalendarAccess, not a refresh; the account stays ok.",
			auth: appPassword, grants: []string{gdGrantCalendar}, steps: []gdStep{gdCollections},
			fake: gdRouter(map[string]gdRoute{gdToken: calendar, gdList: gdFixed(403, gdInsufficient, "WWW-Authenticate", `Bearer realm="https://accounts.google.com/", error="insufficient_scope", scope="https://www.googleapis.com/auth/calendar.calendarlist.readonly"`)})},
		{id: "device-calendar-scope-dropped-on-refresh", doc: "After a 401, the refresh answers a grant without the calendar scopes: needsCalendarAccess.",
			auth: appPassword, grants: []string{gdGrantCalendar}, steps: []gdStep{gdCollections, gdCollections},
			fake: gdRouter(map[string]gdRoute{
				gdToken: gdSequence(calendar, gdFixed(200, gdTokenAnswer("synthetic-access-2", "", "https://www.googleapis.com/auth/calendar.events"))),
				gdList:  gdSequence(gdFixed(200, gdPrimary), gdBearer("synthetic-access-2", gdFixed(200, gdPrimary))),
			})},
		{id: "device-invalid-grant-on-the-calendar-leaves-mail-signed-in", doc: "invalid_grant on the calendar grant's refresh: the calendar asks to connect Google Calendar again (signInAgain), and its next call is refused without a request; the mail signs in on its own grant and the account stays ok.",
			auth: google, grants: both, steps: []gdStep{gdCollections, gdMail, gdCollections},
			fake: gdRouter(map[string]gdRoute{gdToken: gdByGrant(map[string]gdRoute{gdMailRefresh: mail, gdCalRefresh: gdFixed(400, gdInvalidGrant)})})},
		{id: "device-invalid-grant-on-mail-leaves-the-calendar", doc: "invalid_grant on the mail's refresh: the account needsSignIn, and the calendar keeps working on its own grant.",
			auth: google, grants: both, steps: []gdStep{gdMail, gdCollections},
			fake: gdRouter(map[string]gdRoute{gdToken: gdByGrant(map[string]gdRoute{gdMailRefresh: gdFixed(400, gdInvalidGrant), gdCalRefresh: calendar}), gdList: list})},
		{id: "device-invalid-grant-mid-sync", doc: "A calendar sync whose token is refused mid-sync (401) and whose refresh then fails invalid_grant: signInAgain for the calendar alone; the account stays ok.",
			auth: appPassword, grants: []string{gdGrantCalendar}, steps: []gdStep{gdCollections, gdFetch},
			fake: gdRouter(map[string]gdRoute{
				gdToken:  gdSequence(calendar, gdFixed(400, gdInvalidGrant)),
				gdList:   gdFixed(200, gdPrimary),
				gdEvents: gdBearer("synthetic-access-2", gdFixed(200, gdEventsPage)),
			})},
		{id: "device-refresh-unavailable-is-not-an-access-problem", doc: "A 503 from the token endpoint is transient: no access problem, the account stays ok, and the next calendar call refreshes again.",
			auth: appPassword, grants: []string{gdGrantCalendar}, steps: []gdStep{gdCollections, gdCollections},
			fake: gdRouter(map[string]gdRoute{
				gdToken: gdSequence(gdFixed(503, `{"error":"temporarily_unavailable"}`), calendar),
				gdList:  list,
			})},
	}
}
