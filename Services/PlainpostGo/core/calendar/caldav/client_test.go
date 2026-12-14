package caldav

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEndpointRejectsCredentialsAndCleartext(t *testing.T) {
	for _, raw := range []string{"http://calendar.example.test", "https://u:p@calendar.example.test", "https://calendar.example.test/#frag", "https:///missing", "https://example.test:bad"} {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		if ValidateEndpoint(u) == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	u, _ := url.Parse("https://calendar.example.test/dav/")
	if err := ValidateEndpoint(u); err != nil {
		t.Fatal(err)
	}
}

const ns = `xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"`

func multi(rows string) string { return `<d:multistatus ` + ns + `>` + rows + `</d:multistatus>` }
func prop(href, properties string) string {
	return `<d:response><d:href>` + href + `</d:href><d:propstat><d:prop>` + properties + `</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`
}
func serveXML(w http.ResponseWriter, s string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(207)
	fmt.Fprint(w, s)
}
func fixture(t *testing.T, h http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	u, _ := url.Parse(s.URL)
	hc, err := NewHTTPClient(u, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")})
	if err != nil {
		t.Fatal(err)
	}
	tr := hc.Transport.(*originTransport).transport
	tr.TLSClientConfig = s.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	t.Cleanup(tr.CloseIdleConnections)
	c, err := NewClient(u, "alice", "secret", hc)
	if err != nil {
		t.Fatal(err)
	}
	return c, s
}
func TestPurelymailBasicDiscoveryRelativeRedirect(t *testing.T) {
	c, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "alice" || pass != "secret" || r.TLS == nil {
			t.Error("missing TLS basic authentication")
		}
		switch r.URL.Path {
		case "/.well-known/caldav":
			w.Header().Set("Location", "/dav/")
			w.WriteHeader(301)
		case "/dav/":
			serveXML(w, multi(prop("/dav/", `<d:current-user-principal><d:href>../principal/</d:href></d:current-user-principal>`)))
		case "/principal/":
			serveXML(w, multi(prop("/principal/", `<c:calendar-home-set><d:href>../home/</d:href></c:calendar-home-set><c:calendar-user-address-set><d:href>mailto:alice@example.test</d:href></c:calendar-user-address-set>`)))
		case "/home/":
			serveXML(w, multi(prop("/home/work/", `<d:resourcetype><d:collection/><c:calendar/></d:resourcetype><d:displayname>Work</d:displayname><d:current-user-privilege-set><d:privilege><d:write/></d:privilege></d:current-user-privilege-set>`)))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	})
	cols, err := c.Collections(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(cols) != 1 || cols[0].Name != "Work" || !cols[0].Writable || cols[0].SyncCollection || cols[0].Scheduling {
		t.Fatalf("%+v", cols)
	}
}
func TestRedirectPolicy(t *testing.T) {
	for _, location := range []string{"http://example.test/", "https://other.example.test/", "https://u:p@example.test/"} {
		t.Run(location, func(t *testing.T) {
			c, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Location", location); w.WriteHeader(302) })
			if _, err := c.Collections(context.Background()); err == nil {
				t.Fatal("accepted unsafe redirect")
			}
		})
	}
}
func TestMalformedPartialAndBoundedXML(t *testing.T) {
	for name, body := range map[string]string{"malformed": "<", "partial": multi(`<d:response><d:href>/bad</d:href><d:status>HTTP/1.1 403 Forbidden</d:status></d:response>`), "deep": multi(strings.Repeat("<x>", 65) + strings.Repeat("</x>", 65)), "large": strings.Repeat(" ", 8<<20) + multi(""), "wrongroot": "<hello/>", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			c, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) { serveXML(w, body) })
			if _, err := c.Collections(context.Background()); err == nil {
				t.Fatal("accepted invalid enumeration")
			}
		})
	}
}

