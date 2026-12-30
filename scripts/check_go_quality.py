#!/usr/bin/env python3
"""可复验的 Go 质量与分层静态门禁（04 规范 §3.1/§5、设计 D12）。

只检查新分层目录下的手写 Go，输出逐项统计；违规时以非零码退出。
不作为真实联验、结构冻结或生产放行证据。
"""

from __future__ import annotations

import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SCOPES = ("cmd/metering", "internal/domain", "internal/application",
          "internal/infrastructure", "internal/transport", "internal/platform/specconst",
          "internal/integration")
MAX_COLUMNS = 120
MAX_FUNCTION_LINES = 80
MIN_CHINESE_RATIO = 0.30
CHINESE = re.compile(r"[\u4e00-\u9fff]")
LAYER_RULES = {
    "internal/domain": (r"net/http|database/sql|pgx|internal/(transport|infrastructure)",),
    "internal/transport": (r"database/sql|pgx|UPDATE\s+meter|INSERT\s+INTO\s+meter",),
    "internal/application": (r"internal/(transport|infrastructure)",),
    "internal/infrastructure/meterstore": (
        r"task_tariff\.|internal/infrastructure/tariffstore",),
    "internal/infrastructure/tariffstore": (
        r"meter\.|internal/infrastructure/meterstore",),
    "internal/infrastructure/dbconn": (
        r"meter\.|task_tariff\.|internal/infrastructure/(meterstore|tariffstore)",),
    "internal/integration": (
        r"database/sql", r"INSERT\s+INTO\s+meter", r"UPDATE\s+meter",
        r"DELETE\s+FROM\s+meter", r"task_tariff\."),
}
STORE_PACKAGES = ("meterstore", "tariffstore", "dbconn")
TRANSACTION_SOURCE = ROOT / "internal/application/admission.go"
NETWORK_PORTS = ("net/http", "http.Client", "EvidenceReader", "FinalUsage", "httptest")
PREFLIGHT_INDEPENDENT = (
    "internal/application/admission.go", "internal/application/finalization.go",
    "internal/application/reconciliation.go", "cmd/metering/admission.go",
    "cmd/metering/finalization.go", "cmd/metering/reconciliation.go",
)
PREFLIGHT_PORTS = ("TariffProjection", "BudgetProjection", "CheckTaskBudget",
                   "getCurrentTaskTariff", "CurrentTariff")
CROSS_DB_SQL = re.compile(r"`([^`]*)`", re.S)
SQL_KEYWORDS = re.compile(r"\b(SELECT|INSERT|UPDATE|DELETE|JOIN|FOREIGN\s+KEY)\b", re.I)


def go_files() -> list[Path]:
    return sorted(p for scope in SCOPES for p in (ROOT / scope).rglob("*.go"))


def check_gofmt(files: list[Path]) -> list[str]:
    out = subprocess.run(["gofmt", "-l", *map(str, files)], capture_output=True, text=True, check=False)
    return [f"gofmt: {line}" for line in out.stdout.splitlines() if line]


def check_lines(files: list[Path]) -> tuple[list[str], dict[str, int]]:
    issues: list[str] = []
    stats = {"files": len(files), "lines": 0, "comments": 0, "chinese_comments": 0,
             "functions": 0, "max_function_lines": 0}
    for path in files:
        lines = path.read_text(encoding="utf-8").splitlines()
        stats["lines"] += len(lines)
        for number, line in enumerate(lines, 1):
            if len(line) > MAX_COLUMNS:
                issues.append(f"{path.relative_to(ROOT)}:{number} columns={len(line)}")
            if line.strip().startswith("//"):
                stats["comments"] += 1
                if CHINESE.search(line):
                    stats["chinese_comments"] += 1
        stats["functions"] += len([line for line in lines if re.match(r"^func\s", line)])
        issues.extend(check_functions(path, lines, stats))
    return issues, stats


