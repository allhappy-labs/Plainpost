// Package caldavtest is a stateful CalDAV server for the core's calendar tests (P7-e1): basic RFC 4791 (no
// scheduling, no sync-collection, so RSVPs and invitations go by mail), discovery in three hops, the ETag listing
// and multiget, GET and PUT with If-None-Match / If-Match, and two faults: a PUT whose reply is lost after it
// applied, and PUTs refused 503. Tests, and the DEBUG seeded calendar's Direct fixture (core/ffi/debug_calendar.go,
// debugHooks only: Start, without a test).
package caldavtest

import (
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Username and Password are the server's one account.
const (
	Username = "me"
	Password = "dav-secret"
	// Address is the account's calendar user address.
	Address = "me@example.test"
	// Calendar is the account's one calendar's path.
	Calendar = "/calendars/me/work/"
)

type object struct {
	etag string
	data string
	seq  int
}

// Options shape a server.
type Options struct {
	// Calendars is how many calendars the account has (default 1): Calendar, then /calendars/me/cal2/, ….
	Calendars int
	// SyncCollection advertises and answers RFC 6578 sync-collection (else the ETag listing).
	SyncCollection bool
	// Names and Colors are the calendars' display names and colours, by index (default: Work, Calendar 2, …; #3366ff).
	Names  []string
	Colors []string
}

// Server is the fake.
type Server struct {
	mu      sync.Mutex
	objects map[string]object // path → object
	seq     int
	dropPut bool
	fail    bool
	hold    chan struct{}
	options Options
	puts    int
	reqs    int
	srv     *httptest.Server
}

// Cleaner is the part of testing.TB the server needs (so the package doesn't import testing).
type Cleaner interface{ Cleanup(func()) }

// New starts a server for t's lifetime.
func New(t Cleaner) *Server { return NewWith(t, Options{}) }

// NewWith starts a server with options for t's lifetime.
func NewWith(t Cleaner, options Options) *Server {
	d := Start(options)
	t.Cleanup(d.Close)
	return d
}

// Start starts a server on 127.0.0.1 with options; Close stops it.
func Start(options Options) *Server {
	if options.Calendars <= 0 {
		options.Calendars = 1
	}
	d := &Server{objects: map[string]object{}, options: options}
	d.srv = httptest.NewTLSServer(http.HandlerFunc(d.serve))
	return d
}

// Close stops the server.
func (d *Server) Close() { d.srv.Close() }

// Endpoint is the account's CalDAV endpoint.
func (d *Server) Endpoint() string { return d.srv.URL + "/dav/" }

// Roots trusts the server's certificate.
func (d *Server) Roots() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(d.srv.Certificate())
	return pool
}

// CalendarPath is the i-th calendar's path (0: Calendar).
func CalendarPath(i int) string {
	if i == 0 {
		return Calendar
	}
	return fmt.Sprintf("/calendars/me/cal%d/", i+1)
}

// Put stores an object in the first calendar.
func (d *Server) Put(name, data string) { d.PutIn(0, name, data) }

// PutIn stores (or replaces) an object in the i-th calendar.
func (d *Server) PutIn(i int, name, data string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seq++
	d.objects[CalendarPath(i)+name] = object{etag: fmt.Sprintf(`"%d"`, d.seq), data: data, seq: d.seq}
}

// DropNextPutReply: the next PUT applies, then its connection drops before the reply (a lost acknowledgement).
func (d *Server) DropNextPutReply() {
	d.mu.Lock()
	d.dropPut = true
	d.mu.Unlock()
}

// FailPuts answers every PUT 503 without applying it (or stops doing so).
func (d *Server) FailPuts(fail bool) {
	d.mu.Lock()
	d.fail = fail
	d.mu.Unlock()
}

// HoldPuts makes every PUT wait (before it applies) until release is called: a write held in flight.
func (d *Server) HoldPuts() (release func()) {
	hold := make(chan struct{})
	d.mu.Lock()
	d.hold = hold
	d.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			d.mu.Lock()
			d.hold = nil
			d.mu.Unlock()
			close(hold)
		})
	}
}

// UIDCount counts the stored objects whose data names uid.
func (d *Server) UIDCount(uid string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, o := range d.objects {
		if strings.Contains(o.data, "UID:"+uid+"\r\n") {
			n++
		}
	}
	return n
}

// Count is how many objects the calendar holds.
func (d *Server) Count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.objects)
}

// PutCount is how many PUTs applied.
func (d *Server) PutCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.puts
}

// Requests is how many authenticated requests the server answered.
func (d *Server) Requests() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reqs
}

func davMulti(rows string) string {
	return `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">` + rows + `</d:multistatus>`
}