// expiringContext is a context whose deadline passes when expire is called,
// so a test fixes the moment instead of racing a wall-clock deadline.
type expiringContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newExpiringContext() *expiringContext {
	return &expiringContext{Context: context.Background(), done: make(chan struct{})}
}
func (c *expiringContext) expire()               { c.once.Do(func() { close(c.done) }) }
func (c *expiringContext) Done() <-chan struct{} { return c.done }
func (c *expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// abortWhenClientGoes holds the request until the client cancels, then drops
// the connection. Returning normally would let net/http finish the response
// (an implicit empty 200, or a terminated chunked body), which the client
// can still read: its TLS close sends close_notify, which cancels the
// server's context, before the socket closes.
func abortWhenClientGoes(r *http.Request) {
	<-r.Context().Done()
	panic(http.ErrAbortHandler)
}

// afterHeaders runs fn once a response's headers have arrived, before the
// caller reads its body.
type afterHeaders struct {
	base http.RoundTripper
	fn   func()
}

func (a afterHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := a.base.RoundTrip(r)
	if err == nil {
		a.fn()
	}
	return resp, err
}

func TestTimeoutAndBackoff(t *testing.T) {
	ctx := newExpiringContext()
	// The server never answers: the deadline passes once it holds the
	// request, and the client's cancellation ends the handler.
	c, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		ctx.expire()
		abortWhenClientGoes(r)
	})
	if _, err := c.Collections(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	for _, code := range []int{429, 503} {
		c, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(code)
		})
		_, err := c.Collections(context.Background())
		var backoff *BackoffError
		if !errors.As(err, &backoff) || backoff.RetryAfter != 120*time.Second {
			t.Fatalf("%v", err)
		}
	}
}
func TestETagFallbackChangedAndDeletedOnlyAfterComplete(t *testing.T) {
	generation := 0
	gets := 0
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "calendar-query") {
			rows := prop("/cal/a.ics", `<d:getetag>"a"</d:getetag>`)
			if generation == 0 {
				rows += prop("/cal/b.ics", `<d:getetag>"b"</d:getetag>`)
			}
			if generation == 2 {
				rows += `<d:response><d:href>/cal/bad.ics</d:href><d:status>HTTP/1.1 403 Forbidden</d:status></d:response>`
			}
			serveXML(w, multi(rows))
			return
		}
		if strings.Contains(string(body), "calendar-multiget") {
			gets++
			rows := prop("/cal/a.ics", `<d:getetag>"a"</d:getetag><c:calendar-data>full recurrence</c:calendar-data>`)
			if generation == 0 {
				rows += prop("/cal/b.ics", `<d:getetag>"b"</d:getetag><c:calendar-data>second</c:calendar-data>`)
			}
			serveXML(w, multi(rows))
			return
		}
		t.Errorf("unexpected request %s", body)
	})
	col := calendar.Collection{ProviderID: s.URL + "/cal/"}
	first, err := c.Fetch(context.Background(), col, "")
	if err != nil || !first.Complete || len(first.Resources) != 2 || first.Checkpoint == "" {
		t.Fatalf("%+v %v", first, err)
	}
	generation = 1
	second, err := c.Fetch(context.Background(), col, first.Checkpoint)
	if err != nil || !second.Complete || len(second.Resources) != 1 || !second.Resources[0].Deleted || gets != 1 {
		t.Fatalf("%+v %v gets=%d", second, err, gets)
	}
	generation = 2
	bad, err := c.Fetch(context.Background(), col, second.Checkpoint)
	if err == nil || bad.Complete || bad.Checkpoint != "" || len(bad.Resources) != 0 {
		t.Fatalf("partial batch escaped %+v %v", bad, err)
	}
}

