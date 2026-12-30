#!/usr/bin/env python3
"""只读核对准入契约：Go 结构体字段、18 项目录、六位码与头部口径。

只产离线静态证据，不改 6 份评审 OpenAPI，不作签认或放行结论。
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[1]
CONTRACTS = sorted(ROOT.glob("openapi.*.yaml"))
STRUCTS = (ROOT / "internal/transport/admission_contract.go",
           ROOT / "internal/transport/quota_contract.go",
           ROOT / "internal/transport/usage_contract.go")
ROUTER = ROOT / "internal/transport/router.go"
QUOTA_CONTRACT = "openapi.quota-management-v1-review.yaml"
FULFILLMENT_SOURCE = ROOT / "internal/application/quota_fulfillment.go"
SPECCONST = ROOT / "internal/platform/specconst/specconst.go"
STATE_SOURCE = ROOT / "internal/domain/state.go"
GRANT_SOURCE = ROOT / "internal/transport/admission_http.go"
RECOVERY_CONTRACT = "openapi.metering-recovery-v1-review.yaml"
ADMISSION_CONTRACT = "openapi.background-invocation-admission-target.yaml"
STATE_GROUPS = {
    "state": ("StateReserved", "StateReconciling", "StateSettled", "StateReleased"),
    "dispatch_state": ("DispatchNone", "DispatchAdmitted", "DispatchFenced"),
    "X-Send-Grant": ("SendGrantGranted", "SendGrantReplay"),
}
SCHEMA_FILES = {
    "AdmissionRequest": ADMISSION_CONTRACT,
    "Reservation": "openapi.metering-recovery-v1-review.yaml",
    "AdmissionInput": "openapi.metering-recovery-v1-review.yaml",
    "SettlementInput": "openapi.metering-recovery-v1-review.yaml",
    "ReleaseInput": "openapi.metering-recovery-v1-review.yaml",
    "ReconciliationInput": "openapi.metering-recovery-v1-review.yaml",
    "VersionRef": "openapi.background-invocation-admission-target.yaml",
    "ExecutionBinding": "openapi.background-invocation-admission-target.yaml",
    "Balance": QUOTA_CONTRACT,
    "Approval": QUOTA_CONTRACT,
    "Quota": QUOTA_CONTRACT,
    "QuotaList": QUOTA_CONTRACT,
    "QuotaChangeReceipt": QUOTA_CONTRACT,
    "Scope": QUOTA_CONTRACT,
    "Usage": RECOVERY_CONTRACT,
    "UsageList": RECOVERY_CONTRACT,
    "UsageSummary": RECOVERY_CONTRACT,
    "InvocationMeasurement": RECOVERY_CONTRACT,
    "UsageTokens": RECOVERY_CONTRACT,
    "UsageCost": RECOVERY_CONTRACT,
    "EmployeeUsageList": "openapi.domain-projection-review.yaml",
    "EmployeeUsage": "openapi.domain-projection-review.yaml",
    "UsageMetrics": "openapi.domain-projection-review.yaml",
}
ADMISSION_OPS = (
    "reserveAndAdmitBackgroundInvocation", "reserveInvocation", "readReservation",
    "admitInvocation", "reconcileInvocation", "settleInvocation", "releaseInvocation",
)
QUOTA_OPS = (
    "listQuotaAccounts", "getQuotaBalance", "requestQuotaChange",
    "fulfillQuotaChange", "readQuotaChangeReceipt",
)
QUOTA_AUDIENCES = {
    "listQuotaAccounts": "quotaBff", "getQuotaBalance": "meteringRead",
    "requestQuotaChange": "quotaBff", "fulfillQuotaChange": "quotaBff",
    "readQuotaChangeReceipt": "quotaBff",
}
QUOTA_WRITE_OPS = ("requestQuotaChange", "fulfillQuotaChange")
FULFILLMENT_PAIRS = {
    ("NOT_CONSUMED", "NOT_STARTED"), ("UNKNOWN", "UNKNOWN"), ("CONSUMED", "UNKNOWN"),
    ("CONSUMED", "NOT_APPLIED"), ("CONSUMED", "APPLIED"),
}
FULFILLMENT_REASONS = ("BASELINE_CHANGED", "NEW_KEY_CONFLICT", "BELOW_SETTLED_PLUS_HELD")
REQUIRED_HEADERS = ("Idempotency-Key", "X-Task-Delegation", "X-Send-Grant")


def load_contracts() -> list[dict]:
    return [yaml.safe_load(p.read_text(encoding="utf-8")) for p in CONTRACTS]


def go_struct_fields() -> dict[str, set[str]]:
    out: dict[str, set[str]] = {}
    for path in STRUCTS:
        text = path.read_text(encoding="utf-8")
        for match in re.finditer(r"type (\w+) struct \{(.*?)\n\}", text, re.S):
            out[match.group(1)] = set(re.findall(r'json:"([A-Za-z0-9_]+)', match.group(2)))
    return out


def check_schema_fields(contracts: list[dict]) -> tuple[list[str], int]:
    issues: list[str] = []
    fields = go_struct_fields()
    checked = 0
    for name, filename in SCHEMA_FILES.items():
        doc = doc_of(contracts, filename)
        schema = doc["components"]["schemas"].get(name)
        if schema is None:
            issues.append(f"missing OpenAPI schema {name}")
            continue
        want = set(schema.get("properties", {}))
        got = fields.get(name, set())
        if want != got:
            issues.append(f"{name} fields mismatch: missing={sorted(want - got)} extra={sorted(got - want)}")
        required = set(schema.get("required", []))
        if not required.issubset(got):
            issues.append(f"{name} required fields missing: {sorted(required - got)}")
        checked += 1
    return issues, checked


def doc_of(contracts: list[dict], filename: str) -> dict:
    index = [p.name for p in CONTRACTS].index(filename)
    return contracts[index]


def openapi_routes(contracts: list[dict]) -> set[tuple[str, str, str]]:
    out: set[tuple[str, str, str]] = set()
    for doc in contracts:
        server = doc.get("servers", [{}])[0].get("url", "")
        for path, item in doc["paths"].items():
            full = path if path.startswith(server) else server + path
            for method, op in item.items():
                if isinstance(op, dict) and "operationId" in op:
                    out.add((op["operationId"], method.upper(), full))
    return out


def go_routes() -> set[tuple[str, str, str]]:
    text = ROUTER.read_text(encoding="utf-8")
    out: set[tuple[str, str, str]] = set()
    pattern = re.compile(r'\{"(\w+)", http\.Method(\w+),\s*(.*?)(?=,\s*specconst\.Audience)', re.S)
    for match in pattern.finditer(text):
        raw = match.group(3).strip()
        path = re.search(r'"([^"]+)"', raw)
        if not path:
            continue
        full = path.group(1)
        if "PrefixInternalV1" in raw:
            full = "/internal/v1" + full
        out.add((match.group(1), match.group(2).upper(), full))
    return out


def check_routes(contracts: list[dict]) -> tuple[list[str], int, int]:
    want, got = openapi_routes(contracts), go_routes()
    issues = []
    for item in sorted(want - got):
        issues.append(f"OpenAPI route missing in router: {item}")
    for item in sorted(got - want):
        issues.append(f"router route missing in OpenAPI: {item}")
    admission = {op for op, _, _ in got if op in ADMISSION_OPS}
    if len(admission) != len(ADMISSION_OPS):
        issues.append(f"admission operations={len(admission)} want={len(ADMISSION_OPS)}")
    return issues, len(got), len(admission)


def check_codes_and_headers(contracts: list[dict]) -> tuple[list[str], int]:
    issues: list[str] = []
    codes = set(re.findall(r"Code\w+\s*=\s*(\d{6})", SPECCONST.read_text(encoding="utf-8")))
    statuses: set[str] = set()
    headers: set[str] = set()
    for doc in contracts:
        for item in doc["paths"].values():
            for op in item.values():
                if not isinstance(op, dict) or "operationId" not in op:
                    continue
                statuses.update(str(code) for code in op.get("responses", {}))
                headers.update(p.get("name", "") for p in op.get("parameters", []))
                for response in op.get("responses", {}).values():
                    if isinstance(response, dict):
                        headers.update(response.get("headers", {}))
    for status in sorted(s for s in statuses if s.isdigit() and s.startswith(("4", "5"))):
        if not any(c.startswith(status) for c in codes):
            issues.append(f"no registered six-digit code for HTTP {status}")
    for name in REQUIRED_HEADERS:
        if name not in headers:
            issues.append(f"contract header {name} not registered in OpenAPI")
        const = SPECCONST.read_text(encoding="utf-8")
        if f'"{name}"' not in const:
            issues.append(f"contract header {name} missing in specconst")
    return issues, len(codes)


def go_quota_audiences() -> dict[str, str]:
    constants = go_quoted_constants(SPECCONST)
    pairs = re.findall(r'\{"(\w+)",\s*http\.Method\w+,.*?specconst\.Audience(\w+)',
                       ROUTER.read_text(encoding="utf-8"), re.S)
    return {op: constants.get("Audience" + name, "") for op, name in pairs}


def check_quota_contracts(contracts: list[dict]) -> tuple[list[str], int]:
    """核对 5 项额度路由的受众分流、201+Location、必填头与 Balance 八字段。"""
    issues: list[str] = []
    doc = doc_of(contracts, QUOTA_CONTRACT)
    ops = {op["operationId"]: op for contract in contracts for item in contract["paths"].values()
           for op in item.values() if isinstance(op, dict) and "operationId" in op}
    for name in QUOTA_OPS:
        if name not in ops:
            issues.append(f"quota operation {name} missing in OpenAPI")
    created = ops.get("requestQuotaChange", {}).get("responses", {}).get("201", {})
    if not created.get("headers", {}).get("Location", {}).get("required"):
        issues.append("requestQuotaChange 201 must require Location")
    balance = doc["components"]["schemas"]["Balance"]["properties"]
    want = {"account_id", "unit", "limit", "settled", "reserved", "remaining",
            "as_of", "config_revision"}
    if set(balance) != want:
        issues.append(f"Balance fields mismatch: {sorted(set(balance) ^ want)}")
    for name in QUOTA_WRITE_OPS:
        params = {p.get("name"): p for p in ops.get(name, {}).get("parameters", [])}
        for header in ("Idempotency-Key", "X-Governance-Delegation"):
            if not params.get(header, {}).get("required"):
                issues.append(f"{name} must require {header}")
    audiences = go_quota_audiences()
    for name, expected in QUOTA_AUDIENCES.items():
        if audiences.get(name) != expected:
            issues.append(f"{name} audience={audiences.get(name)} want={expected}")
    return issues, len(QUOTA_OPS)


def check_fulfillment_contracts(contracts: list[dict]) -> tuple[list[str], int, int]:
    """核对两轴回执枚举、五种允许组合与三类 NOT_APPLIED 原因。"""
    issues: list[str] = []
    props = doc_of(contracts, QUOTA_CONTRACT)["components"]["schemas"]["QuotaChangeReceipt"]["properties"]
    if set(props["consumption_state"]["enum"]) != {"NOT_CONSUMED", "CONSUMED", "UNKNOWN"}:
        issues.append("QuotaChangeReceipt consumption_state enum mismatch")
    if set(props["application_state"]["enum"]) != {"NOT_STARTED", "NOT_APPLIED", "APPLIED", "UNKNOWN"}:
        issues.append("QuotaChangeReceipt application_state enum mismatch")
    text = FULFILLMENT_SOURCE.read_text(encoding="utf-8")
    constants = go_quoted_constants(FULFILLMENT_SOURCE)
    pairs = re.findall(r'(Consumption\w+) \+ "\+" \+ (Application\w+)', text)
    got = {(constants.get(left), constants.get(right)) for left, right in pairs}
    if got != FULFILLMENT_PAIRS or len(pairs) != len(FULFILLMENT_PAIRS):
        issues.append(f"receipt pair mismatch: {sorted(got ^ FULFILLMENT_PAIRS)}")
    reasons = {constants.get(name) for name in
               ("ReasonBaselineChanged", "ReasonKeyConflict", "ReasonBelowSettled")}
    if reasons != set(FULFILLMENT_REASONS):
        issues.append(f"NOT_APPLIED reason mismatch: {sorted(reasons ^ set(FULFILLMENT_REASONS))}")
    return issues, len(pairs), len(reasons)


def go_quoted_constants(path: Path) -> dict[str, str]:
    return dict(re.findall(r'^\s*(\w+)\s*=\s*"([^"]+)"', path.read_text(encoding="utf-8"), re.M))


def check_states(contracts: list[dict]) -> tuple[list[str], int]:
    """逐状态核对两条状态轴与首次发送许可取值，不把旧状态别名带入目标契约。"""
    issues: list[str] = []
    constants = go_quoted_constants(STATE_SOURCE)
    props = doc_of(contracts, RECOVERY_CONTRACT)["components"]["schemas"]["Reservation"]["properties"]
    grants: set[str] = set()
    for item in doc_of(contracts, ADMISSION_CONTRACT)["paths"].values():
        for op in item.values():
            if not isinstance(op, dict):
                continue
            for response in op.get("responses", {}).values():
                if not isinstance(response, dict):
                    continue
                header = response.get("headers", {}).get("X-Send-Grant", {})
                grants.update(header.get("schema", {}).get("enum", []))
    enums = {"state": set(props["state"]["enum"]),
             "dispatch_state": set(props["dispatch_state"]["enum"]),
             "X-Send-Grant": grants}
    for name, names in STATE_GROUPS.items():
        got = {constants[n] for n in names if n in constants}
        if len(got) != len(names):
            issues.append(f"{name}: missing domain constants {sorted(set(names) - set(constants))}")
        if got != enums[name]:
            issues.append(f"{name} mismatch: domain={sorted(got)} openapi={sorted(enums[name])}")
    transport = go_quoted_constants(GRANT_SOURCE)
    if transport.get("sendGrantGranted") != constants.get("SendGrantGranted") or \
            transport.get("sendGrantReplay") != constants.get("SendGrantReplay"):
        issues.append("X-Send-Grant transport constants differ from domain constants")
    return issues, len(enums)


def main() -> int:
    contracts = load_contracts()
    field_issues, checked = check_schema_fields(contracts)
    route_issues, routes, admission = check_routes(contracts)
    code_issues, codes = check_codes_and_headers(contracts)
    state_issues, states = check_states(contracts)
    quota_issues, quota_ops = check_quota_contracts(contracts)
    fulfillment_issues, pairs, reasons = check_fulfillment_contracts(contracts)
    issues = (field_issues + route_issues + code_issues + state_issues +
              quota_issues + fulfillment_issues)
    print("准入契约静态核对（只读）")
    print(f"  contracts: {len(contracts)}, schemas_checked: {checked}")
    print(f"  routes: {routes}, admission_operations: {admission}, registered_codes: {codes}")
    print(f"  states_checked: {states}, quota_operations: {quota_ops}")
    print(f"  receipt_pairs: {pairs}, not_applied_reasons: {reasons}")
    print(f"  violations: {len(issues)}")
    for issue in issues:
        print("  -", issue)
    return 1 if issues else 0


if __name__ == "__main__":
    sys.exit(main())
