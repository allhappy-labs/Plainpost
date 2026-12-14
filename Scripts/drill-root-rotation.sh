#!/usr/bin/env bash
# Rotation drill for the offline root set (#40): runs the whole procedure in
# docs/security/offline-root-rotation.md end to end against throwaway keys,
# with OpenSSL standing in for the offline hardware (it signs the transcript
# and emits DER, as a PIV token or HSM does). Nothing here touches a real root
# or a real deployment; everything lives in a temporary directory that is
# removed on exit.
#
# Usage: Scripts/drill-root-rotation.sh   (needs go and openssl)
set -euo pipefail

repo="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/plainpost-root-drill.XXXXXX")"
trap 'rm -rf "$work"' EXIT
chmod 700 "$work"

command -v openssl >/dev/null || { echo "openssl is required" >&2; exit 2; }
(cd "$repo/Services/PlainpostGo" && go build -o "$work/ceremony" ./cmd/plainpost-root-ceremony)
ceremony="$work/ceremony"

step() { printf '\n== %s\n' "$*"; }
pass() { "$ceremony" "$@" || { echo "DRILL FAIL: expected success: $*" >&2; exit 1; }; }
refuse() {
  if "$ceremony" "$@" >"$work/refused.out" 2>&1; then
    echo "DRILL FAIL: expected a refusal: $*" >&2; cat "$work/refused.out" >&2; exit 1
  fi
  echo "refused as expected: $(head -n1 "$work/refused.out")"
}
new_root() { # name: a throwaway P-256 key; only the PEM public key leaves "the hardware"
  openssl ecparam -name prime256v1 -genkey -noout -out "$work/$1.key" 2>/dev/null
  openssl ec -in "$work/$1.key" -pubout -out "$work/$1.pub.pem" 2>/dev/null
  chmod 600 "$work/$1.key"
}
hardware_sign() { # key draft-dir out: sign the exact transcript bytes (ECDSA P-256, SHA-256, DER)
  openssl dgst -sha256 -sign "$work/$1.key" -out "$3" "$2/manifest-transcript.bin"
}
draft() { # name root-id version not-before expires-at
  pass draft --root-key-id "$2" --version "$3" --not-before "$4" --expires-at "$5" --leaf-suffix "drill-$1" --out-dir "$work/$1"
}
sign_and_attach() { # name key root-set
  hardware_sign "$2" "$work/$1" "$work/$1.sig.der"
  pass attach --draft "$work/$1/manifest-draft.json" --signature "$work/$1.sig.der" --root-set "$3" >"$work/$1.json"
}

now=2026-12-01T12:00:00Z
later=2027-10-01T12:00:00Z

step "0. Create throwaway primary and backup roots; every verifier pins {primary, backup}"
new_root primary
new_root backup
pass public-key --in "$work/backup.pub.pem"
pass root-set --root drill-root-primary="$work/primary.pub.pem" --root drill-root-backup="$work/backup.pub.pem" >"$work/set-old.json"

step "1. Routine: the primary signs manifest v1; Central and the Node verify it"
draft v1 drill-root-primary 1 2026-11-01T00:00:00Z 2027-11-01T00:00:00Z
sign_and_attach v1 primary "$work/set-old.json"
pass response --current "$work/v1.json" >"$work/response-1.json"
pass verify --root-set "$work/set-old.json" --response "$work/response-1.json" --now "$now" --pagination-ring "$work/v1/account-pagination-keys.json"

step "2. Promote the backup: it signs v2; the old pin accepts it beside the primary's overlap"
draft v2 drill-root-backup 2 2027-09-01T00:00:00Z 2028-09-01T00:00:00Z
sign_and_attach v2 backup "$work/set-old.json"
pass response --current "$work/v2.json" --overlap "$work/v1.json" >"$work/response-2.json"
pass verify --root-set "$work/set-old.json" --response "$work/response-2.json" --now "$later" --pagination-ring "$work/v2/account-pagination-keys.json"

step "3. Retire the primary: create a successor backup; the new pin is {backup, successor}"
new_root successor
pass root-set --root drill-root-backup="$work/backup.pub.pem" --root drill-root-successor="$work/successor.pub.pem" >"$work/set-new.json"
echo "a response still carrying the primary's overlap is refused (unmount it first):"
refuse verify --root-set "$work/set-new.json" --response "$work/response-2.json" --now "$later"
pass response --current "$work/v2.json" >"$work/response-3.json"
pass verify --root-set "$work/set-new.json" --response "$work/response-3.json" --now "$later" --pagination-ring "$work/v2/account-pagination-keys.json"
draft v3 drill-root-successor 3 2027-10-01T00:00:00Z 2028-10-01T00:00:00Z
sign_and_attach v3 successor "$work/set-new.json"
pass response --current "$work/v3.json" --overlap "$work/v2.json" >"$work/response-4.json"
pass verify --root-set "$work/set-new.json" --response "$work/response-4.json" --now "$later"

step "4. Compromise: the old primary signs a rogue v9"
draft rogue drill-root-primary 9 2027-09-01T00:00:00Z 2028-09-01T00:00:00Z
sign_and_attach rogue primary "$work/set-old.json"
pass response --current "$work/rogue.json" >"$work/response-rogue.json"
echo "the new pin refuses it:"
refuse verify --root-set "$work/set-new.json" --response "$work/response-rogue.json" --now "$later"
echo "the old pin would accept it, so the old pin is withdrawn (config now, apps by release):"
pass verify --root-set "$work/set-old.json" --response "$work/response-rogue.json" --now "$later"

step "5. Ceremony guards"
hardware_sign primary "$work/v2" "$work/crossed.der"
echo "a signature by the wrong root:"
refuse attach --draft "$work/v2/manifest-draft.json" --signature "$work/crossed.der" --root-set "$work/set-old.json"
echo "a draft naming an unpinned root:"
refuse attach --draft "$work/v3/manifest-draft.json" --signature "$work/v3.sig.der" --root-set "$work/set-old.json"
echo "the checked-in production set fails strict parsing while its backup is a placeholder:"
refuse verify --root-set "$repo/Protocol/account-v1/fixtures/production-root-set.json" --response "$work/response-1.json" --now "$now"

printf '\nDRILL PASS: promote, retire, successor and compromise steps behaved as designed\n'