func TestSyncPaginationInvalidTokenAndPartialErrors(t *testing.T) {
	calls := 0
	invalid := false
	failLast := false
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		body := string(data)
		if strings.Contains(body, "calendar-multiget") {
			serveXML(w, multi(prop("/cal/a.ics", `<d:getetag>"a"</d:getetag><c:calendar-data>full recurrence</c:calendar-data>`)+prop("/cal/b.ics", `<d:getetag>"b"</d:getetag><c:calendar-data>other</c:calendar-data>`)))
			return
		}
		calls++
		if strings.Contains(body, "<d:sync-token>t2</d:sync-token>") && invalid {
			w.WriteHeader(403)
			fmt.Fprint(w, `<d:error xmlns:d="DAV:"><d:valid-sync-token/></d:error>`)
			return
		}
		if strings.Contains(body, "<d:sync-token>t1</d:sync-token>") {
			rows := prop("/cal/b.ics", `<d:getetag>"b"</d:getetag>`)
			if failLast {
				rows += `<d:response><d:href>/cal/forbidden.ics</d:href><d:status>HTTP/1.1 403 Forbidden</d:status></d:response>`
			}
			serveXML(w, multi(rows+`<d:sync-token>t2</d:sync-token>`))
			return
		}
		serveXML(w, multi(prop("/cal/a.ics", `<d:getetag>"a"</d:getetag>`)+`<d:response><d:href>/cal/</d:href><d:status>HTTP/1.1 507 Insufficient Storage</d:status><d:error><d:number-of-matches-within-limits/></d:error></d:response><d:sync-token>t1</d:sync-token>`))
	})
	col := calendar.Collection{ProviderID: s.URL + "/cal/", SyncCollection: true}
	batch, err := c.Fetch(context.Background(), col, "")
	if err != nil || !batch.Complete || !batch.Reset || len(batch.Resources) != 2 || calls != 2 {
		t.Fatalf("%+v %v calls %d", batch, err, calls)
	}
	cp1, _ := decodeCheckpoint(batch.Checkpoint, mustURL(t, col.ProviderID))
	invalid = true
	fresh, err := c.Fetch(context.Background(), col, batch.Checkpoint)
	cp2, _ := decodeCheckpoint(fresh.Checkpoint, mustURL(t, col.ProviderID))
	if err != nil || !fresh.Reset || !fresh.Complete || cp1.Generation == cp2.Generation || calls != 5 {
		t.Fatalf("%+v %v calls %d", fresh, err, calls)
	}
	failLast = true
	bad, err := c.Fetch(context.Background(), col, "")
	if err == nil || bad.Complete || bad.Checkpoint != "" || len(bad.Resources) > 0 {
		t.Fatalf("partial page escaped %+v %v", bad, err)
	}
}
func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, e := url.Parse(raw)
	if e != nil {
		t.Fatal(e)
	}
	return u
}
func TestSyncDeltaDeletionAndMissingToken(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				token := `<d:sync-token>next</d:sync-token>`
				if missing {
					token = ""
				}
				serveXML(w, multi(`<d:response><d:href>/cal/gone.ics</d:href><d:status>HTTP/1.1 404 Not Found</d:status></d:response>`+token))
			})
			col := calendar.Collection{ProviderID: s.URL + "/cal/", SyncCollection: true}
			u := mustURL(t, col.ProviderID)
			cp, _ := encodeCheckpoint(checkpoint{Version: 1, Scope: scope(u), Mode: "sync", Token: "old", Generation: "g"})
			batch, err := c.Fetch(context.Background(), col, cp)
			if missing {
				if err == nil || batch.Complete {
					t.Fatal("missing token accepted")
				}
			} else if err != nil || batch.Reset || len(batch.Resources) != 1 || !batch.Resources[0].Deleted {
				t.Fatalf("%+v %v", batch, err)
			}
		})
	}
}
func TestETagPaginationAndRestart(t *testing.T) {
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if strings.Contains(string(data), "calendar-multiget") {
			serveXML(w, multi(prop("/cal/a.ics", `<d:getetag>"a"</d:getetag><c:calendar-data>one</c:calendar-data>`)+prop("/cal/b.ics", `<d:getetag>"b"</d:getetag><c:calendar-data>two</c:calendar-data>`)))
			return
		}
		if r.URL.Path == "/cal/" {
			w.Header().Set("Link", `</page2>; rel="next"`)
			serveXML(w, multi(prop("/cal/a.ics", `<d:getetag>"a"</d:getetag>`)))
		} else {
			serveXML(w, multi(prop("/cal/b.ics", `<d:getetag>"b"</d:getetag>`)))
		}
	})
	col := calendar.Collection{ProviderID: s.URL + "/cal/"}
	batch, err := c.Fetch(context.Background(), col, "")
	if err != nil || !batch.Complete || len(batch.Resources) != 2 {
		t.Fatalf("%+v %v", batch, err)
	}
	restarted, e := NewClient(c.endpoint, "alice", "secret", c.http)
	if e != nil {
		t.Fatal(e)
	}
	next, e := restarted.Fetch(context.Background(), col, batch.Checkpoint)
	if e != nil || !next.Reset || len(next.Resources) != 2 {
		t.Fatalf("%+v %v", next, e)
	}
	if len(next.Checkpoint) > 1024 {
		t.Fatal("checkpoint contains inventory")
	}
}
func TestMissingMultigetAndPropertyFailureCannotCommit(t *testing.T) {
	for _, bad := range []string{multi(""), multi(`<d:response><d:href>/cal/a.ics</d:href><d:propstat><d:prop><c:calendar-data/></d:prop><d:status>HTTP/1.1 403 Forbidden</d:status></d:propstat></d:response>`)} {
		c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "calendar-query") {
				serveXML(w, multi(prop("/cal/a.ics", `<d:getetag>"a"</d:getetag>`)))
			} else {
				serveXML(w, bad)
			}
		})
		batch, e := c.Fetch(context.Background(), calendar.Collection{ProviderID: s.URL + "/cal/"}, "")
		if e == nil || batch.Complete || batch.Checkpoint != "" {
			t.Fatalf("%+v %v", batch, e)
		}
	}
}
func TestResourceCountBound(t *testing.T) {
	body := multi(strings.Repeat(prop("/cal/a.ics", `<d:getetag>"a"</d:getetag>`), 10001))
	if _, err := decodeMulti(context.Background(), []byte(body), false); err == nil {
		t.Fatal("resource count exceeded")
	}
}

func TestDiscoveryExhaustsPagesAndAcceptsDirectCollection(t *testing.T) {
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/caldav":
			serveXML(w, multi(prop("/.well-known/caldav", `<c:calendar-home-set><d:href>/home/</d:href></c:calendar-home-set>`)))
		case "/home/":
			w.Header().Set("Link", `</home/page2>; rel="next"`)
			serveXML(w, multi(prop("/home/a/", `<d:resourcetype><c:calendar/></d:resourcetype>`)))
		case "/home/page2":
			serveXML(w, multi(prop("/home/b/", `<d:resourcetype><c:calendar/></d:resourcetype>`)))
		case "/home/a/":
			serveXML(w, multi(prop("/home/a/", `<d:resourcetype><c:calendar/></d:resourcetype>`)))
		}
	})
	cols, e := c.Collections(context.Background())
	if e != nil || len(cols) != 2 {
		t.Fatalf("%+v %v", cols, e)
	}
	direct, e := NewClient(mustURL(t, s.URL+"/home/a/"), "alice", "secret", c.http)
	if e != nil {
		t.Fatal(e)
	}
	cols, e = direct.Collections(context.Background())
	if e != nil || len(cols) != 1 {
		t.Fatalf("%+v %v", cols, e)
	}
}

