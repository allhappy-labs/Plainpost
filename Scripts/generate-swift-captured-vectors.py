#!/usr/bin/env python3
"""Writes the fixtures of the `source: swift` vector families (Spec E, E-5): search-query-v1, reminder-date-v1,
smart-inbox-rules-v1, message-identity-v1, classifier-v1, draft-render-v1, send-request-v1, search-results-v1,
calendar-draft-v1 and calendar-time-v1, and node-client-v1. Their case lists
(id, doc, input) live in Scripts/contract-vectors/ (Python modules, or for node-client-v1 the JSON lists
node-client-v1-<stem>.json); their `expect` values are captured from today's Swift code.

    python3 Scripts/generate-swift-captured-vectors.py                 # rewrite the fixtures, keeping each expect
    python3 Scripts/generate-swift-captured-vectors.py --capture DIR   # take expects from a Swift capture run
    python3 Scripts/generate-swift-captured-vectors.py --check         # exit 1 if a fixture is stale or lacks an expect

A capture run: `PLAINPOST_VECTOR_CAPTURE=DIR Scripts/swift-test-isolated.sh --filter <reader class>` makes the
reader write `DIR/<family>__<file>.jsonl` instead of comparing (Sources/PlainpostTestSupport/SwiftCapturedVectors.swift).
A new case starts with `"expect": null`, so its first Swift run fails until it's captured. Read every captured expect by
hand before committing it: it's what the Go port has to match. A case Swift doesn't meet (the core's own rule) carries
its `expect` and its `pending` in its case list, and the fixture takes both from there.
"""
import argparse
import glob
import json
import os
import sys
import types

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(HERE)
sys.path.insert(0, os.path.join(HERE, "contract-vectors"))

import reminder_date  # noqa: E402
import search_query  # noqa: E402
import smart_inbox_rules  # noqa: E402
import message_identity  # noqa: E402
import classifier  # noqa: E402
import draft_render  # noqa: E402
import send_request  # noqa: E402
import search_results  # noqa: E402
import calendar_draft  # noqa: E402
import calendar_time  # noqa: E402

FAMILIES = [search_query, reminder_date, smart_inbox_rules, message_identity, classifier, draft_render, send_request, search_results, calendar_draft, calendar_time]


def json_case_lists():
    """Families whose case lists are JSON (node-client-v1, P6-v1): Scripts/contract-vectors/<family>-<stem>.json, each
    {"family", "file", "description", "source"?, "cases"}. A family's files are grouped in path order."""
    families = {}
    for path in sorted(glob.glob(os.path.join(HERE, "contract-vectors", "*.json"))):
        with open(path, encoding="utf-8") as handle:
            spec = json.load(handle)
        module = families.setdefault(spec["family"], types.SimpleNamespace(FAMILY=spec["family"], FILES=[]))
        module.FILES.append({key: spec[key] for key in ("file", "description", "source", "cases") if key in spec})
    return list(families.values())


FAMILIES += json_case_lists()


def render(document):
    return json.dumps(document, ensure_ascii=False, indent=2) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--check", action="store_true")
    parser.add_argument("--capture", metavar="DIR")
    args = parser.parse_args()

    problems = []
    for module in FAMILIES:
        family = module.FAMILY
        seen = set()
        for spec in module.FILES:
            path = os.path.join(REPO, "Protocol", family, "fixtures", spec["file"])
            existing = {}
            if os.path.exists(path):
                with open(path, encoding="utf-8") as handle:
                    existing = {case["id"]: case.get("expect") for case in json.load(handle)["cases"]}
            captured = {}
            if args.capture:
                capture = os.path.join(args.capture, f"{family}__{spec['file']}.jsonl")
                if os.path.exists(capture):
                    with open(capture, encoding="utf-8") as handle:
                        for line in handle:
                            if line.strip():
                                row = json.loads(line)
                                captured[row["id"]] = row["expect"]
            cases = []
            for case in spec["cases"]:
                if case["id"] in seen:
                    problems.append(f"{family}: duplicate case id {case['id']}")
                seen.add(case["id"])
                if "expect" in case:
                    expect = case["expect"]
                else:
                    expect = captured.get(case["id"], existing.get(case["id"]))
                if expect is None:
                    problems.append(f"{family}/{spec['file']}: [{case['id']}] has no expect yet (run a capture)")
                entry = {"id": case["id"], "doc": case["doc"], "input": case["input"], "expect": expect}
                if "pending" in case:
                    entry["pending"] = case["pending"]
                cases.append(entry)
            document = {
                "kind": f"{family}.vectors",
                "schemaVersion": 1,
                "description": spec["description"],
                "source": spec.get("source", "swift"),
                "cases": cases,
            }
            text = render(document)
            if args.check:
                current = open(path, encoding="utf-8").read() if os.path.exists(path) else None
                if current != text:
                    problems.append(f"{os.path.relpath(path, REPO)} is stale: run {os.path.relpath(__file__, REPO)}")
            else:
                os.makedirs(os.path.dirname(path), exist_ok=True)
                with open(path, "w", encoding="utf-8") as handle:
                    handle.write(text)
                print(f"{os.path.relpath(path, REPO)}: {len(cases)} cases")
    for problem in problems:
        print(problem, file=sys.stderr)
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main())
