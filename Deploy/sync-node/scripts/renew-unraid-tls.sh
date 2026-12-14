#!/usr/bin/env bash
# Runs on the Unraid host from cron. Asks Tailscale for the host certificate,
# and when it differs from the one Central and the Sync Node serve, rewrites
# their four TLS leaves in place (keeping each bind-mounted file's owner, mode
# and inode). Central loads its certificate once, so it is restarted; the Sync
# Node reloads its listener certificates within about 10 seconds (API-6) and
# keeps running. A Sync Node image from before that fix needs the restart too:
# set PLAINPOST_TLS_RESTART_NODE=yes. Tailscale renews 30 days before expiry,
# so without this Central keeps serving the old certificate until Cloudflare
# and every client refuse it (expired 2026-10-13).
set -euo pipefail
# Unraid's crond runs with PATH=/bin:/sbin:/usr/bin:/usr/sbin, but the Tailscale
# plugin installs to /usr/local/sbin, so without this every cron run failed.
export PATH=/usr/local/sbin:/usr/local/bin:$PATH

host=${PLAINPOST_TLS_HOSTNAME:-olhapi-lab.tailba3458.ts.net}
public=${PLAINPOST_PUBLIC_DIR:-/mnt/cache/appdata/plainpost-public}
secrets=${PLAINPOST_SECRETS_DIR:-/mnt/cache/appdata/plainpost-secrets}
containers=(plainpost-sync-node-central-1)
if [[ ${PLAINPOST_TLS_RESTART_NODE:-no} == yes ]]; then
    containers+=(plainpost-sync-node-sync-node-1)
fi
certs=("$public/central-tls.crt" "$public/node-tls.crt")
keys=("$secrets/central-tls.key" "$secrets/node-tls.key")

say() { logger -t plainpost-tls -- "$*"; printf 'plainpost-tls: %s\n' "$*"; }
die() { say "$*"; exit 1; }

for leaf in "${certs[@]}" "${keys[@]}"; do [[ -f $leaf ]] || die "missing $leaf"; done

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
chmod 0700 "$work"

# --min-validity makes Tailscale renew now if the cached one is close to expiry.
tailscale cert --min-validity 720h --cert-file "$work/tls.crt" --key-file "$work/tls.key" "$host" >/dev/null \
    || die "tailscale cert failed for $host"

fingerprint() { openssl x509 -in "$1" -noout -fingerprint -sha256; }
pubkey() { openssl pkey -in "$1" -pubout | sha256sum; }
[[ $(pubkey "$work/tls.key") == $(openssl x509 -in "$work/tls.crt" -noout -pubkey | sha256sum) ]] \
    || die 'issued key does not match issued certificate'

current=yes
for leaf in "${certs[@]}"; do [[ $(fingerprint "$leaf") == $(fingerprint "$work/tls.crt") ]] || current=no; done
for leaf in "${keys[@]}"; do [[ $(pubkey "$leaf") == $(pubkey "$work/tls.key") ]] || current=no; done
if [[ $current == yes ]]; then
    say "certificate current ($(openssl x509 -in "$work/tls.crt" -noout -enddate))"
    exit 0
fi

stamp=$(date -u +%Y%m%dT%H%M%SZ)
for leaf in "${certs[@]}" "${keys[@]}"; do cp -p "$leaf" "$leaf.replaced-$stamp"; done
# Writing through the existing files keeps the owner/mode the runbook sets.
for leaf in "${certs[@]}"; do cat "$work/tls.crt" >"$leaf"; done
for leaf in "${keys[@]}"; do cat "$work/tls.key" >"$leaf"; done
docker restart "${containers[@]}" >/dev/null || die 'certificate installed but container restart failed'
say "installed $(openssl x509 -in "$work/tls.crt" -noout -enddate); restarted ${containers[*]}; previous leaves kept as *.replaced-$stamp"
