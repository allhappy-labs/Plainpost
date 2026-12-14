#!/usr/bin/env bash
# Hosted staging: bring up Deploy/hosted/staging/compose.staging.yml on a fresh run root, write
# the stack descriptor, run the hosted e2e suite (Services/PlainpostHosted/internal/hostede2e)
# against it, keep every service's logs as evidence, and tear it all down.
#
#   Scripts/test-hosted-staging.sh [--keep] [--run <go test -run regex>]
#
#   --keep   leave the project, its volumes and the run root up (the last line says how to
#            remove them); without it everything goes, also after a failure
#   --run    the e2e tests to run (default TestStaging); TestStagingLogsAndMetrics always runs
#            after them, on its own, whatever the regex selects
#
# Environment: PLAINPOST_HOSTED_STAGING_EVIDENCE_DIR (default
# /tmp/plainpost-hosted-staging-evidence-<UTC time>). Needs docker (Compose v2), go, openssl and
# python3, Docker Engine 28+ and Compose 2.33+ (gw_priority). Every published port is 127.0.0.1-only; nothing here touches a production system.
# Each stage prints `staging stage: <name>` and `staging stage PASS: <name>`; the last line is
# `hosted staging PASS run=<id>`. Any failure exits 1; an interrupt removes the project.
set -euo pipefail
umask 077

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
compose_file="$repo/Deploy/hosted/staging/compose.staging.yml"
go_root="$repo/Services/PlainpostGo"
hosted_root="$repo/Services/PlainpostHosted"
notification_fixture="$repo/Scripts/lib/prepare-native-tls-notification-fixture.sh"
logs_test='TestStagingLogsAndMetrics'

usage() {
  echo "usage: test-hosted-staging.sh [--keep] [--run <go test -run regex>]" >&2
  exit 2
}

keep=0
run_regex=''
while [ $# -gt 0 ]; do
  case "$1" in
    --keep) keep=1; shift ;;
    --run)
      [ $# -ge 2 ] || usage
      run_regex="$2"
      shift 2
      ;;
    -h | --help) usage ;;
    *) usage ;;
  esac
done

# Lowercase: the run ID is part of Apple acceptance subjects ([a-z0-9-], D8).
run_id="$(date -u +%m%d%H%M)$(openssl rand -hex 3)"
project="pp-hosted-staging-$run_id"
evidence="${PLAINPOST_HOSTED_STAGING_EVIDENCE_DIR:-/tmp/plainpost-hosted-staging-evidence-$(date -u +%Y%m%dT%H%M%SZ)}"
root=''
stack_started=0
evidence_written=0
current_stage=''

stage() {
  current_stage="$1"
  echo "staging stage: $1"
}
stage_pass() {
  echo "staging stage PASS: $current_stage"
  current_stage=''
}
die() {
  echo "hosted staging: $*" >&2
  exit 1
}

# Compose prefers the shell's environment to --env-file: drop the variables compose.env sets so an
# exported one cannot redirect the stack.
compose() {
  env -u STAGING_ROOT -u STAGING_UID -u STAGING_GID -u STAGING_ROOT_KEY_ID \
    docker compose -p "$project" -f "$compose_file" --env-file "$root/compose.env" "$@"
}

# Long children (compose up, go test) run in their own process group, so the INT/TERM trap fires
# at once (not when the child returns) and can stop the whole child tree before cleanup.
child=''
run_child() { # <command...>
  local status=0
  set -m
  "$@" </dev/null &
  child=$!
  set +m
  wait "$child" || status=$?
  child=''
  return "$status"
}

collect_evidence() {
  [ "$evidence_written" -eq 0 ] || return 0
  evidence_written=1
  mkdir -p "$evidence/logs"
  local service
  while IFS= read -r service; do
    compose logs --no-color --timestamps "$service" >"$evidence/logs/$service.log" 2>&1 || true
  done < <(compose config --services 2>/dev/null)
  compose ps -a >"$evidence/compose-ps.txt" 2>&1 || true
}

teardown() {
  if [ "$stack_started" -eq 1 ]; then
    compose down -v --remove-orphans --timeout 10 >/dev/null 2>&1 || echo "hosted staging: compose down failed for $project" >&2
    stack_started=0
  fi
  if [ -n "$root" ] && [ -d "$root" ]; then
    rm -rf "$root" || echo "hosted staging: could not remove $root" >&2
  fi
}

