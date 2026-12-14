package google

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/internal/transcripttest"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Google Calendar provider transcripts (P7-v4):
// Protocol/provider-fixtures/fixtures/google-calendar-transcripts-v1.json. Each case
// builds one Client from a synthetic credential and runs operations on it (or runs
// Exchange or Revoke) against a transport that serves the recorded exchanges in order
// and requires each request to be the recorded one. Recorded from the fakes in
// transcript_scenarios_test.go with PLAINPOST_VECTOR_CAPTURE=1.

const (
	transcriptFamily  = "provider-fixtures"
	googleTranscripts = "google-calendar-transcripts-v1.json"
	gtClientID        = "synthetic-client-id"
	gtClientSecret    = "synthetic-client-secret"
	gtRedirectURI     = "http://127.0.0.1:53682/oauth/calendar/google"
)

var gtRequestHeaders = []string{"Authorization", "Content-Type", "If-Match"}

// gtSecrets are the synthetic live values and their placeholders. A fixture holds only
// the placeholders.
var gtSecrets = map[string]string{
	"synthetic-access-1":  "{{access-token-1}}",
	"synthetic-access-2":  "{{access-token-2}}",
	"synthetic-access-3":  "{{access-token-3}}",
	"synthetic-refresh-1": "{{refresh-token-1}}",
	"synthetic-refresh-2": "{{refresh-token-2}}",
	gtClientSecret:        "{{client-secret}}",
	gtClientID:            "{{client-id}}",
	"synthetic-auth-code": "{{authorization-code}}",
	gtVerifier:            "{{code-verifier}}",
}

const gtVerifier = "synthetic-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"

type gtInput struct {
	Credential *gtCredential             `json:"credential,omitempty"`
	Persist    string                    `json:"persist,omitempty"`
	Steps      []gtStep                  `json:"steps"`
	Exchanges  []transcripttest.Exchange `json:"exchanges"`
}

// gtCredential is the stored grant the client starts with.
type gtCredential struct {
	AccessToken  string   `json:"accessToken"`
	RefreshToken string   `json:"refreshToken,omitempty"`
	Expired      bool     `json:"expired,omitempty"`
	Scopes       []string `json:"scopes"`
}

type gtStep struct {
	Op                string        `json:"op"`
	Collection        *gtCollection `json:"collection,omitempty"`
	Checkpoint        *gtCheckpoint `json:"checkpoint,omitempty"`
	ID                string        `json:"id,omitempty"`
	Resource          *gtResource   `json:"resource,omitempty"`
	Prepared          *gtResource   `json:"prepared,omitempty"`
	Expected          string        `json:"expected,omitempty"`
	Attendee          string        `json:"attendee,omitempty"`
	Participation     string        `json:"participation,omitempty"`
	Code              string        `json:"code,omitempty"`
	RefuseGmailScopes bool          `json:"refuseGmailScopes,omitempty"`
	Token             string        `json:"token,omitempty"`
}

type gtCollection struct {
	ID         string `json:"id"`
	Connection string `json:"connection"`
	ProviderID string `json:"providerID"`
}

type gtCheckpoint struct {
	From  string `json:"from"`
	Token string `json:"token,omitempty"`
}

type gtResource struct {
	ProviderID string `json:"providerID"`
	Revision   string `json:"revision,omitempty"`
	Data       string `json:"data"`
}

type gtExpect struct {
	Steps     []gtOutcome   `json:"steps"`
	Persisted []gtPersisted `json:"persisted,omitzero"`
}

type gtPersisted struct {
	AccessToken  string   `json:"accessToken"`
	RefreshToken string   `json:"refreshToken"`
	Scopes       []string `json:"scopes"`
}

type gtOutcome struct {
	OK          bool                         `json:"ok,omitempty"`
	Collections []gtCollectionOut            `json:"collections,omitzero"`
	Batch       *gtBatch                     `json:"batch,omitempty"`
	Resource    *gtResourceOut               `json:"resource,omitempty"`
	Credential  *gtCredentialOut             `json:"credential,omitempty"`
	Error       *transcripttest.ErrorOutcome `json:"error,omitempty"`
}

