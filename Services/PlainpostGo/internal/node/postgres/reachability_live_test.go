package postgres

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Startup waits only while no server answers. A live server is reachable, a
// closed port is unreachable, and a server that answers with a refusal (here a
// database that does not exist) is reachable so the real startup error is
// reported instead of being retried.
func TestLiveDatabaseReachabilityProbeSeparatesAnUnreachableServer(t *testing.T) {
	// liveSchema enforces PLAINPOST_REQUIRE_LIVE_POSTGRES and skips otherwise.
	liveSchema(t)
	rawURL := os.Getenv("TEST_POSTGRES_URL")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := ProbeReachable(ctx, rawURL, 5*time.Second); err != nil {
		t.Fatalf("ProbeReachable(live server) = %v, want nil", err)
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal("TEST_POSTGRES_URL is not a URL")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	closed := *parsed
	closed.Host = "127.0.0.1:" + strconv.Itoa(closedPort)
	if err := ProbeReachable(ctx, closed.String(), 5*time.Second); !errors.Is(err, ErrDatabaseUnreachable) {
		t.Fatalf("ProbeReachable(closed port) = %v, want ErrDatabaseUnreachable", err)
	}

	missing := *parsed
	missing.Path = "/plainpost_probe_missing_" + strings.ToLower(strconv.FormatInt(time.Now().UnixNano(), 36))
	err = ProbeReachable(ctx, missing.String(), 5*time.Second)
	if err == nil || errors.Is(err, ErrDatabaseUnreachable) {
		t.Fatalf("ProbeReachable(missing database) = %v, want a refusal that is not ErrDatabaseUnreachable", err)
	}
	if strings.Contains(err.Error(), parsed.Host) || (parsed.User != nil && strings.Contains(err.Error(), parsed.User.String())) {
		t.Fatal("ProbeReachable error carries connection details")
	}
}
