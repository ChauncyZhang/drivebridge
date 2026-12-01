#!/usr/bin/env python3
"""Resume an autonomy evaluation using the configured DriveBridge runtime."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys


def default_executable():
    if sys.platform == "darwin":
        packaged = Path("/Applications/DriveBridge.app/Contents/Resources/payload/bin/drivebridge")
        if packaged.is_file():
            return packaged
    found = shutil.which("drivebridge")
    return Path(found) if found else None


def absolute(path):
    return os.path.abspath(os.path.expanduser(path))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", required=True)
    parser.add_argument("--manifest", required=True)
    parser.add_argument("--resume", help="Journal path, or a directory with --audit or --file-batch")
    parser.add_argument("--executable", type=Path, default=default_executable())
    request = parser.add_mutually_exclusive_group()
    request.add_argument("--run-file", help="Select a frozen file slot from JSON")
    request.add_argument("--prepare")
    request.add_argument("--provision-file")
    request.add_argument("--prepare-file")
    request.add_argument("--submit-file", action="store_true")
    request.add_argument("--attach-task")
    request.add_argument("--verify-file", action="store_true")
    request.add_argument("--file-batch", action="store_true", help="Advance one frozen file run")
    request.add_argument("--audit", action="store_true", help="Validate saved journals without resuming work")
    request.add_argument("--preflight", action="store_true", help="Check the live runner, original budget and native mount without writing a journal")
    parser.add_argument("--audit-journal", action="append", default=[], help="Additional journal or directory")
    args = parser.parse_args()
    if args.audit_journal and not args.audit:
        parser.error("--audit-journal requires --audit")
    if args.preflight and args.resume:
        parser.error("--preflight does not take a --resume path")
    if not args.preflight and not args.resume:
        parser.error("--resume is required")
    if args.executable is None:
        parser.error("DriveBridge executable not found; provide --executable")
    command = [
        absolute(args.executable), "feishu", "--json", "--bridge-config", absolute(args.config),
        "_ai_evaluation", absolute(args.manifest),
    ]
    if args.preflight:
        command.append("--preflight")
    else:
        command.append(absolute(args.resume))
    if args.run_file:
        command.extend(["--run-file", absolute(args.run_file)])
    if args.prepare:
        command.extend(["--prepare", absolute(args.prepare)])
    if args.provision_file:
        command.extend(["--provision-file", absolute(args.provision_file)])
    if args.prepare_file:
        command.extend(["--prepare-file", absolute(args.prepare_file)])
    if args.submit_file:
        command.append("--submit-file")
    if args.attach_task:
        command.extend(["--attach-task", args.attach_task])
    if args.verify_file:
        command.append("--verify-file")
    if args.file_batch:
        command.append("--file-batch")
    if args.audit:
        command.append("--audit")
        for journal in args.audit_journal:
            command.extend(["--audit-journal", absolute(journal)])
    try:
        timeout = 25 if args.audit else 50
        result = subprocess.run(command, capture_output=True, text=True, encoding="utf-8", timeout=timeout)
    except (OSError, subprocess.TimeoutExpired) as error:
        parser.exit(1, f"DriveBridge evaluation process unavailable: {type(error).__name__}\n")
    if result.returncode != 0:
        parser.exit(1, "DriveBridge evaluation could not open the authenticated runtime or resume journal\n")
    try:
        report = json.loads(result.stdout)
        result_field = "ready" if args.preflight else "passed"
        if report.get("schema_version") != 1 or type(report.get(result_field)) is not bool:
            raise ValueError("unexpected report")
    except (AttributeError, ValueError):
        parser.exit(1, "Invalid DriveBridge evaluation report\n")
    print(json.dumps(report, ensure_ascii=False, indent=2))
    return 0 if report[result_field] else 2


if __name__ == "__main__":
    raise SystemExit(main())
