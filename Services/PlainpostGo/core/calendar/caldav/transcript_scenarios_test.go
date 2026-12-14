package caldav

import (
	"fmt"
	"io"
	"net/http"
	"strings"
)

// The fakes the CalDAV transcripts are recorded from (TestCaptureCalDAVTranscripts).
// Each is a small server shaped like the fakes in client_test.go and
// scheduling_test.go: a route table keyed by "METHOD path", where a handler sees how
// many times its route was called before. A request with no route is answered 404 and
// recorded like any other, so a transcript shows it.

type caldavScenario struct {
	id, doc  string
	endpoint string
	approved []string
	steps    []txStep
	fake     http.HandlerFunc
}

type txRoute func(w http.ResponseWriter, r *http.Request, call int)

func txRouter(routes map[string]txRoute) http.HandlerFunc {
	calls := map[string]int{}
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.RequestURI()
		h, ok := routes[key]
		if !ok {
			key = r.Method + " " + r.URL.Path
			h, ok = routes[key]
		}
		if !ok {
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(404)
			return
		}
		n := calls[key]
		calls[key]++
		h(w, r, n)
	}
}

func txMulti(body string) txRoute {
	return func(w http.ResponseWriter, r *http.Request, _ int) { serveXML(w, multi(body)) }
}

func txStatusRoute(status int, headers ...string) txRoute {
	return func(w http.ResponseWriter, r *http.Request, _ int) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
	}
}

func txICS(uid, extra string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost transcripts//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261101T090000Z\r\nDTSTART:20261110T090000Z\r\nDTEND:20261110T100000Z\r\nSUMMARY:" + uid + "\r\n" + extra + "END:VEVENT\r\nEND:VCALENDAR\r\n"
}

const txSeries = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost transcripts//EN\r\nBEGIN:VEVENT\r\nUID:series\r\nDTSTAMP:20261101T090000Z\r\nDTSTART;TZID=Europe/Berlin:20261102T090000\r\nDTEND;TZID=Europe/Berlin:20261102T093000\r\nRRULE:FREQ=WEEKLY;COUNT=6\r\nEXDATE;TZID=Europe/Berlin:20261116T090000\r\nSUMMARY:Standup\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:series\r\nRECURRENCE-ID;TZID=Europe/Berlin:20261109T090000\r\nDTSTAMP:20261101T090000Z\r\nDTSTART;TZID=Europe/Berlin:20261109T110000\r\nDTEND;TZID=Europe/Berlin:20261109T113000\r\nSUMMARY:Standup (moved)\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

const txInvite = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost transcripts//EN\r\nBEGIN:VEVENT\r\nUID:invite\r\nDTSTAMP:20261101T090000Z\r\nDTSTART:20261112T150000Z\r\nDTEND:20261112T160000Z\r\nSEQUENCE:2\r\nSUMMARY:Review\r\nORGANIZER:mailto:organizer@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:me@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:other@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func calData(etag, data string) string {
	return `<d:getetag>` + etag + `</d:getetag><c:calendar-data>` + escaped(data) + `</c:calendar-data>`
}

const (
	txPrincipalRef = `<d:current-user-principal><d:href>/principals/me/</d:href></d:current-user-principal>`
	txHome         = `<c:calendar-home-set><d:href>/calendars/me/</d:href></c:calendar-home-set><c:calendar-user-address-set><d:href>mailto:me@example.test</d:href><d:href>/principals/me/</d:href></c:calendar-user-address-set>`
	txCalendarType = `<d:resourcetype><d:collection/><c:calendar/></d:resourcetype>`
	txWrite        = `<d:current-user-privilege-set><d:privilege><d:read/></d:privilege><d:privilege><d:write/></d:privilege></d:current-user-privilege-set>`
	txSyncReports  = `<d:supported-report-set><d:supported-report><d:report><d:sync-collection/></d:report></d:supported-report><d:supported-report><d:report><c:calendar-multiget/></d:report></d:supported-report></d:supported-report-set>`
)

// txDiscovery is the three-hop discovery every collection case shares: the endpoint
// names the principal, the principal the home, the home its calendars.
func txDiscovery(home string, extra map[string]txRoute) map[string]txRoute {
	routes := map[string]txRoute{
		"PROPFIND /dav/":           txMulti(prop("/dav/", txPrincipalRef)),
		"PROPFIND /principals/me/": txMulti(prop("/principals/me/", txHome)),
		"PROPFIND /calendars/me/":  txMulti(prop("/calendars/me/", `<d:resourcetype><d:collection/></d:resourcetype>`) + home),
	}
	for k, v := range extra {
		routes[k] = v
	}
	return routes
}

