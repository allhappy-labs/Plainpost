#!/bin/sh
set -eu

module_dir=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
repo_dir=$(CDPATH= cd -- "$module_dir/../.." && pwd)
compose_file="$repo_dir/Deploy/sync-node/compose.test-storage.yml"
secret_dir=$(mktemp -d "${TMPDIR:-/tmp}/plainpost-task6-secrets.XXXXXX")
project="plainpost-task6-$(openssl rand -hex 8)"
project_base=$project

cleanup() {
  docker compose -p "$project" -f "$compose_file" down --volumes --remove-orphans >/dev/null 2>&1 || true
  rm -f "$secret_dir/minio_access_key" "$secret_dir/minio_secret_key"
  rmdir "$secret_dir" 2>/dev/null || true
}
trap cleanup EXIT HUP INT TERM

umask 077
printf 'task6%s' "$(openssl rand -hex 8)" >"$secret_dir/minio_access_key"
openssl rand -hex 24 >"$secret_dir/minio_secret_key"

export PLAINPOST_TASK6_SECRET_DIR="$secret_dir"

validate_port() {
  port=$1
  case "$port" in
    ''|*[!0-9]*) return 1 ;;
  esac
  [ "$port" -ge 1 ] && [ "$port" -le 65535 ]
}

random_loopback_port() {
  lower=$1
  upper=$2
  range=$((upper - lower + 1))
  value=$(od -An -N2 -tu2 /dev/urandom | tr -d '[:space:]')
  if ! validate_port "$value"; then
    printf 'Task 6 random port source returned an invalid value\n' >&2
    return 1
  fi
  printf '%s\n' "$((lower + value % range))"
}

choose_loopback_ports() {
  PLAINPOST_TASK6_POSTGRES_PORT=$(random_loopback_port 20000 39999)
  PLAINPOST_TASK6_MINIO_PORT=$(random_loopback_port 40000 59999)
  if ! validate_port "$PLAINPOST_TASK6_POSTGRES_PORT" || ! validate_port "$PLAINPOST_TASK6_MINIO_PORT"; then
    printf 'Task 6 random port chooser returned invalid ports\n' >&2
    return 1
  fi
  export PLAINPOST_TASK6_POSTGRES_PORT PLAINPOST_TASK6_MINIO_PORT
}

wait_for_tcp() {
  host=$1
  port=$2
  service=$3
  probe_attempt=0
  while [ "$probe_attempt" -lt 3 ]; do
    probe_attempt=$((probe_attempt + 1))
    if nc -z -w 1 "$host" "$port" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  printf 'Task 6 %s is healthy in Compose but unavailable through its loopback published port\n' "$service" >&2
  return 1
}

wait_for_http() {
  endpoint=$1
  service=$2
  probe_attempt=0
  while [ "$probe_attempt" -lt 3 ]; do
    probe_attempt=$((probe_attempt + 1))
    if curl --fail --silent --show-error --connect-timeout 1 --max-time 2 "$endpoint" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  printf 'Task 6 %s is healthy in Compose but unavailable through its loopback published port\n' "$service" >&2
  return 1
}

attempt=0
started=false
private_network_fallback=false
while [ "$attempt" -lt 3 ]; do
  attempt=$((attempt + 1))
  project="${project_base}-${attempt}"
  choose_loopback_ports
  docker compose -p "$project" -f "$compose_file" config --quiet
  if docker compose -p "$project" -f "$compose_file" up -d --wait postgres minio; then
    postgres_port=$PLAINPOST_TASK6_POSTGRES_PORT
    minio_port=$PLAINPOST_TASK6_MINIO_PORT
    if ! wait_for_tcp "127.0.0.1" "$postgres_port" postgres ||
      ! wait_for_http "http://127.0.0.1:${minio_port}/minio/health/live" minio; then
      # Docker Desktop can expose healthy internal services without routing
      # their published loopback ports back to this host.  Use the same
      # private-network fallback as the account E2E owner; do not mistake the
      # host loopback limitation for a live-owner failure.
      private_network_fallback=true
      postgres_port=5432
      minio_port=9000
      printf 'Task 6 using validated private-container network fallback\n'
    fi
    started=true
    break
  fi
  docker compose -p "$project" -f "$compose_file" down --volumes --remove-orphans >/dev/null 2>&1 || true
