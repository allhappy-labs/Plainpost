package calendar

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/internal/caldavtest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
)

// G6, Direct sync (phase 7 plan, performance gates): the device engine's initial sync, an incremental sync with no
// changes and one with 50 changes, against a CalDAV server (5,000 events in 3 calendars, sync-collection) and a
// Google server (2,000 events in 3 calendars, syncToken). Budgets: initial ≤ 15 s (and RSS growth ≤ 30 MB, measured
// on the Mac), no-change ≤ 300 ms, 50 changes ≤ 1 s. The budgets are asserted with PLAINPOST_CALENDAR_TIMING=1 at
// full size; without it the test runs a small size and only reports (it is part of the package's ordinary run).

func timingSize(full int) (int, bool) {
	if os.Getenv("PLAINPOST_CALENDAR_TIMING") == "1" {
		return full, true
	}
	return full / 25, false
}

// rssBytes is the process's resident set: /proc's VmRSS on Linux, the peak (ru_maxrss) elsewhere.
func rssBytes() int64 {
	if f, err := os.Open("/proc/self/status"); err == nil {
		defer f.Close()
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			if fields := strings.Fields(scanner.Text()); len(fields) >= 2 && fields[0] == "VmRSS:" {
				kb, _ := strconv.ParseInt(fields[1], 10, 64)
				return kb << 10
			}
		}
	}
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) != nil {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return int64(usage.Maxrss)
	}
	return int64(usage.Maxrss) << 10
}

func timingEvent(uid string, day, hour int, summary string) string {
	start := time.Date(2026, 11, 1, hour, 0, 0, 0, time.UTC).AddDate(0, 0, day)
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost timing//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261101T090000Z\r\n" +
		"DTSTART:" + start.Format("20060102T150405Z") + "\r\nDTEND:" + start.Add(time.Hour).Format("20060102T150405Z") + "\r\nSUMMARY:" + summary + "\r\n" +
		"LOCATION:Room " + strconv.Itoa(hour) + "\r\nDESCRIPTION:A timing event with a few words of notes.\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

type timingResult struct {
	initial, unchanged, changed time.Duration
	rssGrowth                   int64
	events                      int
}

// measure runs the three syncs through the engine's Refresh (the provider sync, the store's commit, the window's
// projection), the clock moved past the 30 s throttle before each.
func measure(t *testing.T, engine *Engine, clock *testClock, accountID string, change func()) timingResult {
	t.Helper()
	ctx := context.Background()
	w := calendar.Window{Start: time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC), Timezone: "Europe/Berlin"}
	runtime.GC()
	before := rssBytes()
	var out timingResult
	start := time.Now()
	if _, err := engine.Refresh(ctx, accountID, &w, false); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	out.initial = time.Since(start)
	out.rssGrowth = rssBytes() - before
	view, err := engine.Window(ctx, accountID, w, nil, true)
	if err != nil || view.Stale {
		t.Fatalf("window after the initial sync: %+v %v", view.Stale, err)
	}
	out.events = len(view.Events)

	clock.Advance(time.Minute)
	start = time.Now()
	if _, err := engine.Refresh(ctx, accountID, &w, false); err != nil {
		t.Fatalf("incremental sync: %v", err)
	}
	out.unchanged = time.Since(start)

	change()
	clock.Advance(time.Minute)
	start = time.Now()
	if _, err := engine.Refresh(ctx, accountID, &w, false); err != nil {
		t.Fatalf("sync of 50 changes: %v", err)
	}
	out.changed = time.Since(start)
	return out
}

func (r timingResult) check(t *testing.T, name string, budgets bool) {
	t.Logf("G6 %s: initial %v (RSS +%.1f MB), no changes %v, 50 changes %v; %d events in the week", name, r.initial, float64(r.rssGrowth)/(1<<20), r.unchanged, r.changed, r.events)
	if !budgets {
		return
	}
	if r.initial > 15*time.Second {
		t.Errorf("%s initial sync %v > 15 s", name, r.initial)
	}
	if runtime.GOOS == "darwin" && r.rssGrowth > 30<<20 {
		t.Errorf("%s initial sync grew RSS by %d bytes > 30 MB", name, r.rssGrowth)
	}
	if r.unchanged > 300*time.Millisecond {
		t.Errorf("%s no-change sync %v > 300 ms", name, r.unchanged)
	}
	if r.changed > time.Second {
		t.Errorf("%s 50-change sync %v > 1 s", name, r.changed)
	}
}

