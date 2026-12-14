#!/usr/bin/env bash
# Static checks for the hosted staging stack (Deploy/hosted/staging). Starts no container: it
# reads `docker compose config` with the dummy env.example, the edge and OpenBao files, and the
# runner script. Prints `hosted staging contract PASS` or names every failed check and exits 1.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
staging="$root/Deploy/hosted/staging"
compose_file="$staging/compose.staging.yml"
env_example="$staging/env.example"
runner="$root/Scripts/test-hosted-staging.sh"
dockerfile_node="$root/Services/PlainpostGo/Dockerfile.sync-node"
dockerfile_api="$root/Services/PlainpostHosted/Dockerfile.api"
dockerfile_sync_control="$root/Services/PlainpostHosted/Dockerfile.sync-control"

failed=0
fail() {
  echo "contract FAIL: $*" >&2
  failed=1
}

for f in "$compose_file" "$env_example" "$staging/edge/haproxy.cfg" "$staging/openbao/init.sh" "$runner" \
  "$dockerfile_node" "$dockerfile_api" "$dockerfile_sync_control"; do
  if [ ! -f "$f" ]; then
    echo "contract FAIL: missing ${f#"$root"/}" >&2
    exit 1
  fi
done

# 1. The file is valid Compose with the dummy environment (every profile included).
if ! docker compose --env-file "$env_example" --profile '*' -f "$compose_file" config -q; then
  echo "contract FAIL: docker compose config -q" >&2
  exit 1
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
# Resolved with every image variable a developer might have exported set to a decoy: the pins
# must not move (Compose prefers the shell to --env-file).
env STAGING_RUNTIME_IMAGE=decoy/runtime:x OPENBAO_IMAGE=decoy/openbao:x EDGE_HAPROXY_IMAGE=decoy/edge:x \
  POSTGRES_IMAGE=decoy/postgres:x \
  docker compose --env-file "$env_example" --profile '*' -f "$compose_file" config --format json >"$work/config.json"
staging_root="$(sed -n 's/^STAGING_ROOT=//p' "$env_example")"
[ -n "$staging_root" ] || fail "env.example sets no STAGING_ROOT"
root_key_id="$(sed -n 's/^STAGING_ROOT_KEY_ID=//p' "$env_example")"
[ -n "$root_key_id" ] || fail "env.example sets no STAGING_ROOT_KEY_ID"

# The literal pins (x-staging-images), read from the file itself, not the resolved model.
sed -n '/^x-staging-images:$/,/^$/p' "$compose_file" |
  sed -n 's/^  \([a-z]*\): &[a-z-]* \(.*\)$/\1 \2/p' >"$work/pins.txt"
[ "$(wc -l <"$work/pins.txt")" -eq 4 ] || fail "x-staging-images does not hold the four literal pins"
if grep -q '\$' "$work/pins.txt"; then
  fail "x-staging-images interpolates a variable: $(tr '\n' ' ' <"$work/pins.txt")"
fi

# The production images' binary paths (ENTRYPOINT ["/plainpost-..."]).
entrypoint() { # <Dockerfile>
  sed -n 's/^ENTRYPOINT \["\(\/plainpost-[a-z-]*\)".*/\1/p' "$1" | tail -n 1
}
bin_node="$(entrypoint "$dockerfile_node")"
bin_api="$(entrypoint "$dockerfile_api")"
bin_sync_control="$(entrypoint "$dockerfile_sync_control")"
for b in "$bin_node" "$bin_api" "$bin_sync_control"; do
  [ -n "$b" ] || fail "a production Dockerfile has no ENTRYPOINT [\"/plainpost-...\"]"
done

# The hosted Central origin staging stands in for. The Node takes any
# canonical origin from its environment; hosted Central is this one.
official="https://api.plainpost.dev"

# 2-6, 8, 9. Everything that reads the resolved model.
if ! python3 -I - "$work/config.json" "$staging_root" "$root/Deploy" "$official" "$work/pins.txt" \
  "$root_key_id" "$bin_node" "$bin_api" "$bin_sync_control" <<'PY'; then