func TestResourceRelativeHrefOnCollectionWithoutTrailingSlash(t *testing.T) {
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cal/a.ics" {
			t.Errorf("%s", r.URL.Path)
		}
		w.Header().Set("ETag", `"one"`)
		fmt.Fprint(w, eventData)
	})
	r, e := c.Get(context.Background(), calendar.Collection{ProviderID: s.URL + "/cal"}, "a.ics")
	if e != nil || r.Revision != `"one"` {
		t.Fatalf("%+v %v", r, e)
	}
}

func TestProductionHTTPClientRejectsUnapprovedInitialOrigin(t *testing.T) {
	approved := mustURL(t, "https://calendar.example.test")
	hc, err := NewHTTPClient(approved, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")})
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unapproved origin reached") }))
	defer s.Close()
	_, err = hc.Get(s.URL)
	if err == nil || !strings.Contains(err.Error(), "caldav_origin_denied") {
		t.Fatalf("origin check absent: %v", err)
	}
}
func TestMultiStatusMustUse207AndDepthZeroMustMatchTarget(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		href string
	}{{"wrong status", 200, "/.well-known/caldav"}, {"wrong resource", 207, "/foreign"}} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				fmt.Fprint(w, multi(prop(tc.href, `<d:resourcetype><c:calendar/></d:resourcetype>`)))
			})
			if _, e := c.Collections(context.Background()); e == nil {
				t.Fatal("accepted invalid depth-zero discovery")
			}
		})
	}
}

func TestSyncDepthAndTruncationWithoutOptionalError(t *testing.T) {
	page := 0
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Depth") != "0" {
			t.Error("sync-collection must use Depth: 0")
		}
		page++
		if page == 1 {
			serveXML(w, multi(`<d:response><d:href>/cal/</d:href><d:status>HTTP/1.1 507 Insufficient Storage</d:status></d:response><d:sync-token>one</d:sync-token>`))
		} else {
			serveXML(w, multi(`<d:sync-token>two</d:sync-token>`))
		}
	})
	batch, e := c.Fetch(context.Background(), calendar.Collection{ProviderID: s.URL + "/cal/", SyncCollection: true}, "")
	if e != nil || !batch.Complete || page != 2 {
		t.Fatalf("%+v %v pages %d", batch, e, page)
	}
}
func TestSpecialUseIPv6AndIPv4RelaysDenied(t *testing.T) {
	for _, ip := range []string{"::127.0.0.1", "100::1", "192.88.99.1", "2001:2::1"} {
		if AllowedAddress(netip.MustParseAddr(ip), nil) {
			t.Errorf("allowed %s", ip)
		}
	}
}

func TestPaginationRelativeHrefUsesPageURL(t *testing.T) {
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "calendar-multiget") {
			serveXML(w, multi(prop("/cal/pages/b.ics", `<d:getetag>"b"</d:getetag><c:calendar-data>body</c:calendar-data>`)))
			return
		}
		if r.URL.Path == "/cal/" {
			w.Header().Set("Link", `</cal/pages/second>; rel="next"`)
			serveXML(w, multi(""))
		} else {
			serveXML(w, multi(prop("b.ics", `<d:getetag>"b"</d:getetag>`)))
		}
	})
	batch, e := c.Fetch(context.Background(), calendar.Collection{ProviderID: s.URL + "/cal/"}, "")
	if e != nil || len(batch.Resources) != 1 || batch.Resources[0].ProviderID != s.URL+"/cal/pages/b.ics" {
		t.Fatalf("%+v %v", batch, e)
	}
}

func TestPaginationRelationsAndMalformedLinks(t *testing.T) {
	for _, header := range []string{`</page2>; rel="previous next"`, `</page,2>; rel=next`, `</other>; rel=alternate, </page2>; rel="next"`} {
		next, err := nextLink(header)
		if err != nil || next == "" {
			t.Fatalf("lost continuation %q: %q %v", header, next, err)
		}
	}
	for _, header := range []string{`</page2; rel="next"`, `</page2>; rel="next`, `</one>; rel=next, </two>; rel=next`} {
		if _, err := nextLink(header); err == nil {
			t.Errorf("malformed pagination accepted: %s", header)
		}
	}
}

func TestSameOriginQueryPagination(t *testing.T) {
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "" {
			w.Header().Set("Link", `<?page=2>; rel="next"`)
		}
		serveXML(w, multi(""))
	})
	batch, err := c.Fetch(context.Background(), calendar.Collection{ProviderID: s.URL + "/cal/"}, "")
	if err != nil || !batch.Complete {
		t.Fatalf("%+v %v", batch, err)
	}
}

