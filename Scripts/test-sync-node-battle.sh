#!/usr/bin/env bash
# Sync Node battle test: the failures the first real Unraid deployment hit,
# replayed against the Node built from this checkout.
#
#   Scripts/test-sync-node-battle.sh [--scenario a,b,...] [--keep]
#
# Scenarios (each but g in its own fresh stack, so one that takes the Node
# runtime down cannot fail the others; any subset may be chosen):
#   a  import through the Node client API, as the app does: Dovecot, a
#      Purelymail-profile server, two \Sent folders, a wrong password
#   b  first sync of a mailbox whose UID SEARCH ALL answer is longer than
#      64 KiB, then of a poison mailbox
#   c  `docker restart` of the Node at ~30% and ~80% of a first sync
#   d  a blocked mailbox, then a restart: the runtime starts, others sync
#   e  MagicDNS answering SERVFAIL, both resolvers failing, and the mail
#      server unreachable: clear errors and recovery
#   f  the provider password changed with doveadm: authentication_required,
#      not a Node outage
#   g  the client-visible error vocabulary of every case above
#   h  first sync of a Gmail-shaped account (six folders, two large) through
#      an endpoint that answers every command late, as Gmail does: within a
#      time budget derived from the per-page cost, INBOX first, no IDLE
#      holding the connection while a folder is still on its first sync, and
#      new mail arriving during and after it; then five minutes of steady
#      state, which must download under 1% of the mailbox (no folder read
#      again), deliver new mail within a minute and a half, and never log in
#      again after an IDLE reaches its deadline
#
# Each check prints PASS, FAIL or INFO with its reason; each scenario ends
# with one "== scenario X: PASS|FAIL" line. Exits 1 on any FAIL.
# See Deploy/acceptance/README.md ("Sync Node battle test").
set -euo pipefail

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)
compose_file="$root/Deploy/acceptance/compose.battle.yaml"
selected='a,b,c,d,e,f,g,h'
keep=${PLAINPOST_BATTLE_KEEP:-0}
while [ "$#" -gt 0 ]; do
  case "$1" in
    --scenario) selected=$2; shift 2 ;;
    --keep) keep=1; shift ;;
    -h|--help) sed -n '2,32p' "$0"; exit 0 ;;
    *) printf 'unknown argument: %s\n' "$1" >&2; exit 2 ;;
  esac
done
case ",$selected," in *,[!abcdefgh,]*) printf 'scenarios are a..h\n' >&2; exit 2 ;; esac

medium_count=${PLAINPOST_BATTLE_MEDIUM:-6000}
bulk_count=${PLAINPOST_BATTLE_BULK:-14000}
sync_timeout=${PLAINPOST_BATTLE_SYNC_TIMEOUT:-900}
ready_timeout=${PLAINPOST_BATTLE_READY_TIMEOUT:-120}
# Scenario h: the Gmail-shaped account's two large folders, and how late the
# latency endpoint answers each command.
gmailish_archive=${PLAINPOST_BATTLE_GMAILISH_ARCHIVE:-6000}
gmailish_sent=${PLAINPOST_BATTLE_GMAILISH_SENT:-4000}
latency_ms=${PLAINPOST_BATTLE_LATENCY_MS:-150}
# Scenario h's steady state after the first sync: how long it is watched, and
# how soon mail delivered meanwhile must arrive.
steady_seconds=${PLAINPOST_BATTLE_STEADY_SECONDS:-300}
steady_new_mail_budget=${PLAINPOST_BATTLE_STEADY_NEW_MAIL_SECONDS:-90}
umask 077
shared=$(mktemp -d "${TMPDIR:-/tmp}/plainpost-battle.XXXXXX")
shared=$(CDPATH= cd -- "$shared" && pwd -P)
evidence=${PLAINPOST_BATTLE_EVIDENCE_DIR:-/tmp/plainpost-battle-evidence-$(date +%Y%m%d-%H%M%S)}
mkdir -p "$evidence"
log="$evidence/harness.log"
results="$evidence/results.txt"
: >"$log"; : >"$results"
users='plain purely dupuse rotate poison medium bulk spare spare2 gmailish'
failures=0
# Per-stack state, set by start_stack.
project=''; temporary=''; control=''; swift_pid=''; bootstrap_verifier=''; stack_evidence=''

note() { printf '%s %s\n' "$(date +%H:%M:%S)" "$*" | tee -a "$log" >&2; }
selected_has() { case ",$selected," in *",$1,"*) return 0 ;; *) return 1 ;; esac; }

# --- results ---------------------------------------------------------------
check() { # scenario check-name outcome(PASS|FAIL|INFO) reason
  printf '%-4s %-2s %-46s %s\n' "$3" "$1" "$2" "$4" | tee -a "$results"
  [ "$3" != FAIL ] || failures=$((failures + 1))
}
scenario_outcome() { # scenario title
  if grep -Eq "^FAIL +$1 " "$results"; then
    printf '== scenario %s (%s): FAIL\n' "$1" "$2" | tee -a "$results"
  else
    printf '== scenario %s (%s): PASS\n' "$1" "$2" | tee -a "$results"
  fi
}
# Persist the vocabulary each scenario observed for g.
vocab_set() { printf '%s' "$2" >"$shared/vocab/$1"; }
vocab_get() { cat "$shared/vocab/$1" 2>/dev/null || true; }

# --- compose ---------------------------------------------------------------
compose() {
  BATTLE_ROOT="$temporary" BATTLE_SHARED="$shared" BATTLE_NODE_IMAGE="$node_image" \
  BATTLE_NODE_PORT="$node_port" BATTLE_CORE_PREFIX="$core_prefix" BATTLE_MAIL_PREFIX="$mail_prefix" BATTLE_LATENCY_MS="$latency_ms" \
  BATTLE_NODE_BOOTSTRAP_VERIFIER_FILE="${bootstrap_verifier:-}" \
  BATTLE_NODE_SECOND_DNS="$core_prefix.$([ "${PLAINPOST_BATTLE_MAGICDNS_ONLY:-0}" = 1 ] && echo 53 || echo 54)" \
    docker compose -p "$project" -f "$compose_file" "$@"
}
node_container() { compose ps -aq sync-node; }
node_sql() { compose exec -T postgres-node psql -U plainpost_node_bootstrap -d plainpost_sync_node -Atc "$1" 2>>"$log"; }
doveadm() { compose exec -T dovecot /dovecot/bin/doveadm -c /etc/dovecot/battle/dovecot.conf "$@"; }

