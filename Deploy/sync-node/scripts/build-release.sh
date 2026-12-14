#!/usr/bin/env bash
# Build a locally verifiable, immutable linux/amd64 Sync Node release bundle.
set -euo pipefail

die() { printf 'build-release: %s\n' "$*" >&2; exit 1; }

if [[ $# -ne 2 ]]; then
  die 'usage: build-release.sh <exact-lowercase-40hex-commit> <absolute-output-dir>'
fi
commit=$1
output=$2
[[ $commit =~ ^[0-9a-f]{40}$ ]] || die 'commit must be exactly 40 lowercase hexadecimal characters'
[[ $output == /private/tmp/plainpost-release-"$commit"/* && $output != /private/tmp/plainpost-release-"$commit"/*/* ]] || die 'output must be one new child of /private/tmp/plainpost-release-<commit>'
[[ $output != /*/../* && $output != */.. && $output != *'/./'* ]] || die 'output path must be normalized'
[[ ! -e $output && ! -L $output ]] || die 'output path already exists'

repository=$(git rev-parse --show-toplevel 2>/dev/null) || die 'run from a Git worktree'
cd "$repository"
[[ $(git rev-parse HEAD) == "$commit" ]] || die 'HEAD must equal the requested commit'
[[ -z $(git status --porcelain=v1 --untracked-files=all) ]] || die 'worktree, index, and untracked nonignored files must be clean'

epoch=$(git show -s --format=%ct "$commit")
if ! created=$(TZ=UTC date -r "$epoch" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null); then
  created=$(TZ=UTC date -d "@$epoch" +%Y-%m-%dT%H:%M:%SZ) || die 'cannot format source commit timestamp'
fi
parent=$(dirname "$output")
[[ ! -L $parent ]] || die 'output parent must not be a symlink'
if [[ -e $parent ]]; then
  [[ -d $parent ]] || die 'output parent must be a directory'
else
  mkdir -m 0700 "$parent"
fi
[[ $(cd -P "$parent" && pwd) == "/private/tmp/plainpost-release-$commit" ]] || die 'output parent is not canonical'
mkdir -m 0700 "$output"
cleanup_release() {
  build_exit=$?
  [[ -z ${context:-} ]] || rm -rf -- "$context"
  [[ -z ${build_workspace:-} ]] || rm -rf -- "$build_workspace"
  if [[ ${release_succeeded:-0} != 1 ]]; then rm -rf -- "$output"; fi
  exit "$build_exit"
}
trap cleanup_release EXIT

command -v docker >/dev/null || die 'docker is required'
docker buildx version >/dev/null || die 'docker buildx is required'
command -v jq >/dev/null || die 'jq is required'
release_builder=${PLAINPOST_RELEASE_BUILDER:?build-release: set PLAINPOST_RELEASE_BUILDER to a pre-created pinned docker-container builder}
expected_builder_image=moby/buildkit:v0.29.0@sha256:0039c1d47e8748b5afea56f4e85f14febaf34452bd99d9552d2daa82262b5cc5
sbom_generator=docker.io/docker/buildkit-syft-scanner:stable-1@sha256:ae4f3b554449e7e25548e7d8ccc029d17357348e30c6e3df01b92bc93654d6a9
builder_inspection=$(docker buildx inspect "$release_builder") || die 'configured release builder is unavailable'
grep -Fq 'Driver:        docker-container' <<<"$builder_inspection" || die 'release builder must use the docker-container driver'
grep -Fq 'BuildKit version:      v0.29.0' <<<"$builder_inspection" || die 'release builder must use BuildKit v0.29.0'
grep -Fq "image=\"$expected_builder_image\"" <<<"$builder_inspection" || die 'release builder image is not the pinned BuildKit v0.29.0 index'

go_cache=${GOCACHE:-/private/tmp/plainpost-release-gocache}
mkdir -p "$go_cache"
(
  export GOCACHE="$go_cache"
  export PYTHONDONTWRITEBYTECODE=1
  cd Services/PlainpostGo
  env -u TEST_POSTGRES_URL -u PLAINPOST_REQUIRE_LIVE_POSTGRES -u PLAINPOST_RUN_SCHEMA_ISOLATION go mod verify
  env -u TEST_POSTGRES_URL -u PLAINPOST_REQUIRE_LIVE_POSTGRES -u PLAINPOST_RUN_SCHEMA_ISOLATION go test ./internal/node/config -run ReleaseContract -count=1
  # The shared mail core (core/...) needs the system SQLite with FTS5; without these tags its store and ffi
  # packages fail on purpose (see Scripts/test-go-core.sh). The Node binary itself is built without them.
  env -u TEST_POSTGRES_URL -u PLAINPOST_REQUIRE_LIVE_POSTGRES -u PLAINPOST_RUN_SCHEMA_ISOLATION go test -tags "libsqlite3 sqlite_omit_load_extension" ./... -count=1
  env -u TEST_POSTGRES_URL -u PLAINPOST_REQUIRE_LIVE_POSTGRES -u PLAINPOST_RUN_SCHEMA_ISOLATION go vet -tags "libsqlite3 sqlite_omit_load_extension" ./...
  cd ../PlainpostHosted
  env -u TEST_POSTGRES_URL -u PLAINPOST_REQUIRE_LIVE_POSTGRES -u PLAINPOST_RUN_SCHEMA_ISOLATION go mod verify
  env -u TEST_POSTGRES_URL -u PLAINPOST_REQUIRE_LIVE_POSTGRES -u PLAINPOST_RUN_SCHEMA_ISOLATION go test ./internal/releasecontract -count=1
  env -u TEST_POSTGRES_URL -u PLAINPOST_REQUIRE_LIVE_POSTGRES -u PLAINPOST_RUN_SCHEMA_ISOLATION go test ./... -count=1
  env -u TEST_POSTGRES_URL -u PLAINPOST_REQUIRE_LIVE_POSTGRES -u PLAINPOST_RUN_SCHEMA_ISOLATION go vet ./...
)

context=$(mktemp -d "${TMPDIR:-/private/tmp}/plainpost-release-context.XXXXXX") || die 'cannot create archived build context'
build_workspace=$(mktemp -d "${TMPDIR:-/private/tmp}/plainpost-release-build.XXXXXX") || die 'cannot create build workspace'
context_tar="$build_workspace/plainpost-go-context.tar"
git archive --format=tar "$commit" -- Services/PlainpostGo Services/PlainpostHosted >"$context_tar"
context_tar_sha256=$(shasum -a 256 "$context_tar" | awk '{print $1}')
tar -x -f "$context_tar" -C "$context" --strip-components=1
[[ -f $context/PlainpostGo/go.mod && -f $context/PlainpostGo/Dockerfile.sync-node && -f $context/PlainpostHosted/go.mod && -f $context/PlainpostHosted/Dockerfile.api ]] || die 'archived build context is incomplete'

for image in api sync-node; do
  if [[ $image == api ]]; then dockerfile=$context/PlainpostHosted/Dockerfile.api; image_context=$context; else dockerfile=$context/PlainpostGo/Dockerfile.sync-node; image_context=$context/PlainpostGo; fi
  image_materials="${sbom_generator##*@sha256:},$(awk '/^FROM / { if ($2 == "scratch") next; match($0, /@sha256:[a-f0-9]{64}/); if (RSTART == 0) exit 1; print substr($0, RSTART + 8, RLENGTH - 8) }' "$dockerfile" | paste -sd, -)"
  archive="$output/plainpost-$image.oci.tar"
  binary=/plainpost-$image
  [[ -f $dockerfile ]] || die "missing $dockerfile"
  docker buildx build \
    --builder "$release_builder" \
    --platform linux/amd64 \
    --provenance=mode=max \
    --attest "type=sbom,generator=$sbom_generator" \
    --build-arg SOURCE_REVISION="$commit" \
    --build-arg SOURCE_DATE_EPOCH="$epoch" \
    --build-arg SOURCE_CREATED="$created" \
    --output "type=oci,dest=$archive" \
    --file "$dockerfile" \
    "$image_context"
  (cd Deploy/sync-node/scripts/releaseverify && GO111MODULE=off go run . \
    --archive "$archive" --binary "$binary" --revision "$commit" --source-date-epoch "$epoch" --source-created "$created" --expected-materials "$image_materials" --output "$build_workspace/$image.inspect.json" \
    --sbom-output "$output/plainpost-$image.sbom.json" --provenance-output "$output/plainpost-$image.provenance.json"
  )
done

source_tree_sha256=$(git archive --format=tar "$commit" | shasum -a 256 | awk '{print $1}')
api_dockerfile_sha256=$(shasum -a 256 Services/PlainpostHosted/Dockerfile.api | awk '{print $1}')
node_dockerfile_sha256=$(shasum -a 256 Services/PlainpostGo/Dockerfile.sync-node | awk '{print $1}')
api_bases=$(awk '/^FROM / { if ($2 == "scratch") next; match($0, /@sha256:[a-f0-9]{64}/); if (RSTART == 0) exit 1; print substr($0, RSTART + 1, RLENGTH - 1) }' Services/PlainpostHosted/Dockerfile.api | jq -R . | jq -s .)
node_bases=$(awk '/^FROM / { if ($2 == "scratch") next; match($0, /@sha256:[a-f0-9]{64}/); if (RSTART == 0) exit 1; print substr($0, RSTART + 1, RLENGTH - 1) }' Services/PlainpostGo/Dockerfile.sync-node | jq -R . | jq -s .)
postgres_tools_digest=sha256:1c59e2c3c818eaa0f0628f695b36e7c9e362d6b219b36a54a32df645cbd7e1af
jq -e --arg digest "$postgres_tools_digest" 'index($digest) != null' <<<"$node_bases" >/dev/null || die 'Sync Node release evidence omits the verified PostgreSQL 18 tools-stage digest'
central_account_migration=0066_drop_account_apple_digest.sql
node_migration_head=0128_auto_done_record_retention.sql
git cat-file -e "$commit:Services/PlainpostHosted/internal/central/postgres/migrations/accounts/$central_account_migration" || die 'central account migration head is absent'
git cat-file -e "$commit:Services/PlainpostGo/internal/node/postgres/migrations/$node_migration_head" || die 'sync-node migration head is absent'

jq -S -n \
  --arg schema_version 1 \
  --arg commit "$commit" \
  --arg source_tree_sha256 "$source_tree_sha256" \
  --arg created "$created" \
  --arg source_date_epoch "$epoch" \
  --arg api_dockerfile_sha256 "$api_dockerfile_sha256" \
  --arg node_dockerfile_sha256 "$node_dockerfile_sha256" \
  --arg context_tar_sha256 "$context_tar_sha256" \
  --arg central_account_migration "$central_account_migration" \
  --arg node_migration_head "$node_migration_head" \
  --arg builder_name "$release_builder" --arg builder_image "$expected_builder_image" --arg sbom_generator "$sbom_generator" \
  --argjson api_bases "$api_bases" --argjson node_bases "$node_bases" \
  --slurpfile api "$build_workspace/api.inspect.json" --slurpfile node "$build_workspace/sync-node.inspect.json" \
  '{schema_version: ($schema_version | tonumber), source: {commit: $commit, tree_sha256: $source_tree_sha256, context_tar_sha256: $context_tar_sha256, created_utc: $created, source_date_epoch: ($source_date_epoch | tonumber)}, builder: {name: $builder_name, driver: "docker-container", version: "v0.29.0", image: $builder_image}, attestations: {sbom_generator: $sbom_generator, provenance: "BuildKit mode=max"}, platform: "linux/amd64", required_user: "65532:65532", migrations: {central_account: $central_account_migration, sync_node: $node_migration_head}, images: {api: ($api[0] + {dockerfile_sha256: $api_dockerfile_sha256, base_image_digests: $api_bases}), sync_node: ($node[0] + {dockerfile_sha256: $node_dockerfile_sha256, base_image_digests: $node_bases})}}' >"$output/release-manifest.json"

schema=Deploy/sync-node/release-manifest.schema.json
cp "$schema" "$output/release-manifest.schema.json"
git show "$commit:Deploy/sync-node/scripts/provision-owner-bootstrap.py" >"$output/provision-owner-bootstrap.py"
chmod 0755 "$output/provision-owner-bootstrap.py"
jq -S 'del(.builder.name, .images[].archive_sha256, .images[].index_sha256, .images[].runnable_manifest_sha256, .images[].config_sha256, .images[].sbom_sha256, .images[].provenance_sha256, .images[].config_semantic.created)' "$output/release-manifest.json" >"$output/release-semantic.json"
(
  cd "$output"
  LC_ALL=C shasum -a 256 plainpost-api.oci.tar plainpost-api.sbom.json plainpost-api.provenance.json plainpost-sync-node.oci.tar plainpost-sync-node.sbom.json plainpost-sync-node.provenance.json provision-owner-bootstrap.py release-manifest.json release-manifest.schema.json release-semantic.json | LC_ALL=C sort >SHA256SUMS
)
bash Deploy/sync-node/scripts/verify-release.sh "$output"
rm -rf -- "$context" "$build_workspace"
context=
build_workspace=
release_succeeded=1
trap - EXIT
printf '%s\n' "$output"