kept_notice() {
  echo "hosted staging: kept project $project and run root $root"
  echo "hosted staging: remove with: docker compose -p $project -f $compose_file --env-file $root/compose.env down -v && rm -rf $root"
}

interrupted=0
cleanup() {
  local status=$?
  trap - EXIT INT TERM
  if [ "$status" -ne 0 ]; then
    if [ -n "$current_stage" ]; then
      echo "staging stage FAIL: $current_stage" >&2
    fi
    if [ "$stack_started" -eq 1 ]; then
      collect_evidence
      echo "hosted staging: service logs in $evidence/logs" >&2
    fi
  fi
  if [ "$keep" -eq 1 ] && [ "$interrupted" -eq 0 ] && [ "$stack_started" -eq 1 ]; then
    if [ "$status" -ne 0 ]; then
      kept_notice >&2
    fi
  else
    teardown
  fi
  # A failed stage exits 1, whatever the failing command returned; an interrupt exits 130.
  if [ "$status" -ne 0 ] && [ "$status" -ne 130 ]; then
    exit 1
  fi
  exit "$status"
}
on_signal() {
  interrupted=1
  if [ -n "$child" ]; then
    kill -TERM -- "-$child" 2>/dev/null || kill -TERM "$child" 2>/dev/null || true
    wait "$child" 2>/dev/null || true
    child=''
  fi
  exit 130
}
trap cleanup EXIT
trap on_signal INT TERM

# ---------------------------------------------------------------------------------------------
stage tools
for tool in docker go openssl python3; do
  command -v "$tool" >/dev/null 2>&1 || die "$tool is not installed"
done
docker compose version >/dev/null 2>&1 || die "docker compose (v2) is unavailable"
docker info >/dev/null 2>&1 || die "the Docker daemon is unavailable"
# gw_priority (the Nodes' published metrics ports stay on core) needs Engine 28 and Compose 2.33.
engine_version="$(docker version --format '{{.Server.Version}}')"
engine_major="${engine_version%%.*}"
if ! [[ "$engine_major" =~ ^[0-9]+$ ]] || [ "$engine_major" -lt 28 ]; then
  die "Docker Engine $engine_version is too old: hosted staging needs Docker Engine 28 or newer (gw_priority)"
fi
compose_version="$(docker compose version --short)"
compose_version="${compose_version#v}"
compose_major="${compose_version%%.*}"
compose_minor="${compose_version#*.}"
compose_minor="${compose_minor%%.*}"
if ! [[ "$compose_major" =~ ^[0-9]+$ && "$compose_minor" =~ ^[0-9]+$ ]] ||
  [ "$compose_major" -lt 2 ] || { [ "$compose_major" -eq 2 ] && [ "$compose_minor" -lt 33 ]; }; then
  die "Docker Compose $compose_version is too old: hosted staging needs Compose 2.33 or newer (gw_priority)"
fi
# OpenSSL 3 for the PKI; Homebrew's when the system one is LibreSSL.
ssl=openssl
if ! openssl version | grep -q '^OpenSSL 3'; then
  for candidate in /opt/homebrew/opt/openssl@3/bin/openssl /usr/local/opt/openssl@3/bin/openssl; do
    if [ -x "$candidate" ]; then
      ssl="$candidate"
      break
    fi
  done
fi
"$ssl" version | grep -q '^OpenSSL 3' || die "OpenSSL 3 is required"
stage_pass

