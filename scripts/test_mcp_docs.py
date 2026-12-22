"""Exercise the real docs guard only on temporary copies."""

import contextlib
import copy
import io
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest import mock

import mcp_docs as docs


class DocumentationTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.contract = docs.export()

    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        (self.root / "docs").mkdir()
        (self.root / docs.SKILL).parent.mkdir(parents=True)
        for path in ("README.md", "docs/MCP.md", "compose.yaml", ".env.example", docs.SKILL):
            shutil.copyfile(docs.ROOT / path, self.root / path)
        self.data = copy.deepcopy(self.contract)

    def stale(self, path):
        with contextlib.redirect_stdout(io.StringIO()) as diff:
            with self.assertRaisesRegex(ValueError, "make docs"):
                docs.sync(self.root, self.data)
        self.assertIn(path, diff.getvalue())

    def test_round_trip(self):
        path = self.root / "README.md"
        original = b"Hand-written introduction.\n" + path.read_bytes() + b"End.\n"
        edited = original.replace(b"| New release expiry |", b"| edited |")
        path.write_bytes(edited)
        self.stale("README.md")
        self.assertEqual(path.read_bytes(), edited)
        self.data["tools"].reverse()
        docs.sync(self.root, self.data, write=True)
        self.assertEqual(path.read_bytes(), original)
        docs.sync(self.root, self.data)

    def test_default_and_schema_drift(self):
        self.data["info"]["Upload"]["ticket_seconds"] += 1
        self.stale("README.md")
        self.data = copy.deepcopy(self.contract)
        self.data["info"]["default_expiry_days"] += 1
        with self.assertRaisesRegex(ValueError, "FSERVER_DEFAULT_EXPIRY_DAYS"):
            docs.sync(self.root, self.data)
        self.data = copy.deepcopy(self.contract)
        schema = self.data["tools"][0]["InputSchema"]
        schema["properties"]["extra"] = {"type": "string"}
        self.stale("docs/MCP.md")
        docs.sync(self.root, self.data, write=True)
        schema.setdefault("required", []).append("extra")
        self.stale("docs/MCP.md")

    def test_tool_set(self):
        tools = self.data["tools"]
        with self.assertRaisesRegex(ValueError, "duplicate tool name"):
            docs.sync(self.root, dict(self.data, tools=tools + tools[:1]))
        for changed in (tools[1:], tools + [dict(tools[0], Name="new_tool")]):
            with self.assertRaisesRegex(ValueError, "GUIDE"):
                docs.sync(self.root, dict(self.data, tools=changed))

    def test_skill_drift(self):
        def refused(message):
            with self.assertRaisesRegex(ValueError, message):
                docs.check_skill(self.root, self.data)

        def change(tool, field, remove=False):
            self.data = copy.deepcopy(self.contract)
            fields = next(t for t in self.data["tools"] if t["Name"] == tool)["InputSchema"]["properties"]
            if remove:
                del fields[field]
            else:
                fields[field] = {"type": "string"}

        docs.check_skill(self.root, self.data)
        self.data["tools"].append({"Name": "example_tool", "InputSchema": {"properties": {}}})
        refused("name `example_tool`")
        # `index` and `base` appear in the skill only inside `index.html` and `<base href=...>`.
        for tool, field in (("publish_files", "example_argument"), ("publish_files", "index"),
                            ("publish_files", "base"), ("list_releases", "limit"), ("publish_files", "size")):
            change(tool, field)
            refused(rf"name `{field}` \({tool}\.{field}\)")
        change("list_visits", "limit", remove=True)
        refused(r"remove list_visits\.limit .*no longer exists")
        for gone, message in (("set_expiry", "`set_expiry` is no tool"), ("set_favicon", "remove set_favicon")):
            self.data = copy.deepcopy(self.contract)
            self.data["tools"] = [t for t in self.data["tools"] if t["Name"] != gone]
            refused(message)
        self.data = copy.deepcopy(self.contract)
        path = self.root / docs.SKILL
        original = path.read_text()
        for wrong in ("`expire_in_days`", "`passwrod`", '`"passwrod" : 1`'):
            path.write_text(original + f"\nUse {wrong}.\n")
            refused("is no tool or argument")
        path.write_text(original + "\nUse `reset_password`.\n")
        refused("remove reset_password .*the skill names it")
        for fence in ("```", "  ```", "~~~"):
            path.write_text(f"{fence}sh\nan odd ` in a block\n{fence}\n" + original)
            docs.check_skill(self.root, self.data)
        path.write_text(original)
        self.data["quoted"].remove("updated_at")
        refused("remove updated_at from SKILL_TERMS: the Go code no longer has it")
        self.data = copy.deepcopy(self.contract)
        self.data["quoted"].append("example_term")
        with mock.patch.object(docs, "SKILL_TERMS", docs.SKILL_TERMS | {"example_term"}):
            refused("remove example_term from SKILL_TERMS: the skill does not name it")
        self.data = copy.deepcopy(self.contract)
        self.data["download"] *= 2
        path.write_text(original + f"\nSomething else (up to {docs.size(self.data['download'])}).\n")
        refused(rf"say `download_release` \(up to {docs.size(self.data['download'])}\)")
        path.write_text(original)
        self.data = copy.deepcopy(self.contract)
        with mock.patch.dict(docs.SKILL_OMITS, {"list_visits.limit": " "}):
            refused("give a reason for list_visits.limit")

    def test_command_checks_the_skill(self):
        path = self.root / docs.SKILL
        with mock.patch.object(docs, "ROOT", self.root), mock.patch.object(docs, "export", lambda: self.data):
            docs.main([])
            path.write_text(path.read_text().replace("`list_visits`", "the visit list"))
            with self.assertRaisesRegex(SystemExit, "name `list_visits`"):
                docs.main([])

    def test_unsupported_schema(self):
        for schema in ({}, {"properties": {"file": {"anyOf": []}}}):
            with self.assertRaisesRegex(ValueError, "example_tool"):
                docs.arguments("example_tool", schema)

    def test_config_drift(self):
        for name in ("compose.yaml", ".env.example"):
            path = self.root / name
            original = path.read_text()
            current = self.data["info"]["Upload"]["max_bytes"]
            path.write_text(original.replace(str(current), str(current + 1), 1))
            with self.assertRaisesRegex(ValueError, "FSERVER_MAX_UPLOAD_BYTES"):
                docs.sync(self.root, self.data)
            path.write_text(original)

    def test_visit_switch_drift(self):
        for name, old, new in (("compose.yaml", "FSERVER_RECORD_VISITS:-true", "FSERVER_RECORD_VISITS:-True"),
                               (".env.example", "# FSERVER_RECORD_VISITS=true\n", ""),
                               ("compose.yaml", "FSERVER_COUNTRY_SOURCE:-header", "FSERVER_COUNTRY_SOURCE:-dbip"),
                               ("compose.yaml", "FSERVER_COMMENTS:-true", "FSERVER_COMMENTS:-false"),
                               (".env.example", "# FSERVER_COMMENTS=true\n", ""),
                               ("compose.yaml", "FSERVER_AFTER_EXPIRY:-keep", "FSERVER_AFTER_EXPIRY:-delete"),
                               (".env.example", "# FSERVER_AFTER_EXPIRY=keep\n", ""),
                               (".env.example", "# FSERVER_COUNTRY_SOURCE=header\n", "")):
            path = self.root / name
            original = path.read_text()
            self.assertIn(old, original)
            path.write_text(original.replace(old, new))
            with self.assertRaisesRegex(ValueError, old.split(":-")[0].strip("# ").split("=")[0]):
                docs.sync(self.root, self.data)
            path.write_text(original)

    def test_bad_markers_prevent_both_writes(self):
        first = self.root / "README.md"
        original = first.read_bytes()
        self.data["download"] += 1
        second = self.root / "docs/MCP.md"
        text = second.read_text()
        marker = "<!-- END generated:limits -->"
        start = "<!-- BEGIN generated:limits -->"
        for broken in (text.replace(marker, ""), text + marker, marker + text.replace(marker, ""),
                       text.replace(start, start + "\n<!-- nested -->")):
            second.write_text(broken)
            with self.assertRaisesRegex(ValueError, "marker pair|nested"):
                docs.sync(self.root, self.data, write=True)
            self.assertEqual(first.read_bytes(), original)


if __name__ == "__main__":
    unittest.main()
