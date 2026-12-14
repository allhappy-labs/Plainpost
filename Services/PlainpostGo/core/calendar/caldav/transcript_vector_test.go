package caldav

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/internal/transcripttest"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The CalDAV provider transcripts (P7-v4): Protocol/provider-fixtures/fixtures/caldav-transcripts-v1.json.
// Each case is a sequence of client operations on one Client and the HTTP exchanges they
// cause, recorded from the fakes in transcript_scenarios_test.go with
// PLAINPOST_VECTOR_CAPTURE=1 and replayed here by a TLS server that serves the
// exchanges in order and requires each request to be the recorded one.

const (
	transcriptFamily  = "provider-fixtures"
	caldavTranscripts = "caldav-transcripts-v1.json"
	txUser            = "synthetic-caldav-user"
	txPassword        = "synthetic-caldav-password"
)

var txRequestHeaders = []string{"Authorization", "Depth", "Content-Type", "If-Match", "If-None-Match", "If-Schedule-Tag-Match"}

type txInput struct {
	Endpoint string `json:"endpoint"`
	// ApprovedOrigins are the client's approved redirect origins ({{home-origin}}: a second
	// host on the replay server, CAL-5).
	ApprovedOrigins []string                  `json:"approvedOrigins,omitempty"`
	Steps           []txStep                  `json:"steps"`
	Exchanges       []transcripttest.Exchange `json:"exchanges"`
}

type txStep struct {
	Op            string        `json:"op"`
	Collection    *txCollection `json:"collection,omitempty"`
	Checkpoint    *txCheckpoint `json:"checkpoint,omitempty"`
	Href          string        `json:"href,omitempty"`
	Resource      *txResource   `json:"resource,omitempty"`
	Prepared      *txResource   `json:"prepared,omitempty"`
	Expected      string        `json:"expected,omitempty"`
	Attendee      string        `json:"attendee,omitempty"`
	Participation string        `json:"participation,omitempty"`
	FenceRefuses  bool          `json:"fenceRefuses,omitempty"`
}

type txCollection struct {
	ID             string `json:"id"`
	Connection     string `json:"connection"`
	ProviderID     string `json:"providerID"`
	Writable       bool   `json:"writable"`
	Scheduling     bool   `json:"scheduling"`
	SyncCollection bool   `json:"syncCollection"`
}

// txCheckpoint is the checkpoint a fetch starts from: none, the previous fetch's in
// this case, or a literal mode and token (encoded for the replay server's origin).
type txCheckpoint struct {
	From  string `json:"from"`
	Mode  string `json:"mode,omitempty"`
	Token string `json:"token,omitempty"`
}

type txResource struct {
	ProviderID  string `json:"providerID"`
	Revision    string `json:"revision,omitempty"`
	ScheduleTag string `json:"scheduleTag,omitempty"`
	Data        string `json:"data,omitempty"`
}

type txExpect struct {
	Steps []txOutcome `json:"steps"`
}

type txOutcome struct {
	OK          bool                         `json:"ok,omitempty"`
	Collections []txCollectionOut            `json:"collections,omitzero"`
	Batch       *txBatch                     `json:"batch,omitempty"`
	Resource    *txResourceOut               `json:"resource,omitempty"`
	Error       *transcripttest.ErrorOutcome `json:"error,omitempty"`
}

type txCollectionOut struct {
	ProviderID     string `json:"providerID"`
	Name           string `json:"name"`
	Color          string `json:"color"`
	Timezone       string `json:"timezone"`
	Writable       bool   `json:"writable"`
	Scheduling     bool   `json:"scheduling"`
	SyncCollection bool   `json:"syncCollection"`
	Unreadable     bool   `json:"unreadable"`
}

type txBatch struct {
	Resources  []txResourceOut `json:"resources"`
	Complete   bool            `json:"complete"`
	Reset      bool            `json:"reset"`
	Mode       string          `json:"mode"`
	Token      string          `json:"token,omitempty"`
	Generation string          `json:"generation,omitempty"`
}

type txResourceOut struct {
	ProviderID  string `json:"providerID"`
	Revision    string `json:"revision,omitempty"`
	ScheduleTag string `json:"scheduleTag,omitempty"`
	Deleted     bool   `json:"deleted,omitempty"`
	Data        string `json:"data,omitempty"`
}

