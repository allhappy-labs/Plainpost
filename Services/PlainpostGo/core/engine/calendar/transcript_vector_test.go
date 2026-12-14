package calendar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	corecal "github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/assembly"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/core/calendar/setup"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/internal/transcripttest"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The device's Google Calendar transcripts (P7-g1, revised for SPEC-H 8.1's calendar
// grant): Protocol/provider-fixtures/fixtures/google-calendar-device-transcripts-v1.json.
// Each case registers one Direct Gmail account in an accounts.Engine (its mail signing
// in with an app password or with Google; its Google grants in a synthetic vault),
// opens the account's calendar on GoogleTokenSource, and runs steps: a setup on the
// calendar grant, a new grant's install (the calendar-only consent's code), calendar
// calls on a connection set up before (which may adopt the mail grant once, the
// migration), and the mail sync's sign-in (the engine's WithIMAPCredential with a fake
// IMAP attempt), against a transport serving the recorded exchanges in order. Recorded
// from the fakes in transcript_scenarios_test.go with PLAINPOST_VECTOR_CAPTURE=1.

const (
	gdFamily      = "provider-fixtures"
	gdTranscripts = "google-calendar-device-transcripts-v1.json"
	gdAccount     = "acc_me_example_com"
	gdClientID    = "synthetic-client-id.apps.googleusercontent.com"
)

var gdRequestHeaders = []string{"Authorization", "Content-Type", "If-Match"}

var gdSecrets = map[string]string{
	"synthetic-access-1":      "{{access-token-1}}",
	"synthetic-access-2":      "{{access-token-2}}",
	"synthetic-mail-access-1": "{{mail-access-token-1}}",
	gdMailRefresh:             "{{refresh-token-1}}",
	gdCalRefresh:              "{{calendar-refresh-token-1}}",
	"synthetic-cal-refresh-2": "{{calendar-refresh-token-2}}",
	gdCode:                    "{{authorization-code}}",
	gdVerifier:                "{{code-verifier}}",
	gdClientID:                "{{client-id}}",
	// The calendar key's decided-no-grant value (accounts.noCalendarGrant).
	"plainpost-calendar-grant:none": "{{no-calendar-grant}}",
}

const (
	gdCode     = "synthetic-code-1"
	gdVerifier = "synthetic-verifier-0123456789-0123456789-0123456789"
	gdRedirect = "http://127.0.0.1:53682/oauth/mail/google"
)

func gdScrubber() *transcripttest.Scrubber { return transcripttest.NewScrubber(gdSecrets) }

type gdInput struct {
	// Auth is the mail's sign-in: password (an app password) or oauthGoogle.
	Auth string `json:"auth"`
	// Grants are the Google grants the vault starts with: mail (google-refresh-token) and calendar
	// (google-calendar-refresh-token).
	Grants    []string                  `json:"grants,omitzero"`
	Steps     []gdStep                  `json:"steps"`
	Exchanges []transcripttest.Exchange `json:"exchanges"`
}

// gdStep is one operation: setup (setup.Prepare, ModeExistingGrant, a new setup's token
// source: never the mail grant), install (a calendar-only consent's code: the engine's
// installGoogleGrant), collections and fetch (a connection already set up: its client,
// the primary calendar from no checkpoint; it may adopt the mail grant once), or mail
// (the mail sync's sign-in).
type gdStep struct {
	Op               string `json:"op"`
	MailRefusesFirst bool   `json:"mailRefusesFirst,omitempty"`
}

type gdExpect struct {
	Steps []gdOutcome `json:"steps"`
	// Refreshes counts token requests (refreshes and code exchanges), the mail's and the calendar's.
	Refreshes int `json:"refreshes"`
	// AccountState is the account engine's state after the steps (ok, needsSignIn): the mail's.
	AccountState string `json:"accountState"`
	// RefreshToken is the mail's stored Google refresh token after the steps ("" for none).
	RefreshToken string `json:"refreshToken"`
	// CalendarGrant is the calendar grant's stored refresh token after the steps ("" for none).
	CalendarGrant string `json:"calendarGrant"`
}

