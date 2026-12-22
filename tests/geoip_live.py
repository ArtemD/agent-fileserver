#!/usr/bin/env python3
"""Enable the DB-IP country database on a running stack, check it, disable it.

Run from the repository root, only on a disposable test host:
FSERVER_DISPOSABLE_HOST=1 python3 tests/geoip_live.py
It seeds a synthetic database (tests/geoip_fixture.py) before the updater starts,
so nothing is requested from db-ip.com. It recreates the containers, overwrites
the geoip volume's database and leaves the default stack running.
Knobs: FSERVER_TEST_COMPOSE (shlex-split compose command, default `docker compose`),
FSERVER_TEST_BASE, FSERVER_TEST_RESOLVE and FSERVER_TEST_ADMIN (mcp_fixture.py).
"""

from datetime import datetime, timezone
import json
import os
from pathlib import Path
import secrets
import shlex
import subprocess
import tempfile
import time

import geoip_fixture
from mcp_fixture import MCPFixture

if os.environ.get("FSERVER_DISPOSABLE_HOST") != "1":
    raise SystemExit("tests/geoip_live.py recreates the stack: set FSERVER_DISPOSABLE_HOST=1 on a disposable test host")

BASE = os.environ.get("FSERVER_TEST_BASE", "http://localhost:8000").rstrip("/")
RESOLVE = os.environ.get("FSERVER_TEST_RESOLVE")
COMPOSE = shlex.split(os.environ.get("FSERVER_TEST_COMPOSE", "docker compose"))
GEOIP = [*COMPOSE, "--profile", "geoip"]
# The two .env lines, and their absence. Empty values beat a local .env.
ENABLED = dict(os.environ, COMPOSE_PROFILES="geoip", FSERVER_COUNTRY_SOURCE="dbip")
DEFAULTS = dict(os.environ, COMPOSE_PROFILES="", FSERVER_COUNTRY_SOURCE="")
BROWSER = "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0"


def compose(args, env=DEFAULTS, **kwargs):
    result = subprocess.run([*args], env=env, capture_output=True, timeout=600, **kwargs)
    assert result.returncode == 0, ("compose command failed", args[len(COMPOSE):],
                                    result.stderr.decode(errors="replace")[-2000:])
    return result.stdout.decode()


def up(env):
    compose([*COMPOSE, "up", "-d", "--build", "--wait", "--force-recreate"], env)


def disable():
    compose([*GEOIP, "rm", "-sf", "geoip"])
    up(DEFAULTS)


def container(service):
    cid = compose([*GEOIP, "ps", "-q", service]).strip()
    assert cid, f"{service} is not running"
    return json.loads(subprocess.check_output(["docker", "inspect", cid], text=True))[0]


def run_in(service, script):
    """Run a shell snippet inside a running service; return its exit status."""
    return subprocess.run([*GEOIP, "exec", "-T", service, "sh", "-c", script],
                          env=DEFAULTS, capture_output=True, timeout=60).returncode


def curl(path, *args):
    command = ["curl", "-q", "--silent", "--max-time", "20", "--output", os.devnull,
               "--write-out", "%{http_code}", *args]
    if RESOLVE:
        command += ["--resolve", RESOLVE]
    result = subprocess.run([*command, BASE + path], capture_output=True, text=True, timeout=30)
    assert result.returncode == 0, ("request failed", path)
    return int(result.stdout)


def forwarded_for_is_trusted():
    """As mcp_live.py: spend one random network's failed-key limit. A 429 for an
    untouched network means the service counts the peer, not the header."""
    def bad_key(address):
        return curl("/mcp", "--data-binary", "{}", "--header", "Content-Type: application/json",
                    "--header", "Authorization: Bearer wrong-key", "--header", "X-Forwarded-For: " + address)

    first, second = ("2001:db8:%x:%x:" % (secrets.randbelow(65536), n) for n in (1, 2))
    for n in range(1, 11):
        status = bad_key(first + ":%x" % n)
        if status == 429:
            return False
        assert status == 401, "bad key was not rejected"
    return bad_key(second + ":1") != 429


def open_page(token, address):
    assert curl(f"/{token}/", "--user-agent", BROWSER, "--header", "Sec-Fetch-Dest: document",
                "--header", "X-Forwarded-For: " + address, "--header", "CF-IPCountry: SE") == 200, \
        "the fixture page could not be opened"


def countries(token, count):
    """Wait for that many visits; return their countries in a fixed order."""
    deadline = time.monotonic() + 15  # recording does not wait for the visitor
    while True:
        report = fixture.tool("list_visits", {"token": token})
        if report["total"]["visits"] == count:
            return sorted((v["country"] for v in report["visits"]), key=str)
        assert time.monotonic() < deadline, "the visit was not counted"
        time.sleep(0.5)


def country_status():
    return fixture.tool("server_info", {})["visits"]["country"]


