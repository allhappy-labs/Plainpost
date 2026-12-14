package autoconfig

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMXProviderDomain(t *testing.T) {
	for _, c := range []struct{ host, domain, want string }{
		{"mailserver.purelymail.com.", "olhapi.com", "purelymail.com"},
		{"mx1.provider.co.uk", "a.example", "provider.co.uk"},
		{"mx.lovelace.family", "lovelace.family", ""},
		{"", "lovelace.family", ""},
		{"mx.web.de", "a.example", "web.de"},
		{"mx1.mail.ovh.ca", "a.example", "ovh.ca"},
		{"smtp.ya.ru", "a.example", "ya.ru"},
		{"mx.host.com.au", "a.example", "host.com.au"},
		{"mx.abc.de", "abc.de", ""},
		{"10.0.0.5", "abc.de", ""},
	} {
		got, ok := MXProviderDomain(c.host, c.domain)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("MXProviderDomain(%q, %q) = %q, %v; want %q", c.host, c.domain, got, ok, c.want)
		}
	}
	urls := ConfigURLs("olhapi.com", []string{"mailserver.purelymail.com."})
	if len(urls) != 4 || urls[3] != "https://autoconfig.thunderbird.net/v1.1/purelymail.com" {
		t.Errorf("config URLs %v", urls)
	}
}

func TestRedirectsFollowOnlyHTTPS(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<clientConfig/>"))
	}))
	defer plain.Close()
	var redirectTo string
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTo, http.StatusFound)
	}))
	defer secure.Close()
	client := NewHTTPClient(secure.Client().Transport)
	redirectTo = plain.URL + "/x"
	response, err := client.Get(secure.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusFound || response.Request.URL.Scheme != "https" {
		t.Fatalf("followed a redirect to plain HTTP: %d %v", response.StatusCode, response.Request.URL)
	}
	if client.Jar != nil || client.Timeout != DefaultStageBudget {
		t.Fatalf("client keeps cookies or has no time box: %+v", client)
	}
}

type hangingResolver struct{}

func (hangingResolver) LookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	time.Sleep(10 * time.Second) // ignores its context
	return nil, nil
}

func (hangingResolver) LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error) {
	<-ctx.Done()
	return "", nil, ctx.Err()
}

func TestBudgetsHoldAgainstLookupsThatIgnoreTheirContext(t *testing.T) {
	deps := Deps{DNS: hangingResolver{}, HTTP: NewHTTPClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})), OverallBudget: 300 * time.Millisecond, StageBudget: 5 * time.Second}
	started := time.Now()
	profile, found, err := Detect(context.Background(), "ada@slow.example", deps)
	if err != nil || found || profile.Settings.IMAP.Host != "imap.slow.example" {
		t.Fatalf("got %+v %v %v", profile, found, err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("took %v", elapsed)
	}
}

func TestCancelledContextIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	deps := Deps{DNS: hangingResolver{}, HTTP: NewHTTPClient(nil)}
	if _, _, err := Detect(ctx, "ada@slow.example", deps); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	// A catalog address needs no network and no context time.
	if profile, found, err := Detect(context.Background(), "ada@gmail.com", Deps{}); err != nil || !found || profile.Route != RouteGoogle {
		t.Fatalf("got %+v %v %v", profile, found, err)
	}
}

func TestPunycode(t *testing.T) {
	for in, want := range map[string]string{"bücher": "bcher-kva", "münchen": "mnchen-3ya", "例え": "r8jz45g", "ü": "tda"} {
		if got, ok := punycode(in); !ok || got != want {
			t.Errorf("punycode(%q) = %q, want %q", in, got, want)
		}
	}
	if got, ok := asciiDomain(" Bücher.DE. "); !ok || got != "xn--bcher-kva.de" {
		t.Errorf("asciiDomain = %q %v", got, ok)
	}
	for _, bad := range []string{"a_b.example", "-a.example", "a..example", strings.Repeat("a", 64) + ".example", "a b.example"} {
		if got, ok := asciiDomain(bad); ok {
			t.Errorf("asciiDomain(%q) = %q", bad, got)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
