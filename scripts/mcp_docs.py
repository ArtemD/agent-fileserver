#!/usr/bin/env python3
"""Render public facts from an unconfigured, in-process MCP server, and compare
the publishing skill with them."""

import argparse
import difflib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]
# Human-written summaries in task order, not fragments of the long SDK instructions.
GUIDE = {
    "server_info": "Check identity, limits, expiry defaults and free disk space",
    "list_releases": "List recent releases with totals, expiry and expired releases; says when the list is incomplete",
    "release_info": "Inspect one release",
    "list_visits": "See when and how often a release was opened",
    "publish_files": "Publish a few UTF-8 or base64 files",
    "publish_archive": "Unpack a base64 ZIP, tar or tar.gz on the server",
    "begin_upload": "Get a one-time ticket and a curl command for a large file or archive",
    "upload_from_computer": "Pick a local file in the chat panel; without MCP Apps use `begin_upload`",
    "set_expiry": "Change when a release expires (0: never) and whether it is then kept or deleted",
    "download_release": "Download a small release as inline base64",
    "set_password": "Set a visitor password (username `viewer`)",
    "reset_password": "Generate a new visitor password and return it once",
    "remove_password": "Make a protected release public",
    "delete_release": "Permanently delete a release",
    "set_front_page": "Admin keys: choose where the domain's `/` sends visitors",
    "set_favicon": "Admin keys: set or remove the domain's `/favicon.ico`",
    "set_comments": "Turn visitor comments of a password-protected release on or off",
    "list_comments": "Read visitors' comments and replies, page by page",
    "reply_comment": "Reply to a comment; visitors see it",
    "resolve_comment": "Mark a comment resolved or open again",
    "delete_comment": "Permanently delete a comment with its replies and screenshots",
    "comment_screenshot": "Look at the screenshot attached to a comment",
}
SKILL = "skills/publish-release/SKILL.md"
LABEL = "optional text without a trap; the skill says that updates keep it"
# Tools, and arguments as "tool.argument", that the skill leaves out on purpose, each
# with the reason. A reason holds for that one tool only. Before adding one, ask what
# an agent that follows only the skill would get wrong.
SKILL_OMITS = {
    "reset_password": "a variant of set_password; its description is enough",
    "remove_password": "only on request; its description warns that the release becomes public",
    "set_front_page": "domain administration, not publishing",
    "set_favicon": "domain administration, not publishing",
    "publish_archive.archive_base64": "the schema explains the encoding",
    "begin_upload.size": "the schema explains how to get it",
    "begin_upload.sha256": "the schema explains how to get it",
    "begin_upload.label": LABEL,
    "publish_archive.label": LABEL,
    "publish_files.label": LABEL,
    "upload_from_computer.label": LABEL,
    "list_visits.limit": "only how many visits it returns",
    "list_comments.limit": "only how many threads one page returns",
    "reply_comment.text": "the reply itself; the schema gives its length",
}
# Every other name the skill puts in a code span: result fields and fixed values.
SKILL_TERMS = {
    "bytes", "comments_status", "default_after_expiry", "default_comments", "delete",
    "expires_at", "hint", "id", "incomplete", "keep", "next_cursor", "node_modules", "notice",
    "pages_without_comments", "protected", "updated_at", "viewer",
}


def export():
    with tempfile.TemporaryDirectory() as folder:
        subprocess.run(["go", "test", "-count=1", "-run", "^TestMCPDocumentation$", "."],
                       cwd=ROOT, env=dict(os.environ, FSERVER_TEST_DOCS_DIR=folder), check=True)
        contract = Path(folder) / "contract.json"
        if not contract.is_file():
            raise ValueError("TestMCPDocumentation did not export contract.json; check the Go test name")
        data = json.loads(contract.read_bytes())
    source = "".join(p.read_text(encoding="utf-8") for p in sorted(ROOT.glob("*.go")) if not p.name.endswith("_test.go"))
    data["quoted"] = sorted(set(re.findall(r'"([a-z][a-z0-9_]*)[",]', source)))
    return data


