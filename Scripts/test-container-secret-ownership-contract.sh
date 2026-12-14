#!/usr/bin/env bash
set -euo pipefail
IFS=$'\n\t'
umask 077

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)
helper="$root/Scripts/lib/prepare-container-secret-ownership.sh"
native_owner="$root/Scripts/test-sync-node-native-tls-release.sh"
fixture=$(mktemp -d /private/tmp/plainpost-secret-ownership-contract.XXXXXX)
cleanup() {
  find "$fixture" -depth -delete >/dev/null 2>&1 || true
}
trap cleanup EXIT HUP INT TERM

fail() {
  printf 'secret ownership contract: %s\n' "$*" >&2
  exit 1
}

[[ -x "$helper" && -x "$native_owner" ]] ||
  fail 'secret ownership assets are unavailable'

fake_bin="$fixture/bin"
mkdir -m 0700 "$fake_bin"
fake_docker="$fake_bin/docker"
docker_log="$fixture/docker.log"
docker_state="$fixture/docker-container.state"
cat >"$fake_docker" <<'SH'
#!/bin/sh
set -eu
printf '%s\n' "$*" >>"$PLAINPOST_SECRET_OWNERSHIP_TEST_LOG"
state_file=${PLAINPOST_SECRET_OWNERSHIP_TEST_STATE:?}
[ "$#" -gt 0 ] || exit 23
case "$1" in
  inspect)
    [ -e "$state_file" ] || exit 1
    case "$*" in
      *secret-ownership-token*) printf '%s\n' "${PLAINPOST_SECRET_OWNERSHIP_TOKEN:-}" ;;
      *secret-ownership*) printf '1\n' ;;
      *) : ;;
    esac
    exit 0
    ;;
  ps)
    [ "${PLAINPOST_SECRET_OWNERSHIP_TEST_PS_FAIL:-}" = 1 ] && exit 27
    [ -e "$state_file" ] && printf 'ownership-container-id\n'
    exit 0
    ;;
  run)
    user=''
    expect_user=0
    name=''
    expect_name=0
    for argument in "$@"; do
      if [ "$expect_user" -eq 1 ]; then
        user=$argument
        expect_user=0
      elif [ "$expect_name" -eq 1 ]; then
        name=$argument
        expect_name=0
      elif [ "$argument" = --user ]; then
        expect_user=1
      elif [ "$argument" = --name ]; then
        expect_name=1
      fi
    done
    if [ "$PLAINPOST_SECRET_OWNERSHIP_TEST_FAIL_USER" = "$user" ]; then
      exit 19
    fi
    case "$user" in
      65532:65532|70:70)
        case "$*" in
          *'cat "/fixture/'*) exit 0 ;;
          *) exit 21 ;;
        esac
        ;;
      0:0)
        [ -n "$name" ] && : >"$state_file"
        exit 0
        ;;
      *)
        exit 22
        ;;
    esac
    ;;
  rm)
    rm -f "$state_file"
    exit 0
    ;;
  *)
    exit 23
    ;;
esac
SH
chmod 0700 "$fake_docker"
fake_uname="$fake_bin/uname"
cat >"$fake_uname" <<'SH'
#!/bin/sh
printf '%s\n' "${PLAINPOST_SECRET_OWNERSHIP_TEST_UNAME:-Darwin}"
SH
chmod 0700 "$fake_uname"
export PLAINPOST_SECRET_OWNERSHIP_TEST_UNAME=Darwin

image='postgres:18.6-alpine3.24@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'
app_paths='
secrets/central-database-url
secrets/central-rate-limit-pepper
secrets/central-notification-token-keyring
secrets/central-apns-signing-key.p8
secrets/central-tls.key
secrets/account-identity-pepper
secrets/account-pagination-keys.json
secrets/node-database-url
secrets/node-restore-admin-database-url
secrets/node-restore-stage-database-url
secrets/node-master-key
secrets/node-backup-key
secrets/node-google-calendar-oauth-client-secret
secrets/node-tls.key'
postgres_paths='
secrets/postgres-superuser-password
secrets/postgres-server.key
secrets/central-db-password
secrets/node-db-password
secrets/backup-db-password
secrets/restore-admin-db-password
secrets/restore-stage-db-password'
mkdir -m 0700 "$fixture/secrets"
for path in $app_paths $postgres_paths; do
  printf '%s\n' fixture-secret >"$fixture/$path"
  chmod 0600 "$fixture/$path"
done

# The default path must retain exact in-container ownership checks.
: >"$docker_log"
PATH="$fake_bin:$PATH" PLAINPOST_SECRET_OWNERSHIP_TEST_LOG="$docker_log" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_STATE="$docker_state" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_FAIL_USER='' PLAINPOST_SECRET_OWNERSHIP_TOKEN=exact \
  bash "$helper" "$fixture" "$image" native-release
grep -F -- '--user 0:0' "$docker_log" >/dev/null
grep -F -- 'chown 65532:65532' "$docker_log" >/dev/null
grep -F -- '65532:65532 600' "$docker_log" >/dev/null
grep -F -- 'chown 70:70' "$docker_log" >/dev/null
grep -F -- '70:70 600' "$docker_log" >/dev/null
[[ ! -e "$docker_state" ]] || fail 'owned helper container cleanup did not prove absence'

# The explicit virtualized mode must use separate non-root readability probes.
: >"$docker_log"
PATH="$fake_bin:$PATH" PLAINPOST_SECRET_OWNERSHIP_TEST_LOG="$docker_log" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_STATE="$docker_state" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_FAIL_USER='' PLAINPOST_SECRET_OWNERSHIP_TOKEN=local \
  bash "$helper" "$fixture" "$image" native-release local-virtualized
