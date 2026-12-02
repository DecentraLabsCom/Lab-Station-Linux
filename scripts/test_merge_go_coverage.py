from __future__ import annotations

import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).with_name("merge_go_coverage.py")


class MergeGoCoverageTests(unittest.TestCase):
    def run_merge(self, root: Path, *profiles: Path) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            [sys.executable, str(SCRIPT), str(root / "merged.cover"), *(str(p) for p in profiles)],
            capture_output=True,
            text=True,
            check=False,
        )

    def test_merges_coverage_union_across_different_modes(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            first = root / "unit.cover"
            second = root / "setup.cover"
            first.write_text("mode: atomic\npkg/a.go:1.1,2.1 3 0\npkg/a.go:2.2,3.1 1 4\n")
            second.write_text("mode: set\npkg/a.go:1.1,2.1 3 1\npkg/b.go:8.1,9.1 2 1\n")

            result = self.run_merge(root, first, second)

            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(
                (root / "merged.cover").read_text(),
                "mode: atomic\npkg/a.go:1.1,2.1 3 1\npkg/a.go:2.2,3.1 1 4\npkg/b.go:8.1,9.1 2 1\n",
            )

    def test_uses_max_count_instead_of_double_counting_the_same_block(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            first = root / "first.cover"
            second = root / "second.cover"
            first.write_text("mode: count\npkg/a.go:1.1,2.1 3 5\n")
            second.write_text("mode: count\npkg/a.go:1.1,2.1 3 2\n")

            result = self.run_merge(root, first, second)

            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual((root / "merged.cover").read_text(), "mode: count\npkg/a.go:1.1,2.1 3 5\n")

    def test_rejects_malformed_profiles_without_creating_output(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            malformed = root / "bad.cover"
            malformed.write_text("mode: atomic\nthis is not a Go coverage block\n")

            result = self.run_merge(root, malformed)

            self.assertEqual(result.returncode, 2)
            self.assertIn("malformed coverage block", result.stderr)
            self.assertFalse((root / "merged.cover").exists())

    def test_rejects_duplicate_blocks_in_one_input(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            duplicate = root / "duplicate.cover"
            row = "pkg/a.go:1.1,2.1 3 1"
            duplicate.write_text(f"mode: set\n{row}\n{row}\n")

            result = self.run_merge(root, duplicate)

            self.assertEqual(result.returncode, 2)
            self.assertIn("duplicate coverage block", result.stderr)


if __name__ == "__main__":
    unittest.main()