func TestTimeoutWhileReadingBodyAndLargeBackoff(t *testing.T) {
	// Headers arrive, the body never does: the deadline passes once the
	// client holds the headers, so it lands while the body is being read.
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("ETag", `"one"`)
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		abortWhenClientGoes(r)
	})
	ctx := newExpiringContext()
	c.http.Transport = afterHeaders{base: c.http.Transport, fn: ctx.expire}
	_, err := c.Get(ctx, calendar.Collection{ProviderID: s.URL + "/cal/"}, "a.ics")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost read deadline: %v", err)
	}
	c, _ = fixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "100000")
		w.WriteHeader(429)
	})
	_, err = c.Collections(context.Background())
	var b *BackoffError
	if !errors.As(err, &b) || b.RetryAfter != 24*time.Hour {
		t.Fatalf("unsafe large backoff: %v %+v", err, b)
	}
}
func TestAllowedAddress(t *testing.T) {
	for _, tc := range []struct {
		ip   string
		want bool
	}{{"8.8.8.8", true}, {"2001:4860:4860::8888", true}, {"127.0.0.1", false}, {"10.0.0.1", false}, {"169.254.169.254", false}, {"::1", false}, {"fe80::1", false}, {"fc00::1", false}, {"::ffff:127.0.0.1", false}, {"::ffff:8.8.8.8", true}, {"100.64.0.1", false}, {"224.0.0.1", false}, {"0.0.0.0", false}, {"::", false}} {
		if got := AllowedAddress(netip.MustParseAddr(tc.ip), nil); got != tc.want {
			t.Errorf("%s: %v", tc.ip, got)
		}
	}
	if !AllowedAddress(netip.MustParseAddr("::ffff:127.0.0.1"), []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}) {
		t.Fatal("explicit test allowlist ignored")
	}
}
func TestCheckedDialRejectsEveryAddressBeforeConnecting(t *testing.T) {
	d := checkedDialer{lookup: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("127.0.0.1")}, nil
	}, dial: func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("dialed mixed public/private answer")
		return nil, nil
	}}
	if _, err := d.DialContext(context.Background(), "tcp", "example.test:443"); err == nil {
		t.Fatal("accepted mixed answer")
	}
}
func TestCheckedDialConnectsIPAndRetainsTLSHostname(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer s.Close()
	u, _ := url.Parse(s.URL)
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	d := checkedDialer{policy: PublicAddressPolicy([]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}), lookup: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}, dial: func(ctx context.Context, n, a string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(a)
		if host != "127.0.0.1" {
			t.Errorf("unchecked address %s", a)
			return nil, errors.New("unchecked test address")
		}
		return (&net.Dialer{}).DialContext(ctx, n, a)
	}}
	tr := &http.Transport{DialContext: d.DialContext, TLSClientConfig: &tls.Config{RootCAs: roots}}
	defer tr.CloseIdleConnections()
	u.Host = net.JoinHostPort("example.com", u.Port()) // httptest certificate includes example.com.
	resp, err := (&http.Client{Transport: tr}).Get(u.String())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestRepeatedLinkHeadersCannotCompletePartialETagEnumeration(t *testing.T) {
	for _, scenario := range []string{"initial", "incremental", "later-page-error"} {
		t.Run(scenario, func(t *testing.T) {
			calls := 0
			c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), "calendar-multiget") {
					rows := prop("/cal/a.ics", `<d:getetag>"a"</d:getetag><c:calendar-data>one</c:calendar-data>`)
					if strings.Contains(string(body), "/cal/b.ics") {
						rows += prop("/cal/b.ics", `<d:getetag>"b"</d:getetag><c:calendar-data>two</c:calendar-data>`)
					}
					serveXML(w, multi(rows))
					return
				}
				calls++
				if r.URL.Query().Get("page") == "2" {
					if scenario == "later-page-error" {
						w.WriteHeader(503)
						return
					}
					serveXML(w, multi(prop("/cal/b.ics", `<d:getetag>"b"</d:getetag>`)))
					return
				}
				w.Header().Add("Link", `<?page=0>; rel="previous"`)
				w.Header().Add("Link", `<?page=2>; rel="next"`)
				serveXML(w, multi(prop("/cal/a.ics", `<d:getetag>"a"</d:getetag>`)))
			})
			col := calendar.Collection{ProviderID: s.URL + "/cal/"}
			previous := ""
			if scenario == "incremental" {
				cp, _ := decodeCheckpoint("", mustURL(t, col.ProviderID))
				cp.Mode = "etag"
				previous, _ = encodeCheckpoint(cp)
				c.inventories[col.ProviderID] = inventory{checkpoint: previous, etags: map[string]string{s.URL + "/cal/a.ics": `"a"`, s.URL + "/cal/b.ics": `"b"`}}
			}
			batch, err := c.Fetch(context.Background(), col, previous)
			if scenario == "later-page-error" {
				if err == nil || batch.Complete || batch.Reset || batch.Checkpoint != "" || len(batch.Resources) != 0 {
					t.Fatalf("partial enumeration escaped %+v %v", batch, err)
				}
				return
			}
			if err != nil || !batch.Complete || calls != 2 {
				t.Fatalf("%+v %v pages=%d", batch, err, calls)
			}
			if scenario == "initial" {
				if !batch.Reset || len(batch.Resources) != 2 {
					t.Fatalf("partial reset %+v", batch)
				}
			} else if batch.Reset || len(batch.Resources) != 0 {
				t.Fatalf("false tombstone/reset %+v", batch)
			}
		})
	}
}

