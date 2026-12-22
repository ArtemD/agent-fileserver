"""Trusted maintainer commands for reviewed pull requests. Never run with write access in CI."""

import argparse
import json
from pathlib import Path
import re
import subprocess
import sys

import check_release as ci

REPO = "ArtemD/agent-fileserver"
OWNER = REPO.split("/")[0]
BASE = f"repos/{REPO}"
CONTEXT = "agent-review"
ACTIONS = 15368
JOBS = set.union(*ci.REQUIRED.values())
SENSITIVE = (".claude/", ".github/", ".githooks/", "scripts/", "deploy/", "ui/", "skills/", "compose.",
             "docker-compose", "Dockerfile", "Makefile", "AGENTS.md", "CLAUDE.md", "SECURITY.md", "go.mod", "go.sum",
             ".env.example")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def is_sensitive(path):
    # Every root Go file is product code or its tests; no list of names to keep up.
    return path.startswith(SENSITIVE) or ("/" not in path and path.endswith(".go"))


def policy():
    checks = [{"context": name, "integration_id": ACTIONS} for name in sorted(JOBS)]
    checks.append({"context": CONTEXT})
    return {
        "name": "Reviewed delivery", "target": "branch", "enforcement": "active",
        "bypass_actors": [], "conditions": {"ref_name": {"include": ["refs/heads/main"], "exclude": []}},
        "rules": [
            {"type": "pull_request", "parameters": {
                "required_approving_review_count": 0, "allowed_merge_methods": ["merge"],
                "dismiss_stale_reviews_on_push": True, "require_code_owner_review": False,
                "require_last_push_approval": False, "required_review_thread_resolution": True}},
            {"type": "required_status_checks", "parameters": {
                "strict_required_status_checks_policy": True, "required_status_checks": checks}},
        ],
    }


def check_policy(get):
    rules = get(f"{BASE}/rules/branches/main")
    kinds = {r["type"] for r in rules}
    require({"deletion", "non_fast_forward"} <= kinds, "missing existing main protections")
    ids = {r["ruleset_id"] for r in rules if r["type"] in ("pull_request", "required_status_checks")}
    require(len(ids) == 1, "expected one reviewed delivery ruleset")
    delivery = get(f"{BASE}/rulesets/{ids.pop()}")
    require(delivery["enforcement"] == "active" and delivery.get("bypass_actors") == [],
            "cannot verify active delivery rules without bypasses")
    for expected in policy()["rules"]:
        matches = [r for r in rules if r["type"] == expected["type"]]
        require(len(matches) == 1, f"expected one effective {expected['type']} rule")
        params = matches[0]["parameters"]
        for key, value in expected["parameters"].items():
            if key == "required_status_checks":
                actual = {c["context"]: c.get("integration_id") for c in params[key]}
                require(all(actual.get(job) == ACTIONS for job in JOBS) and CONTEXT in actual,
                        "missing or unpinned required checks")
            else:
                require(params.get(key) == value, f"unexpected {key} in main rules")
    print("PASS: main requires current, reviewed PRs and pinned CI jobs")


def change(get, number, sha, approved):
    path = f"{BASE}/pulls/{number}"
    pr = get(path)
    require(pr["state"] == "open" and not pr["draft"] and pr["base"]["ref"] == "main",
            "expected an open, non-draft PR to main")
    require(pr["head"]["repo"]["full_name"] == REPO and pr["head"]["sha"] == sha,
            "fork or changed head; review the exact same-repository revision")
    base = get(f"{BASE}/git/ref/heads/main")["object"]["sha"]
    require(pr["base"]["sha"] == base and get(f"{BASE}/compare/{base}...{sha}")["status"] == "ahead",
            "update the branch from main and review its new head")
    files = get(f"{path}/files?per_page=100")
    require(len(files) == pr["changed_files"] > 0, "incomplete file list; split the PR")
    sensitive = any(is_sensitive(f.get(field, "")) for f in files
                    for field in ("filename", "previous_filename"))
    require(approved or not sensitive, "sensitive paths need explicit owner approval")
    return pr["head"]["ref"]


