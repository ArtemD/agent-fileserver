#!/usr/bin/env python3
"""Change both domain settings on a running stack, check them, turn them off (#109).

Run from the repository root, only on a disposable test host:
FSERVER_DISPOSABLE_HOST=1 python3 tests/domain_live.py
It creates a one-day admin key and two one-day user keys, redirects `/`, sets a
favicon, restarts the api service and damages the settings file. It refuses to
start unless both settings are unset, and leaves them unset also after a failure.
An expiry that passes is left to the Go tests: the shortest is one day.
Knobs: FSERVER_TEST_BASE, FSERVER_TEST_RESOLVE and FSERVER_TEST_ADMIN
(mcp_fixture.py), FSERVER_TEST_RESTART (shlex-split, default
`docker compose restart api`) and FSERVER_TEST_API_EXEC (shlex-split prefix that
runs a command where the service's data is, default
`docker compose exec -T api`).
"""

import base64
import hashlib
import json
import os
from pathlib import Path
import secrets
import shlex
import struct
import subprocess
import tempfile
import time
from urllib.parse import urlsplit
import zlib

from mcp_fixture import ADMIN, FixtureError, MCPFixture

if os.environ.get("FSERVER_DISPOSABLE_HOST") != "1":
    raise SystemExit("tests/domain_live.py changes what the whole domain serves: "
                     "set FSERVER_DISPOSABLE_HOST=1 on a disposable test host")

BASE = os.environ.get("FSERVER_TEST_BASE", "http://localhost:8000").rstrip("/")
RESOLVE = os.environ.get("FSERVER_TEST_RESOLVE")
RESTART = shlex.split(os.environ.get("FSERVER_TEST_RESTART", "docker compose restart api"))
API_EXEC = shlex.split(os.environ.get("FSERVER_TEST_API_EXEC", "docker compose exec -T api"))
EXTERNAL = "https://example.com/landing?from=%2F&x=1"
UNSET = {"front_page": {"kind": "off", "status": "off"}, "favicon": {"set": False}}


def check(condition, message):
    """Messages are constant stages, never response bodies or credentials."""
    if not condition:
        raise FixtureError(message)


def png(side):
    def chunk(kind, data):
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))

    rows = (b"\x00" + b"\x12\x34\x56" * side) * side
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", side, side, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(rows)) + chunk(b"IEND", b""))


ICON = png(16)


def request(path, method="GET", headers=(), password=None):
    """Return status, headers and body. The target is sent as written."""
    with tempfile.TemporaryDirectory(prefix="fserver-domain-") as folder:
        out, body = Path(folder) / "headers", Path(folder) / "body"
        lines = list(headers)
        if password is not None:
            lines.append("Authorization: Basic " + base64.b64encode(("viewer:" + password).encode()).decode())
        body.write_bytes(b"")
        command = ["curl", "-q", "--silent", "--show-error", "--path-as-is", "--max-time", "20",
                   # curl waits for a body after --request HEAD; --head does not.
                   *(["--head"] if method == "HEAD" else ["--request", method]),
                   "--header", "@-", "--dump-header", str(out), "--output", str(body),
                   "--write-out", "%{http_code}"]
        if RESOLVE:
            command += ["--resolve", RESOLVE]
        # Headers go through a pipe: a password is in no file or argument.
        result = subprocess.run([*command, BASE + path], input="".join(line + "\n" for line in lines),
                                capture_output=True, text=True, timeout=30)
        check(result.returncode == 0, "request failed")
        parsed = {}
        for line in out.read_text(errors="replace").splitlines():
            if line.startswith("HTTP/"):
                parsed = {}
            elif ":" in line:
                name, value = line.split(":", 1)
                name = name.lower()
                parsed[name] = parsed[name] + ", " + value.strip() if name in parsed else value.strip()
        # --head writes the headers to --output as well.
        return int(result.stdout), parsed, b"" if method == "HEAD" else body.read_bytes()


def path_of(url):
    parts = urlsplit(url)
    return parts.path + ("?" + parts.query if parts.query else "")


def redirects_to(url, path="/"):
    for method in ("GET", "HEAD"):
        status, headers, body = request(path, method)
        check(status == 302 and headers.get("location") == url, "/ does not redirect to the confirmed address")
        check(headers.get("cache-control") == "no-store" and "set-cookie" not in headers and not body,
              "the redirect is cacheable or carries content")


