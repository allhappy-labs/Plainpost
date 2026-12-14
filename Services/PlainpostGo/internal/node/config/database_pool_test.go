package config

import (
	"os"
	"runtime"
	"testing"
)

func TestDefaultDatabaseMaxConnsScalesWithCPUsWithinBounds(t *testing.T) {
	for _, tc := range []struct {
		cpus int
		want int32
	}{{1, 8}, {2, 8}, {3, 12}, {4, 16}, {12, 48}, {16, 64}, {64, 64}} {
		if got := defaultDatabaseMaxConns(tc.cpus); got != tc.want {
			t.Fatalf("defaultDatabaseMaxConns(%d) = %d, want %d", tc.cpus, got, tc.want)
		}
	}
	if got := DefaultDatabasePool(); got.MaxConns != defaultDatabaseMaxConns(runtime.GOMAXPROCS(0)) || got.MinConns != 0 {
		t.Fatalf("DefaultDatabasePool() = %+v", got)
	}
}

func TestLoadDatabasePool(t *testing.T) {
	validEnvironment(t)
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.DatabasePool != DefaultDatabasePool() {
		t.Fatalf("default pool = %+v", got.DatabasePool)
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_DATABASE_MAX_CONNS", "120")
	t.Setenv("PLAINPOST_NODE_DATABASE_MIN_CONNS", "4")
	if got, err := Load(); err != nil || got.DatabasePool != (DatabasePool{MaxConns: 120, MinConns: 4}) {
		t.Fatalf("configured pool = %+v, %v", got.DatabasePool, err)
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_DATABASE_MAX_CONNS", "1")
	t.Setenv("PLAINPOST_NODE_DATABASE_MIN_CONNS", "1")
	if got, err := Load(); err != nil || got.DatabasePool != (DatabasePool{MaxConns: 1, MinConns: 1}) {
		t.Fatalf("smallest pool = %+v, %v", got.DatabasePool, err)
	}

	for _, tc := range []struct{ max, min string }{
		{"0", ""}, {"-1", ""}, {"1001", ""}, {"ten", ""}, {"08", ""}, {"+8", ""}, {" 8", ""}, {"8.0", ""}, {"99999999999", ""},
		{"8", "9"}, {"8", "-1"}, {"8", "x"}, {"", "65"}, {"8", "01"},
	} {
		validEnvironment(t)
		t.Setenv("PLAINPOST_NODE_DATABASE_MAX_CONNS", tc.max)
		t.Setenv("PLAINPOST_NODE_DATABASE_MIN_CONNS", tc.min)
		if got, err := Load(); err == nil {
			t.Fatalf("max %q min %q accepted as %+v", tc.max, tc.min, got.DatabasePool)
		}
	}
}

func TestLoadPprofIsOffByDefaultAndAllowedInProduction(t *testing.T) {
	validEnvironment(t)
	if got, err := Load(); err != nil || got.Pprof {
		t.Fatalf("default pprof = %v, %v", got.Pprof, err)
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_PPROF", "enabled")
	if got, err := Load(); err != nil || !got.Pprof {
		t.Fatalf("enabled pprof = %v, %v", got.Pprof, err)
	}

	env := validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ENV", "production")
	if err := os.WriteFile(env.databaseURL, []byte("postgres://plainpost_sync_node:secret@postgres:5432/plainpost_sync_node?sslmode=verify-full&sslrootcert=/run/plainpost-public/postgres-ca.pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "node.tailnet.ts.net")
	t.Setenv("PLAINPOST_NODE_CLIENT_ADDR", "0.0.0.0:8080")
	t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", "https://node.tailnet.ts.net:18443")
	t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", "https://node.tailnet.ts.net:18443")
	t.Setenv("PLAINPOST_NODE_PPROF", "enabled")
	if got, err := Load(); err != nil || !got.Production || !got.Pprof {
		t.Fatalf("production pprof = %+v, %v", got.Pprof, err)
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_PPROF", "on")
	if _, err := Load(); err == nil {
		t.Fatal("PLAINPOST_NODE_PPROF=on accepted")
	}
}