func txStatus(err error) int {
	var b *BackoffError
	if errors.As(err, &b) {
		return b.Status
	}
	var s *statusError
	if errors.As(err, &s) {
		return s.code
	}
	return 0
}

// txServer starts a TLS server around h and a Client for it with the synthetic
// credentials; the scrubber maps the server's origin and those credentials.
//
// The server also answers as {{home-origin}}, https://example.com on its port (the name its
// certificate carries, resolved to it): a second origin for the cross-host cases.
func txServer(t *testing.T, endpoint string, h http.Handler, approved ...string) (*Client, *transcripttest.Scrubber) {
	t.Helper()
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	u, err := url.Parse(s.URL + endpoint)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := NewHTTPClient(u, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")})
	if err != nil {
		t.Fatal(err)
	}
	tr := hc.Transport.(*originTransport).transport
	tr.TLSClientConfig = s.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tr.DialContext = checkedDialer{policy: PublicAddressPolicy([]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}), lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
		if host == "example.com" {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}}.DialContext
	t.Cleanup(tr.CloseIdleConnections)
	home := "https://example.com:" + u.Port()
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(txUser+":"+txPassword))
	scrubber := transcripttest.NewScrubber(map[string]string{s.URL: "{{origin}}", home: "{{home-origin}}", basic: "Basic {{basic-credentials}}", txUser: "{{username}}", txPassword: "{{password}}"})
	for i := range approved {
		approved[i] = scrubber.Expand(approved[i])
	}
	c, err := NewClientWithOrigins(u, txUser, txPassword, hc, approved)
	if err != nil {
		t.Fatal(err)
	}
	return c, scrubber
}

func (r *txResource) resource(s *transcripttest.Scrubber) calendar.Resource {
	if r == nil {
		return calendar.Resource{}
	}
	return calendar.Resource{ProviderID: s.Expand(r.ProviderID), Revision: r.Revision, ScheduleTag: r.ScheduleTag, Data: []byte(r.Data)}
}

func resourceOut(r calendar.Resource) *txResourceOut {
	return &txResourceOut{ProviderID: r.ProviderID, Revision: r.Revision, ScheduleTag: r.ScheduleTag, Deleted: r.Deleted, Data: string(r.Data)}
}

