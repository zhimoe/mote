#!/usr/bin/env python3
"""Read an Excel workbook as text/JSON, showing formulas and cached values."""
from __future__ import annotations

import argparse
import json
import sys


def cell_value(formula_cell, value_cell):
    f = formula_cell.value if formula_cell is not None else None
    v = value_cell.value if value_cell is not None else None
    if isinstance(f, str) and f.startswith("="):
        return {"formula": f, "value": v}
    return f if f is not None else v


def main() -> int:
    parser = argparse.ArgumentParser(description="Read an .xlsx file.")
    parser.add_argument("path")
    parser.add_argument("--sheet", default="", help="Only read this sheet name")
    parser.add_argument("--max-rows", type=int, default=120)
    parser.add_argument("--max-cols", type=int, default=40)
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args()

    try:
        from openpyxl import load_workbook  # type: ignore
    except Exception as exc:
        print(f"error: openpyxl is unavailable: {exc}", file=sys.stderr)
        return 1
    try:
        wb_f = load_workbook(args.path, data_only=False, read_only=True)
        wb_v = load_workbook(args.path, data_only=True, read_only=True)
    except Exception as exc:
        print(f"error: cannot open {args.path}: {exc}", file=sys.stderr)
        return 1

    try:
        sheets = []
        names = [n for n in wb_f.sheetnames if not args.sheet or n == args.sheet]
        if not names:
            print(f"error: sheet {args.sheet!r} not found (sheets: {wb_f.sheetnames})", file=sys.stderr)
            return 1

        for name in names:
            wsf, wsv = wb_f[name], wb_v[name]
            rows = []
            truncated_rows = False
            max_cols = 0
            f_iter = wsf.iter_rows(values_only=False)
            v_iter = wsv.iter_rows(values_only=False)
            for r_idx, (row, vrow) in enumerate(zip(f_iter, v_iter), 1):
                if r_idx > args.max_rows:
                    truncated_rows = True
                    break
                out = []
                non_empty = False
                limit = min(len(row), args.max_cols)
                for c_idx in range(limit):
                    cell = row[c_idx]
                    vcell = vrow[c_idx] if c_idx < len(vrow) else None
                    val = cell_value(cell, vcell)
                    if val not in (None, ""):
                        non_empty = True
                    out.append(val)
                while out and out[-1] in (None, ""):
                    out.pop()
                if non_empty:
                    max_cols = max(max_cols, len(out))
                    rows.append(out)
            sheets.append(
                {
                    "sheet": name,
                    "rows_total": wsf.max_row,
                    "cols_total": wsf.max_column,
                    "truncated_rows": truncated_rows,
                    "rows": rows,
                    "max_cols": max_cols,
                }
            )
        sheet_names = list(wb_f.sheetnames)
    finally:
        wb_f.close()
        wb_v.close()

    if args.json:
        print(json.dumps({"path": args.path, "sheets": sheets}, ensure_ascii=False, indent=2, default=str))
        return 0

    print(f"Workbook: {args.path}")
    print(f"Sheets: {', '.join(sheet_names)}")
    for sheet in sheets:
        print(f"\n===== Sheet: {sheet['sheet']} (rows={sheet['rows_total']}, cols={sheet['cols_total']}) =====")
        for row in sheet["rows"]:
            cells = []
            for val in row:
                if isinstance(val, dict):
                    v = val.get("value")
                    cells.append(f"{val['formula']}" + (f" [{v}]" if v is not None else " [no cached value]"))
                elif val is None:
                    cells.append("")
                else:
                    cells.append(str(val))
            print("\t".join(cells))
        if sheet["truncated_rows"]:
            print(f"... truncated at {args.max_rows} rows (total {sheet['rows_total']})")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