def check_functions(path: Path, lines: list[str], stats: dict[str, int]) -> list[str]:
    issues: list[str] = []
    start: int | None = None
    depth = 0
    for number, line in enumerate(lines, 1):
        if re.match(r"^func\s", line):
            start = number
            depth = line.count("{") - line.count("}")
        elif start is not None:
            depth += line.count("{") - line.count("}")
            if depth <= 0:
                length = number - start + 1
                stats["max_function_lines"] = max(stats["max_function_lines"], length)
                if length > MAX_FUNCTION_LINES:
                    issues.append(f"{path.relative_to(ROOT)}:{start} function lines={length}")
                start = None
    return issues


def check_named_constants(files: list[Path]) -> list[str]:
    """业务常值须在 const 声明确名；const 块之外的多位数字字面视为违规。"""
    issues: list[str] = []
    literal = re.compile(r"(?<![\w.])\d{3,}(?![\w.])")
    for path in files:
        if path.name.endswith("_test.go"):
            continue
        in_const = False
        for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
            code = line.split("//", 1)[0]
            stripped = code.strip()
            if stripped.startswith(("const (", "const\t(", "var (", "var\t(")):
                in_const = True
            elif in_const and stripped == ")":
                in_const = False
            if in_const or not stripped or stripped.startswith("//"):
                continue
            if literal.search(code):
                issues.append(f"{path.relative_to(ROOT)}:{number} unnamed business constant")
    return issues


def check_layers(files: list[Path]) -> list[str]:
    issues: list[str] = []
    for path in files:
        rel = path.relative_to(ROOT).as_posix()
        for scope, rules in LAYER_RULES.items():
            if not rel.startswith(scope + "/"):
                continue
            text = path.read_text(encoding="utf-8")
            for rule in rules:
                if re.search(rule, text):
                    issues.append(f"{rel}: forbidden dependency /{rule}/")
    return issues


def check_cross_database(files: list[Path]) -> tuple[list[str], int]:
    """同一 SQL 常量不得同时引用两个库，也不得声明跨库外键或联表。"""
    issues: list[str] = []
    fragments = 0
    for path in files:
        rel = path.relative_to(ROOT).as_posix()
        for sql in CROSS_DB_SQL.findall(path.read_text(encoding="utf-8")):
            if not SQL_KEYWORDS.search(sql):
                continue
            fragments += 1
            if "meter." in sql and "task_tariff." in sql:
                issues.append(f"{rel}: cross-database SQL constant")
            cross_schema = "meter." in sql and "task_tariff." in sql
            if re.search(r"FOREIGN\s+KEY", sql, re.I) or \
                    (cross_schema and re.search(r"\bJOIN\b", sql, re.I)):
                issues.append(f"{rel}: cross-database foreign key or JOIN")
    return issues, fragments


def check_store_isolation() -> tuple[list[str], int]:
    """两库仓储各自成包；根包只留非库专属的出站适配器。"""
    issues: list[str] = []
    root = ROOT / "internal/infrastructure"
    files = 0
    for name in STORE_PACKAGES:
        paths = sorted((root / name).glob("*.go"))
        files += len(paths)
        if not paths:
            issues.append(f"internal/infrastructure/{name}: isolated package empty")
    extra = sorted(p.name for p in root.glob("*.go") if not p.name.startswith("outbound"))
    if extra:
        issues.append(f"internal/infrastructure root must stay adapter-only: {extra}")
    return issues, files


def check_shared_write_account(files: list[Path]) -> list[str]:
    """两库连接目标必须显式区分，且不得由同一次 OpenDB 承载。"""
    issues: list[str] = []
    config = ROOT / "cmd/metering/config.go"
    if "dbconn.DistinctTargets(" not in config.read_text(encoding="utf-8"):
        issues.append("cmd/metering/config.go: missing distinct target validation")
    for path in files:
        for call in re.findall(r"OpenDB\(([^)]*)\)", path.read_text(encoding="utf-8"), re.S):
            if "MeterDSN" in call and "TariffDSN" in call:
                issues.append(f"{path.relative_to(ROOT)}: shared write account")
    return issues