stop_stack() {
  [ -n "$project" ] || return 0
  set +e
  if [ -n "$swift_pid" ] && kill -0 "$swift_pid" 2>/dev/null; then
    client_request '{"op":"shutdown"}' 20 >/dev/null 2>&1
    sleep 1
    pkill -P "$swift_pid" 2>/dev/null; kill "$swift_pid" 2>/dev/null
  fi
  swift_pid=''
  for service in sync-node purelymail gmailish dovecot dovecot-dupuse magicdns fallbackdns; do
    compose logs --no-color --timestamps "$service" >"$stack_evidence/$service.log" 2>&1
  done
  for file in swift.log client.log; do [ -f "$control/$file" ] && cp "$control/$file" "$stack_evidence/"; done
  if [ "$keep" = 1 ]; then
    note "kept project $project (BATTLE_ROOT=$temporary)"
  else
    compose --profile seed down -v --remove-orphans >>"$log" 2>&1
    rm -rf "$temporary"
  fi
  project=''
}
cleanup() {
  status=$?
  set +e
  stop_stack
  if [ "$keep" != 1 ]; then
    [ "${node_image_built:-0}" = 1 ] && docker image rm "$node_image" >/dev/null 2>&1
    rm -rf "$shared"
  fi
  note "evidence: $evidence"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()'; }
free_prefix() { # first 10.X.Y not used by an existing Docker network
  used=$(docker network ls -q | xargs docker network inspect --format '{{range .IPAM.Config}}{{.Subnet}} {{end}}' 2>/dev/null | tr ' ' '\n')
  for third in $(seq "$1" 250); do
    candidate="10.$2.$third"
    printf '%s\n' "$used" | grep -q "^$candidate\." || { printf '%s\n' "$candidate"; return; }
  done
  return 1
}

# --- client (the app's NodeSyncClient over the real signed session) --------
client_request() { # json [timeout] -> response json on stdout
  # Usually called in $(...), so the sequence lives in a file, not a variable.
  request_number=$(( $(cat "$control/sequence" 2>/dev/null || echo 0) + 1 ))
  printf '%s' "$request_number" >"$control/sequence"
  name=$(printf '%06d.json' "$request_number")
  printf '%s' "$1" >"$control/requests/$name.part"
  mv "$control/requests/$name.part" "$control/requests/$name"
  started_at=$(date +%s)
  deadline=$(( started_at + ${2:-180} ))
  while [ ! -f "$control/responses/$name" ]; do
    if [ "$(date +%s)" -ge "$deadline" ] || ! kill -0 "$swift_pid" 2>/dev/null; then
      printf '{"ok":false,"error":"harness:no-answer-after-%ss"}' "$(( $(date +%s) - started_at ))"
      printf '%s %s -> no answer after %ss\n' "$(date +%H:%M:%S)" "$(printf '%s' "$1" | cut -c1-80)" "$(( $(date +%s) - started_at ))" >>"$stack_evidence/client-calls.log"
      return 0
    fi
    sleep 0.2
  done
  cat "$control/responses/$name"
  printf '%s %s -> %s\n' "$(date +%H:%M:%S)" "$(printf '%s' "$1" | sed 's/"password_file": *"[^"]*"/"password_file":"…"/')" "$(cut -c1-1500 "$control/responses/$name")" >>"$stack_evidence/client-calls.log"
}
json_get() { python3 -c 'import json,sys; v=json.loads(sys.argv[1]); [v:=v[int(k)] if isinstance(v,list) else v.get(k) for k in sys.argv[2].split(".") if v is not None]; print("" if v is None else (json.dumps(v) if isinstance(v,(dict,list)) else v))' "$1" "$2"; }

import_account() { # user imap_host imap_port imap_security smtp_host smtp_port smtp_security [password-file] [logical-hex]
  password_file=${8:-$temporary/passwords/$1}
  # Without a logical mailbox ID the client mints a new one (a first import);
  # signing in again reuses the account's own ID, as the app does.
  client_request "$(python3 -c 'import json,sys; a=sys.argv; r={"op":"import","identity":a[1]+"@battle.example","username":a[1]+"@battle.example","password_file":a[8],"imap_host":a[2],"imap_port":int(a[3]),"imap_security":a[4],"smtp_host":a[5],"smtp_port":int(a[6]),"smtp_security":a[7],"roles":{"inbox":"INBOX","sent":"Sent","drafts":"Drafts","trash":"Trash","archive":"Archive"}}; a[9] and r.update(logical_hex=a[9]); print(json.dumps(r))' "$1" "$2" "$3" "$4" "$5" "$6" "$7" "$password_file" "${9:-}")" 300
}
import_dovecot() { import_account "$1" imap.battle.example 993 implicit_tls smtp.battle.example 465 implicit_tls "${2:-}"; }
# Sign in again: the same account, its own logical mailbox ID, a new password.
reimport_dovecot() { import_account "$1" imap.battle.example 993 implicit_tls smtp.battle.example 465 implicit_tls "" "$(logical_of "$1")"; }
record_logical() { # user response
  hex=$(json_get "$2" logical_hex)
  [ -n "$hex" ] && printf '%s' "$hex" >"$temporary/logical/$1"
  return 0
}
logical_of() { cat "$temporary/logical/$1" 2>/dev/null || true; }
import_required() { # scenario user -> 0 when imported (records a FAIL otherwise)
  response=$(import_dovecot "$2")
  if [ "$(json_get "$response" ok)" = True ]; then record_logical "$2" "$response"; return 0; fi
  check "$1" "import-$2" FAIL "error=$(json_get "$response" error) http=$(json_get "$response" http_status) body=$(json_get "$response" http_body)"
  return 1
}
account_field() { # user field  (from /v1/mail/accounts)
  response=$(client_request '{"op":"accounts"}' 60)
  python3 -c 'import json,sys; r=json.loads(sys.argv[1]); a=[x for x in r.get("accounts",[]) if x["identity"]==sys.argv[2]+"@battle.example"]; print(a[0].get(sys.argv[3],"") if a else ("absent" if r.get("ok") else "error:"+r.get("error","")))' "$response" "$1" "$2"
}
membership_count() { node_sql "select count(*) from node_memberships where logical_mailbox=decode('$1','hex')"; }
blocked_tag() { node_sql "select coalesce(string_agg(distinct blocked_error_tag, ','), '') from node_provider_mailboxes where active and logical_mailbox=decode('$1','hex')"; }
readyz() {
  curl --silent --noproxy '*' --max-time 5 --cacert "$shared/tls/ca.crt" \
    --connect-to "node.battle.ts.net:18443:127.0.0.1:$node_port" --output /dev/null --write-out '%{http_code}' \
    https://node.battle.ts.net:18443/readyz 2>/dev/null || true
}
wait_readyz() { # seconds -> 0 when 200
  deadline=$(( $(date +%s) + $1 ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    [ "$(readyz)" = 200 ] && return 0
    sleep 1
  done
  return 1
}
node_up() { [ "$(readyz)" = 200 ] && [ "$(json_get "$(client_request '{"op":"status"}' 60)" ok)" = True ]; }
node_log_excerpt() { # pattern [lines]
  docker logs "$(node_container)" 2>&1 | grep -E "$1" | tail -n "${2:-6}" | cut -c1-330 | sed 's/^/      | /'
}
deliver() { # user subject
  printf 'From: battle@example.org\r\nTo: %s@battle.example\r\nSubject: %s\r\nMessage-ID: <%s@battle.example>\r\nDate: %s\r\n\r\nDelivered during the battle test.\r\n' \
    "$1" "$2" "$(printf '%s' "$2" | tr ' ' '-')" "$(LC_ALL=C date -u '+%a, %d %b %Y %H:%M:%S +0000')" |
    compose exec -T dovecot /dovecot/bin/doveadm -c /etc/dovecot/battle/dovecot.conf save -u "$1@battle.example" -m INBOX
}
wait_subject() { # logical_hex subject seconds -> 0 when the client sees it
  deadline=$(( $(date +%s) + $3 ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    response=$(client_request "{\"op\":\"snapshot-count\",\"logical_hex\":\"$1\",\"subjects_containing\":\"$2\"}" 120)
    case "$(json_get "$response" matching_subjects)" in ''|'[]') ;; *) return 0 ;; esac
    sleep 3
  done
  return 1
}
probe_image='python:3.13-alpine@sha256:399babc8b49529dabfd9c922f2b5eea81d611e4512e3ed250d75bd2e7683f4b0'
dns_lookup() { # server [network] -> one line: the answer or the failure
  docker run --rm --network "${2:-${project}_core}" --entrypoint nslookup "$probe_image" imap.battle.example "$1" 2>&1 |
    sed -En 's/^Address: *([0-9.]+)$/answer \1/p; s/.*(SERVFAIL|NXDOMAIN|REFUSED|timed out|no servers could be reached).*/failure \1/p' | head -1
}
node_dns_lookup() { dns_lookup 127.0.0.11 "container:$(node_container)"; } # the Node's own resolver
set_dns_profile() { # magic|fallback profile
  cp "$shared/dns-profiles/$1-$2.Corefile" "$temporary/dns/$1/Corefile"
  compose restart "${1}dns" >>"$log" 2>&1
  address=$core_prefix.53; [ "$1" = fallback ] && address=$core_prefix.54
  # Wait until the restarted resolver answers with its new profile.
  for _ in $(seq 1 30); do
    answer=$(dns_lookup "$address")
    case "$2:$answer" in healthy:answer*|servfail:failure\ SERVFAIL) break ;; esac
    sleep 1
  done
  note "dns $1=$2 ($answer)"
}
change_password() { # user new-password
  printf '%s' "$2" >"$temporary/passwords/$1"
  write_users
  doveadm kick "$1@battle.example" >>"$log" 2>&1 || true
}
write_users() {
  : >"$temporary/dovecot-users/users.new"
  for user in $users; do
    printf '%s@battle.example:{PLAIN}%s::::::\n' "$user" "$(cat "$temporary/passwords/$user")" >>"$temporary/dovecot-users/users.new"
  done
  chmod 0644 "$temporary/dovecot-users/users.new"
  # Rewrite in place: Docker Desktop keeps serving a renamed bind-mount entry.
  cat "$temporary/dovecot-users/users.new" >"$temporary/dovecot-users/users"
}

# ===========================================================================
# Shared once: the Node binary and image, certificates, corpus.
prepare_shared() {
  note "shared root $shared, evidence $evidence"
  for tool in docker go python3 openssl curl swift; do command -v "$tool" >/dev/null || { note "missing $tool"; exit 1; }; done
  node_port=$(free_port)
  core_prefix=${PLAINPOST_BATTLE_CORE_PREFIX:-$(free_prefix 10 231)}
  mail_prefix=${PLAINPOST_BATTLE_MAIL_PREFIX:-$(free_prefix 10 232)}
  mkdir -p "$shared"/{bin,tls/{node,mail,postgres-node},shim,dns-profiles,corpus,vocab}

  note "building Go binaries and the Node image"
  docker_arch=$(docker version --format '{{.Server.Arch}}')
  for binary in plainpost-sync-node; do
    (cd "$root/Services/PlainpostGo" && GOCACHE="${GOCACHE:-$shared/go-cache}" CGO_ENABLED=0 GOOS=linux GOARCH="$docker_arch" \
      go build -trimpath -ldflags='-s -w' -o "$shared/bin/$binary" "./cmd/$binary") >>"$log" 2>&1
  done
  chmod 0755 "$shared/bin"/*
  if [ -n "${PLAINPOST_BATTLE_NODE_IMAGE:-}" ]; then
    node_image=$PLAINPOST_BATTLE_NODE_IMAGE
  else
    node_image="plainpost-battle-node:$$"
    mkdir -p "$shared/node-image/node-data"
    cp "$shared/bin/plainpost-sync-node" "$shared/node-image/"
    cp "$root/Deploy/acceptance/Dockerfile.sync-node-runtime" "$shared/node-image/Dockerfile"
    docker build --quiet --tag "$node_image" "$shared/node-image" >>"$log" 2>&1
    node_image_built=1
  fi
  note "node image $node_image ($(git -C "$root" rev-parse --short HEAD))"

  note "certificates"
  openssl req -x509 -sha256 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -pkeyopt ec_param_enc:named_curve -nodes -days 2 -subj '/CN=Plainpost Battle CA' \
    -keyout "$shared/tls/ca.key" -out "$shared/tls/ca.crt" >>"$log" 2>&1
  make_certificate() { # dir cn [alt...]
    directory=$1 cn=$2; shift 2
    sans="DNS:$cn"; for alt in "$@"; do sans="$sans,DNS:$alt"; done
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -pkeyopt ec_param_enc:named_curve -nodes -subj "/CN=$cn" -keyout "$directory/server.key" -out "$directory/server.csr" >>"$log" 2>&1
    printf 'subjectAltName=%s\nextendedKeyUsage=serverAuth\n' "$sans" >"$directory/ext"
    openssl x509 -req -sha256 -days 2 -in "$directory/server.csr" -CA "$shared/tls/ca.crt" -CAkey "$shared/tls/ca.key" \
      -CAcreateserial -extfile "$directory/ext" -out "$directory/server.crt" >>"$log" 2>&1
    chmod 0644 "$directory/server.crt" "$directory/server.key"
  }
  make_certificate "$shared/tls/node" node.battle.ts.net
  make_certificate "$shared/tls/mail" imap.battle.example smtp.battle.example imap.purely.example imap.dupuse.example imap.gmailish.example
  make_certificate "$shared/tls/postgres-node" postgres-node
  chmod -R a+rX "$shared/tls/mail"
  cp "$root/Scripts/lib/postgres-tls-entrypoint.sh" "$shared/postgres-tls-entrypoint.sh"; chmod 0755 "$shared/postgres-tls-entrypoint.sh"
  cat >"$shared/node-init.sql" <<'SQL'
CREATE ROLE plainpost_restore_admin LOGIN NOSUPERUSER CREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS;
CREATE ROLE plainpost_restore_stage LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS;
CREATE ROLE plainpost_sync_node LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS;
CREATE DATABASE plainpost_sync_node OWNER plainpost_restore_admin;
REVOKE CONNECT ON DATABASE postgres FROM PUBLIC;
REVOKE CONNECT ON DATABASE template1 FROM PUBLIC;
REVOKE CONNECT ON DATABASE plainpost_sync_node FROM PUBLIC;
GRANT CONNECT ON DATABASE plainpost_sync_node TO plainpost_sync_node;
GRANT CONNECT ON DATABASE postgres TO plainpost_restore_admin;
GRANT CONNECT ON DATABASE plainpost_sync_node TO plainpost_restore_admin;
GRANT plainpost_restore_stage TO plainpost_restore_admin WITH INHERIT TRUE, SET TRUE;
GRANT plainpost_sync_node TO plainpost_restore_admin WITH INHERIT TRUE, SET TRUE;
\connect plainpost_sync_node
REVOKE ALL ON SCHEMA public FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA public TO plainpost_sync_node;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_restore_admin IN SCHEMA public REVOKE ALL ON TABLES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_restore_admin IN SCHEMA public REVOKE ALL ON SEQUENCES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_restore_admin IN SCHEMA public REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;
SQL
  chmod 0644 "$shared/node-init.sql"

  note "DNS profiles (MagicDNS: healthy | servfail; fallback: healthy | servfail)"
  printf '%s.81 node.battle.ts.net\n' "$core_prefix" >"$shared/dns-profiles/tailnet.hosts"
  printf '%s.10 imap.battle.example\n%s.10 smtp.battle.example\n%s.11 imap.purely.example\n%s.12 imap.dupuse.example\n%s.13 imap.gmailish.example\n' \
    "$mail_prefix" "$mail_prefix" "$mail_prefix" "$mail_prefix" "$mail_prefix" >"$shared/dns-profiles/public.hosts"
  cat "$shared/dns-profiles/tailnet.hosts" "$shared/dns-profiles/public.hosts" >"$shared/dns-profiles/all.hosts"
  # MagicDNS on a host that uses Tailscale DNS: answers the tailnet and public names.
  printf '. {\n  hosts /etc/coredns/all.hosts\n  log\n}\n' >"$shared/dns-profiles/magic-healthy.Corefile"
  # MagicDNS on a host that does not: tailnet names only, SERVFAIL for the rest.
  printf 'ts.net {\n  hosts /etc/coredns/tailnet.hosts\n  log\n}\n. {\n  template ANY ANY {\n    rcode SERVFAIL\n  }\n  log\n}\n' >"$shared/dns-profiles/magic-servfail.Corefile"
  printf '. {\n  hosts /etc/coredns/public.hosts\n  log\n}\n' >"$shared/dns-profiles/fallback-healthy.Corefile"
  printf '. {\n  template ANY ANY {\n    rcode SERVFAIL\n  }\n  log\n}\n' >"$shared/dns-profiles/fallback-servfail.Corefile"

  note "mail corpus (medium=$medium_count bulk=$bulk_count gmailish archive=$gmailish_archive sent=$gmailish_sent)"
  cp "$root/Scripts/lib/plainpost_battle_imap_shim.py" "$shared/shim/"
  chmod -R a+rX "$shared/shim"
  python3 -I "$root/Scripts/lib/plainpost_battle_corpus.py" "$shared/corpus" --medium "$medium_count" --bulk "$bulk_count" \
    --gmailish-archive "$gmailish_archive" --gmailish-sent "$gmailish_sent" >>"$log"
  cp "$shared/corpus/manifest.json" "$evidence/corpus-manifest.json"
  chmod -R a+rX "$shared/corpus"
}

# One fresh stack: the Node's database, DNS, mail, a Node set up as a Node
# account from its v3 Server Setup file, and the app client. Returns non-zero (after recording why) when it cannot start.
start_stack() { # scenario
  project="plainpost-battle-$$-$1"
  temporary="$shared/stack-$1"
  control="$temporary/client"
  stack_evidence="$evidence/$1"
  bootstrap_verifier=''
  mkdir -p "$stack_evidence" "$temporary"/{node-secrets,node-public,dovecot/tls,dovecot-dupuse,dovecot-users,passwords,shim-control,dns/{magic,fallback},unraid/{node-data,node-attachments,node-backups,node-receipts},logical} \
    "$control/requests" "$control/responses"
  : >"$stack_evidence/client-calls.log"
  note "stack $project"

  pg_url() { printf 'postgres://%s@postgres-node:5432/%s?sslmode=verify-full&sslrootcert=/run/plainpost-public/postgres-ca.pem' "$1" "$2"; }
  pg_url plainpost_sync_node plainpost_sync_node >"$temporary/node-secrets/node-database-url"
  pg_url plainpost_restore_admin postgres >"$temporary/node-secrets/node-restore-admin-database-url"
  pg_url plainpost_restore_stage plainpost_sync_node >"$temporary/node-secrets/node-restore-stage-database-url"
  openssl rand 32 >"$temporary/node-secrets/node-master-key"
  openssl rand 32 >"$temporary/node-secrets/node-backup-key"
  cp "$shared/tls/node/server.key" "$temporary/node-secrets/node-tls.key"
  chmod 0600 "$temporary/node-secrets"/*
  cp "$shared/tls/ca.crt" "$temporary/node-public/ca.crt"
  cp "$shared/tls/ca.crt" "$temporary/node-public/postgres-ca.pem"
  cp "$shared/tls/node/server.crt" "$temporary/node-public/node-tls.crt"
  chmod 0600 "$temporary/node-public"/*
  chmod 0700 "$temporary/unraid"/*
  for dir in magic fallback; do cp "$shared/dns-profiles/"*.hosts "$temporary/dns/$dir/"; done
  cp "$shared/dns-profiles/magic-healthy.Corefile" "$temporary/dns/magic/Corefile"
  cp "$shared/dns-profiles/fallback-healthy.Corefile" "$temporary/dns/fallback/Corefile"
  cp "$root/Deploy/acceptance/battle/dovecot.conf" "$temporary/dovecot/"
  cp "$root/Deploy/acceptance/battle/dovecot-duplicate-sent.conf" "$temporary/dovecot-dupuse/"
  cp "$shared/tls/mail/server.crt" "$shared/tls/mail/server.key" "$temporary/dovecot/tls/"
  for user in $users; do openssl rand -hex 12 | tr -d '\n' >"$temporary/passwords/$user"; done
  write_users
  chmod -R a+rX "$temporary/dns" "$temporary/dovecot" "$temporary/dovecot-dupuse" "$temporary/dovecot-users" "$temporary/shim-control"

  compose --profile seed run --rm mail-seed >>"$log" 2>&1
  compose up -d postgres-node magicdns fallbackdns dovecot dovecot-dupuse purelymail gmailish >>"$log" 2>&1
  for _ in $(seq 1 60); do
    [ "$(docker inspect --format '{{.State.Health.Status}}' "$(compose ps -q dovecot)")" = healthy ] && break
    sleep 1
  done
  # Folders the corpus cannot express: nested, modified UTF-7, \Noselect parents.
  for user in plain purely; do
    doveadm mailbox create -u "$user@battle.example" "Projects/2026/Q4" "Entwürfe" "日本語/メモ" >>"$log" 2>&1
  done
  for user in poison medium bulk; do doveadm mailbox status -u "$user@battle.example" messages INBOX >>"$log" 2>&1; done
  doveadm mailbox status -u gmailish@battle.example messages '*' >>"$log" 2>&1

  # Installation identity, owner bootstrap, then the Node in the Unraid shape.
  compose up -d sync-node >>"$log" 2>&1
  identity="$temporary/installation-identity.json"
  for _ in $(seq 1 60); do
    docker exec "$(node_container)" /plainpost-sync-node installation-identity >"$identity" 2>>"$log" && [ -s "$identity" ] && break
    sleep 1
  done
  compose stop sync-node >>"$log" 2>&1
  python3 "$root/Deploy/sync-node/scripts/provision-owner-bootstrap.py" "$identity" https://node.battle.ts.net:18443 \
    "$temporary/bootstrap" >"$temporary/bootstrap-receipt.json" 2>>"$log" ||
    { check "${1%%_*}" stack-setup FAIL "owner bootstrap provisioning failed"; return 1; }
  cp "$temporary/bootstrap/node-bootstrap-verifier.json" "$temporary/node-secrets/node-bootstrap-verifier.json"
  chmod 0600 "$temporary/node-secrets/node-bootstrap-verifier.json"
  bootstrap_profile=$(find "$temporary/bootstrap" -type f -name '*.plainpostserver' -print | head -1)
  bootstrap_verifier=/run/secrets/node-bootstrap-verifier.json
  compose up -d --force-recreate sync-node >>"$log" 2>&1

  (
    cd "$root" &&
    PLAINPOST_SYNC_NODE_BATTLE_CONTROL_ROOT="$control" \
    PLAINPOST_SYNC_NODE_BATTLE_BOOTSTRAP_PROFILE="$bootstrap_profile" \
    PLAINPOST_SYNC_NODE_BATTLE_CA_FILE="$shared/tls/ca.crt" \
    PLAINPOST_SYNC_NODE_BATTLE_NODE_RESOLVE="node.battle.ts.net:18443:127.0.0.1:$node_port" \
      exec "$root/Scripts/swift-test-isolated.sh" --filter SyncNodeBattleClientLiveTests
  ) >"$control/swift.log" 2>&1 &
  swift_pid=$!
  deadline=$(( $(date +%s) + ${PLAINPOST_BATTLE_CLIENT_TIMEOUT:-1500} ))
  while [ ! -f "$control/stage-ready" ]; do
    if ! kill -0 "$swift_pid" 2>/dev/null || [ "$(date +%s)" -ge "$deadline" ]; then
      check "${1%%_*}" "node-runtime-ready-in-unraid-shape" FAIL "the app could not set up the Node account or reach /readyz (client.log, sync-node.log)"
      node_log_excerpt 'attachment|startup stage failed|"level":"ERROR"' 4 | tee -a "$results"
      return 1
    fi
    sleep 2
  done
  check "${1%%_*}" "node-runtime-ready-in-unraid-shape" PASS "Node account set up; /readyz 200 with attachments, backups and receipts mounted inside the data mount"
}

# --- a ----------------------------------------------------------------------
scenario_a() {
  response=$(import_dovecot plain)
  if [ "$(json_get "$response" ok)" = True ]; then
    record_logical plain "$response"
    check a "import-dovecot" PASS "state=$(json_get "$response" state) folders=$(json_get "$response" assignments | python3 -c 'import json,sys; print(len(json.load(sys.stdin)))')"
  else
    check a "import-dovecot" FAIL "error=$(json_get "$response" error) http=$(json_get "$response" http_status) body=$(json_get "$response" http_body)"
  fi
  response=$(import_account purely imap.purely.example 993 implicit_tls smtp.battle.example 587 starttls)
  vocab_set purelymail "$(json_get "$response" ok):$(json_get "$response" error)"
  if [ "$(json_get "$response" ok)" = True ]; then
    record_logical purely "$response"
    check a "import-purelymail-profile" PASS "state=$(json_get "$response" state)"
  else
    check a "import-purelymail-profile" FAIL "the app gets error=$(json_get "$response" error) http=$(json_get "$response" http_status) body=$(json_get "$response" http_body)"
    { printf '      shim log:\n'; compose logs --no-color purelymail 2>&1 | grep -E 'BAD|BYE' | tail -3 | sed 's/^/      | /'
      printf '      node log:\n'; node_log_excerpt 'imap_import|discovery|provider import' 4; } | tee -a "$results"
  fi
  response=$(import_account dupuse imap.dupuse.example 993 implicit_tls smtp.battle.example 465 implicit_tls)
  vocab_set duplicate_sent "$(json_get "$response" ok):$(json_get "$response" error)"
  if [ "$(json_get "$response" ok)" = True ]; then
    check a "import-duplicate-special-use" PASS "two \\Sent folders (Sent, Sent Messages): state=$(json_get "$response" state)"
  else
    check a "import-duplicate-special-use" FAIL "two \\Sent folders (stock Dovecot default): the app gets error=$(json_get "$response" error) http=$(json_get "$response" http_status)"
    node_log_excerpt 'discovery failed' 1 | tee -a "$results"
  fi
  printf 'not-the-password' >"$temporary/passwords/wrong"
  response=$(import_dovecot spare2 "$temporary/passwords/wrong")
  vocab_wrong_password=$(json_get "$response" error)
  vocab_set wrong_password "$vocab_wrong_password"
  if [ "$(json_get "$response" ok)" = False ] && [ "$vocab_wrong_password" = problem:unauthorized ]; then
    check a "import-wrong-password" PASS "error=problem:unauthorized (sign in again)"
  else
    check a "import-wrong-password" FAIL "want problem:unauthorized, got ok=$(json_get "$response" ok) error=$vocab_wrong_password http=$(json_get "$response" http_status) body=$(json_get "$response" http_body)"
  fi
  scenario_outcome a "import through the client API"
}

# --- c ----------------------------------------------------------------------
scenario_c() {
  response=$(import_dovecot medium)
  if [ "$(json_get "$response" ok)" != True ]; then
    check c "import-medium" FAIL "error=$(json_get "$response" error) body=$(json_get "$response" http_body)"
    scenario_outcome c "restart mid-sync"; return
  fi
  record_logical medium "$response"
  hex=$(logical_of medium)
  restarts=''
  last=0; stall_since=$(date +%s); deadline=$(( $(date +%s) + sync_timeout ))
  for mark in 30 80; do
    target=$(( medium_count * mark / 100 ))
    while :; do
      count=$(membership_count "$hex"); count=${count:-0}
      [ "$count" -ge "$target" ] && break
      if [ "$count" -gt "$last" ]; then last=$count; stall_since=$(date +%s); fi
      if [ $(( $(date +%s) - stall_since )) -gt 180 ] || [ "$(date +%s)" -ge "$deadline" ]; then
        check c "progress-to-$mark%" FAIL "sync stalled at $count/$medium_count (blocked=$(blocked_tag "$hex"))"
        node_log_excerpt 'runtime-provider-failure|provider failure|ERROR' 6 | tee -a "$results"
        scenario_outcome c "restart mid-sync"; return
      fi
      sleep 1
    done
    if [ "$count" -ge "$medium_count" ]; then
      check c "restart-at-$mark%" FAIL "inconclusive: sync finished before the restart point; raise PLAINPOST_BATTLE_MEDIUM"
      continue
    fi
    started=$(date +%s)
    docker restart --timeout 10 "$(node_container)" >>"$log" 2>&1
    if wait_readyz "$ready_timeout"; then
      check c "restart-at-$mark%" PASS "restarted at $count/$medium_count; /readyz 200 after $(( $(date +%s) - started ))s"
    else
      check c "restart-at-$mark%" FAIL "restarted at $count/$medium_count; /readyz not 200 within ${ready_timeout}s (got $(readyz)): the app cannot reach the Node while the first sync resumes"
      node_log_excerpt 'worker readiness|startup stage failed' 2 | tee -a "$results"
    fi
    restarts="$restarts $mark"
    stall_since=$(date +%s)
  done
  while :; do
    count=$(membership_count "$hex"); count=${count:-0}
    [ "$count" -ge "$medium_count" ] && break
    if [ "$count" -gt "$last" ]; then last=$count; stall_since=$(date +%s); fi
    if [ $(( $(date +%s) - stall_since )) -gt 180 ] || [ "$(date +%s)" -ge "$deadline" ]; then break; fi
    sleep 2
  done
  if [ "$count" -ge "$medium_count" ]; then wait_readyz "$ready_timeout"; fi
  state=$(account_field medium state)
  snapshot=$(client_request "{\"op\":\"snapshot-count\",\"logical_hex\":\"$hex\"}" 600)
  seen=$(json_get "$snapshot" count)
  if [ "$count" = "$medium_count" ] && [ "$seen" = "$medium_count" ] && [ "$state" = ready ]; then
    check c "resumes-to-complete" PASS "all $medium_count messages, none duplicated (memberships=$count, client snapshot=$seen), account ready"
  else
    check c "resumes-to-complete" FAIL "memberships=$count client-snapshot=$seen want $medium_count; account state=$state blocked=$(blocked_tag "$hex") readyz=$(readyz)"
    node_log_excerpt 'runtime-provider-failure|startup stage failed|worker readiness' 2 | tee -a "$results"
  fi
  scenario_outcome c "restart mid-sync"
}

# --- b ----------------------------------------------------------------------
scenario_b_bulk() {
  response=$(import_dovecot bulk)
  if [ "$(json_get "$response" ok)" = True ]; then record_logical bulk "$response"; check b "import-bulk" PASS "state=$(json_get "$response" state)"
  else check b "import-bulk" FAIL "error=$(json_get "$response" error) body=$(json_get "$response" http_body)"; fi
  if [ -n "$(logical_of bulk)" ]; then
    hex=$(logical_of bulk); last=0; stall_since=$(date +%s)
    # The whole mailbox must arrive; PLAINPOST_BATTLE_BULK_QUICK=1 stops at the
    # first pages, which already prove UID SEARCH ALL was read.
    goal=$bulk_count; [ "${PLAINPOST_BATTLE_BULK_QUICK:-0}" = 1 ] && goal=200
    deadline=$(( $(date +%s) + ${PLAINPOST_BATTLE_BULK_TIMEOUT:-5400} ))
    while [ "$(date +%s)" -lt "$deadline" ]; do
      count=$(membership_count "$hex"); count=${count:-0}
      [ "$count" -ge "$goal" ] && break
      [ -n "$(blocked_tag "$hex")" ] && break
      if [ "$count" -gt "$last" ]; then last=$count; stall_since=$(date +%s); fi
      [ $(( $(date +%s) - stall_since )) -gt 240 ] && break
      sleep 3
    done
    blocked=$(blocked_tag "$hex"); state=$(account_field bulk state)
    line=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["users"]["bulk"]["search_line_bytes"])' "$shared/corpus/manifest.json")
    if [ "$count" -ge "$goal" ] && [ -z "$blocked" ]; then
      check b "bulk-uid-search-over-64kib" PASS "$count/$bulk_count messages synced past a $line-byte UID SEARCH ALL answer (account $state)"
    else
      check b "bulk-uid-search-over-64kib" FAIL "$count/$bulk_count messages; UID SEARCH ALL answer is $line bytes; mailbox blocked=${blocked:-none}; account=$state"
      node_log_excerpt 'runtime-provider-failure|startup stage failed' 2 | tee -a "$results"
    fi
  fi

}

scenario_b_poison() {
  # Its own stack: a poison message that stops the runtime must not hide the
  # bulk result, and the reverse.
  response=$(import_dovecot poison)
  if [ "$(json_get "$response" ok)" = True ]; then record_logical poison "$response"; check b "import-poison" PASS "state=$(json_get "$response" state)"
  else check b "import-poison" FAIL "error=$(json_get "$response" error) body=$(json_get "$response" http_body)"; fi
  if [ -n "$(logical_of poison)" ]; then
    hex=$(logical_of poison); deadline=$(( $(date +%s) + 600 )); good=0; snapshot='{}'
    while [ "$(date +%s)" -lt "$deadline" ]; do
      snapshot=$(client_request "{\"op\":\"snapshot-count\",\"logical_hex\":\"$hex\",\"subjects_containing\":\"good \"}" 300)
      good=$(json_get "$snapshot" matching_subjects | python3 -c 'import json,sys; print(len(json.load(sys.stdin) or []))' 2>/dev/null || echo 0)
      [ "$good" -ge 30 ] && break
      [ -n "$(blocked_tag "$hex")" ] && break
      sleep 5
    done
    sleep 3
    total=$(json_get "$snapshot" count); blocked=$(blocked_tag "$hex"); state=$(account_field poison state)
    if [ "$good" -ge 30 ] && [ -z "$blocked" ] && [ "$state" = ready ]; then
      check b "poison-mailbox-first-sync" PASS "30/30 good messages, $total messages in all, mailbox not blocked, account ready"
    else
      check b "poison-mailbox-first-sync" FAIL "good=$good/30 visible=${total:-none}; mailbox blocked=${blocked:-none}; account=$state"
      node_log_excerpt 'runtime-provider-failure|startup stage failed' 2 | tee -a "$results"
    fi
    if [ "$good" -ge 30 ]; then
      missing=$(client_request "{\"op\":\"snapshot-count\",\"logical_hex\":\"$hex\",\"subjects_containing\":\"poison \"}" 300 |
        python3 -c 'import json,sys; seen=json.load(sys.stdin).get("matching_subjects") or []; names=json.load(open(sys.argv[1]))["poison"]; print(",".join(n for n in names if not any(("poison "+n) in s for s in seen)) or "none")' "$shared/corpus/manifest.json")
      check b "poison-messages-visible" INFO "poison messages the client cannot see (recorded/omitted, or no parsable subject): $missing"
    fi
    if [ "$(readyz)" = 200 ] && [ "$(json_get "$(client_request '{"op":"status"}' 60)" ok)" = True ]; then
      check b "runtime-survives-poison" PASS "/readyz 200 and status answers"
    else
      check b "runtime-survives-poison" FAIL "after the poison mailbox the Node runtime is down: /readyz $(readyz), status $(json_get "$(client_request '{"op":"status"}' 60)" error); every account is unavailable to the app"
      node_log_excerpt 'startup stage failed|startup readiness lifecycle' 2 | tee -a "$results"
    fi
  fi
  attachments=$(find "$temporary/unraid/node-attachments" -type f 2>/dev/null | wc -l | tr -d ' ')
  check b "attachments-in-nested-mount" INFO "$attachments files under the nested attachment mount"
}


# --- d ----------------------------------------------------------------------
scenario_d() {
  import_required d plain || { scenario_outcome d "blocked mailbox then restart"; return; }
  import_required d poison || { scenario_outcome d "blocked mailbox then restart"; return; }
  hex=$(logical_of poison); forced=''
  for _ in $(seq 1 100); do [ -n "$(blocked_tag "$hex")" ] && break; sleep 3; done
  if [ -z "$(blocked_tag "$hex")" ]; then
    # The corpus no longer blocks the mailbox (poison handling is fixed): block
    # it on authentication so the restart still has to face a blocked mailbox.
    change_password poison "$(openssl rand -hex 12)"
    deliver poison "battle force block"
    for _ in $(seq 1 60); do [ -n "$(blocked_tag "$hex")" ] && break; sleep 3; done
    forced=' (forced: password changed)'
  fi
  blocked=$(blocked_tag "$hex")
  if [ -z "$blocked" ]; then
    check d "blocked-mailbox-present" FAIL "could not get a durably blocked mailbox to restart with"
    scenario_outcome d "blocked mailbox then restart"; return
  fi
  check d "blocked-mailbox-present" INFO "poison@ INBOX blocked_error_tag=$blocked$forced; before the restart /readyz=$(readyz)"
  started=$(date +%s)
  docker restart --timeout 10 "$(node_container)" >>"$log" 2>&1
  if wait_readyz "$ready_timeout"; then
    check d "runtime-starts-after-restart" PASS "/readyz 200 after $(( $(date +%s) - started ))s"
  else
    check d "runtime-starts-after-restart" FAIL "/readyz $(readyz) for ${ready_timeout}s after a restart with one blocked mailbox"
    node_log_excerpt 'startup stage failed|runtime-provider-failure' 2 | tee -a "$results"
  fi
  response=$(client_request '{"op":"status"}' 60)
  vocab_set restart_status "$(json_get "$response" ok):$(json_get "$response" error):$(json_get "$response" state)"
  if [ "$(json_get "$response" ok)" = True ]; then
    check d "status-after-restart" PASS "status state=$(json_get "$response" state)"
  else
    check d "status-after-restart" FAIL "the app's status call gets $(json_get "$response" error) (http $(json_get "$response" http_status))"
  fi
  deliver plain "battle after blocked restart"
  if wait_subject "$(logical_of plain)" "battle after blocked restart" 240; then
    check d "other-account-syncs" PASS "new mail for plain@ reached the client"
  else
    check d "other-account-syncs" FAIL "new mail for plain@ did not reach the client within 240s (plain@ $(account_field plain state))"
  fi
  scenario_outcome d "blocked mailbox then restart"
}

# --- e ----------------------------------------------------------------------
scenario_e() {
  import_required e plain || { scenario_outcome e "DNS and network failures"; return; }
  set_dns_profile magic servfail
  check e "magicdns-profile" INFO "MagicDNS stand-in answers imap.battle.example: $(dns_lookup "$core_prefix.53"); the Node's resolver answers: $(node_dns_lookup)"
  response=$(import_dovecot rotate)
  if [ "$(json_get "$response" ok)" = True ]; then
    check e "magicdns-servfail-fallback-used" PASS "with MagicDNS answering SERVFAIL, the import resolved imap.battle.example through the fallback"
  else
    check e "magicdns-servfail-fallback-used" FAIL "with MagicDNS SERVFAIL and a healthy fallback the import failed: error=$(json_get "$response" error) body=$(json_get "$response" http_body)"
  fi
  set_dns_profile fallback servfail
  check e "both-resolvers-fail-profile" INFO "the Node's resolver answers imap.battle.example: $(node_dns_lookup)"
  response=$(import_dovecot spare)
  vocab_set dns_outage "$(json_get "$response" error)"; vocab_set dns_outage_body "$(json_get "$response" http_body)"
  elapsed=$(( $(json_get "$response" elapsed_ms | sed 's/^$/0/') / 1000 ))
  if [ "$(json_get "$response" ok)" = False ] && [ "$elapsed" -le 60 ] && [ "${response#*harness:}" = "$response" ]; then
    check e "dns-outage-import-answers" PASS "error after ${elapsed}s: $(json_get "$response" error) $(json_get "$response" http_body)"
  else
    check e "dns-outage-import-answers" FAIL "with no resolver answering, the app's import got $(json_get "$response" error) after ${elapsed}s"
    tail -3 "$control/client.log" 2>/dev/null | sed 's/^/      | /' | tee -a "$results"
  fi
  if node_up; then
    check e "node-up-during-dns-outage" PASS "/readyz 200 and status answers while DNS fails"
  else
    check e "node-up-during-dns-outage" FAIL "the Node looked down while only DNS failed (readyz=$(readyz))"
  fi
  set_dns_profile fallback healthy
  set_dns_profile magic healthy
  response=$(import_dovecot spare)
  if [ "$(json_get "$response" ok)" = True ]; then
    check e "dns-recovery" PASS "the same import succeeds once DNS answers again"
  else
    check e "dns-recovery" FAIL "error=$(json_get "$response" error) body=$(json_get "$response" http_body)"
  fi

  # The mail server becomes unreachable; DNS keeps answering.
  dovecot_container=$(compose ps -q dovecot)
  docker network disconnect "${project}_mail" "$dovecot_container" >>"$log" 2>&1
  note "dovecot disconnected from the mail network"
  response=$(import_dovecot spare2)
  elapsed=$(( $(json_get "$response" elapsed_ms | sed 's/^$/0/') / 1000 ))
  vocab_set disconnect_import "$(json_get "$response" error)"; vocab_set disconnect_import_body "$(json_get "$response" http_body)"
  if [ "$(json_get "$response" ok)" = False ] && [ "$elapsed" -le 60 ] && [ "${response#*harness:}" = "$response" ]; then
    check e "unreachable-server-import-answers" PASS "error after ${elapsed}s: $(json_get "$response" error) $(json_get "$response" http_body)"
  else
    check e "unreachable-server-import-answers" FAIL "with the mail server unreachable the app's import got $(json_get "$response" error) after ${elapsed}s"
  fi
  plain_state=''
  for _ in $(seq 1 36); do
    plain_state=$(account_field plain state)
    [ "$plain_state" != ready ] && break
    sleep 5
  done
  if [ "$plain_state" = degraded ]; then
    check e "unreachable-account-degraded" PASS "plain@ reported degraded while its server is unreachable"
  else
    check e "unreachable-account-degraded" FAIL "plain@ reported '$plain_state' for 3 minutes while its mail server was unreachable"
  fi
  if node_up; then check e "node-up-while-server-unreachable" PASS "/readyz 200 and status answers"
  else check e "node-up-while-server-unreachable" FAIL "/readyz $(readyz) while only the mail server is unreachable"; fi
  docker network connect --ip "$mail_prefix.10" "${project}_mail" "$dovecot_container" >>"$log" 2>&1
  note "dovecot reconnected"
  deliver plain "battle after reconnect"
  if wait_subject "$(logical_of plain)" "battle after reconnect" 300; then
    state=''
    for _ in $(seq 1 20); do state=$(account_field plain state); [ "$state" = ready ] && break; sleep 3; done
    if [ "$state" = ready ]; then check e "unreachable-recovery" PASS "mail delivered after the server came back arrived; plain@ ready"
    else check e "unreachable-recovery" FAIL "mail arrived but plain@ is '$state'"; fi
  else
    check e "unreachable-recovery" FAIL "mail delivered after the server came back did not arrive within 300s (plain@ $(account_field plain state), readyz=$(readyz))"
    node_log_excerpt 'startup stage failed|runtime-provider-failure' 2 | tee -a "$results"
  fi
  scenario_outcome e "DNS and network failures"
}

# --- f ----------------------------------------------------------------------
scenario_f() {
  import_required f plain && import_required f rotate || { scenario_outcome f "password changed"; return; }
  change_password rotate "$(openssl rand -hex 12)"
  deliver rotate "battle after password change"
  state=''
  for _ in $(seq 1 60); do
    state=$(account_field rotate state)
    [ "$state" = authentication_required ] && break
    sleep 3
  done
  vocab_set auth_state "$state"
  if [ "$state" = authentication_required ]; then
    check f "account-authentication-required" PASS "rotate@ is authentication_required"
  else
    check f "account-authentication-required" FAIL "the app sees rotate@ as '$state' 3 minutes after its password changed (mailbox blocked=$(blocked_tag "$(logical_of rotate)"))"
  fi
  if node_up; then
    check f "node-not-down" PASS "/readyz 200 and status answers"
  else
    check f "node-not-down" FAIL "one account's changed password took the Node down: /readyz $(readyz)"
    node_log_excerpt 'startup stage failed|runtime-provider-failure' 2 | tee -a "$results"
  fi
  deliver plain "battle beside a changed password"
  if wait_subject "$(logical_of plain)" "battle beside a changed password" 180; then
    check f "other-account-syncs" PASS "plain@ still receives mail"
  else
    check f "other-account-syncs" FAIL "plain@ stopped receiving mail after another account's password changed (plain@ $(account_field plain state))"
  fi
  response=$(reimport_dovecot rotate)
  if [ "$(json_get "$response" ok)" = True ]; then
    state=''
    for _ in $(seq 1 40); do state=$(account_field rotate state); [ "$state" = ready ] && break; sleep 3; done
    if [ "$state" = ready ]; then check f "sign-in-again-recovers" PASS "re-import with the new password: $(json_get "$response" state), account ready"
    else check f "sign-in-again-recovers" FAIL "re-import $(json_get "$response" state) but the account is '$state'"; fi
  else
    check f "sign-in-again-recovers" FAIL "signing in again with the new password failed: $(json_get "$response" error)"
  fi
  scenario_outcome f "password changed"
}

# --- g ----------------------------------------------------------------------
opaque() { # error body -> 0 when the app only learns "unavailable"
  [ "$1" = problem:unavailable ] && python3 -c 'import json,sys; b=json.loads(sys.argv[1] or "{}"); sys.exit(0 if set(b) <= {"type","status","title","category","kind","version"} else 1)' "$2" 2>/dev/null
}
scenario_g() {
  value=$(vocab_get wrong_password)
  if [ -n "$value" ]; then
    [ "$value" = problem:unauthorized ] && check g "wrong-password-import" PASS "unauthorized" ||
      check g "wrong-password-import" FAIL "the app gets '$value' for a wrong password; want problem:unauthorized"
  fi
  value=$(vocab_get purelymail)
  if [ -n "$value" ]; then
    [ "${value%%:*}" = True ] && check g "purelymail-import" PASS "imported" ||
      check g "purelymail-import" FAIL "the app gets '${value#*:}' for a server without LIST-EXTENDED/SPECIAL-USE that says BYE after BAD"
  fi
  value=$(vocab_get duplicate_sent)
  if [ -n "$value" ]; then
    [ "${value%%:*}" = True ] && check g "duplicate-sent-import" PASS "imported" ||
      check g "duplicate-sent-import" FAIL "the app gets '${value#*:}' for a server with two \\Sent folders"
  fi
  for case_name in dns_outage disconnect_import; do
    value=$(vocab_get "$case_name"); body=$(vocab_get "${case_name}_body")
    [ -n "$value" ] || continue
    label=$([ "$case_name" = dns_outage ] && echo "the mail server's name did not resolve" || echo "the mail server is unreachable")
    if opaque "$value" "$body"; then
      check g "$(printf '%s' "$case_name" | tr _ -)" FAIL "opaque: the app gets only '$value' ${body:+($body)}; nothing says $label"
    else
      check g "$(printf '%s' "$case_name" | tr _ -)" PASS "$value $body"
    fi
  done
  value=$(vocab_get auth_state)
  if [ -n "$value" ]; then
    [ "$value" = authentication_required ] && check g "password-changed-state" PASS "authentication_required" ||
      check g "password-changed-state" FAIL "the app sees '$value'; want authentication_required"
  fi
  value=$(vocab_get restart_status)
  if [ -n "$value" ]; then
    case "$value" in
      True:*) check g "status-after-blocked-restart" PASS "status answers (${value##*:})" ;;
      *) check g "status-after-blocked-restart" FAIL "the app gets '$(printf '%s' "$value" | cut -d: -f2-3)' from status after a restart with a blocked mailbox" ;;
    esac
  fi
  scenario_outcome g "client-visible error vocabulary"
}

# --- h ----------------------------------------------------------------------
# The production first sync of a real Gmail account ran at one page of 100
# messages per ~9 minutes: every message cost three or four round trips and
# Gmail answers each command a second or more late. The latency endpoint
# answers every command $latency_ms ms late, so a Node that pays per message
# blows the budget below by an order of magnitude, while one that pays per
# page meets it easily.
inbox_members() { node_sql "select count(*) from node_memberships where logical_mailbox=decode('$1','hex') and provider_mailbox_id='INBOX'"; }

# Steady state after the first sync: every folder is caught up, so the Node
# only waits for mail (IDLE and polls) and reads what changed. Over
# $steady_seconds the latency endpoint must send under 1% of the account's
# mailbox size, mail delivered halfway must arrive within
# $steady_new_mail_budget s, and no LOGIN may follow an IDLE that reached its
# deadline (the poll deadline is a minute, so several do).
steady_state_h() { # logical_hex
  # The account's size is that of its generated Maildir messages.
  mailbox_bytes=$(python3 -c 'import os,sys; print(sum(os.path.getsize(os.path.join(d, f)) for d, _, files in os.walk(sys.argv[1]) for f in files if os.path.basename(d) in ("cur", "new")))' "$shared/corpus/gmailish/mail")
  started=$(date +%s)
  half=$(( started + steady_seconds / 2 ))
  ended=$(( started + steady_seconds ))
  delivered=''; arrived=''
  while [ "$(date +%s)" -lt "$ended" ]; do
    now=$(date +%s)
    if [ -z "$delivered" ] && [ "$now" -ge "$half" ]; then
      before=$(inbox_members "$1")
      deliver gmailish "battle steady state" >>"$log" 2>&1
      delivered=$now
    fi
    if [ -n "$delivered" ] && [ -z "$arrived" ] && [ "$(inbox_members "$1")" -gt "$before" ]; then
      arrived=$(( now - delivered ))
    fi
    sleep 1
  done
  report=$(compose logs --no-color gmailish 2>/dev/null | python3 -c '
import re, sys
start, end = float(sys.argv[1]), float(sys.argv[2])
sent = commands = logins = fetches = idles = 0
names = {}
for line in sys.stdin:
    m = re.search(r"reply bytes=(\d+) at=([\d.]+)", line)
    if m and start <= float(m.group(2)) < end:
        sent += int(m.group(1))
    m = re.search(r"command name=(\S+) at=([\d.]+)", line)
    if m and start <= float(m.group(2)) < end:
        commands += 1
        name = m.group(1)
        names[name] = names.get(name, 0) + 1
        logins += name in ("LOGIN", "AUTHENTICATE")
        fetches += name == "UID_FETCH"
        idles += name == "IDLE"
print(sent, commands, logins, fetches, idles, ",".join("%s=%d" % item for item in sorted(names.items())) or "-")' "$started" "$ended")
  read -r sent commands logins fetches idles names <<EOF
$report
EOF
  limit=$(( mailbox_bytes / 100 ))
  check h "steady-state-commands" INFO "${steady_seconds}s after the first sync: $commands IMAP commands ($names), $idles IDLE, ${sent} bytes sent by the server; mailbox ${mailbox_bytes} bytes"
  if [ "${mailbox_bytes:-0}" -gt 0 ] && [ "${sent:-0}" -lt "$limit" ]; then
    check h "steady-state-download" PASS "${sent} bytes in ${steady_seconds}s, $(python3 -c 'import sys; print("%.3f" % (100 * int(sys.argv[1]) / int(sys.argv[2])))' "$sent" "$mailbox_bytes")% of the ${mailbox_bytes}-byte mailbox (limit 1%)"
  else
    check h "steady-state-download" FAIL "${sent:-?} bytes in ${steady_seconds}s against a ${mailbox_bytes:-?}-byte mailbox (limit 1%: $limit): the steady state reads folders again"
  fi
  if [ -n "$arrived" ] && [ "$arrived" -le "$steady_new_mail_budget" ]; then
    check h "steady-state-new-mail" PASS "mail delivered in steady state arrived after ${arrived}s (budget ${steady_new_mail_budget}s)"
  else
    check h "steady-state-new-mail" FAIL "mail delivered in steady state ${arrived:+arrived only after ${arrived}s}${arrived:-did not arrive}; budget ${steady_new_mail_budget}s"
  fi
  if [ "${logins:-1}" = 0 ] && [ "${idles:-0}" -ge 2 ]; then
    check h "steady-state-no-relogin" PASS "no LOGIN in ${steady_seconds}s of steady state across $idles IDLE"
  else
    check h "steady-state-no-relogin" FAIL "$logins LOGIN across $idles IDLE in ${steady_seconds}s of steady state; an IDLE at its deadline must keep its connection"
  fi
}

scenario_h() {
  response=$(import_account gmailish imap.gmailish.example 993 implicit_tls smtp.battle.example 465 implicit_tls)
  if [ "$(json_get "$response" ok)" != True ]; then
    check h "import-gmailish" FAIL "error=$(json_get "$response" error) http=$(json_get "$response" http_status) body=$(json_get "$response" http_body)"
    scenario_outcome h "first sync throughput"; return
  fi
  record_logical gmailish "$response"
  hex=$(logical_of gmailish)
  started=$(date +%s)
  read -r total pages inbox_count inbox_pages folders <<EOF
$(python3 -c 'import json,math,sys; f=json.load(open(sys.argv[1]))["users"]["gmailish"]["folders"]; print(sum(f.values()), sum(math.ceil(n/100) for n in f.values()), f["INBOX"], math.ceil(f["INBOX"]/100), len(f))' "$shared/corpus/manifest.json")
EOF
  # A page costs SELECT, UID SEARCH, one FETCH for metadata and headers and
  # one per body layout, plus its commit: allow 8 commands and 0.75 s a page.
  # INBOX may wait one page of every other folder for each of its own.
  per_page=$(python3 -c 'import sys; print(8 * int(sys.argv[1]) / 1000 + 0.75)' "$latency_ms")
  budget=$(python3 -c 'import sys; print(int(90 + int(sys.argv[1]) * float(sys.argv[2])))' "$pages" "$per_page")
  inbox_budget=$(python3 -c 'import sys; print(int(30 + int(sys.argv[1]) * int(sys.argv[2]) * float(sys.argv[3])))' "$inbox_pages" "$folders" "$per_page")
  check h "first-sync-budget" INFO "$total messages in $folders folders = $pages pages; ${latency_ms} ms per command, ${per_page}s per page: whole account ${budget}s, INBOX ${inbox_budget}s"

  inbox_done=''; all_done=''; delivered_at=''; arrived=''; views=0
  deadline=$(( started + budget ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    row=$(node_sql "select count(*), count(*) filter (where baseline_state<>'complete'), count(*) filter (where baseline_state='complete' and provider_mailbox_id='INBOX') from node_provider_mailboxes where active and logical_mailbox=decode('$hex','hex')")
    IFS='|' read -r views incomplete inbox <<EOF
$row
EOF
    now=$(date +%s)
    if [ -z "$inbox_done" ] && [ "${inbox:-0}" = 1 ]; then
      inbox_done=$(( now - started ))
      # New mail while the large folders are still on their first sync.
      if [ "${incomplete:-0}" != 0 ]; then deliver gmailish "battle during first sync" >>"$log" 2>&1; delivered_at=$now; fi
    fi
    if [ -n "$delivered_at" ] && [ -z "$arrived" ] && [ "$(inbox_members "$hex")" -gt "$inbox_count" ]; then
      arrived=$(( now - delivered_at ))
      during_incomplete=$incomplete
    fi
    if [ "${views:-0}" -gt 0 ] && [ "${incomplete:-1}" = 0 ]; then all_done=$(( now - started )); break; fi
    sleep 2
  done
  ended=$(date +%s)
  count=$(membership_count "$hex"); count=${count:-0}
  elapsed=$(( ended - started ))
  rate=$(python3 -c 'import sys; print("%.1f" % (int(sys.argv[1]) / max(1, int(sys.argv[2]))))' "$count" "$elapsed")
  per_folder=$(node_sql "select string_agg(provider_mailbox_id || '=' || baseline_state || ':' || coalesce(m.n, 0), ' ' order by provider_mailbox_id) from node_provider_mailboxes p left join (select provider_mailbox_id id, count(*) n from node_memberships where logical_mailbox=decode('$hex','hex') group by 1) m on m.id=p.provider_mailbox_id where p.active and p.logical_mailbox=decode('$hex','hex')")
  if [ -n "$all_done" ]; then
    check h "first-sync-within-budget" PASS "all $folders folders complete after ${all_done}s (budget ${budget}s): $count messages, $rate messages/s"
  else
    more=$(python3 -c 'import sys; print(int((int(sys.argv[1]) - int(sys.argv[2])) / max(0.01, float(sys.argv[3])) / 60))' "$total" "$count" "$rate")
    check h "first-sync-within-budget" FAIL "after ${budget}s only $count/$total messages ($rate messages/s; the rest needs ~$more more minutes): $per_folder"
    node_log_excerpt 'baseline progress|runtime-provider-failure' 3 | tee -a "$results"
  fi
  if [ -n "$inbox_done" ] && [ "$inbox_done" -le "$inbox_budget" ]; then
    check h "inbox-first" PASS "INBOX's first sync finished after ${inbox_done}s (budget ${inbox_budget}s)"
  else
    check h "inbox-first" FAIL "INBOX's first sync ${inbox_done:+finished only after ${inbox_done}s}${inbox_done:-did not finish}; budget ${inbox_budget}s"
  fi

  # Whatever the Node spent the connection on while a folder was still on its
  # first sync: no IDLE may hold it longer than a short check.
  first_sync_end=$(( started + ${all_done:-$elapsed} ))
  idle_report=$(compose logs --no-color gmailish 2>/dev/null | python3 -c '
import re, sys, time
start, end, limit = float(sys.argv[1]), float(sys.argv[2]), float(sys.argv[3])
opened, closed = {}, {}
commands = fetches = 0
for line in sys.stdin:
    m = re.search(r"idle-start mailbox=(\S+) at=([\d.]+)", line)
    if m:
        opened[m.group(2)] = m.group(1)
    m = re.search(r"idle mailbox=(\S+) start=([\d.]+) seconds=([\d.]+)", line)
    if m:
        closed[m.group(2)] = float(m.group(3))
    m = re.search(r"command name=(\S+) at=([\d.]+)", line)
    if m and start <= float(m.group(2)) < end:
        commands += 1
        fetches += m.group(1) == "UID_FETCH"
held, during = [], 0
for at, mailbox in opened.items():
    if not start <= float(at) < end:
        continue
    during += 1
    seconds = closed.get(at, time.time() - float(at))
    if seconds > limit:
        held.append("%s %.0fs" % (mailbox, seconds))
print(during, len(held), commands, fetches, ",".join(held[:6]) or "-")' "$started" "$first_sync_end" 10)
  read -r idles long_idles commands fetches held <<EOF
$idle_report
EOF
  check h "first-sync-commands" INFO "$commands IMAP commands ($fetches UID FETCH) during the first sync, $(python3 -c 'import sys; print("%.1f" % (int(sys.argv[1]) / max(1, int(sys.argv[2]))))' "$commands" "$pages") per page; $idles IDLE"
  if [ "${long_idles:-0}" = 0 ]; then
    check h "no-idle-while-baselining" PASS "$idles IDLE during the first sync, none held the connection over 10s"
  else
    check h "no-idle-while-baselining" FAIL "$long_idles IDLE held the connection over 10s while a folder was still on its first sync: $held"
  fi

  if [ -n "$arrived" ]; then
    check h "new-mail-during-first-sync" PASS "mail delivered while $during_incomplete folder(s) were still on their first sync arrived after ${arrived}s"
  elif [ -n "$delivered_at" ]; then
    check h "new-mail-during-first-sync" FAIL "mail delivered to INBOX during the first sync had not arrived after $(( ended - delivered_at ))s"
  else
    check h "new-mail-during-first-sync" FAIL "INBOX never finished its first sync, so no mail could be delivered during it"
  fi
  if [ -n "$all_done" ]; then
    before=$(inbox_members "$hex")
    deliver gmailish "battle after first sync" >>"$log" 2>&1
    sent=$(date +%s); after=''
    while [ $(( $(date +%s) - sent )) -lt 120 ]; do
      [ "$(inbox_members "$hex")" -gt "$before" ] && { after=$(( $(date +%s) - sent )); break; }
      sleep 1
    done
    if [ -n "$after" ]; then check h "new-mail-after-first-sync" PASS "arrived after ${after}s"
    else check h "new-mail-after-first-sync" FAIL "mail delivered after the first sync had not arrived after 120s"; fi
    steady_state_h "$hex"
  fi

  progress=$(docker logs "$(node_container)" 2>&1 | grep -c 'sync mailbox baseline progress')
  if [ "$progress" -gt 0 ]; then
    check h "progress-logged" PASS "$progress Info progress lines, e.g. $(docker logs "$(node_container)" 2>&1 | grep 'sync mailbox baseline progress' | tail -1 | cut -c1-260)"
    if docker logs "$(node_container)" 2>&1 | grep 'sync mailbox baseline progress' | grep -Eq 'Archive|Sent|Junk|Trash|Drafts|INBOX|gmailish'; then
      check h "progress-log-names-nothing" FAIL "a progress line names a folder or address"
    fi
  else
    check h "progress-logged" FAIL "no Info progress line during a first sync of $total messages"
  fi
  scenario_outcome h "first sync throughput"
}

# ===========================================================================
prepare_shared
# Scenarios report failures as checks; a failing probe must not end the run.
set +e +o pipefail
for scenario in a b_bulk b_poison c d e f h; do
  letter=${scenario%%_*}
  selected_has "$letter" || continue
  note "scenario $scenario"
  started_stack=0
  if start_stack "$scenario"; then
    started_stack=1
    "scenario_$scenario"
  fi
  stop_stack
  # b_poison closes b; every other scenario function prints its own outcome.
  if [ "$scenario" = b_poison ] || { [ "$started_stack" = 0 ] && [ "$scenario" != b_bulk ]; }; then
    case "$letter" in
      a) title="import through the client API" ;; b) title="first sync: bulk and poison" ;; c) title="restart mid-sync" ;;
      d) title="blocked mailbox then restart" ;; e) title="DNS and network failures" ;; f) title="password changed" ;;
      *) title="first sync throughput" ;;
    esac
    scenario_outcome "$letter" "$title"
  fi
done
selected_has g && scenario_g

printf '\n' | tee -a "$results"
grep '^== scenario' "$results"
if [ "$failures" -gt 0 ]; then
  note "$failures check(s) failed"
  exit 1
fi
note "all selected scenarios passed"
