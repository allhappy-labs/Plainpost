package ffi

// G5, per call (phase 7 plan, "Performance gates"; spec A2 and A3): the calendar reads the apps await, timed through
// the C ABI's Call (request JSON in, the answer, response JSON out) against Direct accounts' calendar store, seeded
// through the ABI from CalDAV fixture servers. Opt in with
//
//	PLAINPOST_CALENDAR_CALL_TIMING=1 go test -tags 'libsqlite3 sqlite_omit_load_extension' \
//	  -run TestCalendarCallTiming -count 1 -v ./core/ffi/
//
// PLAINPOST_CALENDAR_CALL_TIMING_ROUNDS (default 51) sets the timed calls per workload, after 5 warm-up calls.
// PLAINPOST_CALENDAR_CALL_TIMING_WORKLOADS=window,receipts,… runs only the workloads whose names contain one of them.
// PLAINPOST_CALENDAR_CALL_TIMING_PROFILE=<dir> writes each workload's CPU profile of its timed calls there.
// Each workload prints one CALENDAR_CALL_TIMING line (median, p95, max) and fails when its median is over the
// plan's absolute limit: week ≤ 2 ms (≤ 3 ms merged), month ≤ 8 ms, invitations and receipts (200 IDs) ≤ 2 ms,
// ValidateCalendarDraft ≤ 0.3 ms. Under -race the times mean nothing, so it skips.
//
// What the window limits measure: ABI + JSON on a warm window. A gated window workload repeats one request, so after
// its warm-up the read cache answers it. Every gated window has a "first read" twin (each call's window a second
// later, so no call is cached: the projection path an app takes after any write and on scrolling to a new week or
// month); those are reported, not asserted. The user-visible path is gated by the UI gates (G3, G4).
//
// The seeded data is deterministic. acc_me's calendar holds 1,840 resources: in the week of 16–22 Nov 2026,
// 300 single events and 40 daily series of 5 (500 occurrences); elsewhere in November, 1,500 single events (2,000
// in the month). A tenth of the singles are all-day, a third are in Europe/Zurich, the rest UTC or Europe/Berlin.
// acc_s1, acc_s2, acc_s3 hold the same 1,840 resources split three ways (resource i on account i % 3), each on its
// own CalDAV server: the merged windows read the same totals across three accounts. acc_me also has 200 invitation
// mails (their parts as a device sync stores them, then ingested through CalendarIngest); acc_ops has 200 creates
// written to its CalDAV server, whose receipts are read.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/internal/caldavtest"
	"github.com/allhappy-labs/plainpost/services/core/mail"
)

var (
	g5WeekStart  = time.Date(2026, 11, 16, 0, 0, 0, 0, time.FixedZone("CET", 3600))
	g5MonthStart = time.Date(2026, 11, 1, 0, 0, 0, 0, time.FixedZone("CET", 3600))
)

const (
	g5Week  = `"window":{"start":"2026-11-16T00:00:00+01:00","end":"2026-11-23T00:00:00+01:00","timezone":"Europe/Berlin"}`
	g5Month = `"window":{"start":"2026-11-01T00:00:00+01:00","end":"2026-12-01T00:00:00+01:00","timezone":"Europe/Berlin"}`
	g5IDs   = 200
)

