---
name: pptx
description: Use whenever a .pptx or .potx file is involved as input or output: reading or extracting slide text/notes, creating presentations or slide decks, editing or updating existing decks, or working with templates and layouts.
---

# PPTX processing

The managed Python environment on `PATH` (`python`) already includes `python-pptx`. Import it directly; do not run `pip install` for it.

The skill directory is the parent of the `Path` reported by `load_skill`.

## Read a presentation

```sh
python "<skill-dir>/scripts/read_pptx.py" deck.pptx
python "<skill-dir>/scripts/read_pptx.py" deck.pptx --json
```

It prints each slide's shapes, tables, charts (where exposed), and speaker notes in order.

## Create a presentation

```python
from pptx import Presentation
from pptx.util import Inches, Pt

prs = Presentation()
prs.slide_width = Inches(13.333)   # 16:9; default is 4:3
prs.slide_height = Inches(7.5)
slide = prs.slides.add_slide(prs.slide_layouts[1])  # Title and Content
slide.shapes.title.text = "Quarterly review"
slide.placeholders[1].text = "Revenue grew 12%\nChurn held flat"
body = slide.placeholders[1].text_frame
for para in body.paragraphs:
    for run in para.runs:
        run.font.size = Pt(20)
prs.save("deck.pptx")
```

Practical rules:

- Set `slide_width`/`slide_height` before adding slides for 16:9 decks.
- Prefer placeholder layouts (`prs.slide_layouts`) for consistent titles and structure; use a blank layout with explicit `add_textbox` only for custom layouts.
- Do not put a literal bullet character in a paragraph; use paragraph levels (`para.level = 0`).
- Add speaker notes with `slide.notes_slide.notes_text_frame.text = "..."`.
- Add tables via `slide.shapes.add_table(rows, cols, left, top, width, height)` and set cell text individually; set column widths explicitly.
- Add charts with `chart_data = CategoryChartData()` and `slide.shapes.add_chart(XL_CHART_TYPE.COLUMN_CLUSTERED, ...)`; keep charts native rather than pasted images when possible.
- For images, verify the file exists; use `slide.shapes.add_picture(path, left, top, width=...)`.
- To edit an existing deck or template, load it with `Presentation("template.pptx")` and modify shapes/placeholders in place; do not rebuild from scratch if the user wants the template preserved.
- Match fonts and colors from the existing deck when editing.

## Verify

```sh
python "<skill-dir>/scripts/read_pptx.py" deck.pptx
```

Confirm slide count, titles, and key text. If LibreOffice (`soffice`) is installed, convert to PDF for a visual check of layout and overflow.