import ipaddress, json, re, sys
from urllib.parse import urlparse

config_path, staging_root, deploy_root, official, pins_path, root_key_id = sys.argv[1:7]
bin_node, bin_api, bin_sync_control = sys.argv[7:10]
with open(config_path) as f:
    model = json.load(f)
services = model.get("services", {})
bad = []

def env(service):
    return services.get(service, {}).get("environment", {}) or {}

# Every image is pinned by digest.
for name, svc in sorted(services.items()):
    image = svc.get("image", "")
    if not re.search(r"@sha256:[0-9a-f]{64}$", image):
        bad.append(f"{name}: image not pinned by digest: {image!r}")
    if "build" in svc:
        bad.append(f"{name}: builds an image; staging bind-mounts binaries into pinned images")

# Every image is its literal pin (an exported variable changes nothing).
with open(pins_path) as f:
    pins = dict(line.split(" ", 1) for line in f.read().splitlines() if " " in line)
def pin_for(name):
    if name == "postgres":
        return pins.get("postgres")
    if name in ("openbao", "openbao-init"):
        return pins.get("openbao")
    if name == "edge":
        return pins.get("edge")
    return pins.get("runtime")
for name, svc in sorted(services.items()):
    want = pin_for(name)
    if svc.get("image") != want:
        bad.append(f"{name}: image resolves to {svc.get('image')!r}, want the pin {want!r}")

# Every Plainpost binary sits at its production image's path, as entrypoint, healthcheck and
# mount target (runbooks and e2e run `compose exec <service> /plainpost-... operations ...`).
binary = {"node-1": bin_node, "node-2": bin_node, "node-migrate": bin_node,
          "sync-control": bin_sync_control, "sync-control-migrate": bin_sync_control,
          "central": bin_api}
for name in services:
    if name.startswith("fake-"):
        binary[name] = "/plainpost-provider-fake"
for name, want in sorted(binary.items()):
    svc = services.get(name)
    if svc is None:
        bad.append(f"{name}: missing")
        continue
    ep = svc.get("entrypoint") or []
    if not ep or ep[0] != want:
        bad.append(f"{name}: entrypoint {ep[:1]}, want the production path {want!r}")
    test = (svc.get("healthcheck") or {}).get("test") or []
    if len(test) > 1 and test[0] == "CMD" and test[1].startswith("/") and test[1] != want:
        bad.append(f"{name}: healthcheck runs {test[1]!r}, want {want!r}")
    mounts = [v for v in svc.get("volumes", []) or [] if v.get("target") == want]
    if len(mounts) != 1 or not mounts[0].get("source", "").endswith("/bin/linux" + want):
        bad.append(f"{name}: {want} is not bind-mounted from the run's bin/linux{want}")
    for vol in svc.get("volumes", []) or []:
        if vol.get("target", "").startswith("/opt/plainpost"):
            bad.append(f"{name}: mounts {vol.get('target')} (not a production path)")

# The offline root key ID comes from the run's manifest (STAGING_ROOT_KEY_ID), not a literal.
for name, key in (("central", "PLAINPOST_ACCOUNT_OFFLINE_ROOT_KEY_ID"),
                  ("node-1", "PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID"),
                  ("node-2", "PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID")):
    if env(name).get(key) != root_key_id:
        bad.append(f"{name}: {key} is {env(name).get(key)!r}, not STAGING_ROOT_KEY_ID")

# core's fixed subnet stays out of Docker Engine's default address pools.
default_pools = [ipaddress.ip_network("172.16.0.0/12"), ipaddress.ip_network("192.168.0.0/16")]
for cfg in ((model.get("networks", {}).get("core", {}).get("ipam") or {}).get("config") or []):
    subnet = ipaddress.ip_network(cfg.get("subnet", "0.0.0.0/32"))
    if any(subnet.overlaps(pool) for pool in default_pools):
        bad.append(f"core: subnet {subnet} overlaps Docker's default address pools")

