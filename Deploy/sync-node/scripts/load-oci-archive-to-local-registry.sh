#!/usr/bin/env bash
# Import verified OCI archives through a disposable loopback registry. Docker's
# image-load command accepts Docker save archives, not OCI image layouts.
set -euo pipefail

die() { printf 'OCI local-registry loader: %s\n' "$*" >&2; exit 1; }

[[ $# -eq 6 ]] || die 'usage: load-oci-archive-to-local-registry.sh <api.oci.tar> <api-manifest-sha256> <node.oci.tar> <node-manifest-sha256> <workspace> <project-token>'
api_archive=$1
api_digest=$2
node_archive=$3
node_digest=$4
workspace=$5
project_token=$6
[[ -f $api_archive && ! -L $api_archive && -f $node_archive && ! -L $node_archive ]] || die 'OCI archives are unavailable'
[[ $api_digest =~ ^[0-9a-f]{64}$ && $node_digest =~ ^[0-9a-f]{64}$ ]] || die 'expected manifest digests are malformed'
[[ $workspace == /private/tmp/plainpost-native-tls.* && -d $workspace && ! -L $workspace ]] || die 'workspace is unavailable'
[[ $(cd -P "$workspace" && pwd) == "$workspace" ]] || die 'workspace must not traverse a symlink'
[[ $project_token =~ ^[a-z0-9-]{8,80}$ ]] || die 'project token is malformed'

registry_image=docker.io/library/registry:3@sha256:1be55279f18a2fe1a74edf2664cac61c1bea305b7b4642dab412e7affdcb3e33
skopeo_image=quay.io/skopeo/stable@sha256:9fb5c292a0a96ebf9c52076a64e33def0964258ba8e5903aea449e74a27f9914
registry_container="${project_token}-oci-registry"
registry_network="${project_token}-oci-registry-net"
state_file=$workspace/oci-registry.env
central_local_image=
node_local_image=
[[ ! -e $state_file && ! -L $state_file ]] || die 'OCI registry state already exists'

docker network create "$registry_network" >/dev/null
created_network=1
cleanup_failure() {
  status=$?
  [[ -z $central_local_image ]] || docker image rm --force "$central_local_image" >/dev/null 2>&1 || true
  [[ -z $node_local_image ]] || docker image rm --force "$node_local_image" >/dev/null 2>&1 || true
  if [[ ${created_registry:-0} == 1 ]]; then docker rm --force --volumes "$registry_container" >/dev/null 2>&1 || true; fi
  if [[ ${created_network:-0} == 1 ]]; then docker network rm "$registry_network" >/dev/null 2>&1 || true; fi
  rm -f -- "$state_file"
  exit "$status"
}
trap cleanup_failure EXIT
docker run --detach --name "$registry_container" --network "$registry_network" --network-alias registry --publish 127.0.0.1::5000 "$registry_image" >/dev/null
created_registry=1
registry_port=$(docker port "$registry_container" 5000/tcp | sed -E -n 's#^127\.0\.0\.1:([0-9]+)$#\1#p' | head -n1)
[[ $registry_port =~ ^[0-9]+$ ]] && ((10#$registry_port >= 1024 && 10#$registry_port <= 65535)) || die 'loopback registry port is unavailable'
central_local_image=127.0.0.1:$registry_port/plainpost-central@sha256:$api_digest
node_local_image=127.0.0.1:$registry_port/plainpost-sync-node@sha256:$node_digest
for attempt in $(seq 1 20); do
  if curl --fail --silent "http://127.0.0.1:$registry_port/v2/" >/dev/null; then break; fi
  sleep 1
done
curl --fail --silent "http://127.0.0.1:$registry_port/v2/" >/dev/null || die 'loopback registry did not become ready'

import_archive() {
  local archive=$1 repository=$2 digest=$3 local_image=$4 observed
  docker run --rm --network "$registry_network" --mount "type=bind,src=$archive,dst=/input,readonly" "$skopeo_image" \
    copy --override-os linux --override-arch amd64 --dest-tls-verify=false oci-archive:/input "docker://registry:5000/$repository:release" >/dev/null
  observed=$(curl --fail --silent --head -H 'Accept: application/vnd.oci.image.manifest.v1+json' "http://127.0.0.1:$registry_port/v2/$repository/manifests/release" | tr -d '\r' | awk '$1=="Docker-Content-Digest:" {print $2}')
  [[ $observed == "sha256:$digest" ]] || die "OCI archive digest did not survive local registry import for $repository"
  docker pull "$local_image" >/dev/null
}

import_archive "$api_archive" plainpost-central "$api_digest" "$central_local_image"
import_archive "$node_archive" plainpost-sync-node "$node_digest" "$node_local_image"
cat >"$state_file" <<EOF
PLAINPOST_NATIVE_TLS_REGISTRY_CONTAINER=$registry_container
PLAINPOST_NATIVE_TLS_REGISTRY_NETWORK=$registry_network
PLAINPOST_NATIVE_TLS_CENTRAL_LOCAL_IMAGE=$central_local_image
PLAINPOST_NATIVE_TLS_NODE_LOCAL_IMAGE=$node_local_image
EOF
chmod 0600 "$state_file"
trap - EXIT
