package postgres

import (
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	nodeconfig "github.com/allhappy-labs/plainpost/services/internal/node/config"
)

// poolSize is the size every pool the process opens from now on gets; nil
// means nodeconfig.DefaultDatabasePool.
var poolSize atomic.Pointer[nodeconfig.DatabasePool]

// SetPoolSize sets the size of every pool opened after it (the process's
// PLAINPOST_NODE_DATABASE_MAX_CONNS and _MIN_CONNS). The serving process
// calls it once, before it opens its repository.
func SetPoolSize(size nodeconfig.DatabasePool) { poolSize.Store(&size) }

// processPoolSize is the size SetPoolSize set, else the default.
func processPoolSize() nodeconfig.DatabasePool {
	if configured := poolSize.Load(); configured != nil {
		return *configured
	}
	return nodeconfig.DefaultDatabasePool()
}

// databaseTimeouts are the session timeouts every pool the process opens from
// now on gets; nil means nodeconfig.DefaultDatabaseTimeouts.
var databaseTimeouts atomic.Pointer[nodeconfig.DatabaseTimeouts]

// SetDatabaseTimeouts sets the session timeouts of every pool opened after it,
// and the lock wait of every later migration (the process's
// PLAINPOST_NODE_DATABASE_*_TIMEOUT and PLAINPOST_NODE_MIGRATION_LOCK_TIMEOUT).
// A process calls it once, before it opens its repository; one that never
// does gets the defaults.
func SetDatabaseTimeouts(timeouts nodeconfig.DatabaseTimeouts) { databaseTimeouts.Store(&timeouts) }

// processDatabaseTimeouts is what SetDatabaseTimeouts set, else the defaults.
func processDatabaseTimeouts() nodeconfig.DatabaseTimeouts {
	if configured := databaseTimeouts.Load(); configured != nil {
		return *configured
	}
	return nodeconfig.DefaultDatabaseTimeouts()
}

// postgresDuration spells d as a PostgreSQL time setting: whole
// milliseconds, "0" for off.
func postgresDuration(d time.Duration) string {
	if d <= 0 {
		return "0"
	}
	return strconv.FormatInt(d.Milliseconds(), 10) + "ms"
}

// sessionTimeoutParams are the startup parameters that give a pooled
// connection the process's session timeouts.
func sessionTimeoutParams() map[string]string {
	timeouts := processDatabaseTimeouts()
	return map[string]string{
		"statement_timeout":                   postgresDuration(timeouts.Statement),
		"lock_timeout":                        postgresDuration(timeouts.Lock),
		"idle_in_transaction_session_timeout": postgresDuration(timeouts.IdleInTransaction),
	}
}

// openRepositories is every Repository with a pool that is not closed, for
// PoolMetrics.
var openRepositories = struct {
	sync.Mutex
	repositories map[*Repository]struct{}
}{repositories: map[*Repository]struct{}{}}

func trackRepository(repository *Repository) {
	openRepositories.Lock()
	openRepositories.repositories[repository] = struct{}{}
	openRepositories.Unlock()
}

func untrackRepository(repository *Repository) {
	openRepositories.Lock()
	delete(openRepositories.repositories, repository)
	openRepositories.Unlock()
}

// PoolMetrics is the connection pool state of every open repository,
// summed, then the tenant snapshots' (tenantSnapshotMetrics), in Prometheus
// text format. Acquire waits that found no idle
// connection (empty acquires) and their wait time show a pool that is too
// small; canceled acquires are requests that gave up waiting.
func PoolMetrics() []byte {
	var sum struct {
		pools                                                             int
		maxConns, totalConns, acquiredConns, idleConns, constructingConns int64
		acquireCount, emptyAcquireCount, canceledAcquireCount, newConns   int64
		acquireSeconds, emptyAcquireWaitSeconds                           float64
	}
	openRepositories.Lock()
	for repository := range openRepositories.repositories {
		stat := repository.poolStat()
		sum.pools++
		sum.maxConns += int64(stat.MaxConns())
		sum.totalConns += int64(stat.TotalConns())
		sum.acquiredConns += int64(stat.AcquiredConns())
		sum.idleConns += int64(stat.IdleConns())
		sum.constructingConns += int64(stat.ConstructingConns())
		sum.acquireCount += stat.AcquireCount()
		sum.emptyAcquireCount += stat.EmptyAcquireCount()
		sum.canceledAcquireCount += stat.CanceledAcquireCount()
		sum.newConns += stat.NewConnsCount()
		sum.acquireSeconds += stat.AcquireDuration().Seconds()
		sum.emptyAcquireWaitSeconds += stat.EmptyAcquireWaitTime().Seconds()
	}
	openRepositories.Unlock()
	metrics := fmt.Appendf(nil, ""+
		"# HELP plainpost_node_db_pools Open PostgreSQL connection pools.\n# TYPE plainpost_node_db_pools gauge\nplainpost_node_db_pools %d\n"+
		"# HELP plainpost_node_db_pool_max_conns Connections the pools may open.\n# TYPE plainpost_node_db_pool_max_conns gauge\nplainpost_node_db_pool_max_conns %d\n"+
		"# HELP plainpost_node_db_pool_conns Open connections, by state.\n# TYPE plainpost_node_db_pool_conns gauge\n"+
		"plainpost_node_db_pool_conns{state=\"acquired\"} %d\nplainpost_node_db_pool_conns{state=\"idle\"} %d\nplainpost_node_db_pool_conns{state=\"constructing\"} %d\n"+
		"# HELP plainpost_node_db_pool_total_conns Open connections.\n# TYPE plainpost_node_db_pool_total_conns gauge\nplainpost_node_db_pool_total_conns %d\n"+
		"# HELP plainpost_node_db_pool_acquires_total Connection acquires that succeeded.\n# TYPE plainpost_node_db_pool_acquires_total counter\nplainpost_node_db_pool_acquires_total %d\n"+
		"# HELP plainpost_node_db_pool_acquire_seconds_total Time spent in successful acquires.\n# TYPE plainpost_node_db_pool_acquire_seconds_total counter\nplainpost_node_db_pool_acquire_seconds_total %s\n"+
		"# HELP plainpost_node_db_pool_empty_acquires_total Successful acquires that had to wait for a connection.\n# TYPE plainpost_node_db_pool_empty_acquires_total counter\nplainpost_node_db_pool_empty_acquires_total %d\n"+
		"# HELP plainpost_node_db_pool_empty_acquire_wait_seconds_total Time empty acquires waited for a connection.\n# TYPE plainpost_node_db_pool_empty_acquire_wait_seconds_total counter\nplainpost_node_db_pool_empty_acquire_wait_seconds_total %s\n"+
		"# HELP plainpost_node_db_pool_canceled_acquires_total Acquires canceled by their caller.\n# TYPE plainpost_node_db_pool_canceled_acquires_total counter\nplainpost_node_db_pool_canceled_acquires_total %d\n"+
		"# HELP plainpost_node_db_pool_new_conns_total Connections opened.\n# TYPE plainpost_node_db_pool_new_conns_total counter\nplainpost_node_db_pool_new_conns_total %d\n",
		sum.pools, sum.maxConns,
		sum.acquiredConns, sum.idleConns, sum.constructingConns, sum.totalConns,
		sum.acquireCount, formatSeconds(sum.acquireSeconds),
		sum.emptyAcquireCount, formatSeconds(sum.emptyAcquireWaitSeconds),
		sum.canceledAcquireCount, sum.newConns)
	return append(metrics, tenantSnapshotMetrics()...)
}

func formatSeconds(value float64) string { return fmt.Sprintf("%g", value) }