type gtCollectionOut struct {
	ProviderID     string `json:"providerID"`
	Name           string `json:"name"`
	Color          string `json:"color"`
	Timezone       string `json:"timezone"`
	Writable       bool   `json:"writable"`
	Scheduling     bool   `json:"scheduling"`
	SyncCollection bool   `json:"syncCollection"`
	Unreadable     bool   `json:"unreadable"`
	Meet           bool   `json:"meet"`
}

type gtBatch struct {
	Resources  []gtResourceOut `json:"resources"`
	Complete   bool            `json:"complete"`
	Reset      bool            `json:"reset"`
	Token      string          `json:"token"`
	Generation string          `json:"generation,omitempty"`
}

type gtResourceOut struct {
	ProviderID string `json:"providerID"`
	Revision   string `json:"revision,omitempty"`
	Deleted    bool   `json:"deleted,omitempty"`
	Data       string `json:"data"`
}

type gtCredentialOut struct {
	Email        string   `json:"email"`
	AccessToken  string   `json:"accessToken"`
	RefreshToken string   `json:"refreshToken"`
	Scopes       []string `json:"scopes"`
}

func gtStatus(err error) int {
	var api *APIError
	if errors.As(err, &api) {
		return api.Status
	}
	return 0
}

func gtScrubber() *transcripttest.Scrubber { return transcripttest.NewScrubber(gtSecrets) }

func (r *gtResource) resource(s *transcripttest.Scrubber) calendar.Resource {
	if r == nil {
		return calendar.Resource{}
	}
	return calendar.Resource{ProviderID: r.ProviderID, Revision: r.Revision, Data: []byte(s.Expand(r.Data))}
}

func gtResourceOf(r calendar.Resource) *gtResourceOut {
	return &gtResourceOut{ProviderID: r.ProviderID, Revision: r.Revision, Deleted: r.Deleted, Data: string(r.Data)}
}

