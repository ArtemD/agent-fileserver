#!/usr/bin/env python3
"""CI guard: keep code, tests, docs and CI in sync, and keep this PUBLIC repo clean.

Run from the repository root: python3 scripts/check_consistency.py
Stdlib only. Each failed check prints one line; exit status 1 if any failed.
When you add a new invariant to AGENTS.md, add its check here.
"""

import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parent.parent
failures = []


def fail(message):
    failures.append(message)


def read(rel):
    return (ROOT / rel).read_text(encoding="utf-8")


def tracked():
    out = subprocess.run(["git", "ls-files", "-z"], cwd=ROOT, capture_output=True, check=True).stdout
    return [p for p in out.decode().split("\0") if p]


# 1. Every MCP tool is documented, covered by tests and in the publishing skill.
mcp_source = read("mcp.go")
# Check the same export used by make docs-check, without creating a checkout cache.
sys.dont_write_bytecode = True
import mcp_docs

tools = []
try:
    contract = mcp_docs.export()
    tools = [tool["Name"] for tool in contract["tools"]]
    mcp_docs.check_skill(ROOT, contract)
    mcp_docs.sync(ROOT, contract)
except (ValueError, OSError, subprocess.CalledProcessError) as exc:
    fail(str(exc))
if re.search(r"\bREST\b|HTTPS API", mcp_source):
    fail("mcp.go still points agents at a REST/HTTPS API")
if len(tools) < 5:
    fail("could not discover MCP tools in mcp.go")
go_tests = "".join(read(p) for p in tracked() if p.endswith("_test.go"))
for tool in tools:
    for doc in ("README.md", "docs/MCP.md"):
        if "`" + tool + "`" not in read(doc):
            fail(f"MCP tool {tool} is not documented in {doc}")
    if '"' + tool + '"' not in read("tests/mcp_live.py"):
        fail(f"MCP tool {tool} is not exercised by tests/mcp_live.py")
    if '"' + tool + '"' not in go_tests:
        fail(f"MCP tool {tool} has no Go test")

# 2. Every runnable test file is documented in docs/TESTING.md (or the container doc).
testing = read("docs/TESTING.md")
helpers = {"tests/mcp_fixture.py", "tests/geoip_fixture.py"}
for path in tracked():
    if path.startswith("tests/") and path.endswith(".py") and path not in helpers:
        if Path(path).name not in testing:
            fail(f"{path} is not mentioned in docs/TESTING.md")

# 2a2. Touch sizes shared by every panel (AGENTS.md: panels work on a phone).
base_css = read("ui/base.css")
if not re.search(r"@media \(pointer: coarse\)[^@]*min-height: 44px[^@]*font-size: 16px", base_css, re.S):
    fail("ui/base.css must keep the @media (pointer: coarse) block: 44px controls, 16px form fields")

# 2b. MCP Apps panels: every ui/*.html is registered in ui.go, has a browser test
# and is documented; browser tests are documented and run in CI. Panel code
# never uses HTML-injection sinks or loads anything from another origin.
ui_go = read("ui.go")
for path in tracked():
    name = Path(path).name
    if path.startswith("tests/") and path.endswith(".test.mjs") and name not in testing:
        fail(f"{path} is not mentioned in docs/TESTING.md")
    if path.startswith("ui/") and path.endswith(".html"):
        if '"' + name + '"' not in ui_go:
            fail(f"{path} is not registered as a panel in ui.go")
        if f"tests/ui_{Path(path).stem}.test.mjs" not in tracked():
            fail(f"{path} has no browser test tests/ui_{Path(path).stem}.test.mjs")
        else:
            # Panels work on a phone: the browser test walks the panel's states
            # at every PHONES width through expectPhoneFit (AGENTS.md).
            ui_test = read(f"tests/ui_{Path(path).stem}.test.mjs")
            if "expectPhoneFit(" not in ui_test or "PHONES" not in ui_test:
                fail(f"tests/ui_{Path(path).stem}.test.mjs must check {path} at every PHONES width with expectPhoneFit")
        if 'name="viewport" content="width=device-width, initial-scale=1"' not in read(path):
            fail(f"{path} needs <meta name=\"viewport\" content=\"width=device-width, initial-scale=1\"> for phones")
        if f"ui/{name}" not in read("docs/MCP.md") and name not in read("docs/MCP.md"):
            fail(f"{path} is not documented in docs/MCP.md")
    if path.startswith("ui/") and path.endswith((".html", ".js", ".css")):
        text = read(path)
        # Native dialogs are blocked in sandboxed frames and clumsy on phones;
        # a confirm step is an inline button the phone check can measure.
        if path.endswith((".html", ".js")) and re.search(r"(?<![\w.$])(?:window\.)?(?:alert|confirm|prompt)\s*\(|window\.(?:alert|confirm|prompt)\b", text):
            fail(f"{path} uses a native alert/confirm/prompt dialog; use an inline confirm step")
        for sink in ("innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function",
                     "javascript:", "@import"):
            if sink in text:
                fail(f"{path} uses {sink}; build DOM with fserver.el/textContent and keep everything inline")
        if re.search(r"""(?:\b(?:src|href|action)\s*=\s*["']?|url\(\s*["']?)(?:https?:)?//""", text):
            fail(f"{path} loads a resource from another origin; panels must be self-contained")

