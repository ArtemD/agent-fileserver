#!/usr/bin/env python3
"""Check the running compose stack's isolation and crash recovery; no secrets
printed, no public writes. It restarts the api service once.

Run from the repository root against your own stack: python3 tests/container_sandbox.py
Knob: FSERVER_TEST_COMPOSE (shlex-split compose command, default `docker compose`).
"""

import json
import os
import shlex
import subprocess
import time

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
subprocess.run([*COMPOSE, "restart", "api"], check=True, capture_output=True)
deadline = time.monotonic() + 60
while run_in("api", f"agent-fileserver healthcheck --socket {SOCKET}") != 0:
    assert time.monotonic() < deadline, "api did not come back after a restart"
    time.sleep(1)
assert run_in("api", " && ".join(f"test ! -e {p}" for p in LEFT.split())) == 0, "leftovers survived a restart"
assert run_in("api", f"test -f {KEPT} && rm {KEPT}") == 0, "a file the service does not own was removed"
print("PASS crash recovery: second service refused by the data lock, leftovers removed at restart")
