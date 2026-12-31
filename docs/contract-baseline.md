# 计量服务契约基线清点（只读，2026-12-29）

> 本文件是 `dashu-metering-dev` 任务 1.1 的可复验清单：只登记 6 份评审 OpenAPI、[计量 API 正式版 V1.0](<../../dashu-document/03-接口协议/02-服务 API 分册/大树计量服务 API 接口详细设计-正式版-V1.0.md>)、控制面目标契约与 `check_metering_contracts.py` 的现状，不改写任何契约文件，不作签认、冻结或放行结论。设计冲突分类见 [design.md D11](<../../openspec/changes/dashu-metering-dev/design.md#d11-候选开关与六类冲突登记>)。

## 复现命令

在 `dashu-metering/` 下执行（输出与本表逐项对照）：

```bash
python3 - <<'PY'
import re, glob
for f in sorted(glob.glob('openapi.*.yaml')):
    s = open(f, encoding='utf-8').read()
    print(f, len(s.splitlines()), re.findall(r'^    operationId:\s*(\S+)', s, re.M))
PY
python3 - <<'PY'
import yaml
priv = yaml.safe_load(open('openapi.metering-recovery-v1-review.yaml', encoding='utf-8'))
pub = yaml.safe_load(open('../dashu-control-panel/openapi.control-v2-target.yaml', encoding='utf-8'))
for n in ('Usage','UsageDetail','UsageSummary','UsageList','InvocationMeasurement','Balance'):
    print(n, priv['components']['schemas'][n] == pub['components']['schemas'][n])
PY
```

`check_metering_contracts.py:984-998` 的自身口径为 6 份评审 OpenAPI + 1 份控制面目标契约、18 项私有操作、8 项公开映射、6 个共享 Schema；其 `ROOT = HERE.parents[2]`（`:17`）推导的 `dashu-ai-document/`、`dashu-ai-services/` 仓外路径在当前工作区不存在，脚本不可直接运行，见下文「历史证据冲突」。

## 18 项私有操作

路径统一省略 `/internal/v1` 前缀；`openapi.background-invocation-admission-target.yaml` 的合并准入路径自带该前缀。

| # | operationId | 方法 | 路径 | 契约文件 |
|---|---|---|---|---|
| 1 | `reserveAndAdmitBackgroundInvocation` | POST | `/internal/v1/usage/invocations/{invocation_id}/reservation-admissions` | `openapi.background-invocation-admission-target.yaml` |
| 2 | `reserveInvocation` | POST | `/usage/invocations/{invocation_id}/reservations` | `openapi.metering-recovery-v1-review.yaml` |
| 3 | `readReservation` | GET | `/usage/invocations/{invocation_id}/reservation` | 同上 |
| 4 | `admitInvocation` | POST | `/usage/invocations/{invocation_id}/admissions` | 同上 |
| 5 | `reconcileInvocation` | POST | `/usage/invocations/{invocation_id}/reconciliations` | 同上 |
| 6 | `settleInvocation` | POST | `/usage/invocations/{invocation_id}/settlements` | 同上 |
| 7 | `releaseInvocation` | POST | `/usage/invocations/{invocation_id}/releases` | 同上 |
| 8 | `getQuotaBalance` | GET | `/quota-accounts/{account_id}/balance` | 同上 |
| 9 | `getUsageSummary` | GET | `/usage/summary` | 同上 |
| 10 | `listUsage` | GET | `/usage/invocations` | 同上 |
| 11 | `getUsage` | GET | `/usage/invocations/{invocation_id}` | 同上 |
| 12 | `listQuotaAccounts` | GET | `/quota-accounts` | `openapi.quota-management-v1-review.yaml` |
| 13 | `requestQuotaChange` | POST | `/quota-change-requests` | 同上 |
| 14 | `fulfillQuotaChange` | POST | `/quota-change-requests/{approval_id}/fulfillments` | 同上 |
| 15 | `readQuotaChangeReceipt` | GET | `/quota-change-requests/{approval_id}` | 同上 |
| 16 | `listEmployeeUsage` | GET | `/usage/employees` | `openapi.domain-projection-review.yaml` |
| 17 | `checkTaskBudget` | POST | `/task-budget-checks` | `openapi.task-budget-v1-review.yaml` |
| 18 | `getCurrentTaskTariff` | GET | `/task-tariffs/current` | `openapi.task-tariff-v1-review.yaml` |

清点结果：6 份文件共 18 个 `operationId`、18 条路径（合并准入文件 1、恢复主文件 10、额度管理 4、域投影 1、预算 1、费率 1）；`check_metering_contracts.py:983` 的 `len(private) == 18` 与本地清点一致。

## 8 项公开映射与 6 个共享 Schema

控制面 `dashu-control-panel/openapi.control-v2-target.yaml`（1.0.10-review，121 操作）中额度／用量分组的 8 项，与私有目录按 `signature()` 逐项对应：

| 公开路径（省略 `/api/v2`） | operationId |
|---|---|
| `/quota-accounts` | `listQuotaAccounts` |
| `/quota-accounts/{account_id}/balance` | `getQuotaBalance` |
| `/quota-change-requests` | `requestQuotaChange` |
| `/quota-change-requests/{approval_id}/fulfillments` | `fulfillQuotaChange` |
| `/usage/summary` | `getUsageSummary` |
| `/usage/invocations` | `listUsage` |
| `/usage/invocations/{invocation_id}` | `getUsage` |
| `/usage/employees` | `listEmployeeUsage` |

6 个共享 Schema：`Usage`、`UsageDetail`、`UsageSummary`、`UsageList`、`InvocationMeasurement`、`Balance`；在 `openapi.metering-recovery-v1-review.yaml` 与目标契约 `components.schemas` 下逐字相等（本地 YAML 比对 6/6 为 `True`）。本变更不改控制面公开契约的方法、路径、`operationId` 与状态语义。

## 两库结构基线（只读计数）

| 文件 | 标记 | 表 | 字段／行上中文注释 | 命名约束 | 显式索引 | 外键 | 函数＋触发器 |
|---|---|---|---|---|---|---|---|
| `database/meter/schema.sql` | 评审稿，非冻结 | 7 | 103 / 103 | 45 | 7 | 5 | 1 + 1 |
| `database/task_tariff/schema.sql` | 评审稿，非冻结 | 1（`versions` 16 字段） | 16 / 16 | 12 | 1 | 0 | 1 + 1 |
| 合计 | — | 8 | 119 / 119 | 57 | 8 | 5 | 4 |

统计口径：字段行以 `CREATE TABLE` 块内的列定义为准，`EXCLUDE USING gist (resource_scope WITH =, ...)` 等约束行不计字段；`CONSTRAINT` 计数含 `pk_`/`uk_`/`ck_`/`fk_` 与排除约束。计数是运行时 SQL 对齐的静态依据，不等于 `MDB-G1` 的同条件复测结论。

## D11 六类冲突登记（默认阻断）

| 冲突类别 | 现状与证据 | 默认阻断与承接 |
|---|---|---|
| 归属冲突 | `task-tariff`→`task_tariff` 为 `Q1` 送审口径；两份 `schema.sql` 头部均写「`MDB-Q1`–`MDB-Q5`、`MDB-G1`–`MDB-G3` 仍为 GATE_PENDING」 | 不改 13 逻辑库／7 工程标识、12 部署单元计数；不物理移动目录；交 `MDB-Q1` |
| 方案命名与目录冲突 | `schema/metering_service.sql`、`007_task_tariffs.sql`、统一 `database/` 根已被最终裁决废弃；仓内仅有 `database/<库名>/schema.sql` | 不恢复旧名、不新建 `candidate/`／`_review/`／评审索引或第二套基线 |
| 协议冲突 | M-06 审批消费差异／恢复授权／公开错误映射、M-07 `PARTIAL` 与独立诊断、H-03 `admission-finalizations`、11 项 P0-BG 交接私有线规与 16 项授权矩阵仍待会签；`listEmployeeUsage` 为待冻结候选 | 未联签不启用对应分支、不新增正式状态枚举或公开路由；候选开关默认 `false` |
| 门禁冲突 | `MDB-Q1`–`Q5`／`MDB-G1`–`G3`、`ERR-01`／`IDEM-02`／`REV-03`／`SSE-04`／`AUD-05`、`H-01`–`H-04`、`BG-M01`–`BG-M07`、`P0-BG`／`REL-05` | 保持 `GATE_PENDING`／待决，不勾选验收 Case，不把本清单或严格校验当放行证据 |
| 历史证据冲突 | `check_metering_contracts.py:17-19`、`:510` 的 `ROOT = HERE.parents[2]` 推导到 `/Users/zouqifeng/Documents/go/src/`，`dashu-ai-document/03-接口与协议`、`dashu-ai-services/access/dashu-control-panel/openapi.control-v2-target.yaml`、`dashu-ai-services/task/dashu-task/openapi.task-metering-handoff-v1-review.yaml` 均不存在；`postgres_integration_test.go` 引用的 `../../schema/metering_service.sql` 亦不存在；`internal/metering/testdata/legacy_task_meter_role.sql` 为旧授权样例 | 脚本只作离线静态基准，不改旧 monorepo 常量、不伪造其通过输出；旧列 SQL 与旧夹具只作迁移证据、不作为目标基线 |
| 版本状态冲突 | 两份 `schema.sql` 仍标「评审稿，非冻结」；`GET /usage/employees` 的 128/129/256/257 字符实测与目录数据源未具备 | 不冻结结构、不提前启用候选、不宣称正式空库初始化／回填／角色重授 |

## 应用阶段新增差异登记（只读，2026-12-29）

- `3.3` 原验收文字要求 owner UPDATE 断言 `55000`；`database/task_tariff/schema.sql:87-96` 的 `deny_version_mutation()` 使用默认 `P0001`，隔离库实测 SQLSTATE 为 `P0001`。DDL 正文与逐字段中文注释不得改写，故只登记该 SQLSTATE 差异并交 `MDB-G1`／协议冲突门禁，不伪造 `55000` 通过输出。2026-12-30 用户裁决将 `3.3` 验收文字修订为实测 `P0001`（DDL 保持 0 次正文改写），差异登记与门禁状态不变。
- 设置 `METERING_TEST_POSTGRES_DSN` 会激活 `internal/metering` 中引用 `../../schema/metering_service.sql` 的历史集成测试；该文件在当前工作区不存在（见上表历史证据冲突）。隔离入口改用 `internal/infrastructure` 的 `METERING_TEST_POSTGRES_DSN`／`TARIFF_TEST_OWNER_DSN`／`TARIFF_TEST_READER_DSN`，只加载同一份 `database/*/schema.sql`，不恢复旧编号脚本、不改历史夹具。

## GATE_PENDING 台账（任务 8.2）

> 承接位置＝本变更内登记／受该门禁约束的代码或文档位置；责任域与所需证据类型由各权威域提供。所有条目状态均为 `GATE_PENDING`／待验收，本表不勾选任何验收 Case，代码交付、静态校验与隔离测试都不使条目提级。

| 门禁／待决项 | 承接位置 | 默认阻断行为 | 责任域 | 所需证据类型 |
|---|---|---|---|---|
| `MDB-Q1`（`task-tariff` 归属 `Q1` 送审） | `database/task_tariff/schema.sql`、`docs/contract-baseline.md` 归属冲突 | 不改 13 库／7 工程标识、12 部署单元，不物理移动目录 | 数据库归属责任域 | 归属签认单 |
| `MDB-Q2`（M-06／M-07 候选表名） | 设计 D11 协议冲突、候选开关 | 候选默认关闭、不新增基线表 | 计量与审批责任域 | 候选启用评审记录 |
| `MDB-Q3`（保留窗口／恢复口径） | 设计阶段边界、运行时恢复扫描 | 不冻结保留窗口、不按超时判零实耗 | 运行与财务责任域 | RPO／RTO 与恢复演练证据 |
| `MDB-Q4`（目录与 SQL 命名覆盖） | `scripts/check_schema_baseline.py`、`docs/contract-baseline.md` 两库结构基线 | 只作静态计数，不改 DDL、不执行正式空库初始化 | 数据库责任域 | 正式空库同条件复测报告 |
| `MDB-Q5`（锁价与费率版本裁决） | 设计 D7/D8、费率库 `versions` | 历史结算不访问当前费率、不跨库 JOIN | 计价与网关责任域 | 锁价快照与算例验收证据 |
| `MDB-G1` | 两库 `schema.sql`、基线脚本 | 结构冻结、`Q1` 签认与 `MDB-Q4` 复测前不放行 | 数据库责任域 | 签认单＋空库复测 |
| `MDB-G2` | 候选开关、11 项交接、16 项矩阵 | 未联合签验不启用候选、不注册现行私有线规 | 计量／任务／网关／审批责任域 | 联合签验单与证据读取入口 |
| `MDB-G3` | 联调入口与证据台账 | 不勾选 `BG-*`/`REL-*` Case、不宣称上线放行 | 放行责任域 | 真实联验与放行证据 |
| `ERR-01`（消费未知选码） | 统一异常映射 `internal/transport/envelope.go`、设计 D10 | 未知只按原标识查证、不推断未办理 | 审批与计量责任域 | 送审签认单 |
| `IDEM-02`（幂等键保留期） | 持久命令设计、`specs/metering-admission-api` | 保留期不冻结、不按短期缓存清理未确认副作用 | 运行责任域 | 保留期签认单 |
| `REV-03`（撤权封闭生效边界） | 逐动作授权 `internal/transport/auth.go` | 撤权后实时验权、不继承历史回执 | 身份与权限责任域 | 封闭生效边界签认单 |
| `SSE-04`（模型网关协议放行） | 网关证据适配器边界 | 未放行不启用收费出站 | 网关责任域 | 协议放行签认单 |
| `AUD-05`（审计意图承载） | 最小审计意图登记、结构化诊断 | 不保存敏感全文日志、不新建全局事件账本 | 审计责任域 | 审计意图承载签认单 |
| `H-01`–`H-04`（交接会签） | 设计 D11 协议冲突、候选开关 | 未会签不启用交接分支 | 任务中心与计量责任域 | 4 份交接会签记录 |
| `BG-M01`–`BG-M07` | 联调入口与证据台账 | 未测试不勾选、不以静态校验代测 | 放行与测试责任域 | 真实调用／预占／结算回执证据 |
| `P0-BG` 11 项交接 | `EnableHandoffCandidates` 分支 | 候选缺省 `false`，开启时只返回本域可证事实或 `503003` | 网关／任务责任域 | 私有线规交接确认 |
| `REL-05` | 设计阶段边界、证据台账 | 财务证据门禁仍阻塞、不因代码交付解除 | 财务与放行责任域 | 财务证据与放行记录 |
| M-06 调额恢复 | `EnableQuotaRecovery` 分支 | 自动办理与增强错误映射不启用 | 审批与计量责任域 | 恢复授权与错误映射签验 |
| M-07 增强报表 | `EnableEnhancedReporting` 分支 | 不输出 `PARTIAL`、不启用独立诊断下钻 | 计量与目录责任域 | 增强状态与目录数据源签验 |
| H-03 `admission-finalizations` | `EnableAdmissionFinalization` 分支 | 路径默认不注册 | 网关与计量责任域 | 私有报文会签 |
| 16 项授权矩阵 | `internal/transport/router.go` 静态登记、`cmd/metering` 配置白名单 | `default: DENY`，静态标签不作已签发权限 | 身份与计量责任域 | 逐动作受众／动作签发记录 |
| `GET /usage/employees` 待冻结 | `openapi.domain-projection-review.yaml`、用量投影 | 目录数据源缺失时 `503003`、不扩大范围 | 目录与计量责任域 | 128/129/256/257 实测与目录授权 |

## 门禁阶段边界

`MDB-G1`（结构冻结、`Q1` 归属、8 表与注释契约签认、`MDB-Q4` 同条件复测）、`MDB-G2`（M-06／M-07、H-03、16 项矩阵联合签验、11 项交接与证据读取入口、候选启用评审）、`MDB-G3`（真实联验与上线放行，含 `BG-M01`–`BG-M07`、`P0-BG`／`REL-05`）仍为 `GATE_PENDING`；本文件及离线静态清点不解除任何门禁。

## 合并请求证据台账（任务 8.4／8.5，只读，2026-12-30）

变更 ID `dashu-metering-dev`，schema `spec-driven`；`openspec status --change dashu-metering-dev` 输出 `Progress: 4/4 artifacts complete`（proposal／specs／design／tasks）；`openspec validate dashu-metering-dev --strict` 输出 `Change 'dashu-metering-dev' is valid`。6 个能力增量规格位于 `openspec/changes/dashu-metering-dev/specs/`：`metering-admission-api`、`metering-host-assembly`、`metering-persistence-alignment`、`metering-quota-api`、`metering-task-preflight-api`、`metering-usage-reporting`；6 份评审 OpenAPI 位于 `dashu-metering/openapi*.yaml`。18 项私有操作目录、D11 六类冲突登记及门禁移交状态见上文各节，本台账不修改其结论。

证据等级：**A＝静态门禁／本机单元与表驱动用例**（不证明真实网关或权威环境）；**B＝隔离 PostgreSQL 合成数据**（`/tmp/mtrpg:55432`，两库独立 DSN，只加载同一份 `database/*/schema.sql`）；**C＝真实联验／权威环境放行证据**，当前**缺失**，见 `8.7` 阻塞登记。A／B 均不使 `GATE_PENDING` 条目提级，也不勾选 `BG-*`/`REL-*` Case。

| 检查（可复验命令，均在 `dashu-metering/` 执行） | 输出 | 等级 |
|---|---|---|
| `gofmt -l cmd/metering internal` | 空 | A |
| `go build ./...` / `go vet ./...` | 通过 | A |
| `go test ./... -count=1` | 10 个包（9 个 `ok`、1 个 `[no test files]`） | A |
| `go test -race ./... -count=1` | 10 个包（9 个 `ok`、1 个 `[no test files]`） | A |
| `python3 scripts/check_go_quality.py` | `files: 111`、`lines: 18692`、`comments: 753`、`chinese_comments: 752`、`functions: 796`、`max_function_lines: 73`、`chinese_comment_ratio: 0.999`、`violations: 0`；`cross_db_violations: 0`、`shared_write_violations: 0`、`transaction_network_refs: 0`、`preflight_prerequisite_refs: 0`、`coded_error_constructors: 84`、`uncoded_error_returns: 0`、`isolation_violations: 0` | A |
| `python3 scripts/check_admission_contracts.py` | `contracts: 6`、`schemas_checked: 23`、`routes: 18`、`admission_operations: 7`、`registered_codes: 23`、`states_checked: 3`、`quota_operations: 5`、`receipt_pairs: 5`、`not_applied_reasons: 3`、`violations: 0` | A |
| `python3 scripts/check_schema_baseline.py` | `tables=8`、`columns=119`、`notes=119`、`constraints=57`、`indexes=8`、`foreign_keys=5`、`functions=2`、`triggers=2`、`violations: 0`，DDL 正文 0 改写 | A |
| 三 DSN 隔离入口（`METERING_TEST_POSTGRES_DSN`／`TARIFF_TEST_OWNER_DSN`／`TARIFF_TEST_READER_DSN`）`go test ./cmd/metering ./internal/infrastructure/... ./internal/transport -count=1`（另测 `-p 1` 与 `-count=3`） | 6 个目标包全部 `ok`；费率窗口、围栏冲突、append-only 触发器与最小角色反例实际执行 | B |
| `openspec validate dashu-metering-dev --strict` / `openspec status --change dashu-metering-dev` | `Change ... is valid` / `4/4 artifacts complete` | A |

表驱动覆盖（`cmd/metering` 与新分层，含 `internal/integration`）：159 个 `func Test`、109 处 `t.Run`；主路径／失败／边界／权限／幂等／并发／撤权七类在 `cmd/metering`、`internal/application`、`internal/transport` 的测试文件中均有命中，其中并发用例覆盖同键并发与 `-race` 复跑。以上仅为本机合成证据，不替代 `04 §3.1` 要求的自动化联调入口。

未完成或受阻的适用 Case 保持未勾选：`8.7`（原 `8.3` 已拆分为三步；第 1 步入口开发与单元测试、第 2 步隔离环境 B 级复验完成并勾选，但缺外部授权／真实网关证据／权威环境，适用 Case 未通过、无法形成 C 级证据，详见下节）。`1.2`／`3.2` 的归位与静态口径、`1.3`／`3.3` 的验收文字裁决已于同日复核后勾选，见下节；`GATE_PENDING` 台账及 `MDB-G1`–`G3` 阶段边界保持不变。

## 遗留包归位与剩余阻塞登记（只读，2026-12-30）

`cmd/metering-task-read` 独立进程已物理删除（目录不存在）；`.legacy` 归档目录原为空。D3 所列的 `internal/metering`、`internal/task-tariff`、`internal/usage-access` 三个遗留包已按域归位：其能力在新分层实现且无任何外部 `import`，现将 39 个原文件整体归档到 `.legacy/metering/`、`.legacy/task-tariff/`、`.legacy/usage-access/`，保留为历史迁移证据，不再参与编译、生产装配或门禁统计。`go list ./...` 现为 9 个包（`cmd/metering` 与新分层）。

安全删除代理阻止物理删除：`rm -r internal/metering` 与 `rm --file internal/metering/store.go` 均返回 `Error: --file parameter is required`；未改用其他工具、脚本或仓外路径绕过该限制，也未改写或清空遗留文件来规避静态检索。归档是移动，不是删除。

归档后的可复验静态口径（编译范围 `cmd/metering` + `internal`）：`scope_kind`／`hard_limit`／`delta_reserved`／`meter.balances` 命中 `0`、`http.Error(` 命中 `0`、`MemoryStore`／旧 `Fault` 命中 `0`；`governance-metering`／`quota-changes` 仅剩 `internal/transport/admission_test.go` 的 3 处拒绝反例（`4.1` 明确要求旧 Governance 报文被 `401001`/`403001`/`404001`/`400001` 拒绝），生产装配命中 `0`。`.legacy` 归档内仍有 28 处旧列命中，属历史证据，不进入 `check_go_quality.py` 的 `SCOPES`、`check_admission_contracts.py` 的常量目录或 `go vet ./...`。

复核命令与输出：`go mod verify` → `all modules verified`；`gofmt -l cmd/metering internal` 空；`go build ./...`、`go vet ./...`、`go test ./... -count=1`、`go test -race ./... -count=1` 全通过；三个静态脚本 `violations: 0`（质量脚本统计仍为 `files: 106`、`lines: 17871`、`functions: 760`，因 SCOPES 不含 `.legacy`）。此前因遗留 `../../schema/metering_service.sql` 缺失而失败的全仓三 DSN 命令现已通过：`METERING_TEST_POSTGRES_DSN=... TARIFF_TEST_OWNER_DSN=... TARIFF_TEST_READER_DSN=... go test ./... -count=1 -p 1` → 9 个包全 `ok`。`database/meter/schema.sql` 无 `CREATE TABLE meter.balances`，仅第 5 行注释说明余额由账本汇总、不建第二张可写账表；该 DDL 正文 0 改写。

据此 `1.2`（分层、单一组合根、独立进程删除、能力归位、`domain`/`transport` 分层断言）与 `3.2`（D7 目标列改写、旧列口径从编译范围清零、隔离库双 HOLD／重复事件键／append-only／定点值／跨租户反例）勾选。用户裁决 2026-12-30：`1.3` 验收文字由「全仓静态检索命中为 0」修订为「生产装配／编译范围命中为 0，`.legacy` 归档历史证据、旧契约拒绝守卫与 `4.1` 反例断言除外」；`3.3` 验收文字由 `55000` 修订为实测 `P0001`，DDL 保持 0 次正文改写，两项复跑门禁后勾选。`8.7` 的 C 级真实联验证据仍缺失，保持阻塞，不以静态校验、隔离测试或验收文字修订提级；`GATE_PENDING` 台账不因本裁决解除。

## 8.3 隔离联调入口开发与单元测试（只读登记，2026-12-30）

按 `04 §3.1` 与任务 `8.3` 完成**入口开发**与**单元测试**；本节只登记 A／B 级证据，不代表真实联验或放行。

**入口**：`scripts/run_isolated_integration.sh` → `go test -tags=integration ./internal/integration -run TestIsolatedIntegrationEntry -count=1 -v`，入口测试在 `internal/integration/entry_integration_test.go`（`//go:build integration`，不进入默认 `go test ./...`）。编排器 `internal/integration/runner.go` 定义 `RegistryPort`／`FlowPort`／`CandidatePort` 三个正式入口窄端口、`Plan`／`Report`／`Step`／`Dependency`／`Assertion` 证据结构、四档证据等级（`SIMULATED`／`COMPONENT`／`ISOLATED_E2E`／`FORMAL_ACCEPTANCE`）与固定链路 `register→preconditions→admit→read→settle→release→revoke→retest→candidates→cleanup`；`internal/integration/entry.go` 只按环境变量是否设置判定依赖就绪，`Source` 只记变量名、不记凭据取值。`Runner.Run` 先验 `ScopeID`（可重入）与依赖／端口，缺项即 `BLOCKED` 且 0 次注册与业务调用；齐备时按序调用端口、贯穿同一 `InvocationID`、记录请求号与断言、失败即停并尝试收尾；候选步骤默认 `SKIPPED`，显式开启后只放行本域可证事实或显式依赖错误。

**不跨域直写业务表**：`scripts/check_go_quality.py` 的 `SCOPES` 纳入 `internal/integration`，`LAYER_RULES` 禁止 `database/sql`、`INSERT/UPDATE/DELETE ... meter`、`task_tariff.`；复跑 `violations: 0`。编排器不含任何 SQL，测试数据与前置流程只能由所属服务的正式管理接口／业务用例端口提供。

**单元测试**：`internal/integration/runner_test.go`、`entry_test.go` 共 9 个 `func Test`、15 个 `t.Run` 子用例，`-v` 实际执行；覆盖依赖／端口缺失精确阻塞（含非法 `ScopeID`、缺断言）、齐备时贯穿同一对象并记录请求号／调用号／断言、候选仅显式开启、入口失败／断言不符／对象被换时不伪造成功且仍尝试收尾、同一 `ScopeID` 可重入不重复创建、环境变量只判就绪且报告不泄露凭据与正文、结构化证据字段。命令 `go test ./internal/integration -count=1`；`go test -race ./... -count=1` 亦通过。

**精确阻塞登记**（入口实际输出）：未设三 DSN 时 `status=BLOCKED`、`evidence_level=COMPONENT`、`steps=[]`、`cleanup=SKIPPED`、`success=false`，`blocked` 列出 7 项外部条件（隔离两库、服务就绪、权威管理接口、真实网关证据、获批测试额度、外部授权、权威环境）与 3 项未装配权威端口，每项含承接位置 `source` 与所需条件 `condition`；设三 DSN 后 `completed=["isolated_postgres"]`、其余 9 项仍精确阻塞，不因隔离库可用而报告成功。对应 `04 §3.1`「记录精确阻塞、已完成步骤及所需条件，并继续推进不受阻塞工作」。

`8.3` 已按拆分后的第 1 步（开发与单元测试）勾选，`8.6` 按第 2 步（隔离环境 B 级复验）勾选，证据等级封顶 `ISOLATED_E2E`、不冒充 C 级；`8.7` 仍不勾选：任务要求的自动注册隔离租户／两员工／可见范围资料／角色／项目／授权／获批额度、自动补齐前置流程及「沿用同一真实对象」的适用 Case，必须由相应权威主体按真实流程经正式入口办理；当前工作区不具备这些服务与真实网关证据，编排器只提供端口与可执行链路，未以夹具、Mock 或跨域直写业务表冒充。`BG-M01`–`BG-M07`、`REL-05`、`MDB-G3` 及全部 `GATE_PENDING` 条目状态不变，不因入口开发、静态校验或单元测试提级。

## 8.6 隔离环境 B 级复验（只读登记，2026-12-30）

**新增装配**：`internal/integration/component.go` 的 `ComponentPorts` 以 HTTP 三字段信封把本域组件正式入口适配为 `RegistryPort`／`FlowPort`／`CandidatePort`，只读取调用号、断言、`X-Request-ID` 与六位码，入口不可用或回执不可解析时按 `503003` 加安全描述失败关闭；`ComponentPlanFromEnv` 只登记三 DSN 与组件入口两项依赖，`FormalConditions` 把 6 项 C 级条件一律标为未就绪。`runner.go` 增加 `EvidenceCap`（未知上限按最低等级失败关闭）与 `Report.pending_conditions`，`Runner.Pending` 只用于登记未具备条件，不改变依赖缺口判定；`component_integration_test.go` 提供组件夹具，断言由组件自身状态计算。`entry_integration_test.go` 仅在 `INTEGRATION_COMPONENT_MODE=true` 时切入组件模式，缺省仍是原精确阻塞入口；脚本 `scripts/run_isolated_integration.sh` 未改。

**实际运行**（同一脚本、隔离两库 `/tmp/mtrpg:55432`、三 DSN 与组件端口注入）：带三 DSN 的组件模式输出 `status=COMPLETED`、`evidence_level=ISOLATED_E2E`、`cleanup=PASSED`、`success=true`，10 步固定链路逐步带请求号／同一 `invocation_id`／断言，撤权复测与收尾各一次；`INTEGRATION_CANDIDATES_ENABLED=true` 时候选步骤由 `SKIPPED` 变 `PASSED`，缺省为 0 次调用。未设三 DSN 的组件模式输出 `status=BLOCKED`、`evidence_level=COMPONENT`、`success=false` 并精确列出 `isolated_postgres`；组件步骤注入失败时 `status=FAILED`、`code=503003`，业务链路停在失败步、不再复测且仍尝试收尾。报告 `pending_conditions` 恒列 6 项 C 级条件，不出现 `FORMAL_ACCEPTANCE`，不泄露 DSN／凭据取值；`check_go_quality.py` 的 `internal/integration` 分层规则 0 违规，组件端口不直写业务表。

**用例与门禁**：`internal/integration` 现为 15 个顶层 `--- PASS`、20 个子用例 PASS、0 `SKIP`（新增 6 个组件用例）；`gofmt -l`、`go build ./...`、`go vet ./...`、`go mod verify`、`go test ./... -count=1 -p 1`、`go test -race ./... -count=1 -p 1`、`go test -race -tags=integration ./internal/integration -count=1` 全通过；`check_go_quality.py` 统计 `files: 114`、`lines: 19307`、`functions: 826`、`chinese_comment_ratio: 0.997`、`violations: 0`，另两个静态脚本 `violations: 0`；带三 DSN 全量 `go test ./... -count=1 -p 1` 10 个包全 `ok`。以上仅 B 级隔离证据，不使 `GATE_PENDING` 提级、不勾选 `BG-*`/`REL-*` Case，`8.7` 的 C 级真实联调仍受阻。
