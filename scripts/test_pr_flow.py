"""Exercise the local maintainer gate without GitHub access or credentials."""

import unittest
from contextlib import redirect_stdout
import io

import pr_flow as flow


class DeliveryTests(unittest.TestCase):
    def setUp(self):
        self.sha = "a" * 40
        self.base = "b" * 40
        self.pr = dict(state="open", draft=False, changed_files=1, base=dict(ref="main", sha=self.base),
                       head=dict(sha=self.sha, ref="topic", repo=dict(full_name=flow.REPO)))
        self.rules = flow.policy()["rules"] + [dict(type="deletion"), dict(type="non_fast_forward")]
        for rule in self.rules:
            rule["ruleset_id"] = 1
        self.delivery = flow.policy()
        self.files = [dict(filename="README.md")]
        self.ok = dict(head_sha=self.sha, status="completed", conclusion="success")
        self.jobs = [dict(self.ok, name=n) for n in flow.JOBS]
        self.writes = []
        self.owner = dict(login=flow.OWNER)
        self.creator = self.owner
        output = redirect_stdout(io.StringIO())
        output.__enter__()
        self.addCleanup(output.__exit__, None, None, None)

    def get(self, path):
        if path == "user":
            return self.owner
        if path.endswith("/rules/branches/main"):
            return self.rules
        if path.endswith("/rulesets/1"):
            return self.delivery
        if path.endswith("/pulls/1"):
            return self.pr
        if path.endswith("/git/ref/heads/main"):
            return dict(object=dict(sha=self.base))
        if "/compare/" in path:
            return dict(status="ahead")
        if "/files?" in path:
            return self.files
        if "/workflows/" in path:
            workflow = path.split("/workflows/")[1].split("/")[0]
            run = dict(self.ok, event="pull_request", head_branch="topic", head_repository=dict(full_name=flow.REPO),
                       run_number=1, id=1, path=".github/workflows/" + workflow)
            return dict(total_count=1, workflow_runs=[run])
        if "/jobs?" in path:
            return dict(total_count=len(self.jobs), jobs=self.jobs)
        self.fail(path)

    def send(self, path, data, method="POST"):
        self.writes.append((method, path, data))
        if path.endswith("/comments"):
            return dict(data, user=self.owner, html_url="https://example.com/comment")
        if "/statuses/" in path:
            return dict(data, creator=self.creator)
        if path.endswith("/merge"):
            return dict(merged=True, sha="c" * 40)
        self.fail(path)

    def land(self, approved=False, apply=True):
        flow.land(1, self.sha, approved, apply, self.get, self.send)

    def test_preview_and_exact_merge(self):
        self.land(apply=False)
        self.assertFalse(self.writes)
        self.land()
        self.assertEqual(len(self.writes), 3)
        self.assertEqual(self.writes[1][2]["context"], flow.CONTEXT)
        self.assertEqual(self.writes[-1], ("PUT", flow.BASE + "/pulls/1/merge",
                                           dict(sha=self.sha, merge_method="merge")))

    def test_invalid_pull_requests(self):
        original = self.pr
        for change in (dict(state="closed"), dict(draft=True), dict(changed_files=2),
                       dict(base=dict(ref="dev")), dict(base=dict(ref="main", sha="old")),
                       dict(head=dict(original["head"], sha="old")),
                       dict(head=dict(original["head"], repo=dict(full_name="other/fork")))):
            self.pr = dict(original, **change)
            with self.assertRaises(ValueError):
                self.land()
        self.assertFalse(self.writes)

    def test_failed_checks(self):
        jobs = self.jobs
        for change in (dict(conclusion="failure"), dict(conclusion="skipped"), dict(status="queued"),
                       dict(head_sha="old")):
            self.jobs = [dict(jobs[0], **change), *jobs[1:]]
            with self.assertRaises(ValueError):
                self.land()
        for self.jobs in (jobs[1:], jobs + jobs[:1]):
            with self.assertRaises(ValueError):
                self.land()
        self.assertFalse(self.writes)

    def test_risk_cannot_be_lowered_by_rename(self):
        self.files[0]["previous_filename"] = ".github/workflows/test.yml"
        with self.assertRaisesRegex(ValueError, "owner approval"):
            self.land()
        self.assertFalse(self.writes)
        self.land(approved=True)

    def test_product_paths_need_owner_approval(self):
        for path in ("mcp.go", "upload.go", "publish.go", "archive_zip.go", "brand_new.go", "mcp_test.go",
                     "ui/bridge.js", "skills/publish-release/SKILL.md", "deploy/caddy/routes.caddy",
                     "compose.yaml", "docker-compose.override.yml", "go.mod", ".claude/skills/idea/SKILL.md"):
            for files in (dict(filename=path), dict(filename="docs/moved", previous_filename=path),
                          dict(filename=path, previous_filename="docs/moved")):
                self.files = [files]
                with self.subTest(files), self.assertRaisesRegex(ValueError, "owner approval"):
                    self.land(apply=False)
                self.land(approved=True, apply=False)

    def test_docs_do_not_need_owner_approval(self):
        for path in ("README.md", "CHANGELOG.md", "docs/MCP.md", "docs/ui/panel.go", "docs/skills/x.md"):
            self.files = [dict(filename=path, previous_filename="docs/old.md")]
            with self.subTest(path):
                self.land(apply=False)

    def test_wrong_status_actor(self):
        self.creator = dict(login="other")
        with self.assertRaisesRegex(ValueError, "review status"):
            self.land()
        self.assertNotIn("PUT", [m for m, _, _ in self.writes])

    def test_bypass(self):
        self.delivery["bypass_actors"] = [dict(actor_type="Team")]
        with self.assertRaisesRegex(ValueError, "bypass"):
            self.land()
        self.assertFalse(self.writes)

    def test_missing_policy(self):
        self.rules[1]["parameters"]["required_status_checks"].pop()
        with self.assertRaisesRegex(ValueError, "required checks"):
            self.land()
        self.assertFalse(self.writes)


if __name__ == "__main__":
    unittest.main()
