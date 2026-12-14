package httpserver

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
)

// oldBootstrapBucket is the limiter's former bucket for an address: an FNV
// hash of the address text into 64 buckets, each owned by its first source.
func oldBootstrapBucket(addr string) uint64 {
	hash := uint64(14695981039346656037)
	for index := range len(addr) {
		hash ^= uint64(addr[index])
		hash *= 1099511628211
	}
	return hash % 64
}

func presentFrom(handler http.Handler, remote, authorization string) int {
	request := httptest.NewRequest(http.MethodPost, "https://node.example"+bootstrapPresentationPath, nil)
	request.RemoteAddr = remote
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response.Code
}

// API-1: a credential-less request from an address that shared the victim's
// old bucket squatted it, and the victim's valid presentation was answered
// 404 for the rest of the minute. A source is now refused only for its own
// failures.
func TestBootstrapLimiterSquatterCannotLockOutAnotherSource(t *testing.T) {
	victim := "2001:db8:aaaa:1::7"
	var squatter string
	for index := 1; index < 1<<16 && squatter == ""; index++ {
		candidate := fmt.Sprintf("2001:db8:bbbb:%x::1", index)
		if oldBootstrapBucket(candidate) == oldBootstrapBucket(victim) {
			squatter = candidate
		}
	}
	if squatter == "" {
		t.Fatal("no colliding address")
	}
	for _, path := range []string{bootstrapPresentationPath, bootstrapGenesisPath} {
		t.Run(path, func(t *testing.T) {
			node := &fakeNodeBootstrap{}
			handler := NewClient(Dependencies{NodeBootstrap: node})
			send := func(remote, authorization string) int {
				var body io.Reader
				if path == bootstrapGenesisPath {
					body = strings.NewReader(`{"kind":"node.genesis-request.v2"}`)
				}
				request := httptest.NewRequest(http.MethodPost, "https://node.example"+path, body)
				request.RemoteAddr = remote
				if authorization != "" {
					request.Header.Set("Authorization", authorization)
				}
				if body != nil {
					request.Header.Set("Content-Type", "application/json")
				}
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				return response.Code
			}
			if code := send("["+squatter+"]:4000", ""); code != http.StatusNotFound {
				t.Fatalf("squatter status %d, want 404", code)
			}
			if code := send("["+victim+"]:5000", nodeBootstrapAuthorization()); code != http.StatusOK {
				t.Fatalf("victim status %d, want 200: another source's request refused it", code)
			}
		})
	}
}

// A source is its /64 (IPv6) or /32 (IPv4): addresses inside one /64 share
// one budget, and the next /64 has its own.
func TestBootstrapLimiterKeysIPv6OnTheSlash64(t *testing.T) {
	node := &fakeNodeBootstrap{}
	handler := NewClient(Dependencies{NodeBootstrap: node})
	for index := range bootstrapFailuresPerWindow {
		if code := presentFrom(handler, fmt.Sprintf("[2001:db8:1:2::%x]:1", index+1), ""); code != http.StatusNotFound {
			t.Fatalf("failure %d status %d", index, code)
		}
	}
	if code := presentFrom(handler, "[2001:db8:1:2:ffff:ffff:ffff:ffff]:1", nodeBootstrapAuthorization()); code != http.StatusNotFound {
		t.Fatalf("same /64 after its budget: status %d, want 404", code)
	}
	if code := presentFrom(handler, "[2001:db8:1:3::1]:1", nodeBootstrapAuthorization()); code != http.StatusOK {
		t.Fatalf("next /64: status %d, want 200", code)
	}
	if code := presentFrom(handler, "[::ffff:192.0.2.1]:1", nodeBootstrapAuthorization()); code != http.StatusOK {
		t.Fatalf("an IPv4 source: status %d, want 200", code)
	}
}

// The limiter holds a bounded number of failing sources; past the bound the
// least recently failed is forgotten, and a source that never failed is
// always admitted.
func TestBootstrapLimiterIsBoundedAndFailsOpenForUnknownSources(t *testing.T) {
	limiter := newBootstrapFailureLimiter()
	limiter.capacity = 16
	for index := range 10 * limiter.capacity {
		source := netip.AddrFrom4([4]byte{10, 0, byte(index >> 8), byte(index)}).String()
		for range bootstrapFailuresPerWindow {
			limiter.fail(source)
		}
	}
	if got := limiter.remembered(); got != limiter.capacity {
		t.Fatalf("remembered %d sources, want the bound %d", got, limiter.capacity)
	}
	last := netip.AddrFrom4([4]byte{10, 0, byte((10*limiter.capacity - 1) >> 8), byte(10*limiter.capacity - 1)}).String()
	if limiter.acquire(last) {
		t.Fatal("a remembered exhausted source was admitted")
	}
	if !limiter.acquire("192.0.2.200") {
		t.Fatal("a source that never failed was refused")
	}
	limiter.release()
}

// A source's budget is per minute.
func TestBootstrapLimiterWindowResets(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	limiter := newBootstrapFailureLimiter()
	limiter.clock = func() time.Time { return now }
	for range bootstrapFailuresPerWindow {
		limiter.fail("192.0.2.9")
	}
	if limiter.acquire("192.0.2.9") {
		t.Fatal("exhausted source admitted")
	}
	now = now.Add(time.Minute)
	if !limiter.acquire("192.0.2.9") {
		t.Fatal("source still refused in the next window")
	}
	limiter.release()
	if got := limiter.remembered(); got != 0 {
		t.Fatalf("expired entry kept: %d", got)
	}
}

// countingBody counts the bytes a handler pulled from a request body.
type countingBody struct {
	reader io.Reader
	read   int64
}

