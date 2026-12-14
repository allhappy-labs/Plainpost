#!/bin/sh
set -eu

# Checks the packet against the pinned root set the apps carry
# (Protocol/account-v1/fixtures/production-root-set.json). While the backup root
# is still a placeholder it passes with a WARN line; a configured backup must be
# valid and mounted (#40, design D3).
if [ "$#" -ne 3 ]; then
  echo "usage: $0 ABSOLUTE_PRIVATE_DIRECTORY ABSOLUTE_ACCOUNT_PUBLIC_DIRECTORY EXPECTED_ACCOUNT_ROOT_SHA256" >&2
  exit 2
fi

private_directory=$1
account_public_directory=$2
expected_account_root_sha256=$3
for path in "$private_directory" "$account_public_directory"; do
  case "$path" in
    /*) ;;
    *) echo "authority paths must be absolute" >&2; exit 2 ;;
  esac
done

repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$repo_root/Services/PlainpostHosted"
export GOPROXY=off
export GOSUMDB=off
exec go run ./cmd/plainpost-verify-key-authority \
  --private-dir "$private_directory" \
  --account-public-dir "$account_public_directory" \
  --expected-account-root-sha256 "$expected_account_root_sha256" \
  --root-set "$repo_root/Protocol/account-v1/fixtures/production-root-set.json"
