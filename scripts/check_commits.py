#!/usr/bin/env python3
"""Every change has an issue: check commit messages, issue links and author privacy.

  python3 scripts/check_commits.py --message-file FILE        # .githooks/commit-msg
  python3 scripts/check_commits.py --verify-issues -- REVS    # .githooks/pre-push and CI
  python3 scripts/check_commits.py --self-test

REVS are `git log` revisions, e.g. `origin/main..HEAD`. A commit passes when:
- the subject is at most 72 characters, starts with a capital letter, has no
  trailing period and is not a fixup!/squash!/WIP commit;
- a blank line follows and a body explains why (body lines wrap at 72, except
  URLs, indented lines and trailers);
- it references an issue on its own line: `Fixes #N` (closes it when pushed to
  main), `Closes #N`, `Resolves #N` or `Refs #N`; a security fix may reference
  its private advisory instead (`Refs GHSA-xxxx-xxxx-xxxx`);
- author and committer emails are GitHub noreply addresses (public repository);
- docs stay in sync: a commit that changes code (including ui/ and skills/),
  deployment, scripts or CI also changes README.md, AGENTS.md, SECURITY.md or
  docs/, or says why not on its own line:
  `Docs: unchanged, <reason>`;
- the publishing skill stays in sync: a commit that changes how the app works
  (root .go files except tests, ui/, deploy/caddy/ or compose*.yaml) also changes
  skills/publish-release/SKILL.md, or says why not on its own line:
  `Skill: unchanged, <reason>`. Removing docs or the skill does not count.
Merge commits and GitHub bot commits (Dependabot) are exempt.

--verify-issues also asks GitHub (via `gh api`, REST only) that each referenced
number is an issue, not a pull request, and that it fills every required field
of the bug or change form in .github/ISSUE_TEMPLATE. An issue that is still an
idea (label `idea`) is refused: nobody has decided to build it. Stdlib only;
exit status 1 on any failure.
"""

import argparse
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

ROOT = Path(__file__).resolve().parent.parent
TEMPLATES = ROOT / ".github" / "ISSUE_TEMPLATE"
MAX = 72
ISSUE_REF = re.compile(r"^(?:Fixes|Closes|Resolves|Refs) #(\d+)\b", re.M)
ADVISORY_REF = re.compile(r"^(?:Fixes|Refs) GHSA(?:-[23456789cfghjmpqrvwx]{4}){3}\b", re.M)
TRAILER = re.compile(r"^[A-Za-z][A-Za-z-]*: \S")
BOT = re.compile(r"^\d+\+[\w-]+\[bot\]@users\.noreply\.github\.com$")
CODE = re.compile(r"^(?!.*_test\.go$)[^/]+\.go$|^(compose[^/]*\.yaml|Makefile|Dockerfile|\.env\.example|go\.mod)$"
                  r"|^(deploy|scripts|skills|ui|\.githooks|\.github)/")
DOCS = re.compile(r"^(README|AGENTS|SECURITY)\.md$|^docs/")
DOCS_WAIVER = re.compile(r"^Docs: unchanged, \S", re.M)
PRODUCT = re.compile(r"^(?!.*_test\.go$)[^/]+\.go$|^compose[^/]*\.yaml$|^(ui|deploy/caddy)/")
SKILL = "skills/publish-release/SKILL.md"
SKILL_WAIVER = re.compile(r"^Skill: unchanged, \S", re.M)
SCISSORS = "# ------------------------ >8 ------------------------"


def strip_comments(message):
    """What git keeps after `commit --cleanup=strip`: no comments, no scissors tail."""
    message = message.split(SCISSORS, 1)[0]
    return "\n".join(line for line in message.splitlines() if not line.startswith("#"))


