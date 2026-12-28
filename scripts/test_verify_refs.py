from pathlib import Path
import runpy
import tempfile
import unittest

check_text = runpy.run_path(str(Path(__file__).with_name("verify-refs.py")))["check_text"]


class References(unittest.TestCase):
    def test_ranges_and_root_files(self):
        with tempfile.TemporaryDirectory() as root:
            for name in ("README.md", "TODO.md", "docs/项目目标与架构.md", "internal/cli.go"):
                path = Path(root, name)
                path.parent.mkdir(exist_ok=True)
                path.write_text("first\nsecond", encoding="utf-8")
                self.assertEqual(check_text(f"`{name}:1-2`", root), [])
                for lines in ("0", "3", "2-1", "1-3"):
                    self.assertEqual(len(check_text(f"`{name}:{lines}`", root)), 1)
            self.assertEqual(len(check_text("missing.go:2 ../other.md:3", root)), 2)

    def test_markdown_relative_links_and_anchors(self):
        with tempfile.TemporaryDirectory() as root:
            doc = Path(root, "docs", "guide.md")
            target = Path(root, "internal", "cli.go")
            sibling = Path(root, "docs", "api.md")
            doc.parent.mkdir(parents=True, exist_ok=True)
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text("package cli\n// line 2\n", encoding="utf-8")
            sibling.write_text("# API\n", encoding="utf-8")

            valid = (
                "[cli](../internal/cli.go#L1-L2) "
                "[api](api.md#overview) "
                "[ext](https://example.com/x) "
                "`[ignored](missing-in-code.md)`"
            )
            self.assertEqual(check_text(valid, root, md_path=str(doc)), [])
            self.assertEqual(len(check_text("[bad](missing.md)", root, md_path=str(doc))), 1)
            self.assertEqual(len(check_text("[range](../internal/cli.go#L1-L5)", root, md_path=str(doc))), 1)
            self.assertEqual(len(check_text("[escape](../../outside.md)", root, md_path=str(doc))), 1)
