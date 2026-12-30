"""只读验证计量目标协议。依赖 PyYAML、jsonschema、openapi-spec-validator。
在工作区运行 python3 dashu-ai-services/metering/dashu-metering/check_metering_contracts.py。
不连接服务，不验证真实授权、证据来源或账本事务。
"""
import json
import re
from datetime import datetime
from decimal import Decimal
from pathlib import Path
from urllib.parse import parse_qsl, urlsplit

import yaml
from jsonschema import Draft202012Validator as Validator
from openapi_spec_validator import validate

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[2]
DOCS = ROOT / "dashu-ai-document/03-接口与协议"
PUBLIC = ROOT / "dashu-ai-services/access/dashu-control-plane/openapi.control-v2-target.yaml"
PRIVATE = HERE / "openapi.metering-recovery-v1-review.yaml"
COUNTS = {"examples": 0, "metering_packets": 0, "control_checks": 0, "cases": 0}


def require(ok, detail):
    if not ok:
        raise AssertionError(detail)


def validator(doc, schema):
    return Validator({**schema, "components": doc["components"]}, format_checker=Validator.FORMAT_CHECKER)


def resolve(doc, item):
    if "$ref" not in item:
        return item
    _, _, group, name = item["$ref"].split("/")
    return doc["components"][group][name]


def check_hold(data):
    # 非零数值相等不能由标准 JSON Schema 跨字段比较；不采用浮点或按字符串比较。
    if data.get("state") in ("RESERVED", "RECONCILING") and "bound_units" in data:
        require(Decimal(data["held_units"]) == Decimal(data["bound_units"]), "未决占额与原上界不等")


def unique(rows, field):
    require(len({row[field] for row in rows}) == len(rows), f"重复 {field}")


def check_business(data):
    check_hold(data)
    if "period_start" in data and "period_end" in data:
        start, end = (datetime.fromisoformat(data[k].replace("Z", "+00:00")) for k in ("period_start", "period_end"))
        require(start < end, "周期必须为非空正向区间")
    measurement = data.get("measurement") or {}
    if (data.get("unit") == "TOKEN" and data.get("state") == "SETTLED"
            and measurement.get("token_state") == "CONFIRMED"):
        require(Decimal(data["settled"]) == Decimal(measurement["tokens"]["total_tokens"]), "确认总量与实耗不一致")
    if "remaining" in data:
        limit, settled, held, free = (Decimal(data[k]) for k in ("limit", "settled", "reserved", "remaining"))
        require(free == max(Decimal(0), limit - settled - held), "余额不一致")
    if "estimates" in data:
        unique(data["estimates"], "resource")
    if "invocation_count" in data:
        for field in ("physical_call_count", "unknown_count", "token_unknown_count", "cost_unknown_count"):
            require(data[field] <= data["invocation_count"], field)
    if "costs" in data:
        unique(data["costs"], "currency")
    for field in ("balance", "measurement", "metrics"):
        if isinstance(data.get(field), dict):
            check_business(data[field])
    rows = data.get("items", [])
    if rows:
        unique(rows, next(k for k in ("invocation_id", "employee_id", "id") if k in rows[0]))
    for item in rows:
        check_business(item)


def check_tariff(data, at):
    # 使用权威读取时刻，不用客户端本地时间；完整围栏相同即冲突，价格不同也不例外。
    start, end = (datetime.fromisoformat(data[k].replace("Z", "+00:00")) for k in ("effective_at", "ends_at"))
    require(start <= at < end, "费率未生效、已过期或区间无效")
    fences = [json.dumps(r["fence"], sort_keys=True) for r in data["resources"]]
    require(len(set(fences)) == len(fences), "资源围栏重复")


def check_payload(doc, schema, value):
    validator(doc, schema).validate(value)
    if isinstance(value, dict):
        data = value.get("data", value)
        if isinstance(data, dict):
            check_business(data)


def business_case(data, valid):
    try:
        check_business(data)
    except AssertionError:
        require(not valid, data)
    else:
        require(valid, data)
    COUNTS["cases"] += 1


def read_operations(doc, public):
    result = {}
    for path, item in doc["paths"].items():
        if public and not path.startswith(("/usage/", "/quota-")):
            continue
        for method, op in item.items():
            if method not in ("get", "post"):
                continue
            name = op["operationId"]
            params = [resolve(doc, p) for p in op.get("parameters", [])]
            query = {p["name"]: (p.get("required", False), p["schema"]) for p in params if p["in"] == "query"}
            headers = {p["name"]: p for p in params if p["in"] == "header"}
            require(not headers["traceparent"].get("required"), name)
            body = op.get("requestBody", {}).get("content", {}).get("application/json", {})
            replies = {}
            for code, response in op["responses"].items():
                response = resolve(doc, response)
                keys = response.get("headers", {})
                require({"X-Request-ID", "Cache-Control"} <= keys.keys(), (name, code))
                require(code != "401" or "WWW-Authenticate" in keys, (name, code))
                if name in ("readReservation", "reconcileInvocation", "settleInvocation", "releaseInvocation"):
                    require("X-Task-Delegation" not in headers and "X-Send-Grant" not in keys, name)
                replies[code] = response.get("content", {}).get("application/json", {})
            for media in [body, *replies.values()]:
                samples = [media["example"]] if "example" in media else []
                samples.extend(e["value"] for e in media.get("examples", {}).values() if "value" in e)
                for sample in samples:
                    check_payload(doc, media["schema"], sample)
                    COUNTS["examples"] += 1
            if name in ("getQuotaBalance", "getUsageSummary", "getUsage"):
                require(not {"limit", "cursor"} & query.keys() and "不分页" in op["description"], name)
                require("游标" not in op["description"], name)
            if name in ("listUsage", "listEmployeeUsage", "listQuotaAccounts"):
                require({"limit", "cursor"} <= query.keys(), name)
            if name == "listEmployeeUsage":
                for ch in ("a", "中", "𠀀"):
                    for size in (0, 128, 129, 256, 257):
                        case(validator(doc, query["employee_query"][1]), ch * size, 0 < size <= 256)
            require(name not in result, name)
            result[name] = (doc, method, path.removeprefix("/internal/v1"), query, body, replies)
    return result


def signature(entry):
    _, method, path, query, body, replies = entry
    success = {k: v.get("schema") for k, v in replies.items() if k.startswith("2")}
    return method, path, query, body.get("schema"), success, set(replies)


def check_markdown(text, ops, public):
    key = "control_checks" if public else "metering_packets"
    for kind, sample in re.findall(r"```(http|json)\n(.*?)\n```", text, re.S):
        if kind == "json":
            doc, _, _, _, body, _ = ops["reserveAndAdmitBackgroundInvocation"]
            check_payload(doc, body["schema"], json.loads(sample))
            COUNTS[key] += 1
            continue
        for packet in re.split(r"\n(?=HTTP/1.1 )", sample):
            head, _, payload = packet.partition("\n\n")
            method, target = head.split()[:2]
            if method.startswith("HTTP/"):
                check_payload(doc, replies[target]["schema"], json.loads(payload))
            else:
                url = urlsplit(target)
                path = url.path.removeprefix("/api/v2" if public else "/internal/v1")
                doc, _, _, query, body, replies = next(
                    x for x in ops.values() if method.lower() == x[1]
                    and re.fullmatch(re.sub(r"\{[^}]+\}", "[^/]+", x[2]), path))
                values = dict(parse_qsl(url.query, keep_blank_values=True))
                require(values.keys() <= query.keys() and all(k in values for k, v in query.items() if v[0]), path)
                for k, value in values.items():
                    schema = query[k][1]
                    check_payload(doc, schema, int(value) if schema.get("type") == "integer" else value)
                    COUNTS[key] += int(public)
                if payload:
                    check_payload(doc, body["schema"], json.loads(payload))
            COUNTS[key] += int(not public or bool(payload))


def case(v, value, valid):
    require(v.is_valid(value) == valid, (value, valid))
    COUNTS["cases"] += 1