def message_problems(message):
    """Return (problems, issue numbers) for one commit message."""
    lines = message.strip("\n").splitlines()
    problems = []
    subject = lines[0] if lines else ""
    if not subject.strip():
        return ["empty commit message"], []
    if len(subject) > MAX:
        problems.append(f"subject is {len(subject)} characters (max {MAX})")
    if not subject[0].isupper():
        problems.append("subject must start with a capital letter (imperative: 'Fix …', 'Add …')")
    if subject.endswith("."):
        problems.append("subject must not end with a period")
    if re.match(r"(fixup|squash|amend)!|wip\b", subject, re.I):
        problems.append("fixup!/squash!/WIP commits must be squashed before pushing")
    if len(lines) < 3 or lines[1].strip():
        problems.append("the second line must be blank, followed by a body explaining why")
    body = lines[2:]
    prose = [l for l in body if l.strip() and not TRAILER.match(l)
             and not ISSUE_REF.match(l) and not ADVISORY_REF.match(l)]
    if len(lines) >= 3 and not prose:
        problems.append("the body must explain why the change is needed, not only trailers")
    for number, line in enumerate(body, start=3):
        if len(line) > MAX and "://" not in line and not line.startswith((" ", "\t")) \
                and not TRAILER.match(line):
            problems.append(f"line {number} is {len(line)} characters (wrap at {MAX})")
    issues = [int(n) for n in ISSUE_REF.findall(message)]
    if not issues and not ADVISORY_REF.search(message):
        problems.append("no issue reference: add a line 'Fixes #N' (closes it) or 'Refs #N'")
    return problems, issues


def changed_files(output):
    """(all paths, removed paths) from `--name-status --no-renames -z`; a rename is a removal and an addition."""
    fields = output.split("\0")
    changes = list(zip(fields[1::2], fields[::2]))
    return [path for path, _ in changes], {path for path, status in changes if status == "D"}


def docs_problems(files, message, removed=()):
    if any(CODE.search(f) for f in files) and not any(DOCS.search(f) for f in files if f not in removed) \
            and not DOCS_WAIVER.search(message):
        return ["changes code, deployment or CI but no docs: update README.md, AGENTS.md "
                "or docs/ in the same commit, or add 'Docs: unchanged, <reason>'"]
    return []


def skill_problems(files, message, removed=()):
    if any(PRODUCT.search(f) for f in files) and (SKILL not in files or SKILL in removed) \
            and not SKILL_WAIVER.search(message):
        return [f"changes how the app works but not the publishing skill: update {SKILL} "
                "in the same commit, or add 'Skill: unchanged, <reason>'"]
    return []


def email_problems(role, email):
    if email.endswith("@users.noreply.github.com") or email == "noreply@github.com":
        return []
    return [f"{role} email is not a GitHub noreply address; this repository is public "
            "(git config user.email ID+LOGIN@users.noreply.github.com)"]


def required_fields(template_text):
    """Labels of required fields in an issue form; they become '### Label' headings."""
    fields, label = [], None
    for line in template_text.splitlines():
        if line.startswith("  - type:"):
            label = None
        elif m := re.match(r"^      label: (.+)$", line):
            label = m.group(1).strip().strip("'\"")
        elif re.match(r"^      required: true\s*$", line) and label:
            fields.append(label)
    return fields


def templates():
    """Forms that allow work to start; an idea must first become a change."""
    return {p.name: required_fields(p.read_text(encoding="utf-8"))
            for p in sorted(TEMPLATES.glob("*.yml")) if p.name not in ("config.yml", "idea.yml")}


def issue_body_problems(body, forms):
    """An issue passes if it fills every required field of at least one form."""
    sections, current = {}, None
    for line in (body or "").splitlines():
        if line.startswith("### "):
            current = line[4:].strip()
            sections[current] = []
        elif current is not None:
            sections[current].append(line)
    filled = {k for k, v in sections.items()
              if "\n".join(v).strip() not in ("", "_No response_")}
    missing = {name: [f for f in fields if f not in filled] for name, fields in forms.items()}
    if any(not m for m in missing.values()):
        return []
    name, gaps = min(missing.items(), key=lambda item: len(item[1]))
    return [f"issue does not follow a template; closest is {name}, missing: " + ", ".join(gaps)]


def issue_problems(issue, forms):
    if any(label["name"] == "idea" for label in issue.get("labels", [])):
        return ["issue is still an idea; once the owner decides to build it, rewrite it to the "
                "change form and replace the label idea with enhancement"]
    return issue_body_problems(issue.get("body"), forms)


def repo_from_gh():
    """OWNER/REPO of the checkout, from gh's view of the git remote.

    REST only (gh fills {owner}/{repo} from the remote), the same API as the
    issue lookups: `gh repo view` needs GraphQL, which some tokens and
    environments do not allow."""
    result = subprocess.run(["gh", "api", "repos/{owner}/{repo}", "--jq", ".full_name"],
                            cwd=ROOT, capture_output=True, text=True)
    repo = result.stdout.strip()
    if result.returncode != 0 or not re.fullmatch(r"[\w.-]+/[\w.-]+", repo):
        why = (result.stderr.strip().splitlines() or ["no repository in the answer"])[-1][:200]
        sys.exit(f"check_commits: could not determine the GitHub repository with gh api: {why}")
    return repo