def check_skill(root, data):
    """Each tool and argument is in the skill or left out on purpose; the skill has no unknown name."""
    skill = (root / SKILL).read_text(encoding="utf-8")
    text = re.sub(r"^ *(```|~~~).*?^ *\1", "", skill, flags=re.M | re.S)
    named = set()
    for span in re.findall(r"`([^`]+)`", text):
        # A name counts only alone (`spa`) or as a JSON key (`"spa": true`), not inside `index.html`.
        named.update(re.findall(r'^[a-z][a-z0-9_]*$|(?<=")[a-z][a-z0-9_]*(?="\s*:)', span))
    tools = {t["Name"]: set(t["InputSchema"].get("properties", {})) for t in data["tools"]}
    arguments = {f"{tool}.{field}": field for tool, fields in tools.items() if tool in named for field in fields}
    wanted = {tool: tool for tool in tools} | arguments
    problems = [f"name `{name}` ({key}) or add {key} to SKILL_OMITS in scripts/mcp_docs.py with a reason"
                for key, name in sorted(wanted.items()) if name not in named and key not in SKILL_OMITS]
    inputs = tools.keys() | set().union(*tools.values())
    problems += [f"`{name}` is no tool or argument; correct it, or add a result field or value to SKILL_TERMS"
                 for name in sorted(named - inputs - SKILL_TERMS)]
    problems += [f"remove {name} from SKILL_TERMS: "
                 + ("the Go code no longer has it" if name in named else "the skill does not name it")
                 for name in sorted(SKILL_TERMS) if name not in named or name not in data["quoted"]]
    problems += [f"remove {key} from SKILL_OMITS in scripts/mcp_docs.py: "
                 + ("the skill names it" if key in wanted else "it no longer exists or its tool is not in the skill")
                 for key in sorted(SKILL_OMITS) if key not in wanted or wanted[key] in named]
    problems += [f"give a reason for {key} in SKILL_OMITS" for key, reason in SKILL_OMITS.items() if not reason.strip()]
    if f"(up to {size(data['download'])})" not in " ".join(skill.split()):
        problems.append(f"say that download_release returns (up to {size(data['download'])})")
    if problems:
        raise ValueError(f"{SKILL} is out of step with the MCP tools: " + "; ".join(problems))


def check_defaults(root, info):
    upload = info["Upload"]
    compose = (root / "compose.yaml").read_text()
    example = (root / ".env.example").read_text()
    for key, value in {
        "FSERVER_MAX_UPLOAD_BYTES": upload["max_bytes"],
        "FSERVER_MAX_EXTRACT_BYTES": upload["max_extract_bytes"],
        "FSERVER_MAX_ENTRIES": upload["max_entries"],
        "FSERVER_DEFAULT_EXPIRY_DAYS": info["default_expiry_days"],
        "FSERVER_AFTER_EXPIRY": info["default_after_expiry"],
        # Compose and the service spell booleans in lower case.
        "FSERVER_COMMENTS": str(info["default_comments"]).lower(),
        "FSERVER_RECORD_VISITS": str(info["visits"]["recording"]).lower(),
        "FSERVER_COUNTRY_SOURCE": info["visits"]["country"]["source"],
    }.items():
        # Both the API and Caddy receive the upload cap.
        count = 2 if key == "FSERVER_MAX_UPLOAD_BYTES" else 1
        lines = re.findall(rf"^ +{key}:.*$", compose, re.M)
        expected = key + ": $" + f"{{{key}:-{value}}}"
        if [line.strip() for line in lines] != [expected] * count:
            raise ValueError(f"compose.yaml: expected {count} default(s) for {key}={value}")
        if re.findall(rf"^#? *{key}=.*$", example, re.M) != [f"# {key}={value}"]:
            raise ValueError(f".env.example: expected # {key}={value}")


def size(n):
    for unit in ("B", "KiB", "MiB", "GiB"):
        if n % 1024 or unit == "GiB":
            return f"{n:,} {unit}"
        n //= 1024


def duration(seconds):
    if seconds % 60:
        return f"{seconds} seconds"
    return f"{seconds // 60} minutes"