def check_usage(doc, ops):
    schemas = doc["components"]["schemas"]
    for name, op in (("Usage", "listUsage"), ("UsageDetail", "getUsage")):
        sample = ops[op][-1]["200"]["example"]["data"]
        row = sample["items"][0] if name == "Usage" else sample
        v = validator(doc, schemas[name])
        for status, held, settled, valid in [
            ("UNKNOWN", "100", None, True), ("RESERVED", "100", None, True),
            ("UNKNOWN", "100", "0", False), ("RESERVED", "100", "7", False),
            ("SETTLED", "0", None, False), ("SETTLED", "100", "7", False),
            ("SETTLED", "0.00", "0", True), ("SETTLED", "0", "120", True),
            ("RELEASED", "0", "7", False), ("RELEASED", "1", "0", False),
            ("RELEASED", "0", None, False), ("RELEASED", "0.0", "0.00", True),
            ("UNKNOWN", None, None, name == "UsageDetail"), ("SETTLED", None, "1", False),
        ]:
            case(v, dict(row, state=status, reserved=held, settled=settled), valid)
        for field in ("channel", "unit", "reserved", "settled"):
            case(v, {k: x for k, x in row.items() if k != field}, False)
        # 基础版本不能表示无发生时间的预占；不能把该兼容限制当作场景验收通过。
        case(v, dict(row, state="RESERVED", occurred_at=None), False)
        for invalid in (".", ".."):
            case(v, dict(row, invocation_id=invalid), False)
        if name == "UsageDetail":
            tokens = dict(input_tokens="100", output_tokens="20", total_tokens="120",
                          cached_input_tokens="15", reasoning_tokens="5")
            for total, valid in [("0", False), ("120", True)]:
                measurement = dict(row["measurement"], token_state="CONFIRMED", tokens=dict(tokens, total_tokens=total))
                detail = dict(row, unit="TOKEN", settled="120.00", reserved="0", state="SETTLED", measurement=measurement)
                case(v, detail, True)
                business_case(detail, valid)
            case(v, dict(row, invocation_id="invocation_id_001", channel=None, unit=None, reserved=None), True)
            case(v, dict(row, invocation_id="bad/id"), False)
            m = validator(doc, schemas["InvocationMeasurement"])
            case(m, dict(row["measurement"], token_state="CONFIRMED", tokens=None), False)
            case(m, dict(row["measurement"], cost_state="CONFIRMED", costs=[]), False)
    # 仅一条已准入未出站记录，两个账户不是两次调用；验证基础投影与增强投影的独立计数。
    summary = ops["getUsageSummary"][-1]["200"]["example"]["data"]
    case(validator(doc, schemas["UsageSummary"]), summary, True)
    require((summary["settled"], summary["reserved"], summary["unknown_count"]) == ("0", "100", 1), summary)
    require("包含未出站预占" in schemas["UsageSummary"]["description"], "汇总漏掉未出站预占")


def check_recovery(doc, ops):
    schemas = doc["components"]["schemas"]
    v = validator(doc, schemas["Reservation"])
    base = ops["readReservation"][-1]["200"]["example"]["data"]
    require(len(base["account_refs"]) == 2, "多账户样例缺失")
    for status in ("RESERVED", "RECONCILING"):
        for dispatch in (None, base["dispatch_id"]):
            case(v, dict(base, state=status, dispatch_state="FENCED", dispatch_id=dispatch), False)
        case(v, dict(base, state=status, dispatch_state="NOT_ADMITTED", dispatch_id=None), True)
        for bound, held, shape, valid in [("100", "0", False, False), ("0", "1", False, False),
                                          ("100", "100.00", True, True), ("100", "99.99", True, False),
                                          ("0", "0.0", True, True), ("0.100", "0.1", True, True)]:
            row = dict(base, state=status, bound_units=bound, held_units=held)
            case(v, row, shape)
            if shape:
                try:
                    check_hold(row)
                except AssertionError:
                    require(not valid, row)
                else:
                    require(valid, row)
                COUNTS["cases"] += 1
    for change in (dict(dispatch_id=None), dict(actual_units="0"), dict(state="SETTLED", held_units="0"),
                   dict(state="RELEASED", dispatch_state="FENCED", actual_units="0")):
        case(v, dict(base, **change), False)
    # 固定操作与回执的对应关系，禁止把另一个操作的合法回执当作本次成功。
    writes = ("reserveInvocation", "admitInvocation", "settleInvocation", "releaseInvocation")
    samples = {name: ops[name][-1]["200"]["example"] for name in writes[1:]}
    samples[writes[0]] = ops[writes[0]][-1]["201"]["examples"]["model"]["value"]
    samples["pending"] = ops["readReservation"][-1]["200"]["example"]
    for name in (*writes, "readReservation", "reconcileInvocation"):
        media = ops[name][-1]["201" if name == writes[0] else "200"]
        for key, sample in samples.items():
            valid = (name == key or name == "readReservation" or
                     (name == "reconcileInvocation" and sample["data"]["state"] != "RESERVED"))
            case(validator(doc, media["schema"]), sample, valid)
    settled = samples["settleInvocation"]["data"]
    for change in (dict(receipt_ref=None), dict(ledger_refs=[]), dict(ledger_refs=["a", "a"])):
        case(v, dict(settled, **change), False)
    case(v, dict(settled, actual_units="0"), True)
    released = samples["releaseInvocation"]["data"]
    for change in (dict(receipt_ref=None), dict(ledger_refs=[]), dict(ledger_refs=["a", "a"])):
        case(v, dict(released, **change), False)
    case(v, dict(released, dispatch_id=None, receipt_ref=None), True)
    case(v, dict(samples["reserveInvocation"]["data"], dispatch_id="dispatch_001"), False)
    # 原对账快照与最新查证分别校验，不借重放把旧状态当作当前事实。
    prior = ops["reconcileInvocation"][-1]["200"]["example"]
    current = samples["settleInvocation"]
    require(prior["data"]["state"] == "RECONCILING" and current["data"]["state"] == "SETTLED", "对账序列")
    for field in ("invocation_id", "reservation_id", "dispatch_id", "account_refs", "price_version", "expires_at"):
        require(prior["data"][field] == current["data"][field], field)
    case(validator(doc, ops["reconcileInvocation"][-1]["200"]["schema"]), prior, True)
    case(validator(doc, ops["readReservation"][-1]["200"]["schema"]), current, True)
    reserve = ops["reserveInvocation"][4]
    for branch in schemas["ReserveInput"]["oneOf"]:
        units = validator(doc, branch["properties"]["bound"]["properties"]["units"])
        for value in ("0", "0.00", "-1", "0.01", "100"):
            case(units, value, Decimal(value) > 0)
    for sample in reserve["examples"].values():
        row = sample["value"]
        case(validator(doc, reserve["schema"]), dict(row, bound=dict(row["bound"], units="0.00")), False)


