"""Offline release preparation tests; all writes use a disposable directory."""

from contextlib import redirect_stdout
from datetime import date
import io
from pathlib import Path
import tempfile
import unittest

import prepare_release as release

DAY = date(2026, 8, 2)
NOTES = "### Fixed\n\n- Keep an existing URL. [#1](https://example.com/issues/1)"
TEXT = f"""# Changelog

## [Unreleased]

{NOTES}

## [0.2.0] - 2026-08-01

- An earlier change.

[Unreleased]: {release.URL}/compare/v0.2.0...HEAD
[0.2.0]: {release.URL}/releases/tag/v0.2.0
"""


class PreparationTests(unittest.TestCase):
    def test_preview_write_and_repeat(self):
        with tempfile.TemporaryDirectory() as folder, redirect_stdout(io.StringIO()) as diff:
            root = Path(folder)
            path, install = root / "CHANGELOG.md", root / "docs/INSTALL.md"
            install.parent.mkdir()
            install.write_text("## Upgrades\n")
            path.write_text(TEXT)
            args = root, ["v0.2.0"], "0.2.1", DAY
            release.run(*args)
            self.assertIn("+## [0.2.1] - 2026-08-02", diff.getvalue())
            self.assertEqual(path.read_text(), TEXT)
            release.run(*args, write=True)
            result = path.read_text()
            self.assertIn("## [Unreleased]\n\n## [0.2.1] - 2026-08-02\n\n" + NOTES, result)
            self.assertIn("/compare/v0.2.0...v0.2.1", result)
            self.assertIn("/compare/v0.2.1...HEAD", result)
            with self.assertRaises(ValueError):
                release.run(*args, write=True)
            self.assertEqual(path.read_text(), result)
            self.assertEqual(install.read_text(), "## Upgrades\n")

    def test_minor_and_upgrade_note(self):
        note = "**Upgrading to the release with accounts (0.3.0):** do this first."
        result = release.prepare(TEXT, note, ["v0.2.0"], "0.3.0", DAY)
        self.assertIn("/compare/v0.2.0...v0.3.0", result)
        with self.assertRaisesRegex(ValueError, "upgrade note"):
            release.prepare(TEXT, note, ["v0.2.0"], "0.2.1", DAY)

    def test_wrong_version_or_tags(self):
        for version in ("0.2.0", "v0.2.1", "0.2.01", "0.2.2", "0.3.1", "1.0.0", "0.2.1-rc"):
            with self.subTest(version=version), self.assertRaises(ValueError):
                release.prepare(TEXT, "", ["v0.2.0"], version, DAY)
        for tags in ([], ["v0.1.0"], ["v0.2.0", "v0.2.1"], ["v0.2.0", "v0.3.0"]):
            with self.subTest(tags=tags), self.assertRaises(ValueError):
                release.prepare(TEXT, "", tags, "0.2.1", DAY)

    def test_empty_or_malformed(self):
        for bad in (TEXT.replace(NOTES, "### Fixed"), TEXT.replace("...HEAD", "...main"),
                    TEXT.replace("## [Unreleased]", "## [Unreleased]\n## [Unreleased]"),
                    TEXT.replace("2026-08-01", "2026-08-03"), TEXT + "[Unreleased]: invalid\n"):
            with self.assertRaises(ValueError):
                release.prepare(bad, "", ["v0.2.0"], "0.2.1", DAY)


if __name__ == "__main__":
    unittest.main()
