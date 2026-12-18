#!/usr/bin/env python3
"""Extract text and tables from a PDF.

Usage:
  python extract_pdf.py FILE [--pages 1-3,5] [--layout] [--tables] [--json]

Falls back to pypdf when pdfplumber is unavailable.
"""
from __future__ import annotations

import argparse
import json
import sys


def parse_pages(spec: str | None, total: int) -> list[int]:
    if not spec:
        return list(range(total))
    chosen: list[int] = []
    for part in spec.split(","):
        part = part.strip()
        if not part:
            continue
        if "-" in part:
            start, end = part.split("-", 1)
            lo = max(1, int(start))
            hi = min(total, int(end))
            chosen.extend(range(lo - 1, hi))
        else:
            idx = int(part)
            if 1 <= idx <= total:
                chosen.append(idx - 1)
    seen: set[int] = set()
    out: list[int] = []
    for idx in chosen:
        if idx not in seen:
            seen.add(idx)
            out.append(idx)
    return out


def table_markdown(rows: list[list[object]]) -> str:
    if not rows:
        return ""
    cleaned = [["" if cell is None else str(cell).replace("\n", " ").strip() for cell in row] for row in rows]
    width = max(len(row) for row in cleaned)
    cleaned = [row + [""] * (width - len(row)) for row in cleaned]
    lines = ["| " + " | ".join(cleaned[0]) + " |", "| " + " | ".join(["---"] * width) + " |"]
    for row in cleaned[1:]:
        lines.append("| " + " | ".join(row) + " |")
    return "\n".join(lines)


def extract_with_pdfplumber(path: str, pages: list[int], layout: bool, want_tables: bool) -> dict:
    import pdfplumber  # type: ignore

    result: dict = {"engine": "pdfplumber", "page_count": 0, "pages": []}
    with pdfplumber.open(path) as pdf:
        total = len(pdf.pages)
        result["page_count"] = total
        result["metadata"] = {k: str(v) for k, v in (pdf.metadata or {}).items() if v is not None}
        indices = pages if pages else list(range(total))
        for idx in indices:
            if idx < 0 or idx >= total:
                continue
            page = pdf.pages[idx]
            text = page.extract_text(layout=layout) or ""
            tables = page.extract_tables() if want_tables else []
            result["pages"].append(
                {
                    "page": idx + 1,
                    "text": text,
                    "tables": [[["" if c is None else str(c) for c in row] for row in table] for table in tables],
                }
            )
    return result


def extract_with_pypdf(path: str, pages: list[int]) -> dict:
    from pypdf import PdfReader  # type: ignore

    reader = PdfReader(path)
    total = len(reader.pages)
    result: dict = {"engine": "pypdf", "page_count": total, "pages": []}
    meta = reader.metadata or {}
    result["metadata"] = {str(k).lstrip("/"): str(v) for k, v in meta.items() if v is not None}
    indices = pages if pages else list(range(total))
    for idx in indices:
        if idx < 0 or idx >= total:
            continue
        result["pages"].append({"page": idx + 1, "text": reader.pages[idx].extract_text() or "", "tables": []})
    return result


def main() -> int:
    parser = argparse.ArgumentParser(description="Extract text/tables from a PDF.")
    parser.add_argument("path")
    parser.add_argument("--pages", default="", help="1-based pages/ranges, e.g. 1-3,5")
    parser.add_argument("--layout", action="store_true", help="Preserve layout (pdfplumber)")
    parser.add_argument("--tables", action="store_true", help="Extract tables (pdfplumber)")
    parser.add_argument("--json", action="store_true", help="Print JSON")
    args = parser.parse_args()

    try:
        from pypdf import PdfReader  # type: ignore

        total = len(PdfReader(args.path).pages)
    except Exception as exc:  # pragma: no cover - import or file errors
        print(f"error: cannot open PDF: {exc}", file=sys.stderr)
        return 1

    pages = parse_pages(args.pages or None, total)
    try:
        data = extract_with_pdfplumber(args.path, pages, args.layout, args.tables or args.json)
    except Exception as exc:
        try:
            data = extract_with_pypdf(args.path, pages)
            if args.tables:
                print(f"warning: table extraction unavailable ({exc})", file=sys.stderr)
        except Exception as inner:
            print(f"error: {inner}", file=sys.stderr)
            return 1

    if args.json:
        print(json.dumps(data, ensure_ascii=False, indent=2))
        return 0

    print(f"PDF: {args.path}")
    print(f"Pages: {data['page_count']} | engine: {data['engine']}")
    if data.get("metadata"):
        print("Metadata: " + ", ".join(f"{k}={v}" for k, v in data["metadata"].items()))
    any_text = False
    for page in data["pages"]:
        text = page.get("text") or ""
        print(f"\n===== Page {page['page']} =====")
        if text.strip():
            any_text = True
            print(text)
        else:
            print("[no extractable text — page may be scanned/image-based]")
        for table in page.get("tables") or []:
            print("\n[table]")
            print(table_markdown(table))
    if not any_text and data["page_count"] and len(data["pages"]) == data["page_count"]:
        print("\nwarning: no extractable text in any page (scanned PDF or unsupported encoding)", file=sys.stderr)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