def check_other_boundaries(private, public, md, cm):
    admission = private["reserveAndAdmitBackgroundInvocation"]
    doc = admission[0]
    v = validator(doc, admission[4]["schema"])
    request = json.loads(re.search(r"```json\n(.*?)\n```", md, re.S)[1])
    case(v, request, True)
    for key in request:
        case(v, {k: value for k, value in request.items() if k != key}, False)
    for change in (dict(root_task_id="root"), dict(input_tokens=-1), dict(max_output_tokens=0),
                   dict(binding=dict(request["binding"], epoch=0)), dict(request_digest="wrong"),
                   dict(accept_before="invalid")):
        case(v, dict(request, **change), False)
    op = doc["paths"]["/internal/v1" + admission[2]]["post"]
    require(op["x-send-grant-cases"] == {"first-confirmed-commit": "granted",
            "authorized-identical-replay": "not-granted", "failure-or-readback": "absent"}, "首次发送权")
    for code, response in op["responses"].items():
        headers = resolve(doc, response)["headers"]
        require(("X-Send-Grant" in headers) == (code == "200"), code)
    codes = op["x-error-codes"]
    require(set(codes) == set(op["responses"]) - {"200"}, "准入错误映射不完整")
    for status, allowed in codes.items():
        v = validator(doc, admission[-1][status]["schema"])
        for code in {x for values in codes.values() for x in values} | {400000, 599999}:
            case(v, dict(code=code, message="错误", data=None), code in allowed)
    for ops in (private, public):
        for name, (source, _, path, *_) in ops.items():
            if "{invocation_id}" not in path:
                continue
            route = ("/internal/v1" + path if "/internal/v1" + path in source["paths"] else path)
            operation = next(iter(source["paths"][route].values()))
            param = next(p for p in operation["parameters"] if p["name"] == "invocation_id")
            for value in (".", "..", "a.b", "a:b"):
                case(validator(source, param["schema"]), value, value not in (".", ".."))
    budget = private["checkTaskBudget"]
    v = validator(budget[0], budget[4]["schema"])
    query = dict(tenant_id="t", environment_ref="env", employee_id="emp", unit="TOKEN", groups=[],
                 estimates=[dict(resource="r", units="1")])
    case(v, query, True)
    for change in (dict(estimates=[]), dict(groups=["g", "g"]), dict(estimates=[dict(resource="r", units="0")]),
                   dict(root_task_id="r")):
        case(v, dict(query, **change), False)
    v = validator(budget[0], budget[-1]["200"]["schema"])
    for status in ("AVAILABLE", "INSUFFICIENT", "UNKNOWN", "granted"):
        case(v, dict(code=0, message="success", data=dict(status=status)), status != "granted")
    change = json.loads(cm.split("POST /api/v2/quota-change-requests HTTP/1.1")[1].split("\n\n")[1])
    for ops in (private, public):
        entry = ops["requestQuotaChange"]
        v = validator(entry[0], entry[4]["schema"])
        for end, valid in [(change["period_start"], False), ("2025-12-01T00:00:00Z", False),
                           (change["period_end"], True)]:
            row = dict(change, period_end=end)
            case(v, row, True)
            business_case(row, valid)
        for omitted in ([], ["account_id"], ["baseline_config_revision"], ["account_id", "baseline_config_revision"]):
            case(v, {k: x for k, x in change.items() if k not in omitted}, len(omitted) != 1)
    receipt = private["readQuotaChangeReceipt"]
    v = validator(receipt[0], receipt[0]["components"]["schemas"]["QuotaChangeReceipt"])
    sample = receipt[-1]["200"]["example"]["data"]
    for state, consumed, reason in (("NOT_APPLIED", "UNKNOWN", "STALE"), ("APPLIED", "UNKNOWN", None),
                                    ("NOT_APPLIED", "CONSUMED", None)):
        case(v, dict(sample, application_state=state, consumption_state=consumed, reason_code=reason), False)


def check_matrix(private, public, md, cm):
    table = md.split("### 操作级验收矩阵")[1].split("### 冻结前联合确认清单")[0]
    rows = re.findall(r"^\| `([^`]+)` \| (.+) \|$", table, re.M)
    require(len(rows) == len(private) and {name for name, _ in rows} == private.keys(), "矩阵覆盖")
    # 从实际操作样例反查标注，避免契约变动后继续沿用旧的通过数量。
    for name, row in rows:
        cells = row.split(" | ")
        require(len(cells) == 8 and all(cells), (name, "矩阵字段"))
        for index, ops in enumerate((private, public)):
            expected = "—"
            if name in ops:
                entry = ops[name]
                media = [entry[4], *entry[5].values()]
                count = sum(int("example" in x) + sum("value" in e for e in x.get("examples", {}).values())
                            for x in media)
                if not count:
                    require(name in ("checkTaskBudget", "getCurrentTaskTariff"), (name, "缺少操作级示例"))
                expected = f"通过（{count}例）" if count else "通过（构造报文）"
            require(cells[index] == expected, (name, cells[index], expected))
            COUNTS["cases"] += 1
    for ops in (private, public):
        doc = ops["getUsage"][0]
        v = validator(doc, doc["components"]["schemas"]["InvocationMeasurement"])
        m = ops["getUsage"][-1]["200"]["example"]["data"]["measurement"]
        confirmed = dict(currency="CNY", confirmed_amount="0", estimated_amount=None)
        estimate = dict(currency="CNY", confirmed_amount=None, estimated_amount="0.10")
        mixed = dict(confirmed, estimated_amount="0.10")
        for state, costs, valid in [("CONFIRMED", [confirmed], True), ("CONFIRMED", [mixed], False),
                                    ("CONFIRMED", [confirmed, dict(estimate, currency="USD")], False),
                                    ("ESTIMATED", [], False), ("ESTIMATED", [estimate], True),
                                    ("ESTIMATED", [mixed], False), ("NOT_APPLICABLE", [], True),
                                    ("NOT_APPLICABLE", [confirmed], False), ("PARTIAL", [mixed], False),
                                    ("UNKNOWN", [], True)]:
            case(v, dict(m, cost_state=state, costs=costs), valid)
        business_case(dict(m, costs=[confirmed, estimate]), False)
        metrics = ops["listEmployeeUsage"][-1]["200"]["example"]["data"]["items"][0]["metrics"]
        for key in ("physical_call_count", "unknown_count", "token_unknown_count", "cost_unknown_count"):
            business_case(dict(metrics, **{key: metrics["invocation_count"] + 1}), False)
        business_case(dict(metrics, costs=[confirmed, estimate]), False)
        business_case(dict(metrics, costs=[confirmed, dict(estimate, currency="USD")]), True)
        balance = ops["getQuotaBalance"][-1]["200"]["example"]["data"]
        for cap, used, held, free, valid in [("10", "10", "10", "10", False), ("10", "10", "10", "0", True),
                                              ("10.10", "0.10", "0.20", "9.80", True)]:
            business_case(dict(balance, limit=cap, settled=used, reserved=held, remaining=free), valid)
    business_case(dict(estimates=[dict(resource="r", units="1"), dict(resource="r", units="2")]), False)
    business_case(dict(estimates=[dict(resource="r", units="1"), dict(resource="s", units="2")]), True)
    for text in (md, cm):
        section = text.split("getQuotaBalance")[1] if text == md else text.split("#### 93. getQuotaBalance")[1]
        path = re.search(r"GET [^\n]*/quota-accounts/([^/]+)/balance HTTP/1.1", section)[1]
        data = json.loads(section.split("HTTP/1.1 200")[1].split("\n\n")[1].splitlines()[0])["data"]
        require(path == data["account_id"], "余额对象错绑")
    request, approval, command, balance = [json.loads(line) for line in cm.split("#### 94. requestQuotaChange")[1]
        .split("#### 96. getUsageSummary")[0].splitlines() if line.startswith("{") and "409002" not in line]
    approval, balance = approval["data"], balance["data"]
    require(approval["object_id"] == request["account_id"] == balance["account_id"], "调额对象错绑")
    require(approval["object_version"] == request["baseline_config_revision"], "原配置修订")
    require(approval["input_digest"] == command["input_digest"], "原审批摘要")
    require(f"/{approval['id']}/fulfillments HTTP/1.1" in cm, "原审批标识")
    require(Decimal(request["absolute_limit"]) == Decimal(balance["limit"]), "批准额度不一致")
    require(Decimal(balance["limit"]) >= Decimal(balance["settled"]) + Decimal(balance["reserved"]), "降额越界")
    require("同一调用同一币种确认后不再累计估算" not in cm, "按币种误删估算")