# 2c. Accounts (issue #32): every documented or scripted key creation names its
# account, so no example puts a teammate's key in the owner's account.
for path in tracked():
    if path.endswith((".md", ".sh", ".py", ".yaml", ".yml", ".go", ".example")) and not path.endswith("_test.go"):
        lines = read(path).splitlines()
        for i, line in enumerate(lines):
            nearby = line + " ".join(lines[i + 1:i + 2])  # an argument list may wrap once
            if re.search(r"token create\b.*--label|\"create\", \"--label\"", line) and "--account" not in nearby:
                fail(f"{path}: token create without --account: {line.strip()[:120]}")

# 2d. Upgrades stay current (AGENTS.md, Definition of done 2). From 0.5.0 on,
# a changelog entry that tells operators or clients to act links the upgrade
# notes; every note names a version that is released or is the next one; agents
# are pointed at the procedure.
changelog, install = read("CHANGELOG.md"), read("docs/INSTALL.md")
released = [tuple(map(int, v)) for v in re.findall(r"^## \[(\d+)\.(\d+)\.(\d+)\]", changelog, re.M)]
for head, body in re.findall(r"^## \[([^\]]+)\][^\n]*\n(.*?)(?=^## \[|\Z)", changelog, re.M | re.S):
    version = re.fullmatch(r"(\d+)\.(\d+)\.(\d+)", head)
    if head != "Unreleased" and (not version or tuple(map(int, version.groups())) < (0, 5, 0)):
        continue
    for entry in re.split(r"^- ", body, flags=re.M)[1:]:
        if re.search(r"\b(?:Operators|Clients):", entry) and "docs/INSTALL.md#upgrades" not in entry:
            fail(f"CHANGELOG [{head}]: an entry asks operators or clients to act but does not link docs/INSTALL.md#upgrades: {entry.strip()[:80]}")
if "## Upgrades" not in install:
    fail("docs/INSTALL.md lost its ## Upgrades section")
for note in re.findall(r"^\*\*Upgrading to the release with ([^*]*)\*\*", install, re.M):
    found = re.search(r"\((\d+)\.(\d+)\.(\d+)\):$", note)
    if not found:
        fail(f"docs/INSTALL.md upgrade note does not name its version as (X.Y.Z): {note[:60]}")
    elif released and tuple(map(int, found.groups())) not in released \
            and tuple(map(int, found.groups())) <= max(released):
        fail(f"docs/INSTALL.md upgrade note names {'.'.join(found.groups())}, which is not a release in CHANGELOG.md")
if "docs/INSTALL.md#upgrades" not in read("AGENTS.md"):
    fail("AGENTS.md must point agents at the upgrade procedure (docs/INSTALL.md#upgrades)")

# 3. Removed interfaces stay removed: MCP is the only management interface.
docs = [p for p in tracked() if p.endswith(".md")] + ["deploy/caddy/routes.caddy", "compose.yaml", ".env.example"]
for path in docs:
    text = read(path)
    for gone in ("fpublish", "/_api/v1", "api_acceptance", "docs/API.md", "unittest discover -s client",
                 "install.sh", "--validate-only", "agent-fileserver-token", "/usr/local/bin/agent-fileserver",
                 "tests/installer", "runtime_sandbox", "systemd unit"):
        if gone in text:
            fail(f"{path} still mentions removed interface: {gone}")
caddy = read("deploy/caddy/routes.caddy")
management = re.findall(r"@management path (.*)", caddy)
if management != ["/mcp"]:
    fail(f"Caddy must route /mcp as the only management route, found: {management}")
upload = re.findall(r"@upload path (.*)", caddy)
if upload != ["/_upload"]:
    fail(f"Caddy must route only the ticket-only /_upload besides /mcp, found: {upload}")
