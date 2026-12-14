#!/usr/bin/env bash
# The Settings form-kit ratchet (docs/design/form-kit.md, "Rules").
#
#   Scripts/check-settings-form-kit.sh [--list] [--lower]
#       --list   print every counted line (path:line:text) before the verdict
#       --lower  write the current counts to the baseline where they are below it (never raises one)
#
# Settings pages, sheets and panels are built from the form kit (Sources/PlainpostUI/Design/Form/): no bare
# `Button(`, `TextField(`, `SecureField(`, `TextEditor(`, `Toggle(`, `Picker(` or `Stepper(`, and no
# `.buttonStyle(.bordered | .borderless | .link)`. This counts those lines per Settings view file and fails when a
# file's count grows past its line in Scripts/check-settings-form-kit.baseline ("<count> <path>"; a file not listed
# may have none). A change that migrates a page lowers its line in the same commit (--lower).
#
# Not counted: comment lines; the buttons of a system dialog or menu (inside `.alert(`, `.confirmationDialog(`,
# `.contextMenu`, `.swipeActions`, `Menu {` / `Menu(` and the kit's `FormMoreMenu(`, up to the closing brace at the opener's indent); and a line marked `form-kit-lint: allow (<why>)` on itself
# or on the line before (a page's own chrome, such as a subpage's back arrow).
#
# Counted files: Sources/PlainpostUI/Settings/*.swift, the Settings views and sheets outside it (the list below).
set -euo pipefail

repo="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo"
baseline_file="Scripts/check-settings-form-kit.baseline"

list=0 lower=0
for argument in "$@"; do
  case "$argument" in
    --list) list=1 ;;
    --lower) lower=1 ;;
    -h|--help) awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"; exit 0 ;;
    *) echo "unknown option: $argument (see --help)" >&2; exit 2 ;;
  esac
done

files=()
while IFS= read -r file; do files+=("$file"); done < <(
  {
    git ls-files --cached --others --exclude-standard -- 'Sources/PlainpostUI/Settings/*.swift'
    for file in \
      Sources/PlainpostUI/PlainpostSettingsViews.swift \
      Sources/PlainpostUI/PlainpostSystemSettingsStyle.swift \
      Sources/PlainpostUI/AccountScopedManagementPanel.swift \
      Sources/PlainpostUI/CalendarSettingsView.swift \
      Sources/PlainpostUI/SyncNodeSettingsPage.swift \
      Sources/PlainpostUI/SyncNodeSettingsView.swift \
      Sources/PlainpostUI/Signatures/SignaturesSettingsPage.swift \
      Sources/PlainpostUI/Signatures/SignatureEditorView.swift \
      Sources/PlainpostUI/Snippets/SnippetsSettingsPage.swift \
      Sources/PlainpostUI/Snippets/SnippetEditorView.swift \
      Sources/PlainpostUI/Splits/SplitLibrarySheet.swift \
      Sources/PlainpostUI/Splits/SplitFilterEditor.swift \
      Sources/PlainpostUI/Mobile/MobileSettingsScreens.swift; do
      [ -f "$file" ] && echo "$file"
    done
  } | grep -v '/Design/Form/' | sort -u
)

# One line per counted occurrence: path:line:text.
matches="$(awk '
  function indent(line) { match(line, /^[ \t]*/); return RLENGTH }
  FNR == 1 { inblock = 0; previous = "" }
  {
    line = $0
    trimmed = line; sub(/^[ \t]+/, "", trimmed)
    if (inblock) {
      if (indent(line) > base || (indent(line) == base && substr(trimmed, 1, 1) ~ /[})]/)) {
        if (indent(line) == base && trimmed == "}") inblock = 0
        previous = line; next
      }
      inblock = 0
    }
    if (line ~ /(\.alert\(|(\.|return )confirmationDialog\(|\.contextMenu|\.swipeActions|(^|[^A-Za-z0-9_])(Form(More)?)?Menu( \{|\())/) {
      inblock = 1; base = indent(line)
      previous = line; next
    }
    if (substr(trimmed, 1, 2) == "//" || line ~ /form-kit-lint: allow/ || previous ~ /form-kit-lint: allow/) {
      previous = line; next
    }
    if (line ~ /(^|[^A-Za-z0-9_.])(Button|TextField|SecureField|TextEditor|Toggle|Picker|Stepper)\(/ ||
        line ~ /\.buttonStyle\(\.(bordered|borderless|link)\)/) {
      printf "%s:%d:%s\n", FILENAME, FNR, trimmed
    }
    previous = line
  }
' "${files[@]}")"

counts="$( [ -z "$matches" ] || printf '%s\n' "$matches" | cut -d: -f1 | sort | uniq -c | awk '{ print $1, $2 }')"

baseline_of() { awk -v path="$1" '$0 !~ /^[[:space:]]*(#|$)/ && $2 == path { print $1; found = 1 } END { if (!found) print 0 }' "$baseline_file"; }

[ "$list" = 1 ] && [ -n "$matches" ] && printf '%s\n' "$matches"

failed=0 below=0 total=0
while read -r count path; do
  [ -z "${path:-}" ] && continue
  total=$((total + count))
  allowed="$(baseline_of "$path")"
  if [ "$count" -gt "$allowed" ]; then
    echo "FAIL: $path has $count bare controls, baseline $allowed (+$((count - allowed)))."
    failed=1
  elif [ "$count" -lt "$allowed" ]; then
    below=1
  fi
done <<<"$counts"
# A listed file now at zero, or gone, is below its baseline too.
while read -r allowed path; do
  [ -z "${path:-}" ] && continue
  printf '%s\n' "$counts" | awk -v path="$path" '$2 == path { found = 1 } END { exit !found }' || below=1
done < <(grep -vE '^[[:space:]]*(#|$)' "$baseline_file")

if [ "$failed" = 1 ]; then
  echo "Build Settings rows from the form kit (docs/design/form-kit.md): FormButton, FormTextField, FormToggle,"
  echo "FormPicker, FormStepper, FormActionRow, FormLink. Run with --list to see every counted line."
  exit 1
fi
if [ "$below" = 1 ]; then
  if [ "$lower" = 1 ]; then
    comments="$(grep -E '^[[:space:]]*#' "$baseline_file" || true)"
    {
      [ -z "$comments" ] || printf '%s\n' "$comments"
      [ -z "$counts" ] || printf '%s\n' "$counts"
    } >"$baseline_file"
    echo "PASS: $total bare controls in Settings views; baseline lowered."
  else
    echo "PASS: $total bare controls in Settings views, below the baseline in places:" \
      "lower it in this commit (Scripts/check-settings-form-kit.sh --lower)."
  fi
  exit 0
fi
echo "PASS: $total bare controls in Settings views (at the baseline)."
