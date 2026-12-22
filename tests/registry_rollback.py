#!/usr/bin/env python3
"""Roll data back to released versions: a key registry with an admin key (#109)
and a release that takes visitor comments (#113), with retries of a publish
across v0.15.0 in both directions.

Run: make rollback-test, or
python3 tests/registry_rollback.py OLD_V0_12_0 OLD_V0_13_0 OLD_V0_15_0
The arguments are binaries built from those tags, outside the repository; without
arguments, FSERVER_TEST_V0_12_0, FSERVER_TEST_V0_13_0 and FSERVER_TEST_V0_15_0
name them.
FSERVER_TEST_NEW names the new binary; unset, it is built from this checkout.
Everything happens in a temporary data directory, over private Unix sockets; no
Docker and no installed service. Keys are only in 0600 files and pipes, never in
arguments or output. Request bodies reach curl on its standard input.
"""

import base64
import contextlib
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parent.parent
TAGS = ("v0.12.0", "v0.13.0")
COMMENTS_TAG = "v0.15.0"  # without visitor comments; v0.16.0 stores the same
PAGE = "<!doctype html><title>Rollback fixture</title><p>Comment on me.</p>"
TAG = '<script src="/_fserver-comments.js" defer></script>'
KEY = re.compile(r"[A-Za-z0-9_-]{43}\Z")


def check(condition, message):
    """Messages are constant stages, never output or credentials."""
    if not condition:
        raise SystemExit("registry rollback check failed: " + message)