func (body *countingBody) Read(p []byte) (int, error) {
	n, err := body.reader.Read(p)
	body.read += int64(n)
	return n, err
}

func (*countingBody) Close() error { return nil }

// TestPreSlotBodyBoundIsEachRoutesOwn: before a join or recovery request
// takes a slot, the server reads at most that route's own bound (16 KiB but
// for /v1/recovery/use's 1 MiB), not the largest route's.
func TestPreSlotBodyBoundIsEachRoutesOwn(t *testing.T) {
	for _, test := range []struct {
		method, path string
		limit        int64
	}{
		{http.MethodPost, "/v1/join/requests", 16 * 1024},
		{http.MethodGet, "/v1/join/requests/abc", 16 * 1024},
		{http.MethodPost, "/v1/recovery/chain", 16 * 1024},
		{http.MethodPost, "/v1/recovery/use", accounttrust.MaxCommitRequestBytes},
	} {
		t.Run(test.path, func(t *testing.T) {
			if got := accounttrust.UnauthenticatedBodyLimit(test.path); got != test.limit {
				t.Fatalf("bound = %d, want %d", got, test.limit)
			}
			body := &countingBody{reader: bytes.NewReader(make([]byte, 2<<20))}
			request := httptest.NewRequest(test.method, test.path, nil)
			request.Body, request.ContentLength = body, -1
			var served bool
			newJoinHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served = true })).ServeHTTP(httptest.NewRecorder(), request)
			if !served {
				t.Fatal("request never reached the route")
			}
			if body.read > test.limit+1 {
				t.Fatalf("read %d bytes before the slot, route bound %d", body.read, test.limit)
			}
		})
	}
}

// dripConnection sends a request's headers and one byte of its declared body,
// then holds the connection without sending the rest.
func dripConnection(t *testing.T, address, path string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: node.example\r\nAuthorization: %s\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{", path, nodeBootstrapAuthorization())
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// API-2: 8 connections that send headers and then drip the body held every
// slot of a family, so every join, recovery and genesis was refused while
// they lasted. The body is now read before a slot is taken, under a short
// deadline: drippers hold no slot and are cut off.
func TestSlowBodiesHoldNoSlotOnUnauthenticatedRoutes(t *testing.T) {
	previous := preSlotReadTimeout
	preSlotReadTimeout = 300 * time.Millisecond
	t.Cleanup(func() { preSlotReadTimeout = previous })

	var served atomic.Int32
	join := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if _, err := io.ReadAll(request.Body); err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		served.Add(1)
		writer.WriteHeader(http.StatusOK)
	})
	genesis := &countingGenesis{}
	server := httptest.NewServer(NewClient(Dependencies{
		Join: join, NodeBootstrap: genesis,
		ClientAPI: http.NotFoundHandler(), Authenticate: func(next http.Handler) http.Handler { return next },
		AdmissionReady: func(context.Context) error { return nil },
	}))
	defer server.Close()
	address := strings.TrimPrefix(server.URL, "http://")

	for _, path := range []string{"/v1/join/requests", "/v1/recovery/use", bootstrapGenesisPath} {
		t.Run(path, func(t *testing.T) {
			var drips []net.Conn
			for range 2 * bootstrapConcurrentRequests {
				drips = append(drips, dripConnection(t, address, path))
			}
			defer func() {
				for _, conn := range drips {
					_ = conn.Close()
				}
			}()
			time.Sleep(50 * time.Millisecond) // let every dripper reach the handler
			request, _ := http.NewRequest(http.MethodPost, server.URL+path, strings.NewReader(`{"kind":"x"}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", nodeBootstrapAuthorization())
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("a whole request beside %d drippers: status %d, want 200", len(drips), response.StatusCode)
			}
			// Each dripper is answered or closed once the deadline passes.
			for index, conn := range drips {
				_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
				line, err := bufio.NewReader(conn).ReadString('\n')
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					t.Fatalf("dripper %d still held after the pre-slot deadline", index)
				}
				if err == nil && bytes.Contains([]byte(line), []byte(" 200 ")) {
					t.Fatalf("dripper %d was served: %q", index, line)
				}
			}
		})
	}
	if served.Load() != 2 || genesis.calls.Load() != 1 {
		t.Fatalf("served join=%d genesis=%d", served.Load(), genesis.calls.Load())
	}
}

// A slow handler's request context outlives the pre-slot deadline: the
// deadline is lifted once the body is in.
func TestPreSlotDeadlineIsLiftedOnceTheBodyIsIn(t *testing.T) {
	previous := preSlotReadTimeout
	preSlotReadTimeout = 100 * time.Millisecond
	t.Cleanup(func() { preSlotReadTimeout = previous })
	join := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case <-request.Context().Done():
			writer.WriteHeader(http.StatusServiceUnavailable)
		case <-time.After(400 * time.Millisecond):
			writer.WriteHeader(http.StatusOK)
		}
	})
	server := httptest.NewServer(NewClient(Dependencies{Join: join}))
	defer server.Close()
	response, err := http.Post(server.URL+"/v1/join/requests", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status %d: the request was cancelled by the pre-slot deadline", response.StatusCode)
	}
}

type countingGenesis struct{ calls atomic.Int32 }

func (*countingGenesis) PresentNode(context.Context, enrollment.BootstrapCredential) ([]byte, error) {
	return nil, enrollment.ErrBootstrapUnavailable
}

func (genesis *countingGenesis) Genesis(context.Context, enrollment.BootstrapCredential, []byte) ([]byte, error) {
	genesis.calls.Add(1)
	return []byte(`{}`), nil
}