def not_found(*paths):
    for path in paths:
        for method in ("GET", "HEAD"):
            status, headers, body = request(path, method)
            check(status == 404 and "location" not in headers and headers.get("cache-control") == "no-store",
                  "an unset or unavailable setting must answer a plain Not Found: " + path)
            check(method == "HEAD" or body == b"Not Found", "unexpected Not Found body: " + path)


def domain(fixture=None):
    return (fixture or admin).tool("server_info", {})["domain"]


def refused(fixture, name, arguments, error, **call):
    """The call is refused with this error and a hint, and nothing is asked."""
    result = fixture.result(name, arguments, **call)
    check(result.get("isError") is True and "inputRequests" not in result, "not refused: " + error)
    body = json.loads(result["content"][0]["text"])
    check(body.get("error") == error and body.get("hint", "").strip(), "refusal or hint differs: " + error)


def modern(**extra):
    return dict(protocol="2026-07-28", elicit=True, **extra)


def ask(name, arguments, **call):
    """Return the prompt and the requestState of a confirmation request."""
    result = admin.result(name, arguments, **modern(**call))
    check(result.get("resultType") == "input_required" and not result.get("isError")
          and result.get("requestState"), "no confirmation was asked: " + name)
    form = result["inputRequests"]["confirm"]
    form = form.get("params", form)
    return form["message"], result["requestState"]


ACCEPT = {"action": "accept", "content": {"confirm": True}}


def answer(name, arguments, state, response=ACCEPT):
    return admin.result(name, arguments, **modern(answer=response, state=state))


def change(name, arguments):
    """Ask, accept and return the prompt and the result."""
    global dirty
    message, state = ask(name, arguments)
    dirty = True
    result = answer(name, arguments, state)
    check(not result.get("isError") and result.get("resultType") != "input_required",
          "the confirmed change was not made: " + name)
    return message, json.loads(result["content"][0]["text"])


def in_api(script):
    """Run a shell snippet where the service's data is."""
    result = subprocess.run([*API_EXEC, "sh", "-c", 'd="${FSERVER_ROOT:-/var/lib/agent-fileserver}/domain"; ' + script],
                            capture_output=True, timeout=60)
    check(result.returncode == 0, "could not change the settings file")


def wait_for_service():
    deadline = time.monotonic() + 90
    while True:
        try:
            admin.tool("server_info", {})
            return
        except (FixtureError, subprocess.TimeoutExpired):
            check(time.monotonic() < deadline, "the service did not come back after the restart")
            time.sleep(1)


def levels():
    result = subprocess.run([*ADMIN, "token", "list"], capture_output=True, text=True, timeout=60)
    check(result.returncode == 0, "token list failed")
    return {row["label"]: row["level"] for row in json.loads(result.stdout)}


def site(work, name, files):
    root = work / name / "site"
    root.mkdir(parents=True)
    for file, text in files.items():
        (root / file).write_text(text)
    return root


def refusals(user, other):
    for fixture in (user, other):
        check(fixture.tool("server_info", {})["level"] == "user", "a user key must report level user")
        for name, arguments in (("set_front_page", {"url": EXTERNAL}),
                                ("set_favicon", {"content_base64": base64.b64encode(ICON).decode()}),
                                ("set_front_page", {"off": True})):
            refused(fixture, name, arguments, "admin key required")
            refused(fixture, name, arguments, "admin key required", **modern())
    rows = levels()
    check(rows.get(admin.label) == "admin" and rows.get(user.label) == "user", "token list levels differ")
    print("PASS user keys, in account owner and another: refused before any confirmation")

    for name, arguments in (("set_front_page", {"url": EXTERNAL}),
                            ("set_favicon", {"content_base64": base64.b64encode(ICON).decode()})):
        refused(admin, name, arguments, "confirmation required")
        refused(admin, name, arguments, "confirmation required", protocol="2026-07-28")
    origin = urlsplit(base_url)
    for url, error in (("http://example.com/", "invalid front page url"),
                       ("https://192.0.2.1/", "invalid front page url"),
                       ("https://user@example.com/", "invalid front page url"),
                       ("https://%s/" % origin.netloc, "front page url must not be this server")):
        if error != "front page url must not be this server" or "." in origin.hostname:
            refused(admin, "set_front_page", {"url": url}, error, **modern())
    for icon in (b"not a PNG", png(513)):
        refused(admin, "set_favicon", {"content_base64": base64.b64encode(icon).decode()},
                "invalid favicon image", **modern())
    check(domain() == UNSET, "a refused call changed a setting")
    not_found("/", "/favicon.ico")
    print("PASS refusals: no confirmation support, unsafe addresses and images; nothing changed")


