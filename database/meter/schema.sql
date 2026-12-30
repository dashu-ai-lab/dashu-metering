-- 大树计量库空库基线（评审稿，非冻结）：逻辑库 metering / 库名与 Schema meter。
-- 文件名统一为 schema.sql；代码目录按库名 meter/ 隔离，即 ./database/{库名}/schema.sql（相对模块代码根），为 2026-12-29 最终裁决的唯一现行口径、不再变更。
-- 依据：大树总体技术方案 V3.5 §2/§9/§11/§11.1、大树计量服务技术方案-正式版-V1.0 §1/§2/§3/§4.1–4.8/§5/§7、大树计量服务 API 接口详细设计-正式版-V1.0 §1/§3.1–3.7/§4/§5、数据库设计规范 V1.1 §1–§7，以及 openspec/changes/dashu-metering-db/design.md 的 4 组 8 张首版目标表裁决（本库 7 张）。
-- `dashu-ai-services` 仓与统一 database/ 根已不存在；统一根 <库名>.sql 正式入口、13 份基线名与 check_layout.py 的 SCHEMAS/SERVICES/expected/extra 登记／跨仓改造清单一并废弃，只作历史对照。
-- 本文件只含首版计量库 7 张表（accounts、ledger、invocations、invocation_scope、invocation_admissions、invocation_resolution、reservation_commands）；meter.balances 只作由账本汇总的余额视图、不建第二张可写账表；候选 quota_fulfillment、usage_projection 默认关闭，不进入基线。
-- 所有环境共用同一套结构口径，不按环境复制、派生或改写 DDL，不设 candidate/、_review/、评审索引或第二份基线 SQL；环境差异只在连接、账号、凭据与授权配置。
-- 两库各自独立数据库、所有者、连接、最小权限运行角色与本地事务；本文件内全部对象限于 meter 单库 Schema，无跨库外键、JOIN、共享写账号或分布式事务，域外只存稳定引用。
-- 每个字段正上方紧贴一行中文 -- 注释「含义和用途；取值：范围、单位、是否可空等」；COMMENT ON TABLE 保留但不替代行上注释；不以 COMMENT ON COLUMN 替代。
-- 每个逻辑库独立执行；角色授权由责任域按需配置。仅用于全新空库，不执行历史迁移、不回填、不启用候选。MDB-Q1–MDB-Q5 与 MDB-G1–MDB-G3 仍为 GATE_PENDING，本文件不代表责任域联签、结构冻结或生产放行。

SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

CREATE SCHEMA meter;

SET default_tablespace = '';
SET default_table_access_method = heap;

-- A · 硬额度账户与账本 -------------------------------------------------------