class GitHub:
    def __init__(self):
        if not shutil.which("gh"):
            sys.exit("check_commits: --verify-issues needs the GitHub CLI: brew install gh, then gh auth login")
        self.repo = os.environ.get("GITHUB_REPOSITORY") or repo_from_gh()
        self.forms, self.cache = templates(), {}

    def problems(self, number):
        if number not in self.cache:
            result = subprocess.run(["gh", "api", f"repos/{self.repo}/issues/{number}"],
                                    capture_output=True, text=True)
            if result.returncode != 0:
                self.cache[number] = [f"#{number} is not an issue in {self.repo}"]
            else:
                issue = json.loads(result.stdout)
                if "pull_request" in issue:
                    self.cache[number] = [f"#{number} is a pull request; reference its issue"]
                else:
                    self.cache[number] = [f"#{number}: " + p
                                          for p in issue_problems(issue, self.forms)]
        return self.cache[number]


def git(*args):
    return subprocess.run(["git", *args], cwd=ROOT, capture_output=True, text=True, check=True).stdout


def ident_email(var):
    m = re.search(r"<([^>]*)>", git("var", var))
    return m.group(1) if m else ""


def check_message_file(path):
    if subprocess.run(["git", "rev-parse", "-q", "--verify", "MERGE_HEAD"], cwd=ROOT,
                      capture_output=True).returncode == 0:
        return 0
    message = strip_comments(Path(path).read_text(encoding="utf-8"))
    problems, _ = message_problems(message)
    files, removed = changed_files(git("diff", "--cached", "--name-status", "--no-renames", "-z"))
    problems += docs_problems(files, message, removed) + skill_problems(files, message, removed)
    problems += email_problems("author", ident_email("GIT_AUTHOR_IDENT"))
    problems += email_problems("committer", ident_email("GIT_COMMITTER_IDENT"))
    for p in problems:
        print("commit-msg: " + p, file=sys.stderr)
    if problems:
        print("commit-msg: message kept in .git/COMMIT_EDITMSG; see AGENTS.md 'Git'", file=sys.stderr)
    return 1 if problems else 0


def check_revisions(revs, verify):
    github = GitHub() if verify else None
    log = git("log", "--format=%H%x00%P%x00%ae%x00%ce%x00%B%x1e", *revs)
    failed = checked = 0
    for record in filter(str.strip, log.split("\x1e")):
        sha, parents, author, committer, message = record.lstrip("\n").split("\x00", 4)
        if len(parents.split()) > 1 or BOT.match(author):
            continue
        checked += 1
        problems, issues = message_problems(message)
        problems += email_problems("author", author) + email_problems("committer", committer)
        files, removed = changed_files(
            git("diff-tree", "--no-commit-id", "--name-status", "--no-renames", "-z", "-r", "--root", sha))
        problems += docs_problems(files, message, removed) + skill_problems(files, message, removed)
        if github:
            for number in dict.fromkeys(issues):
                problems += github.problems(number)
        for p in problems:
            print(f"FAIL {sha[:8]} {message.splitlines()[0][:50]!r}: {p}")
        failed += bool(problems)
    print(f"{'FAIL' if failed else 'PASS'}: {checked - failed}/{checked} commits pass"
          f" (issue link{' to a templated issue' if verify else ''}, message format, noreply emails, docs and skill in sync)")
    return 1 if failed else 0


