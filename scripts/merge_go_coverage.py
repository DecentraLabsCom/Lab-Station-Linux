#!/usr/bin/env python3
"""Merge Go coverprofiles by taking the union of blocks reached in each run."""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

_BLOCK = re.compile(r"^.+:\d+\.\d+,\d+\.\d+ \d+ \d+$")
_MODE_ORDER = {"set": 0, "count": 1, "atomic": 2}


def read_profile(path: Path) -> tuple[str, dict[str, int]]:
    lines = path.read_text(encoding="utf-8").splitlines()
    if not lines or not lines[0].startswith("mode: "):
        raise ValueError(f"{path}: missing Go coverage mode header")
    mode = lines[0][6:]
    if mode not in _MODE_ORDER:
        raise ValueError(f"{path}: unsupported Go coverage mode {mode!r}")

    blocks: dict[str, int] = {}
    for line_number, line in enumerate(lines[1:], start=2):
        if not _BLOCK.fullmatch(line):
            raise ValueError(f"{path}:{line_number}: malformed coverage block")
        key, count_text = line.rsplit(" ", 1)
        count = int(count_text)
        if key in blocks:
            raise ValueError(f"{path}:{line_number}: duplicate coverage block")
        blocks[key] = count
    return mode, blocks


def merge_profiles(inputs: list[Path], output: Path) -> None:
    if not inputs:
        raise ValueError("at least one Go coverage profile is required")

    modes: list[str] = []
    merged: dict[str, int] = {}
    for path in inputs:
        mode, blocks = read_profile(path)
        modes.append(mode)
        for key, count in blocks.items():
            merged[key] = max(merged.get(key, 0), count)

    # Counts from separate runs are not additive evidence. A block is covered
    # when any profile reached it, so max preserves the union for Go's report.
    output.parent.mkdir(parents=True, exist_ok=True)
    mode = max(modes, key=_MODE_ORDER.__getitem__)
    output.write_text(
        "mode: " + mode + "\n" + "".join(f"{key} {merged[key]}\n" for key in sorted(merged)),
        encoding="utf-8",
    )


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    parser.add_argument("profiles", type=Path, nargs="+")
    args = parser.parse_args()
    try:
        merge_profiles(args.profiles, args.output)
    except (OSError, ValueError) as error:
        print(error, file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