# Every published port is loopback-only.
for name, svc in sorted(services.items()):
    for port in svc.get("ports", []) or []:
        if port.get("host_ip") != "127.0.0.1":
            bad.append(f"{name}: port {port.get('target')} is published on {port.get('host_ip')!r}, not 127.0.0.1")

# Acceptance environments.
if env("central").get("PLAINPOST_ENV") != "acceptance":
    bad.append("central: PLAINPOST_ENV must be acceptance")
if env("sync-control").get("PLAINPOST_SYNC_CONTROL_ENV") != "acceptance":
    bad.append("sync-control: PLAINPOST_SYNC_CONTROL_ENV must be acceptance")

# The edge's fixed address on core, and the Nodes' trust of it alone.
edge_core = (services.get("edge", {}).get("networks", {}) or {}).get("core") or {}
edge_ip = edge_core.get("ipv4_address", "")
if not edge_ip:
    bad.append("edge: no fixed ipv4_address on core")
for node in ("node-1", "node-2"):
    e = env(node)
    if node not in services:
        bad.append(f"{node}: missing")
        continue
    for key, want in (("PLAINPOST_NODE_TENANCY", "multi"),
                      ("PLAINPOST_NODE_TENANT_KEY_DESTROYER", "external"),
                      ("PLAINPOST_NODE_SENDING_LIMITS", "on"),
                      ("PLAINPOST_NODE_TRUSTED_EDGE_CIDRS", f"{edge_ip}/32"),
                      ("PLAINPOST_NODE_CENTRAL_API_URL", official),
                      # TM-H07: staging's gates cover revocation, as production's Nodes check it.
                      ("PLAINPOST_NODE_TENANT_ADMIN_TLS_CLIENT_CRL_FILE", "/run/plainpost-public/admin-crl.pem")):
        if e.get(key) != want:
            bad.append(f"{node}: {key} is {e.get(key)!r}, want {want!r}")

# The edge's Central aliases are exactly the official origin's host.
official_host = urlparse(official).hostname
aliases = sorted(edge_core.get("aliases", []) or [])
if aliases != [official_host]:
    bad.append(f"edge: Central aliases on core are {aliases}, want [{official_host!r}]")

# Central's hosted mail relay is a fake on the mail network, reached over STARTTLS with the run's CA (#101).
central_env = env("central")
relay = central_env.get("PLAINPOST_HOSTED_EMAIL_SMTP_ADDR", "")
relay_host, _, relay_port = relay.rpartition(":")
relay_fakes = [name for name, svc in services.items() if name.startswith("fake-")
               and relay_host in (((svc.get("networks") or {}).get("mail") or {}).get("aliases") or [])]
if len(relay_fakes) != 1 or relay_port != "587":
    bad.append(f"central: PLAINPOST_HOSTED_EMAIL_SMTP_ADDR {relay!r} is not one fake's mail alias on port 587")
if "mail" not in (services.get("central", {}).get("networks") or {}):
    bad.append("central: not on the mail network, so its hosted mail relay can't be reached")
for key, want in (("PLAINPOST_HOSTED_EMAIL_SMTP_TLS", "starttls"),
                  ("PLAINPOST_HOSTED_EMAIL_SMTP_CA_FILE", "/run/plainpost-public/public-ca.pem")):
    if central_env.get(key) != want:
        bad.append(f"central: {key} is {central_env.get(key)!r}, want {want!r}")
for key in ("PLAINPOST_HOSTED_EMAIL_PASSWORD_FILE", "PLAINPOST_HOSTED_EMAIL_KEY_FILE"):
    if not central_env.get(key, "").startswith("/run/plainpost-central/"):
        bad.append(f"central: {key} is not a file the run writes into Central's secrets")
# No mount source outside the run root or Deploy/.
def inside(path, base):
    base = base.rstrip("/")
    return path == base or path.startswith(base + "/")

