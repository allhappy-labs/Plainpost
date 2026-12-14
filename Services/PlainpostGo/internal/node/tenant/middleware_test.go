package tenant

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeDir struct {
	rec     Record
	ok      bool
	err     error
	gotHost string
}

func (f *fakeDir) ByHost(_ context.Context, host string) (Record, bool, error) {
	f.gotHost = host
	return f.rec, f.ok, f.err
}
func (f *fakeDir) ByID(context.Context, ID) (Record, bool, error) { return f.rec, f.ok, f.err }

func serve(dir Directory, host string) (*httptest.ResponseRecorder, *bool, *ID) {
	called := false
	var seen ID
	h := Middleware(dir, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		called = true
		seen, _ = IDFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = host
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr, &called, &seen
}

func TestMiddlewareUnknownHostIs404WithEmptyBody(t *testing.T) {
	rr, called, _ := serve(&fakeDir{}, "abc.example")
	if rr.Code != 404 || rr.Body.Len() != 0 || *called {
		t.Fatal(rr.Code, rr.Body.Len(), *called)
	}
}

func TestMiddlewareBadHostIs404(t *testing.T) {
	d := &fakeDir{rec: Record{ID: NewID()}, ok: true}
	rr, called, _ := serve(d, "a b")
	if rr.Code != 404 || rr.Body.Len() != 0 || *called || d.gotHost != "" {
		t.Fatal(rr.Code, *called, d.gotHost)
	}
}

func TestMiddlewareDirectoryErrorIs503WithEmptyBody(t *testing.T) {
	rr, called, _ := serve(&fakeDir{err: errors.New("db down")}, "abc.example")
	if rr.Code != 503 || rr.Body.Len() != 0 || *called {
		t.Fatal(rr.Code, rr.Body.Len(), *called)
	}
}

func TestMiddlewarePutsTenantInContext(t *testing.T) {
	rec := Record{ID: NewID(), Origin: "https://abc.example:443", Lifecycle: Active}
	d := &fakeDir{rec: rec, ok: true}
	rr, called, seen := serve(d, "ABC.example")
	if rr.Code != 200 || !*called || *seen != rec.ID {
		t.Fatal(rr.Code, *called, *seen)
	}
	if d.gotHost != "https://abc.example:443" {
		t.Fatal(d.gotHost)
	}
}

// The resolved tenant's lifecycle travels with its ID.
func TestMiddlewarePutsLifecycleInContext(t *testing.T) {
	rec := Record{ID: NewID(), Origin: "https://abc.example:443", Lifecycle: Erasing}
	var got Lifecycle
	var ok bool
	h := Middleware(&fakeDir{rec: rec, ok: true}, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, ok = LifecycleFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "abc.example"
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !ok || got != Erasing {
		t.Fatalf("LifecycleFrom = %q, %t; want erasing", got, ok)
	}
	if _, ok := LifecycleFrom(context.Background()); ok {
		t.Fatal("LifecycleFrom(no tenant) reported a lifecycle")
	}
}