fixture = MCPFixture(BASE, RESOLVE, prefix="geoip")
disabled = False
try:
    # Seed today's database before the updater ever starts, as its own user.
    assert not compose([*GEOIP, "ps", "-a", "-q", "geoip"]).strip(), "geoip already exists on this stack"
    today = datetime.now(timezone.utc).date()
    compose([*GEOIP, "run", "--rm", "--no-deps", "-T", "--entrypoint", "sh", "geoip", "-c",
             "cat > /geoip/.seed && chmod 0644 /geoip/.seed && mv /geoip/.seed /geoip/country.mmdb"],
            input=geoip_fixture.build(today))
    up(ENABLED)

    updater = container("geoip")
    host = updater["HostConfig"]
    assert updater["Config"]["User"] == "10003:10003", "the updater must run as 10003:10003"
    assert host["ReadonlyRootfs"] is True and host["CapDrop"] == ["ALL"] and not host["CapAdd"] \
        and "no-new-privileges:true" in host["SecurityOpt"] and not host["Privileged"], "updater hardening"
    networks = list(updater["NetworkSettings"]["Networks"])
    assert len(networks) == 1 and networks[0].endswith("_geoip"), ("updater networks", networks)
    assert [(m["Type"], m["Destination"], m["RW"]) for m in updater["Mounts"]] == [("volume", "/geoip", True)], \
        "the updater must mount only the database volume"
    assert updater["State"]["Health"]["Status"] == "healthy", "updater not healthy"
    assert host["RestartPolicy"]["Name"] == "unless-stopped", "updater restart policy"
    # The image has the directory; with nothing mounted it is empty.
    assert run_in("geoip", 'test -z "$(ls -A /var/lib/agent-fileserver)"') == 0, "the updater sees service data"
    deadline = time.monotonic() + 30
    while True:
        lines = compose([*GEOIP, "logs", "--no-color", "--no-log-prefix", "geoip"]).splitlines()
        checks = [json.loads(line) for line in lines if '"geoip-update"' in line]
        if checks:
            break
        assert time.monotonic() < deadline, "the updater logged no check"
        time.sleep(1)
    # "current" means the seeded file was accepted and nothing was downloaded.
    assert {(c["result"], c["database_date"]) for c in checks} == {("current", today.isoformat())}, checks
    print("PASS updater: own user and network, hardened, only the database volume, no download")

    api = container("api")
    assert api["HostConfig"]["NetworkMode"] == "none", "API must have no network"
    assert {m["Destination"]: m["RW"] for m in api["Mounts"]}["/geoip"] is False, "API database mount is writable"
    assert run_in("api", "touch /geoip/probe") != 0, "API wrote to the database volume"
    expected = {"source": "dbip", "database_date": today.isoformat(), "database_old": False}
    deadline = time.monotonic() + 15
    while country_status() != expected:
        assert time.monotonic() < deadline, ("server_info does not report the database", country_status())
        time.sleep(0.5)
    compose([*COMPOSE, "run", "--rm", "-T", "admin", "token", "list"], ENABLED)
    print("PASS API: no network, database read-only and loaded; key administration works")

    with tempfile.TemporaryDirectory(prefix="fserver-geoip-") as work:
        page = Path(work) / "index.html"
        page.write_text("<!doctype html><title>Country fixture</title>")
        token = fixture.publish(page)["token"]
    recording = fixture.tool("server_info", {})["visits"]["recording"]
    trusted = recording and forwarded_for_is_trusted()
    # CI runs proxy mode with recording on: a skip there would hide a fault.
    assert trusted or os.environ.get("CI") != "true", ("visits cannot be checked in CI", recording)
    if trusted:
        open_page(token, "203.0.113.42")
        assert countries(token, 1) == ["FI"], "the country did not come from the database"
        open_page(token, "192.0.2.42")
        assert countries(token, 2) == ["FI", None], "an unmapped address must have no country"
        print("PASS visits: country from the database, CF-IPCountry ignored")
    else:
        print("SKIP visits: recording is off or X-Forwarded-For is not trusted here (direct mode)")

    assert run_in("geoip", "echo damaged > /geoip/.seed && mv /geoip/.seed /geoip/country.mmdb") == 0
    time.sleep(65)  # the API looks at the file once a minute
    if trusted:
        open_page(token, "203.0.113.42")
        assert countries(token, 3) == ["FI", "FI", None], "a damaged file replaced the database in memory"
    else:
        assert curl(f"/{token}/") == 200, "a damaged database broke pages"
    assert country_status() == expected, "a damaged file changed the reported database"
    print("PASS damaged database: pages open and the loaded one stays in use")

    disable()
    disabled = True
    assert not compose([*GEOIP, "ps", "-a", "-q", "geoip"]).strip(), "the updater container is still there"
    assert country_status() == {"source": "header", "database_date": None, "database_old": False}, \
        "the default stack still uses the database"
    fixture.delete(token)
    print("PASS disable: updater removed, country source back to header")
finally:
    try:
        if not disabled:
            disable()
    finally:
        fixture.close()
