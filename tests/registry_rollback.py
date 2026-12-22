#!/usr/bin/env python3
"""Roll a key registry with an admin key back to released versions (#109).

Run: make rollback-test, or
python3 tests/registry_rollback.py OLD_V0_12_0 OLD_V0_13_0
The arguments are binaries built from those tags, outside the repository; without
arguments, FSERVER_TEST_V0_12_0 and FSERVER_TEST_V0_13_0 name them.
FSERVER_TEST_NEW names the new binary; unset, it is built from this checkout.
Everything happens in a temporary data directory, over private Unix sockets; no
Docker and no installed service. Keys are only in 0600 files and pipes, never in
arguments or output.
"""

import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parent.parent
TAGS = ("v0.12.0", "v0.13.0")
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

    def served(self, binary, expected):
        """Start the service of this binary and ask it who each key is. expected
        maps a label to None (refused) or the level, None in old versions."""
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
                return {label: self.who(socket, label) for label in expected}
            finally:
                service.terminate()
                service.wait(timeout=30)

    def who(self, socket, label):
        headers = self.work / "headers"
        headers.unlink(missing_ok=True)
        with os.fdopen(os.open(headers, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as out:
            out.write("Authorization: Bearer " + self.keys[label] + "\nContent-Type: application/json\n"
                      "Accept: application/json, text/event-stream\nMCP-Protocol-Version: 2025-06-18\n")
        message = json.dumps({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                              "params": {"name": "server_info", "arguments": {}}})
        result = subprocess.run(["curl", "-q", "--silent", "--max-time", "20", "--unix-socket", str(socket),
                                 "--header", "@" + str(headers), "--data-binary", message,
                                 "--write-out", "\n%{http_code}", "http://localhost/mcp"],
                                capture_output=True, text=True, timeout=30)
        headers.unlink()
        check(result.returncode == 0, "request to the service failed")
        body, _, status = result.stdout.rpartition("\n")
        if status == "401":
            return None
        check(status == "200", "server_info failed")
        info = json.loads(json.loads(body)["result"]["content"][0]["text"])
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


def main():
    old = sys.argv[1:] or [os.environ.get("FSERVER_TEST_" + tag.upper().replace(".", "_"), "") for tag in TAGS]
    check(len(old) == len(TAGS) and all(os.path.isfile(path) and os.access(path, os.X_OK) for path in old),
          "give the v0.12.0 and v0.13.0 binaries (see the module docstring)")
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


if __name__ == "__main__":
    main()
