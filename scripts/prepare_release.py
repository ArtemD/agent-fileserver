"""Preview the next changelog section. Never commit, tag, push or publish."""

import argparse
from datetime import date, datetime, timezone
import difflib
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
URL = "https://github.com/ArtemD/agent-fileserver"
UNRELEASED = "## [Unreleased]"
VERSION = r"(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)"


def require(ok, message):
    if not ok:
        raise ValueError(message)


def parts(version):
    require(re.fullmatch(VERSION, version), "expected a version like 0.10.1 without v")
    return tuple(map(int, version.split(".")))


def prepare(text, install, tags, version, day):
    requested = parts(version)
    headings = list(re.finditer(r"^## .*$", text, re.M))
    require(len(headings) >= 2 and headings[0][0] == UNRELEASED, "expected Unreleased first")
    notes = text[headings[0].end():headings[1].start()]
    require(re.search(r"^- \S", notes, re.M), "no entries under Unreleased")
    releases = []
    for heading in headings[1:]:
        match = re.fullmatch(rf"## \[({VERSION})\] - ([0-9]{{4}}-[0-9]{{2}}-[0-9]{{2}})", heading[0])
        require(match, "malformed or duplicate release heading")
        releases.append(match[1])
        require(date.fromisoformat(match[2]) <= day, "release date precedes existing notes")
    latest = releases[0]
    numbers = list(map(parts, releases))
    require(numbers == sorted(set(numbers), reverse=True), "expected distinct releases, newest first")
    require("v" + version not in tags, "tag already exists")
    tagged = [parts(t[1:]) for t in tags if re.fullmatch("v" + VERSION, t)]
    require(tagged and max(tagged) == numbers[0], "fetch tags and reconcile the latest changelog version")
    major, minor, patch = numbers[0]
    require(requested in ((major, minor, patch + 1), (major, minor + 1, 0)),
            "choose the next patch or minor version")
    for note in re.findall(r"^\*\*Upgrading to the release with .*$", install, re.M):
        match = re.search(rf"\(({VERSION})\):\*\*", note)
        require(match and match[1] in releases + [version], "check the upgrade note version in docs/INSTALL.md")

    old = f"[Unreleased]: {URL}/compare/v{latest}...HEAD"
    links = [old]
    for current, previous in zip(releases, releases[1:]):
        links.append(f"[{current}]: {URL}/compare/v{previous}...v{current}")
    links.append(f"[{releases[-1]}]: {URL}/releases/tag/v{releases[-1]}")
    require(text.endswith("\n".join(links) + "\n") and
            len(re.findall(r"^\[[^\]]+\]:", text, re.M)) == len(links), "check changelog comparison links")
    new = f"[Unreleased]: {URL}/compare/v{version}...HEAD\n[{version}]: {URL}/compare/v{latest}...v{version}"
    pos = headings[0].end()
    return text[:pos] + f"\n\n## [{version}] - {day.isoformat()}" + text[pos:].replace(old, new, 1)


def run(root, tags, version, day, write=False):
    path = root / "CHANGELOG.md"
    require(not path.is_symlink(), "expected a regular changelog")
    original = path.read_bytes().decode()
    updated = prepare(original, (root / "docs/INSTALL.md").read_text(), tags, version, day)
    print("".join(difflib.unified_diff(original.splitlines(True), updated.splitlines(True), path.name, path.name)))
    if write:
        path.write_bytes(updated.encode())


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True)
    parser.add_argument("--date", type=date.fromisoformat, default=datetime.now(timezone.utc).date())
    parser.add_argument("--write", action="store_true", help="apply the preview to CHANGELOG.md only")
    args = parser.parse_args()
    try:
        tags = subprocess.check_output(["git", "tag", "--list", "v*"], cwd=ROOT, text=True).splitlines()
        run(ROOT, tags, args.version, args.date, args.write)
    except (ValueError, OSError, subprocess.SubprocessError) as exc:
        sys.exit(f"Release preparation refused: {exc}")