type gdOutcome struct {
	OK          bool     `json:"ok,omitempty"`
	Collections []string `json:"collections,omitzero"`
	Address     string   `json:"address,omitempty"`
	// Credential is the connection credential an existing-grant setup stores.
	Credential string   `json:"credential,omitempty"`
	Resources  []string `json:"resources,omitzero"`
	// MailTokens are the access tokens the mail sync signed in with, in order.
	MailTokens []string `json:"mailTokens,omitzero"`
	// Access is GoogleAccessProblem's answer for the step's error.
	Access     string                       `json:"access,omitempty"`
	SetupCode  string                       `json:"setupCode,omitempty"`
	Error      *transcripttest.ErrorOutcome `json:"error,omitempty"`
	Concurrent []gdOutcome                  `json:"concurrent,omitzero"`
}

// gdVault is the synthetic credential vault: the account's refresh token, written by
// compare-and-swap.
type gdVault struct {
	mu       sync.Mutex
	value    map[host.SecretRef][]byte
	revision uint64
}

func (v *gdVault) Get(ctx context.Context, ref host.SecretRef) ([]byte, error) {
	got, _, err := v.GetRevision(ctx, ref)
	return got, err
}
func (v *gdVault) GetRevision(_ context.Context, ref host.SecretRef) ([]byte, uint64, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	got, ok := v.value[ref]
	if !ok {
		return nil, 0, host.ErrSecretNotFound
	}
	return append([]byte(nil), got...), v.revision, nil
}
func (v *gdVault) Put(_ context.Context, ref host.SecretRef, value []byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.value[ref] = append([]byte(nil), value...)
	v.revision++
	return nil
}
func (v *gdVault) PutIfRevision(ctx context.Context, ref host.SecretRef, value []byte, revision uint64) error {
	v.mu.Lock()
	if revision != v.revision {
		v.mu.Unlock()
		return host.ErrSecretConflict
	}
	v.mu.Unlock()
	return v.Put(ctx, ref, value)
}
func (v *gdVault) Delete(_ context.Context, ref host.SecretRef) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.value, ref)
	return nil
}

func gdStatus(err error) int {
	var api *google.APIError
	if errors.As(err, &api) {
		return api.Status
	}
	var refused *accounts.ProviderError
	if errors.As(err, &refused) && refused.Failure != nil {
		return refused.Failure.HTTPStatus
	}
	return 0
}

// gdWorld is one case's account engine, vault and calendar client.
type gdWorld struct {
	t        *testing.T
	engine   *accounts.Engine
	vault    *gdVault
	ref      host.SecretRef
	calendar host.SecretRef
	http     *http.Client
	tokens   *GoogleTokenSource
	client   *google.Client
	counter  *gdCounter
}

type gdCounter struct {
	mu        sync.Mutex
	refreshes int
	next      http.RoundTripper
}

func (c *gdCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "oauth2.googleapis.com" {
		c.mu.Lock()
		c.refreshes++
		c.mu.Unlock()
	}
	return c.next.RoundTrip(r)
}