if len(re.findall(r"^\s*reverse_proxy\s", caddy, re.M)) != 5 \
        or len(re.findall(r"^\s*reverse_proxy unix//run/agent-fileserver-api/http\.sock\b", caddy, re.M)) != 5:
    fail("Caddy must reverse_proxy exactly five times (/mcp, /_upload, visitor comments, / and /favicon.ico), "
         "all to the API socket")
# Visitor comments: the one public route that takes visitor writes.
matcher = 'path_regexp comments "^/(_fserver-comments\\.js|[A-Za-z0-9_-]{22}/_fserver-comments(/.*)?)$"'
if re.findall(r"@comments (.*)", caddy) != [matcher, "{"]:
    fail("Caddy @comments must match only the comment script and /TOKEN/_fserver-comments with what is below it")
block = re.search(r"handle @comments \{(.*?)\n\t\}", caddy, re.S)
block = block[1] if block else ""
order = [caddy.find(mark) for mark in ("handle @upload {", "handle @comments {", "@private path ", "@write not method ")]
if -1 in order or not order[0] < order[1] < min(order[2:]):
    fail("Caddy must handle visitor comments between /_upload and the read-only rules")
if not block or re.search(r"^\s*(?:rewrite|uri)\s", block, re.M):
    fail("the comments handle must not rewrite the request")
if re.findall(r"request_body\s*\{\s*max_size\s+(\S+)", block) != ["2100KiB"]:
    fail("the comments handle must cap the request body at 2100KiB (a 2 MiB screenshot and a little)")
# X-Fserver-Comment has to pass, so the helper headers are removed by name.
if sorted(re.findall(r"header_up\s+-(\S+)", block)) != ["Cookie", "X-Auth-Token", "X-Fserver-Cache-Control",
                                                        "X-Fserver-Content-Root"] \
        or "request_header" in block or "header_up X-Fserver-Client-IP {client_ip}" not in block:
    fail("the comments handle must remove exactly Cookie, X-Auth-Token and the two X-Fserver helper headers, "
         "and set X-Fserver-Client-IP")
if "Access-Control" in caddy:
    fail("Caddy must add no CORS header: only the service answers CORS, and only for /_upload")
# The script the commented copy loads is part of the binary and has its browser test.
if "\n//go:embed ui/comments.js\n" not in read("comments_http.go"):
    fail("comments_http.go must embed ui/comments.js")
comments_test = "tests/ui_comments.test.mjs"
comments_cases = read(comments_test) if comments_test in tracked() else ""
# Importing PHONES is not enough: the states are walked in a loop over it.
if '"comments.js"' not in comments_cases or not re.search(r"for \(const \w+ of PHONES\)", comments_cases):
    fail(f"ui/comments.js needs its browser test {comments_test}, at every PHONES width")
# The two public routes to the service match the raw request target and lead to
# one fixed internal path each.
for name, uri, target in (("frontpage", "/", "front-page"), ("favicon", "/favicon.ico", "favicon")):
    matcher = f'`{{http.request.orig_uri}} == "{uri}" || {{http.request.orig_uri}}.startsWith("{uri}?")`'
    if re.findall(rf"@{name} (.*)", caddy) != ["expression " + matcher, "{"]:
        fail(f"Caddy @{name} must match only the raw target {uri}, with or without a query")
    block = re.search(rf"handle @{name} \{{(.*?)\n\t\}}", caddy, re.S)
    if not block or re.findall(r"^\s*rewrite\s+(.*)", block[1], re.M) != [f"* /_internal/{target}"]:
        fail(f"Caddy must rewrite {uri} to the internal path /_internal/{target} and nothing else")
if len(re.findall(r"^\s*(?:rewrite|uri)\s", caddy, re.M)) != 4:  # these two, forward_auth's and the SPA fallback
    fail("Caddy must rewrite only for the front page, the favicon, release authorization and the SPA fallback")
if "forward_auth unix//run/agent-fileserver-api/http.sock" not in caddy:
    fail("Caddy release authorization must use forward_auth to the API socket")
for invariant in ("request_header -X-Fserver-Content-Root",
                  "copy_headers X-Fserver-Cache-Control X-Fserver-Content-Root",
                  "@missingroot header !X-Fserver-Content-Root",
                  "root * /srv/public/{http.request.header.X-Fserver-Content-Root}"):
    if invariant not in caddy:
        fail("Caddy must bind static serving to the authorized content revision: " + invariant)
upload_block = re.search(r"handle @upload \{(.*?)\n\t\}", caddy, re.S)
if not upload_block or not re.search(r"request_body\s*\{\s*max_size\s+\S+", upload_block.group(1)):
    fail("the /_upload handle must cap the request body with request_body max_size")
if "request>headers>X-Auth-Token replace REDACTED" not in caddy:
    fail("Caddy access log must redact X-Auth-Token")
