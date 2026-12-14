package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
)

// A connection that never sends a request does not hold a Node listener's
// shutdown: before the fix Shutdown waited ~5 s for it (Go counts a StateNew
// connection as busy until it is 5 seconds old), past runNode's test bound. A
// request in flight still finishes, and its answer reaches the client.
func TestNodeServerShutdownClosesConnectionsThatSentNoRequest(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/slow" {
			close(entered)
			<-release
		}
		_, _ = io.WriteString(writer, "done")
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(listener.Addr().String(), handler, config.Config{ReadHeaderTimeout: time.Minute, IdleTimeout: time.Minute})
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()

	unused, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer unused.Close()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	answered := make(chan string, 1)
	go func() {
		response, err := client.Get("http://" + listener.Addr().String() + "/slow")
		if err != nil {
			answered <- "error: " + err.Error()
			return
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		answered <- string(body)
	}()
	<-entered
	// Let the unused connection be accepted and tracked.
	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	shutdown := make(chan error, 1)
	started := time.Now()
	go func() { shutdown <- server.Shutdown(ctx) }()
	select {
	case err := <-shutdown:
		t.Fatalf("Shutdown returned (%v) while a request was in flight", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-shutdown; err != nil {
		t.Fatalf("Shutdown = %v after %v, want nil well before the 5 s StateNew grace", err, time.Since(started))
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("Shutdown took %v; the unused connection held it", elapsed)
	}
	if got := <-answered; got != "done" {
		t.Fatalf("in-flight request = %q, want its answer", got)
	}
	if err := <-served; err != http.ErrServerClosed {
		t.Fatalf("Serve = %v", err)
	}
	// The unused connection was closed by the server.
	_ = unused.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := unused.Read(make([]byte, 1)); err == nil {
		t.Fatal("the unused connection is still open")
	}
}
