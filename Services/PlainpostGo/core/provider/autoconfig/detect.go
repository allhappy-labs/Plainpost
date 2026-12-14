package autoconfig

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/provider/nosigpipe"
	"github.com/allhappy-labs/plainpost/services/core/provider/systemdns"
)

// The budgets of MailProviderDetector: the whole detection, and each network stage.
const (
	DefaultOverallBudget = 8 * time.Second
	DefaultStageBudget   = 3 * time.Second
	// MaximumBytes caps an autoconfig file.
	MaximumBytes = 64 * 1024
)

// Resolver is the MX and SRV lookups detection makes; *net.Resolver and
// systemdns.Resolver (the live one: the platform resolver, which an iPhone needs) are.
// LookupSRV is called with empty service and proto and the full name
// (_imaps._tcp.<domain>).
type Resolver interface {
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
}

// Deps is what detection talks to. A zero budget is the default; a nil DNS is
// systemdns.Resolver and a nil HTTP is NewHTTPClient(nil).
type Deps struct {
	DNS Resolver
	// HTTP fetches autoconfig files; it should be NewHTTPClient's (no cookies,
	// HTTPS-only redirects). Detection itself refuses a non-HTTPS final URL,
	// a non-200 status and a body over MaximumBytes.
	HTTP          *http.Client
	OverallBudget time.Duration
	StageBudget   time.Duration
}

// LiveDeps uses the platform resolver and NewHTTPClient(nil).
func LiveDeps() Deps {
	return Deps{DNS: systemdns.Resolver{}, HTTP: NewHTTPClient(nil)}
}

// NewHTTPClient is the live autoconfig transport (URLSessionMailAutoconfigHTTP):
// no cookie jar, no proxy from the environment (the core reads none), TLS 1.2
// or later, no kept-alive connections, a time box of DefaultStageBudget, and
// redirects followed only to HTTPS. transport nil is that fresh transport.
func NewHTTPClient(transport http.RoundTripper) *http.Client {
	if transport == nil {
		transport = &http.Transport{
			DialContext:         nosigpipe.Dialer(net.Dialer{Timeout: DefaultStageBudget}).DialContext,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: DefaultStageBudget,
			DisableKeepAlives:   true,
			ForceAttemptHTTP2:   true,
		}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   DefaultStageBudget,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if !AllowsRedirect(request.URL.Scheme) || len(via) >= 10 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
}

// AllowsRedirect: only to HTTPS (URLSessionMailAutoconfigHTTP.allowsRedirect).
func AllowsRedirect(scheme string) bool { return strings.EqualFold(scheme, "https") }

// Detect routes email to a setup profile (MailProviderDetector.route). found
// is false when nothing knew the domain: the profile is then the Server
// settings guess (or, for an address that doesn't parse, the guess for
// whatever follows its last "@"). Each network stage gets the stage budget
// and the whole detection the overall one; a stage that times out, fails or
// finds nothing falls through to the next. The error is ctx's, when it ends
// first.
func Detect(ctx context.Context, email string, deps Deps) (Profile, bool, error) {
	if err := ctx.Err(); err != nil {
		return Profile{}, false, err
	}
	domain, ok := mailDomain(email)
	if !ok {
		return guessProfile(typedDomain(email)), false, nil
	}
	if profile, ok := catalogByDomain(domain); ok {
		return profile, true, nil
	}
	overall, stage := deps.OverallBudget, deps.StageBudget
	if overall <= 0 {
		overall = DefaultOverallBudget
	}
	if stage <= 0 {
		stage = DefaultStageBudget
	}
	if deps.DNS == nil {
		deps.DNS = systemdns.Resolver{}
	}
	if deps.HTTP == nil {
		deps.HTTP = NewHTTPClient(nil)
	}
	d := detection{deps: deps, stage: stage}
	profile, found := within(ctx, overall, func(ctx context.Context) (Profile, bool) {
		return d.networkStages(ctx, domain)
	})
	if err := ctx.Err(); err != nil {
		return Profile{}, false, err
	}
	if !found {
		return guessProfile(domain), false, nil
	}
	return profile, true, nil
}

type detection struct {
	deps  Deps
	stage time.Duration
}

// within runs op against a deadline and returns whichever finishes first: its
// result, or false at the deadline or when ctx ends (FirstResult.within). The
// losing work's context is cancelled and it isn't waited for, so a lookup that
// ignores its context can't hold detection past the budget.
func within[T any](ctx context.Context, budget time.Duration, op func(context.Context) (T, bool)) (T, bool) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	type result struct {
		value T
		ok    bool
	}
	done := make(chan result, 1)
	go func() {
		// FFI-1: a stage that panics on a server's answer is no answer.
		var r result
		_ = safego.Guard("autoconfig: stage", safego.FaultFrom(ctx), func() error {
			r.value, r.ok = op(ctx)
			return nil
		})
		done <- r
	}()
	select {
	case r := <-done:
		return r.value, r.ok
	case <-ctx.Done():
		var zero T
		return zero, false
	}
}