def check_projection_rules(private, public):
    for ops in (private, public):
        for name, key, field in (("listUsage", "invocation_id", "reserved"),
                                 ("listEmployeeUsage", "employee_id", "display_name"),
                                 ("listQuotaAccounts", "id", "limit")):
            entry = ops[name]
            media = entry[-1]["200"]
            v = validator(entry[0], media["schema"])
            sample = media["example"]
            data = sample["data"]
            row = data["items"][0]
            changed = dict(row, **{field: "other" if field == "display_name" else "101"})
            other = dict(changed, **{key: "other_001"})
            for second, shape, valid in ((row, False, False), (changed, True, False), (other, True, True)):
                page = dict(data, items=[row, second])
                case(v, dict(sample, data=page), shape)
                business_case(page, valid)
                # 两页分别合法，只有同一快照的合并检查才能发现跨页重号。
                case(v, dict(sample, data=dict(data, items=[second])), True)
                business_case(dict(data, items=[*data["items"], second]), valid)
    entry = private["getCurrentTaskTariff"]
    v = validator(entry[0], entry[0]["components"]["schemas"]["Tariff"])
    fence = dict(resource_ref=dict(id="r", version_id="v", digest="sha256:" + "a" * 64),
                 binding_id="b", generation=1)
    rate = dict(fence=fence, call=dict(units="1", quantity=1))
    start, end = "2026-12-20T00:00:00Z", "2026-12-21T00:00:00Z"
    data = dict(scope=dict(tenant_id="t", environment_ref="e"), unit="CALL", price_version="v1",
                effective_at=start, ends_at=end, resources=[rate])
    for rows, until, at, valid in [([rate], end, start, True), ([rate], end, end, False),
            ([rate], end, "2026-12-19T23:59:59Z", False), ([rate], start, start, False),
            ([rate], "2026-12-19T00:00:00Z", start, False),
            ([rate, dict(rate, call=dict(units="2", quantity=1))], end, start, False),
            ([rate, dict(rate, fence=dict(fence, generation=2))], end, start, True)]:
        tariff = dict(data, resources=rows, ends_at=until)
        case(v, tariff, True)
        try:
            check_tariff(tariff, datetime.fromisoformat(at.replace("Z", "+00:00")))
        except AssertionError:
            require(not valid, tariff)
        else:
            require(valid, tariff)
        COUNTS["cases"] += 1
    case(v, dict(data, resources=[rate, rate]), False)


def check_chain(private, public, md, cm):
    # 固定报文是离线样例，不模拟真实授权或数据库事务。
    samples = [json.loads(line) for line in md.splitlines() if line.startswith('{"')]
    responses = [s["data"] for s in samples if isinstance(s.get("data"), dict)]
    reserve = private["reserveInvocation"]
    initial = reserve[-1]["201"]["examples"]["model"]["value"]["data"]
    request = reserve[4]["examples"]["task"]["value"]
    require(request in samples, "预占绑定")
    ids = ("invocation_id", "reservation_id", "account_refs", "unit", "price_version", "bound_units", "expires_at")
    for name in ("reserveInvocation", "admitInvocation", "readReservation", "reconcileInvocation", "settleInvocation"):
        row = initial if name == "reserveInvocation" else private[name][-1]["200"]["example"]["data"]
        require(row in responses and all(row[k] == initial[k] for k in ids), name)
        if name != "reserveInvocation":
            require(row["dispatch_id"] == private["admitInvocation"][4]["example"]["dispatch_id"], name)
        COUNTS["cases"] += 1
    release = private["releaseInvocation"][-1]["200"]["example"]["data"]
    mcp = reserve[-1]["201"]["examples"]["mcp"]["value"]["data"]
    for k in ("invocation_id", "reservation_id"):
        require(len({r[k] for r in (initial, release, mcp)}) == 3, k)
    require(release in responses and release["receipt_ref"] == private["releaseInvocation"][4]["example"]["evidence_ref"], "释放")
    require(release["dispatch_id"] != private["admitInvocation"][4]["example"]["dispatch_id"], "释放派发")
    settlement = private["settleInvocation"][4]["example"]
    settled = private["settleInvocation"][-1]["200"]["example"]["data"]
    require(settlement in samples and all(settled[k] == settlement[k] for k in
            ("receipt_ref", "actual_units", "price_version", "unit")), "结算绑定")
    for ops, text in ((private, md), (public, cm)):
        detail = ops["getUsage"][-1]["200"]["example"]["data"]
        listing = ops["listUsage"][-1]["200"]["example"]["data"]
        require(all(detail[k] == x for k, x in listing["items"][0].items()), "列表与详情")
        require(all(detail[k] == request[k] for k in ("resource_id", "model_ref", "task_id", "project_ref", "channel")), "归因")
        require(detail["measurement"]["resource_version_id"] == request["version_id"] and
                detail["measurement"]["price_version"] == initial["price_version"], "锁版")
        require(detail["occurred_at"] == settlement["occurred_at"] and detail["invocation_id"] == initial["invocation_id"], "发生事实")
        require(all(json.dumps(x, separators=(",", ":")) in text for x in (detail, listing)), "正文与机器样例")
        COUNTS["cases"] += 5
    keys = re.findall(r"^Idempotency-Key: (\S+)", md, re.M)
    require(len(keys) == len(set(keys)), "独立命令键")
    require(re.findall(r"^X-Send-Grant: (\S+)", md, re.M) == ["granted", "not-granted"], "许可重放")
    for path, ident in re.findall(r"POST /internal/v1/usage/invocations/([^/]+)/([^ ]+) HTTP/1.1", md):
        require(path == (release if ident == "releases" else initial)["invocation_id"], ident)
    COUNTS["cases"] += 9


def check_task_handoff(md, task, gateway, private):
    # 联审增量单独统计。以下仅使用合成的权威事实，不能证明真实来源、集合闭合或并发行为。
    path = ROOT / "dashu-ai-services/task/dashu-task/openapi.task-metering-handoff-v1-review.yaml"
    doc = yaml.safe_load(path.read_text())
    validate(doc)
    ops = {op["operationId"]: op for methods in doc["paths"].values() for op in methods.values()}
    permissions = {
        "readRootBudgetBasis": ("dashu-task", "basisRead"),
        "readExecutionRootBudgetBinding": ("dashu-task", "bindingRead"),
        "prepareRootBudget": ("dashu-metering", "prepare"),
        "readRootBudgetPreparation": ("dashu-metering", "preparationRead"),
        "readAttemptMeteringFacts": ("dashu-metering", "factsRead"),
        "initializeAttemptInvocationGate": ("model-gateway-adapter", "gateInitialize"),
        "closeAttemptInvocations": ("model-gateway-adapter", "closureWrite"),
        "readAttemptInvocationClosure": ("model-gateway-adapter", "closureRead"),
        "finalizeUnknownBackgroundAdmission": ("dashu-metering", "admissionFinalize"),
        "readClosedAdmissionMember": ("model-gateway-adapter", "closureMemberRead"),
        "readInvocationMeteringEvidence": ("model-gateway-adapter", "meteringEvidenceRead"),
    }
    require(doc["x-contract-status"] == "FORMAL_DESIGN_BASELINE" and
            doc["x-activation-status"] == "INTEGRATION_REQUIRED" and ops.keys() == permissions.keys(), "正式交接范围及启用门禁")
    examples, checks = {}, 0

    def check(ok, reason):
        nonlocal checks
        require(ok, reason)
        checks += 1

    for name, op in ops.items():
        counterpart = gateway if name in {"finalizeUnknownBackgroundAdmission", "readClosedAdmissionMember", "readInvocationMeteringEvidence"} else task
        check(name in md and name in counterpart, name)
        owner, action = permissions[name]
        check(op["x-owner"] == owner and op["security"] == [{"peer": [], action: []}] and
              f"`{action}`" in md, name + " 独立宿主和动作")
        check(all("X-Send-Grant" not in resolve(doc, r)["headers"] for r in op["responses"].values()), name)
        media = op["responses"]["200"]["content"]["application/json"]
        v = validator(doc, media["schema"])
        if "examples" in media:
            named = {key: sample["value"] for key, sample in media["examples"].items()}
            for key, sample in named.items():
                check(v.is_valid(sample), (name, key))
            examples[name] = {key: sample["data"] for key, sample in named.items()}
        else:
            check(v.is_valid(media["example"]), name)
            examples[name] = media["example"]["data"]
        for status, response in op["responses"].items():
            if status.startswith("2"):
                continue
            schema = resolve(doc, response)["content"]["application/json"]["schema"]
            v = validator(doc, schema)
            for code in (400001, 401001, 403001, 404001, 409001, 409002, 500001, 503003, 504001):
                writes = {"prepareRootBudget", "initializeAttemptInvocationGate", "closeAttemptInvocations",
                          "finalizeUnknownBackgroundAdmission"}
                expected = str(code)[:3] == status and (code != 409002 or name in writes)
                check(v.is_valid({"code": code, "message": "error", "data": None}) == expected, (name, status, code))
    media = ops["prepareRootBudget"]["requestBody"]["content"]["application/json"]
    command = media["example"]
    request = validator(doc, media["schema"])
    check(request.is_valid(command), "准备请求")
    for key in ("account_id", "limit", "currency", "tenant_id", "environment_ref", "approval_id"):
        check(not request.is_valid(dict(command, **{key: "x"})), key)
    basis = examples["readRootBudgetBasis"]
    receipt = examples["prepareRootBudget"]
    binding = examples["readExecutionRootBudgetBinding"]
    facts = examples["readAttemptMeteringFacts"]
    check(receipt == examples["readRootBudgetPreparation"] and receipt["basis"] == binding["basis"] == basis,
          "准备与回读不一致")
    check(all(basis[k] == value for k, value in command.items()) and binding["binding"] == facts["binding"],
          "原依据或四元组不一致")
    v = validator(doc, doc["components"]["schemas"]["Basis"])
    exempt = dict(command, applicability="NOT_APPLICABLE")
    check(v.is_valid(exempt) and not v.is_valid(dict(basis, applicability="NOT_APPLICABLE")), "明确不适用")
    for change in ({"limit": "-1"}, {"limit": 100}, {"applicability": "UNKNOWN"}, {"basis_version": None}):
        check(not v.is_valid(dict(basis, **change)), change)
    prepared = validator(doc, doc["components"]["schemas"]["Prepared"])
    for result, current, allowed in ((receipt, basis, True), (None, basis, False),
                                     (dict(receipt, preparation_id="other"), basis, False),
                                     (receipt, dict(basis, basis_version="v2"), False),
                                     (dict(receipt, basis=exempt), exempt, False)):
        ok = (prepared.is_valid(result) and result["preparation_id"] == "prep_01" and
              result["basis"] == current and all(current[k] == value for k, value in command.items()))
        check(ok == allowed, "原准备回执与当前依据")
    # 模拟执行侧已闭合的原调用集合；不以计量返回的空数组自行证明无调用。
    row = facts["items"][0]
    expected = {(row["invocation_id"], row["dispatch_id"], row["reservation_id"])}
    for rows, allowed in (([row], True), ([], False), ([row, row], False),
                          ([dict(row, state="RECONCILING")], False), ([dict(row, state="RELEASED")], False),
                          ([dict(row, evidence_conflict=True)], False), ([dict(row, dispatch_id="other")], False),
                          ([row, dict(row, invocation_id="extra")], False)):
        keys = {(r["invocation_id"], r["dispatch_id"], r["reservation_id"]) for r in rows}
        ok = len(rows) == len(keys) and keys == expected and all(
            r["state"] == "SETTLED" and not r["evidence_conflict"] for r in rows)
        check(ok == allowed, "必要结算集合核对")
    check_attempt_closure(doc, ops, examples, check)
    check_admission_finalization(doc, ops, examples, check)
    check_gate_initialization(doc, ops, examples, check)
    check_closed_admission_member(doc, ops, examples, check)
    check_p0_bg_authorization(doc, ops, private, check)
    check_p0_bg_normal_flow(doc, ops, private, task, gateway, check)
    check_metering_evidence(doc, examples, check)
    print(f"PASS: formal design baseline; integration required, 1 OpenAPI, 11 operations, 18 examples, {checks} static checks")