var (
	txWork     = &txCollection{ID: "work", Connection: "conn", ProviderID: "{{origin}}/calendars/me/work/", Writable: true, SyncCollection: true}
	txWorkETag = &txCollection{ID: "work", Connection: "conn", ProviderID: "{{origin}}/calendars/me/work/", Writable: true}
	txSched    = &txCollection{ID: "work", Connection: "conn", ProviderID: "{{origin}}/calendars/me/work/", Writable: true, Scheduling: true, SyncCollection: true}
)

func fetchFrom(col *txCollection, from string) txStep {
	return txStep{Op: "fetch", Collection: col, Checkpoint: &txCheckpoint{From: from}}
}

func fetchToken(col *txCollection, mode, token string) txStep {
	return txStep{Op: "fetch", Collection: col, Checkpoint: &txCheckpoint{From: "literal", Mode: mode, Token: token}}
}

// crossHostRoutes is the three-hop discovery with the principal's calendar home on
// {{home-origin}} (the second name the replay server answers to), as an absolute href.
func crossHostRoutes(home string) map[string]txRoute {
	return map[string]txRoute{
		"PROPFIND /dav/": txMulti(prop("/dav/", txPrincipalRef)),
		"PROPFIND /principals/me/": func(w http.ResponseWriter, r *http.Request, _ int) {
			_, port, _ := strings.Cut(r.Host, ":")
			serveXML(w, multi(prop("/principals/me/", `<c:calendar-home-set><d:href>https://example.com:`+port+`/calendars/me/</d:href></c:calendar-home-set>`)))
		},
		"PROPFIND /calendars/me/": txMulti(prop("/calendars/me/", `<d:resourcetype><d:collection/></d:resourcetype>`) + home),
	}
}

func readAll(r *http.Request) string {
	data, _ := io.ReadAll(r.Body)
	return string(data)
}

// txSyncPage answers a sync-collection REPORT with rows and a token.
func txSyncPage(rows, token string) string {
	return rows + `<d:sync-token>` + token + `</d:sync-token>`
}

func etagRow(href, etag string) string { return prop(href, `<d:getetag>`+etag+`</d:getetag>`) }

func goneRow(href string) string {
	return `<d:response><d:href>` + href + `</d:href><d:status>HTTP/1.1 404 Not Found</d:status></d:response>`
}

// txSyncBody reads the sync-token a sync-collection REPORT asks from.
func txSyncBody(r *http.Request) (string, bool) {
	data, _ := io.ReadAll(r.Body)
	body := string(data)
	if !strings.Contains(body, "<d:sync-collection") {
		return body, false
	}
	start := strings.Index(body, "<d:sync-token>") + len("<d:sync-token>")
	end := strings.Index(body, "</d:sync-token>")
	return body[start:end], true
}