// runTranscript runs the steps on c and returns the outcomes, scrubbed.
func runTranscript(t *testing.T, c *Client, s *transcripttest.Scrubber, steps []txStep) txExpect {
	t.Helper()
	var out txExpect
	previous := ""
	for i, step := range steps {
		ctx := context.Background()
		if step.FenceRefuses {
			ctx = calendar.WithDispatchFence(ctx, func(context.Context) error { return errors.New("dispatch_fence_refused") })
		}
		var col calendar.Collection
		if step.Collection != nil {
			col = calendar.Collection{ID: calendar.CalendarID(step.Collection.ID), Connection: calendar.ConnectionID(step.Collection.Connection), ProviderID: s.Expand(step.Collection.ProviderID), Writable: step.Collection.Writable, Scheduling: step.Collection.Scheduling, SyncCollection: step.Collection.SyncCollection}
		}
		var o txOutcome
		var err error
		switch step.Op {
		case "collections":
			var cols []calendar.Collection
			cols, err = c.Collections(ctx)
			if err == nil {
				o.Collections = []txCollectionOut{}
				for _, col := range cols {
					o.Collections = append(o.Collections, txCollectionOut{ProviderID: col.ProviderID, Name: col.Name, Color: col.Color, Timezone: col.Timezone, Writable: col.Writable, Scheduling: col.Scheduling, SyncCollection: col.SyncCollection, Unreadable: col.Unreadable})
				}
			}
		case "fetch":
			start := ""
			switch step.Checkpoint.From {
			case "none":
			case "previous":
				start = previous
			case "literal":
				u, e := c.collectionURL(col)
				if e != nil {
					t.Fatalf("step %d: %v", i, e)
				}
				start, e = encodeCheckpoint(checkpoint{Version: 1, Scope: scope(u), Mode: step.Checkpoint.Mode, Token: step.Checkpoint.Token, Generation: "literal-generation"})
				if e != nil {
					t.Fatal(e)
				}
			default:
				t.Fatalf("step %d: checkpoint from %q", i, step.Checkpoint.From)
			}
			var b calendar.Batch
			b, err = c.Fetch(ctx, col, start)
			if err == nil {
				u, _ := c.collectionURL(col)
				cp, e := decodeCheckpoint(b.Checkpoint, u)
				if e != nil {
					t.Fatalf("step %d: the batch's checkpoint doesn't decode: %v", i, e)
				}
				batch := &txBatch{Resources: []txResourceOut{}, Complete: b.Complete, Reset: b.Reset, Mode: cp.Mode, Token: cp.Token}
				if start != "" {
					was, _ := decodeCheckpoint(start, u)
					batch.Generation = "kept"
					if was.Generation != cp.Generation {
						batch.Generation = "new"
					}
				}
				for _, r := range b.Resources {
					batch.Resources = append(batch.Resources, *resourceOut(r))
				}
				o.Batch = batch
				previous = b.Checkpoint
			}
		case "get":
			var r calendar.Resource
			r, err = c.Get(ctx, col, s.Expand(step.Href))
			if err == nil {
				o.Resource = resourceOut(r)
			}
		case "put", "create", "respond", "respondPrepared":
			var r calendar.Resource
			switch step.Op {
			case "put":
				r, err = c.Put(ctx, col, step.Resource.resource(s), step.Expected)
			case "create":
				r, err = c.Create(ctx, col, step.Resource.resource(s))
			case "respond":
				r, err = c.Respond(ctx, col, step.Resource.resource(s), step.Attendee, calendar.Participation(step.Participation))
			default:
				r, err = c.RespondPrepared(ctx, col, step.Resource.resource(s), step.Prepared.resource(s), step.Attendee, calendar.Participation(step.Participation))
			}
			if r.ProviderID != "" {
				o.Resource = resourceOut(r)
			}
		default:
			t.Fatalf("step %d: unknown op %q", i, step.Op)
		}
		o.Error = transcripttest.DescribeError(err, txStatus)
		if err == nil && o.Collections == nil && o.Batch == nil && o.Resource == nil {
			o.OK = true
		}
		out.Steps = append(out.Steps, o)
	}
	var scrubbed txExpect
	if err := json.Unmarshal([]byte(s.Scrub(transcripttest.MustJSON(t, out))), &scrubbed); err != nil {
		t.Fatal(err)
	}
	return scrubbed
}

func TestVectorCalDAVTranscripts(t *testing.T) {
	result := contracttest.Run(t, transcriptFamily, caldavTranscripts, func(t *testing.T, tc contracttest.Case) {
		var in txInput
		tc.DecodeInput(t, &in)
		var replay *transcripttest.Replayer
		c, s := txServer(t, in.Endpoint, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { replay.Handler()(w, r) }), append([]string(nil), in.ApprovedOrigins...)...)
		replay = transcripttest.NewReplayer(t, s, txRequestHeaders, in.Exchanges)
		got := runTranscript(t, c, s, in.Steps)
		replay.Finish()
		if g, w := transcripttest.Canonical(t, []byte(transcripttest.MustJSON(t, got))), transcripttest.Canonical(t, tc.Expect); g != w {
			t.Errorf("outcome differs\n got: %s\nwant: %s", g, w)
		}
	})
	if result.Ran < 30 {
		t.Fatalf("ran %d CalDAV transcripts; the family has at least 30", result.Ran)
	}
}

// TestVectorCalDAVTranscriptsHoldNoSecrets keeps credentials and the test host out of the fixture.
func TestVectorCalDAVTranscriptsHoldNoSecrets(t *testing.T) {
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, transcriptFamily, "fixtures", caldavTranscripts))
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{txUser, txPassword, "127.0.0.1", "localhost", "Bearer ", base64.StdEncoding.EncodeToString([]byte(txUser + ":" + txPassword))} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("fixture holds %q", leak)
		}
	}
}