// g5Resource is the i-th seeded resource (its file name and iCalendar).
func g5Resource(i int) (string, string) {
	const head = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost G5//EN\r\nBEGIN:VEVENT\r\nDTSTAMP:20261101T090000Z\r\n"
	const tail = "END:VEVENT\r\nEND:VCALENDAR\r\n"
	uid := fmt.Sprintf("g5-%04d", i)
	stamp := func(t time.Time) string { return t.Format("20060102T150405") }
	var day time.Time
	rule := ""
	switch {
	case i < 40: // daily series of 5, Monday 16 Nov to Friday
		day = time.Date(2026, 11, 16, 7+i%10, (i%4)*15, 0, 0, time.UTC)
		rule = "RRULE:FREQ=DAILY;COUNT=5\r\n"
	case i < 340: // 300 singles in the week
		day = time.Date(2026, 11, 16+(i-40)%7, 6+(i-40)%14, ((i-40)%4)*15, 0, 0, time.UTC)
	default: // 1,500 singles on November's other 23 days
		others := []int{}
		for d := 1; d <= 30; d++ {
			if d < 16 || d > 22 {
				others = append(others, d)
			}
		}
		day = time.Date(2026, 11, others[(i-340)%len(others)], 6+(i-340)%14, ((i-340)%4)*15, 0, 0, time.UTC)
	}
	var when string
	switch {
	case i%10 == 9 && rule == "":
		when = "DTSTART;VALUE=DATE:" + day.Format("20060102") + "\r\nDTEND;VALUE=DATE:" + day.AddDate(0, 0, 1).Format("20060102") + "\r\n"
	case i%3 == 0:
		when = "DTSTART;TZID=Europe/Zurich:" + stamp(day) + "\r\nDTEND;TZID=Europe/Zurich:" + stamp(day.Add(45*time.Minute)) + "\r\n"
	case i%3 == 1:
		when = "DTSTART;TZID=Europe/Berlin:" + stamp(day) + "\r\nDTEND;TZID=Europe/Berlin:" + stamp(day.Add(30*time.Minute)) + "\r\n"
	default:
		when = "DTSTART:" + stamp(day) + "Z\r\nDTEND:" + stamp(day.Add(time.Hour)) + "Z\r\n"
	}
	data := head + "UID:" + uid + "\r\n" + when + rule + fmt.Sprintf("SUMMARY:G5 event %d\r\nLOCATION:Room %d\r\n", i, i%12) + tail
	return uid + ".ics", data
}

const g5Resources = 1840

func g5Rounds() int {
	if n, err := strconv.Atoi(os.Getenv("PLAINPOST_CALENDAR_CALL_TIMING_ROUNDS")); err == nil && n > 0 {
		return n
	}
	return 51
}

// g5Register registers a Direct account with password mail credentials (its IMAP never syncs; SMTP is the fixture).
func g5Register(w *directWorld, accountID string, port int64) {
	w.t.Helper()
	w.vault.set(accountID+"/imapPassword", "pw")
	w.vault.set(accountID+"/smtpPassword", "pw")
	w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":%q,"email":"%s@example.com","username":"%s@example.com",`+
		`"servers":{"imap":{"host":"127.0.0.1","port":993,"security":"ssl"},"smtp":{"host":"127.0.0.1","port":%d,"security":"implicitTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":%q,"kind":"imapPassword"},"smtpPassword":{"accountID":%q,"kind":"smtpPassword"}}}`,
		accountID, accountID, accountID, port, accountID, accountID)))
}

// g5Window reads a window and checks it holds want events from the accounts, none stale.
func g5Window(w *directWorld, request string, want int) {
	w.t.Helper()
	window := w.ok(w.call(request)).CalendarWindowResult
	if len(window.Events) != want {
		w.t.Fatalf("%s: %d events, want %d", request, len(window.Events), want)
	}
	for _, state := range window.Accounts {
		if state.Stale || state.Problem != nil {
			raw, _ := json.Marshal(state)
			w.t.Fatalf("%s: account %s", request, raw)
		}
	}
}

type g5Workload struct {
	name    string
	request string
	limit   time.Duration // 0: reported, not asserted
	check   func(api.Result) error
	// reader: the call goes to a reader core over the same files (the Mac app's), not the writer.
	reader bool
	// shifted: each call's window starts a second later than the last's (the same events), so no call is answered by
	// the read cache: a first read's cost.
	shifted func(n int) string
}

// g5Shifted is the window of days from start, its start moved on n seconds (no seeded event starts before 06:00).
func g5Shifted(start time.Time, days, n int) string {
	from := start.Add(time.Duration(n) * time.Second)
	return fmt.Sprintf(`"window":{"start":%q,"end":%q,"timezone":"Europe/Berlin"}`, from.Format(time.RFC3339), start.AddDate(0, 0, days).Format(time.RFC3339))
}