CREATE TABLE meter.accounts (
    -- 可信部署环境引用，用于环境隔离与作用域组合键；取值：最多 256 字符，必填，由受信服务上下文给出，不接受请求体自报。
    environment_ref varchar(256) NOT NULL,
    -- 可信租户标识，与环境构成隔离作用域；取值：最多 160 字符，必填，由受信服务上下文给出，不接受请求体自报。
    tenant_id varchar(160) NOT NULL,
    -- 硬额度账户稳定标识，账户命中与配置修订的唯一锚点；取值：原生 uuid，必填，不因周期切换或配置修订重用。
    account_id uuid NOT NULL,
    -- 可信主体种类，决定账户适用范围归因；取值：personal／organization／project／tenant／root_task／system 之一，必填，种类合法性由账户命中契约校验，不存身份镜像。
    subject_kind text NOT NULL,
    -- 可信主体稳定引用，用于跨域归因；取值：最多 256 字符，必填，身份权威由 Identity 域在线校验，不以空串代替未知。
    subject_ref varchar(256) NOT NULL,
    -- 根任务或根预算依据稳定引用，用于适用范围归因；取值：最多 256 字符，可空，任务状态仍归任务中心，不用子任务／领取／尝试标识代替根任务。
    root_ref varchar(256),
    -- 账户计量单位，与币种共同约束定点计价；取值：amount／token／count 等非空文本，必填，单位之间不可换算或跨单位求和，由计价契约校验。
    unit text NOT NULL,
    -- 计价币种，金额类账户必填；取值：ISO 4217 代码（最多 16 字符），金额类必填、token／count 类可空，币种缺失时由计价契约拒绝准入，不以空串代替未知。
    currency_code varchar(16),
    -- 账期起始边界，UTC 左闭右开区间的下界；取值：timestamptz，必填，接口统一 UTC，跨期结算仍归原账户与原周期。
    period_starts_at timestamptz NOT NULL,
    -- 账期结束边界，UTC 左闭右开区间的上界（不含）；取值：timestamptz，必填且严格大于起始边界，周期切换后新调用归新周期。
    period_ends_at timestamptz NOT NULL,
    -- 绝对限额，硬额度上界；取值：numeric(38,12) 定点数，单位与币种由 unit／currency_code 绑定，不小于 0，必填；100 与 100.00 等价，降低限额不得低于已结算加持有额，由调额办理契约校验。
    absolute_limit numeric(38, 12) NOT NULL,
    -- 配置修订号，用于账户命中与事务一致性绑定；取值：正整数，默认 1，必填，每次有效配置变更递增，不以软删除重用旧修订。
    config_revision bigint DEFAULT 1 NOT NULL,
    -- 账户是否启用，用于命中判定；取值：true 或 false，默认 true，必填，缺失、冲突或归因不完整时失败关闭、不把缺失当无限额。
    enabled boolean DEFAULT true NOT NULL,
    -- 记录创建时点，接口统一 UTC；取值：timestamptz，默认当前时点，必填。
    created_at timestamptz DEFAULT now() NOT NULL,
    -- 有效变更更新时点，列的默认值不负责更新；取值：timestamptz，默认当前时点，必填，由写入方随有效变更更新。
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT pk_accounts PRIMARY KEY (environment_ref, tenant_id, account_id),
    CONSTRAINT uk_accounts_business UNIQUE NULLS NOT DISTINCT (environment_ref, tenant_id, subject_kind, subject_ref, unit, currency_code, period_starts_at, config_revision),
    CONSTRAINT ck_accounts_period CHECK (period_starts_at < period_ends_at),
    CONSTRAINT ck_accounts_limit CHECK (absolute_limit >= 0),
    CONSTRAINT ck_accounts_revision CHECK (config_revision >= 1),
    CONSTRAINT ck_accounts_unit CHECK (unit <> ''),
    CONSTRAINT ck_accounts_scope CHECK (environment_ref <> '' AND tenant_id <> '')
);

COMMENT ON TABLE meter.accounts IS '计量域拥有的硬额度账户与 UTC 左闭右开周期；账户命中／配置修订／可用额核对／首次预占同事务，同范围重叠周期无明确同时约束策略时由账户配置契约拒绝，不复制根预算到每次尝试';

CREATE INDEX idx_accounts_scope_subject
    ON meter.accounts (environment_ref, tenant_id, subject_kind, subject_ref, period_starts_at, period_ends_at);