def check_p0_bg_normal_flow(doc, ops, private, task, gateway, check):
    # 候选协议的分流算例，不表示真实客户端调用次数或存储事务已经验证。
    flow = doc["x-p0-bg-normal-flow"]
    check(set(flow) == {"root_preparation", "invocation_gate", "admission", "closure", "unknown_admission"},
          "正常与恢复分流范围")
    check("不重复调用网关 GET" in task and "无须紧接一次网关 GET" in gateway, "文档不要求重复查询")
    admission_doc = private["reserveAndAdmitBackgroundInvocation"][0]
    admission, = (op for methods in admission_doc["paths"].values() for op in methods.values()
                  if op.get("operationId") == "reserveAndAdmitBackgroundInvocation")
    check("不串行调用预算预检、当前费率预览或兼容分步写接口" in admission["description"], "不串行预览")
    close = ops["closeAttemptInvocations"]["responses"]
    for code, proof in (("200", "CLOSED"), ("200", "NEVER_OPENED"), ("202", "CLOSING")):
        media = close[code]["content"]["application/json"]
        samples = [entry["value"] for entry in media["examples"].values()] if "examples" in media else [media["example"]]
        check(any(sample["data"]["state"] == proof for sample in samples), ("关闭回执分流依据", code, proof))

    def next_step(status, proof, matched=True, complete=True):
        if status is None or (status == 202 and proof == "CLOSING" and matched):
            return "READ_CLOSURE"
        if status == 200 and proof == "CLOSED" and matched and complete:
            return "READ_METERING"
        return "DO_NOT_ACCEPT_TERMINAL"

    for args, wanted in (
        ((200, "CLOSED"), "READ_METERING"), ((202, "CLOSING"), "READ_CLOSURE"),
        ((None, None), "READ_CLOSURE"), ((200, "NEVER_OPENED"), "DO_NOT_ACCEPT_TERMINAL"),
        ((200, "CLOSED", False), "DO_NOT_ACCEPT_TERMINAL"),
        ((200, "CLOSED", True, False), "DO_NOT_ACCEPT_TERMINAL"),
    ):
        check(next_step(*args) == wanted, ("关闭路径不越过核对", args))


def check_p0_bg_authorization(doc, ops, private, check):
    # 合成授权决策：只核对评审矩阵，不验证真实签发、接线或撤权。
    policy = doc["x-p0-bg-authorization"]
    rows = policy["operations"]
    core = {"reserveAndAdmitBackgroundInvocation", "readReservation", "reconcileInvocation",
            "settleInvocation", "releaseInvocation"}
    check(policy["default"] == "DENY" and core <= private.keys() and rows.keys() == ops.keys() | core,
          "首期只包含交接与既有准入恢复操作")
    for name, row in rows.items():
        host = ops[name]["x-owner"] if name in ops else "dashu-metering"
        check(row["audience_host"] == host and bool(row["object_scope"].strip()), (name, "宿主或对象范围"))
        callers = row["allowed_callers"]
        check(bool(callers) and "*" not in callers and len(callers) == len(set(callers)), (name, "调用主体"))
    live = {name for name, row in rows.items() if row["mode"] == "LIVE_TASK"}
    current = {name for name, row in rows.items() if row["mode"] == "CURRENT_FACT"}
    check(live == {"reserveAndAdmitBackgroundInvocation"}, "仅新准入验当前任务委托")
    check(current == {"readRootBudgetBasis", "prepareRootBudget", "readExecutionRootBudgetBinding",
                      "initializeAttemptInvocationGate"}, "当前领域事实划分")
    check(all(rows[name]["mode"] == "HISTORICAL" for name in rows.keys() - live - current), "历史操作划分")

    def allowed(name, caller, host, holder=True, object_match=True, delegation=True, authority=True):
        row = rows.get(name)
        return bool(row and holder and object_match and authority and host == row["audience_host"]
                    and caller in row["allowed_callers"] and (row["mode"] != "LIVE_TASK" or delegation))

    gateway = "managed-egress-gateway"
    meter = "dashu-metering"
    target = "model-gateway-adapter"
    admission = "reserveAndAdmitBackgroundInvocation"
    verify = "readClosedAdmissionMember"
    finalizer = "metering-admission-finalizer"
    for request, constraints, want in (
        ((admission, gateway, meter), {}, True),
        ((admission, gateway, meter), {"delegation": False}, False),
        ((admission, gateway, meter), {"authority": False}, False),
        ((admission, gateway, meter), {"holder": False}, False),
        ((admission, gateway, target), {}, False),
        (("readReservation", gateway, meter), {"delegation": False}, True),
        (("reconcileInvocation", gateway, meter), {}, False),
        (("settleInvocation", "authorized-receipt-adapter", meter), {"delegation": False}, True),
        (("releaseInvocation", "authorized-receipt-adapter", meter), {}, False),
        (("releaseInvocation", gateway, meter), {"object_match": False}, False),
        (("closeAttemptInvocations", "task-terminal-reader", target), {}, False),
        ((verify, finalizer, target), {"delegation": False}, True),
        ((verify, finalizer, target), {"authority": False}, False),
        ((verify, finalizer, target), {"object_match": False}, False),
        (("readAttemptInvocationClosure", finalizer, target), {}, False),
        (("reserveInvocation", gateway, meter), {}, False),
    ):
        check(allowed(*request, **constraints) == want, ("授权正反例", request, constraints))