func TestCalendarDeviceSyncTiming(t *testing.T) {
	t.Run("CalDAV", func(t *testing.T) {
		total, budgets := timingSize(5000)
		dav := caldavtest.NewWith(t, caldavtest.Options{Calendars: 3, SyncCollection: true})
		for i := 0; i < total; i++ {
			dav.PutIn(i%3, fmt.Sprintf("e%05d.ics", i), timingEvent(fmt.Sprintf("timing-%05d", i), i%60, 8+i%10, "Event "+strconv.Itoa(i)))
		}
		w := newWorld(t)
		w.dav = dav
		w.engine.Detach(context.Background())
		_ = w.store.Close()
		w.engine = w.newEngine()
		w.open("epoch-1", false)
		result, err := w.engine.Configure(context.Background(), ConfigureRequest{AccountID: testAccountID, OperationID: "setup-timing", CalDAV: calDAVConfiguration(dav.Endpoint())})
		if err != nil || len(result.Connection.Calendars) != 3 {
			t.Fatalf("setup %+v %v", result, err)
		}
		r := measure(t, w.engine, w.clock, testAccountID, func() {
			for i := 0; i < 50; i++ {
				dav.PutIn(i%3, fmt.Sprintf("e%05d.ics", i*7), timingEvent(fmt.Sprintf("timing-%05d", i*7), (i*7)%60, 9, "Changed "+strconv.Itoa(i)))
			}
		})
		if r.events == 0 {
			t.Fatal("no event in the week")
		}
		r.check(t, "CalDAV", budgets)
	})
	t.Run("Google", func(t *testing.T) {
		total, budgets := timingSize(2000)
		fake := newGoogleTimingFake(total)
		httpClient := &http.Client{Transport: fake}
		mail, _ := host.NewDeviceSecretRef(gdAccount, host.SecretKindGoogleRefreshToken)
		ref, _ := host.NewDeviceSecretRef(gdAccount, host.SecretKindGoogleCalendarRefreshToken)
		vault := &memoryVault{values: map[host.SecretRef][]byte{mail: []byte("synthetic-refresh-1"), ref: []byte("synthetic-refresh-1")}}
		tokens := accounts.New(accounts.Deps{Secrets: vault, HTTP: httpClient})
		if err := tokens.Register(accounts.Account{ID: gdAccount, Email: "me@example.com", Username: "me@example.com",
			IMAP: accounts.Endpoint{Host: "imap.gmail.com", Port: 993, Security: "ssl"}, SMTP: accounts.Endpoint{Host: "smtp.gmail.com", Port: 465, Security: "implicitTLS"},
			Auth: accounts.AuthOAuthGoogle, RefreshToken: mail, ClientID: gdClientID}); err != nil {
			t.Fatal(err)
		}
		clock := &testClock{now: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)}
		engine := New(Config{Accounts: tokens, Secrets: vault, Direct: func(context.Context, string) (bool, error) { return true, nil },
			Network: DeviceNetworkWithRoots(nil, httpClient), Now: clock.Now})
		db, err := calendarsqlite.Open(context.Background(), t.TempDir(), store.Writer, calendarsqlite.Options{Epoch: "e", Mail: &testMail{}, Now: clock.Now})
		if err != nil {
			t.Fatal(err)
		}
		engine.Attach(db)
		t.Cleanup(func() {
			engine.Close()
			_ = db.Close()
		})
		result, err := engine.Configure(context.Background(), ConfigureRequest{AccountID: gdAccount, OperationID: "setup-timing", GoogleExistingGrant: true})
		if err != nil || len(result.Connection.Calendars) != 3 {
			t.Fatalf("setup %+v %v", result, err)
		}
		r := measure(t, engine, clock, gdAccount, func() { fake.change(50) })
		if r.events == 0 {
			t.Fatal("no event in the week")
		}
		r.check(t, "Google", budgets)
	})
}