func (d detection) networkStages(ctx context.Context, domain string) (Profile, bool) {
	records, _ := within(ctx, d.stage, func(ctx context.Context) ([]*net.MX, bool) {
		// A failed lookup is no answer; Go's resolver may still return the valid records beside an invalid one.
		records, _ := d.deps.DNS.LookupMX(ctx, domain)
		return records, true
	})
	var valid []*net.MX
	for _, record := range records {
		if record != nil {
			valid = append(valid, record)
		}
	}
	sort.SliceStable(valid, func(i, j int) bool { return valid[i].Pref < valid[j].Pref })
	hosts := make([]string, len(valid))
	for i, record := range valid {
		hosts[i] = record.Host
	}
	if profile, ok := catalogByMX(hosts); ok {
		return profile, true
	}
	if ctx.Err() != nil {
		return Profile{}, false
	}
	found, ok := d.settings(ctx, domain, hosts)
	if !ok {
		return Profile{}, false
	}
	return Profile{Route: RoutePassword, Settings: found.Settings, ProviderName: found.ProviderName}, true
}

// settings is MailAutoconfigClient.settings(forDomain:mxHosts:): ISPDB, the
// domain's autoconfig.<domain> and .well-known files, ISPDB for the best MX
// host's provider, then SRV. Every source starts at once, each in its own
// stage budget, so one black-holed host can't use up the overall budget; the
// answers are still taken in that order.
func (d detection) settings(ctx context.Context, domain string, mxHosts []string) (Found, bool) {
	domain, ok := asciiDomain(domain)
	if !ok {
		return Found{}, false
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		found Found
		ok    bool
	}
	var sources []chan answer
	start := func(op func(context.Context) (Found, bool)) {
		ch := make(chan answer, 1)
		sources = append(sources, ch)
		go func() {
			// FFI-1: a source that panics on a server's answer (an autoconfig file) is no answer.
			var a answer
			_ = safego.Guard("autoconfig: source", safego.FaultFrom(ctx), func() error {
				a.found, a.ok = op(ctx)
				return nil
			})
			ch <- a
		}()
	}
	for _, url := range ConfigURLs(domain, mxHosts) {
		start(func(ctx context.Context) (Found, bool) { return d.fetchConfig(ctx, url, domain) })
	}
	start(func(ctx context.Context) (Found, bool) { return d.srvSettings(ctx, domain) })
	for _, source := range sources {
		select {
		case a := <-source:
			if a.ok {
				return a.found, true
			}
		case <-ctx.Done():
			return Found{}, false
		}
	}
	return Found{}, false
}

// ConfigURLs are the autoconfig files asked for, in priority order. Only the
// curated ISPDB is asked about the MX host's provider: a forged MX answer
// must not pick which server's file is trusted.
func ConfigURLs(domain string, mxHosts []string) []string {
	urls := []string{
		"https://autoconfig.thunderbird.net/v1.1/" + domain,
		"https://autoconfig." + domain + "/mail/config-v1.1.xml",
		"https://" + domain + "/.well-known/autoconfig/mail/config-v1.1.xml",
	}
	first := ""
	if len(mxHosts) > 0 {
		first = mxHosts[0]
	}
	if provider, ok := MXProviderDomain(first, domain); ok {
		urls = append(urls, "https://autoconfig.thunderbird.net/v1.1/"+provider)
	}
	return urls
}

// MXProviderDomain is the registrable domain of a mail host (mx.web.de →
// web.de, mx.provider.co.uk → provider.co.uk); false when it is the user's
// own domain, which ISPDB was already asked about.
func MXProviderDomain(host, domain string) (string, bool) {
	if host == "" {
		return "", false
	}
	ascii, ok := discoveredHost(host)
	if !ok {
		return "", false
	}
	labels := strings.Split(ascii, ".")
	take := 2
	if len(labels) >= 2 && secondLevelSuffixes[strings.Join(labels[len(labels)-2:], ".")] {
		take = 3
	}
	if take > len(labels) {
		take = len(labels)
	}
	provider := strings.Join(labels[len(labels)-take:], ".")
	if len(labels) < 2 || !strings.Contains(provider, ".") || provider == domain || strings.HasSuffix(domain, "."+provider) {
		return "", false
	}
	return provider, true
}