-- 物理调用按外键依赖先于账本建立；业务语义仍归 B · 物理调用与适用范围，此处仅调整建表顺序，不改变表清单与分组裁决。
CREATE TABLE meter.invocations (
    -- 可信部署环境引用，用于环境隔离与作用域组合键；取值：最多 256 字符，必填，由受信服务上下文给出，不接受请求体自报。
    environment_ref varchar(256) NOT NULL,
    -- 可信租户标识，与环境构成隔离作用域；取值：最多 160 字符，必填，跨租户引用由作用域组合唯一键与组合外键拒绝。
    tenant_id varchar(160) NOT NULL,
    -- 一次受管物理调用的稳定标识，约束预占、出站、账本与回执一一对应；取值：原生 uuid，必填，同调用换 dispatch_id／错派发／摘要冲突由准入契约以 409001 拒绝，不登记别名。
    invocation_id uuid NOT NULL,
    -- 该调用唯一权威预占标识；取值：原生 uuid，必填且作用域内唯一，重放只返回原值、不产生第二份预占。
    reservation_id uuid NOT NULL,
    -- 原派发绑定稳定引用，只绑定一次；取值：最多 256 字符，可空，准入记录不证明已出站，重放不补发许可。
    dispatch_id varchar(256),
    -- 可信员工稳定引用；取值：最多 256 字符，必填，身份权威由 Identity 域在线校验，不存身份镜像。
    employee_ref varchar(256) NOT NULL,
    -- 可信组织稳定引用；取值：最多 256 字符，必填，组织快照由组织权威在线校验。
    organization_ref varchar(256) NOT NULL,
    -- 可信项目稳定引用；取值：最多 256 字符，必填，项目状态仍归任务中心。
    project_ref varchar(256) NOT NULL,
    -- 锁定模型稳定引用，用于计价归因；取值：最多 256 字符，必填，与锁价快照中的锁版模型一致。
    model_ref varchar(256) NOT NULL,
    -- 供应商稳定引用，用于计价归因；取值：最多 256 字符，必填，不存供应商原始报文。
    provider_ref varchar(256) NOT NULL,
    -- 资源版本稳定引用，用于计价归因；取值：最多 256 字符，必填，不以当前版本改写历史事实。
    resource_version_ref varchar(256) NOT NULL,
    -- 规范化请求摘要，绑定 Path、调用 ID 与全部规范化 Body 并排除凭据与诊断头；取值：sha256: 加 64 位小写十六进制，必填，同键异参由命令契约以 409002 拒绝。
    request_digest text NOT NULL,
    -- 准入时锁定的费率版本；取值：最多 128 字符，必填，结算沿原版本计价、不读当前费率库。
    locked_tariff_version varchar(128) NOT NULL,
    -- 不可变锁价快照，准入在 meter 事务内保存且可独立回读；取值：jsonb，必填，只含定点计价要素（分项费率、单位、币种、最小计费单位、精度、舍入方式与舍入时点），不存凭据或供应商原始报文，费率库变更不触发计量库写事务。
    price_snapshot jsonb NOT NULL,
    -- 预占状态轴；取值：RESERVED／RECONCILING／SETTLED／RELEASED 之一，必填；RESERVED 经 RECONCILING 收敛至 SETTLED 或 RELEASED，RECONCILING 不视作零用量，状态迁移由结算与结果核对契约校验，终态不可覆写。
    reservation_state text NOT NULL,
    -- 发送状态轴；取值：NOT_ADMITTED／ADMITTED／FENCED 之一，必填；FENCED 只随 RELEASED 返回，不新增中间态，状态迁移由原子准入契约校验。
    admission_state text NOT NULL,
    -- 首次发送许可截止时点；取值：timestamptz，可空，许可到期／撤权／换代／重放均不产生新发送权，由准入契约校验。
    grant_expires_at timestamptz,
    -- 持久下次查证时点，用于到点扫描 RESERVED／RECONCILING；取值：timestamptz，可空，不以超时或查无当作可释放证据。
    next_check_at timestamptz,
    -- 原业务回执稳定引用，稳定回执与规范化摘要同事务写入；取值：最多 512 字符，可空，SETTLED 须非空由结算契约校验，不存回执正文。
    receipt_ref varchar(512),
    -- 业务实际发生时点，接口统一 UTC；取值：timestamptz，默认当前时点，必填。
    occurred_at timestamptz DEFAULT now() NOT NULL,
    -- 事实登记时点，接口统一 UTC；取值：timestamptz，默认当前时点，必填。
    recorded_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT pk_invocations PRIMARY KEY (environment_ref, tenant_id, invocation_id),
    CONSTRAINT uk_invocations_reservation UNIQUE (environment_ref, tenant_id, reservation_id),
    CONSTRAINT uk_invocations_dispatch UNIQUE (environment_ref, tenant_id, dispatch_id),
    CONSTRAINT ck_invocations_digest CHECK (request_digest ~ '^sha256:[0-9a-f]{64}$'),
    CONSTRAINT ck_invocations_reservation_state CHECK (reservation_state IN ('RESERVED', 'RECONCILING', 'SETTLED', 'RELEASED')),
    CONSTRAINT ck_invocations_admission_state CHECK (admission_state IN ('NOT_ADMITTED', 'ADMITTED', 'FENCED')),
    CONSTRAINT ck_invocations_tariff CHECK (locked_tariff_version <> ''),
    CONSTRAINT ck_invocations_scope CHECK (environment_ref <> '' AND tenant_id <> '')
);