func caldavScenarios() []caldavScenario {
	work := prop("/calendars/me/work/", txCalendarType+`<d:displayname>Work</d:displayname>`+txWrite+txSyncReports)
	schedulingPrincipal := `<c:schedule-inbox-URL><d:href>/calendars/me/inbox/</d:href></c:schedule-inbox-URL><c:schedule-outbox-URL><d:href>/calendars/me/outbox/</d:href></c:schedule-outbox-URL>`
	schedulingRoutes := func(outboxPrivilege string) map[string]txRoute {
		return map[string]txRoute{
			"PROPFIND /dav/": func(w http.ResponseWriter, r *http.Request, _ int) {
				w.Header().Set("DAV", "1, 3, access-control, calendar-access, calendar-auto-schedule")
				serveXML(w, multi(prop("/dav/", txPrincipalRef)))
			},
			"PROPFIND /principals/me/":       txMulti(prop("/principals/me/", txHome+schedulingPrincipal)),
			"PROPFIND /calendars/me/":        txMulti(prop("/calendars/me/", `<d:resourcetype><d:collection/></d:resourcetype>`) + work),
			"PROPFIND /calendars/me/inbox/":  txMulti(prop("/calendars/me/inbox/", `<d:resourcetype><d:collection/><c:schedule-inbox/></d:resourcetype>`)),
			"PROPFIND /calendars/me/outbox/": txMulti(prop("/calendars/me/outbox/", `<d:resourcetype><d:collection/><c:schedule-outbox/></d:resourcetype><d:current-user-privilege-set>`+outboxPrivilege+`</d:current-user-privilege-set>`)),
		}
	}
	collections := txStep{Op: "collections"}
	many := func() (rows, multiget string) {
		var r, m strings.Builder
		for i := 0; i < 101; i++ {
			href := fmt.Sprintf("/calendars/me/work/e%03d.ics", i)
			r.WriteString(etagRow(href, fmt.Sprintf(`"m%d"`, i)))
			m.WriteString(href)
		}
		return r.String(), m.String()
	}
	manyRows, _ := many()
	multigetAll := func(etag string) txRoute {
		// Answers every href asked with a small event.
		return func(w http.ResponseWriter, r *http.Request, _ int) {
			data, _ := io.ReadAll(r.Body)
			var rows strings.Builder
			for _, part := range strings.Split(string(data), "<d:href>")[1:] {
				href := part[:strings.Index(part, "</d:href>")]
				path := href[strings.Index(href, "/calendars/"):]
				name := path[strings.LastIndex(path, "/")+1:]
				rows.WriteString(prop(href, calData(etag, txICS(strings.TrimSuffix(name, ".ics"), ""))))
			}
			serveXML(w, multi(rows.String()))
		}
	}

	return []caldavScenario{
		// Discovery.
		{id: "caldav-discovery-well-known-redirect", doc: "A root endpoint starts at /.well-known/caldav, follows its relative 301 and the principal's relative hrefs; a Purelymail-style server without sync-collection or scheduling.", endpoint: "/",
			steps: []txStep{collections},
			fake: txRouter(map[string]txRoute{
				"PROPFIND /.well-known/caldav": txStatusRoute(301, "Location", "/dav/"),
				"PROPFIND /dav/":               txMulti(prop("/dav/", `<d:current-user-principal><d:href>../principal/</d:href></d:current-user-principal>`)),
				"PROPFIND /principal/":         txMulti(prop("/principal/", `<c:calendar-home-set><d:href>../home/</d:href></c:calendar-home-set><c:calendar-user-address-set><d:href>mailto:me@example.test</d:href></c:calendar-user-address-set>`)),
				"PROPFIND /home/":              txMulti(prop("/home/work/", txCalendarType+`<d:displayname>Work</d:displayname>`+txWrite)),
			})},
		{id: "caldav-discovery-well-known-missing-falls-back-to-root", doc: "A 404 at /.well-known/caldav retries discovery at the endpoint itself.", endpoint: "/",
			steps: []txStep{collections},
			fake: txRouter(map[string]txRoute{
				"PROPFIND /":              txMulti(prop("/", `<c:calendar-home-set><d:href>/calendars/me/</d:href></c:calendar-home-set>`)),
				"PROPFIND /calendars/me/": txMulti(work),
			})},
		{id: "caldav-discovery-principal-home-calendars", doc: "Endpoint → principal → home: a writable sync calendar with color and zone, a read-only one, a free/busy-only share (unreadable), and a non-calendar collection that is skipped.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake: txRouter(txDiscovery(
				prop("/calendars/me/work/", txCalendarType+`<d:displayname>Work</d:displayname><a:calendar-color xmlns:a="http://apple.com/ns/ical/">#FF2968FF</a:calendar-color><c:calendar-timezone>BEGIN:VCALENDAR</c:calendar-timezone>`+txWrite+txSyncReports)+
					prop("/calendars/me/holidays/", txCalendarType+`<d:displayname>Holidays</d:displayname><d:current-user-privilege-set><d:privilege><d:read/></d:privilege></d:current-user-privilege-set>`)+
					prop("/calendars/me/boss/", txCalendarType+`<d:displayname>Boss</d:displayname><d:current-user-privilege-set><d:privilege><c:read-free-busy/></d:privilege></d:current-user-privilege-set>`)+
					prop("/calendars/me/contacts/", `<d:resourcetype><d:collection/></d:resourcetype><d:displayname>Contacts</d:displayname>`), nil))},
		{id: "caldav-discovery-direct-calendar-endpoint", doc: "An endpoint that is itself a calendar collection is the account's one calendar.", endpoint: "/calendars/me/work/",
			steps: []txStep{collections},
			fake:  txRouter(map[string]txRoute{"PROPFIND /calendars/me/work/": txMulti(work)})},
		{id: "caldav-discovery-home-paginated", doc: "A home listing continues on its Link rel=next page.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake: txRouter(txDiscovery("", map[string]txRoute{
				"PROPFIND /calendars/me/": func(w http.ResponseWriter, r *http.Request, _ int) {
					w.Header().Set("Link", `</calendars/me/?page=2>; rel="next"`)
					serveXML(w, multi(work))
				},
				"PROPFIND /calendars/me/?page=2": txMulti(prop("/calendars/me/family/", txCalendarType+`<d:displayname>Family</d:displayname>`+txWrite)),
			}))},
		{id: "caldav-discovery-scheduling-advertised", doc: "calendar-auto-schedule in DAV, a mailto address, an inbox and an outbox with schedule-send: writable calendars schedule.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake:  txRouter(schedulingRoutes(`<d:privilege><c:schedule-send/></d:privilege>`))},
		{id: "caldav-discovery-scheduling-via-options", doc: "Without DAV on the endpoint's answer, OPTIONS on the principal decides scheduling.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake: txRouter(txDiscovery(work, map[string]txRoute{
				"PROPFIND /principals/me/":       txMulti(prop("/principals/me/", txHome+schedulingPrincipal)),
				"OPTIONS /principals/me/":        txStatusRoute(200, "DAV", "1, 2, calendar-access, calendar-auto-schedule"),
				"PROPFIND /calendars/me/inbox/":  txMulti(prop("/calendars/me/inbox/", `<d:resourcetype><d:collection/><c:schedule-inbox/></d:resourcetype>`)),
				"PROPFIND /calendars/me/outbox/": txMulti(prop("/calendars/me/outbox/", `<d:resourcetype><d:collection/><c:schedule-outbox/></d:resourcetype><d:current-user-privilege-set><d:privilege><d:all/></d:privilege></d:current-user-privilege-set>`)),
			}))},
		{id: "caldav-discovery-scheduling-without-send-privilege", doc: "An outbox without schedule-send leaves scheduling off.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake:  txRouter(schedulingRoutes(`<d:privilege><d:read/></d:privilege>`))},
		{id: "caldav-discovery-redirect-to-other-origin-refused", doc: "A redirect to another host is refused before any request goes there.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake:  txRouter(map[string]txRoute{"PROPFIND /dav/": txStatusRoute(302, "Location", "https://other.example.test/dav/")})},
		{id: "caldav-discovery-redirect-to-cleartext-refused", doc: "A redirect to http is refused.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake:  txRouter(map[string]txRoute{"PROPFIND /dav/": txStatusRoute(301, "Location", "http://calendar.example.test/dav/")})},
		{id: "caldav-discovery-malformed-xml", doc: "A truncated multistatus is invalid XML.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake: txRouter(map[string]txRoute{"PROPFIND /dav/": func(w http.ResponseWriter, r *http.Request, _ int) {
				serveXML(w, `<d:multistatus `+ns+`><d:response><d:href>/dav/</d:href>`)
			}})},
		{id: "caldav-discovery-xml-directive-refused", doc: "A DOCTYPE (an entity expansion attempt) is refused outright.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake: txRouter(map[string]txRoute{"PROPFIND /dav/": func(w http.ResponseWriter, r *http.Request, _ int) {
				serveXML(w, `<?xml version="1.0"?><!DOCTYPE d [<!ENTITY x "boom">]>`+multi(prop("/dav/", `<d:displayname>&x;</d:displayname>`)))
			}})},
		{id: "caldav-discovery-wrong-root-element", doc: "A 207 whose root isn't DAV:multistatus is refused.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake:  txRouter(map[string]txRoute{"PROPFIND /dav/": func(w http.ResponseWriter, r *http.Request, _ int) { serveXML(w, `<hello/>`) }})},
		{id: "caldav-discovery-partial-property-error", doc: "A forbidden propstat in discovery fails the enumeration.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake:  txRouter(map[string]txRoute{"PROPFIND /dav/": txMulti(`<d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:displayname/></d:prop><d:status>HTTP/1.1 403 Forbidden</d:status></d:propstat></d:response>`)})},
		{id: "caldav-discovery-requires-207", doc: "A 200 to PROPFIND is not a multistatus.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake: txRouter(map[string]txRoute{"PROPFIND /dav/": func(w http.ResponseWriter, r *http.Request, _ int) {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(200)
				io.WriteString(w, multi(prop("/dav/", txPrincipalRef)))
			}})},
		{id: "caldav-auth-refused-401", doc: "Wrong credentials: a 401 is a plain HTTP failure with its status.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake:  txRouter(map[string]txRoute{"PROPFIND /dav/": txStatusRoute(401, "WWW-Authenticate", `Basic realm="calendar"`)})},
		{id: "caldav-rate-limited-429", doc: "A 429 with Retry-After seconds is a backoff for that long; nothing is retried.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake:  txRouter(map[string]txRoute{"PROPFIND /dav/": txStatusRoute(429, "Retry-After", "120")})},
		{id: "caldav-unavailable-503-default-backoff", doc: "A 503 without Retry-After backs off one minute.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake:  txRouter(map[string]txRoute{"PROPFIND /dav/": txStatusRoute(503)})},
		{id: "caldav-server-error-500", doc: "A 500 is an HTTP failure, not a backoff.", endpoint: "/dav/",
			steps: []txStep{collections},
			fake:  txRouter(map[string]txRoute{"PROPFIND /dav/": txStatusRoute(500)})},

		// Sync.
		{id: "caldav-sync-collection-initial-then-incremental", doc: "An initial sync-collection lists two events and multigets both (a reset snapshot); the next sync from its token returns one change and one deletion.", endpoint: "/dav/",
			steps: []txStep{fetchFrom(txWork, "none"), fetchFrom(txWork, "previous")},
			fake: txRouter(map[string]txRoute{
				"REPORT /calendars/me/work/": func(w http.ResponseWriter, r *http.Request, _ int) {
					token, sync := txSyncBody(r)
					switch {
					case sync && token == "":
						serveXML(w, multi(txSyncPage(etagRow("/calendars/me/work/a.ics", `"a1"`)+etagRow("/calendars/me/work/b.ics", `"b1"`), "https://sync.example.test/ns/sync/1")))
					case sync:
						serveXML(w, multi(txSyncPage(etagRow("/calendars/me/work/a.ics", `"a2"`)+goneRow("/calendars/me/work/b.ics"), "https://sync.example.test/ns/sync/2")))
					default:
						etag := `"a1"`
						rows := prop("/calendars/me/work/a.ics", calData(`"a1"`, txICS("a", "")))
						if strings.Contains(token, "b.ics") {
							rows += prop("/calendars/me/work/b.ics", calData(`"b1"`, txICS("b", "")))
						} else {
							etag = `"a2"`
							rows = prop("/calendars/me/work/a.ics", calData(etag, txICS("a", "LOCATION:Room 2\r\n")))
						}
						serveXML(w, multi(rows))
					}
				},
			})},
		{id: "caldav-sync-collection-recurring-series-with-exception", doc: "A recurring master with an EXDATE and a moved occurrence (RECURRENCE-ID) arrives as one resource, bytes kept.", endpoint: "/dav/",
			steps: []txStep{fetchFrom(txWork, "none")},
			fake: txRouter(map[string]txRoute{
				"REPORT /calendars/me/work/": func(w http.ResponseWriter, r *http.Request, _ int) {
					if _, sync := txSyncBody(r); sync {
						serveXML(w, multi(txSyncPage(etagRow("/calendars/me/work/series.ics", `"s1"`), "token-1")))
						return
					}
					serveXML(w, multi(prop("/calendars/me/work/series.ics", calData(`"s1"`, txSeries)+`<c:schedule-tag>"st1"</c:schedule-tag>`)))
				},
			})},
		{id: "caldav-sync-collection-truncated-507-continues", doc: "A 507 on the collection means more to come: the client asks again from the page's token before multiget.", endpoint: "/dav/",
			steps: []txStep{fetchFrom(txWork, "none")},
			fake: txRouter(map[string]txRoute{
				"REPORT /calendars/me/work/": func(w http.ResponseWriter, r *http.Request, _ int) {
					token, sync := txSyncBody(r)
					switch {
					case sync && token == "":
						serveXML(w, multi(txSyncPage(etagRow("/calendars/me/work/a.ics", `"a1"`)+`<d:response><d:href>/calendars/me/work/</d:href><d:status>HTTP/1.1 507 Insufficient Storage</d:status></d:response>`, "page-1")))
					case sync:
						serveXML(w, multi(txSyncPage(etagRow("/calendars/me/work/b.ics", `"b1"`), "page-2")))
					default:
						serveXML(w, multi(prop("/calendars/me/work/a.ics", calData(`"a1"`, txICS("a", "")))+prop("/calendars/me/work/b.ics", calData(`"b1"`, txICS("b", "")))))
					}
				},
			})},
		{id: "caldav-sync-collection-stale-token-403-resets", doc: "A stored token the server no longer knows (403 valid-sync-token) restarts from an empty token in a new generation: a reset snapshot, never deletions.", endpoint: "/dav/",
			steps: []txStep{fetchToken(txWork, "sync", "https://sync.example.test/ns/sync/expired")},
			fake: txRouter(map[string]txRoute{
				"REPORT /calendars/me/work/": func(w http.ResponseWriter, r *http.Request, _ int) {
					token, sync := txSyncBody(r)
					switch {
					case sync && token != "":
						w.Header().Set("Content-Type", "application/xml")
						w.WriteHeader(403)
						io.WriteString(w, `<d:error xmlns:d="DAV:"><d:valid-sync-token/></d:error>`)
					case sync:
						serveXML(w, multi(txSyncPage(etagRow("/calendars/me/work/a.ics", `"a1"`), "fresh-1")))
					default:
						serveXML(w, multi(prop("/calendars/me/work/a.ics", calData(`"a1"`, txICS("a", "")))))
					}
				},
			})},
		{id: "caldav-sync-collection-unsupported-falls-back-to-etags", doc: "A server that answers sync-collection 501 is read with calendar-query ETags instead.", endpoint: "/dav/",
			steps: []txStep{fetchFrom(txWork, "none")},
			fake: txRouter(map[string]txRoute{
				"REPORT /calendars/me/work/": func(w http.ResponseWriter, r *http.Request, call int) {
					body, sync := txSyncBody(r)
					switch {
					case sync:
						w.WriteHeader(501)
					case strings.Contains(body, "calendar-query"):
						serveXML(w, multi(etagRow("/calendars/me/work/a.ics", `"a1"`)))
					default:
						serveXML(w, multi(prop("/calendars/me/work/a.ics", calData(`"a1"`, txICS("a", "")))))
					}
				},
			})},
		{id: "caldav-sync-collection-missing-etag", doc: "A changed member without a getetag fails the sync; no checkpoint.", endpoint: "/dav/",
			steps: []txStep{fetchFrom(txWork, "none")},
			fake: txRouter(map[string]txRoute{
				"REPORT /calendars/me/work/": txMulti(txSyncPage(prop("/calendars/me/work/a.ics", `<d:displayname>a</d:displayname>`), "t1")),
			})},
		{id: "caldav-sync-collection-missing-sync-token", doc: "A sync answer without a sync-token fails.", endpoint: "/dav/",
			steps: []txStep{fetchFrom(txWork, "none")},
			fake:  txRouter(map[string]txRoute{"REPORT /calendars/me/work/": txMulti(etagRow("/calendars/me/work/a.ics", `"a1"`))})},
		{id: "caldav-sync-collection-member-outside-collection", doc: "A member href outside the collection is refused.", endpoint: "/dav/",
			steps: []txStep{fetchFrom(txWork, "none")},
			fake:  txRouter(map[string]txRoute{"REPORT /calendars/me/work/": txMulti(txSyncPage(etagRow("/calendars/me/other/a.ics", `"a1"`), "t1"))})},
		{id: "caldav-sync-multiget-pages-of-100", doc: "101 changed members are fetched in two calendar-multiget requests (100, then 1).", endpoint: "/dav/",
			steps: []txStep{fetchFrom(txWork, "none")},
			fake: txRouter(map[string]txRoute{
				"REPORT /calendars/me/work/": func(w http.ResponseWriter, r *http.Request, call int) {
					if call == 0 {
						io.Copy(io.Discard, r.Body)
						serveXML(w, multi(txSyncPage(manyRows, "t1")))
						return
					}
					multigetAll(`"m"`)(w, r, call)
				},
			})},
		{id: "caldav-sync-multiget-missing-member", doc: "A multiget that leaves out an asked member fails the whole batch.", endpoint: "/dav/",
			steps: []txStep{fetchFrom(txWork, "none")},
			fake: txRouter(map[string]txRoute{
				"REPORT /calendars/me/work/": func(w http.ResponseWriter, r *http.Request, call int) {
					io.Copy(io.Discard, r.Body)
					if call == 0 {
						serveXML(w, multi(txSyncPage(etagRow("/calendars/me/work/a.ics", `"a1"`)+etagRow("/calendars/me/work/b.ics", `"b1"`), "t1")))
						return
					}
					serveXML(w, multi(prop("/calendars/me/work/a.ics", calData(`"a1"`, txICS("a", "")))))
				},
			})},
		{id: "caldav-etag-initial-then-changed-and-deleted", doc: "Without sync-collection: an ETag listing and multiget, then a second listing with one changed ETag and one member gone (a deletion only after a complete listing).", endpoint: "/dav/",
			steps: []txStep{fetchFrom(txWorkETag, "none"), fetchFrom(txWorkETag, "previous")},
			fake: txRouter(map[string]txRoute{
				"REPORT /calendars/me/work/": func(w http.ResponseWriter, r *http.Request, call int) {
					body, _ := txSyncBody(r)
					switch {
					case call == 0:
						serveXML(w, multi(etagRow("/calendars/me/work/a.ics", `"a1"`)+etagRow("/calendars/me/work/b.ics", `"b1"`)))
					case call == 1:
						serveXML(w, multi(prop("/calendars/me/work/a.ics", calData(`"a1"`, txICS("a", "")))+prop("/calendars/me/work/b.ics", calData(`"b1"`, txICS("b", "")))))
					case strings.Contains(body, "calendar-query"):
						serveXML(w, multi(etagRow("/calendars/me/work/a.ics", `"a2"`)))
					default:
						serveXML(w, multi(prop("/calendars/me/work/a.ics", calData(`"a2"`, txICS("a", "SEQUENCE:1\r\n")))))
					}
				},
			})},
		{id: "caldav-etag-listing-paginated", doc: "A calendar-query listing continues on its Link rel=next page.", endpoint: "/dav/",
			steps: []txStep{fetchFrom(txWorkETag, "none")},
			fake: txRouter(map[string]txRoute{
				"REPORT /calendars/me/work/": func(w http.ResponseWriter, r *http.Request, call int) {
					body, _ := txSyncBody(r)
					if strings.Contains(body, "calendar-query") {
						w.Header().Set("Link", `</calendars/me/work/?page=2>; rel="next"`)
						serveXML(w, multi(etagRow("/calendars/me/work/a.ics", `"a1"`)))
						return
					}
					serveXML(w, multi(prop("/calendars/me/work/a.ics", calData(`"a1"`, txICS("a", "")))+prop("/calendars/me/work/b.ics", calData(`"b1"`, txICS("b", "")))))
				},
				"REPORT /calendars/me/work/?page=2": txMulti(etagRow("/calendars/me/work/b.ics", `"b1"`)),
			})},
		{id: "caldav-get-not-found", doc: "A GET of a vanished resource is ErrNotFound.", endpoint: "/dav/",
			steps: []txStep{{Op: "get", Collection: txWork, Href: "gone.ics"}},
			fake:  txRouter(nil)},

		// Writes.
		{id: "caldav-put-etag-conflict-412", doc: "An edit with If-Match and If-Schedule-Tag-Match the server refuses with 412 is a conflict.", endpoint: "/dav/",
			steps: []txStep{{Op: "put", Collection: txWork, Resource: &txResource{ProviderID: "a.ics", Revision: `"a1"`, ScheduleTag: `"st1"`, Data: txICS("a", "SEQUENCE:1\r\n")}, Expected: `"a1"`}},
			fake:  txRouter(map[string]txRoute{"PUT /calendars/me/work/a.ics": txStatusRoute(412)})},
		{id: "caldav-put-edit-returns-new-etag", doc: "An edit with If-Match answered 204 with ETag and Schedule-Tag needs no read-back.", endpoint: "/dav/",
			steps: []txStep{{Op: "put", Collection: txWork, Resource: &txResource{ProviderID: "a.ics", Revision: `"a1"`, Data: txICS("a", "SEQUENCE:1\r\n")}, Expected: `"a1"`}},
			fake:  txRouter(map[string]txRoute{"PUT /calendars/me/work/a.ics": txStatusRoute(204, "ETag", `"a2"`, "Schedule-Tag", `"st2"`)})},
		{id: "caldav-put-without-etag-reads-back-once", doc: "A write answered without an ETag (the server rewrote it) is read back once with GET, never written again.", endpoint: "/dav/",
			steps: []txStep{{Op: "put", Collection: txWork, Resource: &txResource{ProviderID: "a.ics", Revision: `"a1"`, Data: txICS("a", "")}, Expected: `"a1"`}},
			fake: txRouter(map[string]txRoute{
				"PUT /calendars/me/work/a.ics": txStatusRoute(204),
				"GET /calendars/me/work/a.ics": func(w http.ResponseWriter, r *http.Request, _ int) {
					w.Header().Set("ETag", `"a2"`)
					w.Header().Set("Content-Type", "text/calendar")
					io.WriteString(w, txICS("a", "X-SERVER:rewritten\r\n"))
				},
			})},
		{id: "caldav-put-redirect-refused", doc: "A write is never followed through a redirect.", endpoint: "/dav/",
			steps: []txStep{{Op: "put", Collection: txWork, Resource: &txResource{ProviderID: "a.ics", Revision: `"a1"`, Data: txICS("a", "")}, Expected: `"a1"`}},
			fake:  txRouter(map[string]txRoute{"PUT /calendars/me/work/a.ics": txStatusRoute(301, "Location", "/calendars/me/work/b.ics")})},
		{id: "caldav-create-if-none-match", doc: "A create is a PUT with If-None-Match: *.", endpoint: "/dav/",
			steps: []txStep{{Op: "create", Collection: txWork, Resource: &txResource{ProviderID: "new.ics", Data: txICS("new", "")}}},
			fake:  txRouter(map[string]txRoute{"PUT /calendars/me/work/new.ics": txStatusRoute(201, "ETag", `"n1"`)})},
		{id: "caldav-create-lost-reply-412-same-uid", doc: "A retried create meets 412: the resource is read back and, with the same UID, is this create (ErrAlreadyCreated with the resource).", endpoint: "/dav/",
			steps: []txStep{{Op: "create", Collection: txWork, Resource: &txResource{ProviderID: "new.ics", Data: txICS("new", "")}}},
			fake: txRouter(map[string]txRoute{
				"PUT /calendars/me/work/new.ics": txStatusRoute(412),
				"GET /calendars/me/work/new.ics": func(w http.ResponseWriter, r *http.Request, _ int) {
					w.Header().Set("ETag", `"n1"`)
					io.WriteString(w, txICS("new", ""))
				},
			})},
		{id: "caldav-create-412-foreign-uid-conflicts", doc: "A 412 whose resource holds another UID is a conflict.", endpoint: "/dav/",
			steps: []txStep{{Op: "create", Collection: txWork, Resource: &txResource{ProviderID: "new.ics", Data: txICS("new", "")}}},
			fake: txRouter(map[string]txRoute{
				"PUT /calendars/me/work/new.ics": txStatusRoute(412),
				"GET /calendars/me/work/new.ics": func(w http.ResponseWriter, r *http.Request, _ int) {
					w.Header().Set("ETag", `"x1"`)
					io.WriteString(w, txICS("someone-else", ""))
				},
			})},
		{id: "caldav-create-refused-403", doc: "A 4xx refusal made nothing: a conflict joined with the status.", endpoint: "/dav/",
			steps: []txStep{{Op: "create", Collection: txWork, Resource: &txResource{ProviderID: "new.ics", Data: txICS("new", "")}}},
			fake:  txRouter(map[string]txRoute{"PUT /calendars/me/work/new.ics": txStatusRoute(403)})},
		{id: "caldav-create-rate-limited-not-dispatched", doc: "A 429 on create is not dispatched: it can go again later.", endpoint: "/dav/",
			steps: []txStep{{Op: "create", Collection: txWork, Resource: &txResource{ProviderID: "new.ics", Data: txICS("new", "")}}},
			fake:  txRouter(map[string]txRoute{"PUT /calendars/me/work/new.ics": txStatusRoute(429, "Retry-After", "30")})},
		{id: "caldav-create-fence-refuses-before-write", doc: "A refused dispatch fence sends nothing.", endpoint: "/dav/",
			steps: []txStep{{Op: "create", Collection: txWork, Resource: &txResource{ProviderID: "new.ics", Data: txICS("new", "")}, FenceRefuses: true}},
			fake:  txRouter(nil)},
		{id: "caldav-respond-scheduling-put", doc: "After discovery finds scheduling, an RSVP is a PUT of the attendee copy with If-Match and If-Schedule-Tag-Match; the server delivers the iTIP REPLY.", endpoint: "/dav/",
			steps: []txStep{collections, {Op: "respond", Collection: txSched, Resource: &txResource{ProviderID: "invite.ics", Revision: `"i1"`, ScheduleTag: `"st1"`, Data: txInvite}, Attendee: "mailto:me@example.test", Participation: "accepted"}},
			fake: txRouter(func() map[string]txRoute {
				r := schedulingRoutes(`<d:privilege><c:schedule-send/></d:privilege>`)
				r["PUT /calendars/me/work/invite.ics"] = txStatusRoute(204, "ETag", `"i2"`, "Schedule-Tag", `"st2"`)
				return r
			}())},
		{id: "caldav-respond-prepared-server-error-is-attempted-delivery", doc: "A frozen RSVP the server fails with 500 stays the server's delivery (attempted), never an SMTP fallback.", endpoint: "/dav/",
			steps: []txStep{collections, {Op: "respondPrepared", Collection: txSched, Resource: &txResource{ProviderID: "{{origin}}/calendars/me/work/invite.ics", Revision: `"i1"`, Data: txInvite}, Prepared: &txResource{ProviderID: "{{origin}}/calendars/me/work/invite.ics", Revision: `"i1"`, Data: strings.Replace(txInvite, "PARTSTAT=NEEDS-ACTION;RSVP=TRUE", "PARTSTAT=DECLINED", 1)}, Attendee: "me@example.test", Participation: "declined"}},
			fake: txRouter(func() map[string]txRoute {
				r := schedulingRoutes(`<d:privilege><c:schedule-send/></d:privilege>`)
				r["PUT /calendars/me/work/invite.ics"] = txStatusRoute(500)
				return r
			}())},
		// CAL-5: a principal whose calendar home lives on another host (iCloud's caldav.icloud.com
		// → pNN-caldav.icloud.com). Unapproved, discovery stops at the home; approved, it and
		// the calendars there are followed with the same credentials.
		{id: "caldav-discovery-cross-host-home-refused", doc: "A calendar-home-set on another origin, not approved: discovery stops before asking it (caldav_origin_denied, which names the origin to approve).", endpoint: "/dav/",
			steps: []txStep{collections}, fake: txRouter(crossHostRoutes(work))},
		{id: "caldav-discovery-cross-host-home-approved", doc: "The same principal with the home's origin approved: discovery lists the home there, and the calendar there syncs.", endpoint: "/dav/", approved: []string{"{{home-origin}}"},
			steps: []txStep{collections, fetchFrom(&txCollection{ID: "work", Connection: "conn", ProviderID: "{{home-origin}}/calendars/me/work/", Writable: true, SyncCollection: true}, "none")},
			fake: txRouter(func() map[string]txRoute {
				r := crossHostRoutes(work)
				r["REPORT /calendars/me/work/"] = func(w http.ResponseWriter, req *http.Request, _ int) {
					if strings.Contains(readAll(req), "calendar-multiget") {
						serveXML(w, multi(prop("/calendars/me/work/a.ics", calData(`"a1"`, txICS("a", "")))))
						return
					}
					serveXML(w, multi(txSyncPage(etagRow("/calendars/me/work/a.ics", `"a1"`), "home-token-1")))
				}
				return r
			}())},
		{id: "caldav-respond-without-scheduling-unavailable", doc: "With no scheduling found, an RSVP is ErrSchedulingUnavailable before any write.", endpoint: "/dav/",
			steps: []txStep{collections, {Op: "respond", Collection: txSched, Resource: &txResource{ProviderID: "invite.ics", Revision: `"i1"`, Data: txInvite}, Attendee: "mailto:me@example.test", Participation: "accepted"}},
			fake:  txRouter(txDiscovery(work, nil))},
	}
}
