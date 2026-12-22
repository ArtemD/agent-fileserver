#!/usr/bin/env python3
"""Check the running compose stack's isolation and crash recovery; no secrets
printed. It restarts the api service once. It publishes fixture releases under a
fixture key and deletes them again: one takes a comment with a screenshot, to
see that the stored comments are private to the service, and with visit
recording on another sees that its visit survives that restart.

Run from the repository root against your own stack: python3 tests/container_sandbox.py
Knobs: FSERVER_TEST_COMPOSE (shlex-split compose command, default `docker compose`),
FSERVER_TEST_BASE, FSERVER_TEST_RESOLVE and FSERVER_TEST_ADMIN (mcp_fixture.py).
"""

import base64
import json
import os
from pathlib import Path
import secrets
import shlex
import struct
import subprocess
import tempfile
import time
import zlib

from mcp_fixture import MCPFixture

BASE = os.environ.get("FSERVER_TEST_BASE", "http://localhost:8000").rstrip("/")
RESOLVE = os.environ.get("FSERVER_TEST_RESOLVE")
COMPOSE = shlex.split(os.environ.get("FSERVER_TEST_COMPOSE", "docker compose"))


def container(service):
    cid = subprocess.check_output([*COMPOSE, "ps", "-q", service], text=True).strip()
    assert cid, f"{service} is not running"
    return json.loads(subprocess.check_output(["docker", "inspect", cid], text=True))[0]


def run_in(service, script):
    """Run a shell snippet inside a running service; return its exit status."""
    return subprocess.run([*COMPOSE, "exec", "-T", service, "sh", "-c", script],
                          capture_output=True).returncode


def mounts(info):
    return {m["Destination"]: m for m in info["Mounts"]}


for service, user in (("api", "10001:10001"), ("caddy", "10002:10002")):
    info = container(service)
    host = info["HostConfig"]
    assert info["Config"]["User"] == user, (service, "must run as", user)
    assert host["ReadonlyRootfs"] is True, (service, "root filesystem must be read-only")
    assert host["CapDrop"] == ["ALL"], (service, "must drop all capabilities")
    assert "no-new-privileges:true" in host["SecurityOpt"], (service, "no-new-privileges")
    assert not host["Privileged"], (service, "must not be privileged")
print("PASS both services: dedicated non-root UID, read-only root, all capabilities dropped, no-new-privileges")

api = container("api")
assert api["HostConfig"]["NetworkMode"] == "none", "API must have no network"
api_mounts = mounts(api)
assert api_mounts["/var/lib/agent-fileserver/credentials"]["RW"] is False, "key registry must be read-only for the API"
assert run_in("api", "touch /var/lib/agent-fileserver/credentials/probe") != 0, "API wrote to the key registry"
assert run_in("api", "wget -q -T 3 -O /dev/null http://1.1.1.1/") != 0, "API reached the network"
print("PASS API: no network at all, key registry read-only, cannot mint credentials")

caddy = container("caddy")
caddy_mounts = mounts(caddy)
assert caddy_mounts["/srv/public"]["RW"] is False, "Caddy must mount public bytes read-only"
for private in ("/var/lib/agent-fileserver", "/srv/credentials", "/srv/policies"):
    assert private not in caddy_mounts, ("Caddy must not mount private state", private)
assert run_in("caddy", "touch /srv/public/probe") != 0, "Caddy wrote to public bytes"
assert run_in("caddy", "ls /var/lib/agent-fileserver") != 0, "Caddy can see private state"
assert run_in("caddy", "test -S /run/agent-fileserver-api/http.sock") == 0, "Caddy cannot reach the API socket"
print("PASS Caddy: public bytes read-only, no private state mounted, API only via the private socket")

for service in ("api", "caddy"):
    state = container(service)["State"]
    assert state["Health"]["Status"] == "healthy", (service, "is not healthy")
    assert container(service)["HostConfig"]["RestartPolicy"]["Name"] == "unless-stopped", (service, "restart policy")
print("PASS both services healthy and restart automatically (unless-stopped)")

# A second service on the same data (another container) is refused by the lock
# and removes nothing; a restart then removes what a crash would have left.
DATA = "/var/lib/agent-fileserver"
SOCKET = "/run/agent-fileserver-api/http.sock"
LEFT = f"{DATA}/staging/release-1 {DATA}/staging/compress-1 {DATA}/incoming/api-upload-1"
KEPT = f"{DATA}/staging/sandbox-test-kept"
assert run_in("api", f"mkdir -p {DATA}/staging/release-1/sub && touch {DATA}/staging/release-1/sub/f "
                     f"{DATA}/staging/compress-1 {DATA}/incoming/api-upload-1 {KEPT} && "
                     f"chmod 0555 {DATA}/staging/release-1/sub {DATA}/staging/release-1") == 0
second = subprocess.run([*COMPOSE, "run", "--rm", "--no-deps", "-T", "admin", "serve", "--socket", "/tmp/second.sock"],
                        capture_output=True, text=True, timeout=120)
assert second.returncode != 0 and "another agent-fileserver service" in second.stderr, "a second service was not refused"
assert run_in("api", " && ".join(f"test -e {p}" for p in LEFT.split())) == 0, "the refused service removed files"


