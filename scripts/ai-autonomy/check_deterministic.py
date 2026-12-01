#!/usr/bin/env python3
"""Audit recorded, uncached Go test execution against a frozen autonomy manifest."""

import argparse
import hashlib
import json
from collections import Counter
from pathlib import Path


PACKAGE_PREFIX = "github.com/rclone/rclone/internal/bridge/"
INTEGRATION = "integration.TestAutonomyDeterministicEvaluation"


def load_manifest(path):
    raw = path.read_bytes()
    digest = hashlib.sha256(raw).hexdigest()
    if path.with_suffix(".sha256").read_text(encoding="ascii").strip() != digest:
        raise ValueError("manifest digest does not match the frozen hash")
    manifest = json.loads(raw)
    if manifest["schema_version"] != 1 or len(manifest["cases"]) != 160:
        raise ValueError("expected the 160-case schema 1 manifest")
    return manifest, digest


def required_tests(manifest):
    case_runs = set()
    scenario_paths = set()
    scenarios = set()
    for case in manifest["cases"]:
        stem = f"{INTEGRATION}/{case['bucket'].replace('_', '-')}/{case['case_id']}"
        repetitions = case["repetitions"]
        if repetitions == 1:
            case_runs.add(stem)
        elif repetitions == 3:
            case_runs.update(f"{stem}/run-{attempt}" for attempt in range(1, 4))
        else:
            raise ValueError("case has an unsupported repetition count")
        for check in case["scenario_checks"]:
            scenario_paths.add(check["test_path"])
            scenarios.add((check["scenario_id"], check["polarity"]))
    expected_scenarios = {
        (f"S{number:02}", polarity)
        for number in range(1, 45)
        for polarity in ("positive", "guard")
    }
    if scenarios != expected_scenarios or len(case_runs) != 176:
        raise ValueError("scenario polarities or independent run count differ from the frozen plan")
    return case_runs, scenario_paths


def audit(manifest, logs):
    case_runs, scenario_paths = required_tests(manifest)
    required = case_runs | scenario_paths | {INTEGRATION, "integration.TestAutonomyEvaluationManifest"}
    packages = {test.split(".")[0] for test in required}
    executed = Counter()
    passed = Counter()
    package_passed = Counter()
    failed = set()
    log_hashes = []
    for path in logs:
        digest = hashlib.sha256()
        with path.open("rb") as stream:
            for line in stream:
                digest.update(line)
                event = json.loads(line)
                package = event.get("Package", "").removeprefix(PACKAGE_PREFIX)
                if package not in packages:
                    continue
                action = event.get("Action")
                test = event.get("Test")
                if not test:
                    if action == "pass":
                        package_passed[package] += 1
                    if action in ("fail", "build-fail", "skip"):
                        failed.add(package)
                    continue
                full_name = f"{package}.{test}"
                if action == "fail" or action == "skip" and full_name in required:
                    failed.add(full_name)
                if action == "run":
                    executed[full_name] += 1
                if action == "pass":
                    passed[full_name] += 1
        log_hashes.append({"name": path.name, "sha256": digest.hexdigest()})
    missing = sorted(test for test in required if executed[test] != 1 or passed[test] != 1)
    missing_packages = sorted(package for package in packages if package_passed[package] != 1)
    return {
        "scope": "controlled deterministic tests",
        "case_runs": len(case_runs),
        "scenario_test_paths": len(scenario_paths),
        "verified_case_runs": sum(name not in missing for name in case_runs),
        "missing_or_duplicate_tests": missing,
        "missing_or_duplicate_packages": missing_packages,
        "failed_tests_or_packages": sorted(failed),
        "log_sha256": log_hashes,
        "passed": not (missing or missing_packages or failed),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--go-log", type=Path, action="append", required=True)
    args = parser.parse_args()
    try:
        manifest, digest = load_manifest(args.manifest)
        report = audit(manifest, args.go_log)
    except (KeyError, OSError, TypeError, ValueError) as error:
        parser.exit(1, f"Deterministic evidence error: {error}\n")
    print(json.dumps({"manifest_sha256": digest, **report}, indent=2))
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
