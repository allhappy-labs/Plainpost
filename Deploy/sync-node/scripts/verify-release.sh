#!/usr/bin/env bash
# Verify release artifacts offline; this script never invokes Docker or network tools.
set -euo pipefail

die() { printf 'verify-release: %s\n' "$*" >&2; exit 1; }
usage() { die 'usage: verify-release.sh <release-directory> [--compare <other-release-directory>]'; }
[[ $# -eq 1 || $# -eq 3 ]] || usage
release=$1
[[ -d $release && ! -L $release ]] || die 'release directory is unavailable'
if [[ $# -eq 3 ]]; then [[ $2 == --compare ]] || usage; comparison=$3; [[ -d $comparison && ! -L $comparison ]] || die 'comparison release directory is unavailable'; fi
command -v jq >/dev/null || die 'jq is required'
repository=$(git rev-parse --show-toplevel 2>/dev/null) || die 'run from this repository'
cd "$repository"
manifest=$release/release-manifest.json
schema=Deploy/sync-node/release-manifest.schema.json
[[ -f $manifest && ! -L $manifest && -f $schema ]] || die 'manifest or schema is unavailable'
verification_workspace=$(mktemp -d "${TMPDIR:-/private/tmp}/plainpost-release-verify.XXXXXX") || die 'cannot create verification workspace'
trap 'rm -rf -- "$verification_workspace"' EXIT

allowed_files=(SHA256SUMS plainpost-api.oci.tar plainpost-api.sbom.json plainpost-api.provenance.json plainpost-sync-node.oci.tar plainpost-sync-node.sbom.json plainpost-sync-node.provenance.json provision-owner-bootstrap.py release-manifest.json release-manifest.schema.json release-semantic.json)
actual_files=$(cd "$release" && find . -mindepth 1 -maxdepth 1 -type f ! -type l -print | sed 's#^./##' | LC_ALL=C sort)
expected_files=$(printf '%s\n' "${allowed_files[@]}" | LC_ALL=C sort)
[[ $actual_files == "$expected_files" ]] || die 'release has missing or unexpected regular files'
[[ -z $(find "$release" -mindepth 1 \( -type l -o ! -type f \) -print -quit) ]] || die 'release contains unsafe non-regular entry'
cmp -s "$schema" "$release/release-manifest.schema.json" || die 'release schema is not the canonical schema'
(cd Deploy/sync-node/scripts/releaseverify && GO111MODULE=off go run . --validate-schema --schema "$repository/$schema" --document "$manifest") || die 'manifest does not satisfy the checked release schema'
expected_sums=$(cd "$release" && LC_ALL=C shasum -a 256 plainpost-api.oci.tar plainpost-api.sbom.json plainpost-api.provenance.json plainpost-sync-node.oci.tar plainpost-sync-node.sbom.json plainpost-sync-node.provenance.json provision-owner-bootstrap.py release-manifest.json release-manifest.schema.json release-semantic.json | LC_ALL=C sort)
[[ $(<"$release/SHA256SUMS") == "$expected_sums" ]] || die 'release SHA256SUMS does not match artifacts'
commit=$(jq -r .source.commit "$manifest")
[[ $commit =~ ^[0-9a-f]{40}$ && $(git rev-parse HEAD) == "$commit" ]] || die 'verifier requires exact manifest commit at HEAD'
[[ -z $(git status --porcelain=v1 --untracked-files=all) ]] || die 'verifier requires a clean worktree'
git show "$commit:Deploy/sync-node/scripts/provision-owner-bootstrap.py" >"$verification_workspace/provision-owner-bootstrap.py"
cmp -s "$verification_workspace/provision-owner-bootstrap.py" "$release/provision-owner-bootstrap.py" || die 'bootstrap provisioner does not match the release commit'
provisioner_mode=$(stat -f '%Lp' "$release/provision-owner-bootstrap.py" 2>/dev/null || true)
if [[ ! $provisioner_mode =~ ^[0-7]{3,4}$ ]]; then provisioner_mode=$(stat -c '%a' "$release/provision-owner-bootstrap.py") || die 'cannot inspect bootstrap provisioner mode'; fi
[[ $provisioner_mode == 755 ]] || die 'bootstrap provisioner mode is not 0755'
epoch=$(git show -s --format=%ct "$commit")
if ! created=$(TZ=UTC date -r "$epoch" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null); then created=$(TZ=UTC date -d "@$epoch" +%Y-%m-%dT%H:%M:%SZ) || die 'cannot format source commit timestamp'; fi
tree_sha256=$(git archive --format=tar "$commit" | shasum -a 256 | awk '{print $1}')
context_tar="$verification_workspace/plainpost-go-context.tar"
git archive --format=tar "$commit" -- Services/PlainpostGo Services/PlainpostHosted >"$context_tar"
context_tar_sha256=$(shasum -a 256 "$context_tar" | awk '{print $1}')
api_dockerfile_sha256=$(shasum -a 256 Services/PlainpostHosted/Dockerfile.api | awk '{print $1}')
node_dockerfile_sha256=$(shasum -a 256 Services/PlainpostGo/Dockerfile.sync-node | awk '{print $1}')
api_bases=$(awk '/^FROM / { if ($2 == "scratch") next; match($0, /@sha256:[a-f0-9]{64}/); if (RSTART == 0) exit 1; print substr($0, RSTART + 1, RLENGTH - 1) }' Services/PlainpostHosted/Dockerfile.api | jq -R . | jq -s .)
node_bases=$(awk '/^FROM / { if ($2 == "scratch") next; match($0, /@sha256:[a-f0-9]{64}/); if (RSTART == 0) exit 1; print substr($0, RSTART + 1, RLENGTH - 1) }' Services/PlainpostGo/Dockerfile.sync-node | jq -R . | jq -s .)
postgres_tools_digest=sha256:1c59e2c3c818eaa0f0628f695b36e7c9e362d6b219b36a54a32df645cbd7e1af
jq -e --arg digest "$postgres_tools_digest" '.images.sync_node.base_image_digests | index($digest) != null' "$manifest" >/dev/null || die 'release manifest omits the verified PostgreSQL 18 tools-stage digest'
central_account=0066_drop_account_apple_digest.sql
sync_node_migration=0128_auto_done_record_retention.sql
for source_path in "Services/PlainpostHosted/internal/central/postgres/migrations/accounts/$central_account" "Services/PlainpostGo/internal/node/postgres/migrations/$sync_node_migration"; do git cat-file -e "$commit:$source_path" || die "required migration is absent: $source_path"; done
builder_image=moby/buildkit:v0.29.0@sha256:0039c1d47e8748b5afea56f4e85f14febaf34452bd99d9552d2daa82262b5cc5
sbom_generator=docker.io/docker/buildkit-syft-scanner:stable-1@sha256:ae4f3b554449e7e25548e7d8ccc029d17357348e30c6e3df01b92bc93654d6a9
canonical_diagnostics=$(cd Deploy/sync-node/scripts/releaseverify && GO111MODULE=off go run . \
  --canonical-diagnostics --document "$manifest" \
  --canonical-commit "$commit" --canonical-tree "$tree_sha256" --canonical-context "$context_tar_sha256" \
  --canonical-created "$created" --canonical-epoch "$epoch" --canonical-builder "$builder_image" \
  --canonical-scanner "$sbom_generator" --canonical-account "$central_account" \
  --canonical-node "$sync_node_migration") || die 'manifest violates canonical release shape or source evidence'
if [[ -n $canonical_diagnostics ]]; then
  printf '%s\n' "$canonical_diagnostics" >&2
  die 'manifest violates canonical release shape or source evidence'
fi
jq -e --arg commit "$commit" --arg tree "$tree_sha256" --arg context "$context_tar_sha256" --arg created "$created" --argjson epoch "$epoch" --arg builder "$builder_image" --arg scanner "$sbom_generator" --arg account "$central_account" --arg node "$sync_node_migration" '
  type == "object" and (keys | sort) == ["attestations","builder","images","migrations","platform","required_user","schema_version","source"] and
  .schema_version == 1 and .platform == "linux/amd64" and .required_user == "65532:65532" and
  .source == {commit:$commit, tree_sha256:$tree, context_tar_sha256:$context, created_utc:$created, source_date_epoch:$epoch} and
  (.builder.driver == "docker-container" and .builder.version == "v0.29.0" and .builder.image == $builder and (.builder.name|type == "string" and length > 0)) and
  .attestations == {sbom_generator:$scanner, provenance:"BuildKit mode=max"} and
  .migrations == {central_account:$account, sync_node:$node} and
  (.images|type == "object" and (keys|sort) == ["api","sync_node"]) and
  ([.images[] | (keys|sort) == ["archive_sha256","base_image_digests","binary_sha256","ca_bundle_sha256","config_semantic","config_sha256","dockerfile_sha256","files","index_sha256","platform","provenance_sha256","revision","runnable_manifest_sha256","sbom_sha256","source","user"]] | all)' "$manifest" >/dev/null || die 'manifest violates canonical release shape or source evidence'
jq -e --arg api_dockerfile_sha256 "$api_dockerfile_sha256" --arg node_dockerfile_sha256 "$node_dockerfile_sha256" --argjson api_bases "$api_bases" --argjson node_bases "$node_bases" '
  .images.api.dockerfile_sha256 == $api_dockerfile_sha256 and .images.api.base_image_digests == $api_bases and
  .images.sync_node.dockerfile_sha256 == $node_dockerfile_sha256 and .images.sync_node.base_image_digests == $node_bases' "$manifest" >/dev/null || die 'manifest Dockerfile or base-image evidence does not match source'
for image in api sync-node; do
  manifest_image=${image//-/_}
  image_bases=$([[ $image == api ]] && printf '%s' "$api_bases" || printf '%s' "$node_bases")
  image_materials="${sbom_generator##*@sha256:},$(jq -r '.[] | sub("^sha256:"; "")' <<<"$image_bases" | paste -sd, -)"
  archive=$release/plainpost-$image.oci.tar
  inspect=$verification_workspace/$image.recomputed.json
  [[ -f $archive && ! -L $archive ]] || die "missing OCI archive for $image"
  (cd Deploy/sync-node/scripts/releaseverify && GO111MODULE=off go run . --archive "$archive" --binary "/plainpost-$image" --revision "$commit" --source-date-epoch "$epoch" --source-created "$created" --expected-materials "$image_materials" --output "$inspect" --sbom-output "$verification_workspace/$image.sbom.json" --provenance-output "$verification_workspace/$image.provenance.json")
  cmp -s "$release/plainpost-$image.sbom.json" "$verification_workspace/$image.sbom.json" || die "SBOM sidecar does not match $image attestation"
  cmp -s "$release/plainpost-$image.provenance.json" "$verification_workspace/$image.provenance.json" || die "provenance sidecar does not match $image attestation"
  [[ $(shasum -a 256 "$release/plainpost-$image.sbom.json" | awk '{print $1}') == $(jq -r --arg image "$manifest_image" '.images[$image].sbom_sha256' "$manifest") ]] || die "SBOM sidecar does not match $image evidence"
  [[ $(shasum -a 256 "$release/plainpost-$image.provenance.json" | awk '{print $1}') == $(jq -r --arg image "$manifest_image" '.images[$image].provenance_sha256' "$manifest") ]] || die "provenance sidecar does not match $image evidence"
  if ! jq -e --slurpfile recomputed "$inspect" --arg image "$manifest_image" '
    .images[$image] as $claimed | $recomputed[0] as $actual |
    [$claimed.archive_sha256, $claimed.index_sha256, $claimed.runnable_manifest_sha256, $claimed.config_sha256, $claimed.binary_sha256, $claimed.ca_bundle_sha256, $claimed.sbom_sha256, $claimed.provenance_sha256, $claimed.platform, $claimed.user, $claimed.revision, $claimed.source, $claimed.files, $claimed.config_semantic] ==
    [$actual.archive_sha256, $actual.index_sha256, $actual.runnable_manifest_sha256, $actual.config_sha256, $actual.binary_sha256, $actual.ca_bundle_sha256, $actual.sbom_sha256, $actual.provenance_sha256, $actual.platform, $actual.user, $actual.revision, $actual.source, $actual.files, $actual.config_semantic]' "$manifest" >/dev/null; then
    jq -r --slurpfile recomputed "$inspect" --arg image "$manifest_image" '
      .images[$image] as $c | $recomputed[0] as $r |
      ["archive_sha256","index_sha256","runnable_manifest_sha256","config_sha256","binary_sha256","ca_bundle_sha256","sbom_sha256","provenance_sha256","platform","user","revision","source","files","config_semantic"][] as $k |
      select($c[$k] != $r[$k]) | "evidence mismatch \($image).\($k)"' "$manifest" >&2
    die "manifest claims do not match recomputed $image evidence"
  fi
done
jq -S 'del(.builder.name, .images[].archive_sha256, .images[].index_sha256, .images[].runnable_manifest_sha256, .images[].config_sha256, .images[].sbom_sha256, .images[].provenance_sha256, .images[].config_semantic.created)' "$manifest" >"$verification_workspace/release-semantic.json"
cmp -s "$release/release-semantic.json" "$verification_workspace/release-semantic.json" || die 'checked-in semantic evidence does not match recomputed evidence'
if [[ -n ${comparison:-} ]]; then
  bash "$0" "$comparison"
  cmp -s "$verification_workspace/release-semantic.json" "$comparison/release-semantic.json" || die 'recomputed semantic evidence differs between builds'
fi
printf 'verified offline: %s\n' "$release"