class Data:
    """One temporary data directory, used by one binary after another."""

    def __init__(self, work):
        self.work = work
        self.env = dict(os.environ, FSERVER_ROOT=str(work / "data"), FSERVER_BASE_URL="https://files.example.com",
                        FSERVER_TOKEN_FILE=str(work / "data" / "credentials" / "tokens.json"))
        (work / "data").mkdir(mode=0o700)
        self.keys = {}

    def run(self, binary, *args):
        result = subprocess.run([binary, "token", *args], env=self.env, capture_output=True, text=True, timeout=30)
        check(result.returncode == 0, "%s: token %s failed" % (Path(binary).name, args[0]))
        return result.stdout

    def create(self, binary, label, account, level=None):
        key = self.run(binary, "create", "--label", label, "--account", account,
                       *(["--level", level] if level else [])).strip()
        check(KEY.fullmatch(key), "unexpected key output")
        self.keys[label] = key

    def rows(self, binary):
        return {row["label"]: row for row in json.loads(self.run(binary, "list"))}

    @contextlib.contextmanager
    def running(self, binary):
        """The service of this binary, answering on the yielded socket."""
        socket = self.work / "api.sock"
        with tempfile.TemporaryFile() as log:
            service = subprocess.Popen([binary, "serve", "--socket", str(socket)], env=self.env,
                                       stdout=log, stderr=log)
            try:
                deadline = time.monotonic() + 30
                while subprocess.run([binary, "healthcheck", "--socket", str(socket)], env=self.env,
                                     capture_output=True, timeout=10).returncode != 0:
                    check(service.poll() is None and time.monotonic() < deadline, "the service did not start")
                    time.sleep(0.1)
                yield socket
            finally:
                service.terminate()
                service.wait(timeout=30)

    def served(self, binary, expected):
        """Start the service of this binary and ask it who each key is. expected
        maps a label to None (refused) or the level, None in old versions."""
        with self.running(binary) as socket:
            return {label: self.who(socket, label) for label in expected}

    def request(self, socket, path, headers, data=None):
        """One request to the service: status, response headers and body."""
        sent, received = self.work / "headers", self.work / "response-headers"
        sent.unlink(missing_ok=True)
        with os.fdopen(os.open(sent, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as out:
            out.write("".join(name + ": " + value + "\n" for name, value in headers.items()))
        result = subprocess.run(["curl", "-q", "--silent", "--max-time", "20", "--unix-socket", str(socket),
                                 "--header", "@" + str(sent), "--dump-header", str(received),
                                 *(["--data-binary", "@-"] if data is not None else []),
                                 "--write-out", "\n%{http_code}", "http://localhost" + path],
                                input=data, capture_output=True, text=True, timeout=30)
        sent.unlink()
        check(result.returncode == 0, "request to the service failed")
        body, _, status = result.stdout.rpartition("\n")
        answered = {name.lower(): value for name, _, value in
                    (line.partition(": ") for line in received.read_text().splitlines()) if value}
        received.unlink()
        return status, answered, body

    def tool(self, socket, label, name, arguments):
        status, _, body = self.request(socket, "/mcp", {
            "Authorization": "Bearer " + self.keys[label], "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-06-18"},
            json.dumps({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                        "params": {"name": name, "arguments": arguments}}))
        if status == "401":
            return None
        check(status == "200", name + " failed")
        result = json.loads(body)["result"]
        check(not result.get("isError"), name + " was refused")
        return json.loads(result["content"][0]["text"])

    def who(self, socket, label):
        info = self.tool(socket, label, "server_info", {})
        if info is None:
            return None
        check(info["agent"] == label, "another identity answered")
        return info.get("level", "none")


def roll_back(new, old, tag, work):
    data = Data(work)
    data.create(new, "user", "owner")
    data.create(new, "admin", "owner", "admin")
    data.create(new, "admin-lost", "owner", "admin")
    data.create(new, "other", "team")

    # Rolled back: every key is listed as active and authenticates.
    rows = data.rows(old)
    check(set(rows) == {"user", "admin", "admin-lost", "other"}
          and all(row["status"] == "active" for row in rows.values()), tag + " does not list every key as active")
    check(all("level" not in row for row in rows.values()), tag + " is not an older binary")
    labels = list(data.keys)
    check(data.served(old, labels) == dict.fromkeys(labels, "none"), tag + " does not authenticate every key")
    data.create(old, "later", "owner")
    data.create(old, "short", "owner")
    data.run(old, "revoke", "short")
    data.run(old, "revoke", "admin-lost")

    # Upgraded again: the admin level is back and the revocation holds, also
    # after another admin creation rewrites the admin key file.
    expected = {"user": ("active", "user"), "admin": ("active", "admin"), "admin-lost": ("revoked", "admin"),
                "other": ("active", "user"), "later": ("active", "user"), "short": ("revoked", "user")}
    for step in ("upgrade", "new admin key"):
        rows = data.rows(new)
        check({label: (row["status"], row["level"]) for label, row in rows.items()} == expected,
              "keys differ after " + step)
        served = {label: level if status == "active" else None for label, (status, level) in expected.items()}
        check(data.served(new, served) == served, "authentication differs after " + step)
        if step == "upgrade":
            data.create(new, "admin-again", "owner", "admin")
            expected["admin-again"] = ("active", "admin")
    print("PASS %s: reads the registry, creates and revokes; levels and revocations survive the return" % tag)


def roll_back_comments(new, old, work):
    data = Data(work)
    data.create(new, "user", "owner")
    password = secrets.token_urlsafe(18)
    viewer = {"Authorization": "Basic " + base64.b64encode(("viewer:" + password).encode()).decode()}
    stored = work / "data" / "comments"

    def snapshot():
        return {str(path.relative_to(stored)): (path.stat().st_mode, path.read_bytes() if path.is_file() else None)
                for path in [stored, *stored.rglob("*")]}

    def page(socket, token):
        """What Caddy would serve: the file below the content root the service names."""
        status, headers, _ = data.request(socket, "/_internal/authorize",
                                          {**viewer, "X-Forwarded-Uri": "/" + token + "/index.html"})
        check(status == "204", "a visitor with the password was refused")
        root = headers["x-fserver-content-root"]
        return (work / "data" / "public" / root / token / "index.html").read_text()

    def comments(socket, token):
        status, _, body = data.request(socket, "/" + token + "/_fserver-comments", viewer)
        check(status == "200", "the comments were not served")
        return json.loads(body)["comments"]

    with data.running(new) as socket:
        token = data.tool(socket, "user", "publish_files", {
            "idempotency_key": secrets.token_urlsafe(24), "password": password, "comments": True,
            "files": [{"path": "index.html", "text": PAGE}]})["token"]
        status, _, _ = data.request(socket, "/" + token + "/_fserver-comments",
                                    {**viewer, "Content-Type": "application/json", "X-Fserver-Comment": "1"},
                                    json.dumps({"id": secrets.token_urlsafe(16), "name": "Visitor",
                                                "text": "Kept across a rollback.", "page": "index.html"}))
        check(status == "201", "a comment was refused")
        written = comments(socket, token)
        check(page(socket, token) == PAGE + TAG, "the new release does not serve the commented page")
    before = snapshot()

    with data.running(old) as socket:
        check(page(socket, token) == PAGE, COMMENTS_TAG + " does not serve the original page")
        info = data.tool(socket, "user", "release_info", {"token": token})
        listed = data.tool(socket, "user", "list_releases", {})
        check(info.get("protected") is True and "comments_status" not in info and not listed.get("incomplete")
              and [item["token"] for item in listed["releases"]] == [token],
              COMMENTS_TAG + " cannot read a release that takes comments")
    check(snapshot() == before, COMMENTS_TAG + " changed the stored comments")

    with data.running(new) as socket:
        check(page(socket, token) == PAGE + TAG and comments(socket, token) == written,
              "the comments did not return after the upgrade")
    check(snapshot() == before, "the upgrade changed the stored comments")
    print("PASS %s: serves the original pages and leaves the comments alone; they return with this version"
          % COMMENTS_TAG)


def retry_across(new, old, work):
    """A publish repeated on the other version answers from its record. Neither
    call names comments, so this version turns them on and the older knows none."""
    data = Data(work)
    data.create(new, "user", "owner")
    tokens = []
    for first, second in ((old, new), (new, old)):
        arguments = {"idempotency_key": secrets.token_urlsafe(24), "password": secrets.token_urlsafe(18),
                     "files": [{"path": "index.html", "text": PAGE}]}
        with data.running(first) as socket:
            token = data.tool(socket, "user", "publish_files", arguments)["token"]
        with data.running(second) as socket:
            check(data.tool(socket, "user", "publish_files", arguments)["token"] == token,
                  "a repeated publish made another release")
            tokens.append(token)
            listed = data.tool(socket, "user", "list_releases", {})
            check(sorted(item["token"] for item in listed["releases"]) == sorted(tokens),
                  "a repeated publish left another number of releases")
    print("PASS %s: a publish repeated on the other version answers with the same release, both ways" % COMMENTS_TAG)


def main():
    tags = (*TAGS, COMMENTS_TAG)
    old = sys.argv[1:] or [os.environ.get("FSERVER_TEST_" + tag.upper().replace(".", "_"), "") for tag in tags]
    check(len(old) == len(tags) and all(os.path.isfile(path) and os.access(path, os.X_OK) for path in old),
          "give the v0.12.0, v0.13.0 and v0.15.0 binaries (see the module docstring)")
    old = [os.path.abspath(path) for path in old]
    with tempfile.TemporaryDirectory(prefix="fs-rollback-") as folder:
        work = Path(folder)
        new = os.environ.get("FSERVER_TEST_NEW")
        if not new:
            new = str(work / "agent-fileserver-new")
            build = subprocess.run(["go", "build", "-o", new, "."], cwd=ROOT, timeout=600)
            check(build.returncode == 0, "could not build the new binary")
        for index, (tag, binary) in enumerate(zip(TAGS, old)):
            (work / str(index)).mkdir()
            roll_back(os.path.abspath(new), binary, tag, work / str(index))
        (work / "comments").mkdir()
        roll_back_comments(os.path.abspath(new), old[-1], work / "comments")
        (work / "retry").mkdir()
        retry_across(os.path.abspath(new), old[-1], work / "retry")


if __name__ == "__main__":
    main()
