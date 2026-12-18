#!/usr/bin/env python3
"""Print slide text, tables, and speaker notes from a .pptx/.potx file."""
from __future__ import annotations

import argparse
import json
import sys


def shape_texts(shape):
    out = []
    if getattr(shape, "has_text_frame", False) and shape.has_text_frame:
        text = shape.text_frame.text.strip()
        if text:
            out.append(text)
    if getattr(shape, "has_table", False) and shape.has_table:
        rows = []
        for row in shape.table.rows:
            rows.append([cell.text.strip() for cell in row.cells])
        out.append({"table": rows})
    if getattr(shape, "has_chart", False) and shape.has_chart:
        chart = shape.chart
        try:
            cats = [str(c) for c in chart.plots[0].categories]
            series = []
            for s in chart.series:
                series.append({"name": s.name, "values": list(s.values)})
            out.append({"chart": {"categories": cats, "series": series}})
        except Exception:
            out.append({"chart": "(chart present; data not readable)"})
    if getattr(shape, "shapes", None):
        for child in shape.shapes:
            out.extend(shape_texts(child))
    return out


def main() -> int:
    parser = argparse.ArgumentParser(description="Read a PowerPoint deck.")
    parser.add_argument("path")
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args()
    try:
        from pptx import Presentation  # type: ignore
    except Exception as exc:
        print(f"error: python-pptx is unavailable: {exc}", file=sys.stderr)
        return 1
    try:
        prs = Presentation(args.path)
    except Exception as exc:
        print(f"error: cannot open {args.path}: {exc}", file=sys.stderr)
        return 1

    slides = []
    for index, slide in enumerate(prs.slides, 1):
        items = []
        for shape in slide.shapes:
            items.extend(shape_texts(shape))
        notes = ""
        try:
            if slide.has_notes_slide:
                notes = slide.notes_slide.notes_text_frame.text.strip()
        except Exception:
            notes = ""
        slides.append({"slide": index, "items": items, "notes": notes})

    if args.json:
        print(
            json.dumps(
                {
                    "path": args.path,
                    "slide_count": len(slides),
                    "size_emu": [prs.slide_width, prs.slide_height],
                    "slides": slides,
                },
                ensure_ascii=False,
                indent=2,
                default=str,
            )
        )
        return 0

    print(f"Presentation: {args.path} ({len(slides)} slides)")
    for slide in slides:
        print(f"\n===== Slide {slide['slide']} =====")
        for item in slide["items"]:
            if isinstance(item, str):
                print(item)
            elif "table" in item:
                rows = item["table"]
                for row in rows:
                    print(" | ".join(row))
            else:
                print(json.dumps(item, ensure_ascii=False))
        if slide["notes"]:
            print(f"[notes] {slide['notes']}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
