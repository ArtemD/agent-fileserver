"""Require successful main checks on the release commit, without publishing anything."""
import argparse
import json
import re
import subprocess
import sys


REQUIRED = {
    "test.yml": {"workflows", "commits", "unit (1.26.x)", "unit (1.27.x)", "ui", "integration"},
    "security.yml": {"govulncheck", "codeql (go, manual)", "codeql (python, none)", "codeql (actions, none)"},
}


def api(path):
    return json.loads(subprocess.check_output(["gh", "api", path], timeout=30))


def complete_page(data, key):
    rows = data[key]
    if not rows or len(rows) != data["total_count"]:
        raise ValueError(f"missing or incomplete {key}")
    return rows


def green(item, sha):
    return item["head_sha"] == sha and item["status"] == "completed" and item["conclusion"] == "success"


def check(repo, sha, workflow, get=api, report=print):
    base = f"repos/{repo}/actions"
    path = f"{base}/workflows/{workflow}/runs?branch=main&head_sha={sha}&per_page=100"
    runs = complete_page(get(path), "workflow_runs")
    trusted = [r for r in runs if r["event"] in ("push", "schedule", "workflow_dispatch")
               and r["head_branch"] == "main" and r["head_sha"] == sha
               and r["path"] == ".github/workflows/" + workflow
               and r["head_repository"]["full_name"] == repo]
    pushes = [r for r in trusted if r["event"] == "push"]
    if not pushes:
        raise ValueError(f"{workflow}: no main push for {sha}")
    # Never fall back to a green push after a later scheduled scan fails.
    latest = max(trusted, key=lambda r: r["run_number"])
    push = max(pushes, key=lambda r: r["run_number"])
    for run in [push] if latest == push else [push, latest]:
        run_id = run["id"]
        if not green(run, sha):
            raise ValueError(f"{workflow} run {run_id} has not passed")
        jobs = complete_page(get(f"{base}/runs/{run_id}/jobs?filter=latest&per_page=100"), "jobs")
        names = {job["name"] for job in jobs}
        if len(names) != len(jobs) or not REQUIRED[workflow] <= names or not all(green(j, sha) for j in jobs):
            raise ValueError(f"{workflow} run {run_id}: missing, duplicate or unsuccessful jobs")
        report(f"PASS: {workflow} run {run_id} on {sha}")


def self_test():
    repo, sha = "example/project", "a" * 40
    for workflow, required in REQUIRED.items():
        ok = dict(head_sha=sha, status="completed", conclusion="success")
        push = dict(ok, id=1, run_number=1, event="push", head_branch="main",
                    path=".github/workflows/" + workflow, head_repository={"full_name": repo})
        scan = dict(push, id=2, run_number=2, event="schedule")
        jobs = [dict(ok, name=name) for name in sorted(required)]

        def exercise(runs, results, expected=False, extra=0):
            def fake(path):
                if "/workflows/" in path:
                    return dict(total_count=len(runs) + extra, workflow_runs=runs)
                return dict(total_count=len(results), jobs=results)
            try:
                check(repo, sha, workflow, fake, lambda _: None)
            except ValueError:
                if expected:
                    raise
            else:
                if not expected:
                    raise AssertionError(f"{workflow}: accepted invalid checks")

        exercise([push], jobs, True)
        exercise([scan, push], jobs, True)
        exercise([], jobs)
        exercise([scan], jobs)
        exercise([push], jobs, extra=1)
        exercise([push], [])
        exercise([push], jobs[:-1])
        exercise([push], jobs + jobs[:1])
        for change in (dict(head_branch="other"), dict(event="pull_request"), dict(path="other"),
                       dict(head_repository={"full_name": "other/project"})):
            exercise([dict(push, **change)], jobs)
        for change in (dict(head_sha="b" * 40), dict(status="in_progress"),
                       dict(conclusion="failure"), dict(conclusion="skipped"), dict(conclusion="cancelled")):
            exercise([dict(push, **change)], jobs)
            exercise([push], [dict(jobs[0], **change), *jobs[1:]])
        exercise([push, dict(scan, event="workflow_dispatch", status="queued", conclusion=None)], jobs)
        exercise([push, dict(scan, conclusion="failure")], jobs)
        exercise([scan, dict(push, conclusion="failure")], jobs)
    print("PASS: release check self-test")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--self-test", action="store_true")
    parser.add_argument("--repo")
    parser.add_argument("--sha")
    args = parser.parse_args()
    if args.self_test:
        self_test()
        return
    if not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", args.repo or "") or not re.fullmatch(
            "[0-9a-f]{40}", args.sha or ""):
        parser.error("supply --repo owner/repo and --sha with the full commit SHA")
    for workflow in REQUIRED:
        check(args.repo, args.sha, workflow)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, TypeError, subprocess.SubprocessError, OSError) as exc:
        sys.exit(f"Release refused: {exc}. Check main Tests and Security for this commit and retry.")