// runGoogleTranscript runs one case over transport rt and returns its outcome, scrubbed.
func runGoogleTranscript(t *testing.T, in gtInput, rt http.RoundTripper) gtExpect {
	t.Helper()
	saved := conferencePendingDelay
	conferencePendingDelay = 0
	t.Cleanup(func() { conferencePendingDelay = saved })
	s := gtScrubber()
	h := &http.Client{Transport: rt}
	var out gtExpect
	failures := 0
	if in.Persist == "failOnce" {
		failures = 1
	}
	var c *Client
	if in.Credential != nil {
		expires := time.Now().Add(time.Hour)
		if in.Credential.Expired {
			expires = time.Now().Add(-time.Hour)
		}
		cred := Credential{AccessToken: s.Expand(in.Credential.AccessToken), RefreshToken: s.Expand(in.Credential.RefreshToken), ExpiresAt: expires, Scopes: in.Credential.Scopes, ClientID: gtClientID, RedirectURI: gtRedirectURI}
		var persist func(context.Context, Credential) error
		if in.Persist != "" {
			persist = func(_ context.Context, saved Credential) error {
				if in.Persist == "fail" || failures > 0 {
					failures--
					return errors.New("synthetic_persist_failure")
				}
				out.Persisted = append(out.Persisted, gtPersisted{AccessToken: saved.AccessToken, RefreshToken: saved.RefreshToken, Scopes: append([]string{}, saved.Scopes...)})
				return nil
			}
		}
		c = NewClient(cred, h, persist).WithClientSecret(func() ([]byte, error) { return []byte(gtClientSecret), nil })
	}
	previous := ""
	for i, step := range in.Steps {
		ctx := context.Background()
		var col calendar.Collection
		if step.Collection != nil {
			col = calendar.Collection{ID: calendar.CalendarID(step.Collection.ID), Connection: calendar.ConnectionID(step.Collection.Connection), ProviderID: step.Collection.ProviderID}
		}
		if c == nil && step.Op != "exchange" && step.Op != "revoke" {
			t.Fatalf("step %d: %s needs a credential", i, step.Op)
		}
		var o gtOutcome
		var err error
		switch step.Op {
		case "collections":
			var cols []calendar.Collection
			cols, err = c.Collections(ctx)
			if err == nil {
				o.Collections = []gtCollectionOut{}
				for _, col := range cols {
					o.Collections = append(o.Collections, gtCollectionOut{ProviderID: col.ProviderID, Name: col.Name, Color: col.Color, Timezone: col.Timezone, Writable: col.Writable, Scheduling: col.Scheduling, SyncCollection: col.SyncCollection, Unreadable: col.Unreadable, Meet: col.Meet})
				}
			}
		case "fetch":
			start := ""
			switch step.Checkpoint.From {
			case "none":
			case "previous":
				start = previous
			case "literal":
				start = encodeCheckpoint(checkpoint{Version: 1, Scope: checkpointScope(col), Token: step.Checkpoint.Token, Generation: "literal-generation"})
			default:
				t.Fatalf("step %d: checkpoint from %q", i, step.Checkpoint.From)
			}
			var b calendar.Batch
			b, err = c.Fetch(ctx, col, start)
			if err == nil {
				cp, e := decodeCheckpoint(b.Checkpoint, col)
				if e != nil {
					t.Fatalf("step %d: the batch's checkpoint doesn't decode: %v", i, e)
				}
				batch := &gtBatch{Resources: []gtResourceOut{}, Complete: b.Complete, Reset: b.Reset, Token: cp.Token}
				if start != "" {
					was, _ := decodeCheckpoint(start, col)
					batch.Generation = "kept"
					if was.Generation != cp.Generation {
						batch.Generation = "new"
					}
				}
				for _, r := range b.Resources {
					batch.Resources = append(batch.Resources, *gtResourceOf(r))
				}
				o.Batch = batch
				previous = b.Checkpoint
			}
		case "get":
			var r calendar.Resource
			r, err = c.Get(ctx, col, step.ID)
			if err == nil {
				o.Resource = gtResourceOf(r)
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
				o.Resource = gtResourceOf(r)
			}
		case "exchange":
			cfg := OAuthConfig{ClientID: gtClientID, ClientSecret: func() ([]byte, error) { return []byte(gtClientSecret), nil }, RefuseGmailScopes: step.RefuseGmailScopes}
			var cred Credential
			cred, err = Exchange(ctx, cfg, Authorization{Code: s.Expand(step.Code), Verifier: gtVerifier, ClientID: gtClientID, RedirectURI: gtRedirectURI}, h)
			if err == nil {
				o.Credential = &gtCredentialOut{Email: cred.Email, AccessToken: cred.AccessToken, RefreshToken: cred.RefreshToken, Scopes: cred.Scopes}
			}
		case "revoke":
			err = Revoke(ctx, h, []byte(s.Expand(step.Token)))
		default:
			t.Fatalf("step %d: unknown op %q", i, step.Op)
		}
		o.Error = transcripttest.DescribeError(err, gtStatus)
		if err == nil && o.Collections == nil && o.Batch == nil && o.Resource == nil && o.Credential == nil {
			o.OK = true
		}
		out.Steps = append(out.Steps, o)
	}
	var scrubbed gtExpect
	if err := json.Unmarshal([]byte(s.Scrub(transcripttest.MustJSON(t, out))), &scrubbed); err != nil {
		t.Fatal(err)
	}
	return scrubbed
}

func TestVectorGoogleCalendarTranscripts(t *testing.T) {
	result := contracttest.Run(t, transcriptFamily, googleTranscripts, func(t *testing.T, tc contracttest.Case) {
		var in gtInput
		tc.DecodeInput(t, &in)
		replay := transcripttest.NewReplayer(t, gtScrubber(), gtRequestHeaders, in.Exchanges)
		got := runGoogleTranscript(t, in, replay.Transport())
		replay.Finish()
		if g, w := transcripttest.Canonical(t, []byte(transcripttest.MustJSON(t, got))), transcripttest.Canonical(t, tc.Expect); g != w {
			t.Errorf("outcome differs\n got: %s\nwant: %s", g, w)
		}
	})
	if result.Ran < 20 {
		t.Fatalf("ran %d Google transcripts; the family has at least 20", result.Ran)
	}
}

// TestVectorGoogleCalendarTranscriptsHoldNoSecrets keeps every synthetic credential out of the fixture.
func TestVectorGoogleCalendarTranscriptsHoldNoSecrets(t *testing.T) {
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, transcriptFamily, "fixtures", googleTranscripts))
	if err != nil {
		t.Fatal(err)
	}
	if leaks := gtScrubber().Leaks(string(raw)); len(leaks) > 0 {
		t.Errorf("fixture holds the live values of %v", leaks)
	}
	if strings.Contains(string(raw), "synthetic-") {
		t.Error("fixture holds an unscrubbed synthetic value")
	}
}