COMMENT ON TABLE meter.invocations IS '计量域拥有的一次受管物理调用；同事务全账户 HOLD 与唯一首次发送权原子提交，未知保留全额占额，锁价快照不可变且历史结算不读当前费率';

CREATE INDEX idx_invocations_state_check
    ON meter.invocations (environment_ref, tenant_id, reservation_state, next_check_at);

CREATE TABLE meter.ledger (
    -- 可信部署环境引用，用于环境隔离与作用域组合键；取值：最多 256 字符，必填，由受信服务上下文给出，不接受请求体自报。
    environment_ref varchar(256) NOT NULL,
    -- 可信租户标识，与环境构成隔离作用域；取值：最多 160 字符，必填，由受信服务上下文给出，不接受请求体自报。
    tenant_id varchar(160) NOT NULL,
    -- 账项稳定标识，append-only 账本行的唯一锚点；取值：原生 uuid，必填，纠正只追加冲正账项、不原地改账本。
    ledger_entry_id uuid NOT NULL,
    -- 归属账户稳定标识，与作用域构成组合外键；取值：原生 uuid，必填，跨期回原账户，不跨期转扣新账户。
    account_id uuid NOT NULL,
    -- 原物理调用稳定标识，与作用域构成归因组合外键；取值：原生 uuid，必填，一次物理调用只对应一套账本事实。
    invocation_id uuid NOT NULL,
    -- 账项类型，决定差额语义；取值：HOLD（预占）／SETTLEMENT（结算）／RELEASE（释放）／REVERSAL（冲正）之一，必填，状态迁移与终态互斥由账本与结果核对契约校验。
    entry_kind text NOT NULL,
    -- 账本事件键，与账户共同保证 append-only 去重；取值：最多 256 字符，必填，重复证据不双计，同调用每账户只一笔 HOLD、一次结算或一次释放。
    event_key varchar(256) NOT NULL,
    -- 定点差额，按 entry_kind 解释为占额／实耗／释放／冲正差额；取值：numeric(38,12) 定点数，单位与币种由 unit／currency_code 绑定，必填，不以空串、零值、未知填零或当前价格代替未知与历史事实。
    delta numeric(38, 12) NOT NULL,
    -- 差额计量单位，与账户单位一致；取值：amount／token／count 等非空文本，必填，单位之间不可换算或跨单位求和。
    unit text NOT NULL,
    -- 差额计价币种；取值：ISO 4217 代码（最多 16 字符），金额类必填、token／count 类可空，定点计算并绑定币种，币种缺失拒绝准入。
    currency_code varchar(16),
    -- 原锁定费率版本稳定引用，用于历史按原费率计价；取值：最多 128 字符，可空，历史结算不访问当前费率库。
    locked_tariff_version varchar(128),
    -- 不可变锁价快照稳定引用，用于回读计价要素；取值：最多 512 字符，可空，锁价快照在 meter 事务内保存、不可变，不以新费率重算历史。
    price_snapshot_ref varchar(512),
    -- 可信结果证据稳定引用，用于验真与审计回溯；取值：最多 512 字符，可空，不存证据正文或供应商原始报文。
    evidence_ref varchar(512),
    -- 业务实际发生时点，接口统一 UTC；取值：timestamptz，默认当前时点，必填，跨期按实际发生归属原周期。
    occurred_at timestamptz DEFAULT now() NOT NULL,
    -- 事实登记时点，接口统一 UTC；取值：timestamptz，默认当前时点，必填。
    recorded_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT pk_ledger PRIMARY KEY (environment_ref, tenant_id, ledger_entry_id),
    CONSTRAINT uk_ledger_event UNIQUE (environment_ref, tenant_id, account_id, event_key),
    CONSTRAINT fk_ledger_account FOREIGN KEY (environment_ref, tenant_id, account_id)
        REFERENCES meter.accounts (environment_ref, tenant_id, account_id),
    CONSTRAINT fk_ledger_invocation FOREIGN KEY (environment_ref, tenant_id, invocation_id)
        REFERENCES meter.invocations (environment_ref, tenant_id, invocation_id),
    CONSTRAINT ck_ledger_kind CHECK (entry_kind IN ('HOLD', 'SETTLEMENT', 'RELEASE', 'REVERSAL')),
    CONSTRAINT ck_ledger_event_key CHECK (event_key <> ''),
    CONSTRAINT ck_ledger_unit CHECK (unit <> '')
);