# ---------------------------------------------------------------------------------------------
stage build
root="$(mktemp -d /tmp/pp-hosted-staging.XXXXXX)"
root="$(cd -P "$root" && pwd)"
chmod 0700 "$root"
mkdir -p "$root/bin/linux" "$root/bin/host"
docker_arch="$(docker version --format '{{.Server.Arch}}')"
build_linux() { # <module dir> <command>
  (cd "$1" && CGO_ENABLED=0 GOOS=linux GOARCH="$docker_arch" go build -trimpath -ldflags='-s -w' -o "$root/bin/linux/$2" "./cmd/$2")
}
build_host() { # <module dir> <command>
  (cd "$1" && go build -trimpath -o "$root/bin/host/$2" "./cmd/$2")
}
build_linux "$go_root" plainpost-sync-node
build_linux "$go_root" plainpost-provider-fake
build_linux "$hosted_root" plainpost-api
build_linux "$hosted_root" plainpost-sync-control
build_host "$go_root" plainpost-device-sim
build_host "$go_root" plainpost-node-canary
chmod 0700 "$root/bin/linux"/* "$root/bin/host"/*
stage_pass

# ---------------------------------------------------------------------------------------------
stage pki
pki="$root/pki"
public="$root/public"
secrets="$root/secrets"
client="$root/client"
mkdir -p "$pki" "$public" "$client" "$root/artifacts" "$root/canary" "$root/attachments" \
  "$root/clock/central" "$root/clock/sync-control" "$root/openbao/data" \
  "$root/node-data/node-1" "$root/node-data/node-2" "$root/node-data/migrate" \
  "$secrets/node" "$secrets/node-migrate" "$secrets/sync-control" "$secrets/sync-control-db" \
  "$secrets/sync-control-migrate-db" "$secrets/central" "$secrets/edge" "$secrets/postgres" \
  "$secrets/openbao-tls" "$secrets/openbao/node" "$secrets/openbao/sync-control" "$secrets/openbao/observer" \
  "$secrets/fake-gmail" "$secrets/fake-imap-a" "$secrets/fake-imap-b" "$secrets/fake-imap-canary" \
  "$secrets/fake-hosted-mail"
mkdir -p "$evidence"
chmod 0700 "$evidence"
# Absolute: go test runs in the package directory and the descriptor carries it.
evidence="$(cd -P "$evidence" && pwd)"

# Five run-local CAs (P-256, one day): public (edge, Node client, Postgres, OpenBao, mail),
# admin (only the Sync Control admin client cert), cell (node-1/node-2, server and client),
# internal (Sync Control's server, Central's client, the Nodes' tenant admin listener) and wrong
# (one client cert for the refusal tests). The admin CA also signs the CRL the Nodes check.
make_ca() { # <name>
  cat >"$pki/$1-ca.cnf" <<EOF
[req]
distinguished_name = dn
x509_extensions = v3_ca
prompt = no
[dn]
CN = Plainpost hosted staging $1 CA $run_id
[v3_ca]
basicConstraints = critical,CA:TRUE
keyUsage = critical,keyCertSign,cRLSign
subjectKeyIdentifier = hash
EOF
  "$ssl" req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -config "$pki/$1-ca.cnf" \
    -keyout "$pki/$1-ca.key" -out "$pki/$1-ca.pem" 2>/dev/null
}
make_cert() { # <ca> <cert out> <key out> <cn> <eku> [san...]
  local ca="$1" crt="$2" key="$3" cn="$4" eku="$5"
  shift 5
  local sans="" san
  for san in "$@"; do
    sans="${sans:+$sans,}$san"
  done
  {
    echo "basicConstraints = critical,CA:FALSE"
    echo "keyUsage = critical,digitalSignature"
    echo "extendedKeyUsage = $eku"
    echo "subjectKeyIdentifier = hash"
    echo "authorityKeyIdentifier = keyid"
    if [ -n "$sans" ]; then
      echo "subjectAltName = $sans"
    fi
  } >"$pki/leaf.ext"
  "$ssl" req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$cn" \
    -keyout "$key" -out "$pki/leaf.csr" 2>/dev/null
  "$ssl" x509 -req -days 1 -in "$pki/leaf.csr" -CA "$pki/$ca-ca.pem" -CAkey "$pki/$ca-ca.key" \
    -set_serial "0x$("$ssl" rand -hex 16)" -extfile "$pki/leaf.ext" -out "$crt" 2>/dev/null
  rm -f "$pki/leaf.csr" "$pki/leaf.ext"
}
for ca in public admin cell internal wrong; do
  make_ca "$ca"
done
for ca in public admin cell internal; do
  cp "$pki/$ca-ca.pem" "$public/$ca-ca.pem"
done
# The admin client CRL the Nodes check on every admin call, empty for now (TM-H07). Production's
# comes from OpenBao's PKI through an Agent; TestStagingAdminClientRevocation replaces this one.
cat >"$pki/admin-crl.cnf" <<EOF
[ca]
default_ca = admin
[admin]
database = $pki/admin-crl-index.txt
crlnumber = $pki/admin-crl-number
certificate = $pki/admin-ca.pem
private_key = $pki/admin-ca.key
default_md = sha256
default_crl_days = 1
EOF
: >"$pki/admin-crl-index.txt"
echo 01 >"$pki/admin-crl-number"
"$ssl" ca -gencrl -config "$pki/admin-crl.cnf" -out "$public/admin-crl.pem" 2>/dev/null
# The production Node accepts only this sslrootcert path (ProductionNodeRootCert).
cp "$pki/public-ca.pem" "$public/postgres-ca.pem"

make_cert public "$pki/edge.crt" "$pki/edge.key" edge serverAuth \
  'DNS:*.eu.sync.plainpost.dev' DNS:api.plainpost.dev
cat "$pki/edge.crt" "$pki/edge.key" >"$secrets/edge/edge.pem"
make_cert public "$secrets/node/client.crt" "$secrets/node/client.key" cell-eu1.eu.sync.plainpost.dev serverAuth \
  DNS:cell-eu1.eu.sync.plainpost.dev 'DNS:*.eu.sync.plainpost.dev'
make_cert public "$secrets/postgres/server.crt" "$secrets/postgres/server.key" postgres serverAuth \
  DNS:postgres DNS:localhost IP:127.0.0.1
make_cert public "$secrets/openbao-tls/cert.pem" "$secrets/openbao-tls/key.pem" openbao serverAuth \
  DNS:openbao DNS:localhost IP:127.0.0.1
cp "$pki/public-ca.pem" "$secrets/openbao-tls/ca.pem"
make_cert public "$pki/mail.crt" "$pki/mail.key" mail serverAuth \
  DNS:imap.gmail.com DNS:smtp.gmail.com DNS:mail-a.staging.plainpost.test \
  DNS:mail-b.staging.plainpost.test DNS:mail-canary.staging.plainpost.test DNS:mail-relay.staging.plainpost.test
for fake in fake-gmail fake-imap-a fake-imap-b fake-imap-canary fake-hosted-mail; do
  cp "$pki/mail.crt" "$secrets/$fake/tls.crt"
  cp "$pki/mail.key" "$secrets/$fake/tls.key"
done
make_cert internal "$secrets/sync-control/internal.crt" "$secrets/sync-control/internal.key" sync-control serverAuth \
  DNS:sync-control
make_cert internal "$client/central-client.crt" "$client/central-client.key" central clientAuth
cp "$client/central-client.crt" "$secrets/central/sync-control-client.crt"
cp "$client/central-client.key" "$secrets/central/sync-control-client.key"
make_cert internal "$secrets/node/admin.crt" "$secrets/node/admin.key" node-admin serverAuth \
  DNS:node-1 DNS:node-2
make_cert admin "$client/admin-client.crt" "$client/admin-client.key" sync-control clientAuth
cp "$client/admin-client.crt" "$secrets/sync-control/admin-client.crt"
cp "$client/admin-client.key" "$secrets/sync-control/admin-client.key"
make_cert cell "$secrets/node/cell.crt" "$secrets/node/cell.key" cell serverAuth,clientAuth \
  DNS:node-1 DNS:node-2
make_cert wrong "$client/wrong-client.crt" "$client/wrong-client.key" wrong clientAuth

# PostgreSQL: the superuser and one password per service role.
pg_password() { # <file>
  "$ssl" rand -hex 24 >"$secrets/postgres/$1"
}
pg_password superuser-password
for role in plainpost_node_migrator plainpost_sync_node plainpost_central plainpost_sync_control_migrator plainpost_sync_control; do
  pg_password "$role-password"
done
pg_url() { # <role> <database> [extra query]
  printf 'postgres://%s:%s@postgres:5432/%s?sslmode=verify-full&sslrootcert=/run/plainpost-public/postgres-ca.pem%s\n' \
    "$1" "$(cat "$secrets/postgres/$1-password")" "$2" "${3:-}"
}
pg_url plainpost_sync_node plainpost_sync_node >"$secrets/node/database-url"
pg_url plainpost_node_migrator plainpost_sync_node >"$secrets/node-migrate/database-url"
pg_url plainpost_sync_control plainpost_sync_control >"$secrets/sync-control-db/database-url"
pg_url plainpost_sync_control_migrator plainpost_sync_control >"$secrets/sync-control-migrate-db/database-url"
pg_url plainpost_central plainpost_central '&search_path=account' >"$secrets/central/database-url"

# Central: the link fixtures (offline root, manifest, pagination keys, identity pepper; the
# pepper is also the acceptance Apple verifier's secret, D8), the rate-limit pepper and the
# throwaway APNs key and token keyring (R1).
(cd "$go_root" && go run ./cmd/plainpost-acceptance-artifacts -output "$root/artifacts" \
  -fixtures "$repo/Protocol/account-v1/fixtures" -clock "$(date -u +%Y-%m-%dT%H:%M:%SZ)") >/dev/null
cp "$root/artifacts/account-root-public.txt" "$public/account-offline-root.pub"
cp "$root/artifacts/account-manifest.json" "$public/account-manifest.json"
# Central and the Nodes take the offline root key ID from the manifest the run just made, so a
# fixture rotation cannot leave them on a stale ID (every hosted route would answer 503).
root_key_id="$(python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1]))["current"]["rootKeyID"])' \
  "$public/account-manifest.json")"
[[ "$root_key_id" =~ ^[A-Za-z0-9._-]+$ ]] ||
  die "the account manifest's current.rootKeyID is missing or malformed ('$root_key_id')"
cp "$root/artifacts/account-pagination-ring.json" "$secrets/central/account-pagination-keys.json"
cp "$root/artifacts/identity-pepper" "$secrets/central/account-identity-pepper"
"$ssl" rand 32 >"$secrets/central/rate-limit-pepper"
PATH="$(dirname "$(command -v "$ssl")"):$PATH" "$notification_fixture" prepare "$root" >/dev/null
mv "$secrets/central-notification-token-keyring" "$secrets/central/notification-token-keyring"
mv "$secrets/central-apns-signing-key.p8" "$secrets/central/apns-signing-key.p8"

# Mail fakes: Gmail takes the app password the e2e uses; each generic fake its own user.
printf 'abcdefghijklmnop\n' >"$secrets/fake-gmail/password"
for fake in fake-imap-a fake-imap-b fake-imap-canary fake-hosted-mail; do
  "$ssl" rand -hex 16 >"$secrets/$fake/password"
done
# Central's hosted mail relay: the fake's password, and the keyring that seals the addresses mail goes to.
cp "$secrets/fake-hosted-mail/password" "$secrets/central/hosted-email-password"
printf '1:%s\n' "$("$ssl" rand -base64 32 | tr -d '=\n')" >"$secrets/central/hosted-email-keyring"

# The acceptance clocks: empty is an offset of 0. The e2e rewrites them in place.
: >"$root/clock/central/offset"
: >"$root/clock/sync-control/offset"

# Every file the containers read is mode 0600 and owned by the container user. On macOS
# (Docker Desktop, OrbStack) a bind mount shows the files as the reading user's, so the
# containers run as the production uid 65532; on Linux they run as this user.
if [ "$(uname -s)" = Darwin ]; then
  staging_uid=65532
  staging_gid=65532
else
  staging_uid="$(id -u)"
  staging_gid="$(id -g)"
fi
find "$root" -type f -exec chmod 0600 {} +
chmod 0700 "$root/bin/linux"/* "$root/bin/host"/*
{
  echo "STAGING_ROOT=$root"
  echo "STAGING_UID=$staging_uid"
  echo "STAGING_GID=$staging_gid"
  echo "STAGING_ROOT_KEY_ID=$root_key_id"
} >"$root/compose.env"
compose config -q
stage_pass

# ---------------------------------------------------------------------------------------------
stage stack
stack_started=1
run_child compose up -d --wait --wait-timeout 300 --quiet-pull
stage_pass

# ---------------------------------------------------------------------------------------------
# openbao-init, node-migrate and sync-control-migrate are one-shots the stack's services wait
# on (service_completed_successfully), so `up` has run them; this stage checks each one.
stage init-and-migrations
for oneshot in openbao-init node-migrate sync-control-migrate; do
  id="$(compose ps -a -q "$oneshot")"
  [ -n "$id" ] || die "$oneshot never ran"
  code="$(docker inspect --format '{{.State.ExitCode}} {{.State.Status}}' "$id")"
  [ "$code" = "0 exited" ] || die "$oneshot: $code"
done
for token in node sync-control observer; do
  [ -s "$secrets/openbao/$token/token" ] || die "openbao-init minted no $token token"
done
for i in 1 2 3 4 5; do
  [ -s "$secrets/openbao/unseal-key-$i" ] || die "openbao-init kept no unseal key $i"
done
stage_pass

# ---------------------------------------------------------------------------------------------
stage cell-and-invites
compose exec -T sync-control /plainpost-sync-control operations cell-add \
  --name eu-1 --region eu --admin-url https://node-1:9444 --tenant-domain eu.sync.plainpost.dev \
  --transit-mount transit --capacity 100 >"$root/cell-add.txt"
compose exec -T central /plainpost-api operations invite-create --count 40 >"$root/invites.txt"
[ "$(grep -c . "$root/invites.txt")" -eq 40 ] || die "invite-create did not print 40 codes"
stage_pass

# ---------------------------------------------------------------------------------------------
stage descriptor
port() { # <service> <container port> -> host port
  local mapped
  mapped="$(compose port "$1" "$2")"
  [[ "$mapped" == 127.0.0.1:* ]] || die "$1:$2 is not published on 127.0.0.1 ($mapped)"
  echo "${mapped##*:}"
}
# One assignment per line, so a failed lookup stops the stage (errexit does not see a command
# substitution inside another command's environment prefix).
port_edge="$(port edge 443)"
port_node_admin="$(port node-1 9444)"
port_sync_control="$(port sync-control 9443)"
port_openbao="$(port openbao 8200)"
port_postgres="$(port postgres 5432)"
port_metrics_1="$(port node-1 9090)"
port_metrics_2="$(port node-2 9090)"
port_gmail="$(port fake-gmail 8025)"
port_imap_a="$(port fake-imap-a 8025)"
port_imap_b="$(port fake-imap-b 8025)"
port_imap_canary="$(port fake-imap-canary 8025)"
port_hosted_mail="$(port fake-hosted-mail 8025)"
compose config --format json >"$root/compose.config.json"
descriptor="$root/staging.json"
STAGING_RUN_ID="$run_id" STAGING_PROJECT="$project" STAGING_COMPOSE_FILE="$compose_file" \
  STAGING_ROOT="$root" STAGING_EVIDENCE="$evidence" \
  PORT_EDGE="$port_edge" PORT_NODE_ADMIN="$port_node_admin" \
  PORT_SYNC_CONTROL="$port_sync_control" PORT_OPENBAO="$port_openbao" \
  PORT_POSTGRES="$port_postgres" PORT_METRICS_1="$port_metrics_1" PORT_METRICS_2="$port_metrics_2" \
  PORT_GMAIL="$port_gmail" PORT_IMAP_A="$port_imap_a" \
  PORT_IMAP_B="$port_imap_b" PORT_IMAP_CANARY="$port_imap_canary" PORT_HOSTED_MAIL="$port_hosted_mail" \
  python3 -I - "$descriptor" <<'PY'
import json, os, sys

e = os.environ
root = e["STAGING_ROOT"]
pub, sec, cli = root + "/public", root + "/secrets", root + "/client"

for name, value in sorted(e.items()):
    if name.startswith("PORT_") and not (value.isdigit() and 0 < int(value) < 65536):
        sys.exit("descriptor: %s is not a port: %r" % (name, value))

def read(path):
    with open(path) as f:
        return f.read().strip()

def pg(role_password_file, user, port, database):
    return "postgres://%s:%s@127.0.0.1:%s/%s?sslmode=verify-full&sslrootcert=%s" % (
        user, read(sec + "/postgres/" + role_password_file), port, database, pub + "/public-ca.pem")

def provider(control_port, host, fake, user):
    return {"control": "http://127.0.0.1:" + control_port, "imapHost": host, "port": 993,
            "smtpHost": host, "smtpPort": 587, "smtpSecurity": "starttls",
            "user": user, "password": read(sec + "/" + fake + "/password")}

with open(pub + "/account-manifest.json") as f:
    root_key_id = json.load(f)["current"]["rootKeyID"]
gmail = provider(e["PORT_GMAIL"], "imap.gmail.com", "fake-gmail", "")
gmail["smtpHost"] = "smtp.gmail.com"
pgp = e["PORT_POSTGRES"]
invites = [line.strip() for line in open(root + "/invites.txt") if line.strip()]
# The in-container binary per Plainpost service (its entrypoint, the production image's path),
# for `docker compose exec <service> <binary> ...`.
with open(root + "/compose.config.json") as f:
    services = json.load(f)["services"]
binaries = {name: svc["entrypoint"][0] for name, svc in sorted(services.items())
            if (svc.get("entrypoint") or [""])[0].startswith("/plainpost-")}
descriptor = {
    "kind": "plainpost-hosted-staging.v1",
    "runID": e["STAGING_RUN_ID"],
    "project": e["STAGING_PROJECT"],
    "composeFile": e["STAGING_COMPOSE_FILE"],
    "envFile": root + "/compose.env",
    "edgeAddress": "127.0.0.1:" + e["PORT_EDGE"],
    "centralOrigin": "https://api.plainpost.dev",
    "tenantDomain": "eu.sync.plainpost.dev",
    "publicCAFile": pub + "/public-ca.pem",
    "appleAcceptanceSecretFile": sec + "/central/account-identity-pepper",
    "appleAudiences": {"ios": "dev.plainpost.staging.ios", "macos": "dev.plainpost.staging.macos"},
    "centralTrust": {"manifestFile": pub + "/account-manifest.json", "rootKeyID": root_key_id,
                     "rootPublicKeyFile": pub + "/account-offline-root.pub"},
    "invites": invites,
    "binaries": binaries,
    "deviceSimPath": root + "/bin/host/plainpost-device-sim",
    "canaryPath": root + "/bin/host/plainpost-node-canary",
    "canaryDir": root + "/canary",
    "clockFiles": {"central": root + "/clock/central/offset", "sync-control": root + "/clock/sync-control/offset"},
    "providers": {
        "gmail": gmail,
        "imap-a": provider(e["PORT_IMAP_A"], "mail-a.staging.plainpost.test", "fake-imap-a", "a@staging.plainpost.test"),
        "imap-b": provider(e["PORT_IMAP_B"], "mail-b.staging.plainpost.test", "fake-imap-b", "b@staging.plainpost.test"),
        "imap-canary": provider(e["PORT_IMAP_CANARY"], "mail-canary.staging.plainpost.test", "fake-imap-canary",
                                "canary@staging.plainpost.test"),
        "hosted-mail": provider(e["PORT_HOSTED_MAIL"], "mail-relay.staging.plainpost.test", "fake-hosted-mail",
                                "relay@staging.plainpost.test"),
    },
    # Central's hosted mail relay (PLAINPOST_HOSTED_EMAIL_*): the email sign-in e2e reads codes from its log.
    "hostedMailSink": "hosted-mail",
    "nodeAdmin": {"address": "127.0.0.1:" + e["PORT_NODE_ADMIN"], "serverName": "node-1",
                  "caFile": pub + "/internal-ca.pem", "clientCertFile": cli + "/admin-client.crt",
                  "clientKeyFile": cli + "/admin-client.key",
                  "clientIssuerCertFile": e["STAGING_ROOT"] + "/pki/admin-ca.pem",
                  "clientIssuerKeyFile": e["STAGING_ROOT"] + "/pki/admin-ca.key",
                  "clientCRLFile": pub + "/admin-crl.pem"},
    "syncControlInternal": {"address": "127.0.0.1:" + e["PORT_SYNC_CONTROL"], "serverName": "sync-control",
                            "caFile": pub + "/internal-ca.pem"},
    "centralClient": {"certFile": cli + "/central-client.crt", "keyFile": cli + "/central-client.key"},
    "wrongClient": {"certFile": cli + "/wrong-client.crt", "keyFile": cli + "/wrong-client.key"},
    "openBao": {"address": "https://127.0.0.1:" + e["PORT_OPENBAO"], "caFile": pub + "/public-ca.pem",
                "observerTokenFile": sec + "/openbao/observer/token", "transitMount": "transit"},
    "postgres": {
        "superuserURL": pg("superuser-password", "postgres", pgp, "postgres"),
        "centralURL": pg("superuser-password", "postgres", pgp, "plainpost_central"),
        "syncControlURL": pg("superuser-password", "postgres", pgp, "plainpost_sync_control"),
        "cellURL": pg("superuser-password", "postgres", pgp, "plainpost_sync_node"),
        "nodeRuntimeURL": pg("plainpost_sync_node-password", "plainpost_sync_node", pgp, "plainpost_sync_node"),
    },
    "nodeMetrics": ["http://127.0.0.1:%s/metrics" % e["PORT_METRICS_1"], "http://127.0.0.1:%s/metrics" % e["PORT_METRICS_2"]],
    "evidenceDir": e["STAGING_EVIDENCE"],
}
if len(invites) != 40:
    sys.exit("descriptor: want 40 invites, have %d" % len(invites))
fd = os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
with os.fdopen(fd, "w") as f:
    json.dump(descriptor, f, indent=2, sort_keys=True)
    f.write("\n")
PY
echo "staging descriptor: $descriptor"
stage_pass

# ---------------------------------------------------------------------------------------------
# Compose's health check is Central's liveness (/healthz): it passes before the migrations are applied
# and the links key ring is usable, and until then every hosted route answers 503. Wait for /readyz
# through the edge, as a client reaches it, before the first test.
stage central-ready
python3 -I - "$port_edge" "$public/public-ca.pem" <<'PY' || die "Central never answered /readyz 200 through the edge"
import http.client, socket, ssl, sys, time

port, ca = int(sys.argv[1]), sys.argv[2]
context = ssl.create_default_context(cafile=ca)
deadline = time.monotonic() + 120
last = "no answer"
while time.monotonic() < deadline:
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=5) as raw:
            with context.wrap_socket(raw, server_hostname="api.plainpost.dev") as tls:
                connection = http.client.HTTPConnection("api.plainpost.dev", timeout=5)
                connection.sock = tls
                connection.request("GET", "/readyz")
                answer = connection.getresponse()
                answer.read()
                last = "status %d" % answer.status
                if answer.status == 200:
                    sys.exit(0)
    except OSError as error:
        last = repr(error)
    time.sleep(0.5)
print("central-ready: last answer: " + last, file=sys.stderr)
sys.exit(1)
PY
stage_pass

# ---------------------------------------------------------------------------------------------
# The logs-and-metrics stage checks that the scanned containers started before the e2e stage
# (so their logs hold the whole run) and that a stage that ran tests recorded values.
e2e_started_at=''
e2e_tests=0
go_e2e() { # go test arguments; runs in run_child's subshell
  cd "$hosted_root"
  PLAINPOST_HOSTED_STAGING_FILE="$descriptor" PLAINPOST_REQUIRE_HOSTED_STAGING=1 \
    PLAINPOST_HOSTED_STAGING_EVIDENCE_DIR="$evidence" \
    PLAINPOST_HOSTED_STAGING_E2E_STARTED_AT="$e2e_started_at" \
    PLAINPOST_HOSTED_STAGING_E2E_TESTS="$e2e_tests" \
    exec go test ./internal/hostede2e -count=1 -v -timeout 75m "$@"
}
e2e() { # go test arguments
  run_child go_e2e "$@"
}

stage e2e
e2e_tests="$(cd "$hosted_root" && go test ./internal/hostede2e -list "${run_regex:-TestStaging}" |
  grep -E '^Test' | grep -cvx "$logs_test" || true)"
[[ "$e2e_tests" =~ ^[0-9]+$ ]] || die "could not count the selected e2e tests ('$e2e_tests')"
echo "staging: $e2e_tests e2e tests selected"
e2e_started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
e2e -run "${run_regex:-TestStaging}" -skip "^${logs_test}\$"
stage_pass

# Last and alone, whatever --run selected: it scans every log line the run produced for the
# identifiers the selected tests recorded. Until the test exists it runs nothing, and passes.
stage logs-and-metrics
if ! grep -rqs --include='*_test.go' "^func ${logs_test}(" "$hosted_root/internal/hostede2e"; then
  echo "staging: $logs_test does not exist yet; go test runs no test"
fi
e2e -run "^${logs_test}\$"
stage_pass

# ---------------------------------------------------------------------------------------------
stage evidence
collect_evidence
echo "staging evidence: $evidence"
stage_pass

# ---------------------------------------------------------------------------------------------
stage teardown
if [ "$keep" -eq 1 ]; then
  kept_notice
else
  teardown
fi
stage_pass

echo "hosted staging PASS run=$run_id"
