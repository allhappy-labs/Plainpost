#!/usr/bin/env bash
set -euo pipefail
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
aasa="$root_dir/Deploy/sync-node/apple-app-site-association.json"
entitlements="$root_dir/Apps/PlainpostiOS/Config/Plainpost.entitlements"
domain="$(awk -F' = ' '/^PLAINPOST_GOOGLE_REDIRECT_HOST = / {print $2}' "$root_dir/Apps/PlainpostiOS/Config/Base.xcconfig")"
redirect="$(awk -F' = ' '/^PLAINPOST_GOOGLE_REDIRECT_URI = / {print $2}' "$root_dir/Apps/PlainpostiOS/Config/Base.xcconfig")"
team="$(awk -F' = ' '/^[[:space:]]*DEVELOPMENT_TEAM = / {gsub(/;/,"",$2); print $2; exit}' "$root_dir/Apps/PlainpostiOS/Plainpost.xcodeproj/project.pbxproj")"
bundle="$(awk -F' = ' '/^[[:space:]]*PRODUCT_BUNDLE_IDENTIFIER = com\.marynavdovenko\.Plainpost\.iOS;/ {gsub(/;/,"",$2); print $2; exit}' "$root_dir/Apps/PlainpostiOS/Plainpost.xcodeproj/project.pbxproj")"
[[ -s "$aasa" && -s "$entitlements" ]] || { echo "associated-domain evidence is missing" >&2; exit 1; }
/usr/bin/python3 -c 'import json,sys; json.load(open(sys.argv[1]))' "$aasa"
grep -Fq 'applinks:$(PLAINPOST_GOOGLE_REDIRECT_HOST)' "$entitlements"
[[ "$redirect" == "https://$domain/oauth/google" ]] || { echo "callback URI and associated domain disagree" >&2; exit 1; }
[[ -n "$team" && "$team" != "TEAM_ID" && "$team" =~ ^[A-Z0-9]{10}$ ]] || { echo "project development team is missing or placeholder" >&2; exit 1; }
[[ -n "$bundle" && "$bundle" != *'$(PRODUCT_BUNDLE_IDENTIFIER)'* ]] || { echo "project bundle identity is missing or unresolved" >&2; exit 1; }
expected_app_id="$team.$bundle"
/usr/bin/python3 - "$aasa" "$expected_app_id" <<'PY'
import json
import sys

path, expected_app_id = sys.argv[1:]
with open(path, encoding="utf-8") as handle:
    actual = json.load(handle)
expected = {
    "applinks": {
        "details": [{
            "appIDs": [expected_app_id],
            "components": [{
                "/": "/oauth/google*",
                "comment": "Plainpost Google OAuth HTTPS callback",
            }],
        }],
    },
}
if actual != expected:
    raise SystemExit("AASA does not exactly match the single expected OAuth callback detail")
PY
# Passkeys (email-passkey sign-in design §3): https://plainpost.dev/.well-known/apple-app-site-association names the
# Mac and iPhone apps for webcredentials, and nothing else. The entitlements join it with the apps' sign-in (S5).
# Staging's relying party is staging.plainpost.dev (owner decision 2026-11-21), which serves its own file, the same.
for hosted_domain in plainpost.dev staging.plainpost.dev; do
  hosted_aasa="$root_dir/Deploy/hosted/apple-app-site-association.json"
  [[ "$hosted_domain" == plainpost.dev ]] || hosted_aasa="$root_dir/Deploy/hosted/apple-app-site-association.staging.json"
  [[ -s "$hosted_aasa" ]] || { echo "the $hosted_domain AASA is missing" >&2; exit 1; }
  /usr/bin/python3 - "$hosted_aasa" "$team" "$hosted_domain" <<'PY'
import json
import sys

path, team, domain = sys.argv[1:]
with open(path, encoding="utf-8") as handle:
    actual = json.load(handle)
expected = {"webcredentials": {"apps": [team + ".com.marynavdovenko.Plainpost", team + ".com.marynavdovenko.Plainpost.iOS"]}}
if actual != expected:
    raise SystemExit("the " + domain + " AASA does not exactly name the Mac and iPhone apps for webcredentials")
PY
done
# The apps' side (S5): every iPhone entitlements file names the relying party of the build
# (PLAINPOST_PASSKEY_RP_ID, plainpost.dev unless a staging build overrides it); the Mac's passkey entitlements
# are the app's own plus that associated domain, used once the Mac App ID has Associated Domains and its
# provisioning profile carries them (owner step; until then the Mac signs with PlainpostApp.entitlements).
rp_id="$(awk -F' = ' '/^PLAINPOST_PASSKEY_RP_ID = / {print $2}' "$root_dir/Config/PlainpostCentral.xcconfig")"
[[ "$rp_id" == plainpost.dev ]] || { echo "PLAINPOST_PASSKEY_RP_ID is not plainpost.dev" >&2; exit 1; }
for ios_entitlements in "$root_dir"/Apps/PlainpostiOS/Config/*.entitlements; do
  grep -Fq '<string>webcredentials:$(PLAINPOST_PASSKEY_RP_ID)</string>' "$ios_entitlements" || { echo "$(basename "$ios_entitlements") lacks webcredentials" >&2; exit 1; }
done
mac_entitlements="$root_dir/Support/PlainpostApp/PlainpostApp.entitlements"
mac_passkeys="$root_dir/Support/PlainpostApp/PlainpostAppPasskeys.entitlements"
/usr/bin/python3 - "$mac_entitlements" "$mac_passkeys" <<'PY'
import plistlib
import sys

with open(sys.argv[1], "rb") as handle:
    app = plistlib.load(handle)
with open(sys.argv[2], "rb") as handle:
    passkeys = plistlib.load(handle)
if passkeys != {**app, "com.apple.developer.associated-domains": ["webcredentials:$(PLAINPOST_PASSKEY_RP_ID)"]}:
    raise SystemExit("the Mac's passkey entitlements are not its own plus webcredentials:$(PLAINPOST_PASSKEY_RP_ID)")
PY
for info in "$root_dir/Support/PlainpostApp/Info.plist" "$root_dir/Apps/PlainpostiOS/Config/Info.plist"; do
  grep -Fq '<string>$(PLAINPOST_PASSKEY_RP_ID)</string>' "$info" || { echo "$info lacks PlainpostPasskeyRelyingPartyID" >&2; exit 1; }
done
echo "local associated-domain contract is valid for $domain ($expected_app_id); live Apple HTTPS deployment remains unverified"