// TestCaptureCalDAVTranscripts rewrites the fixture from the fakes. It runs only with
// PLAINPOST_VECTOR_CAPTURE=1.
func TestCaptureCalDAVTranscripts(t *testing.T) {
	if os.Getenv("PLAINPOST_VECTOR_CAPTURE") != "1" {
		t.Skip("set PLAINPOST_VECTOR_CAPTURE=1 to rewrite the fixture")
	}
	doc := transcripttest.Document{Kind: transcriptFamily + ".vectors", SchemaVersion: 1, Source: "go", Description: "CalDAV provider transcripts (P7-v4): each case runs operations on one core/calendar/caldav Client against a replay server serving the recorded HTTP exchanges in order; every request must be the recorded one. Recorded from the fakes in core/calendar/caldav/transcript_scenarios_test.go (PLAINPOST_VECTOR_CAPTURE=1); {{origin}} is the replay server, {{basic-credentials}} the synthetic Basic credentials. Reader: TestVectorCalDAVTranscripts (core/calendar/caldav). Go only."}
	seen := map[string]bool{}
	for _, sc := range caldavScenarios() {
		if seen[sc.id] {
			t.Fatalf("duplicate id %s", sc.id)
		}
		seen[sc.id] = true
		rec := &transcripttest.Recorder{RequestHeaders: txRequestHeaders}
		c, s := txServer(t, sc.endpoint, rec.Handler(sc.fake), append([]string(nil), sc.approved...)...)
		rec.Scrubber = s
		expect := runTranscript(t, c, s, sc.steps)
		exchanges := rec.Exchanges()
		if exchanges == nil {
			exchanges = []transcripttest.Exchange{}
		}
		doc.Cases = append(doc.Cases, transcripttest.Case{ID: sc.id, Doc: sc.doc, Input: txInput{Endpoint: sc.endpoint, ApprovedOrigins: sc.approved, Steps: sc.steps, Exchanges: exchanges}, Expect: expect})
	}
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	transcripttest.Write(t, filepath.Join(dir, transcriptFamily, "fixtures", caldavTranscripts), doc, transcripttest.NewScrubber(map[string]string{txUser: "{{username}}", txPassword: "{{password}}"}), "127.0.0.1")
}

// TestCalDAVTranscriptReplayIsStrict: a replay fails when the client's request differs
// from the recorded one (a header, the body, the target), or leaves an exchange unused.
func TestCalDAVTranscriptReplayIsStrict(t *testing.T) {
	file, err := contracttest.Load(transcriptFamily, caldavTranscripts)
	if err != nil {
		t.Fatal(err)
	}
	var in txInput
	for _, tc := range file.Cases {
		if tc.ID == "caldav-put-without-etag-reads-back-once" {
			tc.DecodeInput(t, &in)
		}
	}
	if len(in.Exchanges) != 2 {
		t.Fatalf("case not found or changed: %d exchanges", len(in.Exchanges))
	}
	for name, mutate := range map[string]func(x []transcripttest.Exchange) []transcripttest.Exchange{
		"header": func(x []transcripttest.Exchange) []transcripttest.Exchange {
			x[0].Request.Headers["If-Match"] = `"other"`
			return x
		},
		"body":   func(x []transcripttest.Exchange) []transcripttest.Exchange { x[0].Request.Body += " "; return x },
		"target": func(x []transcripttest.Exchange) []transcripttest.Exchange { x[1].Request.Target += "?x"; return x },
		"unused": func(x []transcripttest.Exchange) []transcripttest.Exchange { return append(x, x[1]) },
		"auth": func(x []transcripttest.Exchange) []transcripttest.Exchange {
			x[0].Request.Headers["Authorization"] = "Basic e30="
			return x
		},
	} {
		t.Run(name, func(t *testing.T) {
			raw, _ := json.Marshal(in.Exchanges)
			var exchanges []transcripttest.Exchange
			json.Unmarshal(raw, &exchanges)
			probe := &transcripttest.Probe{TB: t}
			var replay *transcripttest.Replayer
			c, s := txServer(t, in.Endpoint, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { replay.Handler()(w, r) }), append([]string(nil), in.ApprovedOrigins...)...)
			replay = transcripttest.NewReplayer(probe, s, txRequestHeaders, mutate(exchanges))
			runTranscript(t, c, s, in.Steps)
			replay.Finish()
			if !probe.Failed() {
				t.Fatal("the replay accepted a request that differs from the transcript")
			}
		})
	}
}