# The runtime log (stderr) also records request headers, so each mode's global
# options must filter it too.
for mode in ("proxy", "direct"):
    options = re.search(r"^\{\n(.*?)^\}", read("deploy/caddy/Caddyfile." + mode), re.M | re.S)
    if not options or not re.search(r"^\tlog default \{\n\t\tformat filter \{\n"
                                    r"\t\t\trequest>headers>X-Auth-Token replace REDACTED\n", options[1], re.M):
        fail(f"Caddyfile.{mode} must redact X-Auth-Token in the global log default block")
# Any edit to what Caddy reads is deliberate: check that it adds no route, then
# update the digest. Patterns would miss directives, extra sites and imports.
caddyfiles = {
    "deploy/caddy/Caddyfile.direct": "4abebf6791d0b6ead2231f145ea0a0758d232d4e284f653771b2a0a48f5efa62",
    "deploy/caddy/Caddyfile.proxy": "d657e4395c957de20996247f4cb3adfaccf048259eee79802584eeb2a3fb8bef",
    "deploy/caddy/routes.caddy": "30722a70d06c5bd7715c03fa87aae28261a64875c5a22804e3b72fc61b1c1068",
}
if {p for p in tracked() if p.startswith("deploy/caddy/")} != set(caddyfiles):
    fail("deploy/caddy must hold exactly: " + ", ".join(caddyfiles))
for path, digest in caddyfiles.items():
    actual = hashlib.sha256((ROOT / path).read_bytes()).hexdigest()
    if actual != digest:
        fail(f"{path} changed: check that it adds no route, then set its digest in check_consistency.py to {actual}")
# One Caddy version. Upgrade notes and the changelog may name older ones.
image = re.search(r"^\s*image: caddy:(\d+\.\d+\.\d+)-alpine$", read("compose.yaml"), re.M)
if not image:
    fail("compose.yaml must pin the caddy image as caddy:X.Y.Z-alpine")
for path in tracked():
    if image and path != "CHANGELOG.md" and (ROOT / path).is_file():
        text = (ROOT / path).read_text(encoding="utf-8", errors="replace").split("\n**Upgrading to", 1)[0]
        for tag in re.findall(r"\bcaddy:(\d+\.\d+\.\d+|[\d.]*-?alpine|latest)\b", text):
            if tag != image[1]:
                fail(f"{path} names caddy:{tag}, but compose.yaml runs {image[1]}")
# CI runs exactly the deployed image: no floating or partial tag, such as caddy:2.
# (In deploy/caddy:/etc/caddy:ro both are mount paths, not images.)
for path in tracked():
    if image and path.startswith(".github/workflows/") and (ROOT / path).is_file():
        for tag in re.findall(r"""(?<!/etc/)\bcaddy:([^\s'"\\)/][^\s'"\\)]*)""", read(path)):
            if tag != image[1] + "-alpine":
                fail(f"{path} must run caddy:{image[1]}-alpine, not caddy:{tag}")
# Caddy does not reload a mounted Caddyfile, so upgrades recreate containers.
force = "up -d --build --wait --force-recreate"
direct = "docker compose -f compose.yaml -f compose.direct.yaml " + force
for path, commands in {"docs/INSTALL.md": ("docker compose " + force, direct),
                       "AGENTS.md": ("docker compose " + force, direct),
                       "scripts/exe-dev-up.sh": ("docker compose " + force,),
                       ".github/workflows/test.yml": ("docker compose " + force,)}.items():
    text = read(path)
    for command in commands:
        if command not in text:
            fail(f"{path} must give the upgrade command: {command}")
upgrades = read("docs/INSTALL.md").split("## Upgrades", 1)[-1].split("\n**Upgrading to", 1)[0]
if "docker compose " + force not in upgrades or direct not in upgrades:
    fail("the upgrade procedure in docs/INSTALL.md must recreate containers in both modes")

# 4. CI runs every automated check, with actions pinned to full commit SHAs.
workflow = read(".github/workflows/test.yml")
makefile = read("Makefile")
# The rollback test needs no stack: the Go job runs it against released binaries.
rollback = "tests/registry_rollback.py"
for tag in ("v0.12.0", "v0.13.0"):
    if f"refs/tags/{tag}:refs/tags/{tag}" not in workflow:
        fail(f"CI must fetch {tag} for the rollback test: the checkout is shallow")
