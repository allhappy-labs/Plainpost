#!/usr/bin/env bash
# Sync Node bench: one multi-tenant Node on Deploy/bench/compose.bench.yml, a provisioned tenant
# population (plainpost-loadgen) and measured scenarios. Deploy/bench/README.md has the details.
#
#   Scripts/bench-node.sh up [--restart-fake] [--node-cpus N] [--node-mem 8g] [--pg-cpus N] [--pg-mem 4g]
#                            [--db-max-conns N] [--db-min-conns N]
#                            build, set up the bench root once, (re)start the stack; the limits stick
#   Scripts/bench-node.sh provision [loadgen provision flags]   e.g. -tenants 50 -devices 1
#   Scripts/bench-node.sh run <idle|active> [loadgen run flags] e.g. -duration 5m -inject-rate 1
#   Scripts/bench-node.sh status | down | purge
#
# Environment: BENCH_ROOT (default ~/plainpost-bench, kept across runs: PKI, secrets, Node data,
# the population), BENCH_NODE_CPUS/BENCH_NODE_MEM (4, 8g), BENCH_PG_CPUS/BENCH_PG_MEM (4, 4g),
# BENCH_NODE_DB_MAX_CONNS/BENCH_NODE_DB_MIN_CONNS (the Node's default pool; the up flags set these
# and keep them in $BENCH_ROOT/limits.env),
# BENCH_SEED_MESSAGES (500), BENCH_CELL_CAPACITY (10000), BENCH_STATS_INTERVAL (5 s),
# BENCH_PROFILE_SECONDS (30), GO (go, else ~/sdk/go/bin/go). A second stack beside the first:
# BENCH_PROJECT (compose project, plainpost-bench) with its own BENCH_ROOT and host ports
# BENCH_EDGE_PORT (18443), BENCH_METRICS_PORT (19090), BENCH_FAKE_CONTROL_PORT (18025), BENCH_PG_PORT (15432), BENCH_NET_OCTET (48: 10.230.48.0/24). Each run writes
# $BENCH_ROOT/results/<UTC time>-<scenario>/ with summary.json and summary.md.
set -euo pipefail

repo="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
bench="$repo/Deploy/bench"
root="${BENCH_ROOT:-$HOME/plainpost-bench}"
project="${BENCH_PROJECT:-plainpost-bench}"
edge_port="${BENCH_EDGE_PORT:-18443}"
metrics_port="${BENCH_METRICS_PORT:-19090}"
fake_port="${BENCH_FAKE_CONTROL_PORT:-18025}"
go="${GO:-$(command -v go || echo "$HOME/sdk/go/bin/go")}"
# The limits the last `up` set (its flags), for every later compose call; the environment wins.
if [ -f "$root/limits.env" ]; then
  while IFS='=' read -r key value; do
    [[ "$key" =~ ^BENCH_[A-Z_]+$ ]] && [ -z "${!key+set}" ] && export "$key=$value"
  done <"$root/limits.env"
fi

die() {
  echo "bench-node: $*" >&2
  exit 1
}
compose() {
  docker compose -p "$project" --env-file "$root/compose.env" -f "$bench/compose.bench.yml" "$@"
}
psql_node() { # <sql>: one psql call as the superuser, unaligned output
  # The postgres database: pg_stat_statements lives there, out of the Node's schema (whose
  # migration owns every object in it), and sees every database's statements.
  compose exec -T postgres psql -U postgres -d postgres -At -v ON_ERROR_STOP=1 -c "$1"
}