def external():
    global dirty
    arguments = {"url": EXTERNAL}
    message, state = ask("set_front_page", arguments)
    check(EXTERNAL in message and urlsplit(base_url).netloc + "/" in message, "the prompt lacks the addresses")
    for response in ({"action": "decline"}, {"action": "cancel"},
                     {"action": "accept", "content": {"confirm": False}}):
        result = answer("set_front_page", arguments, state, response)
        check(result.get("isError") is True
              and "did not confirm" in json.loads(result["content"][0]["text"])["error"], "a refusal was not honoured")
    # A tampered state, other arguments and another tool only ask again.
    tampered = state[:-6] + ("AAAAAA" if state[-6:] != "AAAAAA" else "BBBBBB")
    for name, other_arguments, used in (("set_front_page", arguments, tampered),
                                        ("set_front_page", {"url": EXTERNAL + "&y=2"}, state),
                                        ("set_favicon", {"off": True}, state)):
        check(answer(name, other_arguments, used).get("resultType") == "input_required",
              "a confirmation was accepted for something else")
    check(domain() == UNSET, "a declined or invalid confirmation changed a setting")
    not_found("/")
    dirty = True
    result = answer("set_front_page", arguments, state)
    check(not result.get("isError"), "the confirmed address was not set")
    front = json.loads(result["content"][0]["text"])["domain"]["front_page"]
    check(front == {"kind": "url", "url": EXTERNAL, "status": "active"}, "result does not show the address")
    redirects_to(EXTERNAL)
    redirects_to(EXTERNAL, "/?utm_source=a&next=%2Fx")  # the visitor's query is not forwarded
    redirects_to(EXTERNAL, "/?")
    # A confirmation given before another change is not valid after it.
    message, state = ask("set_front_page", {"off": True})
    change("set_front_page", {"url": "https://example.org/"})
    check(answer("set_front_page", {"off": True}, state).get("resultType") == "input_required",
          "a confirmation outlived the settings it showed")
    redirects_to("https://example.org/")
    print("PASS external redirect: prompt, decline, accept with 2026-07-28, stale and foreign answers refused")


def edge():
    for path in ("//", "//?a=1", "/./", "/%2e", "/x/..", "/FAVICON.ICO", "//favicon.ico", "/favicon%2eico",
                 "/./favicon.ico", "/x/../favicon.ico", "/favicon.ico/", "/_internal/front-page",
                 "/_internal/favicon", "/_INTERNAL/front-page", "//_internal/front-page",
                 "/_api/v1/domain/front-page", "/_api/v1/domain/favicon"):
        for method in ("GET", "HEAD"):
            status, headers, body = request(path, method)
            check(status == 404 and "location" not in headers and body != ICON,
                  "an alias or internal path reached a domain setting: " + path)
    for path in ("/", "/?a=1", "/favicon.ico", "/favicon.ico?a=1"):
        for method in ("POST", "PUT", "DELETE", "OPTIONS"):
            status, headers, _ = request(path, method)
            check(status == 405 and headers.get("allow") == "GET, HEAD", "a write was not refused: " + path)
    for path in ("/_internal/front-page", "/_api/v1/domain/front-page", "/_api/v1/domain/favicon"):
        check(request(path, "PUT")[0] == 404, "an internal write path is reachable: " + path)
    print("PASS edge: aliases, internal paths and writes")