func TestRepeatedLinkHeadersCannotOmitDiscoveredCollections(t *testing.T) {
	c, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/caldav":
			serveXML(w, multi(prop(r.URL.Path, `<c:calendar-home-set><d:href>/home/</d:href></c:calendar-home-set>`)))
		case "/home/":
			w.Header().Add("Link", `</previous>; rel="previous"`)
			w.Header().Add("Link", `</next>; rel="next"`)
			serveXML(w, multi(prop("/home/a/", `<d:resourcetype><c:calendar/></d:resourcetype>`)))
		case "/next":
			serveXML(w, multi(prop("/home/b/", `<d:resourcetype><c:calendar/></d:resourcetype>`)))
		default:
			w.WriteHeader(404)
		}
	})
	cols, err := c.Collections(context.Background())
	if err != nil || len(cols) != 2 {
		t.Fatalf("omitted collection %+v %v", cols, err)
	}
}

func TestDiscoveryRequiresSuccessfulResourceTypeButAllowsMissingOptionalProperties(t *testing.T) {
	for _, required := range []bool{true, false} {
		t.Run(fmt.Sprint(required), func(t *testing.T) {
			c, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/.well-known/caldav" {
					serveXML(w, multi(prop(r.URL.Path, `<c:calendar-home-set><d:href>/home/</d:href></c:calendar-home-set>`)))
					return
				}
				success := `<d:resourcetype><c:calendar/></d:resourcetype>`
				failed := `<d:displayname/>`
				if required {
					success = `<d:displayname>Hidden calendar</d:displayname>`
					failed = `<d:resourcetype/>`
				}
				serveXML(w, multi(`<d:response><d:href>/home/cal/</d:href><d:propstat><d:prop>`+success+`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat><d:propstat><d:prop>`+failed+`</d:prop><d:status>HTTP/1.1 404 Not Found</d:status></d:propstat></d:response>`))
			})
			cols, err := c.Collections(context.Background())
			if required {
				if err == nil || cols != nil {
					t.Fatalf("silently dropped failed resourcetype %+v %v", cols, err)
				}
			} else if err != nil || len(cols) != 1 {
				t.Fatalf("optional property blocked discovery %+v %v", cols, err)
			}
		})
	}
}

func TestRedirectedSyncAndMultigetResolveFinalReportURL(t *testing.T) {
	for _, kind := range []string{"sync", "multiget"} {
		for _, outside := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/outside=%v", kind, outside), func(t *testing.T) {
				c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					isSync := strings.Contains(string(body), "sync-collection")
					isGet := strings.Contains(string(body), "calendar-multiget")
					if r.URL.Path == "/cal/" && ((kind == "sync" && isSync) || (kind == "multiget" && isGet)) {
						w.Header().Set("Location", "/cal/reports/result")
						w.WriteHeader(307)
						return
					}
					href := "/cal/a.ics"
					if r.URL.Path == "/cal/reports/result" {
						href = "../a.ics"
						if outside {
							href = "../../outside.ics"
						}
					}
					p := `<d:getetag>"a"</d:getetag>`
					if isGet {
						p += `<c:calendar-data>full recurrence</c:calendar-data>`
					}
					rows := prop(href, p)
					if isSync {
						rows += `<d:sync-token>complete</d:sync-token>`
					}
					serveXML(w, multi(rows))
				})
				batch, err := c.Fetch(context.Background(), calendar.Collection{ProviderID: s.URL + "/cal/", SyncCollection: kind == "sync"}, "")
				if outside {
					if err == nil || batch.Complete || batch.Reset || len(batch.Resources) != 0 || batch.Checkpoint != "" {
						t.Fatalf("escaped collection boundary %+v %v", batch, err)
					}
				} else if err != nil || !batch.Complete || len(batch.Resources) != 1 || batch.Resources[0].ProviderID != s.URL+"/cal/a.ics" {
					t.Fatalf("wrong report-relative href %+v %v", batch, err)
				}
			})
		}
	}
}

