#!/usr/bin/env python3
"""Run the full Go test suite across a four-slot longest-first worker pool.

Usage:
    SPLIT_PACKAGES="./daemon ./runner" \
    SPLIT_TESTS="^Test[A-E] ^Test[F-K] ^Test([L-Q]|R(e|o|un([A-Z]|_[A-M])))" \
        python3 scripts/run-ci-tests.py --coverage=coverage.out \
        | python3 scripts/test-summary.py "all packages (${SPLIT_PACKAGES} split)"

Every work unit — including each part of a package in SPLIT_PACKAGES — runs via
an ordinary `go test -race -p 1 -coverprofile=... -json` command; this script
never executes compiled test binaries directly or wraps them with `go tool`.
Given N-1 regexes P_1..P_{N-1} in SPLIT_TESTS, each split package runs in N
provably complete, mutually disjoint parts:
  part 1:       -run P_1
  part k (k<N): -run P_k -skip (P_1)|...|(P_{k-1})
  part N:       -skip (P_1)|...|(P_{N-1})

Every package returned by `go list ./...` and every test (including any new
test matching no explicit pattern, plus Example and Fuzz functions) runs once,
never retries, emits non-interleaved `go test -json` streams, verifies that
every unit that ran tests produced a valid atomic coverage profile, merges all
profiles into `--coverage`, and exits non-zero if any unit or profile fails.
"""

from __future__ import annotations

import argparse
import concurrent.futures
from dataclasses import dataclass
import json
import os
import re
import shlex
import subprocess
import sys
import tempfile
import threading
import time

# Relative duration hints (seconds on a 4-vCPU runner), used solely to start
# longer work units first across the four slots. Every package returned by
# `go list ./...` executes whether or not it appears in these tables.
SPLIT_PART_WEIGHTS: dict[tuple[str, int], int] = {
    ("daemon", 3): 250,
    ("runner", 3): 220,
    ("runner", 4): 215,
    ("daemon", 1): 205,
    ("daemon", 2): 195,
    ("daemon", 4): 190,
    ("runner", 1): 115,
    ("runner", 2): 95,
}

HEAVY_PACKAGE_WEIGHTS: dict[str, int] = {
    "afcli": 229,
    "attachwire/sanitize": 221,
    "provider/harness/antigravity": 159,
    "provider/harness/codex": 137,
    "provider/harness/pi": 127,
    "internal/terminalvt": 86,
    "runtime/worktree": 64,
    "sessionshim": 56,
    "ptyhost": 49,
    "runtime/confinement": 47,
    "codesurvival": 43,
    "attachclient": 40,
    "cmd/operational-payload-provenance": 31,
    "provider/harness/opencode": 30,
    "provider/harness/clijsonl": 26,
    "provider/harness/claude": 25,
    "provider/harness/muse": 22,
    "provider/acp": 18,
}

DEFAULT_SLOTS = 4
DEFAULT_BATCH_SIZE = 8
COVER_LINE_RE = re.compile(r"^.+:\d+\.\d+,\d+\.\d+ \d+ \d+$")


@dataclass(frozen=True)
class PackageInfo:
    import_path: str
    rel_path: str


@dataclass(frozen=True)
class WorkUnit:
    unit_id: int
    kind: str  # "split" or "batch"
    label: str
    weight: int
    packages: tuple[PackageInfo, ...]
    part: int = 0
    run_pattern: str = ""
    skip_pattern: str = ""


@dataclass(frozen=True)
class UnitResult:
    returncode: int
    cov_path: str
    ran_tests: bool
    elapsed: float


