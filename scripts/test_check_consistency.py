"""Put faults into temporary copies of the repository; the guard must refuse each."""

from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parent.parent
SITE = ":8001 {\n\treverse_proxy unix//run/agent-fileserver-api/http.sock\n}\n"
OVERRIDE = "services:\n  caddy:\n    privileged: true\n"
# Lines that occur once in compose.yaml, inside the geoip service.
UPDATER = '    command: ["geoip-update"]\n'
UPDATER_USER = '    user: "10003:10003"\n'
UPDATER_NETWORK = "    networks: [geoip]\n"
# The end of the body cap of the comments handle in routes.caddy.
CAP = "max_size 2100KiB\n\t\t}\n"
# name: (file, text to replace or None to append, new text, expected message)
FAULTS = {
    "extra site, proxy": ("deploy/caddy/Caddyfile.proxy", "http://:8000 {", SITE + "http://:8000 {", "adds no route"),
    "extra site, direct": ("deploy/caddy/Caddyfile.direct", "{$FSERVER_DOMAIN} {", SITE + "{$FSERVER_DOMAIN} {",
                           "adds no route"),
    "extra route": ("deploy/caddy/routes.caddy", None, '\nrespond /debug "x" 200\n', "adds no route"),
    "extra proxy": ("deploy/caddy/routes.caddy", None, "\nreverse_proxy unix//run/agent-fileserver-api/http.sock\n",
                    "reverse_proxy exactly five times"),
    "widened front page matcher": ("deploy/caddy/routes.caddy", '.startsWith("/?")', '.startsWith("/")',
                                   "@frontpage must match only the raw target"),
    "widened favicon matcher": ("deploy/caddy/routes.caddy", '.startsWith("/favicon.ico?")',
                                '.startsWith("/favicon")', "@favicon must match only the raw target"),
    "altered internal target": ("deploy/caddy/routes.caddy", "rewrite * /_internal/favicon",
                                "rewrite * /_internal/authorize", "internal path /_internal/favicon"),
    "extra rewrite": ("deploy/caddy/routes.caddy", None, "\nrewrite * /_internal/authorize\n",
                      "must rewrite only for"),
    "widened comments matcher": ("deploy/caddy/routes.caddy", '_fserver-comments(/.*)?)$', '_fserver.*)$',
                                 "@comments must match only"),
    "comments after the read-only rules": ("deploy/caddy/routes.caddy", "\t@comments path_regexp",
                                           "\t@write not method GET HEAD\n\t@comments path_regexp",
                                           "between /_upload and the read-only rules"),
    "rewritten comments": ("deploy/caddy/routes.caddy", CAP, CAP + "\t\trewrite * /x\n",
                           "comments handle must not rewrite"),
    "wide comments body": ("deploy/caddy/routes.caddy", "max_size 2100KiB", "max_size 140MiB", "at 2100KiB"),
    "comments CORS": ("deploy/caddy/routes.caddy", CAP, CAP + '\t\theader Access-Control-Allow-Origin "*"\n',
                      "must add no CORS header"),
    "comments helper header kept": ("deploy/caddy/routes.caddy", "\t\t\theader_up -X-Fserver-Content-Root\n", "",
                                    "remove exactly Cookie"),
    "comments header wildcard": ("deploy/caddy/routes.caddy", "header_up -X-Fserver-Cache-Control",
                                 "header_up -X-Fserver-*", "remove exactly Cookie"),
    "comment script not embedded": ("comments_http.go", "//go:embed ui/comments.js\n", "",
                                    "must embed ui/comments.js"),
    "comment script untested": ("tests/ui_comments.test.mjs", '"comments.js"', '"other.js"', "needs its browser test"),
    "comment script not at phone widths": ("tests/ui_comments.test.mjs", "of PHONES)", "of [375])",
                                           "at every PHONES width"),
    "no rollback test": (".github/workflows/test.yml", "run: make rollback-test", "run: true",
                         "CI must run make rollback-test"),
    "no old release tag": (".github/workflows/test.yml", " refs/tags/v0.12.0:refs/tags/v0.12.0", "",
                           "CI must fetch v0.12.0"),
    "no domain live test": ("Makefile", "\tpython3 -B tests/domain_live.py\n", "",
                            "make integration does not run: tests/domain_live.py"),
    "extra Caddyfile": ("deploy/caddy/more.caddy", None, SITE, "must hold exactly"),
    "override file": ("compose.override.yaml", None, OVERRIDE, "may be tracked"),
    "old override file": ("docker-compose.override.yml", None, OVERRIDE, "may be tracked"),
    "direct mode hardening": ("compose.direct.yaml", "  caddy:\n", "  caddy:\n    privileged: true\n",
                              "direct mode: compose service caddy"),
    "Caddy version": (".github/ISSUE_TEMPLATE/bug.yml", "caddy:2.", "caddy:1.", "compose.yaml runs"),
    "idea form": (".github/ISSUE_TEMPLATE/idea.yml", "label: Public-repository check", "label: Check",
                  "public-repository check"),
    "idea workflow link": ("AGENTS.md", "(.claude/skills/idea/SKILL.md)", "(docs/GOALS.md)", "idea workflow"),
    "floating Caddy tag": (".github/workflows/test.yml", None, "\n# image: caddy:2\n", "not caddy:2"),
    "test grouping": (".github/workflows/test.yml", "github.sha", "github.ref", "concurrency block"),
    "security grouping": (".github/workflows/security.yml", "github.sha", "github.ref", "concurrency block"),
    "deleting by default": ("compose.yaml", "FSERVER_AFTER_EXPIRY:-keep", "FSERVER_AFTER_EXPIRY:-delete",
                            "keep expired releases by default"),
    "updater without profile": ("compose.yaml", "    profiles: [geoip]\n", "", "only with the geoip profile"),
    "updater on host network": ("compose.yaml", UPDATER_NETWORK, "    network_mode: host\n", "only the geoip network"),
    "updater on edge network": ("compose.yaml", UPDATER_NETWORK, "    networks: [geoip, edge]\n",
                                "only the geoip network"),
    "updater healthcheck": ("compose.yaml", '      test: ["CMD", "true"]\n', "      disable: true\n",
                            "replace the image's healthcheck"),
    "updater extra mount": ("compose.yaml", "      - geoip:/geoip\n    depends_on:",
                            "      - geoip:/geoip\n      - socket:/socket\n    depends_on:", "only the geoip volume"),
    "updater user": ("compose.yaml", UPDATER_USER, '    user: "10001:10001"\n', "run as 10003:10003"),
    "writable database": ("compose.yaml", "geoip:/geoip:ro", "geoip:/geoip", "read-only at /geoip"),
    "updater port": ("compose.yaml", UPDATER, UPDATER + '    ports: ["9000:9000"]\n', "publish no ports"),
    "tool missing from the skill": ("skills/publish-release/SKILL.md", "`list_visits`", "the visit list",
                                    "name `list_visits`"),
    "yaml workflow": (".github/workflows/extra.yaml", None, "permissions: write-all\n", "review status"),
}