def check_runs(get, branch, sha):
    for workflow, required in ci.REQUIRED.items():
        path = f"{BASE}/actions/workflows/{workflow}/runs?event=pull_request&head_sha={sha}&per_page=100"
        runs = ci.complete_page(get(path), "workflow_runs")
        matches = [r for r in runs if r["event"] == "pull_request" and r["head_branch"] == branch
                   and r["head_repository"]["full_name"] == REPO and r["head_sha"] == sha
                   and r["path"] == ".github/workflows/" + workflow]
        require(matches, f"no matching {workflow} run")
        run = max(matches, key=lambda r: r["run_number"])
        require(ci.green(run, sha), f"{workflow} has not passed")
        jobs = ci.complete_page(get(f"{BASE}/actions/runs/{run['id']}/jobs?filter=latest&per_page=100"), "jobs")
        names = {j["name"] for j in jobs}
        require(len(names) == len(jobs) and required <= names and all(ci.green(j, sha) for j in jobs),
                f"{workflow}: incomplete or unsuccessful jobs")
        print(f"PASS: {workflow} run {run['id']} on {sha}")


def write(path, data, method="POST"):
    return json.loads(subprocess.check_output(["gh", "api", "-X", method, path, "--input", "-"],
                                              input=json.dumps(data).encode(), timeout=45))


def land(number, sha, approved, apply, get=ci.api, send=write):
    require(number > 0, "expected a positive PR number")
    require(re.fullmatch("[0-9a-f]{40}", sha), "use the full reviewed commit SHA")
    require(get("user")["login"] == OWNER, "only the maintainer can record the review")
    check_policy(get)
    branch = change(get, number, sha, approved)
    check_runs(get, branch, sha)
    if not apply:
        print("Preview: would record the independent review and merge this SHA")
        return
    risk = "owner-approved" if approved else "routine"
    body = f"Independent review: Opus. Verdict: pass. Scope: {risk}. Reviewed commit: {sha}."
    note = send(f"{BASE}/issues/{number}/comments", {"body": body})
    require(note["user"]["login"] == OWNER and note["body"] == body, "unexpected review record")
    status = send(f"{BASE}/statuses/{sha}", {"context": CONTEXT, "state": "success",
                  "description": f"Independent review passed ({risk})", "target_url": note["html_url"]})
    require(status["creator"]["login"] == OWNER and status["state"] == "success" and
            status["target_url"] == note["html_url"], "unexpected review status")
    # GitHub enforces branch rules at merge time. Never use an admin override.
    require(change(get, number, sha, approved) == branch, "branch changed")
    result = send(f"{BASE}/pulls/{number}/merge", {"sha": sha, "merge_method": "merge"}, "PUT")
    require(result["merged"], "not merged; inspect the PR and required checks")
    print(f"Merged {result['sha']}; verify main Tests and Security on this commit")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="action", required=True)
    sub.add_parser("rules", help="print the desired additional main ruleset, without applying it")
    sub.add_parser("check", help="check effective GitHub rules")
    start = sub.add_parser("open", help="open a PR from a pushed topic branch")
    start.add_argument("--title", required=True)
    start.add_argument("--body-file", required=True, type=Path)
    merge = sub.add_parser("land", help="check a reviewed PR; default is read-only")
    merge.add_argument("number", type=int)
    merge.add_argument("sha")
    merge.add_argument("--owner-approved", action="store_true", help="owner explicitly approved this scope")
    merge.add_argument("--opus-passed", action="store_true", help="attest to actual independent review and merge")
    args = parser.parse_args()
    if args.action == "rules":
        print(json.dumps(policy(), indent=2))
    elif args.action == "check":
        check_policy(ci.api)
    elif args.action == "open":
        branch = subprocess.check_output(["git", "branch", "--show-current"], text=True).strip()
        require(branch and branch != "main", "push a topic branch first")
        require(not subprocess.check_output(["git", "status", "--porcelain"]), "uncommitted changes")
        head = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
        require(ci.api(f"{BASE}/git/ref/heads/{branch}")["object"]["sha"] == head, "push this head first")
        print(write(f"{BASE}/pulls", {"base": "main", "head": branch, "title": args.title,
                                    "body": args.body_file.read_text()})["html_url"])
    else:
        land(args.number, args.sha, args.owner_approved, args.opus_passed)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as exc:
        sys.exit(f"Delivery stopped: {exc}. Inspect the PR before retrying.")