for name, svc in sorted(services.items()):
    for vol in svc.get("volumes", []) or []:
        if vol.get("type") != "bind":
            continue
        src = vol.get("source", "")
        if not (inside(src, staging_root) or inside(src, deploy_root)):
            bad.append(f"{name}: mount source {src} is outside the run root and Deploy/")

for line in bad:
    print("contract FAIL: " + line, file=sys.stderr)
sys.exit(1 if bad else 0)
PY
  failed=1
fi

# Text checks read only live lines: a commented-out directive does not count.
live() { # <file>
  grep -v '^[[:space:]]*#' "$1"
}

# 7. The edge sets the client address the Nodes trust, and drops a client's cell header.
live "$staging/edge/haproxy.cfg" | grep -Eq '^[[:space:]]*http-request set-header Plainpost-Edge-Client %\[src\]' ||
  fail "edge/haproxy.cfg does not set Plainpost-Edge-Client from the peer address"
live "$staging/edge/haproxy.cfg" | grep -Eq '^[[:space:]]*http-request del-header Plainpost-Cell-Client' ||
  fail "edge/haproxy.cfg does not delete Plainpost-Cell-Client"

# 8. OpenBao init loads the hosted policies, never the OSS Node policy.
live "$staging/openbao/init.sh" | grep -Fq 'plainpost-node-hosted-policy.hcl' ||
  fail "openbao/init.sh does not load plainpost-node-hosted-policy.hcl"
live "$staging/openbao/init.sh" | grep -Fq 'plainpost-sync-control-policy.hcl' ||
  fail "openbao/init.sh does not load plainpost-sync-control-policy.hcl"
if grep -Eq 'plainpost-node-policy\.hcl' "$staging/openbao/init.sh" "$compose_file"; then
  fail "staging loads the OSS Node policy plainpost-node-policy.hcl"
fi

# The legacy Central origin is retired (user ruling 2026-10-28): nowhere in staging.
if grep -rIl 'plainpost-api\.olhapi\.com' "$staging" "$runner" >/dev/null 2>&1; then
  fail "the legacy Central origin appears in staging: $(grep -rIl 'plainpost-api\.olhapi\.com' "$staging" "$runner" | tr '\n' ' ')"
fi

# The runner's own operations calls use the production binary paths.
live "$runner" | grep -Eq "compose exec -T sync-control ${bin_sync_control} operations cell-add" ||
  fail "test-hosted-staging.sh does not run cell-add as ${bin_sync_control:-?}"
live "$runner" | grep -Eq "compose exec -T central ${bin_api} operations invite-create" ||
  fail "test-hosted-staging.sh does not run invite-create as ${bin_api:-?}"
if live "$runner" | grep -q '/opt/plainpost'; then
  fail "test-hosted-staging.sh still uses /opt/plainpost paths"
fi

# 10. The runner is strict and cleans up after itself.
grep -q 'gencrl .*admin-crl\.pem' "$runner" || fail "test-hosted-staging.sh does not mint the admin client CRL"
grep -q '"clientCRLFile"' "$runner" || fail "the descriptor does not name the admin client CRL"
grep -q '"hostedMailSink": "hosted-mail"' "$runner" || fail "the descriptor does not name Central's hosted mail sink"
grep -q 'secrets/central/hosted-email-keyring' "$runner" || fail "test-hosted-staging.sh writes no hosted email keyring"
grep -q 'secrets/central/hosted-email-password' "$runner" || fail "test-hosted-staging.sh writes no hosted email password"
grep -q 'DNS:mail-relay.staging.plainpost.test' "$runner" || fail "the mail certificate does not name the hosted mail relay"
grep -Eq '^set -euo pipefail$' "$runner" || fail "test-hosted-staging.sh lacks set -euo pipefail"
grep -Eq '^trap .*cleanup.* EXIT' "$runner" || fail "test-hosted-staging.sh has no cleanup trap on EXIT"
grep -Eq '^trap .*(INT|TERM)' "$runner" || fail "test-hosted-staging.sh has no trap for INT/TERM"

if [ "$failed" -ne 0 ]; then
  exit 1
fi
echo "hosted staging contract PASS"