def git(*args, cwd):
    return subprocess.run(["git", *args], cwd=cwd, check=True, capture_output=True).stdout


def check(fault=None):
    with tempfile.TemporaryDirectory() as folder:
        root = Path(folder)
        for name in git("ls-files", "-z", cwd=ROOT).decode().split("\0"):
            if name and (ROOT / name).is_file():
                (root / name).parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(ROOT / name, root / name)
        if fault:
            path, old, new, _ = fault
            text = (root / path).read_text() if (root / path).exists() else ""
            if old and old not in text:
                raise AssertionError(f"{path} no longer holds {old!r}; update this test")
            (root / path).write_text(text.replace(old, new) if old else text + new)
        git("init", "-q", cwd=root)
        git("add", "-A", cwd=root)
        run = subprocess.run(["python3", "-B", "scripts/check_consistency.py"], cwd=root,
                             capture_output=True, text=True)
        return run.returncode, run.stdout + run.stderr


class ConsistencyTests(unittest.TestCase):
    def test_faults_are_refused(self):
        with ThreadPoolExecutor(4) as pool:
            clean = pool.submit(check)
            results = {name: pool.submit(check, fault) for name, fault in FAULTS.items()}
        self.assertEqual(clean.result()[0], 0, clean.result()[1])
        for name, result in results.items():
            with self.subTest(name):
                code, output = result.result()
                self.assertEqual(code, 1, output)
                self.assertIn(FAULTS[name][3], output)


if __name__ == "__main__":
    unittest.main()
