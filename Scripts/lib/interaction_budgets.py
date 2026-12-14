"""The §7.1 interaction budgets (client-runtime design; #36), read from the apps' `interaction` log lines.

The apps log each `InteractionSignposts` interval's end as `interaction <Name> ms=<ms> outcome=<outcome> ...`
(subsystem com.plainpost.performance, category interaction). This reads those lines from one or more log files and
prints each budget against the owner's number (decided on #36): the p95 of the intervals that showed their result
(`outcome=shown`), PASS or FAIL. Intervals without an owner number are reported without a verdict.

    python3 -I Scripts/lib/interaction_budgets.py --platform mac <log>... [--summary <file>]

Exit status 0 whatever the verdicts: the gates aren't wired into the release gate yet (#36's own step).
"""

from __future__ import annotations

import argparse
import math
import re
import sys
from dataclasses import dataclass

LINE = re.compile(r"\binteraction (?P<name>[A-Za-z]+) ms=(?P<ms>[0-9.]+) outcome=(?P<outcome>[a-z-]+)(?P<rest>.*)$")


@dataclass(frozen=True)
class Budget:
    name: str
    label: str
    limit_ms: float | None


# The owner's numbers (#36, 2026-11-19): Release builds, the Mac and the shared iPhone 17 Pro simulator.
BUDGETS = [
    Budget("ActionFeedback", "archive → row gone", 100.0),
    Budget("UndoFeedback", "undo → row back", 100.0),
    Budget("SearchResults", "typing → results", 150.0),
    Budget("ConversationOpen", "conversation open", 150.0),
    Budget("ScrollStep", "scroll step (p95)", 8.3),
    Budget("LoadMorePage", "load more, per page", None),
    Budget("RemoteChangePatched", "remote change → row patched", None),
]


@dataclass
class Sample:
    name: str
    ms: float
    outcome: str
    rest: str


def parse(lines) -> list[Sample]:
    samples = []
    for line in lines:
        match = LINE.search(line.rstrip("\n"))
        if match:
            samples.append(Sample(match["name"], float(match["ms"]), match["outcome"], match["rest"].strip()))
    return samples


def percentile(values: list[float], fraction: float) -> float:
    ordered = sorted(values)
    if not ordered:
        return math.nan
    return ordered[min(len(ordered) - 1, math.ceil((len(ordered) - 1) * fraction))]


def median(values: list[float]) -> float:
    ordered = sorted(values)
    if not ordered:
        return math.nan
    middle = len(ordered) // 2
    return ordered[middle] if len(ordered) % 2 else (ordered[middle - 1] + ordered[middle]) / 2


def page_numbers(samples: list[Sample]) -> list[tuple[int, float]]:
    pages = []
    for sample in samples:
        match = re.search(r"\bpage=(\d+)", sample.rest)
        if match:
            pages.append((int(match[1]), sample.ms))
    return pages


def report(samples: list[Sample], platform: str) -> list[str]:
    lines = [f"{platform}: interaction budgets (p95 of the intervals that showed their result)"]
    lines.append(f"  {'budget':<30} {'limit':>8} {'n':>4} {'median':>8} {'p95':>8} {'max':>8}  verdict")
    for budget in BUDGETS:
        shown = [s.ms for s in samples if s.name == budget.name and s.outcome == "shown"]
        other = sum(1 for s in samples if s.name == budget.name and s.outcome != "shown")
        limit = f"{budget.limit_ms:g}" if budget.limit_ms is not None else "-"
        if not shown:
            reason = "not instrumented yet (B2/B3)" if budget.name == "RemoteChangePatched" else "no samples"
            lines.append(f"  {budget.label:<30} {limit:>8} {0:>4} {'-':>8} {'-':>8} {'-':>8}  {reason}")
            continue
        p95 = percentile(shown, 0.95)
        verdict = "-" if budget.limit_ms is None else ("PASS" if p95 <= budget.limit_ms else "FAIL")
        note = f" ({other} superseded or timed out)" if other else ""
        lines.append(
            f"  {budget.label:<30} {limit:>8} {len(shown):>4} {median(shown):>8.1f} {p95:>8.1f} {max(shown):>8.1f}  {verdict}{note}"
        )
    pages = page_numbers([s for s in samples if s.name == "LoadMorePage" and s.outcome == "shown"])
    if pages:
        listed = ", ".join(f"{page}: {ms:.1f}" for page, ms in sorted(pages))
        lines.append(f"  load more by page (ms): {listed}")
    return lines


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--platform", required=True)
    parser.add_argument("--summary")
    parser.add_argument("logs", nargs="+")
    arguments = parser.parse_args(argv)
    samples: list[Sample] = []
    for path in arguments.logs:
        with open(path, errors="replace") as handle:
            samples += parse(handle)
    lines = report(samples, arguments.platform)
    print("\n".join(lines))
    if arguments.summary:
        with open(arguments.summary, "w") as handle:
            handle.write("\n".join(lines) + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
