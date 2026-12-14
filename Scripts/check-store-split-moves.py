#!/usr/bin/env python3
"""P5-s gate: every member the store split moved is byte-identical.

Compares two git revisions of the SQLiteMailStore sources (default: the P5-s base and HEAD).
For each member (func, var, let, type) at indent 4 of the three split sources in BASE, the same
text must exist as a member of exactly one of the twelve files in HEAD (the three sources and
the nine new `SQLiteMailStore+*Reads/SourceFences` files). Only the access modifier on the
declaration line may differ (`private`/`fileprivate` dropped where a caller stayed in another
file). Everything outside the members (imports, top-level types, orphan comments) in the three
sources must also be unchanged, ignoring blank lines; the new files hold only moved members and
their scaffolding (imports, the extension wrapper, comments). Exit status 1 on any difference.

    Scripts/check-store-split-moves.py [--base 639e23eaa] [--head HEAD]
"""
import argparse
import collections
import re
import subprocess
import sys

DB = "Sources/PlainpostDB/"
SOURCES = ["SQLiteMailStore", "SQLiteMailStore+NodeMailMode", "SQLiteMailStore+MacNewMailNotifications"]
NEW = [f"SQLiteMailStore+{n}" for n in (
    "MessageReads", "ListReads", "LabelReads", "DraftReads", "OwnershipReads", "SyncStateReads",
    "SmartInboxReads", "TriageReads", "SourceFences")]

DECL = re.compile(r'^    (?:@\w+(?:\([^)]*\))?\s+)*((?:(?:public|private|fileprivate|internal|package|static|final|nonisolated|override|mutating|lazy|weak|unowned|class|convenience|required)\s+)*)(func|var|let|init|subscript|struct|enum|class|actor|typealias|extension|case)\b')
# What a new file may hold besides moved members: imports, the extension wrapper, its closing brace, comments.
SCAFFOLD = re.compile(r"^(import \w+|(public )?extension SQLiteMailStore \{|\}|//.*)$")
ACCESS = re.compile(r'\b(?:private|fileprivate) ')


def show(rev, name):
    r = subprocess.run(["git", "show", f"{rev}:{DB}{name}.swift"], capture_output=True, text=True)
    return r.stdout.split("\n") if r.returncode == 0 else None


def members(lines):
    """(start, sigline, end) 0-based inclusive members at indent 4."""
    starts = []
    for j, line in enumerate(lines):
        if DECL.match(line):
            s = j
            while s > 0 and (lines[s - 1].startswith("    //") or re.match(r"^    @\w+", lines[s - 1])):
                s -= 1
            starts.append((s, j))
    out = []
    for i, (s, j) in enumerate(starts):
        limit = starts[i + 1][0] if i + 1 < len(starts) else len(lines)
        e = limit
        for k in range(j + 1, limit):
            if lines[k] and (not lines[k].startswith(" ") or re.match(r"^ {0,4}#", lines[k])):
                e = k
                break
        e -= 1
        while e > j and (lines[e].strip() == "" or lines[e].startswith("    //")):
            e -= 1
        out.append((s, j, e))
    return out


def split(lines):
    """(normalized member texts, residue lines without blanks, normalized)."""
    texts, covered = [], set()
    for s, j, e in members(lines):
        block = lines[s:e + 1]
        block[j - s] = ACCESS.sub("", block[j - s], count=1)  # the declaration line only
        texts.append("\n".join(block))
        covered.update(range(s, e + 1))
    residue = [ACCESS.sub("", l) for i, l in enumerate(lines) if i not in covered and l.strip()]
    return texts, residue


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", default="639e23eaa")
    ap.add_argument("--head", default="HEAD")
    args = ap.parse_args()
    problems = []
    base_members = collections.Counter()
    base_residue = collections.Counter()
    base_home = {}
    for name in SOURCES:
        lines = show(args.base, name)
        if lines is None:
            sys.exit(f"{name}.swift is not in {args.base}")
        texts, residue = split(lines)
        base_members.update(texts)
        base_residue.update(residue)
        for t in texts:
            base_home.setdefault(t, name)
    head_members = collections.Counter()
    head_residue = collections.Counter()
    where = collections.defaultdict(list)
    for name in SOURCES + NEW:
        lines = show(args.head, name)
        if lines is None:
            problems.append(f"{name}.swift is missing in {args.head}")
            continue
        texts, residue = split(lines)
        head_members.update(texts)
        if name in SOURCES:
            head_residue.update(residue)
        else:
            for l in residue:
                if not SCAFFOLD.match(l):
                    problems.append(f"{name}: unexpected line outside the members: {l.strip()[:100]}")
        for t in texts:
            where[t].append(name)
    for t, n in (base_members - head_members).items():
        problems.append(f"member lost or changed ({n}x): {t.splitlines()[0].strip()[:100]}")
    for t, n in (head_members - base_members).items():
        problems.append(f"member added or changed ({n}x): {t.splitlines()[0].strip()[:100]}")
    for l, n in (base_residue - head_residue).items():
        problems.append(f"line outside the members lost ({n}x): {l.strip()[:100]}")
    for l, n in (head_residue - base_residue).items():
        problems.append(f"line outside the members added ({n}x): {l.strip()[:100]}")
    moved = collections.Counter()
    for t, home in base_home.items():
        if where.get(t) and where[t][0] != home:
            moved[(home, where[t][0])] += 1
    for (src, dst), n in sorted(moved.items()):
        print(f"{n:4d} members  {src}  ->  {dst}")
    print(f"{sum(moved.values())} members moved; {sum(base_members.values())} members in the three sources before, "
          f"{sum(head_members.values())} across the twelve files after")
    if problems:
        print("\nFAIL")
        for p in problems:
            print("  " + p)
        sys.exit(1)
    print("OK: every moved member is byte-identical (declaration-line access modifiers aside)")


if __name__ == "__main__":
    main()
