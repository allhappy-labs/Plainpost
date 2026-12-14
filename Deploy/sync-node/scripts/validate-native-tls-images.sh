#!/usr/bin/env bash
# Bind the two local Compose image references to a verified release manifest.
set -euo pipefail

die() { printf 'native TLS image binding: %s\n' "$*" >&2; exit 1; }

[[ $# -eq 3 ]] || die 'usage: validate-native-tls-images.sh <release-manifest.json> <central-image> <node-image>'
manifest=$1
central_image=$2
node_image=$3
[[ -f $manifest && ! -L $manifest ]] || die 'release manifest is unavailable'
command -v jq >/dev/null || die 'jq is required'

central_digest=$(jq -er '.images.api.runnable_manifest_sha256' "$manifest") || die 'Central runnable manifest digest is unavailable'
node_digest=$(jq -er '.images.sync_node.runnable_manifest_sha256' "$manifest") || die 'Node runnable manifest digest is unavailable'
[[ $central_digest =~ ^[0-9a-f]{64}$ && $node_digest =~ ^[0-9a-f]{64}$ ]] || die 'release manifest runnable digest is malformed'
[[ $central_image =~ ^[^[:space:]@]+@sha256:[0-9a-f]{64}$ && $node_image =~ ^[^[:space:]@]+@sha256:[0-9a-f]{64}$ ]] || die 'supplied images must be immutable digest references'
[[ ${central_image##*@} == "sha256:$central_digest" ]] || die 'Central image does not match the verified release manifest'
[[ ${node_image##*@} == "sha256:$node_digest" ]] || die 'Node image does not match the verified release manifest'