def check_metering_evidence(doc, examples, check):
    # 只模拟证据与账务判定；不证明来源、真实事务或供应商最终性。
    samples = examples["readInvocationMeteringEvidence"]
    usage, pending = samples["usage"], samples["pending"]
    schema = validator(doc, doc["components"]["schemas"]["InvocationMeteringEvidence"])
    fence = dict(pending, kind="NOT_SENT_FENCE", evidence_ref="ev_01", fence_ref="fence_01")
    nocharge = {k: v for k, v in usage.items() if k not in {"receipt_ref", "usage"}}
    nocharge.update(kind="FINAL_NO_CHARGE", evidence_ref="ev_02")
    for data, want in ((usage, True), (pending, True), (fence, True), (nocharge, True),
                       (dict(pending, evidence_ref="ev_01"), False),
                       (dict(fence, usage=usage["usage"]), False),
                       (dict(nocharge, provider_receipt_ref=None), False),
                       (dict(usage, amount="0"), False),
                       (dict(usage, usage={"input_tokens": -1, "output_tokens": 0}), False)):
        check(schema.is_valid(data) == want, ("证据形态", data["kind"]))
    def usable(data):
        if not schema.is_valid(data) or data["kind"] != "FINAL_USAGE":
            return False
        keys = ("tenant_ref", "environment_ref", "binding", "invocation_id", "dispatch_id",
                "request_digest", "receipt_ref", "provider_ref", "resource_ref", "resource_version")
        if any(data[k] != usage[k] for k in keys):
            return False
        tokens = data["usage"]
        return "cached_input_tokens" in tokens and tokens["cached_input_tokens"] <= tokens["input_tokens"]
    for data, want in ((usage, True), (pending, False), (fence, False), (nocharge, False),
                       (dict(usage, dispatch_id="other"), False),
                       (dict(usage, resource_version="v2"), False),
                       (dict(usage, usage={"input_tokens": 20, "output_tokens": 1}), False),
                       (dict(usage, usage={"input_tokens": 20, "output_tokens": 1, "cached_input_tokens": 21}), False),
                       (dict(usage, usage={"input_tokens": 0, "output_tokens": 0, "cached_input_tokens": 0}), True)):
        check(usable(data) == want, "锁价所需分项及原绑定")
    recovery = yaml.safe_load(PRIVATE.read_text())
    writes = {op["operationId"]: op for methods in recovery["paths"].values()
              for op in methods.values() if isinstance(op, dict) and op.get("operationId") in
              {"settleInvocation", "releaseInvocation", "reconcileInvocation"}}
    for name, op in writes.items():
        check(op["x-evidence-flow"] == writes["reconcileInvocation"]["x-evidence-flow"], (name, "统一异常"))
        for status in ("409", "502", "503", "504"):
            check(status in op["responses"], (name, status))
    release = validator(recovery, recovery["components"]["schemas"]["ReleaseInput"])
    for payload, want in (({}, True), ({"evidence_ref": "ev_01"}, True),
                          ({"evidence_ref": None}, False), ({"evidence_ref": ""}, False)):
        check(release.is_valid(payload) == want, "条件证据引用")
    # 原子互斥的合成模型：无引用仅未准入可释放，已准入不能靠关门释放。
    for admitted, has_ref, kind, may_send, want in (
        (False, False, None, False, True), (True, False, None, False, False),
        (True, True, "NOT_SENT_FENCE", False, True), (True, True, "NOT_SENT_FENCE", True, False),
        (True, True, "FINAL_NO_CHARGE", True, True), (True, True, "UNKNOWN", True, False),
        (True, True, "FINAL_USAGE", True, False)):
        ok = (not admitted and not has_ref) or (admitted and has_ref and
              (kind == "FINAL_NO_CHARGE" or (kind == "NOT_SENT_FENCE" and not may_send)))
        check(ok == want, "释放证据与准入互斥")


def check_closed_admission_member(doc, ops, examples, check):
    # 合成权威回读，不证明实际网关路由、认证或跨副本存储行为。
    proof = examples["readClosedAdmissionMember"]
    media = ops["finalizeUnknownBackgroundAdmission"]["requestBody"]["content"]["application/json"]
    claim = media["example"]
    v = validator(doc, doc["components"]["schemas"]["ClosedAdmissionMember"])
    expected = dict(claim, invocation_id="inv_01")
    cases = (
        (proof, True), (dict(proof, closure_state="CLOSED"), True),
        (None, False), (dict(proof, closure_state="NEVER_OPENED"), False),
        (dict(proof, closure_state="OPEN"), False), (dict(proof, admission_may_have_started=False), False),
        (dict(proof, binding=dict(proof["binding"], epoch=99)), False),
        (dict(proof, gate_ref="other"), False), (dict(proof, closure_ref="other"), False),
        (dict(proof, invocation_id="other"), False), (dict(proof, dispatch_id="other"), False),
        (dict(proof, request_digest="sha256:" + "b" * 64), False), (dict(proof, items=[]), False),
    )
    for result, allowed in cases:
        check((v.is_valid(result) and all(result[k] == value for k, value in expected.items())) == allowed,
              ("单成员关闭事实及原裁决绑定", result))
    for key in proof:
        check(not v.is_valid({k: value for k, value in proof.items() if k != key}), ("缺少关闭事实字段", key))


def check_admission_finalization(doc, ops, examples, check):
    name = "finalizeUnknownBackgroundAdmission"
    op = ops[name]
    check(any(p.get("name") == "Idempotency-Key" and p["required"] for p in op["parameters"]), "原裁决键")
    media = op["requestBody"]["content"]["application/json"]
    payload = media["example"]
    request = validator(doc, media["schema"])
    check(request.is_valid(payload), "原准入裁决输入")
    for patch in ({"closure_ref": None}, {"request_digest": "unbound"}, {"tenant_id": "self-reported"},
                  {"reservation_id": "caller-selected"}, {"binding": dict(payload["binding"], epoch=0)}):
        check(not request.is_valid(dict(payload, **patch)), ("裁决输入反例", patch))
    admitted, blocked = (examples[name][key] for key in ("admitted", "noAdmission"))
    closure = examples["closeAttemptInvocations"]["closed"]
    member, = closure["items"]
    keys = ("invocation_id", "dispatch_id", "reservation_id")
    check(all(admitted[k] == v for k, v in payload.items()) and
          all(admitted[k] == member[k] for k in keys), "原准入裁决与网关成员绑定")
    check(admitted["closure_ref"] == closure["closure_ref"] and admitted["binding"] == closure["binding"], "原关闭绑定")
    receipt = validator(doc, doc["components"]["schemas"]["AdmissionFinalization"])
    for sample in (dict(blocked, reservation_id="illegal"), dict(admitted, reservation_id=None),
                   dict(blocked, ledger_refs=[]), dict(admitted, send_grant="granted"),
                   dict(blocked, disposition="RELEASED"), dict(blocked, disposition="UNKNOWN")):
        check(not receipt.is_valid(sample), ("裁决回执反例", sample))
    check_admission_finalization_races(check)