done
if [ "$started" != true ]; then
  printf 'Task 6 services could not bind collision-free loopback ports\n' >&2
  exit 1
fi
docker compose -p "$project" -f "$compose_file" run --rm minio-init >/dev/null

if [ "$private_network_fallback" = true ]; then
  task6_database_host=postgres
  task6_minio_host=minio
else
  task6_database_host=127.0.0.1
  task6_minio_host=127.0.0.1
fi
export TEST_POSTGRES_URL="postgres://plainpost_task6@${task6_database_host}:${postgres_port}/plainpost_task6?sslmode=disable"
export PLAINPOST_REQUIRE_LIVE_POSTGRES=1
export PLAINPOST_REQUIRE_LIVE_MINIO=1
export TEST_MINIO_ENDPOINT="http://${task6_minio_host}:${minio_port}"
export TEST_MINIO_BUCKET=plainpost-task6
export TEST_MINIO_REGION=us-east-1
export TEST_MINIO_ACCESS_KEY_FILE="$secret_dir/minio_access_key"
export TEST_MINIO_SECRET_KEY_FILE="$secret_dir/minio_secret_key"
export PLAINPOST_REQUIRE_PRIVILEGED_FILESYSTEM=1

cd "$module_dir"
task6_go_mod_cache=$(go env GOMODCACHE)

task6_go() {
  if [ "$private_network_fallback" != true ]; then
    go "$@"
    return
  fi
  docker run --rm --network "${project}_task6" \
    -v "$module_dir:/workspace:ro" \
    -v "$secret_dir:/run/plainpost-task6-secrets:ro" \
    -v "$task6_go_mod_cache:/go/pkg/mod:ro" \
    -w /workspace \
    -e TEST_POSTGRES_URL \
    -e PLAINPOST_REQUIRE_LIVE_POSTGRES \
    -e PLAINPOST_REQUIRE_LIVE_MINIO \
    -e TEST_MINIO_ENDPOINT \
    -e TEST_MINIO_BUCKET \
    -e TEST_MINIO_REGION \
    -e PLAINPOST_REQUIRE_PRIVILEGED_FILESYSTEM \
    -e GOMODCACHE=/go/pkg/mod \
    -e TEST_MINIO_ACCESS_KEY_FILE=/run/plainpost-task6-secrets/minio_access_key \
    -e TEST_MINIO_SECRET_KEY_FILE=/run/plainpost-task6-secrets/minio_secret_key \
    golang:1.26.11-bookworm@sha256:dc40a13b61304647ed7e5d581d246b86413dfc29d63c6d018310feb93cd98fc0 \
    go "$@"
}

require_tests() {
  package=$1
  pattern=$2
  if ! task6_go test "$package" -list "$pattern" | grep -E "$pattern" >/dev/null; then
    printf 'required Task 6 lane selected no tests\n' >&2
    exit 1
  fi
  task6_go test "$package" -run "$pattern" -count=1 -timeout=10m
}

require_owner() {
  package=$1
  owner=$2
  if ! task6_go test "$package" -list "^${owner}$" | grep -F -x "$owner" >/dev/null; then
    printf 'required Task 6 owner is absent\n' >&2
    exit 1
  fi
}

require_owners() {
  package=$1
  owners=$2
  if [ -z "$(printf '%s' "$owners" | tr -d '[:space:]')" ]; then
    printf 'required Task 6 owner list is empty\n' >&2
    exit 1
  fi
  # One package listing keeps the private-network fallback bounded: starting
  # a fresh Go runner for every owner is needlessly slow and can strand many
  # short-lived containers if an external supervisor is interrupted.
  available=$(task6_go test "$package" -list '^Test') || {
    printf 'required Task 6 owner listing failed\n' >&2
    exit 1
  }
  for owner in $owners; do
    if ! printf '%s\n' "$available" | grep -F -x "$owner" >/dev/null; then
      printf 'required Task 6 owner is absent\n' >&2
      exit 1
    fi
  done
}

