#!/bin/bash
set -euo pipefail

usage() {
    cat <<'EOF'
Usage:
  Scripts/benchmark-mail-search.sh --synthetic-all --output-directory DIRECTORY
      [--compare-baseline BASELINE_EXECUTABLE [--rounds N]]
  Scripts/benchmark-mail-search.sh --production-copy --output-directory DIRECTORY

Searches run in the Go core (P5-S2b): a writer core makes each dataset's core
file, the benchmark loads the dataset into it, and a reader core answers every
workload.

PLAINPOST_BENCH_SCRATCH_PATH optionally selects an isolated Release cache.
Production-copy mode requires PLAINPOST_BENCH_SOURCE_DB, a core file (an
installed app's Core/core-mail.sqlite). The source is opened read-only and
copied through SQLite online backup; searches run only against a task-specific
temporary copy removed by this script's trap.

--compare-baseline runs the pinned baseline build's PlainpostSearchBenchmark
(phase 5 plan, decision 17: .worktrees/p5-baseline/.build/release/) interleaved
with this build, N rounds per dataset (default 3), alternating which goes first,
and records the load average before each run. A workload fails when its median
warm p95 is more than 10 % AND more than 1 ms over the baseline's median; the
cold first page may be at most 5 ms over; every core run must cancel within
100 ms and use no more search bytes than the baseline, and at 10k keep its RSS
delta under 25 MB (the budget's dataset). The verdict is comparison.json and comparison.md; the exit status is 1
when a comparison fails.
EOF
}

mode=""
output_directory=""
baseline_executable=""
rounds=3
while [[ $# -gt 0 ]]; do
    case "$1" in
        --synthetic-all|--production-copy)
            if [[ -n "$mode" ]]; then
                echo "error: select exactly one benchmark mode" >&2
                exit 64
            fi
            mode="$1"
            shift
            ;;
        --output-directory)
            if [[ $# -lt 2 ]]; then
                echo "error: --output-directory requires a value" >&2
                exit 64
            fi
            output_directory="$2"
            shift 2
            ;;
        --compare-baseline)
            if [[ $# -lt 2 ]]; then
                echo "error: --compare-baseline requires a value" >&2
                exit 64
            fi
            baseline_executable="$2"
            shift 2
            ;;
        --rounds)
            if [[ $# -lt 2 || ! "$2" =~ ^[1-9][0-9]*$ ]]; then
                echo "error: --rounds requires a positive integer" >&2
                exit 64
            fi
            rounds="$2"
            shift 2
            ;;
        --help|-h)
            usage
            exit 0
            ;;
        *)
            echo "error: unknown option $1" >&2
            usage >&2
            exit 64
            ;;
    esac
done

if [[ -z "$mode" || -z "$output_directory" ]]; then
    usage >&2
    exit 64
fi
if [[ -n "$baseline_executable" ]]; then
    if [[ "$mode" != "--synthetic-all" ]]; then
        echo "error: --compare-baseline compares the synthetic datasets only" >&2
        exit 64
    fi
    if [[ ! -x "$baseline_executable" ]]; then
        echo "error: no baseline executable at $baseline_executable" >&2
        exit 64
    fi
fi

mkdir -p "$output_directory"
temporary_root="$(mktemp -d "${TMPDIR:-/tmp}/plainpost-search-benchmark.XXXXXX")"
cleanup() {
    cleanup_status=$?
    trap - EXIT
    rm -rf -- "$temporary_root"
    exit "$cleanup_status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Compile Release once; dataset runs below use this exact binary.
build_arguments=(swift build -c release)
if [[ -n "${PLAINPOST_BENCH_SCRATCH_PATH:-}" ]]; then
    build_arguments+=(--scratch-path "$PLAINPOST_BENCH_SCRATCH_PATH")
fi
"${build_arguments[@]}" --product PlainpostSearchBenchmark
benchmark_bin_directory="$("${build_arguments[@]}" --show-bin-path)"
benchmark_executable="$benchmark_bin_directory/PlainpostSearchBenchmark"
provenance_path="$temporary_root/provenance.json"
python3 - "$provenance_path" "$benchmark_bin_directory" <<'PYPROVENANCE'
import hashlib
import json
from pathlib import Path
import subprocess
import sys

def output(command):
    return subprocess.check_output(command, text=True)

entries = output(["git", "status", "--porcelain=v1", "-z"]).split("\0")
paths = []
index = 0
while index < len(entries):
    entry = entries[index]
    if len(entry) >= 4:
        paths.append(entry[3:])
        if "R" in entry[:2] or "C" in entry[:2]:
            index += 1
            if index < len(entries) and entries[index]:
                paths.append(entries[index])
    index += 1
toolchain = output(["swift", "--version"]) + output(["xcodebuild", "-version"])
cache = {"bin_directory": str(Path(sys.argv[2]).resolve()), "configuration": "Release", "toolchain": toolchain}
provenance = {"source_sha": output(["git", "rev-parse", "HEAD"]).strip(), "dirty_paths": paths,
              "toolchain": toolchain, "cache_identity": hashlib.sha256(json.dumps(cache, sort_keys=True).encode()).hexdigest(),
              "cache": cache}
Path(sys.argv[1]).write_text(json.dumps(provenance, indent=2) + "\n")
PYPROVENANCE

run_benchmark() {
    python3 - "$provenance_path" "$benchmark_executable" "$@" <<'PYRUN'
import json
import os
from pathlib import Path
import subprocess
import sys
provenance = json.loads(Path(sys.argv[1]).read_text())
command = sys.argv[2:]
environment = dict(os.environ)
environment.update({
    "PLAINPOST_BENCH_SOURCE_SHA": provenance["source_sha"],
    "PLAINPOST_BENCH_DIRTY_PATHS": json.dumps(provenance["dirty_paths"]),
    "PLAINPOST_BENCH_TOOLCHAIN": provenance["toolchain"],
    "PLAINPOST_BENCH_CACHE_IDENTITY": provenance["cache_identity"],
    "PLAINPOST_BENCH_COMMAND_ARGUMENTS": json.dumps(command),
})
status = subprocess.run(command, env=environment, shell=False).returncode
sys.exit(128 - status if status < 0 else status)
PYRUN
}

if [[ -n "$baseline_executable" ]]; then
    # Interleaved A/B (decision 17): each round runs both builds on the same dataset, alternating which goes first,
    # so a burst of load lands on both. A run's own exit status (a budget) doesn't stop the comparison.
    load_log="$output_directory/load.txt"
    : > "$load_log"
    for messages in 10000 50000 100000; do
        for round in $(seq 1 "$rounds"); do
            order=(core baseline)
            if (( round % 2 == 0 )); then order=(baseline core); fi
            for build in "${order[@]}"; do
                arguments=(
                    --messages "$messages"
                    --iterations 30
                    --warmups 3
                    --output-json "$output_directory/${build}-${messages}-${round}.json"
                    --working-directory "$temporary_root/${build}-${messages}-${round}"
                )
                if [[ "$messages" == "10000" ]]; then
                    arguments+=(--enforce-budgets)
                fi
                echo "$build $messages round $round: $(uptime)" >> "$load_log"
                if [[ "$build" == "core" ]]; then
                    run_benchmark "${arguments[@]}" || echo "core $messages round $round exited $?" >> "$load_log"
                else
                    "$baseline_executable" "${arguments[@]}" || echo "baseline $messages round $round exited $?" >> "$load_log"
                fi
                rm -rf -- "$temporary_root/${build}-${messages}-${round}"
            done
        done
    done
    python3 - "$output_directory" "$rounds" <<'PYCOMPARE'
import json
import statistics
import sys
from pathlib import Path

directory, rounds = Path(sys.argv[1]), int(sys.argv[2])
workloads = ["structured", "message_common", "message_rare", "message_phrase", "message_fielded",
             "conversation_common", "paged_message"]
report = {"rule": "fail when the median warm p95 is > 10 % and > 1 ms over the baseline's median (decision 17)",
          "datasets": {}, "failures": []}
lines = ["| dataset | measure | baseline median | core median | delta | verdict |", "|---|---|---|---|---|---|"]
for messages in (10000, 50000, 100000):
    runs = {build: [json.loads((directory / f"{build}-{messages}-{r}.json").read_text())
                    for r in range(1, rounds + 1) if (directory / f"{build}-{messages}-{r}.json").exists()]
            for build in ("baseline", "core")}
    if not runs["baseline"] or not runs["core"]:
        report["failures"].append(f"{messages}: missing runs")
        continue
    dataset = {}
    for name in workloads + ["cold_first_page"]:
        def value(run):
            return run["coldFirstPageMilliseconds"] if name == "cold_first_page" else run["warm"][name]["p95Milliseconds"]
        base = statistics.median(value(run) for run in runs["baseline"])
        core = statistics.median(value(run) for run in runs["core"])
        if name == "cold_first_page":
            failed = core > base + 5
        else:
            failed = core > base * 1.10 and core - base > 1.0
        dataset[name] = {"baselineMedianMs": round(base, 3), "coreMedianMs": round(core, 3),
                         "baselineRunsMs": [round(value(run), 3) for run in runs["baseline"]],
                         "coreRunsMs": [round(value(run), 3) for run in runs["core"]], "failed": failed}
        lines.append(f"| {messages} | {name} p95 | {base:.2f} | {core:.2f} | {core - base:+.2f} | {'FAIL' if failed else 'ok'} |")
        if failed:
            report["failures"].append(f"{messages} {name}: {core:.2f} ms against {base:.2f} ms")
    open_ms = [run.get("readerOpenMilliseconds") for run in runs["core"]]
    cancellation = [run["cancellation"]["milliseconds"] for run in runs["core"]]
    observed = all(run["cancellation"]["cancellationObserved"] for run in runs["core"])
    rss = [run["rss"]["peakDeltaBytes"] for run in runs["core"]]
    core_bytes = max(run["storage"]["searchStructureBytes"] for run in runs["core"])
    base_bytes = min(run["storage"]["searchStructureBytes"] for run in runs["baseline"])
    dataset.update({"readerOpenMs": open_ms, "cancellationMs": cancellation, "cancellationObserved": observed,
                    "rssPeakDeltaBytes": rss, "searchStructureBytes": {"core": core_bytes, "baseline": base_bytes}})
    # The RSS budget is the 10k dataset's (MailSearchBenchmarkBudget.tenThousand); larger ones report it.
    checks = [("cancellation <= 100 ms", max(cancellation) <= 100 and observed),
              ("search bytes <= baseline", core_bytes <= base_bytes)]
    if messages == 10000:
        checks.append(("RSS delta < 25 MB", max(rss) < 25 * 1024 * 1024))
    base_rss = [run["rss"]["peakDeltaBytes"] for run in runs["baseline"]]
    lines.append(f"| {messages} | RSS delta MB (median) | {statistics.median(base_rss) / 2**20:.1f} | "
                 f"{statistics.median(rss) / 2**20:.1f} | | |")
    for label, ok in checks:
        lines.append(f"| {messages} | {label} | | | | {'ok' if ok else 'FAIL'} |")
        if not ok:
            report["failures"].append(f"{messages}: {label}")
    lines.append(f"| {messages} | reader open (apart) | | {statistics.median(open_ms):.2f} | | |")
    report["datasets"][str(messages)] = dataset
(directory / "comparison.json").write_text(json.dumps(report, indent=2) + "\n")
(directory / "comparison.md").write_text("\n".join(lines) + "\n")
print("\n".join(lines))
print("FAILED: " + "; ".join(report["failures"]) if report["failures"] else "PASSED")
sys.exit(1 if report["failures"] else 0)
PYCOMPARE
elif [[ "$mode" == "--synthetic-all" ]]; then
    for messages in 10000 50000 100000; do
        arguments=(
            --messages "$messages"
            --iterations 30
            --warmups 3
            --output-json "$output_directory/${messages}.json"
            --working-directory "$temporary_root/$messages"
        )
        if [[ "$messages" == "10000" ]]; then
            arguments+=(--enforce-budgets)
        fi
        run_benchmark "${arguments[@]}"
    done
else
    if [[ -z "${PLAINPOST_BENCH_SOURCE_DB:-}" ]]; then
        echo "error: PLAINPOST_BENCH_SOURCE_DB is required for --production-copy" >&2
        exit 64
    fi
    run_benchmark \
        --messages 10000 \
        --iterations 30 \
        --warmups 3 \
        --source-db "$PLAINPOST_BENCH_SOURCE_DB" \
        --output-json "$output_directory/production-copy.json" \
        --working-directory "$temporary_root/production-copy"
fi
