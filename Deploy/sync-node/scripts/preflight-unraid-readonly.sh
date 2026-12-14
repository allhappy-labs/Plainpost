#!/usr/bin/env bash
# Collect bounded, non-secret facts before a separately approved Unraid change.
set -euo pipefail
IFS=$'\n\t'

usage() {
	printf '%s\n' 'usage: preflight-unraid-readonly.sh <bitwarden-ssh-agent-socket> <root@192.168.1.2>' >&2
	exit 64
}

[[ $# -eq 2 ]] || usage
agent_socket=$1
target=$2
expected_target='root@192.168.1.2'
if ! [[ "$target" == "$expected_target" ]]; then
	printf '%s\n' 'preflight_status=blocked' 'preflight_blocker=target_must_be_root_at_192_168_1_2'
	exit 64
fi
[[ -S "$agent_socket" ]] || {
  printf '%s\n' 'preflight_status=blocked' 'preflight_blocker=bitwarden_ssh_agent_socket_unavailable'
  exit 69
}

readonly_remote_command=$(cat <<'REMOTE_COMMAND'
# BEGIN READ_ONLY_REMOTE_COMMAND
set -uo pipefail
report_unknown() { printf '%s=unknown_read_only_probe_unavailable\n' "$1"; }
report_value() { printf '%s=%s\n' "$1" "$2"; }
has_tool() { tool=$(command -v "$1") && [ -n "$tool" ]; }
report_memory_kib_field() {
  label=$1
  field=$2
  if [ -r /proc/meminfo ] && has_tool awk && value=$(awk -v wanted="$field" '
    $1 == wanted && $2 ~ /^[0-9]+$/ && $3 == "kB" {
      printf "%.0f\n", $2 * 1024
      found = 1
      exit
    }
    END { if (!found) exit 1 }
  ' /proc/meminfo); then
    if [[ "$value" =~ ^[0-9]+$ ]]; then
      report_value "$label" "$value"
    else
      report_unknown "$label"
    fi
  else
    report_unknown "$label"
  fi
}
report_root_metadata() {
  label=$1
  path=$2
  if ! has_tool stat || [ -L "$path" ]; then
    report_unknown "$label"
  elif [ ! -e "$path" ]; then
    printf '%s=absent\n' "$label"
  elif ! [ -d "$path" ]; then
    report_unknown "$label"
  elif value=$(stat -c '%F:%a:%u:%g' "$path"); then
    if [[ "$value" == directory:* ]]; then
      metadata=${value#directory:}
      report_value "$label" "present_directory_$metadata"
    else
      report_unknown "$label"
    fi
  else
    report_unknown "$label"
  fi
}

printf '%s\n' 'preflight_scope=read_only_non_secret'
if value=$(hostname); then report_value hostname "$value"; else report_unknown hostname; fi
if [ -r /etc/unraid-version ]; then
  if value=$(cat /etc/unraid-version); then report_value unraid_version "$value"; else report_unknown unraid_version; fi
else
  report_unknown unraid_version
fi

if has_tool docker && value=$(docker version --format '{{.Server.Version}}'); then
  report_value docker_server_version "$value"
  if value=$(docker compose version --short); then report_value compose_version "$value"; else report_unknown compose_version; fi
  if value=$(docker buildx version); then report_value buildx_version "$value"; else report_unknown buildx_version; fi
  if value=$(docker ps -a --format '{{.Names}}' | { grep -E '(^|[-_])plainpost([-_]|$)' || :; } | wc -l); then report_value plainpost_container_count "$value"; else report_unknown plainpost_container_count; fi
  if value=$(docker network ls --format '{{.Name}}' | { grep -E '(^|[-_])plainpost([-_]|$)' || :; } | wc -l); then report_value plainpost_network_count "$value"; else report_unknown plainpost_network_count; fi
  if value=$(docker volume ls --format '{{.Name}}' | { grep -E '(^|[-_])plainpost([-_]|$)' || :; } | wc -l); then report_value plainpost_volume_count "$value"; else report_unknown plainpost_volume_count; fi
  if value=$(docker image ls --filter 'label=org.opencontainers.image.revision=e72e330087a440a119472e0514c65c4b03cfd41e' -q | wc -l); then report_value release_revision_label_candidate_image_count "$value"; else report_unknown release_revision_label_candidate_image_count; fi
  printf '%s\n' 'release_exact_runnable_manifest_proof=unknown_requires_approved_load_and_local_verification'
else
  report_unknown docker_server_version
  report_unknown compose_version
  report_unknown buildx_version
  report_unknown plainpost_container_count
  report_unknown plainpost_network_count
  report_unknown plainpost_volume_count
  report_unknown release_revision_label_candidate_image_count
  printf '%s\n' 'release_exact_runnable_manifest_proof=unknown_docker_unavailable'
fi

if has_tool nproc; then if value=$(nproc); then report_value cpu_count "$value"; else report_unknown cpu_count; fi; else report_unknown cpu_count; fi
report_memory_kib_field memory_total_bytes MemTotal:
report_memory_kib_field memory_available_bytes MemAvailable:
if [ -d /mnt/cache ] && has_tool df; then
  if value=$(df -B1 --output=size /mnt/cache | sed -n '2p'); then report_value physical_cache_total_bytes "$value"; else report_unknown physical_cache_total_bytes; fi
  if value=$(df -B1 --output=avail /mnt/cache | sed -n '2p'); then report_value physical_cache_available_bytes "$value"; else report_unknown physical_cache_available_bytes; fi
else
  report_unknown physical_cache_total_bytes
  report_unknown physical_cache_available_bytes
fi
if [ -d /mnt/cache ] && has_tool stat; then
  if value=$(stat -f -c '%T' /mnt/cache); then report_value physical_cache_filesystem "$value"; else report_unknown physical_cache_filesystem; fi
  if value=$(stat -c '%a:%u:%g' /mnt/cache); then report_value physical_cache_mode_owner "$value"; else report_unknown physical_cache_mode_owner; fi
  printf '%s\n' 'physical_cache_root_capability=requires_post_approval_creation_and_leaf_mode_verification'
else
  report_unknown physical_cache_filesystem
  report_unknown physical_cache_mode_owner
  printf '%s\n' 'physical_cache_root_capability=unknown_cache_path_unavailable'
fi
report_root_metadata physical_root_bundle /mnt/cache/appdata/plainpost-sync-node
report_root_metadata physical_root_secrets /mnt/cache/appdata/plainpost-secrets
report_root_metadata physical_root_public /mnt/cache/appdata/plainpost-public
report_root_metadata physical_root_postgres /mnt/cache/appdata/plainpost-postgres
report_root_metadata physical_root_node /mnt/cache/appdata/plainpost-node
report_root_metadata physical_root_attachments /mnt/cache/appdata/plainpost-attachments
report_root_metadata physical_root_backups /mnt/cache/appdata/plainpost-backups
report_root_metadata physical_root_receipts /mnt/cache/appdata/plainpost-receipts

if has_tool tailscale && has_tool jq; then
  if value=$(tailscale status --json | jq -er '[.Self.DNSName, (.Self.TailscaleIPs[]? | select(test("^100\\."))), (.Self.Online | tostring)] | @tsv'); then report_value tailscale_self_dns_name_ipv4_online "$value"; else report_unknown tailscale_self_dns_name_ipv4_online; fi
else
  report_unknown tailscale_self_dns_name_ipv4_online
fi

if has_tool ss; then
  if value=$(ss -H -ltn 'sport = :18081'); then if [ -n "$value" ]; then printf '%s\n' 'port_18081=occupied'; else printf '%s\n' 'port_18081=free'; fi; else report_unknown port_18081; fi
  if value=$(ss -H -ltn 'sport = :18443'); then if [ -n "$value" ]; then printf '%s\n' 'port_18443=occupied'; else printf '%s\n' 'port_18443=free'; fi; else report_unknown port_18443; fi
else
  report_unknown port_18081
  report_unknown port_18443
fi
if has_tool ip; then
  if value=$(ip route get 100.64.0.1 | sed -n '1p'); then report_value tailscale_cgnat_route_fact "$value"; else report_unknown tailscale_cgnat_route_fact; fi
else
  report_unknown tailscale_cgnat_route_fact
fi
printf '%s\n' 'planned_compose_subnet_collision=not_applicable_no_fixed_ipam_subnet'
printf '%s\n' 'preflight_status=completed_read_only'
# END READ_ONLY_REMOTE_COMMAND
REMOTE_COMMAND
)

ssh_options=(
  -o StrictHostKeyChecking=yes
  -o BatchMode=yes
  -o ConnectTimeout=10
  -o ConnectionAttempts=1
  -o ServerAliveInterval=5
  -o ServerAliveCountMax=1
  -o RequestTTY=no
  -o ClearAllForwardings=yes
  -o ForwardAgent=no
  -o PermitLocalCommand=no
  -o LogLevel=ERROR
)
if ! SSH_AUTH_SOCK=$agent_socket ssh "${ssh_options[@]}" "$target" "$readonly_remote_command" 2>/dev/null; then
  printf '%s\n' 'preflight_status=blocked' 'preflight_blocker=ssh_readonly_probe_failed'
  exit 69
fi