[[ $(grep -c -- '--user 65532:65532' "$docker_log") -eq 1 ]]
[[ $(grep -c -- '--user 70:70' "$docker_log") -eq 1 ]]
if grep -F -- '--user 0:0' "$docker_log" >/dev/null; then
  fail 'local-virtualized mode starts a root ownership probe'
fi
grep -F -- 'cat "/fixture/' "$docker_log" >/dev/null
local_probe_source=$(awk '/^  local_probe_readability\(\)/,/^  \}/' "$helper")
grep -F -- 'docker run --rm --pull never' <<<"$local_probe_source" >/dev/null ||
  fail 'local readability probes are not synchronous --rm containers'
if grep -F -- '--name' <<<"$local_probe_source" >/dev/null; then
  fail 'local readability probes retain named containers'
fi

if PATH="$fake_bin:$PATH" PLAINPOST_SECRET_OWNERSHIP_TEST_LOG="$docker_log" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_STATE="$docker_state" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_UNAME=Linux PLAINPOST_SECRET_OWNERSHIP_TEST_FAIL_USER='' \
  PLAINPOST_SECRET_OWNERSHIP_TOKEN=off-darwin \
  bash "$helper" "$fixture" "$image" native-release local-virtualized; then
  fail 'local-virtualized mode was accepted off Darwin'
fi

# Mode and file-type checks happen before any Docker readability claim.
chmod 0644 "$fixture/secrets/account-identity-pepper"
if PATH="$fake_bin:$PATH" PLAINPOST_SECRET_OWNERSHIP_TEST_LOG="$docker_log" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_STATE="$docker_state" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_FAIL_USER='' PLAINPOST_SECRET_OWNERSHIP_TOKEN=bad-mode \
  bash "$helper" "$fixture" "$image" native-release local-virtualized; then
  fail 'local-virtualized mode accepted a non-0600 file'
fi
chmod 0600 "$fixture/secrets/account-identity-pepper"
mv "$fixture/secrets/node-master-key" "$fixture/secrets/node-master-key.real"
ln -s node-master-key.real "$fixture/secrets/node-master-key"
if PATH="$fake_bin:$PATH" PLAINPOST_SECRET_OWNERSHIP_TEST_LOG="$docker_log" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_STATE="$docker_state" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_FAIL_USER='' PLAINPOST_SECRET_OWNERSHIP_TOKEN=bad-link \
  bash "$helper" "$fixture" "$image" native-release local-virtualized; then
  fail 'local-virtualized mode accepted a symlink'
fi
rm "$fixture/secrets/node-master-key"
mv "$fixture/secrets/node-master-key.real" "$fixture/secrets/node-master-key"

# Separate probe failure must fail the opt-in rather than widening permissions.
if PATH="$fake_bin:$PATH" PLAINPOST_SECRET_OWNERSHIP_TEST_LOG="$docker_log" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_STATE="$docker_state" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_FAIL_USER=65532:65532 PLAINPOST_SECRET_OWNERSHIP_TOKEN=unreadable \
  bash "$helper" "$fixture" "$image" native-release local-virtualized; then
  fail 'local-virtualized mode ignored failed uid-65532 readability'
fi
for path in $app_paths $postgres_paths; do
  [[ $(stat -f '%Lp' "$fixture/$path" 2>/dev/null || stat -c '%a' "$fixture/$path") = 600 ]] ||
    fail "local probe widened mode for $path"
done

if PATH="$fake_bin:$PATH" PLAINPOST_SECRET_OWNERSHIP_TEST_LOG="$docker_log" \
  PLAINPOST_SECRET_OWNERSHIP_TEST_STATE="$docker_state" PLAINPOST_SECRET_OWNERSHIP_TEST_PS_FAIL=1 \
  PLAINPOST_SECRET_OWNERSHIP_TEST_FAIL_USER='' PLAINPOST_SECRET_OWNERSHIP_TEST_UNAME=Darwin \
  PLAINPOST_SECRET_OWNERSHIP_TOKEN=query-failure bash "$helper" "$fixture" "$image" native-release; then
  fail 'ownership accepted a failed exact container query'
fi

# Cleanup must verify that an owned helper container is actually absent.
grep -F -- 'docker ps -aq --filter "name=^/$secret_ownership_container$"' "$helper" >/dev/null ||
  fail 'helper lacks owned-container absence check'
postgres_loop_source=$(awk '/for path in \$postgres_paths; do/,/^  done/' "$helper")
grep -F -- 'test ! -L "/fixture/$path"' <<<"$postgres_loop_source" >/dev/null ||
  fail 'exact postgres ownership loop does not reject symlinks'

# Only the local native-TLS owner may select this mode, and its selector must
# be explicit to Darwin rather than a global default.
for owner in "$native_owner"; do
  grep -F -- 'uname -s' "$owner" >/dev/null || fail "owner lacks OS gate: $owner"
  grep -F -- 'Darwin' "$owner" >/dev/null || fail "owner lacks Darwin gate: $owner"
  grep -F -- 'local-virtualized' "$owner" >/dev/null || fail "owner lacks local mode: $owner"
done
for retired in private-release audit_database_url; do
  if grep -F -- "$retired" "$helper" >/dev/null; then
    fail "helper still carries the retired $retired mode"
  fi
done

printf 'container_secret_ownership_contract=passed\n'
