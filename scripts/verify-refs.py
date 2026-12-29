#!/usr/bin/env python3
"""Validate local file:line references and relative Markdown links in docs."""

from __future__ import annotations

import os
import re
import sys
from urllib.parse import unquote

REF_RE = re.compile(
    r"(?<![\w./-])([\w.-]+(?:/[\w.-]+)*\.[a-zA-Z][a-zA-Z0-9]*):(\d+)(?:[-–](\d+))?"
)
FENCE_RE = re.compile(r"```[\s\S]*?```|`[^`\n]+`")
MD_LINK_RE = re.compile(r"!?\[[^\]]*\]\(([^)\s]+)(?:\s+\"[^\"]*\")?\)")
LINE_ANCHOR_RE = re.compile(r"^L(\d+)(?:-L?(\d+))?$")
EXTERNAL_SCHEMES = ("http://", "https://", "mailto:", "tel:", "data:", "file://", "conversation://")


def _count_lines(full_path: str, cache: dict[str, int]) -> int:
    if full_path not in cache:
        with open(full_path, "r", encoding="utf-8", errors="replace") as f:
            cache[full_path] = sum(1 for _ in f)
    return cache[full_path]


def check_text(text: str, root: str, md_path: str | None = None) -> list[str]:
    errors: list[str] = []
    line_counts: dict[str, int] = {}
    real_root = os.path.realpath(root)
    base_dir = os.path.dirname(os.path.abspath(md_path)) if md_path else real_root

    for m in REF_RE.finditer(text):
        rel_path, line_str = m.group(1), m.group(2)
        line_no = int(line_str)
        end = int(m.group(3) or line_str)
        full_path = os.path.realpath(os.path.join(real_root, rel_path))
        if os.path.commonpath([real_root, full_path]) != real_root:
            errors.append(f"outside workspace: {m.group()}")
            continue
        if not os.path.isfile(full_path):
            errors.append(f"missing file: {rel_path}:{line_no}")
            continue
        total = _count_lines(full_path, line_counts)
        if not 1 <= line_no <= end <= total:
            errors.append(f"out-of-range line: {m.group()} (file has {total} lines)")

    stripped = FENCE_RE.sub("", text)
    for m in MD_LINK_RE.finditer(stripped):
        raw_target = m.group(1).strip()
        if raw_target.startswith("<") and raw_target.endswith(">"):
            raw_target = raw_target[1:-1].strip()
        if not raw_target or raw_target.startswith("#") or raw_target.startswith(EXTERNAL_SCHEMES):
            continue
        path_part, _, fragment = raw_target.partition("#")
        path_part, _, _ = path_part.partition("?")
        path_part = unquote(path_part)
        if not path_part:
            continue
        if path_part.startswith("/"):
            candidate = os.path.realpath(os.path.join(real_root, path_part.lstrip("/")))
        else:
            candidate = os.path.realpath(os.path.join(base_dir, path_part))
        if os.path.commonpath([real_root, candidate]) != real_root:
            errors.append(f"outside workspace link: {raw_target}")
            continue
        if not os.path.exists(candidate):
            errors.append(f"missing link target: {raw_target}")
            continue
        if fragment and os.path.isfile(candidate):
            lm = LINE_ANCHOR_RE.match(fragment)
            if lm:
                start_ln = int(lm.group(1))
                end_ln = int(lm.group(2) or lm.group(1))
                total = _count_lines(candidate, line_counts)
                if not 1 <= start_ln <= end_ln <= total:
                    errors.append(f"out-of-range link anchor: {raw_target} (file has {total} lines)")

    return errors


def main(argv: list[str]) -> int:
    if len(argv) < 2:
        print("usage: verify-refs.py <markdown-file> [workspace-root]", file=sys.stderr)
        return 2
    md_path = argv[1]
    root = argv[2] if len(argv) > 2 else os.getcwd()
    with open(md_path, "r", encoding="utf-8") as f:
        text = f.read()
    errors = check_text(text, root, md_path=md_path)
    if errors:
        for e in errors:
            print(f"{md_path}: {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