def favicon():
    message, out = change("set_favicon", {"content_base64": base64.b64encode(ICON).decode()})
    check("16 by 16" in message and "other accounts" in message, "the favicon prompt differs")
    digest = hashlib.sha256(ICON).hexdigest()
    report = {"set": True, "bytes": len(ICON), "sha256": digest}
    check(out["domain"]["favicon"] == report and domain()["favicon"] == report, "favicon report differs")
    served()
    etag = '"%s"' % digest
    for method in ("GET", "HEAD"):
        status, headers, body = request("/favicon.ico", method, ["If-None-Match: " + etag])
        check(status == 304 and not body and headers.get("etag") == etag
              and headers.get("cache-control") == "public, no-cache", "no 304 for the current favicon")
    check(request("/favicon.ico", headers=['If-None-Match: "other"'])[0] == 200, "304 for another favicon")
    print("PASS favicon: confirmed, GET, HEAD, 304 and query")


def served():
    etag = '"%s"' % hashlib.sha256(ICON).hexdigest()
    for path, method in (("/favicon.ico", "GET"), ("/favicon.ico", "HEAD"), ("/favicon.ico?v=2", "GET")):
        status, headers, body = request(path, method)
        check(status == 200 and body == (b"" if method == "HEAD" else ICON), "favicon bytes differ")
        check(headers.get("content-type") == "image/png" and headers.get("etag") == etag
              and headers.get("content-length") == str(len(ICON))
              and headers.get("cache-control") == "public, no-cache"
              and headers.get("x-content-type-options") == "nosniff", "favicon headers differ")


def releases(work, other):
    page = "<!doctype html><title>Front page fixture</title>"
    first = admin.publish(site(work, "a", {"index.html": page}), expires_in_days=0)
    token, url = first["token"], first["url"]
    message, out = change("set_front_page", {"token": token})
    check(url in message and "Other keys of account owner" in message, "the release prompt differs")
    report = {"kind": "release", "token": token, "url": url, "status": "active"}
    check(out["domain"]["front_page"] == report and domain()["front_page"] == report, "release report differs")
    redirects_to(url)
    status, _, body = request(path_of(url))
    check(status == 200 and body == page.encode(), "the front page release does not open")
    check(domain(other)["front_page"] == {"kind": "release", "status": "active"},
          "another account was shown the front page release")

    theirs = other.publish(site(work, "b", {"index.html": page}))
    refused(admin, "set_front_page", {"token": theirs["token"]}, "release not found", **modern())
    rootless = admin.publish(site(work, "c", {"other.txt": "no page here"}))
    refused(admin, "set_front_page", {"token": rootless["token"]}, "release has no page at its root", **modern())
    redirects_to(url)

    # Updated in place: the same link with new content; without a page at its
    # root `/` is Not Found until one is back.
    revised = page + "<p>revised</p>"
    admin.publish(site(work, "d", {"index.html": revised}), token=token)
    redirects_to(url)
    check(request(path_of(url))[2] == revised.encode(), "the update is not served")
    admin.publish(site(work, "e", {"other.txt": "moved"}), token=token)
    not_found("/")
    check(domain()["front_page"]["status"] == "unavailable", "a release without a root page is not unavailable")
    admin.publish(site(work, "f", {"index.html": page}), token=token)
    redirects_to(url)
    print("PASS release redirect: owner releases only, hidden from other accounts, updated in place")

    password = secrets.token_urlsafe(24)
    locked = admin.publish(site(work, "g", {"index.html": page}), password=password, expires_in_days=0)
    message, out = change("set_front_page", {"token": locked["token"]})
    check("visitor password" in message and "visitor password" in out.get("notice", ""), "no password notice")
    redirects_to(locked["url"])
    check(request(path_of(locked["url"]))[0] == 401, "the protected front page opened without the password")
    check(request(path_of(locked["url"]), password=password)[2] == page.encode(), "the password does not open it")

    expiring = admin.publish(site(work, "h", {"index.html": page}), expires_in_days=1)
    # A release changed while the person is asked is asked about again.
    _, state = ask("set_front_page", {"token": expiring["token"]})
    admin.tool("set_expiry", {"token": expiring["token"], "expires_in_days": 2})
    check(answer("set_front_page", {"token": expiring["token"]}, state).get("resultType") == "input_required",
          "a confirmation outlived the release it showed")
    redirects_to(locked["url"])
    message, out = change("set_front_page", {"token": expiring["token"]})
    check("deleted automatically at" in message and "deleted automatically at" in out.get("notice", ""),
          "no expiry notice")
    redirects_to(expiring["url"])

    admin.delete(expiring["token"])
    not_found("/")
    check(domain()["front_page"] == {"kind": "release", "token": expiring["token"], "status": "unavailable"},
          "a deleted front page release is not reported unavailable")
    change("set_front_page", {"off": True})
    check(domain()["front_page"] == UNSET["front_page"], "off did not turn the front page off")
    not_found("/")
    print("PASS protected, expiring and deleted releases; off")