def curl(path, *args, headers=""):
    """Status of one request; headers go through a pipe, never an argument."""
    command = ["curl", "-q", "--silent", "--max-time", "20", "--path-as-is", "--output", os.devnull,
               "--write-out", "%{http_code}", "--header", "@-", *args]
    if RESOLVE:
        command += ["--resolve", RESOLVE]
    return subprocess.run([*command, BASE + path], input=headers, capture_output=True, text=True,
                          check=True).stdout


def chunk(kind, data):
    return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))


def stored_comments_are_private():
    """Visitors write these files: only the service reads them, and only its
    comment API, behind the release password, serves what is in them."""
    password = secrets.token_urlsafe(18)
    with tempfile.TemporaryDirectory(prefix="fserver-sandbox-") as work:
        page = Path(work) / "index.html"
        page.write_text("<!doctype html><title>Comment fixture</title>")
        token = fixture.publish(page, password=password, comments=True)["token"]
        picture = Path(work) / "screenshot.png"
        picture.write_bytes(b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", 1, 1, 8, 2, 0, 0, 0))
                            + chunk(b"IDAT", zlib.compress(bytes(4))) + chunk(b"IEND", b""))
        auth = "Authorization: Basic " + base64.b64encode(("viewer:" + password).encode()).decode() + "\n"
        write = auth + "X-Fserver-Comment: 1\n"
        api = f"/{token}/_fserver-comments"
        assert curl(api + "/screenshots", "--data-binary", "@" + str(picture),
                    headers=write + "Content-Type: image/png\n") == "201", "a screenshot was refused"
        # The id of the screenshot is the only file in the release's directory.
        names = subprocess.check_output(
            [*COMPOSE, "exec", "-T", "api", "ls", f"{DATA}/comments/{token}"], text=True).split()
        assert len(names) == 1 and names[0].endswith(".png"), "the screenshot was not stored"
        comment = Path(work) / "comment.json"
        comment.write_text(json.dumps({"id": secrets.token_urlsafe(16), "name": "Sandbox", "text": "Fixture",
                                       "page": "", "screenshot": names[0][:-len(".png")]}))
        assert curl(api, "--data-binary", "@" + str(comment),
                    headers=write + "Content-Type: application/json\n") == "201", "a comment was refused"
    for path, mode in ((f"{DATA}/comments", "700"), (f"{DATA}/comments/{token}.json", "600"),
                       (f"{DATA}/comments/{token}", "700"), (f"{DATA}/comments/{token}/{names[0]}", "600")):
        stat = subprocess.check_output([*COMPOSE, "exec", "-T", "api", "stat", "-c", "%a %u:%g", path],
                                       text=True).strip()
        assert stat == mode + " 10001:10001", ("stored comments must be private to the service", stat)
    assert run_in("caddy", f"ls {DATA}/comments || ls /srv/public/../comments") != 0, "Caddy can see comments"
    assert run_in("caddy", f"ls /srv/public/{token}/comments") != 0, "comments are among the public files"
    # Not over HTTP either, with the release password or without it.
    for path in ("/comments/", f"/comments/{token}.json", f"/comments/{token}/{names[0]}",
                 f"/{token}/comments/{token}.json", f"/{token}/../comments/{token}.json",
                 f"/{token}/%2e%2e/comments/{token}.json"):
        for headers in ("", auth):
            status = curl(path, headers=headers)
            assert status in ("401", "404"), ("stored comments are reachable over HTTP", status)
    fixture.delete(token)
    assert run_in("api", f"test ! -e {DATA}/comments/{token}.json && test ! -e {DATA}/comments/{token}") == 0, \
        "deleting a release left its comments"
    print("PASS comments: stored 0700/0600 for the service only, out of Caddy's reach, removed with the release")


def visits(token):
    return fixture.tool("list_visits", {"token": token})["total"]["visits"]


fixture = MCPFixture(BASE, RESOLVE, prefix="sandbox")
try:
    stored_comments_are_private()
    token = None
    if fixture.tool("server_info", {})["visits"]["recording"]:
        with tempfile.TemporaryDirectory(prefix="fserver-sandbox-") as work:
            page = Path(work) / "index.html"
            page.write_text("<!doctype html><title>Restart fixture</title>")
            token = fixture.publish(page)["token"]
        command = ["curl", "-q", "--silent", "--fail", "--max-time", "20", "--output", os.devnull,
                   "--user-agent", "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0",
                   "--header", "Sec-Fetch-Dest: document"]
        if RESOLVE:
            command += ["--resolve", RESOLVE]
        assert subprocess.run([*command, f"{BASE}/{token}/"], capture_output=True).returncode == 0, \
            "the fixture page could not be opened"
        deadline = time.monotonic() + 15
        while visits(token) != 1:
            assert time.monotonic() < deadline, "the visit was not counted"
            time.sleep(0.5)
    subprocess.run([*COMPOSE, "restart", "api"], check=True, capture_output=True)
    deadline = time.monotonic() + 60
    while run_in("api", f"agent-fileserver healthcheck --socket {SOCKET}") != 0:
        assert time.monotonic() < deadline, "api did not come back after a restart"
        time.sleep(1)
    if token:
        assert visits(token) == 1, "the visit did not survive a restart"
        print("PASS visits: a counted visit survived a restart")
finally:
    fixture.close()
assert run_in("api", " && ".join(f"test ! -e {p}" for p in LEFT.split())) == 0, "leftovers survived a restart"
assert run_in("api", f"test -f {KEPT} && rm {KEPT}") == 0, "a file the service does not own was removed"
print("PASS crash recovery: second service refused by the data lock, leftovers removed at restart")