for target, commands in {
    "lint": ("go vet .", "gofmt -l", "go mod verify", "python3 scripts/check_consistency.py",
             "scripts/test_check_consistency.py", "scripts/test_mcp_docs.py", "scripts/test_pr_flow.py", "scripts/test_prepare_release.py",
             "tests/geoip_fixture.py check", "py_compile", "scripts/exe-dev-up.sh .githooks/commit-msg .githooks/pre-push", "sh -n"),
    "test": ("go test -race .", "FSERVER_TEST_CADDY_BIN"),
    "ui-test": ("tests/ui_*.test.mjs", 'node "$$test"'),
    "integration": ("FSERVER_DISPOSABLE_HOST", "FSERVER_TEST_LARGE=1",
                    *(p for p in tracked() if p.startswith("tests/") and p.endswith(".py")
                      and p not in helpers | {rollback})),
    "rollback-test": ("tests/registry_rollback.py",),
}.items():
    recipe = re.search(rf"^{target}:\n((?:\t.+\n)+)", makefile, re.M)
    if f"        run: make {target}\n" not in workflow or not recipe:
        fail(f"CI must run make {target}")
    for command in commands:
        if not recipe or command not in recipe[1]:
            fail(f"make {target} does not run: {command}")
for target in re.findall(r"^([a-z-]+):", makefile, re.M):
    if f"`make {target}`" not in testing:
        fail(f"make {target} is not documented in docs/TESTING.md")
for command in ("FSERVER_TEST_CADDY_BIN:", "FSERVER_DISPOSABLE_HOST:",
                "docker compose config -q", "compose.direct.yaml config -q", "caddy validate",
                "docker compose up -d --build --wait",
                "scripts/check_release.py --self-test",
                "scripts/check_commits.py --self-test", "scripts/check_commits.py --verify-issues",
                "rhysd/actionlint:", "playwright@1."):
    if command not in workflow:
        fail(f"CI workflow does not run: {command}")
workflows = [p for p in tracked() if p.startswith(".github/workflows/") and p.endswith((".yml", ".yaml"))]
for path in workflows:
    if re.search(r"\b(?:statuses\s*:\s*write|write-all)\b", read(path)):
        fail(f"{path}: workflows must not write the independent review status")
    for use in re.findall(r"uses:\s*([^\s#]+)", read(path)):
        if use.startswith("./.github/workflows/"):
            continue
        if not re.fullmatch(r"[\w.-]+/[\w./-]+@[0-9a-f]{40}", use):
            fail(f"{path}: action is not pinned to a full commit SHA: {use}")
for needed, why in (("security.yml", "govulncheck@v"), ("security.yml", "codeql-action/analyze"),
                    ("release.yml", "uses: ./.github/workflows/test.yml")):
    if why not in read(".github/workflows/" + needed):
        fail(f".github/workflows/{needed} must run {why}")
for path in workflows:
    if re.search(r"cancel-in-progress:\s*true", read(path)):
        fail(f"{path} must not cancel runs on main: use cancel-in-progress only for pull requests")
# Outside pull requests each event and commit has its own group, so a pending run
# that check_release.py needs is never replaced; test.yml is also called by
# release.yml, where github.workflow is the caller's name.
grouping = ("${{ github.workflow }}-${{ github.ref }}${{ github.event_name != 'pull_request' "
            "&& format('-{0}-{1}', github.event_name, github.sha) || '' }}")
for name, prefix in (("test.yml", "tests"), ("security.yml", "security")):
    text = read(".github/workflows/" + name)
    block = re.search(r"^concurrency:\n((?:  .*\n)+)", text, re.M)
    settings = [line for line in block[1].splitlines() if not line.startswith("  #")] if block else []
    if len(re.findall(r"^\s*concurrency:", text, re.M)) != 1 or settings != [
            f"  group: {prefix}-{grouping}",
            "  cancel-in-progress: ${{ github.event_name == 'pull_request' }}"]:
        fail(f".github/workflows/{name} must keep its one concurrency block: pull requests grouped by ref "
             "and cancelled, other runs grouped by ref, event and commit")
release_workflow = read(".github/workflows/release.yml")
if re.search(r"^\s*concurrency:", release_workflow, re.M):
    fail("release.yml must not set concurrency: it could cancel or replace a release or its tests")
for job, required in {
    "tests": ("needs: preflight", "uses: ./.github/workflows/test.yml"),
    "verify": ("needs: tests", "actions: read",
               'run: python3 scripts/check_release.py --repo "$GITHUB_REPOSITORY" --sha "$GITHUB_SHA"'),
    "release": ("needs: [tests, verify]", "contents: write"),
}.items():
    block = re.search(rf"^  {job}:\n((?:    .*\n|\n)+)", release_workflow, re.M)
    lines = [line.strip() for line in block[1].splitlines()] if block else []
    if not all(item in lines for item in required) or any(
            line.startswith(("if:", "- if:", "continue-on-error:")) for line in lines):
        fail(f"release.yml: {job} must require successful checks on the release commit")
