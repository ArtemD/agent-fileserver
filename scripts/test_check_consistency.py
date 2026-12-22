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
# name: (file, text to replace or None to append, new text, expected message)
FAULTS = {
    "extra site, proxy": ("deploy/caddy/Caddyfile.proxy", "http://:8000 {", SITE + "http://:8000 {", "adds no route"),
    "extra site, direct": ("deploy/caddy/Caddyfile.direct", "{$FSERVER_DOMAIN} {", SITE + "{$FSERVER_DOMAIN} {",
                           "adds no route"),
    "extra route": ("deploy/caddy/routes.caddy", None, '\nrespond /debug "x" 200\n', "adds no route"),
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
