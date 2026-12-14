#!/usr/bin/env bash
# Central bench: one plainpost-api with PostgreSQL 18 and a fake APNs on Deploy/bench/central/compose.yml,
# a population of links (plainpost-central-bench setup) and measured scenarios. Deploy/bench/central/README.md
# has the details.
#
#   Scripts/bench-central.sh up [--central-cpus N] [--pg-cpus N] [--loader-cpus N] [--db-max-conns N]
#                               [--apns-latency 50ms] [--apns-jitter 0.5]
#                               build, set up the bench root once, (re)start the stack; the limits stick
#   Scripts/bench-central.sh setup [loader setup flags]           e.g. -links 2000 -devices 2
#   Scripts/bench-central.sh run <relay|credentials|links|signin> [loader flags]
#                               e.g. run relay -concurrency 64 -duration 2m
#   Scripts/bench-central.sh growth | status | down | purge
#
# Environment: BENCH_ROOT (default ~/plainpost-central-bench), BENCH_LOCK (~/bench.lock: every `run` holds
# it, as the Node benches do), BENCH_PROFILE_SECONDS (30: the CPU profile taken mid-run), GO (go, else
# ~/sdk/go/bin/go). Each run writes $BENCH_ROOT/results/<UTC time>-<scenario>/: loader.txt and
# summary.jsonl (the loader), cpu.pprof and cpu-top.txt (Central), pg-statements.txt
# (pg_stat_statements), growth.txt (row counts after the run) and docker-stats.txt.
set -euo pipefail

repo="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
bench="$repo/Deploy/bench/central"
root="${BENCH_ROOT:-$HOME/plainpost-central-bench}"
project=plainpost-bench-central
lock="${BENCH_LOCK:-$HOME/bench.lock}"
go="${GO:-$(command -v go || echo "$HOME/sdk/go/bin/go")}"
if [ -f "$root/limits.env" ]; then
  while IFS='=' read -r key value; do
    [[ "$key" =~ ^BENCH_[A-Z_]+$ ]] && [ -z "${!key+set}" ] && export "$key=$value"
  done <"$root/limits.env"
fi

die() {
  echo "bench-central: $*" >&2
  exit 1
}
compose() {
  docker compose -p "$project" --env-file "$root/compose.env" -f "$bench/compose.yml" "$@"
}
psql_central() { # <sql>: one psql call as the superuser, unaligned output
  compose exec -T postgres psql -U plainpost -d plainpost_central -At -v ON_ERROR_STOP=1 -c "$1"
}

