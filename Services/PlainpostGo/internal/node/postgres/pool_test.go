package postgres

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	nodeconfig "github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

func TestConfigurePoolAppliesTheProcessSizeOverTheURL(t *testing.T) {
	defer poolSize.Store(poolSize.Load())
	cfg, err := pgxpool.ParseConfig("postgres://node@127.0.0.1:1/node?pool_max_conns=3&pool_min_conns=2")
	if err != nil {
		t.Fatal(err)
	}
	poolSize.Store(nil)
	configurePool(cfg)
	if want := nodeconfig.DefaultDatabasePool(); cfg.MaxConns != want.MaxConns || cfg.MinConns != want.MinConns {
		t.Fatalf("default pool = %d/%d, want %+v", cfg.MaxConns, cfg.MinConns, want)
	}
	SetPoolSize(nodeconfig.DatabasePool{MaxConns: 40, MinConns: 5})
	configurePool(cfg)
	if cfg.MaxConns != 40 || cfg.MinConns != 5 {
		t.Fatalf("configured pool = %d/%d", cfg.MaxConns, cfg.MinConns)
	}
}

// metricValue is the value of the unlabelled metric name in metrics.
func metricValue(t *testing.T, metrics, name string) float64 {
	t.Helper()
	for _, line := range strings.Split(metrics, "\n") {
		if value, ok := strings.CutPrefix(line, name+" "); ok {
			parsed, err := strconv.ParseFloat(value, 64)
			if err != nil {
				t.Fatalf("%s = %q", name, value)
			}
			return parsed
		}
	}
	t.Fatalf("metrics lack %s:\n%s", name, metrics)
	return 0
}

// Every open repository's pool is in PoolMetrics until it closes.
func TestPoolMetricsCoverEveryOpenRepository(t *testing.T) {
	defer poolSize.Store(poolSize.Load())
	SetPoolSize(nodeconfig.DatabasePool{MaxConns: 7})
	before := string(PoolMetrics())
	// Pools connect lazily, so an unreachable address opens.
	first, err := OpenTenancy(context.Background(), "postgres://node@127.0.0.1:1/node", tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	second, err := OpenTenancy(context.Background(), "postgres://node@127.0.0.1:1/node", tenant.Single)
	if err != nil {
		t.Fatal(err)
	}
	open := string(PoolMetrics())
	if metricValue(t, open, "plainpost_node_db_pools") != metricValue(t, before, "plainpost_node_db_pools")+2 || metricValue(t, open, "plainpost_node_db_pool_max_conns") != metricValue(t, before, "plainpost_node_db_pool_max_conns")+14 {
		t.Fatalf("open pools not counted:\n%s", open)
	}
	for _, name := range []string{"plainpost_node_db_pool_total_conns", "plainpost_node_db_pool_acquires_total", "plainpost_node_db_pool_empty_acquires_total", "plainpost_node_db_pool_empty_acquire_wait_seconds_total", "plainpost_node_db_pool_acquire_seconds_total", "plainpost_node_db_pool_canceled_acquires_total", "plainpost_node_db_pool_new_conns_total"} {
		metricValue(t, open, name)
	}
	for _, state := range []string{"acquired", "idle", "constructing"} {
		if !strings.Contains(open, "\nplainpost_node_db_pool_conns{state=\""+state+"\"} ") {
			t.Fatalf("pool metrics lack the %s connections:\n%s", state, open)
		}
	}
	first.Close()
	second.Close()
	closed := string(PoolMetrics())
	if metricValue(t, closed, "plainpost_node_db_pools") != metricValue(t, before, "plainpost_node_db_pools") || metricValue(t, closed, "plainpost_node_db_pool_max_conns") != metricValue(t, before, "plainpost_node_db_pool_max_conns") {
		t.Fatalf("closed pools still counted:\n%s", closed)
	}
}

// Every pool gets the process's session timeouts as startup parameters, over
// the URL and alongside the production opener's search_path (PG-3).
func TestConfigurePoolAppliesTheProcessTimeouts(t *testing.T) {
	defer databaseTimeouts.Store(databaseTimeouts.Load())
	cfg, err := pgxpool.ParseConfig("postgres://node@127.0.0.1:1/node?statement_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	// As openProductionAuthority does before configurePool.
	cfg.ConnConfig.RuntimeParams = map[string]string{"search_path": productionNodeSearchPath}
	databaseTimeouts.Store(nil)
	configurePool(cfg)
	want := map[string]string{"search_path": productionNodeSearchPath, "statement_timeout": "60000ms", "lock_timeout": "10000ms", "idle_in_transaction_session_timeout": "60000ms"}
	for name, value := range want {
		if cfg.ConnConfig.RuntimeParams[name] != value {
			t.Fatalf("default params = %v, want %v", cfg.ConnConfig.RuntimeParams, want)
		}
	}
	SetDatabaseTimeouts(nodeconfig.DatabaseTimeouts{Statement: 1500 * time.Millisecond, Lock: 0, IdleInTransaction: 2 * time.Minute})
	configurePool(cfg)
	if got := cfg.ConnConfig.RuntimeParams; got["statement_timeout"] != "1500ms" || got["lock_timeout"] != "0" || got["idle_in_transaction_session_timeout"] != "120000ms" || got["search_path"] != productionNodeSearchPath {
		t.Fatalf("configured params = %v", got)
	}
}