if release_workflow.count("contents: write") != 1 or "actions: write" in release_workflow:
    fail("release.yml: only publication needs write access")
if "docs/INSTALL.md#upgrades" not in release_workflow or "required backup" not in release_workflow:
    fail("release notes must link to the upgrade procedure and require its backup")
if "echo \"Upgrade: " in release_workflow:
    fail("release notes must not replace the upgrade procedure with a rebuild command")

if "workflow_call:" not in workflow:
    fail("test.yml must be reusable (workflow_call) so releases run the same checks")

# 5. Container hardening and pinned images (from compose's own rendered config).
# Empty values beat a local .env and behave like unset ones, so neither the shell
# nor .env can switch a profile or the country source on in what is checked.
env = dict(os.environ, FSERVER_DOMAIN="files.example.com", COMPOSE_PROFILES="", FSERVER_COUNTRY_SOURCE="",
           FSERVER_AFTER_EXPIRY="")
# Explicit -f files: a local COMPOSE_FILE or override file cannot change what is
# checked. Compose loads some other names by itself, so none may be tracked.
extra = [p for p in tracked() if re.fullmatch(r"(docker-)?compose[^/]*\.ya?ml", p)
         and p not in ("compose.yaml", "compose.direct.yaml")]
if extra:
    fail("only compose.yaml and compose.direct.yaml may be tracked, not " + ", ".join(extra))
for mode, files in (("proxy", ["compose.yaml"]), ("direct", ["compose.yaml", "compose.direct.yaml"])):
    configs = []
    for profiles in (["admin"], ["admin", "geoip"]):
        rendered = subprocess.run(["docker", "compose", *(a for f in files for a in ("-f", f)),
                                   *(a for p in profiles for a in ("--profile", p)), "config", "--format", "json"],
                                  cwd=ROOT, env=env, capture_output=True, text=True)
        if rendered.returncode != 0:
            fail(f"{mode} mode: docker compose config failed: " + rendered.stderr.strip()[:200])
            break
        configs.append(json.loads(rendered.stdout))
    if len(configs) != 2:
        continue
    if "geoip" in configs[0]["services"]:
        fail(f"{mode} mode: compose service geoip must run only with the geoip profile")
    services = configs[1]["services"]
    # Deleting files is something an operator chooses, never the shipped default.
    if services.get("api", {}).get("environment", {}).get("FSERVER_AFTER_EXPIRY") != "keep":
        fail(f"{mode} mode: the API must keep expired releases by default (FSERVER_AFTER_EXPIRY keep)")
    # The updater talks to the internet, so it gets nothing else.
    geoip = services.get("geoip", {})
    network = configs[1].get("networks", {}).get("geoip", {})
    mounted = [(m.get("type"), m.get("source"), m.get("target"), bool(m.get("read_only")))
               for m in geoip.get("volumes", [])]
    for ok, rule in (
            (geoip.get("user") == "10003:10003", "run as 10003:10003"),
            (list(geoip.get("networks") or {}) == ["geoip"] and "network_mode" not in geoip,
             "join only the geoip network"),
            (network.get("driver", "bridge") == "bridge" and not network.get("internal")
             and not network.get("external"), "use an ordinary bridge network of this project"),
            (not geoip.get("ports"), "publish no ports"),
            (mounted == [("volume", "geoip", "/geoip", False)], "mount only the geoip volume at /geoip"),
            (geoip.get("healthcheck", {}).get("test") == ["CMD", "true"],
             "replace the image's healthcheck with one that needs no API or download"),
            (geoip.get("command") == ["geoip-update"] and not geoip.get("entrypoint"), "run only geoip-update"),
            (not geoip.get("cap_add"), "add no capabilities"),
            (geoip.get("image") == "agent-fileserver:local" and "build" not in geoip
             and geoip.get("pull_policy") == "never", "run the image api builds, never a pulled one")):
        if not ok:
            fail(f"{mode} mode: compose service geoip must {rule}")
    if any("geoip" in svc.get("depends_on", {}) for svc in services.values()):
        fail(f"{mode} mode: no compose service may depend on geoip")
    if [name for name, svc in services.items() if "geoip" in (svc.get("networks") or {})] not in ([], ["geoip"]):
        fail(f"{mode} mode: only compose service geoip may join the geoip network")
    for name in ("api", "caddy", "admin", "geoip"):
        svc = services.get(name, {})
        if not svc.get("read_only") or svc.get("cap_drop") != ["ALL"] \
                or "no-new-privileges:true" not in svc.get("security_opt", []) or svc.get("privileged"):
            fail(f"{mode} mode: compose service {name} must be read-only, drop ALL capabilities, no-new-privileges")
    for name in ("api", "admin"):
        if services.get(name, {}).get("network_mode") != "none":
            fail(f"{mode} mode: compose service {name} must have no network (network_mode: none)")
    if services.get("caddy", {}).get("cap_add") not in (None, ["NET_BIND_SERVICE"]):
        fail(f"{mode} mode: caddy may add only NET_BIND_SERVICE (needed to exec the official binary)")
    for name, user in (("api", None), ("caddy", "10002:10002")):
        if user and services.get(name, {}).get("user") != user:
            fail(f"{mode} mode: compose service {name} must run as {user}")
    for name in ("api", "caddy", "geoip"):
        if services.get(name, {}).get("restart") != "unless-stopped":
            fail(f"{mode} mode: compose service {name} must restart unless-stopped")
    api_mounts = {m["target"]: m for m in services.get("api", {}).get("volumes", [])}
    if not api_mounts.get("/var/lib/agent-fileserver/credentials", {}).get("read_only"):
        fail(f"{mode} mode: the API must mount the key registry read-only")
    database = api_mounts.get("/geoip", {})
    if database.get("source") != "geoip" or not database.get("read_only"):
        fail(f"{mode} mode: the API must mount the geoip volume read-only at /geoip")
    caddy_mounts = {m["target"]: m for m in services.get("caddy", {}).get("volumes", [])}
    if not caddy_mounts.get("/srv/public", {}).get("read_only") or "/var/lib/agent-fileserver" in caddy_mounts:
        fail(f"{mode} mode: Caddy must mount only public bytes, read-only")
    for name, svc in services.items():
        image = svc.get("image", "")
        if image and not re.search(r":\d+\.\d+\.\d+(-[a-z0-9.]+)?$", image) and image != "agent-fileserver:local":
            fail(f"{mode} mode: compose service {name} image must be pinned to an exact version: {image}")