def restart():
    change("set_front_page", {"url": EXTERNAL})
    before = domain()
    result = subprocess.run(RESTART, capture_output=True, timeout=180)
    check(result.returncode == 0, "restart failed")
    wait_for_service()
    check(domain() == before, "settings changed across a restart")
    redirects_to(EXTERNAL)
    served()
    print("PASS restart: both settings survive")


def damaged():
    global broken
    release = admin.releases[0]
    broken = True
    in_api('echo damaged > "$d/settings.json"')
    not_found("/", "/favicon.ico")
    check(request("/%s/" % release)[0] == 200, "damaged settings broke a release")
    info = domain()
    check(info == {"front_page": {"kind": "off", "status": "damaged"}, "favicon": {"set": False}},
          "damaged settings are not reported")
    for name, arguments in (("set_front_page", {"off": True}), ("set_favicon", {"off": True})):
        refused(admin, name, arguments, "domain settings are damaged", **modern())
    in_api('grep -qx damaged "$d/settings.json"')
    in_api('mv "$d/settings.json" "$d/settings.json.test-damaged"')
    check(domain() == UNSET, "moving the damaged file aside did not recover")
    not_found("/", "/favicon.ico")
    change("set_front_page", {"url": EXTERNAL})
    redirects_to(EXTERNAL)
    in_api('rm -f "$d/settings.json.test-damaged"')
    broken = False
    print("PASS damaged settings: both off, writes refused, recovers when moved aside")


def clear_favicon():
    change("set_favicon", {"content_base64": base64.b64encode(ICON).decode()})
    served()
    change("set_favicon", {"off": True})
    check(domain()["favicon"] == {"set": False}, "off did not remove the favicon")
    not_found("/favicon.ico")
    print("PASS favicon cleared")


def restore():
    """Leave both settings unset, whatever state a failure left."""
    if broken:
        # Only the content this test wrote is removed; a good file is kept.
        in_api('if [ "$(cat "$d/settings.json" 2>/dev/null)" = damaged ]; then rm -f "$d/settings.json"; fi; '
               'rm -f "$d/settings.json.test-damaged"')
    wait_for_service()
    if dirty:
        for name in ("set_front_page", "set_favicon"):
            change(name, {"off": True})
    check(domain() == UNSET, "could not restore the unset domain settings")


dirty = broken = False
fixtures = []
admin = None


def fixture(**kwargs):
    fixtures.append(MCPFixture(BASE, RESOLVE, **kwargs))
    return fixtures[-1]


try:
    admin = fixture(prefix="domain-admin", account="owner", level="admin")
    info = admin.tool("server_info", {})
    check(info.get("level") == "admin", "the admin key does not report level admin")
    if info.get("domain") != UNSET:
        raise SystemExit("tests/domain_live.py refuses to run: a domain setting of this stack is not unset")
    try:
        with tempfile.TemporaryDirectory(prefix="fserver-domain-sites-") as folder:
            work = Path(folder)
            user = fixture(prefix="domain-user", account="owner")
            other = fixture(prefix="domain-other")
            not_found("/", "/favicon.ico")
            base_url = user.publish(site(work, "origin", {"index.html": "origin"}))["url"]
            refusals(user, other)
            external()
            favicon()
            edge()
            releases(work, other)
            restart()
            damaged()
            clear_favicon()
    finally:
        restore()
finally:
    failed = 0
    for item in reversed(fixtures):
        try:
            item.close()  # deletes only its releases and revokes only its key
        except (FixtureError, subprocess.TimeoutExpired):
            failed += 1
    check(not failed, "fixture cleanup failed")
print("PASS domain settings restored to unset; fixture keys revoked")