def sync_rules_self_test(message):
    """The hook and the range check both apply the docs and skill rules to renamed and oddly named files."""
    global ROOT
    import contextlib
    import io
    import tempfile
    docs, skill = "Docs: unchanged, test\n", "Skill: unchanged, test\n"
    ident = {"NAME": "Test", "EMAIL": "1+test@users.noreply.github.com"}
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")} | {"GIT_CONFIG_GLOBAL": os.devnull}
    env |= {f"GIT_{role}_{k}": v for role in ("AUTHOR", "COMMITTER") for k, v in ident.items()}
    saved_env, saved_root = dict(os.environ), ROOT
    with tempfile.TemporaryDirectory() as tmp:
        try:
            os.environ.clear()
            os.environ.update(env)
            ROOT = Path(tmp)
            text = ROOT / "message"
            git("init", "-q")
            for i, name in enumerate(("visits.go", "docs/old.md", SKILL, "ui/caf\u00e9.html")):
                (ROOT / name).parent.mkdir(parents=True, exist_ok=True)
                (ROOT / name).write_text(f"{i}\n" * 20)
            git("add", "visits.go", "docs", "skills", "ui")
            git("commit", "-q", "-m", "Start")
            # Leaving the product, docs or skill by a rename must neither hide a change nor count as an update.
            for old, new in (("visits.go", "visits_x_test.go"), ("docs/old.md", "ui/old.md"),
                             (SKILL, "ui/skill.md"), ("ui/caf\u00e9.html", "tests.html")):
                git("mv", old, new)
                for trailers, refused in ((docs + skill, 0), (docs, 1), (skill, 1)):
                    text.write_text(message + trailers)
                    with contextlib.redirect_stderr(io.StringIO()), contextlib.redirect_stdout(io.StringIO()):
                        assert check_message_file(text) == refused, ("commit-msg", old, trailers)
                        git("commit", "-q", "-F", str(text))
                        assert check_revisions(["-1"], False) == refused, ("range", old, trailers)
                    git("reset", "-q", "--soft", "HEAD~1")
                git("reset", "-q", "--hard")
        finally:
            ROOT = saved_root
            os.environ.clear()
            os.environ.update(saved_env)


def gh_lookup_self_test():
    """repo_from_gh against a fake gh that answers only the REST repository
    lookup and refuses anything else (repo view, GraphQL), and GitHub()
    preferring GITHUB_REPOSITORY over gh."""
    import tempfile
    with tempfile.TemporaryDirectory() as tmp:
        fake = Path(tmp) / "gh"
        fake.write_text('#!/bin/sh\n'
                        'if [ "$*" = "api repos/{owner}/{repo} --jq .full_name" ]; then echo Owner/name; exit 0; fi\n'
                        'echo "refused: $1 $2" >&2; exit 1\n')
        fake.chmod(0o755)
        saved = {k: os.environ.get(k) for k in ("PATH", "GITHUB_REPOSITORY")}
        try:
            os.environ["PATH"] = tmp + os.pathsep + (saved["PATH"] or "")
            os.environ.pop("GITHUB_REPOSITORY", None)
            repo = repo_from_gh()
            assert GitHub().repo == "Owner/name"
            os.environ["GITHUB_REPOSITORY"] = "Env/repo"
            assert GitHub().repo == "Env/repo"
            fake.write_text('#!/bin/sh\necho "HTTP 401: Bad credentials" >&2; exit 1\n')
            try:
                os.environ.pop("GITHUB_REPOSITORY", None)
                repo_from_gh()
                raise AssertionError("a failed lookup must exit")
            except SystemExit as e:
                assert "HTTP 401: Bad credentials" in str(e), e
        finally:
            for k, v in saved.items():
                if v is None:
                    os.environ.pop(k, None)
                else:
                    os.environ[k] = v
    return repo