for line in re.findall(r"^FROM\s+(\S+)", read("Dockerfile"), re.M):
    if not re.search(r":\d+\.\d+\.\d+(-[a-z0-9.]+)?$", line):
        fail(f"Dockerfile base image must be pinned to an exact version: {line}")
dockerignore = read(".dockerignore")
if re.search(r"^\s*!", dockerignore, re.M):
    fail(".dockerignore must not re-include with '!': Docker would walk the private data/ directory")
for needed in ("data", "logs", ".env", ".git"):
    if not re.search(rf"^{re.escape(needed)}$", dockerignore, re.M):
        fail(f".dockerignore must exclude {needed}")
if 'USER 10001:10001' not in read("Dockerfile"):
    fail("Dockerfile must run the service as the dedicated non-root UID 10001")

# 6. Every change has an issue, and docs stay in sync (AGENTS.md "Git").
hook_modes = {line.split("\t", 1)[1]: line.split(" ", 1)[0] for line in subprocess.run(
    ["git", "ls-files", "-s", ".githooks"], cwd=ROOT, capture_output=True, text=True).stdout.splitlines()}
for hook in (".githooks/commit-msg", ".githooks/pre-push"):
    if hook_modes.get(hook) != "100755":
        fail(f"{hook} must be tracked and executable")
    elif "scripts/check_commits.py" not in read(hook):
        fail(f"{hook} must run scripts/check_commits.py")
issue_config = read(".github/ISSUE_TEMPLATE/config.yml")
if "blank_issues_enabled: false" not in issue_config or "/security/advisories/new" not in issue_config:
    fail("issue forms must disable blank issues and route vulnerabilities to private advisories")
for form in ("bug.yml", "change.yml", "idea.yml"):
    if "label: Public-repository check" not in read(".github/ISSUE_TEMPLATE/" + form):
        fail(f".github/ISSUE_TEMPLATE/{form} must keep the public-repository check")
selftest = subprocess.run([sys.executable, "scripts/check_commits.py", "--self-test"], cwd=ROOT,
                          capture_output=True, text=True)
if selftest.returncode != 0:
    fail("scripts/check_commits.py --self-test failed: " + (selftest.stderr or selftest.stdout).strip()[-200:])
agents, readme = read("AGENTS.md"), read("README.md")
if ".claude/skills/idea/SKILL.md" not in tracked() or "(.claude/skills/idea/SKILL.md)" not in agents:
    fail("AGENTS.md must link to the tracked idea workflow, .claude/skills/idea/SKILL.md")