func newGDWorld(t *testing.T, in gdInput, rt http.RoundTripper) *gdWorld {
	t.Helper()
	ref, err := host.NewDeviceSecretRef(gdAccount, host.SecretKindGoogleRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	calendarRef, err := host.NewDeviceSecretRef(gdAccount, host.SecretKindGoogleCalendarRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	counter := &gdCounter{next: rt}
	h := &http.Client{Transport: counter}
	vault := &gdVault{value: map[host.SecretRef][]byte{}}
	for _, grant := range in.Grants {
		switch grant {
		case gdGrantMail:
			vault.value[ref] = []byte(gdMailRefresh)
		case gdGrantCalendar:
			vault.value[calendarRef] = []byte(gdCalRefresh)
		default:
			t.Fatalf("unknown grant %q", grant)
		}
	}
	engine := accounts.New(accounts.Deps{Secrets: vault, HTTP: h})
	account := accounts.Account{
		ID: gdAccount, Email: "me@example.com", Username: "me@example.com",
		IMAP:     accounts.Endpoint{Host: "imap.gmail.com", Port: 993, Security: "ssl"},
		SMTP:     accounts.Endpoint{Host: "smtp.gmail.com", Port: 465, Security: "implicitTLS"},
		ClientID: gdClientID,
	}
	switch in.Auth {
	case "oauthGoogle":
		account.Auth, account.RefreshToken = accounts.AuthOAuthGoogle, ref
	case "password":
		account.Auth = accounts.AuthPassword
		account.IMAPPassword, _ = host.NewDeviceSecretRef(gdAccount, host.SecretKindIMAPPassword)
		account.SMTPPassword, _ = host.NewDeviceSecretRef(gdAccount, host.SecretKindSMTPPassword)
		vault.value[account.IMAPPassword], vault.value[account.SMTPPassword] = []byte("app password"), []byte("app password")
	default:
		t.Fatalf("unknown auth %q", in.Auth)
	}
	if err := engine.Register(account); err != nil {
		t.Fatal(err)
	}
	tokens := NewGoogleTokenSource(engine, gdAccount)
	connected := NewConnectedGoogleTokenSource(engine, gdAccount)
	return &gdWorld{t: t, engine: engine, vault: vault, ref: ref, calendar: calendarRef, http: h, tokens: tokens,
		client: google.NewClientWithTokenSource(connected, h), counter: counter}
}

func (w *gdWorld) run(step gdStep) gdOutcome {
	ctx := context.Background()
	var o gdOutcome
	var err error
	switch step.Op {
	case "setup":
		var prepared setup.Prepared
		prepared, err = setup.Prepare(ctx, setup.Providers{Google: w.http, GoogleTokens: w.tokens}, setup.Request{Kind: "google", Mode: setup.ModeExistingGrant})
		if err == nil {
			for _, col := range prepared.Collections {
				o.Collections = append(o.Collections, col.ProviderID)
			}
			o.Address, o.Credential = prepared.AttendeeAddress, string(prepared.Credential)
		} else {
			o.SetupCode = setup.FailureCode(err)
		}
	case "install":
		// The engine's googleGrant step (Configure redeems the code before it lists anything).
		e := &Engine{cfg: Config{Accounts: w.engine, Network: assembly.Network{Google: w.http}}}
		err = e.installGoogleGrant(ctx, ConfigureRequest{AccountID: gdAccount, GoogleGrant: &accounts.GoogleAuthorizationCode{Code: gdCode, Verifier: gdVerifier, RedirectURI: gdRedirect}})
		if err != nil {
			o.SetupCode = setup.FailureCode(err)
		}
	case "disconnect":
		err = w.engine.ForgetGoogleCalendarGrant(ctx, gdAccount)
	case "reregister":
		// A new registration (every open does one): a refused grant may be tried again.
		account, _ := w.engine.Account(gdAccount)
		err = w.engine.Register(account)
	case "collections":
		var cols []corecal.Collection
		cols, err = w.client.Collections(ctx)
		for _, col := range cols {
			o.Collections = append(o.Collections, col.ProviderID)
		}
	case "fetch":
		var b corecal.Batch
		b, err = w.client.Fetch(ctx, corecal.Collection{ID: "primary", Connection: "conn", ProviderID: "me@example.com"}, "")
		if err == nil {
			o.Resources = []string{}
			for _, r := range b.Resources {
				o.Resources = append(o.Resources, r.ProviderID)
			}
		}
	case "mail":
		refused := step.MailRefusesFirst
		err = w.engine.WithIMAPCredential(ctx, gdAccount, func(secret string, xoauth2 bool) *failure.ProviderFailure {
			if !xoauth2 {
				secret = "app password"
			}
			o.MailTokens = append(o.MailTokens, secret)
			if refused {
				refused = false
				return &failure.ProviderFailure{Kind: failure.AuthFailed, Phase: failure.PhaseAuth, Message: "AUTHENTICATIONFAILED"}
			}
			return nil
		})
	case "concurrent":
		var wg sync.WaitGroup
		results := make([]gdOutcome, 2)
		start := make(chan struct{})
		for i, op := range []string{"mail", "collections"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				results[i] = w.run(gdStep{Op: op})
			}()
		}
		close(start)
		wg.Wait()
		o.Concurrent = results
		return o
	default:
		w.t.Fatalf("unknown op %q", step.Op)
	}
	o.Error = transcripttest.DescribeError(err, gdStatus)
	if access, ok := GoogleAccessProblem(err); ok {
		o.Access = string(access)
	}
	if err == nil && o.Collections == nil && o.Resources == nil && o.MailTokens == nil && o.Credential == "" {
		o.OK = true
	}
	return o
}

// runDeviceTranscript runs one case over transport rt and returns its outcome, scrubbed.
func runDeviceTranscript(t *testing.T, in gdInput, rt http.RoundTripper) gdExpect {
	t.Helper()
	w := newGDWorld(t, in, rt)
	var out gdExpect
	for _, step := range in.Steps {
		out.Steps = append(out.Steps, w.run(step))
	}
	state, _ := w.engine.State(gdAccount)
	out.AccountState = string(state)
	stored, _ := w.vault.Get(context.Background(), w.ref)
	out.RefreshToken = string(stored)
	grant, _ := w.vault.Get(context.Background(), w.calendar)
	out.CalendarGrant = string(grant)
	out.Refreshes = w.counter.refreshes
	var scrubbed gdExpect
	if err := json.Unmarshal([]byte(gdScrubber().Scrub(transcripttest.MustJSON(t, out))), &scrubbed); err != nil {
		t.Fatal(err)
	}
	return scrubbed
}

func TestVectorGoogleCalendarDeviceTranscripts(t *testing.T) {
	result := contracttest.Run(t, gdFamily, gdTranscripts, func(t *testing.T, tc contracttest.Case) {
		var in gdInput
		tc.DecodeInput(t, &in)
		replay := transcripttest.NewReplayer(t, gdScrubber(), gdRequestHeaders, in.Exchanges)
		got := runDeviceTranscript(t, in, replay.Transport())
		replay.Finish()
		if g, w := transcripttest.Canonical(t, []byte(transcripttest.MustJSON(t, got))), transcripttest.Canonical(t, tc.Expect); g != w {
			t.Errorf("outcome differs\n got: %s\nwant: %s", g, w)
		}
	})
	if result.Ran < 12 {
		t.Fatalf("ran %d device Google transcripts; the family has at least 12", result.Ran)
	}
}

// TestVectorGoogleCalendarDeviceTranscriptsHoldNoSecrets keeps every synthetic
// credential, and any client secret, out of the fixture.
func TestVectorGoogleCalendarDeviceTranscriptsHoldNoSecrets(t *testing.T) {
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, gdFamily, "fixtures", gdTranscripts))
	if err != nil {
		t.Fatal(err)
	}
	if leaks := gdScrubber().Leaks(string(raw)); len(leaks) > 0 {
		t.Errorf("fixture holds the live values of %v", leaks)
	}
	// The install cases' exchange names authorization_code and code_verifier; their values are placeholders.
	for _, forbidden := range []string{"synthetic-", "client_secret"} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("fixture holds %q", forbidden)
		}
	}
}