def run_go_list(args: list[str]) -> list[str]:
    proc = subprocess.run(
        ["go", "list", *args],
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        sys.stderr.write(proc.stderr)
        raise SystemExit(proc.returncode or 1)
    return [line for line in proc.stdout.splitlines() if line.strip()]


def module_path() -> str:
    lines = run_go_list(["-m"])
    if len(lines) != 1:
        sys.stderr.write(f"expected single module path from `go list -m`, got {len(lines)}\n")
        raise SystemExit(2)
    return lines[0].strip()


def relative_pkg_path(import_path: str, mod_path: str) -> str:
    prefix = mod_path + "/"
    if import_path == mod_path:
        return "."
    if import_path.startswith(prefix):
        return import_path[len(prefix):]
    return import_path


def parse_split_patterns(raw: str) -> list[str]:
    patterns = shlex.split(raw)
    if not patterns:
        sys.stderr.write("SPLIT_TESTS parsed to no patterns\n")
        raise SystemExit(2)
    for pat in patterns:
        if "/" in pat:
            sys.stderr.write(
                f"SPLIT_TESTS pattern must not contain '/': {pat!r}\n"
            )
            raise SystemExit(2)
        try:
            re.compile(pat)
        except re.error as err:
            sys.stderr.write(f"invalid SPLIT_TESTS regexp {pat!r}: {err}\n")
            raise SystemExit(2)
    return patterns


def build_split_part_filters(patterns: list[str]) -> list[tuple[str, str]]:
    """Build provably complete, mutually disjoint (run, skip) filters.

    Given N-1 patterns P_1..P_{N-1}, produces N parts whose union covers every
    possible test name (including names matching none or multiple patterns)
    with zero overlap.
    """
    filters: list[tuple[str, str]] = []
    for idx, pat in enumerate(patterns):
        skip_pat = "|".join(f"({p})" for p in patterns[:idx])
        filters.append((pat, skip_pat))
    all_skip = "|".join(f"({p})" for p in patterns)
    filters.append(("", all_skip))
    return filters


def discover_packages(split_patterns: list[str]) -> tuple[list[PackageInfo], list[PackageInfo]]:
    mod_path = module_path()

    all_pkgs: list[PackageInfo] = []
    by_import: dict[str, PackageInfo] = {}
    for import_path in run_go_list(["-f", "{{.ImportPath}}", "./..."]):
        info = PackageInfo(
            import_path=import_path,
            rel_path=relative_pkg_path(import_path, mod_path),
        )
        all_pkgs.append(info)
        by_import[import_path] = info

    split_pkgs: list[PackageInfo] = []
    seen_split: set[str] = set()
    for import_path in run_go_list(["-f", "{{.ImportPath}}", *split_patterns]):
        if import_path in seen_split:
            sys.stderr.write(f"duplicate package in SPLIT_PACKAGES: {import_path}\n")
            raise SystemExit(2)
        if import_path not in by_import:
            sys.stderr.write(f"SPLIT_PACKAGES entry not in `./...`: {import_path}\n")
            raise SystemExit(2)
        seen_split.add(import_path)
        split_pkgs.append(by_import[import_path])

    remaining_pkgs = [pkg for pkg in all_pkgs if pkg.import_path not in seen_split]
    if len(split_pkgs) + len(remaining_pkgs) != len(all_pkgs):
        sys.stderr.write("internal error: package partition mismatch\n")
        raise SystemExit(2)

    return split_pkgs, remaining_pkgs


def build_work_units(
    split_pkgs: list[PackageInfo],
    remaining_pkgs: list[PackageInfo],
    part_filters: list[tuple[str, str]],
    batch_size: int,
) -> list[WorkUnit]:
    split_units: list[WorkUnit] = []
    for pkg in split_pkgs:
        for part, (run_pat, skip_pat) in enumerate(part_filters, start=1):
            weight = SPLIT_PART_WEIGHTS.get((pkg.rel_path, part), 150)
            split_units.append(
                WorkUnit(
                    unit_id=0,
                    kind="split",
                    label=f"{pkg.import_path} (part {part})",
                    weight=weight,
                    packages=(pkg,),
                    part=part,
                    run_pattern=run_pat,
                    skip_pattern=skip_pat,
                )
            )

    heavy_units: list[WorkUnit] = []
    small_pkgs: list[PackageInfo] = []
    for pkg in remaining_pkgs:
        weight = HEAVY_PACKAGE_WEIGHTS.get(pkg.rel_path)
        if weight is not None:
            heavy_units.append(
                WorkUnit(
                    unit_id=0,
                    kind="batch",
                    label=pkg.import_path,
                    weight=weight,
                    packages=(pkg,),
                )
            )
        else:
            small_pkgs.append(pkg)

    long_units = sorted(split_units + heavy_units, key=lambda u: (-u.weight, u.label))

    small_pkgs.sort(key=lambda p: p.import_path)
    batch_units: list[WorkUnit] = []
    for start in range(0, len(small_pkgs), batch_size):
        chunk = tuple(small_pkgs[start : start + batch_size])
        label = (
            chunk[0].import_path
            if len(chunk) == 1
            else f"batch[{start}:{start + len(chunk)}]"
        )
        batch_units.append(
            WorkUnit(
                unit_id=0,
                kind="batch",
                label=label,
                weight=len(chunk),
                packages=chunk,
            )
        )

    ordered = long_units + batch_units
    return [
        WorkUnit(
            unit_id=idx,
            kind=unit.kind,
            label=unit.label,
            weight=unit.weight,
            packages=unit.packages,
            part=unit.part,
            run_pattern=unit.run_pattern,
            skip_pattern=unit.skip_pattern,
        )
        for idx, unit in enumerate(ordered)
    ]


def emit_failure_events(pkg_label: str, output_text: str, elapsed: float, lock: threading.Lock) -> None:
    events = [
        {"Action": "start", "Package": pkg_label},
    ]
    if output_text:
        for line in output_text.splitlines(keepends=True):
            events.append({"Action": "output", "Package": pkg_label, "Output": line})
    events.append({"Action": "fail", "Package": pkg_label, "Elapsed": round(elapsed, 3)})
    with lock:
        for event in events:
            sys.stdout.write(json.dumps(event) + "\n")
        sys.stdout.flush()


def expected_unit_packages(unit: WorkUnit) -> list[str]:
    if unit.kind == "split":
        return [unit.label]
    return [pkg.import_path for pkg in unit.packages]


def stream_unit_output(
    unit: WorkUnit,
    json_path: str,
    stderr_text: str,
    returncode: int,
    elapsed: float,
    lock: threading.Lock,
) -> tuple[bool, list[str]]:
    ran_tests = False
    saw_package_fail = False
    ended_packages: set[str] = set()
    ends_with_newline = True
    split_pkg = unit.packages[0].import_path if unit.kind == "split" else ""
    with lock:
        if os.path.isfile(json_path):
            with open(json_path, encoding="utf-8", errors="replace") as handle:
                for line in handle:
                    stripped = line.strip()
                    ev = None
                    if stripped.startswith("{"):
                        try:
                            ev = json.loads(stripped)
                        except json.JSONDecodeError:
                            ev = None
                    if isinstance(ev, dict):
                        if split_pkg and ev.get("Package") == split_pkg:
                            ev["Package"] = unit.label
                            line = json.dumps(ev) + "\n"
                        action = ev.get("Action")
                        if ev.get("Test") and action in ("run", "pass", "fail", "skip"):
                            ran_tests = True
                        if not ev.get("Test") and action in ("pass", "fail", "skip"):
                            pkg_name = ev.get("Package")
                            if isinstance(pkg_name, str) and pkg_name:
                                ended_packages.add(pkg_name)
                            if action == "fail":
                                saw_package_fail = True
                    sys.stdout.write(line)
                    ends_with_newline = line.endswith("\n")

        missing_packages = [
            pkg for pkg in expected_unit_packages(unit) if pkg not in ended_packages
        ]

        def ensure_newline() -> None:
            nonlocal ends_with_newline
            if not ends_with_newline:
                sys.stdout.write("\n")
                ends_with_newline = True

        if stderr_text:
            ensure_newline()
            for line in stderr_text.splitlines(keepends=True):
                sys.stdout.write(
                    json.dumps({"Action": "output", "Package": unit.label, "Output": line}) + "\n"
                )
        if missing_packages:
            ensure_newline()
            for pkg in missing_packages:
                if returncode == 0:
                    msg = f"package {pkg} produced no terminal go test event (pass/fail/skip)\n"
                    sys.stderr.write(msg)
                    sys.stdout.write(
                        json.dumps({"Action": "output", "Package": pkg, "Output": msg}) + "\n"
                    )
                sys.stdout.write(
                    json.dumps({"Action": "fail", "Package": pkg, "Elapsed": round(elapsed, 3)})
                    + "\n"
                )
        elif returncode != 0 and not saw_package_fail:
            ensure_newline()
            sys.stdout.write(
                json.dumps({"Action": "fail", "Package": unit.label, "Elapsed": round(elapsed, 3)}) + "\n"
            )
        sys.stdout.flush()
    return ran_tests, missing_packages


def execute_unit(
    unit: WorkUnit,
    work_dir: str,
    lock: threading.Lock,
) -> UnitResult:
    json_path = os.path.join(work_dir, f"unit-{unit.unit_id:04d}.json")
    cov_path = os.path.join(work_dir, f"cov-{unit.unit_id:04d}.out")
    started = time.monotonic()

    cmd = ["go", "test", "-race", "-p", "1"]
    if unit.kind == "split":
        if unit.run_pattern:
            cmd.extend(["-run", unit.run_pattern])
        if unit.skip_pattern:
            cmd.extend(["-skip", unit.skip_pattern])
        cmd.extend([f"-coverprofile={cov_path}", "-json", unit.packages[0].import_path])
    else:
        cmd.extend(
            [
                f"-coverprofile={cov_path}",
                "-json",
                *(pkg.import_path for pkg in unit.packages),
            ]
        )

    with open(json_path, "w", encoding="utf-8") as out_handle:
        proc = subprocess.run(
            cmd,
            stdout=out_handle,
            stderr=subprocess.PIPE,
            text=True,
            check=False,
        )
    elapsed = time.monotonic() - started
    ran_tests, missing_packages = stream_unit_output(
        unit, json_path, proc.stderr or "", proc.returncode, elapsed, lock
    )
    effective_returncode = proc.returncode
    if effective_returncode == 0 and missing_packages:
        effective_returncode = 1
    return UnitResult(
        returncode=effective_returncode,
        cov_path=cov_path,
        ran_tests=ran_tests,
        elapsed=elapsed,
    )


def describe_unit(unit: WorkUnit) -> str:
    if unit.kind == "split" or len(unit.packages) == 1:
        return unit.label
    pkg_names = ", ".join(pkg.import_path for pkg in unit.packages)
    return f"{unit.label} ({pkg_names})"


def merge_coverage(
    units: list[WorkUnit],
    unit_results: dict[int, UnitResult],
    output_path: str,
    lock: threading.Lock,
) -> int:
    header: str | None = None
    merged_files = 0
    failed = False
    tmp_path = f"{output_path}.tmp.{os.getpid()}"
    try:
        with open(tmp_path, "w", encoding="utf-8") as dest:
            for unit in units:
                res = unit_results[unit.unit_id]
                path = res.cov_path
                has_profile = os.path.isfile(path) and os.path.getsize(path) > 0
                if not has_profile:
                    if res.returncode == 0 and res.ran_tests:
                        msg = (
                            f"unit {describe_unit(unit)} ran tests but produced no coverage profile\n"
                        )
                        sys.stderr.write(msg)
                        emit_failure_events(unit.label, msg, res.elapsed, lock)
                        failed = True
                    continue

                with open(path, encoding="utf-8") as src:
                    first = src.readline()
                    if not first or not first.startswith("mode: "):
                        msg = (
                            f"unit {describe_unit(unit)} wrote invalid coverage header: {first!r}\n"
                        )
                        sys.stderr.write(msg)
                        emit_failure_events(unit.label, msg, res.elapsed, lock)
                        failed = True
                        continue
                    if header is None:
                        header = first
                        dest.write(header)
                    elif first != header:
                        msg = (
                            f"unit {describe_unit(unit)} wrote mismatched coverage mode: "
                            f"{first!r} != {header!r}\n"
                        )
                        sys.stderr.write(msg)
                        emit_failure_events(unit.label, msg, res.elapsed, lock)
                        failed = True
                        continue

                    bad_line: str | None = None
                    body_lines: list[str] = []
                    for line in src:
                        stripped = line.strip()
                        if not stripped:
                            continue
                        if not COVER_LINE_RE.match(stripped):
                            bad_line = stripped
                            break
                        body_lines.append(line)
                    if bad_line is not None:
                        msg = (
                            f"unit {describe_unit(unit)} wrote malformed coverage line: "
                            f"{bad_line!r}\n"
                        )
                        sys.stderr.write(msg)
                        emit_failure_events(unit.label, msg, res.elapsed, lock)
                        failed = True
                        continue
                    for line in body_lines:
                        dest.write(line)
                    merged_files += 1

        if failed:
            return 1
        if merged_files == 0:
            sys.stderr.write("no coverage profiles were produced\n")
            return 1
        os.replace(tmp_path, output_path)
    finally:
        if os.path.exists(tmp_path):
            os.unlink(tmp_path)
    return 0


def parse_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="Unified four-slot Go test runner.")
    parser.add_argument(
        "--coverage",
        required=True,
        help="Destination path for the merged atomic coverage profile.",
    )
    parser.add_argument(
        "--slots",
        type=int,
        default=DEFAULT_SLOTS,
        help="Number of concurrent worker slots (default: 4, capped to CPU count).",
    )
    parser.add_argument(
        "--batch-size",
        type=int,
        default=DEFAULT_BATCH_SIZE,
        help="Packages per small-package batch (default: 8).",
    )
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = parse_args(sys.argv[1:] if argv is None else argv)
    if args.slots < 1:
        sys.stderr.write("--slots must be >= 1\n")
        return 2
    if args.batch_size < 1:
        sys.stderr.write("--batch-size must be >= 1\n")
        return 2

    split_packages_raw = os.environ.get("SPLIT_PACKAGES", "").strip()
    split_tests_raw = os.environ.get("SPLIT_TESTS", "").strip()
    if not split_packages_raw:
        sys.stderr.write("SPLIT_PACKAGES must be set and non-empty\n")
        return 2
    if not split_tests_raw:
        sys.stderr.write("SPLIT_TESTS must be set and non-empty\n")
        return 2

    split_patterns = shlex.split(split_packages_raw)
    if not split_patterns:
        sys.stderr.write("SPLIT_PACKAGES parsed to no packages\n")
        return 2

    part_filters = build_split_part_filters(parse_split_patterns(split_tests_raw))
    slots = min(args.slots, max(1, os.cpu_count() or args.slots))
    split_pkgs, remaining_pkgs = discover_packages(split_patterns)
    stdout_lock = threading.Lock()

    with tempfile.TemporaryDirectory(prefix="ci-tests-") as work_dir:
        units = build_work_units(split_pkgs, remaining_pkgs, part_filters, args.batch_size)
        unit_results: dict[int, UnitResult] = {}
        with concurrent.futures.ThreadPoolExecutor(max_workers=slots) as pool:
            future_map = {
                pool.submit(execute_unit, unit, work_dir, stdout_lock): unit
                for unit in units
            }
            for fut in concurrent.futures.as_completed(future_map):
                unit = future_map[fut]
                unit_results[unit.unit_id] = fut.result()

        failed = any(res.returncode != 0 for res in unit_results.values())
        merge_rc = merge_coverage(units, unit_results, os.path.abspath(args.coverage), stdout_lock)
        if failed or merge_rc != 0:
            return 1
        return 0


if __name__ == "__main__":
    raise SystemExit(main())
