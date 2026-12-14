#!/usr/bin/env bash
set -euo pipefail
IFS=$'\n\t'

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)
owner="$root/Scripts/test-sync-node-native-tls-release.sh"
exercise="$root/Deploy/sync-node/scripts/exercise-unraid-native-tls.sh"
secret_ownership_helper="$root/Scripts/lib/prepare-container-secret-ownership.sh"
notification_fixture_helper="$root/Scripts/lib/prepare-native-tls-notification-fixture.sh"

fail() { printf 'native TLS release contract: %s\n' "$*" >&2; exit 1; }
[[ -x "$owner" ]] || fail 'native TLS release owner is missing or not executable'
[[ -x "$exercise" ]] || fail 'repository native TLS exercise is missing or not executable'
[[ -x "$secret_ownership_helper" ]] || fail 'container secret ownership helper is missing or not executable'
[[ -x "$notification_fixture_helper" ]] || fail 'native TLS notification fixture helper is missing or not executable'

for required in \
  'PLAINPOST_NATIVE_TLS_TAILSCALE_IPV4' \
  'PLAINPOST_NATIVE_TLS_TAILSCALE_HOSTNAME' \
  'fixture_root=$(mktemp -d /private/tmp/plainpost-native-tls-fixture.' \
  'bundle/postgres/init' 'go run ./cmd/plainpost-acceptance-artifacts' \
  'load-oci-archive-to-local-registry.sh' 'oci-registry.env' \
  'PLAINPOST_NATIVE_TLS_FIXTURE_ROOT' \
  'PLAINPOST_NATIVE_TLS_CENTRAL_IMAGE' \
  'PLAINPOST_NATIVE_TLS_NODE_IMAGE' \
  'load-oci-archive-to-local-registry.sh' \
  'verify-release.sh' 'release-manifest.json' 'runnable_manifest_sha256' \
  'exercise-unraid-native-tls.sh' 'find "$loader_workspace" -depth -delete' \
  'find "$fixture_root" -depth -delete' \
  '[ ! -e "$fixture_root" ]' 'stage=cleanup'; do
  grep -F -- "$required" "$owner" >/dev/null || fail "owner lacks executable contract $required"
done

for required in \
  'ca_bundle="$fixture_root/public/postgres-ca.pem"' \
  '"$fixture_root/public/postgres-ca.pem"' \
  'dst=/run/plainpost-public/ca.pem,readonly' \
  '--cacert /run/plainpost-public/ca.pem'; do
  grep -F -- "$required" "$exercise" >/dev/null || fail "native TLS exercise lacks CA-bundle contract $required"
done
for required in 'secret_ownership_helper=' 'postgres_ownership_image=' \
  'native-release' 'chown 65532:65532' 'chown 70:70'; do
  grep -F -- "$required" "$owner" "$secret_ownership_helper" >/dev/null || fail "native TLS owner lacks exact secret ownership seam $required"
done
for required in 'notification_fixture_helper=' \
  '"$notification_fixture_helper" prepare "$fixture_root"' \
  'PLAINPOST_NOTIFICATION_APNS_TEAM_ID=PLAINPOSTTEST' \
  'PLAINPOST_NOTIFICATION_APNS_KEY_ID=TESTKEY001'; do
  grep -F -- "$required" "$owner" >/dev/null || fail "native TLS owner lacks disposable notification fixture seam $required"
done
for required in 'secret_ownership_container=' '--name "$secret_ownership_container"' \
  '--label com.plainpost.secret-ownership=1' \
  '--label com.plainpost.secret-ownership-token="$secret_ownership_token"' \
  'cleanup_secret_ownership_container'; do
  grep -F -- "$required" "$secret_ownership_helper" >/dev/null || fail "secret ownership helper lacks exact cleanup seam $required"
done

for required in \
  'project_ownership_verified=0' \
  'assert_project_absent' \
  'label=com.docker.compose.project=$project' \
  'project_ownership_verified=1' \
  'if [[ $project_ownership_verified == 1 ]]; then'; do
  grep -F -- "$required" "$exercise" >/dev/null || fail "native TLS exercise lacks project ownership guard $required"
done
if grep -F -- 'certificate=$2' "$exercise" >/dev/null || \
   grep -F -- 'for port_and_certificate in "18081:$fixture_root/public/central-tls.crt' "$exercise" >/dev/null || \
   grep -F -- 'for port_and_certificate in "18443:$fixture_root/public/node-tls.crt' "$exercise" >/dev/null; then
  fail 'native TLS exercise trusts service leaf certificates as CA anchors'
