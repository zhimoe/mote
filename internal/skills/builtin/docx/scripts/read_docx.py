#!/usr/bin/env python3
"""Print a .docx document as Markdown-ish text, including tables, in document order."""
from __future__ import annotations

import sys


def cell_text(cell) -> str:
    return " ".join(p.text.strip() for p in cell.paragraphs if p.text.strip()).replace("|", "\\|")


def table_block(table) -> list[str]:
    rows = [[cell_text(cell) for cell in row.cells] for row in table.rows]
    if not rows:
        return []
    width = max(len(r) for r in rows)
    rows = [r + [""] * (width - len(r)) for r in rows]
    out = ["| " + " | ".join(rows[0]) + " |", "| " + " | ".join(["---"] * width) + " |"]
    out.extend("| " + " | ".join(r) + " |" for r in rows[1:])
    return out


def main() -> int:
    if len(sys.argv) != 2:
        print("usage: read_docx.py FILE.docx", file=sys.stderr)
        return 2
    path = sys.argv[1]
    try:
        from docx import Document  # type: ignore
        from docx.oxml.ns import qn  # type: ignore
        from docx.table import Table  # type: ignore
        from docx.text.paragraph import Paragraph  # type: ignore
    except Exception as exc:
        print(f"error: python-docx is unavailable: {exc}", file=sys.stderr)
        return 1
    try:
        doc = Document(path)
    except Exception as exc:
        print(f"error: cannot open {path}: {exc}", file=sys.stderr)
        return 1

    print(f"# {path}")
    for child in doc.element.body.iterchildren():
        if child.tag == qn("w:p"):
            para = Paragraph(child, doc)
            text = para.text.strip()
            if not text:
                continue
            style = (para.style.name if para.style is not None else "") or ""
            low = style.lower()
            if low.startswith("heading") or low == "title":
                level = 1
                digits = "".join(ch for ch in style if ch.isdigit())
                if digits:
                    level = max(1, min(6, int(digits)))
                print("\n" + "#" * level + " " + text)
            elif "list" in low:
                print(f"- {text}")
            else:
                print(text)
        elif child.tag == qn("w:tbl"):
            table = Table(child, doc)
            print()
            print("\n".join(table_block(table)))
            print()

    core = doc.core_properties
    if core.title or core.author:
        print(f"\n[core properties] title={core.title or ''!r} author={core.author or ''!r}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