def check_admission_finalization_races(check):
    # 合成同一调用的持久裁决点：在途、丢包不等于提交，回执遗失不清除已提交状态。
    def replay(events):
        winner, holds, decision_key, result = None, 0, None, None
        for action, key in events:
            if action == "ADMIT":
                result = "NO_GRANT"
                if winner is None:
                    winner, holds, result = "ADMITTED", 1, "GRANT"
            elif action == "FINALIZE":
                if decision_key is not None and key != decision_key:
                    result = "CONFLICT"
                    continue
                winner = winner or "NO_ADMISSION"
                decision_key, result = key, winner
            elif action in ("LOST_RESPONSE", "IN_FLIGHT"):
                result = None
        return winner, holds, result

    for events, expected in (
        (("ADMIT:old", "FINALIZE:close"), ("ADMITTED", 1, "ADMITTED")),
        (("FINALIZE:close", "ADMIT:old"), ("NO_ADMISSION", 0, "NO_GRANT")),
        (("FINALIZE:close", "LOST_RESPONSE:", "FINALIZE:close"), ("NO_ADMISSION", 0, "NO_ADMISSION")),
        (("FINALIZE:close", "ADMIT:new"), ("NO_ADMISSION", 0, "NO_GRANT")),
        (("FINALIZE:close", "FINALIZE:different"), ("NO_ADMISSION", 0, "CONFLICT")),
        (("ADMIT:old", "ADMIT:old"), ("ADMITTED", 1, "NO_GRANT")),
        (("IN_FLIGHT:old",), (None, 0, None)),
    ):
        check(replay(step.split(":", 1) for step in events) == expected, ("同一调用互斥", events))


def check_attempt_closure(doc, ops, examples, check):
    close, read = (ops[name] for name in ("closeAttemptInvocations", "readAttemptInvocationClosure"))
    closing_media = close["responses"]["202"]["content"]["application/json"]
    closing_example = closing_media["example"]
    closed = examples["closeAttemptInvocations"]["closed"]
    opening = closing_example["data"]
    facts = examples["readAttemptMeteringFacts"]
    member, = closed["items"]
    row, = facts["items"]
    no_admission = {"invocation_id": "inv_denied", "dispatch_id": "dispatch_denied", "disposition": "NO_ADMISSION"}
    check(examples["closeAttemptInvocations"] == examples["readAttemptInvocationClosure"] and
          closed["binding"] == facts["binding"], "闭合读写关联")
    check(all(opening[k] == closed[k] for k in ("binding", "gate_ref", "closure_ref")), "关闭标识稳定")
    check("requestBody" not in close and "requestBody" not in read, "关闭无正文")
    check(any(p.get("name") == "Idempotency-Key" and p["required"] for p in close["parameters"]) and
          all(p.get("name") != "Idempotency-Key" for p in read["parameters"]), "只对关闭命令使用幂等键")
    check(validator(doc, closing_media["schema"]).is_valid(closing_example), "202 持久关闭待核清")
    for op, accepts in ((close, False), (read, True)):
        schema = op["responses"]["200"]["content"]["application/json"]["schema"]
        check(validator(doc, schema).is_valid(closing_example) == accepts, "读得进度不等于命令已闭合")
    closing = validator(doc, doc["components"]["schemas"]["ClosingInvocations"])
    closed_schema = validator(doc, doc["components"]["schemas"]["ClosedInvocations"])
    check(not closing.is_valid(dict(opening, items=[])), "未闭合不暴露部分集合")
    for items, allowed in (([], True), ([no_admission], True), ([member, member], False),
                           ([dict(no_admission, reservation_id="res_02")], False),
                           ([{k: v for k, v in member.items() if k != "reservation_id"}], False)):
        check(closed_schema.is_valid(dict(closed, items=items)) == allowed, ("闭合结构", items))
    check_closure_matching(check, closed, facts, row, member, no_admission)
    check_closure_interleavings(check)


def check_gate_initialization(doc, ops, examples, check):
    name = "initializeAttemptInvocationGate"
    op, opened = ops[name], examples[name]
    closed, never = (examples["closeAttemptInvocations"][k] for k in ("closed", "neverOpened"))
    check("requestBody" not in op and any(p.get("name") == "Idempotency-Key" and p["required"]
          for p in op["parameters"]), "门禁初始化只绑定路径四元组和原键")
    check(all(opened[k] == closed[k] for k in ("binding", "gate_ref")), "首次执行门禁与关闭引用一致")
    v = validator(doc, doc["components"]["schemas"]["OpenInvocationGate"])
    for value in (never, closed, dict(opened, gate_ref=None), dict(opened, send_grant="granted")):
        check(not v.is_valid(value), ("初始化回执不能混入终态或许可", value))
    v = validator(doc, doc["components"]["schemas"]["NeverOpenedInvocationGate"])
    for value in (dict(never, items=[]), dict(never, gate_ref="fake_gate"), dict(never, state="CLOSED")):
        check(not v.is_valid(value), ("从未开启不能冒充零调用", value))
    v = validator(doc, doc["components"]["schemas"]["ClosedInvocations"])
    check(not v.is_valid({k: value for k, value in dict(closed, items=[]).items() if k != "gate_ref"}), "空集须绑定原门禁")
    check_gate_ordering(check)


def check_gate_ordering(check):
    # 合成同一原绑定的持久状态；副本仅丢本地观察，不丢本域权威状态。
    def simulate(events):
        state, binding, observed, close_intent, authorized = "ABSENT", None, None, False, False
        for event in events:
            if event == "INIT" and state == "ABSENT":
                state, binding = "OPEN", "gate_01"
                observed = binding
            elif event == "REPLAY":
                observed = binding if state == "OPEN" else None
            elif event in ("LOST_RESPONSE", "SWITCH_REPLICA"):
                observed = None
            elif event == "CLOSE_INTENT":
                close_intent = True
            elif event == "CLOSE":
                close_intent = True
                if state in ("ABSENT", "OPEN"):
                    state = "NEVER_OPENED" if state == "ABSENT" else "CLOSED"
            elif event == "AUTHORIZE":
                authorized |= bool(observed) and not close_intent
        return state, binding, authorized

    for events, expected in (
        (("INIT", "AUTHORIZE", "CLOSE"), ("CLOSED", "gate_01", True)),
        (("INIT", "LOST_RESPONSE", "AUTHORIZE"), ("OPEN", "gate_01", False)),
        (("INIT", "LOST_RESPONSE", "SWITCH_REPLICA", "REPLAY", "AUTHORIZE"), ("OPEN", "gate_01", True)),
        (("CLOSE", "INIT", "REPLAY", "AUTHORIZE"), ("NEVER_OPENED", None, False)),
        (("INIT", "CLOSE", "REPLAY", "AUTHORIZE"), ("CLOSED", "gate_01", False)),
        (("INIT", "CLOSE_INTENT", "AUTHORIZE", "CLOSE"), ("CLOSED", "gate_01", False)),
        (("AUTHORIZE",), ("ABSENT", None, False)),
    ):
        check(simulate(events) == expected, ("初始化与关闭顺序", events))


def check_closure_matching(check, closed, facts, row, member, no_admission):
    # 已验证宿主及可信租户环境是测试输入，不从请求正文推导；这里只模拟终态门禁。
    def matches(evidence, ledger, expected, releasable):
        if evidence is None or evidence["state"] != "CLOSED" or ledger is None:
            return False
        if evidence["binding"] != expected or ledger["binding"] != expected or evidence["gate_ref"] != closed["gate_ref"]:
            return False
        members, rows = evidence["items"], ledger["items"]
        for items in (members, rows):
            if any(len({r[key] for r in items}) != len(items) for key in ("invocation_id", "dispatch_id")):
                return False
        keys = ("invocation_id", "dispatch_id", "reservation_id")
        admitted = {tuple(r[k] for k in keys) for r in members if r["disposition"] == "ADMITTED"}
        return admitted == {tuple(r[k] for k in keys) for r in rows} and all(
            not r["evidence_conflict"] and (r["state"] == "SETTLED" or
                                           (r["state"] == "RELEASED" and r["invocation_id"] in releasable))
            for r in rows
        )

    binding = closed["binding"]
    empty_ledger = dict(facts, items=[])
    released = dict(facts, items=[dict(row, state="RELEASED")])
    for evidence, ledger, releasable, expected in (
        (closed, facts, set(), True), (closed, empty_ledger, set(), False),
        (None, empty_ledger, set(), False), (dict(closed, state="CLOSING"), empty_ledger, set(), False),
        (dict(closed, items=[]), empty_ledger, set(), True), (dict(closed, items=[]), None, set(), False),
        (dict(closed, state="NEVER_OPENED", items=[]), empty_ledger, set(), False),
        (dict(closed, gate_ref="another_gate", items=[]), empty_ledger, set(), False),
        (dict(closed, items=[no_admission]), empty_ledger, set(), True),
        (dict(closed, items=[dict(no_admission, invocation_id=row["invocation_id"])]), facts, set(), False),
        (dict(closed, items=[member, dict(no_admission, dispatch_id=member["dispatch_id"])]), facts, set(), False),
        (dict(closed, binding=dict(binding, epoch=binding["epoch"] + 1)), facts, set(), False),
        (closed, dict(facts, binding=dict(binding, claim_id="other")), set(), False),
        (closed, dict(facts, items=[dict(row, reservation_id="other")]), set(), False),
        (closed, released, set(), False), (closed, released, {row["invocation_id"]}, True),
        (closed, dict(facts, items=[dict(row, state="RECONCILING")]), set(), False),
        (closed, dict(facts, items=[dict(row, evidence_conflict=True)]), set(), False),
    ):
        check(matches(evidence, ledger, binding, releasable) == expected, ("门禁匹配", evidence, ledger))