// googleTimingFake is a Google Calendar with three calendars and syncToken increments.
type googleTimingFake struct {
	mu     sync.Mutex
	seq    int
	events map[string][]googleTimingEvent // calendar → events
}

type googleTimingEvent struct {
	id, summary string
	day, hour   int
	seq         int
}

var googleTimingCalendars = []string{"me@example.com", "team@group.calendar.google.com", "home@group.calendar.google.com"}

func newGoogleTimingFake(total int) *googleTimingFake {
	g := &googleTimingFake{events: map[string][]googleTimingEvent{}}
	for i := 0; i < total; i++ {
		g.seq++
		cal := googleTimingCalendars[i%3]
		g.events[cal] = append(g.events[cal], googleTimingEvent{id: fmt.Sprintf("ev%05d", i), summary: "Event " + strconv.Itoa(i), day: i % 60, hour: 8 + i%10, seq: g.seq})
	}
	return g
}

func (g *googleTimingFake) change(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := 0; i < n; i++ {
		cal := googleTimingCalendars[i%3]
		g.seq++
		e := &g.events[cal][(i/3)%len(g.events[cal])]
		e.summary, e.seq = "Changed "+strconv.Itoa(i), g.seq
	}
}

func (g *googleTimingFake) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(status int, body any) *http.Response {
		raw, _ := json.Marshal(body)
		h := http.Header{}
		h.Set("Content-Type", "application/json; charset=UTF-8")
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(string(raw))), Request: r}
	}
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
	}
	if r.URL.Host == "oauth2.googleapis.com" {
		return reply(200, map[string]any{"access_token": "synthetic-access-1", "expires_in": 3599, "token_type": "Bearer",
			"scope": "https://www.googleapis.com/auth/calendar.calendarlist.readonly https://www.googleapis.com/auth/calendar.events https://mail.google.com/"}), nil
	}
	path := strings.TrimPrefix(r.URL.Path, "/calendar/v3")
	if path == "/users/me/calendarList" {
		items := []any{}
		for i, id := range googleTimingCalendars {
			item := map[string]any{"id": id, "summary": id, "timeZone": "Europe/Berlin", "backgroundColor": "#9fe1e7", "accessRole": "owner"}
			if i == 0 {
				item["primary"] = true
			}
			items = append(items, item)
		}
		return reply(200, map[string]any{"kind": "calendar#calendarList", "items": items}), nil
	}
	parts := strings.Split(strings.TrimPrefix(path, "/calendars/"), "/")
	if len(parts) != 2 || parts[1] != "events" || r.Method != "GET" {
		return reply(404, map[string]any{"error": map[string]any{"code": 404, "errors": []any{map[string]any{"reason": "notFound"}}}}), nil
	}
	cal, _ := url.PathUnescape(parts[0])
	since := 0
	if token := r.URL.Query().Get("syncToken"); token != "" {
		since, _ = strconv.Atoi(strings.TrimPrefix(token, "s"))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	items := []any{}
	for _, e := range g.events[cal] {
		if e.seq <= since {
			continue
		}
		start := time.Date(2026, 11, 1, e.hour, 0, 0, 0, time.UTC).AddDate(0, 0, e.day)
		items = append(items, map[string]any{"kind": "calendar#event", "id": e.id, "etag": fmt.Sprintf(`"%d"`, e.seq), "status": "confirmed",
			"iCalUID": e.id + "@google.com", "summary": e.summary, "organizer": map[string]any{"email": cal, "self": cal == "me@example.com"},
			"start": map[string]any{"dateTime": start.Format(time.RFC3339), "timeZone": "Europe/Berlin"},
			"end":   map[string]any{"dateTime": start.Add(time.Hour).Format(time.RFC3339), "timeZone": "Europe/Berlin"}})
	}
	return reply(200, map[string]any{"kind": "calendar#events", "items": items, "nextSyncToken": "s" + strconv.Itoa(g.seq)}), nil
}