COMMENT ON TABLE meter.ledger IS '计量域拥有的 append-only 账本；与调用状态、原占额冲减、终态、回执和最小审计意图同事务，超上界真实费用如实入账并阻断受影响新准入';

-- 同调用每账户只一笔 HOLD、一次结算或一次释放；冲正可追加多行且仍受账户＋事件键唯一约束。
CREATE UNIQUE INDEX uk_ledger_terminal_per_invocation
    ON meter.ledger (environment_ref, tenant_id, invocation_id, account_id, entry_kind)
    WHERE entry_kind IN ('HOLD', 'SETTLEMENT', 'RELEASE');

CREATE INDEX idx_ledger_invocation
    ON meter.ledger (environment_ref, tenant_id, invocation_id, occurred_at);

-- append-only：禁止原地改账本行或删除历史账项，纠正只追加冲正账项、不覆写历史。
-- 触发器只挡 UPDATE 与 DELETE，不替代最小权限运行角色与写账权隔离；启用／停用触发器与复制角色由 MDB-G1 门禁裁决。
CREATE FUNCTION meter.deny_ledger_mutation() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'meter.ledger 为 append-only 账本，不允许原地改账本或删除历史账项，纠正以追加冲正账项表达';
END;
$$;

CREATE TRIGGER trg_ledger_no_mutation
    BEFORE UPDATE OR DELETE ON meter.ledger
    FOR EACH ROW EXECUTE FUNCTION meter.deny_ledger_mutation();

-- B · 物理调用与适用范围 -----------------------------------------------------

CREATE TABLE meter.invocation_scope (
    -- 可信部署环境引用，用于环境隔离与作用域组合键；取值：最多 256 字符，必填，由受信服务上下文给出，不接受请求体自报。
    environment_ref varchar(256) NOT NULL,
    -- 可信租户标识，与环境构成隔离作用域；取值：最多 160 字符，必填，不接受请求体自报。
    tenant_id varchar(160) NOT NULL,
    -- 原物理调用稳定标识，同调用适用范围唯一；取值：原生 uuid，必填，作用域组合外键指向 invocations。
    invocation_id uuid NOT NULL,
    -- 可信身份稳定引用，用于准入时重新计算账户集合；取值：最多 256 字符，必填，归因不可变、不存身份镜像。
    identity_ref varchar(256) NOT NULL,
    -- 可信执行绑定稳定引用；取值：最多 256 字符，必填，执行绑定由权威 API 在线校验。
    execution_binding_ref varchar(256) NOT NULL,
    -- 根任务稳定引用，用于适用范围归因；取值：最多 256 字符，必填，不用子任务／领取／尝试标识代替根任务。
    root_task_ref varchar(256) NOT NULL,
    -- 根预算依据稳定引用；取值：最多 256 字符，可空，不复制根预算副本到每次尝试。
    budget_basis_ref varchar(256),
    -- 适用策略稳定引用；取值：最多 256 字符，必填，策略权威由配额／权限域在线校验。
    applicable_policy_ref varchar(256) NOT NULL,
    -- 账户命中集合快照，准入时重新计算、不以预检结果代替；取值：jsonb（账户稳定标识数组），必填，不用于藏业务唯一键、授权字段或凭据，命中变更由准入契约拒绝。
    account_hits jsonb NOT NULL,
    -- 锁定模型版本稳定引用；取值：最多 256 字符，必填，与锁价快照一致。
    model_version_ref varchar(256) NOT NULL,
    -- 资源版本稳定引用；取值：最多 256 字符，必填，归因不可变。
    resource_version_ref varchar(256) NOT NULL,
    -- 规范化适用范围摘要；取值：sha256: 加 64 位小写十六进制，必填，绑定 Path、调用 ID 与全部规范化 Body 并排除凭据与诊断头。
    scope_digest text NOT NULL,
    -- 适用范围快照，准入事务内保存且不可变；取值：jsonb，必填，只含稳定引用与种类、组织快照，不存敏感全文或跨域业务日志。
    scope_snapshot jsonb NOT NULL,
    -- 上下文种类，用于适用范围解释；取值：非空文本，必填，种类合法性由准入契约校验。
    context_kind text NOT NULL,
    -- 组织快照稳定引用；取值：最多 512 字符，可空，组织事实仍归组织权威。
    organization_snapshot_ref varchar(512),
    CONSTRAINT pk_invocation_scope PRIMARY KEY (environment_ref, tenant_id, invocation_id),
    CONSTRAINT fk_invocation_scope_invocation FOREIGN KEY (environment_ref, tenant_id, invocation_id)
        REFERENCES meter.invocations (environment_ref, tenant_id, invocation_id),
    CONSTRAINT ck_invocation_scope_digest CHECK (scope_digest ~ '^sha256:[0-9a-f]{64}$'),
    CONSTRAINT ck_invocation_scope_context CHECK (context_kind <> '')
);

