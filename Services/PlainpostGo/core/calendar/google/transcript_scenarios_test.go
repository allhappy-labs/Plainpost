package google

import (
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/internal/transcripttest"
)

// The fakes the Google transcripts are recorded from (TestCaptureGoogleCalendarTranscripts),
// shaped like the fakes in client_test.go and create_test.go: a route table keyed by
// "METHOD host/path", where a handler sees how many times its route was called. A
// request with no route is answered 404 and recorded like any other.

type googleScenario struct {
	id, doc    string
	credential *gtCredential
	persist    string
	steps      []gtStep
	fake       transcripttest.RoundTripFunc
}

type gtRoute func(r *http.Request, call int) *http.Response

func gtReply(status int, body string, headers ...string) *http.Response {
	h := http.Header{}
	if body != "" {
		h.Set("Content-Type", "application/json; charset=UTF-8")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		h.Set(headers[i], headers[i+1])
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

func gtFixed(status int, body string, headers ...string) gtRoute {
	return func(*http.Request, int) *http.Response { return gtReply(status, body, headers...) }
}

func gtRouter(routes map[string]gtRoute) transcripttest.RoundTripFunc {
	var mu sync.Mutex
	calls := map[string]int{}
	return func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		key := r.Method + " " + r.URL.Host + r.URL.Path
		h, ok := routes[key]
		if !ok {
			return gtReply(404, `{"error":{"code":404,"message":"Not Found","errors":[{"reason":"notFound"}]}}`), nil
		}
		n := calls[key]
		calls[key]++
		resp := h(r, n)
		resp.Request = r
		return resp, nil
	}
}

const (
	gtCalendarScopes = "https://www.googleapis.com/auth/calendar.calendarlist.readonly https://www.googleapis.com/auth/calendar.events"
	gtMailScope      = "https://mail.google.com/"
	gtList           = "GET www.googleapis.com/calendar/v3/users/me/calendarList"
	gtEvents         = "GET www.googleapis.com/calendar/v3/calendars/me@example.com/events"
	gtToken          = "POST oauth2.googleapis.com/token"
	gtPrimary        = `{"kind":"calendar#calendarList","items":[{"id":"me@example.com","summary":"me@example.com","timeZone":"Europe/Berlin","backgroundColor":"#9fe1e7","accessRole":"owner","primary":true,"conferenceProperties":{"allowedConferenceSolutionTypes":["hangoutsMeet"]}}]}`
	gtInviteEvent    = `{"kind":"calendar#event","id":"invite1","etag":"\"3401\"","status":"confirmed","iCalUID":"invite-uid@example.test","summary":"Review","organizer":{"email":"organizer@example.test"},"attendees":[{"email":"me@example.com","self":true,"responseStatus":"needsAction"},{"email":"other@example.test","responseStatus":"accepted"}],"start":{"dateTime":"2026-11-12T16:00:00+01:00","timeZone":"Europe/Berlin"},"end":{"dateTime":"2026-11-12T17:00:00+01:00","timeZone":"Europe/Berlin"},"sequence":2,"conferenceData":{"conferenceId":"keep-me"}}`
	gtOwnEvent       = `{"kind":"calendar#event","id":"own1","etag":"\"2001\"","status":"confirmed","iCalUID":"own1@google.com","summary":"Planning","location":"Room 1","organizer":{"email":"me@example.com","self":true},"start":{"dateTime":"2026-11-13T09:00:00+01:00","timeZone":"Europe/Berlin"},"end":{"dateTime":"2026-11-13T10:00:00+01:00","timeZone":"Europe/Berlin"},"extendedProperties":{"private":{"keep":"yes"}}}`
)

var (
	gtWork = &gtCollection{ID: "primary", Connection: "conn", ProviderID: "me@example.com"}
	gtCred = &gtCredential{AccessToken: "{{access-token-1}}", RefreshToken: "{{refresh-token-1}}", Scopes: strings.Fields(gtMailScope + " " + gtCalendarScopes)}
)

func gtWith(extra map[string]gtRoute) map[string]gtRoute {
	routes := map[string]gtRoute{gtList: gtFixed(200, gtPrimary)}
	for k, v := range extra {
		routes[k] = v
	}
	return routes
}

func gtTokenAnswer(access, refresh, scope string) string {
	body := `{"access_token":"` + access + `","expires_in":3599,"scope":"` + scope + `","token_type":"Bearer"`
	if refresh != "" {
		body += `,"refresh_token":"` + refresh + `"`
	}
	return body + `}`
}

// gtBearer answers 401 to every token but the accepted one.
func gtBearer(accepted string, next gtRoute) gtRoute {
	return func(r *http.Request, call int) *http.Response {
		if r.Header.Get("Authorization") != "Bearer "+accepted {
			return gtReply(401, `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`, "WWW-Authenticate", `Bearer realm="https://accounts.google.com/", error="invalid_token"`)
		}
		return next(r, call)
	}
}

func gtFetch(from string) gtStep {
	return gtStep{Op: "fetch", Collection: gtWork, Checkpoint: &gtCheckpoint{From: from}}
}

func googleScenarios() []googleScenario {
	collections := gtStep{Op: "collections"}
	createBody := `{"id":"pp0a1b2c3d4e5f60718293a4b5c6d7e8f","summary":"Design sync","location":"","description":"","start":{"dateTime":"2026-11-20T10:00:00Z","timeZone":"Europe/Berlin"},"end":{"dateTime":"2026-11-20T11:00:00Z","timeZone":"Europe/Berlin"},"reminders":{"useDefault":true},"attendees":[{"email":"guest@example.test"}],"conferenceData":{"createRequest":{"requestId":"op-1","conferenceSolutionKey":{"type":"hangoutsMeet"}}}}`
	created := func(status string) string {
		return `{"kind":"calendar#event","id":"pp0a1b2c3d4e5f60718293a4b5c6d7e8f","etag":"\"5001\"","status":"` + status + `","iCalUID":"pp0a1b2c3d4e5f60718293a4b5c6d7e8f@google.com","summary":"Design sync","organizer":{"email":"me@example.com","self":true},"start":{"dateTime":"2026-11-20T11:00:00+01:00","timeZone":"Europe/Berlin"},"end":{"dateTime":"2026-11-20T12:00:00+01:00","timeZone":"Europe/Berlin"},"attendees":[{"email":"guest@example.test","responseStatus":"needsAction"}]`
	}
	meet := func(code string) string {
		c := `,"conferenceData":{"createRequest":{"requestId":"op-1","conferenceSolutionKey":{"type":"hangoutsMeet"},"status":{"statusCode":"` + code + `"}}`
		if code == "success" {
			c += `,"entryPoints":[{"entryPointType":"video","uri":"https://meet.google.com/abc-defg-hij"}],"conferenceId":"abc-defg-hij"`
		}
		return c + `}`
	}
	createStep := gtStep{Op: "create", Collection: gtWork, Resource: &gtResource{ProviderID: "pp0a1b2c3d4e5f60718293a4b5c6d7e8f", Data: createBody}}
	insert := "POST www.googleapis.com/calendar/v3/calendars/me@example.com/events"
	createdEvent := "GET www.googleapis.com/calendar/v3/calendars/me@example.com/events/pp0a1b2c3d4e5f60718293a4b5c6d7e8f"
	inviteURL := "www.googleapis.com/calendar/v3/calendars/me@example.com/events/invite1"
	ownURL := "www.googleapis.com/calendar/v3/calendars/me@example.com/events/own1"
	exchange := gtStep{Op: "exchange", Code: "{{authorization-code}}"}
	return []googleScenario{
		// Discovery.
		{id: "google-collections-paged-permissions-and-meet", doc: "calendarList over two pages: the primary owner calendar (Meet allowed), a reader share and a free/busy share (unreadable).", credential: gtCred, steps: []gtStep{collections},
			fake: gtRouter(map[string]gtRoute{gtList: func(r *http.Request, _ int) *http.Response {
				if r.URL.Query().Get("pageToken") == "" {
					return gtReply(200, `{"items":[{"id":"me@example.com","summary":"me@example.com","timeZone":"Europe/Berlin","backgroundColor":"#9fe1e7","accessRole":"owner","primary":true,"conferenceProperties":{"allowedConferenceSolutionTypes":["hangoutsMeet"]}}],"nextPageToken":"page-2"}`)
				}
				return gtReply(200, `{"items":[{"id":"team@group.calendar.google.com","summary":"Team","timeZone":"Europe/London","accessRole":"reader"},{"id":"boss@example.com","summary":"Boss","accessRole":"freeBusyReader"}]}`)
			}})},
		{id: "google-collections-without-primary-unresolved", doc: "A list without a primary calendar can't name the account: identity unresolved.", credential: gtCred, steps: []gtStep{collections},
			fake: gtRouter(map[string]gtRoute{gtList: gtFixed(200, `{"items":[{"id":"team@group.calendar.google.com","accessRole":"owner"}]}`)})},

		// Sync.
		{id: "google-sync-initial-paged-then-incremental", doc: "A full sync over two pages ends with nextSyncToken; the next sync sends syncToken and gets one change and one cancellation (a deletion).", credential: gtCred, steps: []gtStep{gtFetch("none"), gtFetch("previous")},
			fake: gtRouter(gtWith(map[string]gtRoute{gtEvents: func(r *http.Request, _ int) *http.Response {
				q := r.URL.Query()
				switch {
				case q.Get("syncToken") == "" && q.Get("pageToken") == "":
					return gtReply(200, `{"items":[`+gtOwnEvent+`],"nextPageToken":"events-2"}`)
				case q.Get("syncToken") == "":
					return gtReply(200, `{"items":[`+gtInviteEvent+`],"nextSyncToken":"sync-1"}`)
				default:
					return gtReply(200, `{"items":[`+strings.Replace(gtOwnEvent, `"Planning"`, `"Planning (moved)"`, 1)+`,{"kind":"calendar#event","id":"invite1","etag":"\"3402\"","status":"cancelled"}],"nextSyncToken":"sync-2"}`)
				}
			}}))},
		{id: "google-sync-stale-token-410-full-resync", doc: "A syncToken Google no longer honours (410 Gone) restarts as a full sync in a new generation: a reset snapshot.", credential: gtCred, steps: []gtStep{{Op: "fetch", Collection: gtWork, Checkpoint: &gtCheckpoint{From: "literal", Token: "sync-expired"}}},
			fake: gtRouter(gtWith(map[string]gtRoute{gtEvents: func(r *http.Request, _ int) *http.Response {
				if r.URL.Query().Get("syncToken") != "" {
					return gtReply(410, `{"error":{"code":410,"message":"Sync token is no longer valid, a full sync is required.","errors":[{"domain":"calendar","reason":"fullSyncRequired"}]}}`)
				}
				return gtReply(200, `{"items":[`+gtOwnEvent+`],"nextSyncToken":"sync-fresh"}`)
			}}))},
		{id: "google-sync-recurring-exceptions", doc: "singleEvents=false: a weekly master, a moved exception (recurringEventId, originalStartTime) and a cancelled instance arrive as three resources.", credential: gtCred, steps: []gtStep{gtFetch("none")},
			fake: gtRouter(gtWith(map[string]gtRoute{gtEvents: gtFixed(200, `{"items":[`+
				`{"kind":"calendar#event","id":"weekly","etag":"\"10\"","status":"confirmed","iCalUID":"weekly@google.com","summary":"Standup","organizer":{"email":"me@example.com","self":true},"start":{"dateTime":"2026-11-02T09:00:00+01:00","timeZone":"Europe/Berlin"},"end":{"dateTime":"2026-11-02T09:30:00+01:00","timeZone":"Europe/Berlin"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=6"]},`+
				`{"kind":"calendar#event","id":"weekly_20261109T080000Z","etag":"\"11\"","status":"confirmed","iCalUID":"weekly@google.com","recurringEventId":"weekly","originalStartTime":{"dateTime":"2026-11-09T09:00:00+01:00","timeZone":"Europe/Berlin"},"summary":"Standup (moved)","organizer":{"email":"me@example.com","self":true},"start":{"dateTime":"2026-11-09T11:00:00+01:00","timeZone":"Europe/Berlin"},"end":{"dateTime":"2026-11-09T11:30:00+01:00","timeZone":"Europe/Berlin"}},`+
				`{"kind":"calendar#event","id":"weekly_20261116T080000Z","etag":"\"12\"","status":"cancelled","recurringEventId":"weekly","originalStartTime":{"dateTime":"2026-11-16T09:00:00+01:00","timeZone":"Europe/Berlin"}}`+
				`],"nextSyncToken":"sync-1"}`)}))},
		{id: "google-sync-missing-next-sync-token", doc: "A last page without nextSyncToken fails: no checkpoint from a partial listing.", credential: gtCred, steps: []gtStep{gtFetch("none")},
			fake: gtRouter(gtWith(map[string]gtRoute{gtEvents: gtFixed(200, `{"items":[`+gtOwnEvent+`]}`)}))},
		{id: "google-sync-free-busy-calendar-refused", doc: "A free/busy-only calendar is never listed: permission denied before any events request.", credential: gtCred, steps: []gtStep{{Op: "fetch", Collection: &gtCollection{ID: "boss", Connection: "conn", ProviderID: "boss@example.com"}, Checkpoint: &gtCheckpoint{From: "none"}}},
			fake: gtRouter(map[string]gtRoute{gtList: gtFixed(200, `{"items":[{"id":"me@example.com","accessRole":"owner","primary":true},{"id":"boss@example.com","accessRole":"freeBusyReader"}]}`)})},
		{id: "google-get-not-found", doc: "A GET of a vanished event is ErrNotFound.", credential: gtCred, steps: []gtStep{{Op: "get", Collection: gtWork, ID: "gone"}},
			fake: gtRouter(gtWith(nil))},

		// Authorization.
		{id: "google-auth-401-refreshes-once-and-retries", doc: "A rejected access token is refreshed (client secret sent, rotated refresh token kept), the new grant persisted before use, and the call retried once.", credential: gtCred, persist: "ok", steps: []gtStep{collections},
			fake: gtRouter(map[string]gtRoute{
				gtList:  gtBearer("synthetic-access-2", gtFixed(200, gtPrimary)),
				gtToken: gtFixed(200, gtTokenAnswer("synthetic-access-2", "synthetic-refresh-2", gtMailScope+" "+gtCalendarScopes)),
			})},
		{id: "google-auth-expired-token-refreshed-before-call", doc: "An expired access token is refreshed before the first call; a token answer without a refresh token keeps the stored one.", credential: &gtCredential{AccessToken: "{{access-token-1}}", RefreshToken: "{{refresh-token-1}}", Expired: true, Scopes: gtCred.Scopes}, persist: "ok", steps: []gtStep{collections},
			fake: gtRouter(map[string]gtRoute{
				gtList:  gtBearer("synthetic-access-2", gtFixed(200, gtPrimary)),
				gtToken: gtFixed(200, gtTokenAnswer("synthetic-access-2", "", gtMailScope+" "+gtCalendarScopes)),
			})},
		{id: "google-auth-refresh-invalid-grant", doc: "A revoked grant: the refresh answers 400 invalid_grant and nothing is persisted (the account must sign in again).", credential: &gtCredential{AccessToken: "{{access-token-1}}", RefreshToken: "{{refresh-token-1}}", Expired: true, Scopes: gtCred.Scopes}, persist: "ok", steps: []gtStep{collections},
			fake: gtRouter(map[string]gtRoute{gtToken: gtFixed(400, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)})},
		{id: "google-auth-refresh-drops-calendar-scopes", doc: "The user removed calendar access at Google: the refresh answer's scope has mail only. The narrower grant is persisted (mail keeps working) and the calendar call is refused as missing consent without reaching the API (needsCalendarAccess).", credential: &gtCredential{AccessToken: "{{access-token-1}}", RefreshToken: "{{refresh-token-1}}", Expired: true, Scopes: gtCred.Scopes}, persist: "ok", steps: []gtStep{collections},
			fake: gtRouter(map[string]gtRoute{gtToken: gtFixed(200, gtTokenAnswer("synthetic-access-2", "", gtMailScope))})},
		{id: "google-auth-grant-without-calendar-scopes", doc: "A stored mail-only grant is refused as missing consent before any request.", credential: &gtCredential{AccessToken: "{{access-token-1}}", RefreshToken: "{{refresh-token-1}}", Scopes: []string{gtMailScope}}, persist: "ok", steps: []gtStep{collections},
			fake: gtRouter(nil)},
		{id: "google-auth-insufficient-scope-403", doc: "A token whose calendar scope was revoked at Google: 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT is google_calendar_insufficient_scope, which is ErrMissingConsent (P7-g1: the connection needs calendar access; mail untouched), not a backoff and not a refresh.", credential: gtCred, persist: "ok", steps: []gtStep{collections},
			fake: gtRouter(map[string]gtRoute{gtList: gtFixed(403, `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","errors":[{"message":"Insufficient Permission","domain":"global","reason":"insufficientPermissions"}],"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"googleapis.com","metadata":{"service":"calendar-json.googleapis.com","method":"calendar.v3.CalendarList.List"}}]}}`, "WWW-Authenticate", `Bearer realm="https://accounts.google.com/", error="insufficient_scope", scope="https://www.googleapis.com/auth/calendar.calendarlist.readonly"`)})},
		{id: "google-api-disabled-403", doc: "The Calendar API isn't enabled for the OAuth client's project: google_calendar_api_disabled.", credential: gtCred, steps: []gtStep{collections},
			fake: gtRouter(map[string]gtRoute{gtList: gtFixed(403, `{"error":{"code":403,"message":"Google Calendar API has not been used in project 000000000000 before or it is disabled.","errors":[{"message":"Access Not Configured.","domain":"usageLimits","reason":"accessNotConfigured"}],"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"SERVICE_DISABLED","domain":"googleapis.com"}]}}`)})},
		{id: "google-auth-persist-failure-saves-again-without-refreshing", doc: "A refreshed grant that can't be persisted is not used; the next call saves the same rotated grant again without spending the refresh token twice.", credential: &gtCredential{AccessToken: "{{access-token-1}}", RefreshToken: "{{refresh-token-1}}", Expired: true, Scopes: gtCred.Scopes}, persist: "failOnce", steps: []gtStep{collections, collections},
			fake: gtRouter(map[string]gtRoute{
				gtList:  gtBearer("synthetic-access-2", gtFixed(200, gtPrimary)),
				gtToken: gtFixed(200, gtTokenAnswer("synthetic-access-2", "synthetic-refresh-2", gtMailScope+" "+gtCalendarScopes)),
			})},

		// Rate limits and server failures.
		{id: "google-rate-limited-429", doc: "A 429 with Retry-After is a backoff for that long.", credential: gtCred, steps: []gtStep{collections},
			fake: gtRouter(map[string]gtRoute{gtList: gtFixed(429, `{"error":{"code":429,"message":"Rate Limit Exceeded","errors":[{"reason":"rateLimitExceeded"}]}}`, "Retry-After", "30")})},
		{id: "google-quota-403-rate-limit-exceeded", doc: "A 403 whose reason is userRateLimitExceeded is a backoff (default one second), not a permission refusal.", credential: gtCred, steps: []gtStep{gtFetch("none")},
			fake: gtRouter(gtWith(map[string]gtRoute{gtEvents: gtFixed(403, `{"error":{"code":403,"message":"Rate Limit Exceeded","errors":[{"domain":"usageLimits","reason":"userRateLimitExceeded"}]}}`)}))},
		{id: "google-unavailable-503", doc: "A 503 is a backoff.", credential: gtCred, steps: []gtStep{collections},
			fake: gtRouter(map[string]gtRoute{gtList: gtFixed(503, `{"error":{"code":503,"message":"The service is currently unavailable.","status":"UNAVAILABLE"}}`, "Retry-After", "5")})},
		{id: "google-server-error-500", doc: "A 500 is a backoff too (Google's 5xx are temporary).", credential: gtCred, steps: []gtStep{gtFetch("none")},
			fake: gtRouter(gtWith(map[string]gtRoute{gtEvents: gtFixed(500, `{"error":{"code":500,"message":"Backend Error","errors":[{"reason":"backendError"}]}}`)}))},

		// Edit and respond.
		{id: "google-edit-patches-editor-fields-with-if-match", doc: "An organizer edit reads the event, checks the ETag and PATCHes only the changed editor fields with If-Match and sendUpdates=all.", credential: gtCred, steps: []gtStep{{Op: "put", Collection: gtWork, Expected: `"2001"`, Resource: &gtResource{ProviderID: "own1", Revision: `"2001"`, Data: `{"id":"own1","iCalUID":"own1@google.com","organizer":{"email":"me@example.com"},"summary":"Planning (v2)","start":{"dateTime":"2026-11-13T10:00:00+01:00"}}`}}},
			fake: gtRouter(gtWith(map[string]gtRoute{
				"GET " + ownURL: gtFixed(200, gtOwnEvent),
				"PATCH " + ownURL: func(r *http.Request, _ int) *http.Response {
					return gtReply(200, strings.Replace(strings.Replace(gtOwnEvent, `\"2001\"`, `\"2002\"`, 1), `"Planning"`, `"Planning (v2)"`, 1))
				},
			}))},
		{id: "google-edit-stale-etag-conflicts-before-write", doc: "An edit whose expected ETag is older than Google's current one is a conflict with no PATCH.", credential: gtCred, steps: []gtStep{{Op: "put", Collection: gtWork, Expected: `"1999"`, Resource: &gtResource{ProviderID: "own1", Revision: `"1999"`, Data: `{"id":"own1","iCalUID":"own1@google.com","organizer":{"email":"me@example.com"},"summary":"Planning (v2)"}`}}},
			fake: gtRouter(gtWith(map[string]gtRoute{"GET " + ownURL: gtFixed(200, gtOwnEvent)}))},
		{id: "google-edit-412-is-attempted-delivery-conflict", doc: "A PATCH refused 412 (changed in between) is an attempted Google delivery that is a conflict.", credential: gtCred, steps: []gtStep{{Op: "put", Collection: gtWork, Expected: `"2001"`, Resource: &gtResource{ProviderID: "own1", Revision: `"2001"`, Data: `{"id":"own1","iCalUID":"own1@google.com","organizer":{"email":"me@example.com"},"location":"Room 2"}`}}},
			fake: gtRouter(gtWith(map[string]gtRoute{
				"GET " + ownURL:   gtFixed(200, gtOwnEvent),
				"PATCH " + ownURL: gtFixed(412, `{"error":{"code":412,"message":"Precondition Failed","errors":[{"reason":"conditionNotMet"}]}}`),
			}))},
		{id: "google-respond-patches-self-attendee", doc: "An RSVP PATCHes only the self attendee's responseStatus with attendeesOmitted, If-Match and sendUpdates=all; Google delivers the reply.", credential: gtCred, steps: []gtStep{{Op: "respond", Collection: gtWork, Resource: &gtResource{ProviderID: "invite1", Revision: `"3401"`, Data: gtInviteEvent}, Attendee: "me@example.com", Participation: "accepted"}},
			fake: gtRouter(gtWith(map[string]gtRoute{
				"GET " + inviteURL:   gtFixed(200, gtInviteEvent),
				"PATCH " + inviteURL: gtFixed(200, strings.Replace(strings.Replace(gtInviteEvent, `\"3401\"`, `\"3402\"`, 1), `"needsAction"`, `"accepted"`, 1)),
			}))},
		{id: "google-respond-prepared-frozen-payload", doc: "A frozen RSVP is checked against the current event and ETag, then PATCHed as frozen.", credential: gtCred, steps: []gtStep{{Op: "respondPrepared", Collection: gtWork, Resource: &gtResource{ProviderID: "invite1", Revision: `"3401"`, Data: gtInviteEvent}, Prepared: &gtResource{ProviderID: "invite1", Revision: `"3401"`, Data: `{"attendees":[{"email":"me@example.com","responseStatus":"tentative"}],"attendeesOmitted":true}`}, Attendee: "me@example.com", Participation: "tentative"}},
			fake: gtRouter(gtWith(map[string]gtRoute{
				"GET " + inviteURL:   gtFixed(200, gtInviteEvent),
				"PATCH " + inviteURL: gtFixed(200, strings.Replace(strings.Replace(gtInviteEvent, `\"3401\"`, `\"3402\"`, 1), `"needsAction"`, `"tentative"`, 1)),
			}))},
		{id: "google-respond-prepared-changed-event-not-dispatched", doc: "A frozen RSVP whose event moved on (new ETag) is a conflict proven not dispatched: no PATCH.", credential: gtCred, steps: []gtStep{{Op: "respondPrepared", Collection: gtWork, Resource: &gtResource{ProviderID: "invite1", Revision: `"3400"`, Data: gtInviteEvent}, Prepared: &gtResource{ProviderID: "invite1", Revision: `"3400"`, Data: `{"attendees":[{"email":"me@example.com","responseStatus":"declined"}],"attendeesOmitted":true}`}, Attendee: "me@example.com", Participation: "declined"}},
			fake: gtRouter(gtWith(map[string]gtRoute{"GET " + inviteURL: gtFixed(200, gtInviteEvent)}))},

		// Create.
		{id: "google-create-with-meet-pending-then-ready", doc: "An insert with a client-chosen id and a Meet request (conferenceDataVersion=1, sendUpdates=all for guests); a pending conference is re-read, never requested again.", credential: gtCred, steps: []gtStep{createStep},
			fake: gtRouter(gtWith(map[string]gtRoute{
				insert:       gtFixed(200, created("confirmed")+meet("pending")+`}`),
				createdEvent: gtFixed(200, strings.Replace(created("confirmed"), `\"5001\"`, `\"5002\"`, 1)+meet("success")+`,"hangoutLink":"https://meet.google.com/abc-defg-hij"}`),
			}))},
		{id: "google-create-409-reads-back-already-created", doc: "A retried insert meets 409: the derived id is read back and is this create (ErrAlreadyCreated with the event).", credential: gtCred, steps: []gtStep{createStep},
			fake: gtRouter(gtWith(map[string]gtRoute{
				insert:       gtFixed(409, `{"error":{"code":409,"message":"The requested identifier already exists.","errors":[{"reason":"duplicate"}]}}`),
				createdEvent: gtFixed(200, created("confirmed")+meet("success")+`}`),
			}))},
		{id: "google-create-409-cancelled-conflicts", doc: "A 409 whose event was since deleted (cancelled) is a conflict, not this create.", credential: gtCred, steps: []gtStep{createStep},
			fake: gtRouter(gtWith(map[string]gtRoute{
				insert:       gtFixed(409, `{"error":{"code":409,"message":"The requested identifier already exists.","errors":[{"reason":"duplicate"}]}}`),
				createdEvent: gtFixed(200, created("cancelled")+`}`),
			}))},
		{id: "google-create-rate-limited-not-dispatched", doc: "A 429 on insert made nothing: not dispatched, safe to send later.", credential: gtCred, steps: []gtStep{createStep},
			fake: gtRouter(gtWith(map[string]gtRoute{insert: gtFixed(429, `{"error":{"code":429,"message":"Rate Limit Exceeded","errors":[{"reason":"rateLimitExceeded"}]}}`, "Retry-After", "10")}))},
		{id: "google-create-invalid-400-conflicts", doc: "A 400 refusal made nothing and won't succeed as is: a conflict joined with the API error.", credential: gtCred, steps: []gtStep{createStep},
			fake: gtRouter(gtWith(map[string]gtRoute{insert: gtFixed(400, `{"error":{"code":400,"message":"Invalid conference type value.","errors":[{"reason":"invalid"}]}}`)}))},

		// Setup and revoke.
		{id: "google-exchange-code-lists-calendars", doc: "The loopback code exchange (PKCE verifier, configured client and secret) returns the granted scopes, then lists calendars to learn the account from the primary calendar.", steps: []gtStep{exchange},
			fake: gtRouter(map[string]gtRoute{
				gtToken: gtFixed(200, gtTokenAnswer("synthetic-access-1", "synthetic-refresh-1", gtCalendarScopes)),
				gtList:  gtBearer("synthetic-access-1", gtFixed(200, gtPrimary)),
			})},
		{id: "google-exchange-partial-grant-without-calendar", doc: "The user unticked calendar at Google's consent: the token answer's scope lacks it, so setup fails as missing consent without listing calendars.", steps: []gtStep{exchange},
			fake: gtRouter(map[string]gtRoute{gtToken: gtFixed(200, gtTokenAnswer("synthetic-access-1", "synthetic-refresh-1", "https://www.googleapis.com/auth/calendar.calendarlist.readonly openid email"))})},
		{id: "google-exchange-hosted-refuses-gmail-scope", doc: "A hosted Node refuses a calendar grant that also carries a Gmail scope.", steps: []gtStep{{Op: "exchange", Code: "{{authorization-code}}", RefuseGmailScopes: true}},
			fake: gtRouter(map[string]gtRoute{gtToken: gtFixed(200, gtTokenAnswer("synthetic-access-1", "synthetic-refresh-1", gtMailScope+" "+gtCalendarScopes))})},
		{id: "google-exchange-code-rejected", doc: "An expired or reused code (400 invalid_grant) is rejected: consent again.", steps: []gtStep{exchange},
			fake: gtRouter(map[string]gtRoute{gtToken: gtFixed(400, `{"error":"invalid_grant","error_description":"Bad Request"}`)})},
		{id: "google-exchange-client-rejected", doc: "A misconfigured OAuth client (401 invalid_client) is the operator's to fix.", steps: []gtStep{exchange},
			fake: gtRouter(map[string]gtRoute{gtToken: gtFixed(401, `{"error":"invalid_client","error_description":"The OAuth client was not found."}`)})},
		{id: "google-exchange-server-error-uncertain", doc: "A 5xx from the token endpoint leaves the single-use code's fate unknown.", steps: []gtStep{exchange},
			fake: gtRouter(map[string]gtRoute{gtToken: gtFixed(503, `{"error":"temporarily_unavailable"}`)})},
		{id: "google-revoke-ok", doc: "Removing the account revokes the refresh token (form token=…).", steps: []gtStep{{Op: "revoke", Token: "{{refresh-token-1}}"}},
			fake: gtRouter(map[string]gtRoute{"POST oauth2.googleapis.com/revoke": gtFixed(200, "{}")})},
		{id: "google-revoke-already-revoked", doc: "400 invalid_token (already revoked or expired) counts as revoked.", steps: []gtStep{{Op: "revoke", Token: "{{refresh-token-1}}"}},
			fake: gtRouter(map[string]gtRoute{"POST oauth2.googleapis.com/revoke": gtFixed(400, `{"error":"invalid_token","error_description":"Token expired or revoked"}`)})},
		{id: "google-revoke-unavailable", doc: "A 503 from the revoke endpoint is retryable.", steps: []gtStep{{Op: "revoke", Token: "{{refresh-token-1}}"}},
			fake: gtRouter(map[string]gtRoute{"POST oauth2.googleapis.com/revoke": gtFixed(503, "")})},
	}
}
