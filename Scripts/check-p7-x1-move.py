#!/usr/bin/env python3
"""P7-x1's byte-identical body check (phase 7 plan, P7-x1 row): every file moved from
internal/node/calendar to core/calendar, and the wake code moved from internal/node/duework to
core/engine/wake, is unchanged outside its import block (and, for the wake files, the package
clause). Run from the repository root: Scripts/check-p7-x1-move.py <base-rev>."""
import re, subprocess, sys

base = sys.argv[1] if len(sys.argv) > 1 else "origin/main"
go = "Services/PlainpostGo/"

def show(rev, path):
    return subprocess.run(["git", "show", f"{rev}:{path}"], check=True, capture_output=True).stdout

def body(src: bytes, strip_package=False) -> bytes:
    text = src.decode()
    text = re.sub(r'(?ms)^import \(\n.*?^\)\n', "<imports>\n", text, count=1)
    text = re.sub(r'(?m)^import "[^"]+"\n', "<imports>\n", text, count=1)
    if strip_package:
        text = re.sub(r'(?m)^package \w+\n', "<package>\n", text, count=1)
    return text.encode()

failures, checked, identical_whole = [], 0, 0
moved = subprocess.run(["git", "ls-tree", "-r", "--name-only", base, go + "internal/node/calendar"],
                       check=True, capture_output=True, text=True).stdout.split()
for old in moved:
    new = old.replace(go + "internal/node/calendar", go + "core/calendar", 1)
    before = show(base, old)
    try:
        after = open(new, "rb").read()
    except FileNotFoundError:
        failures.append(f"missing after the move: {new}")
        continue
    checked += 1
    if before == after:
        identical_whole += 1
    elif not old.endswith(".go") or body(before) != body(after):
        failures.append(f"body differs: {old} -> {new}")
leftover = subprocess.run(["git", "ls-files", go + "internal/node/calendar"], check=True, capture_output=True, text=True).stdout.split()
failures += [f"left behind: {p}" for p in leftover]
print(f"core/calendar: {checked}/{len(moved)} files moved; {identical_whole} byte-identical whole, "
      f"{checked - identical_whole} identical outside the import block")

# The wake package: task.go and task_test.go moved whole (package clause renamed); wake.go is duework.go's
# Signal..Signal.Listen and DefaultSafety..Jitter spans byte for byte; wake_test.go is duework_test.go minus the
# Wakes test.
dw = show(base, go + "internal/node/duework/duework.go").decode()
for name in ("task.go", "task_test.go"):
    before = show(base, go + "internal/node/duework/" + name)
    after = open(go + "core/engine/wake/" + name, "rb").read()
    checked += 1
    if body(before, True) != body(after, True):
        failures.append(f"body differs: duework/{name} -> wake/{name}")
wake = open(go + "core/engine/wake/wake.go").read()
spans = [dw[dw.index("// Signal is one kind's wake"):dw.index("// Wakes are one tenant's")],
         dw[dw.index("// DefaultSafety is a woken"):]]
for span in spans:
    if span.strip() not in wake:
        failures.append("wake.go does not hold duework.go's span starting " + span.splitlines()[0])
dwt = show(base, go + "internal/node/duework/duework_test.go").decode()
wt = open(go + "core/engine/wake/wake_test.go").read()
moved_tests = dwt[dwt.index("// A released listener hears nothing more"):]
if moved_tests not in wt:
    failures.append("wake_test.go does not hold duework_test.go's Signal/Loop/Jitter tests byte for byte")
print(f"core/engine/wake: task.go, task_test.go identical outside package/imports; wake.go holds duework.go's "
      f"Signal and Loop/DefaultSafety/Jitter spans byte for byte; wake_test.go holds the moved tests byte for byte")
if failures:
    print("\n".join(failures), file=sys.stderr)
    sys.exit(1)
print("P7-x1 body check: PASS")