def check_coded_errors(files: list[Path]) -> tuple[list[str], int]:
    """层间错误必须带已登记码；禁止裸 errors.New 或不保留原因链的 fmt.Errorf。"""
    issues: list[str] = []
    constructors = 0
    for path in files:
        if path.name.endswith("_test.go"):
            continue
        rel = path.relative_to(ROOT)
        for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
            constructors += line.count("specconst.Fail(")
            if "errors.New(" in line:
                issues.append(f"{rel}:{number} uncoded errors.New")
            if "fmt.Errorf(" in line and "%w" not in line:
                issues.append(f"{rel}:{number} fmt.Errorf without reason chain")
    return issues, constructors


def check_transaction_network() -> tuple[list[str], int]:
    """合并准入事务用例不得持有出站客户端或证据读取端口，持锁期间无网络调用。"""
    text = TRANSACTION_SOURCE.read_text(encoding="utf-8")
    hits = [name for name in NETWORK_PORTS if name in text]
    rel = TRANSACTION_SOURCE.relative_to(ROOT)
    return [f"{rel}: network port {name} in local transaction" for name in hits], len(hits)


def check_preflight_independence() -> tuple[list[str], int]:
    """准入、结算与对账链不得串行调用预检或引用当前费率投影。"""
    issues: list[str] = []
    refs = 0
    for rel in PREFLIGHT_INDEPENDENT:
        text = (ROOT / rel).read_text(encoding="utf-8")
        for name in PREFLIGHT_PORTS:
            if name in text:
                issues.append(f"{rel}: preflight prerequisite {name}")
                refs += 1
    return issues, refs


def main() -> int:
    files = go_files()
    cross_issues, sql_fragments = check_cross_database(files)
    shared_issues = check_shared_write_account(files)
    isolation_issues, store_files = check_store_isolation()
    network_issues, network_refs = check_transaction_network()
    coded_issues, coded_constructors = check_coded_errors(files)
    preflight_issues, preflight_refs = check_preflight_independence()
    issues = (check_gofmt(files) + cross_issues + shared_issues + isolation_issues +
              network_issues + coded_issues + preflight_issues)
    line_issues, stats = check_lines(files)
    issues += line_issues + check_layers(files) + check_named_constants(files)
    issues += [f"{p.relative_to(ROOT)}: gomonkey" for p in files
               if "gomonkey" in p.read_text(encoding="utf-8")]
    ratio = stats["chinese_comments"] / stats["comments"] if stats["comments"] else 0.0
    print("Go 质量统计（新分层）")
    for key in ("files", "lines", "comments", "chinese_comments", "functions", "max_function_lines"):
        print(f"  {key}: {stats[key]}")
    print(f"  chinese_comment_ratio: {ratio:.3f} (min {MIN_CHINESE_RATIO:.2f})")
    print(f"  max_columns: {MAX_COLUMNS}, max_function_lines: {MAX_FUNCTION_LINES}")
    print(f"  sql_fragments: {sql_fragments}, cross_db_violations: {len(cross_issues)}, "
          f"shared_write_violations: {len(shared_issues)}")
    print(f"  transaction_network_refs: {network_refs}")
    print(f"  preflight_prerequisite_refs: {preflight_refs}")
    print(f"  coded_error_constructors: {coded_constructors}, "
          f"uncoded_error_returns: {len(coded_issues)}")
    print(f"  isolated_store_packages: {len(STORE_PACKAGES)}, store_package_files: {store_files}, "
          f"isolation_violations: {len(isolation_issues)}")
    if ratio < MIN_CHINESE_RATIO:
        issues.append(f"chinese_comment_ratio={ratio:.3f} below {MIN_CHINESE_RATIO:.2f}")
    print(f"  violations: {len(issues)}")
    for issue in issues:
        print("  -", issue)
    return 1 if issues else 0


if __name__ == "__main__":
    sys.exit(main())