// TestCaptureGoogleCalendarTranscripts rewrites the fixture from the fakes. It runs only
// with PLAINPOST_VECTOR_CAPTURE=1.
func TestCaptureGoogleCalendarTranscripts(t *testing.T) {
	if os.Getenv("PLAINPOST_VECTOR_CAPTURE") != "1" {
		t.Skip("set PLAINPOST_VECTOR_CAPTURE=1 to rewrite the fixture")
	}
	doc := transcripttest.Document{Kind: transcriptFamily + ".vectors", SchemaVersion: 1, Source: "go", Description: "Google Calendar provider transcripts (P7-v4): each case builds one core/calendar/google Client from a synthetic grant (or runs Exchange or Revoke) and runs operations against a transport serving the recorded HTTP exchanges in order; every request must be the recorded one. Recorded from the fakes in core/calendar/google/transcript_scenarios_test.go (PLAINPOST_VECTOR_CAPTURE=1); tokens, the client secret, the authorization code and the PKCE verifier are {{placeholders}}. Reader: TestVectorGoogleCalendarTranscripts (core/calendar/google). Go only."}
	seen := map[string]bool{}
	for _, sc := range googleScenarios() {
		if seen[sc.id] {
			t.Fatalf("duplicate id %s", sc.id)
		}
		seen[sc.id] = true
		rec := &transcripttest.Recorder{Scrubber: gtScrubber(), RequestHeaders: gtRequestHeaders}
		in := gtInput{Credential: sc.credential, Persist: sc.persist, Steps: sc.steps}
		expect := runGoogleTranscript(t, in, rec.Transport(t, sc.fake))
		in.Exchanges = rec.Exchanges()
		if in.Exchanges == nil {
			in.Exchanges = []transcripttest.Exchange{}
		}
		doc.Cases = append(doc.Cases, transcripttest.Case{ID: sc.id, Doc: sc.doc, Input: in, Expect: expect})
	}
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	transcripttest.Write(t, filepath.Join(dir, transcriptFamily, "fixtures", googleTranscripts), doc, gtScrubber(), "synthetic-")
}

// TestGoogleTranscriptReplayIsStrict: a replay fails when the client sends another
// token, body or target than recorded, or leaves an exchange unused.
func TestGoogleTranscriptReplayIsStrict(t *testing.T) {
	file, err := contracttest.Load(transcriptFamily, googleTranscripts)
	if err != nil {
		t.Fatal(err)
	}
	var in gtInput
	for _, tc := range file.Cases {
		if tc.ID == "google-auth-401-refreshes-once-and-retries" {
			tc.DecodeInput(t, &in)
		}
	}
	if len(in.Exchanges) != 3 {
		t.Fatalf("case not found or changed: %d exchanges", len(in.Exchanges))
	}
	for name, mutate := range map[string]func(x []transcripttest.Exchange) []transcripttest.Exchange{
		"retried-token": func(x []transcripttest.Exchange) []transcripttest.Exchange {
			x[2].Request.Headers["Authorization"] = "Bearer {{access-token-1}}"
			return x
		},
		"refresh-body": func(x []transcripttest.Exchange) []transcripttest.Exchange {
			x[1].Request.Body = strings.Replace(x[1].Request.Body, "{{refresh-token-1}}", "{{refresh-token-2}}", 1)
			return x
		},
		"target": func(x []transcripttest.Exchange) []transcripttest.Exchange { x[0].Request.Target += "&x=1"; return x },
		"unused": func(x []transcripttest.Exchange) []transcripttest.Exchange { return append(x, x[2]) },
	} {
		t.Run(name, func(t *testing.T) {
			raw, _ := json.Marshal(in.Exchanges)
			var exchanges []transcripttest.Exchange
			json.Unmarshal(raw, &exchanges)
			probe := &transcripttest.Probe{TB: t}
			replay := transcripttest.NewReplayer(probe, gtScrubber(), gtRequestHeaders, mutate(exchanges))
			runGoogleTranscript(t, in, replay.Transport())
			replay.Finish()
			if !probe.Failed() {
				t.Fatal("the replay accepted a request that differs from the transcript")
			}
		})
	}
}
