#!/usr/bin/env python3
"""只读核对两库评审稿 schema.sql 的基线与逐字段中文注释覆盖（任务 3.1）。

统计是运行时 SQL 对齐的静态依据，不代表 MDB-G1 同条件复测或结构冻结。
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
FILES = (ROOT / "database/meter/schema.sql", ROOT / "database/task_tariff/schema.sql")
EXPECTED = {"tables": 8, "columns": 119, "notes": 119, "constraints": 57,
            "indexes": 8, "foreign_keys": 5, "functions": 2, "triggers": 2}


def scan(path: Path) -> dict[str, int]:
    lines = path.read_text(encoding="utf-8").splitlines()
    result = {key: 0 for key in EXPECTED}
    result["tables"] = len(re.findall(r"CREATE TABLE\s+(?:IF NOT EXISTS\s+)?([\w.]+)", "\n".join(lines)))
    result["constraints"] = len(re.findall(r"CONSTRAINT\s+\w+", "\n".join(lines)))
    result["indexes"] = len(re.findall(r"CREATE\s+(?:UNIQUE\s+)?INDEX", "\n".join(lines)))
    result["foreign_keys"] = len(re.findall(r"FOREIGN KEY", "\n".join(lines)))
    result["functions"] = len(re.findall(r"CREATE\s+(?:OR REPLACE\s+)?FUNCTION", "\n".join(lines)))
    result["triggers"] = len(re.findall(r"CREATE\s+TRIGGER", "\n".join(lines)))
    in_table = False
    in_exclude = False
    depth = 0
    for number, line in enumerate(lines):
        if re.match(r"\s*CREATE TABLE", line):
            in_table, depth = True, 0
        if not in_table:
            continue
        depth += line.count("(") - line.count(")")
        stripped = line.strip()
        if "EXCLUDE USING gist (" in stripped:
            in_exclude = True
        elif in_exclude and stripped.startswith("),"):
            in_exclude = False
        if not in_exclude and stripped and not stripped.startswith(
                ("--", "CONSTRAINT", "CREATE", "EXCLUDE", "PRIMARY", "UNIQUE", "CHECK")) \
                and re.match(r"^[a-z_][a-z0-9_]*\s+", stripped):
            result["columns"] += 1
            if number > 0 and lines[number - 1].strip().startswith("--"):
                result["notes"] += 1
        if depth == 0 and stripped.endswith(";"):
            in_table = False
    return result


def main() -> int:
    total = {key: 0 for key in EXPECTED}
    issues: list[str] = []
    for path in FILES:
        text = path.read_text(encoding="utf-8")
        if "评审稿，非冻结" not in text:
            issues.append(f"{path.name}: missing review/non-frozen marker")
        counts = scan(path)
        for key, value in counts.items():
            total[key] += value
        print(f"{path.name}: " + ", ".join(f"{k}={v}" for k, v in counts.items()))
    print("total: " + ", ".join(f"{k}={v}" for k, v in total.items()))
    for key, want in EXPECTED.items():
        if total[key] != want:
            issues.append(f"{key}={total[key]} want={want}")
    if total["columns"] != total["notes"]:
        issues.append("field-level Chinese note coverage is incomplete")
    print(f"violations: {len(issues)}")
    for issue in issues:
        print("  -", issue)
    return 1 if issues else 0


if __name__ == "__main__":
    sys.exit(main())
