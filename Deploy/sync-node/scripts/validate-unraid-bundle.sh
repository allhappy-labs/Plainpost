#!/usr/bin/env bash
set -euo pipefail
IFS=$'\n\t'

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
native_tls_fixture=0
if [[ ${1:-} == --native-tls-fixture ]]; then
  native_tls_fixture=1
  shift
fi
[[ $# -le 2 ]] || { printf '%s\n' 'usage: validate-unraid-bundle.sh [--native-tls-fixture] [env-file] [compose-file]' >&2; exit 1; }
env_file=${1:-"$root/env.unraid.example"}
compose_file=${2:-"$root/compose.unraid.yml"}
rendered=$(mktemp)
trap 'rm -f -- "$rendered"' EXIT

[[ -f "$env_file" && -f "$compose_file" ]] || { printf '%s\n' 'Unraid bundle inputs are unavailable' >&2; exit 1; }
command -v python3 >/dev/null 2>&1 || { printf '%s\n' 'python3 is required to validate rendered Compose JSON' >&2; exit 1; }
docker compose --env-file "$env_file" -f "$compose_file" config --format json >"$rendered"
python3 "$root/scripts/validate_unraid_bundle.py" "$rendered" "$compose_file" "$env_file" "$native_tls_fixture"
printf '%s\n' 'Unraid bundle validation passed'
