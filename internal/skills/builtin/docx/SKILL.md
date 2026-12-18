---
name: docx
description: Use whenever the user wants to read, extract, create, or edit Word documents (.docx or .dotx): reports, memos, letters, templates, tables of contents, headings, page numbers, tracked changes, or comments. Do not use for PDFs or spreadsheets.
---

# DOCX processing

The managed Python environment on `PATH` (`python`) already includes `python-docx`. Import it directly; do not run `pip install` for it.

The skill directory is the parent of the `Path` reported by `load_skill`.

## Read a document

Use the bundled reader:

```sh
python "<skill-dir>/scripts/read_docx.py" document.docx
```

It prints headings, paragraphs, lists, and tables in document order. For a quick Markdown conversion, `pandoc -t markdown document.docx` works when `pandoc` is installed.

## Create a document

```python
from docx import Document
from docx.shared import Pt, Inches

doc = Document()
doc.add_heading("Report title", level=0)
doc.add_paragraph("Body paragraph.")
table = doc.add_table(rows=1, cols=2)
table.style = "Table Grid"
table.rows[0].cells[0].text = "Item"
table.rows[0].cells[1].text = "Value"
table.add_row().cells[0].text = "Total"
doc.save("report.docx")
```

Practical rules:

- Reopen and verify the saved document; check paragraph and table text matches what was requested.
- Use built-in heading styles (`add_heading`) rather than manual bold text so navigation and tables of contents work.
- Do not put line breaks in `\n` strings when you need separate paragraphs; call `add_paragraph` per paragraph.
- Keep fonts explicit when a template or user specifies them (for example `run.font.name = "Arial"`; for East Asian text also set the `w:eastAsia` font via `rPr.rFonts`).
- Insert images with `doc.add_picture(path, width=Inches(5))` and verify the image file exists first.

## Edit an existing document

Open with `Document("input.docx")`, locate paragraphs/tables by text, mutate, and save to a new path unless the user asked to overwrite. Preserve existing styles and section setup. For tracked-change/comment heavy editing, `python-docx` has limited support; edit WordprocessingML XML (`word/document.xml`) inside the ZIP carefully, or state the limitation.

Legacy `.doc` files cannot be opened by `python-docx`; convert first with `soffice --headless --convert-to docx` when LibreOffice is installed.

## Verify

```sh
python "<skill-dir>/scripts/read_docx.py" output.docx | head -40
```

If `soffice` is available, a visual check via `soffice --headless --convert-to pdf output.docx` followed by rendering is recommended for polished deliverables.