def check_closure_interleavings(check):
    # 只枚举同一原绑定的线性化顺序，不替代真实跨副本故障试验。
    def simulate(events):
        fenced, state, intents = False, "ABSENT", 0
        for event in events:
            if event == "REGISTER" and not fenced and state == "ABSENT":
                state = "REGISTERED"
            elif event == "BEGIN" and not fenced and state == "REGISTERED":
                state = "IN_FLIGHT"
            elif event == "CLOSE":
                fenced = True
                if state == "REGISTERED":
                    state = "NO_ADMISSION"
            elif event == "ADMITTED" and state == "IN_FLIGHT":
                state = "ADMITTED"
            elif event == "INTENT" and not fenced and state == "ADMITTED" and intents == 0:
                intents = 1
        return fenced and state != "IN_FLIGHT", state, intents

    for events, expected in (
        (("CLOSE", "REGISTER", "BEGIN"), (True, "ABSENT", 0)),
        (("REGISTER", "CLOSE", "BEGIN"), (True, "NO_ADMISSION", 0)),
        (("REGISTER", "BEGIN", "CLOSE", "TIMEOUT", "NOT_FOUND"), (False, "IN_FLIGHT", 0)),
        (("REGISTER", "BEGIN", "CLOSE", "ADMITTED", "INTENT", "CLOSE"), (True, "ADMITTED", 0)),
        (("REGISTER", "BEGIN", "ADMITTED", "INTENT", "CLOSE", "INTENT"), (True, "ADMITTED", 1)),
    ):
        check(simulate(events) == expected, events)


def main():
    private, public, docs = {}, {}, {}
    files = sorted(HERE.glob("openapi.*.yaml")) + [PUBLIC]
    require(len(files) == 7, files)
    for file in files:
        doc = yaml.safe_load(file.read_text())
        validate(doc)
        docs[file] = doc
        target = public if file == PUBLIC else private
        entries = read_operations(doc, file == PUBLIC)
        require(not entries.keys() & target.keys(), file)
        target.update(entries)
    require(len(private) == 18 and len(public) == 8, (len(private), len(public)))
    for name, entry in public.items():
        require(signature(entry) == signature(private[name]), name)
    for name in ("Usage", "UsageDetail", "UsageSummary", "UsageList", "InvocationMeasurement", "Balance"):
        require(docs[PUBLIC]["components"]["schemas"][name] == docs[PRIVATE]["components"]["schemas"][name], name)
    md = next(DOCS.rglob("大树计量服务 API*md")).read_text()
    cm = next(DOCS.rglob("大树控制面 API 协议-正式版-V1.0.10.md")).read_text()
    for name, (_, method, path, *_) in private.items():
        require(method.upper() + " " + path in md, name)
    require("调用 UUID" not in md and "不限定 UUID" in md, "调用标识")
    require("按权威源过滤后分页" not in md.split("### 3.10 ")[0], "非分页接口")
    check_markdown(md.split("### 3.12 ")[0], private, False)
    check_markdown(cm.split("#### 92. listQuotaAccounts")[1].split("#### 98A.")[0], public, True)
    check_usage(docs[PRIVATE], private)
    check_usage(docs[PUBLIC], public)
    check_recovery(docs[PRIVATE], private)
    check_other_boundaries(private, public, md, cm)
    check_matrix(private, public, md, cm)
    check_projection_rules(private, public)
    check_chain(private, public, md, cm)
    receipt = private["readQuotaChangeReceipt"]
    v = validator(receipt[0], receipt[0]["components"]["schemas"]["QuotaChangeReceipt"])
    row = receipt[-1]["200"]["example"]["data"]
    allowed = {("NOT_CONSUMED", "NOT_STARTED"), ("UNKNOWN", "UNKNOWN"), ("CONSUMED", "UNKNOWN"),
               ("CONSUMED", "NOT_APPLIED"), ("CONSUMED", "APPLIED")}
    balance = private["fulfillQuotaChange"][-1]["200"]["example"]["data"]
    for consumed in ("NOT_CONSUMED", "UNKNOWN", "CONSUMED"):
        for state in ("NOT_STARTED", "UNKNOWN", "NOT_APPLIED", "APPLIED"):
            case(v, dict(row, consumption_state=consumed, application_state=state,
                         fulfillment_id=None if state == "NOT_STARTED" else "f1",
                         balance=balance if state == "APPLIED" else None,
                         reason_code="STALE" if state == "NOT_APPLIED" else None), (consumed, state) in allowed)
    seq = next(DOCS.rglob("大树任务协调模块 API*md")).read_text().split("### SEQ-01 可追踪性协议走查")[1]
    seq = seq.split("**本批验收（SEQ-01）")[0]
    require("§3.2" not in seq and seq.count("计量 §3.3 GET") == 2 and "不适用后台 WORKER/TASK" in seq, "本机查证")
    checklist = next((ROOT / "dashu-ai-document").rglob("大树全产品测试验收清单 V1.0.md")).read_text()
    zero = next(line for line in checklist.splitlines() if line.startswith("| P1-09-04 |"))
    require(all(x in zero for x in ("SETTLED + ADMITTED", "RELEASED + FENCED", "未知保留全额", "不再过账")), "零实耗")
    COUNTS["cases"] += 2
    require(md.count("**请求字段**（POST，JSON 请求体）") == 5, "POST 请求体")
    gateway = next(DOCS.rglob("大树模型网关适配服务 API*md")).read_text()
    require("按 §3.4.2 采用独立私有只读子资源及独立授权" in gateway, "证据选型")
    require("`FENCED` 仅随 `RELEASED` 返回" in md and "禁止 `RESERVED/RECONCILING + FENCED`" in md,
            "网关闭合或禁发不产生计量围栏中间态")
    COUNTS["cases"] += 3
    task = next(DOCS.rglob("大树任务协调模块 API*md")).read_text()
    chain = task.split("**P0-BG 逐跳验收契约")[1].split("| 7. 桌面查证")[0]
    require(chain.index("2. 持久受理") < chain.index("2a. 根预算门禁") < chain.index("3. Worker 领取"), "根预算门禁")
    require("计量 §3.4.1 目标" in chain and "计量状态走 §3.2" not in task, "任务计量引用")
    worker = task.split("### 4.12 后台执行协调")[1].split("### 4.13 ")[0]
    require("终态计量交接" in worker and "不授任务中心 §3.3 或写账权限" in worker, "终态交接边界")
    require("旧键仍返回原 `RECONCILING`" in md and "仅 §3.3 GET" in md, "对账重放")
    require("CONSUMED + UNKNOWN` 仅表明" in md and "不重新消费" in md, "调额恢复")
    require("基础报文不可空的 occurred_at 无法表达" in cm and "基础列表和详情的必填" in md, "未出站时间")
    COUNTS["cases"] += 6
    print("PASS: 7 OpenAPI, 18 private operations, 8 public mappings", COUNTS)
    check_task_handoff(md, task, gateway, private)


if __name__ == "__main__":
    main()
