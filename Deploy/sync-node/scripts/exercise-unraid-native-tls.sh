#!/usr/bin/env bash
# Opt-in local owner for the exact immutable three-service Compose bundle.
# It never contacts Tailscale or Unraid, and it removes its Docker project and
# disposable rendering inputs on every exit path after a project is created.
set -euo pipefail

die() { printf 'native TLS smoke: %s\n' "$*" >&2; exit 1; }
blocked() { printf 'native TLS smoke blocked prerequisite: %s\n' "$*" >&2; exit 75; }

[[ $# -eq 1 ]] || die 'usage: exercise-unraid-native-tls.sh <absolute-release-directory>'
release=$1
[[ $release == /* && $release != *'/../'* && $release != */.. && $release != *'/./'* ]] || die 'release directory must be a normalized absolute path'
[[ -d $release && -f $release/plainpost-api.oci.tar && -f $release/plainpost-sync-node.oci.tar && -f $release/release-manifest.json ]] || die 'release artifacts are unavailable'

repository=$(git rev-parse --show-toplevel 2>/dev/null) || die 'run from a Git worktree'
compose=$repository/Deploy/sync-node/compose.unraid.yml
verifier=$repository/Deploy/sync-node/scripts/verify-release.sh
bundle_validator=$repository/Deploy/sync-node/scripts/validate-unraid-bundle.sh
image_binder=$repository/Deploy/sync-node/scripts/validate-native-tls-images.sh
oci_loader=$repository/Deploy/sync-node/scripts/load-oci-archive-to-local-registry.sh
[[ -f $compose && -f $verifier && -f $bundle_validator && -f $image_binder && -f $oci_loader ]] || die 'exact release Compose validation assets are unavailable'
bash "$verifier" "$release" >/dev/null || die 'release artifacts do not verify against this exact source revision'

tailscale_ip=${PLAINPOST_NATIVE_TLS_TAILSCALE_IPV4:-}
tailscale_hostname=${PLAINPOST_NATIVE_TLS_TAILSCALE_HOSTNAME:-}
fixture_root=${PLAINPOST_NATIVE_TLS_FIXTURE_ROOT:-}
central_image=${PLAINPOST_NATIVE_TLS_CENTRAL_IMAGE:-}
node_image=${PLAINPOST_NATIVE_TLS_NODE_IMAGE:-}
notification_apns_team_id=${PLAINPOST_NOTIFICATION_APNS_TEAM_ID:-}
notification_apns_key_id=${PLAINPOST_NOTIFICATION_APNS_KEY_ID:-}
IFS=. read -r ip_one ip_two ip_three ip_four extra <<<"$tailscale_ip"
[[ -z ${extra:-} && $ip_one == 100 && ${ip_two:-} =~ ^[0-9]+$ && ${ip_three:-} =~ ^[0-9]+$ && ${ip_four:-} =~ ^[0-9]+$ ]] || blocked 'set PLAINPOST_NATIVE_TLS_TAILSCALE_IPV4 to an already-assigned 100.64.0.0/10 address'
(( 10#$ip_two >= 64 && 10#$ip_two <= 127 && 10#$ip_three <= 255 && 10#$ip_four <= 255 )) || blocked 'set PLAINPOST_NATIVE_TLS_TAILSCALE_IPV4 to an already-assigned 100.64.0.0/10 address'
[[ $tailscale_hostname =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+\.ts\.net$ ]] || blocked 'set PLAINPOST_NATIVE_TLS_TAILSCALE_HOSTNAME to a lowercase MagicDNS hostname'
[[ $central_image =~ ^[^[:space:]@]+@sha256:[0-9a-f]{64}$ && $node_image =~ ^[^[:space:]@]+@sha256:[0-9a-f]{64}$ ]] || blocked 'set immutable PLAINPOST_NATIVE_TLS_CENTRAL_IMAGE and PLAINPOST_NATIVE_TLS_NODE_IMAGE'
[[ $notification_apns_team_id =~ ^[A-Za-z0-9._-]{1,128}$ && $notification_apns_key_id =~ ^[A-Za-z0-9._-]{1,128}$ ]] || blocked 'set APNs team and key identifiers'
[[ $fixture_root == /private/tmp/plainpost-native-tls-fixture-* && $fixture_root != *'/../'* && $fixture_root != */.. && $fixture_root != *'/./'* && -d $fixture_root && ! -L $fixture_root ]] || blocked 'set PLAINPOST_NATIVE_TLS_FIXTURE_ROOT to a normalized non-symlink disposable /private/tmp/plainpost-native-tls-fixture-* tree'
[[ $(cd -P "$fixture_root" && pwd) == "$fixture_root" ]] || blocked 'fixture tree must not traverse a symlink'
bash "$image_binder" "$release/release-manifest.json" "$central_image" "$node_image" || die 'supplied images do not bind to the verified release manifest'

if command -v ip >/dev/null; then
  ip -o -4 addr show | awk '{print $4}' | cut -d/ -f1 | grep -Fxq "$tailscale_ip" || blocked 'the requested Tailscale IPv4 is not assigned locally'
elif command -v ifconfig >/dev/null; then
  ifconfig | awk '/inet / {print $2}' | grep -Fxq "$tailscale_ip" || blocked 'the requested Tailscale IPv4 is not assigned locally'
else
  blocked 'neither ip nor ifconfig is available to prove the local Tailscale IPv4'
fi

for path in \
  "$fixture_root/bundle/postgres/init" \
  "$fixture_root/secrets" \
  "$fixture_root/public" \
  "$fixture_root/postgres-data" \
  "$fixture_root/node-data" \
  "$fixture_root/node-attachments" \
  "$fixture_root/backups" \
  "$fixture_root/receipts" \
  "$fixture_root/public/central-tls.crt" \
  "$fixture_root/public/node-tls.crt" \
  "$fixture_root/public/postgres-ca.pem"; do
  [[ -e $path ]] || blocked "fixture input is unavailable: ${path#$fixture_root/}"
done
for path in \
  "$fixture_root/secrets/central-notification-token-keyring" \
  "$fixture_root/secrets/central-apns-signing-key.p8"; do
  [[ -f $path && ! -L $path ]] || blocked "notification authority input is unavailable: ${path#$fixture_root/}"
done

command -v docker >/dev/null || blocked 'Docker is unavailable'

# Reuse the OCI loader's immutable helper image as a short-lived TLS client.
# The local host's own Tailscale address routes back through utun on macOS, so
# a host probe cannot prove the rendered listener without a routing loop.
tls_probe_image=quay.io/skopeo/stable@sha256:9fb5c292a0a96ebf9c52076a64e33def0964258ba8e5903aea449e74a27f9914

workspace=$(mktemp -d "/private/tmp/plainpost-native-tls.XXXXXX") || die 'cannot create disposable workspace'
project="plainpost-native-tls-${RANDOM}${RANDOM}"
compose_started=0
project_ownership_verified=0
assert_project_absent() {
  local existing
  for query in \
    'docker ps -aq --filter "label=com.docker.compose.project=$project"' \
    'docker volume ls -q --filter "label=com.docker.compose.project=$project"' \
    'docker network ls -q --filter "label=com.docker.compose.project=$project"'; do
    case "$query" in
      docker\ ps*) existing=$(docker ps -aq --filter "label=com.docker.compose.project=$project") || die 'cannot inspect pre-existing Compose containers' ;;
      docker\ volume*) existing=$(docker volume ls -q --filter "label=com.docker.compose.project=$project") || die 'cannot inspect pre-existing Compose volumes' ;;
      docker\ network*) existing=$(docker network ls -q --filter "label=com.docker.compose.project=$project") || die 'cannot inspect pre-existing Compose networks' ;;
    esac
    [[ -z $existing ]] || die "Compose project token is already in use: $project"
  done
  project_ownership_verified=1
}
cleanup() {
  status=$?
  cleanup_status=0
  cleanup_failure() {
    printf 'native TLS smoke cleanup failed: %s\n' "$1" >&2
    cleanup_status=1
  }
  if [[ $compose_started == 1 ]]; then
    if ! docker compose --project-name "$project" --env-file "$workspace/env.unraid" -f "$compose" down --volumes --remove-orphans >/dev/null 2>&1; then
      cleanup_failure compose-down
    fi
  fi

  if [[ $project_ownership_verified == 1 ]]; then
    project_containers=''
    if ! project_containers=$(docker ps -aq --filter "label=com.docker.compose.project=$project" 2>/dev/null); then
      cleanup_failure project-containers-query
    else
      for container in $project_containers; do
        if ! docker rm --force "$container" >/dev/null 2>&1; then
          cleanup_failure project-container-remove
        fi
      done
      if ! project_containers=$(docker ps -aq --filter "label=com.docker.compose.project=$project" 2>/dev/null); then
        cleanup_failure project-containers-recheck
      elif [[ -n $project_containers ]]; then
        cleanup_failure project-containers-retained
      fi
    fi

    project_volumes=''
    if ! project_volumes=$(docker volume ls -q --filter "label=com.docker.compose.project=$project" 2>/dev/null); then
      cleanup_failure project-volumes-query
    else
      for volume in $project_volumes; do
        if ! docker volume rm "$volume" >/dev/null 2>&1; then
          cleanup_failure project-volume-remove
        fi
      done
      if ! project_volumes=$(docker volume ls -q --filter "label=com.docker.compose.project=$project" 2>/dev/null); then
        cleanup_failure project-volumes-recheck
      elif [[ -n $project_volumes ]]; then
        cleanup_failure project-volumes-retained
      fi
    fi

    project_networks=''
    if ! project_networks=$(docker network ls -q --filter "label=com.docker.compose.project=$project" 2>/dev/null); then
      cleanup_failure project-networks-query
    else
      for network in $project_networks; do
        if ! docker network rm "$network" >/dev/null 2>&1; then
          cleanup_failure project-network-remove
        fi
      done
      if ! project_networks=$(docker network ls -q --filter "label=com.docker.compose.project=$project" 2>/dev/null); then
        cleanup_failure project-networks-recheck
      elif [[ -n $project_networks ]]; then
        cleanup_failure project-networks-retained
      fi
    fi
  fi

  if [[ -f $workspace/oci-registry.env ]]; then
    # The state file is produced by the repository loader. Parse and validate
    # each exact identity before attempting a targeted removal.
    loader_central_image=$(awk -F= '$1 == "PLAINPOST_NATIVE_TLS_CENTRAL_LOCAL_IMAGE" {print substr($0, index($0,"=")+1)}' "$workspace/oci-registry.env")
    loader_node_image=$(awk -F= '$1 == "PLAINPOST_NATIVE_TLS_NODE_LOCAL_IMAGE" {print substr($0, index($0,"=")+1)}' "$workspace/oci-registry.env")
    loader_container=$(awk -F= '$1 == "PLAINPOST_NATIVE_TLS_REGISTRY_CONTAINER" {print substr($0, index($0,"=")+1)}' "$workspace/oci-registry.env")
    loader_network=$(awk -F= '$1 == "PLAINPOST_NATIVE_TLS_REGISTRY_NETWORK" {print substr($0, index($0,"=")+1)}' "$workspace/oci-registry.env")
    for image in "$loader_central_image" "$loader_node_image"; do
      if [[ ! $image =~ ^[^[:space:]@]+@sha256:[0-9a-f]{64}$ ]]; then
        cleanup_failure loader-image-identity
        continue
      fi
      if ! docker image rm --force "$image" >/dev/null 2>&1; then
        cleanup_failure loader-image-remove
      fi
      image_inspect_status=0
      docker image inspect "$image" >/dev/null 2>&1 || image_inspect_status=$?
      if [[ $image_inspect_status == 0 ]]; then
        cleanup_failure loader-image-retained
      elif [[ $image_inspect_status != 1 ]]; then
        cleanup_failure loader-image-recheck
      fi
    done
    if [[ ! $loader_container =~ ^[A-Za-z0-9_.-]+$ ]]; then
      cleanup_failure loader-container-identity
    else
      if ! docker rm --force --volumes "$loader_container" >/dev/null 2>&1; then
        cleanup_failure loader-container-remove
      fi
      container_inspect_status=0
      docker inspect "$loader_container" >/dev/null 2>&1 || container_inspect_status=$?
      if [[ $container_inspect_status == 0 ]]; then
        cleanup_failure loader-container-retained
      elif [[ $container_inspect_status != 1 ]]; then
        cleanup_failure loader-container-recheck
      fi
    fi
    if [[ ! $loader_network =~ ^[A-Za-z0-9_.-]+$ ]]; then
      cleanup_failure loader-network-identity
    else
      if ! docker network rm "$loader_network" >/dev/null 2>&1; then
        cleanup_failure loader-network-remove
      fi
      network_inspect_status=0
      docker network inspect "$loader_network" >/dev/null 2>&1 || network_inspect_status=$?
      if [[ $network_inspect_status == 0 ]]; then
        cleanup_failure loader-network-retained
      elif [[ $network_inspect_status != 1 ]]; then
        cleanup_failure loader-network-recheck
      fi
    fi
  fi

  if ! find "$workspace" -depth -delete >/dev/null 2>&1; then
    cleanup_failure workspace-delete
  fi
  if [[ -e "$workspace" ]]; then
    cleanup_failure workspace-retained
  fi
  if [[ $status -eq 0 && $cleanup_status -ne 0 ]]; then
    status=1
  fi
  exit "$status"
}
trap cleanup EXIT
assert_project_absent

central_digest=$(jq -er '.images.api.runnable_manifest_sha256' "$release/release-manifest.json") || die 'Central release digest is unavailable'
node_digest=$(jq -er '.images.sync_node.runnable_manifest_sha256' "$release/release-manifest.json") || die 'Node release digest is unavailable'
bash "$oci_loader" "$release/plainpost-api.oci.tar" "$central_digest" "$release/plainpost-sync-node.oci.tar" "$node_digest" "$workspace" "$project"
source "$workspace/oci-registry.env"
central_image=$PLAINPOST_NATIVE_TLS_CENTRAL_LOCAL_IMAGE
node_image=$PLAINPOST_NATIVE_TLS_NODE_LOCAL_IMAGE
bash "$image_binder" "$release/release-manifest.json" "$central_image" "$node_image" || die 'locally imported images do not bind to the verified release manifest'
docker image inspect "$central_image" >/dev/null
docker image inspect "$node_image" >/dev/null

printf '%s\n' \
  "PLAINPOST_BUNDLE_ROOT=$fixture_root/bundle" \
  "PLAINPOST_SECRET_ROOT=$fixture_root/secrets" \
  "PLAINPOST_PUBLIC_ROOT=$fixture_root/public" \
  "PLAINPOST_POSTGRES_DATA_ROOT=$fixture_root/postgres-data" \
  "PLAINPOST_NODE_DATA_ROOT=$fixture_root/node-data" \
  "PLAINPOST_NODE_ATTACHMENTS_ROOT=$fixture_root/node-attachments" \
  "PLAINPOST_BACKUP_ROOT=$fixture_root/backups" \
  "PLAINPOST_RECEIPTS_ROOT=$fixture_root/receipts" \
  "PLAINPOST_TAILSCALE_IPV4=$tailscale_ip" \
  "PLAINPOST_TAILSCALE_HOSTNAME=$tailscale_hostname" \
  "PLAINPOST_NODE_FALLBACK_DNS=${PLAINPOST_NODE_FALLBACK_DNS:-$(awk '/^nameserver / {print $2; exit}' /etc/resolv.conf)}" \
  "PLAINPOST_CENTRAL_IMAGE=$central_image" \
  "PLAINPOST_NODE_IMAGE=$node_image" \
  "PLAINPOST_NODE_MASTER_KEY_VERSION=1" \
  "PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES=104857600" \
  "PLAINPOST_ACCOUNT_OFFLINE_ROOT_KEY_ID=account-root-local" \
  "PLAINPOST_ACCOUNT_APPLE_MACOS_AUDIENCE=com.marynavdovenko.Plainpost" \
  "PLAINPOST_ACCOUNT_APPLE_IOS_AUDIENCE=com.marynavdovenko.Plainpost.iOS" \
  "PLAINPOST_ACCOUNT_APPLE_IPADOS_AUDIENCE=com.marynavdovenko.Plainpost.iOS" \
  "PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID=plainpost-native-tls-fixture.apps.googleusercontent.com" >"$workspace/env.unraid"
printf '%s\n' \
  "PLAINPOST_NOTIFICATION_APNS_TEAM_ID=$notification_apns_team_id" \
  "PLAINPOST_NOTIFICATION_APNS_KEY_ID=$notification_apns_key_id" >>"$workspace/env.unraid"

bash "$bundle_validator" --native-tls-fixture "$workspace/env.unraid" "$compose"
docker compose --project-name "$project" --env-file "$workspace/env.unraid" -f "$compose" config >/dev/null
compose_started=1
docker compose --project-name "$project" --env-file "$workspace/env.unraid" -f "$compose" up --detach --wait --pull never

verify_native_tls_healthz() {
  local port=$1 service=$2 ca_bundle="$fixture_root/public/postgres-ca.pem"
  docker run --rm --pull never --entrypoint /usr/bin/curl --network "${project}_postgres-internal" \
    --mount "type=bind,src=$ca_bundle,dst=/run/plainpost-public/ca.pem,readonly" \
    "$tls_probe_image" --fail --silent --show-error --proto '=https' --tlsv1.3 \
    --cacert /run/plainpost-public/ca.pem --connect-to "$tailscale_hostname:$port:$service:8080" \
    "https://$tailscale_hostname:$port/healthz" >/dev/null
}

for port_and_service in '18081:central' '18443:sync-node'; do
  port=${port_and_service%%:*}
  service=${port_and_service##*:}
  verify_native_tls_healthz "$port" "$service"
done
printf 'native TLS smoke verified: Central and Node healthz over hostname-verified TLS 1.3\n'