COMMENT ON TABLE meter.invocation_scope IS '计量域拥有的一次物理调用适用范围快照；归因不可变，准入时重新计算账户集合，域外只存稳定引用并由权威 API 在线校验';

-- C · 准入、结果核对与冲突证据 -----------------------------------------------

CREATE TABLE meter.invocation_admissions (
    -- 可信部署环境引用，用于环境隔离与作用域组合键；取值：最多 256 字符，必填，由受信服务上下文给出，不接受请求体自报。
    environment_ref varchar(256) NOT NULL,
    -- 可信租户标识，与环境构成隔离作用域；取值：最多 160 字符，必填，不接受请求体自报。
    tenant_id varchar(160) NOT NULL,
    -- 原物理调用稳定标识，同调用唯一首次许可；取值：原生 uuid，必填，作用域组合外键指向 invocations。
    invocation_id uuid NOT NULL,
    -- 原派发绑定稳定引用，与唯一首次发送权绑定；取值：最多 256 字符，必填且作用域内唯一，重放不产生新发送权。
    dispatch_id varchar(256) NOT NULL,
    -- 规范化请求摘要，绑定 Path、调用 ID 与全部规范化 Body 并排除凭据与诊断头；取值：sha256: 加 64 位小写十六进制，必填，摘要冲突由准入契约以 409001 拒绝。
    request_digest text NOT NULL,
    -- 首次发送许可截止时点；取值：timestamptz，必填，许可到期／撤权／换代／重放均不产生新发送权。
    grant_expires_at timestamptz NOT NULL,
    -- 执行围栏稳定引用；取值：最多 512 字符，可空，围栏权威由网关适配责任域在线校验。
    execution_fence_ref varchar(512),
    -- 准入决定，永久禁入与原子准入共享计量本域同一持久裁决点；取值：非空文本，必填，禁入先提交时不创建预占、不动账，由准入契约校验。
    admission_decision text NOT NULL,
    -- 准入受理时点，接口统一 UTC；取值：timestamptz，默认当前时点，必填，准入记录不证明已出站。
    admitted_at timestamptz DEFAULT now() NOT NULL,
    -- 原业务回执稳定引用，与额度 HOLD、锁价快照同事务写入；取值：最多 512 字符，可空，不存回执正文。
    original_receipt_ref varchar(512),
    -- 脱敏最小审计意图稳定引用；取值：最多 512 字符，可空，不存审计全文或凭据。
    audit_intent_ref varchar(512),
    CONSTRAINT pk_invocation_admissions PRIMARY KEY (environment_ref, tenant_id, invocation_id),
    CONSTRAINT uk_invocation_admissions_dispatch UNIQUE (environment_ref, tenant_id, dispatch_id),
    CONSTRAINT fk_invocation_admissions_invocation FOREIGN KEY (environment_ref, tenant_id, invocation_id)
        REFERENCES meter.invocations (environment_ref, tenant_id, invocation_id),
    CONSTRAINT ck_invocation_admissions_digest CHECK (request_digest ~ '^sha256:[0-9a-f]{64}$'),
    CONSTRAINT ck_invocation_admissions_decision CHECK (admission_decision <> '')
);