for path in workflows:
    name = Path(path).name
    if f"actions/workflows/{name}/badge.svg" not in readme:
        fail(f"README.md has no status badge for {path}")
for path in tracked():
    if path.startswith(("scripts/", ".githooks/", ".github/workflows/")) and Path(path).name not in agents:
        fail(f"{path} is not described in AGENTS.md")
for path in [p for p in tracked() if p.endswith(".md")]:
    for target in re.findall(r"\]\(([^)#\s]+)(?:#[^)]*)?\)", read(path)):
        if re.match(r"[a-z]+:", target):
            continue
        if not (ROOT / path).parent.joinpath(target).resolve().exists():
            fail(f"{path} links to a missing file: {target}")

# 6b. CHANGELOG.md (Keep a Changelog + SemVer) drives release notes; release.yml
# refuses a tag without its section, so keep the shape machine-checkable.
changelog = read("CHANGELOG.md") if (ROOT / "CHANGELOG.md").is_file() else ""
headings = re.findall(r"^## \[([^\]]+)\](.*)$", changelog, re.M)
if not headings or headings[0] != ("Unreleased", ""):
    fail("CHANGELOG.md must start its versions with a bare '## [Unreleased]' heading")
versions = []
for name, rest in headings[1:]:
    if not re.fullmatch(r"\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?", name) or not re.fullmatch(r" - \d{4}-\d{2}-\d{2}", rest):
        fail(f"CHANGELOG.md heading must be '## [X.Y.Z] - YYYY-MM-DD': {name}{rest}")
        continue
    versions.append(tuple(int(n) for n in name.split("-")[0].split(".")))
if versions != sorted(versions, reverse=True) or len(set(versions)) != len(versions):
    fail("CHANGELOG.md versions must be unique and newest first")
for name, _ in headings:
    if not re.search(r"^\[" + re.escape(name) + r"\]: https://", changelog, re.M):
        fail(f"CHANGELOG.md has no comparison link for [{name}]")
for doc in ("docs/GOALS.md", "docs/ROADMAP.md"):
    if doc not in tracked() or any(f"({doc})" not in text for text in (agents, readme)):
        fail(f"README.md and AGENTS.md must link to the tracked {doc}")
if "scripts/test_prepare_release.py" not in testing or "scripts/prepare_release.py" not in agents:
    fail("document release preparation and its offline tests")
if "scripts/pr_flow.py" not in agents or "scripts/test_pr_flow.py" not in testing:
    fail("document the reviewed delivery flow and offline tests")
if "CHANGELOG.md" not in readme or "CHANGELOG.md" not in agents:
    fail("README.md and AGENTS.md must point to CHANGELOG.md")

# 7. Public-repo hygiene: no secrets, credentials, binaries or large files.
forbidden_names = re.compile(
    r"(^|/)(\.env(\.(?!example$)[^/]*)?|\.envrc|credentials\.json|tokens\.json|client\.json|id_(rsa|ecdsa|ed25519)\S*)$"
    r"|\.(pem|key|p12|pfx|kdbx|keystore|secret|token|log)$|(^|/)agent-fileserver$")
secret_patterns = re.compile(
    r"-----BEGIN [A-Z ]*PRIVATE KEY-----|ghp_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,}"
    r"|sk-(ant-)?[A-Za-z0-9_-]{30,}|AKIA[0-9A-Z]{16}|xox[baprs]-[A-Za-z0-9-]{10,}")
binary_magic = (b"\x7fELF", b"MZ", b"\xcf\xfa\xed\xfe", b"\xfe\xed\xfa\xcf", b"\xca\xfe\xba\xbe")
for path in tracked():
    full = ROOT / path
    if not full.is_file():
        continue
    if forbidden_names.search(path):
        fail(f"forbidden file is tracked: {path}")
    data = full.read_bytes()
    if len(data) > 1 << 20:
        fail(f"file over 1 MiB is tracked: {path}")
    if data.startswith(binary_magic):
        fail(f"executable binary is tracked: {path}")
    if path != "scripts/check_consistency.py" and secret_patterns.search(data.decode("utf-8", "replace")):
        fail(f"possible secret in tracked file: {path}")
ignored = subprocess.run(["git", "ls-files", "-ci", "--exclude-standard"], cwd=ROOT,
                         capture_output=True, text=True, check=True).stdout.split()
for path in ignored:
    fail(f"file matches .gitignore but is tracked: {path}")

if failures:
    print("\n".join("FAIL: " + f for f in failures))
    sys.exit(1)
print(f"PASS: {len(tools)} MCP tools in generated references and test sources; docs, CI, container hardening and repo hygiene consistent")