fi

# Cleanup must be an executable gate: only this Compose project, loader image
# references, loader resources, and the exact workspace may be removed, and
# success must not hide a failed cleanup or retained resource.
for required in \
  'cleanup_status=0' 'cleanup_failure' 'compose_started=1' \
  'docker ps -aq --filter "label=com.docker.compose.project=$project"' \
  'docker volume ls -q --filter "label=com.docker.compose.project=$project"' \
  'docker network ls -q --filter "label=com.docker.compose.project=$project"' \
  'docker image inspect "$image"' \
  'find "$workspace" -depth -delete' '[[ -e "$workspace" ]]' \
  'if [[ $status -eq 0 && $cleanup_status -ne 0 ]]; then'; do
  grep -F -- "$required" "$exercise" >/dev/null || fail "exercise cleanup lacks exact executable guard $required"
done
if grep -F 'rm -rf -- "$workspace"' "$exercise" >/dev/null; then
  fail 'exercise cleanup uses broad workspace removal'
fi
if grep -F '|| true' "$exercise" >/dev/null; then
  fail 'exercise cleanup suppresses an operational failure'
fi
for forbidden in 'PLAINPOST_NATIVE_TLS_FIXTURE_TEMPLATE' 'PLAINPOST_RELEASE_FIXTURE_TEMPLATE' \
  'set a prepared native TLS fixture template' 'set image references returned by the repository OCI loader'; do
  if grep -F -- "$forbidden" "$owner" >/dev/null; then
    fail "owner still accepts caller-prepared state $forbidden"
  fi
done
if grep -F '127.0.0.1/plainpost-central@sha256:' "$owner" >/dev/null || grep -F '127.0.0.1/plainpost-sync-node@sha256:' "$owner" >/dev/null; then
  fail 'native TLS owner defaults to an unloaded manifest-shaped image reference'
fi

# Execute the fixture seam independently of Docker and release archives. This
# proves the generated documents have usable crypto/encoding shapes and that
# its preflight fails closed when any required authority file is absent.
notification_fixture_root=$(mktemp -d /private/tmp/plainpost-native-tls-notification-contract.XXXXXX)
cleanup_notification_fixture() {
  find "$notification_fixture_root" -depth -delete >/dev/null 2>&1 || :
}
trap cleanup_notification_fixture EXIT HUP INT TERM
mkdir -m 0700 "$notification_fixture_root/secrets"
"$notification_fixture_helper" prepare "$notification_fixture_root"
"$notification_fixture_helper" verify "$notification_fixture_root"
python3 - "$notification_fixture_root/secrets/central-notification-token-keyring" <<'PY'
import base64
import pathlib
import sys

version, encoded = pathlib.Path(sys.argv[1]).read_text().strip().split(":", 1)
if version != "1" or len(base64.b64decode(encoded + "=" * (-len(encoded) % 4), validate=True)) != 32:
    raise SystemExit("notification keyring is not one raw-base64 32-byte version")
PY
openssl pkey -in "$notification_fixture_root/secrets/central-apns-signing-key.p8" -check -noout >/dev/null
openssl ec -in "$notification_fixture_root/secrets/central-apns-signing-key.p8" -text -noout 2>/dev/null | grep -Fq 'ASN1 OID: prime256v1' || fail 'APNs fixture key is not P-256'
for required_file in \
  "$notification_fixture_root/secrets/central-notification-token-keyring" \
  "$notification_fixture_root/secrets/central-apns-signing-key.p8"; do
  mv "$required_file" "$required_file.missing"
  if "$notification_fixture_helper" verify "$notification_fixture_root" >/dev/null 2>&1; then
    fail 'notification fixture preflight accepted a missing authority file'
  fi
  mv "$required_file.missing" "$required_file"
done

for forbidden in 'ssh ' 'root@192.168.1.2' 'tailscale cert' 'tailscale certs' \
  'docker compose pull' '--pull always' 'status=passed'; do
  if grep -F -- "$forbidden" "$owner" >/dev/null; then
    fail "owner contains forbidden external or mutable operation $forbidden"
  fi
done

printf 'sync_node_native_tls_release_contract=passed\n'