COMMENT ON TABLE meter.invocation_admissions IS '计量域拥有的唯一首次发送权与派发绑定；与额度 HOLD、锁价快照、原回执在计量本域同一事务提交，准入记录不证明已出站';

CREATE TABLE meter.invocation_resolution (
    -- 可信部署环境引用，用于环境隔离与作用域组合键；取值：最多 256 字符，必填，由受信服务上下文给出，不接受请求体自报。
    environment_ref varchar(256) NOT NULL,
    -- 可信租户标识，与环境构成隔离作用域；取值：最多 160 字符，必填，不接受请求体自报。
    tenant_id varchar(160) NOT NULL,
    -- 原物理调用稳定标识；取值：原生 uuid，必填，作用域组合外键指向 invocations，原调用＋证据引用唯一。
    invocation_id uuid NOT NULL,
    -- 结果证据类型与来源引用合一的稳定键；取值：最多 512 字符，必填，原调用＋该引用唯一，重复同一有效证据只返回原结果、不新增分录。
    evidence_ref varchar(512) NOT NULL,
    -- 结果证据种类；取值：非空文本，必填，种类与验真入口由结果核对契约校验，局部证据、通用回执、查无供应商记录不触发结算或释放。
    evidence_kind text NOT NULL,
    -- 最终用量分项，按锁定费率声明的单位与精度解释；取值：jsonb，可空，定点数值绑定币种，未证实分项不以零值填零。
    final_usage jsonb,
    -- 计费确定性，决定能否收敛终态；取值：CONFIRMED／PARTIAL／UNKNOWN 之一，必填，PARTIAL 与 UNKNOWN 只作展示状态、不驱动账本终态，由结果核对契约校验。
    billing_certainty text NOT NULL,
    -- 状态裁决与终态；取值：SETTLED／RELEASED／PENDING 之一，必填，结算与释放互斥、并发只允许一个终态，终态不可覆写，由结果核对契约校验，RELEASED 须 admission_state 为 FENCED。
    terminal_state text NOT NULL,
    -- 相反证据或迟到可信非零回执的稳定引用，用于持久隔离与升级；取值：最多 512 字符，可空，冻结受影响账户／路由新准入，不覆写原终态与账本。
    conflict_evidence_ref varchar(512),
    -- 查证／恢复决定稳定引用，在租户／环境内只消费一次；取值：最多 512 字符，可空，消费未知只查原消费、不重复消费。
    recovery_decision_ref varchar(512),
    -- 恢复决定消费时点；取值：timestamptz，可空，与恢复决定引用一并用于一次性消费判定。
    recovery_consumed_at timestamptz,
    -- 业务实际发生时点，接口统一 UTC；取值：timestamptz，默认当前时点，必填。
    occurred_at timestamptz DEFAULT now() NOT NULL,
    -- 事实登记时点，接口统一 UTC；取值：timestamptz，默认当前时点，必填。
    recorded_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT pk_invocation_resolution PRIMARY KEY (environment_ref, tenant_id, invocation_id, evidence_ref),
    CONSTRAINT fk_invocation_resolution_invocation FOREIGN KEY (environment_ref, tenant_id, invocation_id)
        REFERENCES meter.invocations (environment_ref, tenant_id, invocation_id),
    CONSTRAINT ck_invocation_resolution_certainty CHECK (billing_certainty IN ('CONFIRMED', 'PARTIAL', 'UNKNOWN')),
    CONSTRAINT ck_invocation_resolution_terminal CHECK (terminal_state IN ('SETTLED', 'RELEASED', 'PENDING')),
    CONSTRAINT ck_invocation_resolution_kind CHECK (evidence_kind <> ''),
    CONSTRAINT ck_invocation_resolution_evidence CHECK (evidence_ref <> '')
);

COMMENT ON TABLE meter.invocation_resolution IS '计量域拥有的最终用量、冲突证据与恢复决定；终态后重复同一有效证据只返回原结果，相反证据持久隔离并升级，不覆写原终态与账本';