// Administrator trust roots never bypass the checked dialer or hostname
// verification; without them a private CA is rejected.
func TestHTTPClientWithTLSRootsKeepsAddressPolicyAndVerification(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	t.Cleanup(s.Close)
	u, _ := url.Parse(s.URL)
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	loopback := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	get := func(c *http.Client) error {
		resp, err := c.Get(s.URL)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	trusted, err := NewHTTPClientWithTLS(u, loopback, roots)
	if err != nil {
		t.Fatal(err)
	}
	if err := get(trusted); err != nil {
		t.Fatalf("supplied root rejected: %v", err)
	}
	untrusted, _ := NewHTTPClient(u, loopback)
	if err := get(untrusted); err == nil {
		t.Fatal("private CA accepted without an administrator root")
	}
	denied, _ := NewHTTPClientWithTLS(u, nil, roots)
	if err := get(denied); err == nil || !strings.Contains(err.Error(), "caldav_address_denied") {
		t.Fatalf("trust roots bypassed the address policy: %v", err)
	}
}

// CAL-4: text split into many CharData tokens (comments between them) parses in linear time. The quadratic
// concatenation took about 27 s for this 800 KB body.
func TestXMLTextSplitByCommentsIsLinear(t *testing.T) {
	body := `<d:multistatus xmlns:d="DAV:"><d:response><d:href>` + strings.Repeat("a<!---->", 100000) + `</d:href></d:response></d:multistatus>`
	began := time.Now()
	root, err := parseXML(context.Background(), []byte(body))
	took := time.Since(began)
	if err != nil {
		t.Fatal(err)
	}
	if got := root.child(davNS, "response").value(davNS, "href"); len(got) != 100000 {
		t.Fatalf("href length %d", len(got))
	}
	if took > 3*time.Second {
		t.Fatalf("parse took %v", took)
	}
}

func TestXMLTextPerElementCap(t *testing.T) {
	body := `<d:multistatus xmlns:d="DAV:"><d:sync-token>` + strings.Repeat("a", maxXMLText+1) + `</d:sync-token></d:multistatus>`
	if _, err := parseXML(context.Background(), []byte(body)); err == nil || err.Error() != "caldav_xml_text_limit" {
		t.Fatalf("err = %v", err)
	}
	// Exactly the cap is accepted.
	body = `<d:multistatus xmlns:d="DAV:"><d:sync-token>` + strings.Repeat("a", maxXMLText) + `</d:sync-token></d:multistatus>`
	if _, err := parseXML(context.Background(), []byte(body)); err != nil {
		t.Fatal(err)
	}
}

func TestXMLParseStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body := `<d:multistatus xmlns:d="DAV:"><d:href>` + strings.Repeat("a<!---->", 3*xmlContextEvery) + `</d:href></d:multistatus>`
	if _, err := parseXML(ctx, []byte(body)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

// CAL-6: a multiget whose reply passes the 8 MiB bound is halved down to one resource; a resource too large on its
// own comes back with its listed ETag and no data (projection skips it as an issue), so the collection completes
// instead of failing at the same batch on every refresh.
func TestOversizedMultigetHalvesThenSkipsTheResource(t *testing.T) {
	hrefPattern := regexp.MustCompile(`<d:href>([^<]*)</d:href>`)
	name := func(i int) string { return fmt.Sprintf("/cal/r%02d.ics", i) }
	const count, big = 40, 7
	multigets := 0
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "calendar-query") {
			var rows strings.Builder
			for i := 0; i < count; i++ {
				rows.WriteString(prop(name(i), fmt.Sprintf(`<d:getetag>"e%d"</d:getetag>`, i)))
			}
			serveXML(w, multi(rows.String()))
			return
		}
		multigets++
		var rows strings.Builder
		for _, m := range hrefPattern.FindAllStringSubmatch(string(body), -1) {
			u, _ := url.Parse(m[1])
			var i int
			fmt.Sscanf(u.Path, "/cal/r%02d.ics", &i)
			size := 300 << 10
			if i == big {
				size = 9 << 20
			}
			rows.WriteString(prop(u.Path, fmt.Sprintf(`<d:getetag>"e%d"</d:getetag><c:calendar-data>`, i)+strings.Repeat("x", size)+`</c:calendar-data>`))
		}
		serveXML(w, multi(rows.String()))
	})
	col := calendar.Collection{ProviderID: s.URL + "/cal/"}
	batch, err := c.Fetch(context.Background(), col, "")
	if err != nil || !batch.Complete || len(batch.Resources) != count {
		t.Fatalf("complete=%v resources=%d err=%v", batch.Complete, len(batch.Resources), err)
	}
	for _, r := range batch.Resources {
		oversized := strings.HasSuffix(r.ProviderID, name(big))
		if oversized && (len(r.Data) != 0 || r.Revision != fmt.Sprintf(`"e%d"`, big)) {
			t.Fatalf("oversized resource %+v", r.Revision)
		}
		if !oversized && len(r.Data) != 300<<10 {
			t.Fatalf("%s has %d bytes", r.ProviderID, len(r.Data))
		}
	}
	if multigets > 16 {
		t.Fatalf("%d multigets", multigets)
	}
	// Unchanged ETags: nothing is fetched again, the oversized resource included.
	multigets = 0
	again, err := c.Fetch(context.Background(), col, batch.Checkpoint)
	if err != nil || !again.Complete || len(again.Resources) != 0 || multigets != 0 {
		t.Fatalf("resources=%d multigets=%d err=%v", len(again.Resources), multigets, err)
	}
}