// Public suffixes with two labels that mail hosts commonly sit under.
var secondLevelSuffixes = set([]string{
	"co.uk", "org.uk", "ac.uk", "me.uk", "ltd.uk", "plc.uk",
	"com.au", "net.au", "org.au", "co.nz", "net.nz", "org.nz",
	"co.jp", "ne.jp", "or.jp", "ad.jp", "co.kr", "or.kr", "co.in", "net.in", "co.id", "co.il",
	"co.th", "co.za", "com.ar", "com.br", "com.mx", "com.cn", "com.hk", "com.tw", "com.sg",
	"com.my", "com.tr", "com.ua", "com.pl", "com.ph", "com.vn", "com.co", "com.pe",
})

func (d detection) fetchConfig(ctx context.Context, url, domain string) (Found, bool) {
	body, ok := within(ctx, d.stage, func(ctx context.Context) ([]byte, bool) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, false
		}
		request.Header.Set("Accept", "application/xml, text/xml")
		response, err := d.deps.HTTP.Do(request)
		if err != nil {
			return nil, false
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK || response.Request == nil || !AllowsRedirect(response.Request.URL.Scheme) ||
			response.ContentLength > MaximumBytes {
			return nil, false
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, MaximumBytes+1))
		if err != nil || len(data) > MaximumBytes {
			return nil, false
		}
		return data, true
	})
	if !ok {
		return Found{}, false
	}
	pairs := ParseConfig(body, domain)
	if len(pairs) == 0 {
		return Found{}, false
	}
	return pairs[0], true
}

func (d detection) srvSettings(ctx context.Context, domain string) (Found, bool) {
	names := []struct {
		name     string
		security Security
	}{
		{"_imaps._tcp." + domain, SecuritySSL},
		{"_imap._tcp." + domain, SecuritySTARTTLS},
		{"_submissions._tcp." + domain, SecuritySSL},
		{"_submission._tcp." + domain, SecuritySTARTTLS},
	}
	results := make([]chan []Endpoint, len(names))
	for i, n := range names {
		results[i] = make(chan []Endpoint, 1)
		go func() {
			var endpoints []Endpoint // FFI-1: a lookup that panics finds nothing
			_ = safego.Guard("autoconfig: SRV lookup", safego.FaultFrom(ctx), func() error {
				endpoints = d.lookup(ctx, n.name, n.security)
				return nil
			})
			results[i] <- endpoints
		}()
	}
	var lists [4][]Endpoint
	for i := range results {
		lists[i] = <-results[i]
	}
	var incoming, outgoing *Endpoint
	for _, e := range append(lists[0], lists[1]...) {
		if e.supportedIMAP() {
			incoming = &e
			break
		}
	}
	for _, e := range append(lists[2], lists[3]...) {
		if e.supportedSMTP() {
			outgoing = &e
			break
		}
	}
	if incoming == nil || outgoing == nil {
		return Found{}, false
	}
	return Found{Settings: Settings{IMAP: *incoming, SMTP: *outgoing, Username: UsernameEmailAddress}}, true
}

// lookup is the service's offered endpoints, best first (lowest priority, then
// highest weight). A "." target means the service isn't offered.
func (d detection) lookup(ctx context.Context, name string, security Security) []Endpoint {
	records, _ := within(ctx, d.stage, func(ctx context.Context) ([]*net.SRV, bool) {
		_, records, _ := d.deps.DNS.LookupSRV(ctx, "", "", name)
		return records, true
	})
	var valid []*net.SRV
	for _, record := range records {
		if record == nil {
			continue
		}
		if normalizedHost(record.Target) == "" {
			return nil
		}
		valid = append(valid, record)
	}
	sort.SliceStable(valid, func(i, j int) bool {
		if valid[i].Priority != valid[j].Priority {
			return valid[i].Priority < valid[j].Priority
		}
		return valid[i].Weight > valid[j].Weight
	})
	var endpoints []Endpoint
	for _, record := range valid {
		if host, ok := discoveredHost(record.Target); ok {
			endpoints = append(endpoints, Endpoint{Host: host, Port: int(record.Port), Security: security})
		}
	}
	return endpoints
}