def self_test():
    good = ("Serve release URLs that carry a query string\n\n"
            "forward_auth keeps the visitor's query, so authorize returned 404.\n"
            "See https://example.invalid/a/very/long/url/that/is/allowed/to/exceed/the/limit\n\n"
            "Fixes #12\nCo-Authored-By: Someone Long Enough To Exceed The Wrap Width <noreply@example.invalid>\n")
    assert message_problems(good) == ([], [12]), message_problems(good)
    assert message_problems(good.replace("Fixes #12", "Refs #3\nFixes #4"))[1] == [3, 4]
    assert not message_problems(good.replace("Fixes #12", "Refs GHSA-2x3c-vwrm-q9hj"))[0]
    bad = {
        "no issue reference": good.replace("Fixes #12", ""),
        "subject is": "S" + "x" * 72 + good[good.index("\n"):],
        "capital letter": "s" + good[1:],
        "period": good.replace("string\n", "string.\n", 1),
        "squashed": "fixup! " + good,
        "second line must be blank": good.replace("\n\n", "\n", 1),
        "explain why": "Bump something\n\nFixes #1\n",
        "line 3 is": good.replace("forward_auth", "x" * 80),
        "empty": "\n\n",
        "no issue reference: add": good.replace("Fixes #12", "This fixes #12"),
    }
    for expected, message in bad.items():
        problems = " ".join(message_problems(message)[0])
        assert expected in problems, (expected, problems)
    assert message_problems(strip_comments("# comment\n" + good + "# Please enter\n" + SCISSORS + "\ndiff"))[0] == []
    assert email_problems("author", "47930+ArtemD@users.noreply.github.com") == []
    assert email_problems("committer", "noreply@github.com") == []
    assert email_problems("author", "someone@example.com")
    assert BOT.match("49699333+dependabot[bot]@users.noreply.github.com")
    assert not BOT.match("47930+ArtemD@users.noreply.github.com")
    assert docs_problems(["Makefile"], good)
    assert docs_problems(["api.go", "api_test.go"], good)
    assert docs_problems([".github/workflows/test.yml"], good)
    assert docs_problems(["ui/release.html"], good)
    assert docs_problems(["ui/bridge.js"], good)
    assert docs_problems(["skills/publish-release/SKILL.md"], good)
    assert not docs_problems(["ui/release.html", "docs/MCP.md"], good)
    assert not docs_problems(["ui/release.html"], good + "Docs: unchanged, spacing only\n")
    assert not docs_problems(["tests/ui_release.test.mjs"], good)
    assert not docs_problems(["api.go", "docs/MCP.md"], good)
    assert not docs_problems(["api_test.go", "tests/mcp_live.py"], good)
    assert not docs_problems(["api.go"], good + "Docs: unchanged, internal rename only\n")
    assert not message_problems(good + "Docs: unchanged, internal rename only\n")[0]
    for path in ("mcp.go", "ui/upload.html", "deploy/caddy/routes.caddy", "compose.yaml"):
        assert skill_problems([path, "docs/MCP.md"], good), path
        assert not skill_problems([path, "skills/publish-release/SKILL.md"], good), path
        assert not skill_problems([path], good + "Skill: unchanged, internal rename only\n"), path
        assert skill_problems([path], good + "Skill: unchanged,\n"), path
        assert skill_problems([path, "skills/README.md"], good), path
    for path in ("mcp_test.go", "tests/mcp_live.py", "docs/MCP.md", "scripts/mcp_docs.py", "go.mod", "Dockerfile"):
        assert not skill_problems([path], good), path
    assert not message_problems(good + "Skill: unchanged, internal rename only\n")[0]
    forms = templates()
    assert forms == {
        "bug.yml": ["Summary", "Impact", "Steps to reproduce", "Expected behaviour",
                    "Actual behaviour", "Version"],
        "change.yml": ["Problem", "Proposed change", "Security and boundary impact",
                       "Acceptance criteria"],
    }, forms
    change = "".join(f"### {f}\n\ntext\n\n" for f in forms["change.yml"])
    assert issue_body_problems(change, forms) == []
    assert issue_body_problems(change.replace("### Problem", "### Other"), forms)
    assert issue_body_problems(change.replace("text", "_No response_", 1), forms)
    assert "missing:" in issue_body_problems("", forms)[0]
    idea = "".join(f"### {f}\n\ntext\n\n" for f in required_fields((TEMPLATES / "idea.yml").read_text(encoding="utf-8")))
    assert idea and issue_problems({"body": idea}, forms)
    assert "still an idea" in issue_problems({"body": change, "labels": [{"name": "idea"}]}, forms)[0]
    assert issue_problems({"body": change, "labels": [{"name": "enhancement"}]}, forms) == []
    sync_rules_self_test(good)
    assert gh_lookup_self_test() == "Owner/name"
    print("PASS: check_commits self-test")
    return 0


def main():
    parser = argparse.ArgumentParser(description=(__doc__ or "").splitlines()[0])
    parser.add_argument("--message-file")
    parser.add_argument("--verify-issues", action="store_true")
    parser.add_argument("--self-test", action="store_true")
    parser.add_argument("revs", nargs="*")
    args = parser.parse_args()
    if args.self_test:
        return self_test()
    if args.message_file:
        return check_message_file(args.message_file)
    if not args.revs:
        parser.error("give --message-file, --self-test or git revisions (e.g. -- origin/main..HEAD)")
    return check_revisions(args.revs, args.verify_issues)


if __name__ == "__main__":
    sys.exit(main())