// CAL-5: a calendar home on another origin is refused with that origin named, unless approved; approved, discovery
// and sync go there (the right host) with the same Basic credentials, which never reach an unapproved origin.
func TestCrossOriginHomeNeedsApprovalAndThenWorks(t *testing.T) {
	var hosts []string
	var auth []string
	var port string
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		hosts = append(hosts, r.Host+" "+r.URL.Path)
		auth = append(auth, r.Header.Get("Authorization"))
		switch {
		case r.URL.Path == "/dav/" && strings.HasPrefix(r.Host, "127.0.0.1"):
			serveXML(w, multi(prop("/dav/", `<d:current-user-principal><d:href>/principals/me/</d:href></d:current-user-principal>`)))
		case r.URL.Path == "/principals/me/" && strings.HasPrefix(r.Host, "127.0.0.1"):
			serveXML(w, multi(prop("/principals/me/", `<c:calendar-home-set><d:href>https://example.com:`+port+`/home/</d:href></c:calendar-home-set>`)))
		case r.URL.Path == "/home/" && strings.HasPrefix(r.Host, "example.com"):
			serveXML(w, multi(prop("/home/", `<d:resourcetype><d:collection/></d:resourcetype>`)+prop("/home/work/", `<d:resourcetype><d:collection/><c:calendar/></d:resourcetype><d:displayname>Work</d:displayname>`)))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(s.Close)
	u, _ := url.Parse(s.URL + "/dav/")
	port = u.Port()
	home := "https://example.com:" + port
	open := func(approved []string) *Client {
		hc, err := NewHTTPClient(u, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")})
		if err != nil {
			t.Fatal(err)
		}
		tr := hc.Transport.(*originTransport).transport
		tr.TLSClientConfig = s.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		tr.DialContext = checkedDialer{policy: PublicAddressPolicy([]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}), lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}}.DialContext
		t.Cleanup(tr.CloseIdleConnections)
		c, err := NewClientWithOrigins(u, "alice", "secret", hc, approved)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	_, err := open(nil).Collections(context.Background())
	if err == nil || err.Error() != "caldav_origin_denied" || ForeignOrigin(err) != home {
		t.Fatalf("err = %v, origin %q, want %q", err, ForeignOrigin(err), home)
	}
	for _, h := range hosts {
		if strings.HasPrefix(h, "example.com") {
			t.Fatalf("an unapproved origin was asked: %v", hosts)
		}
	}
	hosts, auth = nil, nil
	cols, err := open([]string{home}).Collections(context.Background())
	if err != nil || len(cols) != 1 || cols[0].ProviderID != home+"/home/work/" {
		t.Fatalf("cols = %+v, err = %v", cols, err)
	}
	if hosts[len(hosts)-1] != "example.com:"+port+" /home/" {
		t.Fatalf("hosts = %v", hosts)
	}
	for _, a := range auth {
		if !strings.HasPrefix(a, "Basic ") {
			t.Fatalf("missing credentials: %v", auth)
		}
	}
	// A redirect to a third origin is still refused, naming it.
	c := open([]string{home})
	if _, err := c.resolve(c.endpoint, "https://other.example.test/x/"); ForeignOrigin(err) != "https://other.example.test" {
		t.Fatalf("third origin: %v", err)
	}
}

func TestApprovedOriginSpellingAndICloudPartitions(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://p12-caldav.icloud.com":      true,
		"https://dav.example.test:8443":      true,
		"https://dav.example.test/":          true,
		"https://dav.example.test:443":       false, // Origin drops :443
		"https://DAV.example.test":           false, // lowercase only
		"http://dav.example.test":            false,
		"https://u:p@dav.example.test":       false,
		"https://dav.example.test/calendars": false,
		"https://dav.example.test?x=1":       false,
		"":                                   false,
	} {
		if _, err := ParseApprovedOrigin(raw); (err == nil) != ok {
			t.Errorf("ParseApprovedOrigin(%q) err = %v, want ok %v", raw, err, ok)
		}
	}
	if ValidApprovedOrigins(make([]string, MaxApprovedOrigins+1)) == nil {
		t.Fatal("over the bound accepted")
	}
	icloud, _ := url.Parse("https://caldav.icloud.com/")
	c, err := NewClient(icloud, "a", "b", &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	for raw, ok := range map[string]bool{
		"https://p07-caldav.icloud.com/123/calendars/": true,
		"https://p123-caldav.icloud.com/x/":            true,
		"https://p1234-caldav.icloud.com/x/":           false,
		"https://p07-caldav.icloud.com:8443/x/":        false,
		"https://evil-caldav.icloud.com/x/":            false,
		"https://p07-caldav.icloud.com.evil.test/x/":   false,
		"http://p07-caldav.icloud.com/x/":              false,
	} {
		u, _ := url.Parse(raw)
		if got := c.allows(u); got != ok {
			t.Errorf("allows(%s) = %v, want %v", raw, got, ok)
		}
	}
	// The partitions are implied only by the iCloud endpoint.
	other, _ := url.Parse("https://dav.example.test/")
	c, _ = NewClient(other, "a", "b", &http.Client{})
	if u, _ := url.Parse("https://p07-caldav.icloud.com/x/"); c.allows(u) {
		t.Fatal("an iCloud partition was allowed for another endpoint")
	}
}
