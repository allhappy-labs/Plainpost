#!/usr/bin/env bash
# Pins the shape of the hosted P1 gate documents.
#   threat-model: docs/security/hosted-plainpost-sync-threat-model.md
#   beta-gates:   docs/hosted/beta-gates.md
# Usage: test-hosted-gate-docs-contract.sh [threat-model|beta-gates]
# With no argument every mode runs.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
THREAT_MODEL="$root/docs/security/hosted-plainpost-sync-threat-model.md"
EXISTING_MODEL="$root/docs/security/plainpost-account-sync-threat-model.md"
BETA_GATES="$root/docs/hosted/beta-gates.md"

fail() {
  echo "$1 contract FAIL: $2" >&2
  exit 1
}

check_threat_model() {
  local name="threat model" heading id phrase
  [ -f "$THREAT_MODEL" ] || fail "$name" "missing ${THREAT_MODEL#"$root"/}"

  # The existing model's sections, matched as heading prefixes.
  for heading in \
    "Executive summary" \
    "Scope and assumptions" \
    "System model" \
    "Assets and security objectives" \
    "Attacker model" \
    "Entry points and attack surfaces" \
    "Top abuse paths" \
    "Threat model table" \
    "Criticality calibration" \
    "Focus paths for security review" \
    "Quality check"; do
    grep -q "^## ${heading}" "$THREAT_MODEL" || fail "$name" "no '## ${heading}' section"
  done

  # A diagram of the trust boundaries.
  grep -q '^```mermaid' "$THREAT_MODEL" || fail "$name" "no trust-boundary diagram"

  # The same 13 columns as the existing model.
  grep -qF '| Threat ID | Threat source | Prerequisites | Threat action | Impact | Impacted assets | Existing controls (evidence) | Gaps | Recommended mitigations | Detection ideas | Likelihood | Impact severity | Priority |' \
    "$THREAT_MODEL" || fail "$name" "threat table header differs from the existing model"

  # Every ID is a row of the table, exactly once.
  for n in $(seq -w 1 19); do
    id="TM-H$n"
    count="$(grep -c "^| ${id} |" "$THREAT_MODEL" || true)"
    [ "$count" = 1 ] || fail "$name" "${id} is a table row ${count} times, want 1"
  done

  # Spec §7.7's three points.
  for phrase in "The operator can read mail" "no effect after turn-on" "Cross-tenant isolation"; do
    grep -qF "$phrase" "$THREAT_MODEL" || fail "$name" "missing '${phrase}'"
  done

  grep -qF "hosted-plainpost-sync-threat-model.md" "$EXISTING_MODEL" ||
    fail "$name" "the existing model does not link to the hosted model"

  echo "threat model contract PASS"
}

check_beta_gates() {
  local name="beta gates" id count row owner evidence phrase
  [ -f "$BETA_GATES" ] || fail "$name" "missing ${BETA_GATES#"$root"/}"

  grep -qF '| ID | Gate | Source | Owner | Evidence | Where kept | Signed |' "$BETA_GATES" ||
    fail "$name" "gate table header differs"

  for id in G-L1 G-L2 G-L3 G-L4 G-L5 G-K1 G-K2 G-K3 G-K4 G-P1 G-P2 G-P3 \
    G-I1 G-I2 G-I3 G-I4 G-I5 G-I6 G-I7 G-I8 G-I9 \
    G-T1 G-T2 G-T3 G-T4 G-T5 G-B1 G-B2 X-1 X-2 X-3 X-4; do
    count="$(grep -c "^| ${id} |" "$BETA_GATES" || true)"
    [ "$count" = 1 ] || fail "$name" "${id} is a table row ${count} times, want 1"
    # Columns: ID, Gate, Source, Owner, Evidence, Where kept, Signed.
    # An escaped pipe inside a cell is not a column separator.
    row="$(grep "^| ${id} |" "$BETA_GATES" | sed 's/\\|/ /g')"
    owner="$(awk -F'|' '{ gsub(/^ +| +$/, "", $5); print $5 }' <<<"$row")"
    evidence="$(awk -F'|' '{ gsub(/^ +| +$/, "", $6); print $6 }' <<<"$row")"
    [ -n "$owner" ] || fail "$name" "${id} has no Owner"
    [ -n "$evidence" ] || fail "$name" "${id} has no Evidence"
  done

  for phrase in "99.9" "60 s" "2 min" "4 weeks" "3 of 5" "100 users"; do
    grep -qF "$phrase" "$BETA_GATES" || fail "$name" "missing '${phrase}'"
  done

  echo "beta gates contract PASS"
}

mode="${1:-all}"
case "$mode" in
  threat-model) check_threat_model ;;
  beta-gates) check_beta_gates ;;
  all)
    check_threat_model
    check_beta_gates
    ;;
  *)
    echo "usage: $0 [threat-model|beta-gates]" >&2
    exit 2
    ;;
esac