postgres_live_owners='
  TestLiveTask6MigrationHeadAndHistory
  TestLiveTask6MigrationResetsLegacyHydrationFailClosed
  TestLiveAttachmentStateConstraintsRejectImpossibleRows
  TestLiveAttachmentProjectionReplayPreservesSafeBlob
  TestLiveAttachmentBindingTracksLogicalMailboxMembership
  TestLiveProviderConfirmedDeletionSchedulesHardDeadline
'

activation_live_owners='
  TestLivePostgresActivationExactAlteredAndConcurrent
  TestLivePostgresCreateClaimRestartExpiryAndPrivacy
'

attachment_live_owners='
  TestLiveAttachmentClaimsSerializeAndRecover
  TestLiveAttachmentPublishAvailabilityIsAtomic
  TestLiveGCReferenceRaceAndCrashMatrix
  TestLiveAttachmentRestoreValidation
'

minio_live_owners='
  TestMinIOSinglePutThreshold
  TestMinIOConditionalConcurrentFirstWriterWins
  TestMinIOMultipartCompleteConflictRestartsWholeUpload
  TestMinIOMultipartCancelAndFailureAbort
  TestMinIOCompleteLostResponseReconcilesExactVersion
  TestMinIOChecksumLengthAndETagSemantics
  TestMinIOExactVersionOpenAndDelete
  TestMinIOVersionRetentionBecomesCleanupRequired
  TestMinIOManagedPrefixIsolation
  TestMinIOCredentialsAndErrorsNeverLeak
  TestMinIORestartReconcilesPublishingAndOrphans
  TestMinIOReadBackTamperKeepsBindingUnavailable
'

lifecycle_live_owners='
  TestAttachmentProviderDeletePurgesFilesystemWithinPolicy
  TestAttachmentProviderDeletePurgesMinIOVersionWithinPolicy
  TestAttachmentAccountPurgeStopsReadsAndEnumeratesAllManagedData
'

privileged_filesystem_owners='
  TestFilesystemRejectsMountOrDeviceCrossing
'

task9_external_backup_owners='
  TestAttachmentBackupRestoreRoundTripFilesystem
  TestAttachmentBackupRestoreRoundTripMinIOVersions
'

report_task9_external_backup_blockers() {
  for owner in $task9_external_backup_owners; do
    if task6_go test ./internal/node/attachment -list "^${owner}$" | grep -F -x "$owner" >/dev/null; then
      printf 'Task 9 external blocker owner is now present and must move into the Task 9 backup lane: %s\n' "$owner" >&2
    else
      printf 'Task 9 external blocker: backup/restore owner is unavailable pending the Task 9 seam: %s\n' "$owner" >&2
    fi
  done
}

report_task9_external_backup_blockers
require_owners ./internal/node/postgres "$postgres_live_owners"
require_owners ./internal/node/enrollment "$activation_live_owners"
require_owners ./internal/node/attachment "$attachment_live_owners"
require_owners ./internal/node/attachment "$minio_live_owners"
require_owners ./internal/node/attachment "$lifecycle_live_owners"
require_owners ./internal/node/attachment "$privileged_filesystem_owners"

require_tests ./internal/node/postgres '^(TestLiveTask6|TestLiveAttachment|TestLiveProviderConfirmed)'
require_tests ./internal/node/enrollment '^TestLivePostgres(Activation|CreateClaim)'
require_tests ./internal/node/attachment '^TestLive|^TestFilesystem'
require_tests ./internal/node/attachment '^TestMinIO'
require_tests ./internal/node/attachment '^TestAttachment(ProviderDelete|AccountPurge)'