func davProp(href, props string) string {
	return `<d:response><d:href>` + href + `</d:href><d:propstat><d:prop>` + props + `</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

var (
	hrefPattern  = regexp.MustCompile(`<d:href>([^<]+)</d:href>`)
	tokenPattern = regexp.MustCompile(`<d:sync-token>([^<]*)</d:sync-token>`)
)

func (d *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if user, password, ok := r.BasicAuth(); !ok || user != Username || password != Password {
		w.WriteHeader(401)
		return
	}
	d.mu.Lock()
	d.reqs++
	d.mu.Unlock()
	multi := func(rows string) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(207)
		_, _ = io.WriteString(w, davMulti(rows))
	}
	switch {
	case r.Method == "PROPFIND" && r.URL.Path == "/dav/":
		multi(davProp("/dav/", `<d:current-user-principal><d:href>/principals/me/</d:href></d:current-user-principal>`))
	case r.Method == "PROPFIND" && r.URL.Path == "/principals/me/":
		multi(davProp("/principals/me/", `<c:calendar-home-set><d:href>/calendars/me/</d:href></c:calendar-home-set><c:calendar-user-address-set><d:href>mailto:`+Address+`</d:href></c:calendar-user-address-set>`))
	case r.Method == "PROPFIND" && r.URL.Path == "/calendars/me/":
		reports := `<d:supported-report-set><d:supported-report><d:report><c:calendar-multiget/></d:report></d:supported-report>`
		if d.options.SyncCollection {
			reports += `<d:supported-report><d:report><d:sync-collection/></d:report></d:supported-report>`
		}
		reports += `</d:supported-report-set>`
		rows := davProp("/calendars/me/", `<d:resourcetype><d:collection/></d:resourcetype>`)
		for i := 0; i < d.options.Calendars; i++ {
			name, color := "Work", "#3366ff"
			if i > 0 {
				name = fmt.Sprintf("Calendar %d", i+1)
			}
			if i < len(d.options.Names) {
				name = d.options.Names[i]
			}
			if i < len(d.options.Colors) {
				color = d.options.Colors[i]
			}
			rows += davProp(CalendarPath(i), `<d:resourcetype><d:collection/><c:calendar/></d:resourcetype><d:displayname>`+xmlEscape(name)+`</d:displayname><a:calendar-color xmlns:a="http://apple.com/ns/ical/">`+color+`</a:calendar-color>`+
				`<d:current-user-privilege-set><d:privilege><d:read/></d:privilege><d:privilege><d:write/></d:privilege></d:current-user-privilege-set>`+reports)
		}
		multi(rows)
	case r.Method == "REPORT" && strings.Contains(string(body), "sync-collection"):
		token := 0
		if m := tokenPattern.FindStringSubmatch(string(body)); m != nil {
			fmt.Sscanf(m[1], "tok-%d", &token)
		}
		d.mu.Lock()
		paths := make([]string, 0, len(d.objects))
		for path, o := range d.objects {
			if strings.HasPrefix(path, r.URL.Path) && o.seq > token {
				paths = append(paths, path)
			}
		}
		sort.Strings(paths)
		var rows strings.Builder
		for _, path := range paths {
			rows.WriteString(davProp(path, `<d:getetag>`+d.objects[path].etag+`</d:getetag>`))
		}
		rows.WriteString(`<d:sync-token>tok-` + fmt.Sprint(d.seq) + `</d:sync-token>`)
		d.mu.Unlock()
		multi(rows.String())
	case r.Method == "REPORT" && strings.Contains(string(body), "calendar-query"):
		d.mu.Lock()
		paths := make([]string, 0, len(d.objects))
		for path := range d.objects {
			if strings.HasPrefix(path, r.URL.Path) {
				paths = append(paths, path)
			}
		}
		sort.Strings(paths)
		var rows strings.Builder
		for _, path := range paths {
			rows.WriteString(davProp(path, `<d:getetag>`+d.objects[path].etag+`</d:getetag>`))
		}
		d.mu.Unlock()
		multi(rows.String())
	case r.Method == "REPORT" && strings.Contains(string(body), "calendar-multiget"):
		var rows strings.Builder
		d.mu.Lock()
		for _, m := range hrefPattern.FindAllStringSubmatch(string(body), -1) {
			href := m[1]
			if i := strings.Index(href, "://"); i >= 0 {
				href = href[strings.Index(href[i+3:], "/")+i+3:]
			}
			o, ok := d.objects[href]
			if !ok {
				rows.WriteString(`<d:response><d:href>` + href + `</d:href><d:status>HTTP/1.1 404 Not Found</d:status></d:response>`)
				continue
			}
			rows.WriteString(davProp(href, `<d:getetag>`+o.etag+`</d:getetag><c:calendar-data>`+xmlEscape(o.data)+`</c:calendar-data>`))
		}
		d.mu.Unlock()
		multi(rows.String())
	case r.Method == "GET":
		d.mu.Lock()
		o, ok := d.objects[r.URL.Path]
		d.mu.Unlock()
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("ETag", o.etag)
		w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
		_, _ = io.WriteString(w, o.data)
	case r.Method == "PUT":
		d.mu.Lock()
		if hold := d.hold; hold != nil {
			d.mu.Unlock()
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
			d.mu.Lock()
		}
		if d.fail {
			d.mu.Unlock()
			w.WriteHeader(503)
			return
		}
		existing, exists := d.objects[r.URL.Path]
		if r.Header.Get("If-None-Match") == "*" && exists || r.Header.Get("If-Match") != "" && (!exists || existing.etag != r.Header.Get("If-Match")) {
			d.mu.Unlock()
			w.WriteHeader(412)
			return
		}
		d.seq++
		d.puts++
		etag := fmt.Sprintf(`"%d"`, d.seq)
		d.objects[r.URL.Path] = object{etag: etag, data: string(body), seq: d.seq}
		drop := d.dropPut
		d.dropPut = false
		d.mu.Unlock()
		if drop {
			if hijacker, ok := w.(http.Hijacker); ok {
				if conn, _, err := hijacker.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
		}
		w.Header().Set("ETag", etag)
		w.WriteHeader(201)
	default:
		w.WriteHeader(404)
	}
}