build() {
  local arch
  arch="$(docker version --format '{{.Server.Arch}}')"
  mkdir -p "$root/bin/linux" "$root/bin/host"
  (cd "$repo/Services/PlainpostGo" &&
    for cmd in plainpost-sync-node plainpost-provider-fake; do
      CGO_ENABLED=0 GOOS=linux GOARCH="$arch" "$go" build -trimpath -ldflags='-s -w' -o "$root/bin/linux/$cmd" "./cmd/$cmd"
    done &&
    "$go" build -trimpath -o "$root/bin/host/plainpost-loadgen" ./cmd/plainpost-loadgen)
  (cd "$repo/Services/PlainpostHosted" &&
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" "$go" build -trimpath -ldflags='-s -w' -o "$root/bin/linux/plainpost-sync-control" ./cmd/plainpost-sync-control)
  chmod 0700 "$root/bin/linux"/* "$root/bin/host"/*
}

# The bench root's PKI and secrets, made once (staging's shape, Scripts/test-hosted-staging.sh,
# with year-long certificates so a population outlives many runs).
setup_root() {
  [ -f "$root/compose.env" ] && return 0
  echo "bench-node: setting up $root"
  local pki="$root/pki" public="$root/public" secrets="$root/secrets"
  mkdir -p "$pki" "$public" "$root/canary" "$root/attachments" "$root/clock" "$root/openbao/data" \
    "$root/node-data/node-1" "$root/node-data/migrate" "$root/results" "$root/loadgen" \
    "$secrets/node" "$secrets/node-migrate" "$secrets/sync-control" "$secrets/sync-control-db" \
    "$secrets/sync-control-migrate-db" "$secrets/edge" "$secrets/postgres" "$secrets/openbao-tls" \
    "$secrets/openbao/node" "$secrets/openbao/sync-control" "$secrets/openbao/observer" "$secrets/fake-mail"
  chmod 0700 "$root"
  make_ca() {
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 365 \
      -subj "/CN=Plainpost bench $1 CA" -addext basicConstraints=critical,CA:TRUE \
      -addext keyUsage=critical,keyCertSign,cRLSign -keyout "$pki/$1-ca.key" -out "$pki/$1-ca.pem" 2>/dev/null
  }
  make_cert() { # <ca> <cert out> <key out> <cn> <eku> [san...]
    local ca="$1" crt="$2" key="$3" cn="$4" eku="$5" sans=""
    shift 5
    local san
    for san in "$@"; do sans="${sans:+$sans,}$san"; done
    {
      echo "basicConstraints = critical,CA:FALSE"
      echo "keyUsage = critical,digitalSignature"
      echo "extendedKeyUsage = $eku"
      echo "subjectKeyIdentifier = hash"
      echo "authorityKeyIdentifier = keyid"
      [ -z "$sans" ] || echo "subjectAltName = $sans"
    } >"$pki/leaf.ext"
    openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$cn" \
      -keyout "$key" -out "$pki/leaf.csr" 2>/dev/null
    openssl x509 -req -days 365 -in "$pki/leaf.csr" -CA "$pki/$ca-ca.pem" -CAkey "$pki/$ca-ca.key" \
      -set_serial "0x$(openssl rand -hex 16)" -extfile "$pki/leaf.ext" -out "$crt" 2>/dev/null
    rm -f "$pki/leaf.csr" "$pki/leaf.ext"
  }
  for ca in public admin cell internal; do
    make_ca "$ca"
    cp "$pki/$ca-ca.pem" "$public/$ca-ca.pem"
  done
  cat >"$pki/admin-crl.cnf" <<EOF
[ca]
default_ca = admin
[admin]
database = $pki/admin-crl-index.txt
crlnumber = $pki/admin-crl-number
certificate = $pki/admin-ca.pem
private_key = $pki/admin-ca.key
default_md = sha256
default_crl_days = 365
EOF
  : >"$pki/admin-crl-index.txt"
  echo 01 >"$pki/admin-crl-number"
  openssl ca -gencrl -config "$pki/admin-crl.cnf" -out "$public/admin-crl.pem" 2>/dev/null
  cp "$pki/public-ca.pem" "$public/postgres-ca.pem"
  make_cert public "$pki/edge.crt" "$pki/edge.key" edge serverAuth 'DNS:*.eu.sync.plainpost.dev' DNS:api.plainpost.dev
  cat "$pki/edge.crt" "$pki/edge.key" >"$secrets/edge/edge.pem"
  make_cert public "$secrets/node/client.crt" "$secrets/node/client.key" cell-eu1.eu.sync.plainpost.dev serverAuth \
    DNS:cell-eu1.eu.sync.plainpost.dev 'DNS:*.eu.sync.plainpost.dev'
  make_cert public "$secrets/postgres/server.crt" "$secrets/postgres/server.key" postgres serverAuth DNS:postgres DNS:localhost IP:127.0.0.1
  make_cert public "$secrets/openbao-tls/cert.pem" "$secrets/openbao-tls/key.pem" openbao serverAuth DNS:openbao DNS:localhost IP:127.0.0.1
  cp "$pki/public-ca.pem" "$secrets/openbao-tls/ca.pem"
  make_cert public "$secrets/fake-mail/tls.crt" "$secrets/fake-mail/tls.key" mail serverAuth DNS:mail.bench.plainpost.test
  make_cert internal "$secrets/sync-control/internal.crt" "$secrets/sync-control/internal.key" sync-control serverAuth DNS:sync-control
  make_cert internal "$secrets/node/admin.crt" "$secrets/node/admin.key" node-admin serverAuth DNS:node-1
  make_cert admin "$secrets/sync-control/admin-client.crt" "$secrets/sync-control/admin-client.key" sync-control clientAuth
  make_cert cell "$secrets/node/cell.crt" "$secrets/node/cell.key" cell serverAuth,clientAuth DNS:node-1
  openssl rand -hex 24 >"$secrets/postgres/superuser-password"
  for role in plainpost_node_migrator plainpost_sync_node plainpost_central plainpost_sync_control_migrator plainpost_sync_control; do
    openssl rand -hex 24 >"$secrets/postgres/$role-password"
  done
  pg_url() { # <role> <database>
    printf 'postgres://%s:%s@postgres:5432/%s?sslmode=verify-full&sslrootcert=/run/plainpost-public/postgres-ca.pem\n' \
      "$1" "$(cat "$secrets/postgres/$1-password")" "$2"
  }
  pg_url plainpost_sync_node plainpost_sync_node >"$secrets/node/database-url"
  pg_url plainpost_node_migrator plainpost_sync_node >"$secrets/node-migrate/database-url"
  pg_url plainpost_sync_control plainpost_sync_control >"$secrets/sync-control-db/database-url"
  pg_url plainpost_sync_control_migrator plainpost_sync_control >"$secrets/sync-control-migrate-db/database-url"
  # The account fixtures the Node checks Central's manifests with (Central itself is not run).
  (cd "$repo/Services/PlainpostGo" && "$go" run ./cmd/plainpost-acceptance-artifacts -output "$pki/artifacts" \
    -fixtures "$repo/Protocol/account-v1/fixtures" -clock "$(date -u +%Y-%m-%dT%H:%M:%SZ)") >/dev/null
  cp "$pki/artifacts/account-root-public.txt" "$public/account-offline-root.pub"
  cp "$pki/artifacts/account-manifest.json" "$public/account-manifest.json"
  local root_key_id
  root_key_id="$(jq -r .current.rootKeyID "$public/account-manifest.json")"
  [[ "$root_key_id" =~ ^[A-Za-z0-9._-]+$ ]] || die "the account manifest has no current.rootKeyID"
  openssl rand -hex 16 >"$secrets/fake-mail/password"
  : >"$root/clock/offset"
  find "$root" -type f -exec chmod 0600 {} +
  # The Node refuses an attachment or data directory that is not 0700.
  find "$root" -type d -exec chmod 0700 {} +
  {
    echo "BENCH_ROOT=$root"
    echo "BENCH_UID=$(id -u)"
    echo "BENCH_GID=$(id -g)"
    echo "BENCH_ROOT_KEY_ID=$root_key_id"
  } >"$root/compose.env"
}

cmd_up() {
  local restart_fake=0
  while [ $# -gt 0 ]; do
    case "$1" in
      --restart-fake) restart_fake=1 ;;
      --node-cpus) BENCH_NODE_CPUS="$2" && shift ;;
      --node-mem) BENCH_NODE_MEM="$2" && shift ;;
      --pg-cpus) BENCH_PG_CPUS="$2" && shift ;;
      --pg-mem) BENCH_PG_MEM="$2" && shift ;;
      --db-max-conns) BENCH_NODE_DB_MAX_CONNS="$2" && shift ;;
      --db-min-conns) BENCH_NODE_DB_MIN_CONNS="$2" && shift ;;
      *) die "up: unknown flag $1" ;;
    esac
    shift
  done
  setup_root
  {
    echo "BENCH_NODE_CPUS=${BENCH_NODE_CPUS:-4}"
    echo "BENCH_NODE_MEM=${BENCH_NODE_MEM:-8g}"
    echo "BENCH_PG_CPUS=${BENCH_PG_CPUS:-4}"
    echo "BENCH_PG_MEM=${BENCH_PG_MEM:-4g}"
    echo "BENCH_NODE_DB_MAX_CONNS=${BENCH_NODE_DB_MAX_CONNS:-}"
    echo "BENCH_NODE_DB_MIN_CONNS=${BENCH_NODE_DB_MIN_CONNS:-}"
  } >"$root/limits.env"
  export BENCH_NODE_CPUS BENCH_NODE_MEM BENCH_PG_CPUS BENCH_PG_MEM BENCH_NODE_DB_MAX_CONNS BENCH_NODE_DB_MIN_CONNS
  build
  [ -f "$root/node.env" ] || : >"$root/node.env"
  compose up -d --wait --wait-timeout 300 --quiet-pull --remove-orphans
  # The binaries are bind-mounted: a running process keeps the old one. The Node and Sync Control
  # always restart onto the new build (tenants re-lease in seconds). The fake only on request: it
  # keeps the population's mail in memory, and a new process gives every mailbox a new
  # UIDVALIDITY, so every tenant syncs from scratch again.
  local restart=(node-1 sync-control)
  [ "$restart_fake" = 1 ] && restart+=(fake-mail)
  compose up -d --wait --wait-timeout 300 --force-recreate --no-deps "${restart[@]}"
  psql_node "CREATE EXTENSION IF NOT EXISTS pg_stat_statements" >/dev/null
  if [ ! -f "$root/cell-added" ]; then
    compose exec -T sync-control /plainpost-sync-control operations cell-add --name eu-1 --region eu \
      --admin-url https://node-1:9444 --tenant-domain eu.sync.plainpost.dev --transit-mount transit \
      --capacity "${BENCH_CELL_CAPACITY:-10000}" >"$root/cell-added"
  fi
  cmd_status
}

loadgen_common() {
  echo -state "$root/loadgen/state.json" -dial "127.0.0.1:$edge_port" -ca-file "$root/public/public-ca.pem"
}

cmd_provision() {
  local create
  create="docker compose -p $project --env-file $root/compose.env -f $bench/compose.bench.yml exec -T sync-control"
  create="$create /plainpost-sync-control operations canary-tenant-create --name {name} --out {out}"
  # shellcheck disable=SC2046
  "$root/bin/host/plainpost-loadgen" provision $(loadgen_common) -create-command "$create" \
    -bootstrap-dir "$root/canary" -password-file "$root/secrets/fake-mail/password" \
    -fake-control "http://127.0.0.1:$fake_port" "$@"
}

cmd_run() {
  local scenario="${1:-}"
  [ "$scenario" = idle ] || [ "$scenario" = active ] || die "run needs a scenario: idle or active"
  shift
  local out
  out="$root/results/$(date -u +%Y%m%dT%H%M%SZ)-$scenario"
  mkdir -p "$out"
  local interval="${BENCH_STATS_INTERVAL:-5}"
  local metrics="http://127.0.0.1:$metrics_port"
  {
    echo "commit=$(cat "$repo/.bench-commit" 2>/dev/null || git -C "$repo" rev-parse HEAD 2>/dev/null || echo unknown)"
    # The limits the containers run with (an `up` with other BENCH_* values changes them).
    local service
    for service in node-1 postgres; do
      docker inspect --format "$service cpus={{.HostConfig.NanoCpus}} mem={{.HostConfig.Memory}}" "$(compose ps -q "$service")" |
        awk '{ split($2, c, "="); split($3, m, "="); printf "%s cpus=%g mem=%dMiB ", $1, c[2] / 1e9, m[2] / 1048576 }'
    done
    echo
    echo "args=$*"
    echo "node.env:"
    cat "$root/node.env"
  } >"$out/run.txt"
  # Before: statement counters reset, database counters and the Node's metrics read.
  psql_node "SELECT pg_stat_statements_reset()" >/dev/null
  pg_database() {
    psql_node "SELECT json_build_object('at', extract(epoch from now()), 'xact_commit', xact_commit, 'xact_rollback', xact_rollback,
      'tup_returned', tup_returned, 'tup_fetched', tup_fetched, 'tup_inserted', tup_inserted, 'tup_updated', tup_updated,
      'tup_deleted', tup_deleted, 'blks_read', blks_read, 'blks_hit', blks_hit)
      FROM pg_stat_database WHERE datname = 'plainpost_sync_node'"
  }
  pg_database >"$out/pg-database-start.json"
  curl -fsS "$metrics/metrics" >"$out/metrics-start.txt" 2>/dev/null || echo "bench-node: no /metrics at $metrics" >&2
  # During: container CPU and memory, PostgreSQL connections, the Node's metrics.
  local containers
  containers="$(compose ps -q node-1 postgres fake-mail edge openbao sync-control | tr '\n' ' ')"
  (
    while :; do
      # shellcheck disable=SC2086
      docker stats --no-stream --format '{{json .}}' $containers |
        jq -c --arg t "$(date +%s)" '{t: ($t | tonumber), name: .Name, cpu: .CPUPerc, mem: .MemUsage}' || true
      sleep "$interval"
    done
  ) >"$out/docker-stats.jsonl" 2>/dev/null &
  local stats_pid=$!
  (
    while :; do
      psql_node "SELECT json_build_object('t', extract(epoch from now())::bigint, 'states',
        (SELECT json_object_agg(coalesce(state, 'none'), n) FROM (SELECT state, count(*) AS n FROM pg_stat_activity
         WHERE datname = 'plainpost_sync_node' GROUP BY state) s))" || true
      sleep 10
    done
  ) >"$out/pg-activity.jsonl" 2>/dev/null &
  local activity_pid=$!
  (
    while sleep 30; do
      curl -fsS "$metrics/metrics" >"$out/metrics-$(date +%s).txt" 2>/dev/null || true
    done
  ) &
  local scrape_pid=$!
  # A CPU profile from the middle of the window, if the Node serves pprof on its metrics listener.
  local ramp_seconds=30 duration_seconds=300 arg previous=""
  for arg in "$@"; do
    case "$previous" in
      -ramp) ramp_seconds="$(duration_seconds "$arg")" ;;
      -duration) duration_seconds="$(duration_seconds "$arg")" ;;
    esac
    previous="$arg"
  done
  local profile_seconds="${BENCH_PROFILE_SECONDS:-30}"
  (
    sleep $((ramp_seconds + 2 + duration_seconds / 2 - profile_seconds / 2))
    curl -fsS -o "$out/cpu.pprof" "$metrics/debug/pprof/profile?seconds=$profile_seconds" 2>/dev/null || rm -f "$out/cpu.pprof"
    # Heap and goroutines right after, still inside the window.
    curl -fsS -o "$out/heap.pprof" "$metrics/debug/pprof/heap" 2>/dev/null || rm -f "$out/heap.pprof"
    curl -fsS -o "$out/goroutines.txt" "$metrics/debug/pprof/goroutine?debug=1" 2>/dev/null || rm -f "$out/goroutines.txt"
  ) &
  local profile_pid=$!
  local status=0
  # shellcheck disable=SC2046
  "$root/bin/host/plainpost-loadgen" run $(loadgen_common) -scenario "$scenario" \
    -fake-control "http://127.0.0.1:$fake_port" -out "$out/loadgen.json" "$@" 2>&1 | tee "$out/loadgen.log" || status=$?
  kill "$stats_pid" "$activity_pid" "$scrape_pid" 2>/dev/null || true
  wait "$profile_pid" 2>/dev/null || true
  # After: database counters, the top statements, the Node's metrics and heap.
  pg_database >"$out/pg-database-end.json"
  pg_statements() { # <order by>: the top 25 statements on the Node database
    psql_node "SELECT coalesce(json_agg(s), '[]') FROM (SELECT calls, round(total_exec_time::numeric, 1) AS total_ms,
      round(mean_exec_time::numeric, 3) AS mean_ms, rows, shared_blks_hit, shared_blks_read, left(regexp_replace(query, '\s+', ' ', 'g'), 300) AS query
      FROM pg_stat_statements WHERE dbid = (SELECT oid FROM pg_database WHERE datname = 'plainpost_sync_node')
      ORDER BY $1 DESC LIMIT 25) s"
  }
  pg_statements total_exec_time >"$out/pg-statements.json"
  pg_statements calls >"$out/pg-statements-calls.json"
  psql_node "SELECT json_build_object('calls', sum(calls), 'total_ms', round(sum(total_exec_time)::numeric, 1)) FROM pg_stat_statements
    WHERE dbid = (SELECT oid FROM pg_database WHERE datname = 'plainpost_sync_node')" >"$out/pg-statements-total.json"
  curl -fsS "$metrics/metrics" >"$out/metrics-end.txt" 2>/dev/null || true
  # The profiles' top functions, read by the summary.
  if [ -f "$out/cpu.pprof" ]; then
    "$go" tool pprof -top -nodecount=30 "$root/bin/linux/plainpost-sync-node" "$out/cpu.pprof" >"$out/cpu-top.txt" 2>/dev/null || true
    "$go" tool pprof -top -cum -nodecount=40 "$root/bin/linux/plainpost-sync-node" "$out/cpu.pprof" >"$out/cpu-top-cum.txt" 2>/dev/null || true
  fi
  if [ -f "$out/heap.pprof" ]; then
    "$go" tool pprof -top -sample_index=inuse_space -nodecount=20 "$root/bin/linux/plainpost-sync-node" "$out/heap.pprof" >"$out/heap-top.txt" 2>/dev/null || true
  fi
  compose logs --no-color --since 15m node-1 >"$out/node.log" 2>&1 || true
  [ "$status" -eq 0 ] || die "the load generator failed (exit $status); see $out/loadgen.log"
  python3 -I "$bench/summarize.py" "$out" "$root/loadgen/state.json"
}

# duration_seconds turns a Go duration (90s, 5m, 1h) into whole seconds.
duration_seconds() {
  case "$1" in
    *h) echo $((${1%h} * 3600)) ;;
    *m) echo $((${1%m} * 60)) ;;
    *s) echo "${1%s}" ;;
    *) echo "$1" ;;
  esac
}

cmd_status() {
  compose ps --format 'table {{.Service}}\t{{.State}}\t{{.Status}}'
  echo "bench root: $root; edge 127.0.0.1:$edge_port; Node metrics $metrics_port; fake control $fake_port"
  if [ -f "$root/loadgen/state.json" ]; then
    jq -r '"population: \(.tenants | length) tenants, \([.tenants[] | select(.syncedAt)] | length) synced"' "$root/loadgen/state.json"
  fi
}

case "${1:-}" in
  up) shift && cmd_up "$@" ;;
  provision) shift && cmd_provision "$@" ;;
  run) shift && cmd_run "$@" ;;
  status) cmd_status ;;
  down) compose down ;;
  purge)
    # The stack, its PostgreSQL volume and the whole bench root (population included).
    compose down -v
    rm -rf "$root"
    ;;
  *) sed -n '2,18p' "$0" >&2 && exit 2 ;;
esac