// TestCaptureGoogleCalendarDeviceTranscripts rewrites the fixture from the fakes. It
// runs only with PLAINPOST_VECTOR_CAPTURE=1.
func TestCaptureGoogleCalendarDeviceTranscripts(t *testing.T) {
	if os.Getenv("PLAINPOST_VECTOR_CAPTURE") != "1" {
		t.Skip("set PLAINPOST_VECTOR_CAPTURE=1 to rewrite the fixture")
	}
	doc := transcripttest.Document{Kind: gdFamily + ".vectors", SchemaVersion: 1, Source: "go", Description: "The device's Google Calendar path (P7-g1, revised by SPEC-H 8.1): a Direct Gmail account's calendar runs on its own Google Calendar grant (a calendar-only Google sign-in, google-calendar-refresh-token), apart from the mail credential whatever the mail signs in with (an app password or Google), through core/engine/calendar.GoogleTokenSource, which asks the account engine's calendar refresher (accounts.Engine.GoogleCalendarAccessToken) and never refreshes or persists on its own. A connection set up before SPEC-H 8.1 adopts the mail grant once (the migration); a new setup never does. Each case registers one account (auth; its Google grants in a synthetic vault) and runs steps: a setup on the calendar grant (setup.ModeExistingGrant), a new grant's install (the calendar consent's code), a connection's calendar calls, and the mail sync's sign-in, against a transport serving the recorded HTTP exchanges in order; every request must be the recorded one. Expects pin each step's outcome and access problem (needsCalendarAccess, signInAgain), the token requests made, the account's (mail's) state, and the stored mail and calendar refresh tokens. Recorded from the fakes in core/engine/calendar/transcript_scenarios_test.go (PLAINPOST_VECTOR_CAPTURE=1); tokens and the client ID are {{placeholders}}. Reader: TestVectorGoogleCalendarDeviceTranscripts (core/engine/calendar). Go only."}
	seen := map[string]bool{}
	for _, sc := range deviceScenarios() {
		if seen[sc.id] {
			t.Fatalf("duplicate id %s", sc.id)
		}
		seen[sc.id] = true
		rec := &transcripttest.Recorder{Scrubber: gdScrubber(), RequestHeaders: gdRequestHeaders}
		in := gdInput{Auth: sc.auth, Grants: sc.grants, Steps: sc.steps}
		expect := runDeviceTranscript(t, in, rec.Transport(t, sc.fake))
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
	transcripttest.Write(t, filepath.Join(dir, gdFamily, "fixtures", gdTranscripts), doc, gdScrubber(), "synthetic-", "client_secret")
}

// TestGoogleDeviceTranscriptReplayIsStrict: a replay fails when the device sends
// another token or body than recorded (a second refresh, a client secret), or leaves
// an exchange unused.
func TestGoogleDeviceTranscriptReplayIsStrict(t *testing.T) {
	file, err := contracttest.Load(gdFamily, gdTranscripts)
	if err != nil {
		t.Fatal(err)
	}
	var in gdInput
	for _, tc := range file.Cases {
		if tc.ID == "device-existing-grant-setup" {
			tc.DecodeInput(t, &in)
		}
	}
	if len(in.Exchanges) != 2 {
		t.Fatalf("case not found or changed: %d exchanges", len(in.Exchanges))
	}
	for name, mutate := range map[string]func(x []transcripttest.Exchange) []transcripttest.Exchange{
		"client-secret": func(x []transcripttest.Exchange) []transcripttest.Exchange {
			x[0].Request.Body += "&client_secret=x"
			return x
		},
		"token": func(x []transcripttest.Exchange) []transcripttest.Exchange {
			x[1].Request.Headers["Authorization"] = "Bearer {{access-token-2}}"
			return x
		},
		"second-refresh": func(x []transcripttest.Exchange) []transcripttest.Exchange { return append(x[:1], x...) },
		"unused":         func(x []transcripttest.Exchange) []transcripttest.Exchange { return append(x, x[1]) },
	} {
		t.Run(name, func(t *testing.T) {
			raw, _ := json.Marshal(in.Exchanges)
			var exchanges []transcripttest.Exchange
			json.Unmarshal(raw, &exchanges)
			probe := &transcripttest.Probe{TB: t}
			replay := transcripttest.NewReplayer(probe, gdScrubber(), gdRequestHeaders, mutate(exchanges))
			runDeviceTranscript(t, in, replay.Transport())
			replay.Finish()
			if !probe.Failed() {
				t.Fatal("the replay accepted a request that differs from the transcript")
			}
		})
	}
}