func TestCalendarCallTiming(t *testing.T) {
	if os.Getenv("PLAINPOST_CALENDAR_CALL_TIMING") != "1" {
		t.Skip("opt-in G5 gate: PLAINPOST_CALENDAR_CALL_TIMING=1 go test -tags 'libsqlite3 sqlite_omit_load_extension' -run TestCalendarCallTiming -v ./core/ffi/")
	}
	if raceEnabled {
		t.Skip("timing is meaningless under -race; run without it")
	}
	setupStarted := time.Now()
	w := newDirectWorld(t)
	const port = 465 // never used: the other accounts send nothing
	// 200 creates on acc_ops, its own account and CalDAV server: each write's read-back refreshes its connection,
	// which throttles that connection's next refresh for 30 s (refresh.go), so the window accounts stay apart.
	receipts := ""
	if g5Wanted("receipts") {
		g5Register(w, "acc_ops", port)
		opsDAV := caldavtest.New(t)
		connection := w.ok(w.submit(fmt.Sprintf(`{"kind":"CalendarConfigure","accountID":"acc_ops","command":{"kind":"caldav","operationID":"setup-ops","expectedGeneration":0,`+
			`"caldav":{"endpoint":%q,"username":%q,"password":%q,"approvedRedirectOrigins":[]}}}`, opsDAV.Endpoint(), caldavtest.Username, caldavtest.Password))).CalendarConnectionResult.Connection
		operationIDs := make([]string, g5IDs)
		for i := range operationIDs {
			operationIDs[i] = fmt.Sprintf("g5-create-%03d", i)
			day := time.Date(2027, 1, 1+i%28, 9+i%8, 0, 0, 0, time.UTC).Format("2006-01-02T15:04:05")
			end := time.Date(2027, 1, 1+i%28, 10+i%8, 0, 0, 0, time.UTC).Format("2006-01-02T15:04:05")
			w.ok(w.submit(fmt.Sprintf(`{"kind":"CalendarCommand","accountID":"acc_ops","command":{"operationID":%q,"connectionID":%q,"generation":%d,"eventID":"","invitationID":"","revision":"","scope":"occurrence",`+
				`"create":{"calendarID":%q,"title":"Created %d","location":"","notes":"","start":{"kind":"date_time","value":%q,"timezone":"Europe/Berlin"},`+
				`"end":{"kind":"date_time","value":%q,"timezone":"Europe/Berlin"},"repeat":"none","guests":[],"conference":"none"}}}`,
				operationIDs[i], connection.ID, connection.Generation, connection.Calendars[0].ID, i, day, end)))
		}
		opIDs, _ := json.Marshal(operationIDs)
		receipts = `{"kind":"CalendarReceipts","accountID":"acc_ops","operationIDs":` + string(opIDs) + `}`
		var lastStates string
		defer func() {
			if t.Failed() {
				t.Logf("receipt states %s", lastStates)
			}
		}()
		g5WaitFor(t, "200 confirmed creates", 5*time.Minute, func() bool {
			r := w.ok(w.call(receipts)).CalendarReceiptsResult
			states := map[string]int{}
			for _, v := range r.Receipts {
				states[string(v.Calendar)+"/"+string(v.Delivery)]++
			}
			lastStates = fmt.Sprint(states, " unknown ", len(r.UnknownOperationIDs))
			return len(r.Receipts) == g5IDs && !slices.ContainsFunc(r.Receipts, func(v api.CalendarWireReceipt) bool {
				return v.Calendar != api.CalendarWireStepStateConfirmed
			})
		})
	}
	for i := range g5Resources {
		name, data := g5Resource(i)
		w.dav.Put(name, data)
	}
	w.configure("setup-me")

	// The three accounts merged, each on its own CalDAV server (httptest's certificate is the same for every server).
	merged := []string{"acc_s1", "acc_s2", "acc_s3"}
	for k, id := range merged {
		dav := caldavtest.New(t)
		for i := k; i < g5Resources; i += 3 {
			name, data := g5Resource(i)
			dav.Put(name, data)
		}
		g5Register(w, id, port)
		connectDirect(w.accountWorld, dav, id)
	}
	all := `"` + strings.Join(append([]string{"acc_me"}, merged...), `","`) + `"`
	refreshed := w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":[` + all + `],` + g5Month + `,"subscribe":false}`)).CalendarRefreshResult
	for _, state := range refreshed.Accounts {
		if state.Problem != nil {
			t.Fatalf("refresh %s: %+v", state.AccountID, state.Problem)
		}
	}

	// 200 invitation mails on acc_me, ingested through the ABI.
	invitations := ""
	if g5Wanted("invitations") {
		messageIDs := make([]string, g5IDs)
		{
			c := lookup(w.handle)
			db, release, err := c.calendarStore(c.ctx)
			if err != nil {
				t.Fatal(err)
			}
			account, _ := device.AccountIdentity("acc_me")
			for i := range messageIDs {
				id := fmt.Sprintf("msg-g5-invite-%03d", i)
				messageIDs[i] = id
				if err := c.sync.store.ExecForTest(c.ctx, `INSERT INTO messages (id, thread_id, from_email, subject, preview, smart_category, account_id, to_emails)
	        VALUES (?, ?, 'organizer@example.org', 'Invitation', 'Invitation', 'primary', 'acc_me', 'me@example.com')`, id, "thr-"+id); err != nil {
					t.Fatal(err)
				}
				if err := c.sync.store.ExecForTest(c.ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('acc_me', 'INBOX', 1, ?, ?)`, 1000+i, id); err != nil {
					t.Fatal(err)
				}
				start := time.Date(2026, 12, 1+i%28, 8+i%9, 0, 0, 0, time.UTC)
				ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Organizer//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\n" +
					fmt.Sprintf("UID:g5-invite-%03d@example.org\r\n", i) + "DTSTAMP:20261110T090000Z\r\n" +
					"DTSTART:" + start.Format("20060102T150405Z") + "\r\nDTEND:" + start.Add(time.Hour).Format("20060102T150405Z") + "\r\n" +
					fmt.Sprintf("SEQUENCE:0\r\nSUMMARY:Invite %d\r\n", i) +
					"ORGANIZER;CN=Olga:mailto:organizer@example.org\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:me@example.com\r\n" +
					"ATTENDEE;PARTSTAT=ACCEPTED:mailto:organizer@example.org\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
				if err := db.SaveInvitationParts(c.ctx, account, id, []mail.CalendarPart{{Path: "2", Method: "REQUEST", ContentType: "text/calendar", Bytes: []byte(ics)}}); err != nil {
					t.Fatal(err)
				}
			}
			release()
		}
		ids, _ := json.Marshal(messageIDs)
		invitations = `{"kind":"CalendarInvitations","accountID":"acc_me","messageIDs":` + string(ids) + `}`
		w.ok(w.submit(`{"kind":"CalendarIngest","accountID":"acc_me","messageIDs":` + string(ids) + `}`))
		g5WaitFor(t, "200 actionable invitations", time.Minute, func() bool {
			r := w.ok(w.call(invitations)).CalendarInvitationsResult
			if len(r.Invitations) != g5IDs || len(r.IngestPending) != 0 {
				return false
			}
			for _, v := range r.Invitations {
				if v.State != api.CalendarWireInvitationStateActionable {
					return false
				}
			}
			return true
		})
	}

	accountsMerged := `"accountIDs":["acc_s1","acc_s2","acc_s3"]`
	windowReq := func(accounts, window string) string {
		return `{"kind":"CalendarWindow",` + accounts + `,` + window + `,"showDeclined":false}`
	}
	g5Window(w, windowReq(`"accountIDs":["acc_me"]`, g5Week), 500)
	g5Window(w, windowReq(accountsMerged, g5Week), 500)
	g5Window(w, windowReq(`"accountIDs":["acc_me"]`, g5Month), 2000)
	g5Window(w, windowReq(accountsMerged, g5Month), 2000)

	// The Mac app reads through a reader core over the writer's files (spec A3): the same windows, its accounts
	// registered with it as the app registers them.
	readerEvents := newRecorder()
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": lookup(w.handle).config.DataDir}, readerEvents.host())
	for i, id := range append([]string{"acc_me"}, merged...) {
		registered := calendarSubmitted(t, reader, readerEvents, uint64(i+1), fmt.Sprintf(`{"kind":"RegisterAccount","accountID":%q,"email":"%s@example.com","username":"%s@example.com",`+
			`"servers":{"imap":{"host":"127.0.0.1","port":993,"security":"ssl"},"smtp":{"host":"127.0.0.1","port":465,"security":"implicitTLS"}},`+
			`"authKind":"password","secretRefs":{"imapPassword":{"accountID":%q,"kind":"imapPassword"},"smtpPassword":{"accountID":%q,"kind":"smtpPassword"}}}`, id, id, id, id, id))
		mustOK(t, registered)
	}
	t.Logf("CALENDAR_CALL_TIMING setup %.1f s", time.Since(setupStarted).Seconds())

	count := func(what string, want int, got func(api.Result) int) func(api.Result) error {
		return func(r api.Result) error {
			if n := got(r); n != want {
				return fmt.Errorf("%s: %d, want %d", what, n, want)
			}
			return nil
		}
	}
	events := func(r api.Result) int { return len(r.CalendarWindowResult.Events) }
	workloads := []g5Workload{
		{"window week 500, one account", windowReq(`"accountIDs":["acc_me"]`, g5Week), 2 * time.Millisecond, count("events", 500, events), false, nil},
		{"window week 500, three merged", windowReq(accountsMerged, g5Week), 3 * time.Millisecond, count("events", 500, events), false, nil},
		{"window month 2000, one account", windowReq(`"accountIDs":["acc_me"]`, g5Month), 8 * time.Millisecond, count("events", 2000, events), false, nil},
		{"window month 2000, three merged", windowReq(accountsMerged, g5Month), 8 * time.Millisecond, count("events", 2000, events), false, nil},
		{name: "window week 500, reader", request: windowReq(`"accountIDs":["acc_me"]`, g5Week), limit: 2 * time.Millisecond, check: count("events", 500, events), reader: true},
		{name: "window week 500, reader merged", request: windowReq(accountsMerged, g5Week), limit: 3 * time.Millisecond, check: count("events", 500, events), reader: true},
		{name: "window month 2000, reader", request: windowReq(`"accountIDs":["acc_me"]`, g5Month), limit: 8 * time.Millisecond, check: count("events", 2000, events), reader: true},
		{name: "window month 2000, reader merged", request: windowReq(accountsMerged, g5Month), limit: 8 * time.Millisecond, check: count("events", 2000, events), reader: true},
		{"invitations 200 IDs", invitations, 2 * time.Millisecond, count("invitations", g5IDs, func(r api.Result) int { return len(r.CalendarInvitationsResult.Invitations) }), false, nil},
		{"receipts 200 IDs", receipts, 2 * time.Millisecond, count("receipts", g5IDs, func(r api.Result) int { return len(r.CalendarReceiptsResult.Receipts) }), false, nil},
		{"ValidateCalendarDraft", `{"kind":"ValidateCalendarDraft","draft":` + validDraft + `,"now":1762930000000}`, 300 * time.Microsecond,
			func(r api.Result) error {
				if v := r.ValidateCalendarDraftResult; v == nil || v.Create == nil {
					return fmt.Errorf("no create: %+v", v)
				}
				return nil
			}, false, nil},
		// Reported only, and last: their garbage and cold reads must not land in a gated workload's timed calls.
		{name: "window week 500, first read", limit: 0, check: count("events", 500, events), shifted: func(n int) string {
			return windowReq(`"accountIDs":["acc_me"]`, g5Shifted(g5WeekStart, 7, n))
		}},
		{name: "window month 2000, first read", limit: 0, check: count("events", 2000, events), shifted: func(n int) string {
			return windowReq(`"accountIDs":["acc_me"]`, g5Shifted(g5MonthStart, 30, n))
		}},
		{name: "window month 2000, merged first read", limit: 0, check: count("events", 2000, events), shifted: func(n int) string {
			return windowReq(accountsMerged, g5Shifted(g5MonthStart, 30, n))
		}},
		{name: "window week 500, merged first read", limit: 0, check: count("events", 500, events), shifted: func(n int) string {
			return windowReq(accountsMerged, g5Shifted(g5WeekStart, 7, n))
		}},
		{name: "window week 500, reader first read", limit: 0, check: count("events", 500, events), reader: true, shifted: func(n int) string {
			return windowReq(`"accountIDs":["acc_me"]`, g5Shifted(g5WeekStart, 7, n))
		}},
		{name: "window week 500, reader merged first read", limit: 0, check: count("events", 500, events), reader: true, shifted: func(n int) string {
			return windowReq(accountsMerged, g5Shifted(g5WeekStart, 7, n))
		}},
		{name: "window month 2000, reader first read", limit: 0, check: count("events", 2000, events), reader: true, shifted: func(n int) string {
			return windowReq(`"accountIDs":["acc_me"]`, g5Shifted(g5MonthStart, 30, n))
		}},
		{name: "window month 2000, reader merged first read", limit: 0, check: count("events", 2000, events), reader: true, shifted: func(n int) string {
			return windowReq(accountsMerged, g5Shifted(g5MonthStart, 30, n))
		}},
	}
	rounds := g5Rounds()
	profiles := os.Getenv("PLAINPOST_CALENDAR_CALL_TIMING_PROFILE")
	for _, load := range workloads {
		if !g5Wanted(load.name) {
			continue
		}
		handle := w.handle
		if load.reader {
			handle = reader
		}
		calls := 0
		request := func() []byte {
			calls++
			if load.shifted != nil {
				return []byte(`{"request":` + load.shifted(calls) + `}`)
			}
			return []byte(`{"request":` + load.request + `}`)
		}
		// The answer is decoded and checked on the warm-up calls and the last one; in between only its size is
		// compared. Decoding a month in the loop would leave its garbage to the next timed call's GC.
		check := func(out []byte) {
			if err := load.check(w.ok(decodeResponse(t, out))); err != nil {
				t.Fatalf("%s: %v", load.name, err)
			}
		}
		size := 0
		answer := func() time.Duration {
			raw := request()
			started := time.Now()
			out := Call(handle, raw)
			elapsed := time.Since(started)
			if len(out) != size {
				t.Fatalf("%s: a %d-byte answer, the warm-up's was %d", load.name, len(out), size)
			}
			return elapsed
		}
		for range 5 { // warm the statements and the page cache
			out := Call(handle, request())
			check(out)
			size = len(out)
		}
		runtime.GC()
		var profile *os.File
		if profiles != "" {
			var err error
			name := strings.NewReplacer(" ", "_", ",", "").Replace(load.name)
			if profile, err = os.Create(filepath.Join(profiles, name+".pprof")); err != nil {
				t.Fatal(err)
			}
			if err := pprof.StartCPUProfile(profile); err != nil {
				t.Fatal(err)
			}
		}
		times := make([]time.Duration, rounds)
		for i := range times {
			times[i] = answer()
		}
		if profile != nil {
			pprof.StopCPUProfile()
			profile.Close()
		}
		check(Call(handle, request()))
		slices.Sort(times)
		median := times[len(times)/2]
		p95 := times[min(len(times)-1, (len(times)*95+99)/100-1)]
		ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
		t.Logf("CALENDAR_CALL_TIMING %-32s rounds=%d median_ms=%.3f p95_ms=%.3f max_ms=%.3f limit_ms=%.3f", load.name, rounds,
			ms(median), ms(p95), ms(times[len(times)-1]), ms(load.limit))
		if load.limit == 0 {
			continue // reported only: the plan's limits are the repeated call's
		}
		if load.limit > 0 && median > load.limit {
			t.Errorf("%s: median %v over its %v limit (G5)", load.name, median, load.limit)
		}
	}
}

// g5Wanted: PLAINPOST_CALENDAR_CALL_TIMING_WORKLOADS (comma-separated substrings of the workloads' names, e.g.
// "window,receipts") picks workloads, and skips the seeding only the others need; empty runs every workload.
func g5Wanted(name string) bool {
	picked := os.Getenv("PLAINPOST_CALENDAR_CALL_TIMING_WORKLOADS")
	if picked == "" {
		return true
	}
	for _, p := range strings.Split(picked, ",") {
		if p != "" && strings.Contains(name, p) {
			return true
		}
	}
	return false
}

func g5WaitFor(t *testing.T, what string, bound time.Duration, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("no %s within %v", what, bound)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