def limits(data):
    inline, upload = data["info"]["Limits"], data["info"]["Upload"]
    days = data["info"]["default_expiry_days"]
    expiry = f"{days} days" if days else "Never"
    after = {"keep": "Kept", "delete": "Deleted"}[data["info"]["default_after_expiry"]]
    comments, on = data["info"]["comments"], "On" if data["info"]["default_comments"] else "Off"
    return f"""| Default | Value |
|---|---|
| New release expiry | {expiry} |
| Files after expiry | {after} |
| Inline publishing | {size(inline['max_upload_bytes'])} input, {size(inline['max_extract_bytes'])} extracted, {inline['max_entries']:,} objects |
| Ticket upload | {size(upload['max_bytes'])} input, {size(upload['max_extract_bytes'])} extracted, {upload['max_entries']:,} objects |
| Ticket lifetime | {duration(upload['ticket_seconds'])} |
| Publishes per key across both paths | {inline['publish_limit']} per {duration(inline['publish_window_seconds'])} |
| Inline download | {size(data['download'])} before base64 encoding |
| Release list | Newest {data['list']:,} releases |
| Comments on new password-protected releases | {on} |
| Comments per release | {comments['max_comments']:,} comments and replies, {comments['max_screenshots']:,} screenshots |
| Comment length | {comments['max_text_characters']:,} characters, name {comments['max_name_characters']:,} |
| Comment screenshot | {size(comments['max_screenshot_bytes'])}, {comments['max_screenshot_side_pixels']:,} pixels a side |"""


def arguments(name, schema):
    fields = schema.get("properties")
    required = set(schema.get("required", []))
    if not isinstance(fields, dict) or not required.issubset(fields):
        raise ValueError(f"{name}: expected properties for all required arguments")
    for key, field in fields.items():
        if not isinstance(field.get("type"), str):
            raise ValueError(f"{name}.{key}: expected one type; extend the argument renderer for this schema")

    def cell(names):
        return ", ".join(f"`{name}` ({fields[name]['type']})" for name in sorted(names)) or "—"

    return f"{cell(required)} | {cell(fields.keys() - required)}"


def replace_block(text, name, table):
    start = f"<!-- BEGIN generated:{name} -->"
    end = f"<!-- END generated:{name} -->"
    if text.count(start) != 1 or text.count(end) != 1 or text.index(start) >= text.index(end):
        raise ValueError(f"expected exactly one ordered {name} marker pair")
    before, body = text.split(start)
    old, after = body.split(end)
    if "<!--" in old or not old.startswith("\n") or not old.endswith("\n"):
        raise ValueError(f"invalid or nested {name} block")
    return before + start + "\n\n" + table + "\n\n" + end + after


def sync(root, data, write=False):
    check_defaults(root, data["info"])
    tools = {t["Name"]: t["InputSchema"] for t in data["tools"]}
    if len(tools) != len(data["tools"]):
        raise ValueError("duplicate tool name in tools/list")
    if tools.keys() != GUIDE.keys():
        raise ValueError(f"update GUIDE in scripts/mcp_docs.py for: {sorted(tools.keys() ^ GUIDE.keys())}")
    guide = ["| Tool | Purpose |", "|---|---|"]
    reference = ["| Tool | Required | Optional |", "|---|---|---|"]
    for name, purpose in GUIDE.items():
        guide.append(f"| `{name}` | {purpose} |")
        reference.append(f"| `{name}` | {arguments(name, tools[name])} |")
    changes = {}
    for path, table in [("README.md", guide), ("docs/MCP.md", reference)]:
        file = root / path
        original = file.read_bytes().decode()
        try:
            updated = replace_block(original, "tools", "\n".join(table))
            updated = replace_block(updated, "limits", limits(data))
        except ValueError as exc:
            raise ValueError(f"{path}: {exc}") from exc
        if original != updated:
            changes[file] = updated
            if not write:
                print("".join(difflib.unified_diff(original.splitlines(True), updated.splitlines(True), path, path)))
    if changes and not write:
        raise ValueError("stale MCP documentation; run make docs and review the diff")
    for file, updated in changes.items():
        file.write_bytes(updated.encode())


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--write", action="store_true", help="refresh the marked tables instead of checking")
    args = parser.parse_args(argv)
    try:
        contract = export()
        sync(ROOT, contract, args.write)
        check_skill(ROOT, contract)
    except (ValueError, OSError, subprocess.CalledProcessError) as exc:
        raise SystemExit(str(exc))


if __name__ == "__main__":
    main()
