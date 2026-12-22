#!/usr/bin/env python3
"""One-shot verification of private access logs; run on the serving VM."""
import base64
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import uuid

from mcp_fixture import MCPFixture

BASE = os.environ.get("FSERVER_TEST_BASE", "http://localhost:8000").rstrip("/")
RESOLVE = os.environ.get("FSERVER_TEST_RESOLVE")
LOG = os.environ.get("FSERVER_TEST_LOG", "logs/access.json")
AS_ROOT = [] if os.geteuid() == 0 else ["sudo"]
tag = "fserver-log-test-" + uuid.uuid4().hex
sent = []  # one entry per request the log must hold


def request(path, method="GET", extra=(), stdin=None):
    sent.append(path)
    cmd = ["curl", "-sS", "--max-time", "20", "-o", "/dev/null",
           "-A", tag, "-X", method]
    if RESOLVE:
        cmd += ["--resolve", RESOLVE]
    subprocess.run([*cmd, *extra, BASE + path], check=True, capture_output=True, input=stdin)


request("/robots.txt?" + tag, extra=(
    "-H", "Authorization: Bearer SYNTHETIC_SECRET_NOT_A_REAL_CREDENTIAL",
    "-H", "Cookie: session=SYNTHETIC_COOKIE_NOT_REAL",
    "-H", "X-Auth-Token: SYNTHETIC_TOKEN_HEADER_NOT_REAL",
    "-H", "Referer: https://example.invalid/logging-probe",
    "-H", "X-Forwarded-For: 203.0.113.99",
))
request("/?" + tag)
request("/missing?" + tag)  # always 404; "/" redirects when a front page is set
request("/?" + tag, "PUT")
# An upload ticket travels only in Authorization; the log must redact it.
request("/_upload", "PUT", extra=(
    "-H", "Authorization: Bearer upl_SYNTHETIC_UPLOAD_TICKET_NOT_REAL",
))
with ThreadPoolExecutor(max_workers=12) as pool:
    list(pool.map(lambda n: request("/?" + tag + "&burst=" + str(n)), range(100)))

# Visitor comments are logged like other requests: never what a visitor typed,
# the release password or a management key header. A fixture release takes one
# comment, with the password in a pipe so that it is in no argument.
password = secrets.token_urlsafe(18)
name, text = "SYNTHETIC_VISITOR_NAME_" + tag[-8:], "SYNTHETIC_COMMENT_TEXT_" + tag[-8:]
fixture = MCPFixture(BASE, RESOLVE, prefix="log")
try:
    with tempfile.TemporaryDirectory(prefix="fserver-log-") as work:
        page = Path(work) / "index.html"
        page.write_text("<!doctype html><title>Log fixture</title>")
        view = fixture.publish(page, password=password, comments=True)
        comment = Path(work) / "comment.json"
        comment.write_text(json.dumps({"id": secrets.token_urlsafe(16), "name": name, "text": text, "page": ""}))
        api = "/" + view["token"] + "/_fserver-comments?" + tag
        # A query is not part of the API: the refusal is logged too.
        request(api)
        api = api.split("?")[0]
        basic = base64.b64encode(("viewer:" + password).encode()).decode()
        headers = ("Authorization: Basic " + basic + "\n"
                   "Content-Type: application/json\n"
                   "X-Auth-Token: SYNTHETIC_TOKEN_HEADER_NOT_REAL\n").encode()
        post = ("--header", "@-", "--data-binary", "@" + str(comment))
        request(api, "POST", extra=(*post, "-H", "X-Fserver-Comment: 1"), stdin=headers)  # 201
        request(api, "POST", extra=post, stdin=headers)  # 403
        request(api, "GET", extra=("--header", "@-"), stdin=headers)  # 200
        request(api, "GET")  # 401
        fixture.delete(view["token"])
finally:
    fixture.close()

raw = subprocess.check_output([*AS_ROOT, "cat", LOG], text=True)
entries = [json.loads(line) for line in raw.splitlines() if tag in line]
assert len(entries) == len(sent), f"Expected {len(sent)} unsampled requests, got {len(entries)}"
# The API takes no query, so its other requests are found by path and user agent.
comments = [e for e in entries if "/_fserver-comments" in e["request"]["uri"]]
assert sorted(e["status"] for e in comments) == [200, 201, 401, 403, 404], [e["status"] for e in comments]
logged = json.dumps(comments)
for private in (name, text, password, basic, "SYNTHETIC_TOKEN_HEADER_NOT_REAL"):
    assert private not in raw, "a comment, password or key header is in the access log"
assert all(e["request"]["headers"]["X-Auth-Token"] in ("REDACTED", ["REDACTED"])
           for e in comments if "X-Auth-Token" in e["request"]["headers"])
assert {200, 404, 405}.issubset({e["status"] for e in entries})
assert len([e for e in entries if "&burst=" in e["request"]["uri"]]) == 100
for entry in entries:
    for key in ("ts", "status", "size", "duration"):
        assert key in entry, key
    for key in ("remote_ip", "client_ip", "method", "uri", "headers"):
        assert key in entry["request"], key

probe = next(e for e in entries if e["status"] == 200 and "Cookie" in e["request"]["headers"])
headers = probe["request"]["headers"]
assert headers["Referer"] == ["https://example.invalid/logging-probe"]
assert "SYNTHETIC_SECRET_NOT_A_REAL_CREDENTIAL" not in json.dumps(entries)
assert "SYNTHETIC_UPLOAD_TICKET_NOT_REAL" not in json.dumps(entries)
assert "SYNTHETIC_COOKIE_NOT_REAL" not in json.dumps(entries)
assert "SYNTHETIC_TOKEN_HEADER_NOT_REAL" not in json.dumps(entries)
assert headers["X-Auth-Token"] in ("REDACTED", ["REDACTED"]), headers.get("X-Auth-Token")
if BASE.startswith("https://"):
    assert probe["request"]["client_ip"] != "203.0.113.99", "Spoofed XFF trusted"
    if os.environ.get("FSERVER_TEST_TRUSTED_PROXY") == "1":
        forwarded = headers["X-Forwarded-For"][-1].split(",")
        assert probe["request"]["client_ip"] == forwarded[-1].strip()
    print("PASS: caller cannot forge client IP through X-Forwarded-For")

mode = subprocess.check_output([*AS_ROOT, "stat", "-c", "%a", LOG], text=True).strip()
assert mode == "600", mode
print(f"PASS: {len(entries)}/{len(sent)} requests logged, including all 100 burst requests")
print("PASS: timestamps, URL/query, methods, IPs, UA, referrer, status, bytes, latency")
print("PASS: credentials redacted and access log private (0600)")
print("PASS: comment requests logged without names, texts, passwords or key headers")