CREATE UNIQUE INDEX uk_invocation_resolution_recovery
    ON meter.invocation_resolution (environment_ref, tenant_id, recovery_decision_ref)
    WHERE recovery_decision_ref IS NOT NULL;

CREATE INDEX idx_invocation_resolution_invocation
    ON meter.invocation_resolution (environment_ref, tenant_id, invocation_id, occurred_at);

-- D · 持久命令与稳定回执 -----------------------------------------------------

CREATE TABLE meter.reservation_commands (
    -- 可信部署环境引用，用于环境隔离与作用域组合键；取值：最多 256 字符，必填，由受信服务上下文给出，不接受请求体自报。
    environment_ref varchar(256) NOT NULL,
    -- 可信租户标识，与环境构成隔离作用域；取值：最多 160 字符，必填，不接受请求体自报。
    tenant_id varchar(160) NOT NULL,
    -- 持久命令稳定标识；取值：原生 uuid，必填，命令去重与稳定回执的唯一锚点。
    command_id uuid NOT NULL,
    -- 稳定网关服务调用方身份，与操作、原键构成幂等键域；取值：最多 256 字符，必填，不接受请求体自报身份。
    caller_ref varchar(256) NOT NULL,
    -- 操作种类，与幂等键域共同唯一；取值：非空文本，必填，种类合法性由命令受理契约校验。
    operation_kind text NOT NULL,
    -- 原幂等键，提交未知按原键／原调用查证、不换键盲重放；取值：最多 256 字符，必填，不以空串或零值代替未知。
    idempotency_key varchar(256) NOT NULL,
    -- 规范化请求摘要，绑定 Path、调用 ID 与全部规范化 Body、排除凭据与诊断头；取值：sha256: 加 64 位小写十六进制，必填，同键同参返原回执、同键异参由命令契约以 409002 拒绝。
    request_digest text NOT NULL,
    -- 原 HTTP 状态，与持久回执同事务写入；取值：100–599 整数，必填，202 只表示已持久受理不表示账务终态。
    http_status integer NOT NULL,
    -- 持久回执状态；取值：非空文本，必填，临时 503001／503002／503003／504001／502001 不缓存为永久结果，由命令受理契约校验。
    receipt_status text NOT NULL,
    -- 脱敏最小审计意图稳定引用；取值：最多 512 字符，可空，不存凭据、诊断头或审计全文。
    audit_intent_ref varchar(512),
    -- 办理／消费标识，调额人工办理在首版范围内由此与 accounts 配置修订承载；取值：最多 512 字符，可空，审批消费未知只查原消费、不重复消费。
    handling_ref varchar(512),
    -- 记录创建时点，接口统一 UTC；取值：timestamptz，默认当前时点，必填。
    created_at timestamptz DEFAULT now() NOT NULL,
    -- 有效变更更新时点；取值：timestamptz，默认当前时点，必填，由写入方随有效变更更新。
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT pk_reservation_commands PRIMARY KEY (environment_ref, tenant_id, command_id),
    CONSTRAINT uk_reservation_commands_idempotency UNIQUE (environment_ref, tenant_id, caller_ref, operation_kind, idempotency_key),
    CONSTRAINT ck_reservation_commands_digest CHECK (request_digest ~ '^sha256:[0-9a-f]{64}$'),
    CONSTRAINT ck_reservation_commands_http_status CHECK (http_status BETWEEN 100 AND 599),
    CONSTRAINT ck_reservation_commands_caller CHECK (caller_ref <> ''),
    CONSTRAINT ck_reservation_commands_key CHECK (idempotency_key <> ''),
    CONSTRAINT ck_reservation_commands_kind CHECK (operation_kind <> ''),
    CONSTRAINT ck_reservation_commands_status CHECK (receipt_status <> '')
);

COMMENT ON TABLE meter.reservation_commands IS '计量域拥有的通用持久命令去重与稳定回执；先鉴权、再核对原键、最后判账务状态，调额人工办理与审批消费共用此表，不另辟逐接口办理表';

CREATE INDEX idx_reservation_commands_scope_created
    ON meter.reservation_commands (environment_ref, tenant_id, operation_kind, created_at, command_id);
