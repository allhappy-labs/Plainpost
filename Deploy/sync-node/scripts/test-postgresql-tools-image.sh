#!/usr/bin/env bash
set -euo pipefail
IFS=$'\n\t'

die() { printf 'postgresql-tools-image: %s\n' "$*" >&2; exit 1; }

repository=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../../.." && pwd)
dockerfile="$repository/Services/PlainpostGo/Dockerfile.sync-node"
tools_digest='sha256:1c59e2c3c818eaa0f0628f695b36e7c9e362d6b219b36a54a32df645cbd7e1af'
run_id=$$
tools_image="plainpost-task3-postgresql-tools-$run_id"
helper_dump="plainpost-task3-pg-dump-$run_id"
helper_restore="plainpost-task3-pg-restore-$run_id"

command -v docker >/dev/null 2>&1 || die 'Docker is required'
[[ -f $dockerfile ]] || die 'Sync Node Dockerfile is unavailable'
grep -Fq "postgres:18.6-bookworm@$tools_digest" "$dockerfile" || die 'Dockerfile does not pin the verified PostgreSQL 18 Bookworm tools stage'
grep -Fq '/usr/lib/postgresql/18/bin/pg_dump' "$dockerfile" || die 'Dockerfile does not copy the PostgreSQL 18 pg_dump binary'
grep -Fq '/usr/lib/postgresql/18/bin/pg_restore' "$dockerfile" || die 'Dockerfile does not copy the PostgreSQL 18 pg_restore binary'
grep -Fq 'FROM postgres:18.6-bookworm@sha256:1c59e2c3c818eaa0f0628f695b36e7c9e362d6b219b36a54a32df645cbd7e1af AS postgres-runtime' "$dockerfile" || die 'Dockerfile does not isolate the PostgreSQL runtime closure'
grep -Fq 'cp -L /usr/lib/postgresql/18/bin/pg_dump /runtime/usr/lib/postgresql/18/bin/pg_dump' "$dockerfile" || die 'Dockerfile does not copy the versioned PostgreSQL 18 pg_dump binary'
grep -Fq 'cp -L /usr/lib/postgresql/18/bin/pg_restore /runtime/usr/lib/postgresql/18/bin/pg_restore' "$dockerfile" || die 'Dockerfile does not copy the versioned PostgreSQL 18 pg_restore binary'
grep -Fq 'COPY --from=postgres-runtime /runtime/ /' "$dockerfile" || die 'Dockerfile does not copy the bounded PostgreSQL runtime closure'
if grep -Fq 'COPY --from=postgres-tools /lib/x86_64-linux-gnu/ /lib/x86_64-linux-gnu/' "$dockerfile"; then
  die 'Dockerfile copies an unbounded PostgreSQL runtime prefix'
fi
if grep -Fq 'COPY --from=postgres-tools /usr/lib/x86_64-linux-gnu/ /usr/lib/x86_64-linux-gnu/' "$dockerfile"; then
  die 'Dockerfile copies an unbounded PostgreSQL runtime prefix'
fi

revision=$(git -C "$repository" rev-parse HEAD)
epoch=$(git -C "$repository" show -s --format=%ct "$revision")

inspect_owned() {
  local kind=$1
  local name=$2
  local output lower
  if output=$(docker "$kind" inspect "$name" 2>&1); then
    return 0
  fi
  lower=$(printf '%s' "$output" | tr '[:upper:]' '[:lower:]')
  lower=${lower%.}
  case "$kind" in
    container) [[ $lower == *"no such container: $name" || $lower == *"no such object: $name" ]] && return 1 ;;
    image) [[ $lower == *"no such image: $name" || $lower == *"no such image: $name:latest" ]] && return 1 ;;
    *) ;;
  esac
  printf 'cleanup inspect failed: %s %s: %s\n' "$kind" "$name" "$output" >&2
  return 2
}

cleanup() {
  local exit_status=$?
  local status=0
  for resource in "container:$helper_dump" "container:$helper_restore" "image:$tools_image"; do
    local kind=${resource%%:*}
    local name=${resource#*:}
    if inspect_owned "$kind" "$name"; then
      if [[ $kind == container ]]; then
        docker rm --force "$name" >/dev/null 2>&1 || { printf 'cleanup failed: container %s\n' "$name" >&2; status=1; }
      else
        docker image rm --force "$name" >/dev/null 2>&1 || { printf 'cleanup failed: image %s\n' "$name" >&2; status=1; }
      fi
      if inspect_owned "$kind" "$name"; then
        printf 'cleanup failed: owned resource remains %s:%s\n' "$kind" "$name" >&2
        status=1
      elif [[ $? == 2 ]]; then
        status=1
      fi
    elif [[ $? == 2 ]]; then
      status=1
    fi
  done
  if [[ ${PLAINPOST_TOOLS_FORCE_CLEANUP_FAILURE:-0} == 1 ]]; then
    printf '%s\n' 'cleanup failed: intentional cleanup-failure probe' >&2
    status=1
  fi
  [[ $status == 0 ]] || exit_status=1
  exit "$exit_status"
}
trap cleanup EXIT INT TERM

docker buildx build --load --platform linux/amd64 --tag "$tools_image" \
  --build-arg TARGETOS=linux --build-arg TARGETARCH=amd64 \
  --build-arg SOURCE_REVISION="$revision" --build-arg SOURCE_DATE_EPOCH="$epoch" \
  --file "$dockerfile" "$repository/Services/PlainpostGo"

if [[ ${PLAINPOST_TOOLS_FORCE_CLEANUP_FAILURE:-0} == 1 ]]; then
  printf '%s\n' 'intentional cleanup-failure probe' >&2
  exit 42
fi

user=$(docker image inspect --format '{{.Config.User}}' "$tools_image")
[[ $user == '65532:65532' ]] || die "final image user is not 65532:65532: $user"
dump_output=$(docker run --rm --name "$helper_dump" --network none --entrypoint /usr/bin/pg_dump "$tools_image" --version)
restore_output=$(docker run --rm --name "$helper_restore" --network none --entrypoint /usr/bin/pg_restore "$tools_image" --version)
[[ $dump_output == 'pg_dump (PostgreSQL) 18.'* ]] || die "pg_dump is not PostgreSQL 18: $dump_output"
[[ $restore_output == 'pg_restore (PostgreSQL) 18.'* ]] || die "pg_restore is not PostgreSQL 18: $restore_output"
printf '%s\n' "$dump_output" "$restore_output" 'PostgreSQL 18 backup tools execute from the non-root final image'