build() {
  local arch
  arch="$(docker version --format '{{.Server.Arch}}')"
  mkdir -p "$root/bin"
  (cd "$repo/Services/PlainpostHosted" &&
    for cmd in plainpost-api plainpost-central-bench; do
      CGO_ENABLED=0 GOOS=linux GOARCH="$arch" "$go" build -trimpath -o "$root/bin/$cmd" "./cmd/$cmd"
    done)
  chmod 0700 "$root/bin"/*
}

# The bench root's keys, made once: the account fixtures (offline root, manifest, pagination
# keys, identity pepper; the pepper is also the acceptance Apple verifier's secret), a throwaway
# APNs signing key and token keyring, and the fake APNs's TLS certificate.
setup_root() {
  [ -f "$root/compose.env" ] && return 0
  echo "bench-central: setting up $root"
  local pki="$root/pki" public="$root/public" secrets="$root/secrets"
  mkdir -p "$pki" "$public" "$secrets" "$root/state" "$root/results"
  chmod 0700 "$root"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 365 \
    -subj "/CN=Plainpost central bench CA" -addext basicConstraints=critical,CA:TRUE \
    -addext keyUsage=critical,keyCertSign,cRLSign -keyout "$pki/ca.key" -out "$public/ca.pem" 2>/dev/null
  printf '%s\n' "basicConstraints = critical,CA:FALSE" "keyUsage = critical,digitalSignature" \
    "extendedKeyUsage = serverAuth" "subjectAltName = DNS:apns" >"$pki/leaf.ext"
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=apns" \
    -keyout "$secrets/apns-tls.key" -out "$pki/leaf.csr" 2>/dev/null
  openssl x509 -req -days 365 -in "$pki/leaf.csr" -CA "$public/ca.pem" -CAkey "$pki/ca.key" \
    -set_serial "0x$(openssl rand -hex 16)" -extfile "$pki/leaf.ext" -out "$public/apns.crt" 2>/dev/null
  rm -f "$pki/leaf.csr" "$pki/leaf.ext"
  (cd "$repo/Services/PlainpostGo" && "$go" run ./cmd/plainpost-acceptance-artifacts -output "$pki/artifacts" \
    -fixtures "$repo/Protocol/account-v1/fixtures" -clock "$(date -u +%Y-%m-%dT%H:%M:%SZ)") >/dev/null
  cp "$pki/artifacts/account-root-public.txt" "$public/account-offline-root.pub"
  cp "$pki/artifacts/account-manifest.json" "$public/account-manifest.json"
  cp "$pki/artifacts/account-pagination-ring.json" "$secrets/account-pagination-keys.json"
  cp "$pki/artifacts/identity-pepper" "$secrets/account-identity-pepper"
  local root_key_id
  root_key_id="$(jq -r .current.rootKeyID "$public/account-manifest.json")"
  [[ "$root_key_id" =~ ^[A-Za-z0-9._-]+$ ]] || die "the account manifest has no current.rootKeyID"
  printf '1:%s\n' "$(openssl rand -base64 32 | tr -d '=\n')" >"$secrets/notification-token-keyring"
  openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$secrets/apns-signing-key.p8" 2>/dev/null
  find "$root" -type f -exec chmod 0600 {} +
  find "$root" -type d -exec chmod 0700 {} +
  {
    echo "BENCH_ROOT=$root"
    echo "BENCH_UID=$(id -u)"
    echo "BENCH_GID=$(id -g)"
    echo "BENCH_ROOT_KEY_ID=$root_key_id"
  } >"$root/compose.env"
}

cmd_up() {
  local limits=()
  while [ $# -gt 0 ]; do
    case "$1" in
      --central-cpus) limits+=("BENCH_CENTRAL_CPUS=$2") ;;
      --pg-cpus) limits+=("BENCH_PG_CPUS=$2") ;;
      --loader-cpus) limits+=("BENCH_LOADER_CPUS=$2") ;;
      --db-max-conns) limits+=("BENCH_CENTRAL_DB_MAX_CONNS=$2") ;;
      --apns-latency) limits+=("BENCH_APNS_LATENCY=$2") ;;
      --apns-jitter) limits+=("BENCH_APNS_JITTER=$2") ;;
      *) die "up: unknown flag $1" ;;
    esac
    shift 2
  done
  mkdir -p "$root"
  if [ ${#limits[@]} -gt 0 ]; then
    touch "$root/limits.env"
    local entry key
    for entry in "${limits[@]}"; do
      key="${entry%%=*}"
      grep -v "^$key=" "$root/limits.env" >"$root/limits.env.tmp" || true
      echo "$entry" >>"$root/limits.env.tmp"
      mv "$root/limits.env.tmp" "$root/limits.env"
      export "${entry?}"
    done
  fi
  setup_root
  build
  compose up -d --wait --force-recreate postgres apns central
  psql_central "CREATE EXTENSION IF NOT EXISTS pg_stat_statements" >/dev/null
  echo "bench-central: up (central 127.0.0.1:${BENCH_CENTRAL_PORT:-28080}, pprof ${BENCH_PPROF_PORT:-26060}, postgres ${BENCH_PG_PORT:-25432})"
}

loader() {
  compose run --rm -T loader "$@" -apple-secret /run/bench-secrets/account-identity-pepper
}

cmd_setup() {
  loader setup -state /state/links.json -out /state/setup.jsonl "$@"
}

growth() {
  psql_central "SELECT 'relay queue rows', count(*) FROM notification_relay_queue
    UNION ALL SELECT 'relay queue open (not terminal)', count(*) FROM notification_relay_queue WHERE outcome IS NULL OR outcome='retryable'
    UNION ALL SELECT 'submission windows', count(*) FROM notification_relay_submission_windows
    UNION ALL SELECT 'link proof nonces', count(*) FROM central_link_proof_nonces
    UNION ALL SELECT 'link proof nonces expired', count(*) FROM central_link_proof_nonces WHERE expires_at<=clock_timestamp()
    UNION ALL SELECT 'link challenge uses', count(*) FROM central_link_challenge_uses
    UNION ALL SELECT 'links (active)', count(*) FROM central_links WHERE status='active'
    UNION ALL SELECT 'link recipients', count(*) FROM central_link_recipients
    UNION ALL SELECT 'link identities', count(*) FROM link_identities
    UNION ALL SELECT 'hosted session challenges', count(*) FROM hosted_session_challenges
    UNION ALL SELECT 'hosted sessions', count(*) FROM hosted_sessions
    UNION ALL SELECT 'bootstrap rate-limit buckets', count(*) FROM bootstrap_rate_limits
    UNION ALL SELECT 'database bytes', pg_database_size(current_database())" | column -t -s '|'
}

cmd_run() {
  local scenario="${1:-}"
  [ -n "$scenario" ] || die "run: which scenario (relay, credentials, links, signin)?"
  shift
  local extra=()
  case "$scenario" in
    relay) extra=(-state /state/links.json -apns-ca /run/bench-public/ca.pem) ;;
    credentials) extra=(-state /state/links.json) ;;
    links | signin) ;;
    *) die "run: unknown scenario $scenario" ;;
  esac
  local out
  out="$root/results/$(date -u +%Y%m%dT%H%M%SZ)-$scenario"
  mkdir -p "$out"
  exec 9>"$lock"
  echo "bench-central: waiting for $lock"
  flock 9
  psql_central "SELECT pg_stat_statements_reset()" >/dev/null
  local profile_seconds="${BENCH_PROFILE_SECONDS:-30}"
  # The CPU profile starts 10 s in, after warm-up.
  (sleep 10 && curl -fsS -o "$out/cpu.pprof" \
    "http://127.0.0.1:${BENCH_PPROF_PORT:-26060}/debug/pprof/profile?seconds=$profile_seconds") &
  local profiler=$!
  (sleep 20 && docker stats --no-stream --format '{{.Name}} cpu={{.CPUPerc}} mem={{.MemUsage}}' \
    $(compose ps -q)) >"$out/docker-stats.txt" 2>/dev/null &
  loader "$scenario" -out /state/summary.jsonl "${extra[@]}" "$@" | tee "$out/loader.txt"
  wait "$profiler" || echo "bench-central: no CPU profile (the run was shorter than $((profile_seconds + 10)) s)" >&2
  tail -n 1 "$root/state/summary.jsonl" >"$out/summary.jsonl"
  psql_central "SELECT calls, round(total_exec_time::numeric,0) AS total_ms, round(mean_exec_time::numeric,3) AS mean_ms,
      rows, left(regexp_replace(query, '\s+', ' ', 'g'), 160) AS query
    FROM pg_stat_statements WHERE dbid=(SELECT oid FROM pg_database WHERE datname=current_database())
    ORDER BY total_exec_time DESC LIMIT 30" >"$out/pg-statements.txt"
  psql_central "SELECT sum(calls) FROM pg_stat_statements" >>"$out/pg-statements.txt"
  flock -u 9
  growth >"$out/growth.txt"
  if [ -s "$out/cpu.pprof" ]; then
    "$go" tool pprof -top -nodecount=40 "$out/cpu.pprof" >"$out/cpu-top.txt" 2>/dev/null || true
  fi
  echo "bench-central: results in $out"
}

cmd_status() {
  compose ps
  growth
}

case "${1:-}" in
  up) shift && cmd_up "$@" ;;
  setup) shift && cmd_setup "$@" ;;
  run) shift && cmd_run "$@" ;;
  growth) growth ;;
  status) cmd_status ;;
  down) compose down ;;
  purge)
    compose down -v
    rm -rf "$root"
    ;;
  *) sed -n '2,18p' "$0" >&2 && exit 2 ;;
esac
