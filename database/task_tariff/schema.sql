-- 大树独立费率库空库基线（评审稿，非冻结）：逻辑库 task-tariff / 库名与 Schema task_tariff。
-- 文件名统一为 schema.sql；代码目录按库名 task_tariff/ 隔离，即 ./database/{库名}/schema.sql（相对模块代码根），为 2026-12-29 最终裁决的唯一现行口径、不再变更。
-- 依据：大树总体技术方案 V3.5 §2/§9/§11/§11.1、大树计量服务技术方案-正式版-V1.0 §1/§2/§3/§4.6/§5/§7、大树计量服务 API 接口详细设计-正式版-V1.0 §3.4.1/§5、数据库设计规范 V1.1 §1–§7（§5 要求费率库提供 btree_gist 与时段不重叠裁决），以及 openspec/changes/dashu-metering-db/design.md 的 4 组 8 张首版目标表裁决（本库 1 张）。
-- `dashu-ai-services` 仓与统一 database/ 根已不存在；统一根 <库名>.sql 正式入口、13 份基线名与 check_layout.py 的 SCHEMAS/SERVICES/expected/extra 登记／跨仓改造清单一并废弃，只作历史对照。
-- 本文件只含首版费率库 1 张表 versions；候选 quota_fulfillment、usage_projection 归计量库设计侧登记且默认关闭，不进入本库基线。
-- 所有环境共用同一套结构口径，不按环境复制、派生或改写 DDL，不设 candidate/、_review/、评审索引或第二份基线 SQL；环境差异只在连接、账号、凭据与授权配置。
-- 两库各自独立数据库、所有者、连接、最小权限运行角色与本地事务；本文件内全部对象限于 task_tariff 单库 Schema，无跨库外键、JOIN、共享写账号或分布式事务；准入在 meter 事务内保存不可变锁价快照，历史结算不访问当前费率库、不依赖费率库在线。
-- 每个字段正上方紧贴一行中文 -- 注释「含义和用途；取值：范围、单位、是否可空等」；COMMENT ON TABLE 保留但不替代行上注释；不以 COMMENT ON COLUMN 替代。
-- 摘要格式统一 sha256: 加 64 位小写十六进制；定点单位／币种／精度／舍入时点、UTC 左闭右开生效边界与上下限均在字段注释中写出，未由 DDL 限定的值由锁价与计价契约校验，不把注释约定冒充为业务规则来源。
-- 每个逻辑库独立执行；角色授权由责任域按需配置。仅用于全新空库，不执行历史迁移、不回填、不启用候选。task-tariff 的 Q1 送审归属与 MDB-Q1–MDB-Q5、MDB-G1–MDB-G3 仍为 GATE_PENDING，本文件不代表责任域联签、结构冻结或生产放行。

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

-- 规范 §5 要求费率库提供 btree_gist，供版本围栏与左闭右开时段的 EXCLUDE 不重叠裁决使用；明确装入 public，避免空 search_path 下无 schema 可创建，也不把扩展对象混入 task_tariff 业务 Schema；由 DBA 在空库确认扩展可用。
CREATE EXTENSION IF NOT EXISTS btree_gist WITH SCHEMA public;

CREATE SCHEMA task_tariff;

SET default_tablespace = '';
SET default_table_access_method = heap;

-- D · 持久命令与费率版本（本库只含 versions） ---------------------------------

CREATE TABLE task_tariff.versions (
    -- 锁定费率版本标识，版本唯一且不可覆盖历史；取值：最多 128 字符，必填，准入按锁版核验并保存不可变锁价快照，历史结算不用新费率重算。
    version_id varchar(128) NOT NULL,
    -- 适用资源／模型围栏，与生效时段共同约束版本选择；取值：非空文本，必填，同一围栏内有效时段不得重叠，围栏合法性由锁价契约校验。
    resource_scope text NOT NULL,
    -- 锁定模型版本稳定引用；取值：最多 256 字符，必填，与 meter 侧锁价快照中的锁版模型一致，不存模型正文。
    model_ref varchar(256) NOT NULL,
    -- 供应商稳定引用；取值：最多 256 字符，必填，不存供应商原始报文或凭据。
    provider_ref varchar(256) NOT NULL,
    -- 价格生效边界，UTC 左闭右开区间的下界；取值：timestamptz，必填，effective_at ≤ 权威读取时点 < ends_at 才可选版本，接口统一 UTC。
    effective_at timestamptz NOT NULL,
    -- 价格结束边界，UTC 左闭右开区间的上界（不含）；取值：timestamptz，必填且严格大于生效边界，版本须覆盖调用与对账保留窗口，不可回填旧窗口。
    ends_at timestamptz NOT NULL,
    -- 计价币种；取值：ISO 4217 代码（最多 16 字符），必填，定点金额绑定币种，不以空串代替未知币种。
    currency_code varchar(16) NOT NULL,
    -- 计量单位，与币种共同约束分项费率；取值：amount／token／count 等非空文本，必填，单位之间不可换算或跨单位求和，由计价契约校验。
    unit text NOT NULL,
    -- 各分项费率与语义，按锁定费率声明的定点规则解释；取值：jsonb 对象，必填，只含分项、单位与语义，不存凭据、供应商原始报文或业务唯一键。
    rate_items jsonb NOT NULL,
    -- 最小计费单位，预占向上取足；取值：numeric(38,12) 定点数，严格大于 0，必填，与 unit／currency_code 绑定，不以零值代替未知。
    minimum_billable_unit numeric(38, 12) NOT NULL,
    -- 定点精度（小数位）；取值：0–12 整数，必填，100 与 100.00 等价，由计价契约按此精度与舍入时点算账。
    precision_scale integer NOT NULL,
    -- 舍入方式；取值：非空文本，必填，具体方式由锁版计价契约校验并在准入锁价快照中固化，不以当前费率改写历史。
    rounding_mode text NOT NULL,
    -- 舍入时点，决定定点计算在哪一步舍入；取值：非空文本，必填，与 rounding_mode、precision_scale 一并写入准入锁价快照，由计价契约校验。
    rounding_at text NOT NULL,
    -- 版本声明的规范化摘要，用于锁版验真；取值：sha256: 加 64 位小写十六进制，必填，排除凭据与诊断头，摘要冲突由锁价契约拒绝。
    version_digest text NOT NULL,
    -- 版本状态；取值：非空文本，必填，状态含义与可选窗口由锁价契约校验，不以状态字段绕过时段不重叠或覆盖历史。
    version_status text NOT NULL,
    -- 版本创建时点，接口统一 UTC；取值：timestamptz，默认当前时点，必填，append-only 不原地改版本行。
    created_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT pk_versions PRIMARY KEY (version_id),
    -- 同一围栏内左闭右开时段不重叠（规范 §5 需 btree_gist 提供 text 的 gist 等值操作类）。
    CONSTRAINT uk_versions_no_overlap EXCLUDE USING gist (
        resource_scope WITH =,
        tstzrange(effective_at, ends_at, '[)') WITH &&
    ),
    CONSTRAINT ck_versions_period CHECK (effective_at < ends_at),
    CONSTRAINT ck_versions_digest CHECK (version_digest ~ '^sha256:[0-9a-f]{64}$'),
    CONSTRAINT ck_versions_rate_items CHECK (jsonb_typeof(rate_items) = 'object'),
    CONSTRAINT ck_versions_minimum CHECK (minimum_billable_unit > 0),
    CONSTRAINT ck_versions_precision CHECK (precision_scale BETWEEN 0 AND 12),
    CONSTRAINT ck_versions_currency CHECK (currency_code <> ''),
    CONSTRAINT ck_versions_unit CHECK (unit <> ''),
    CONSTRAINT ck_versions_scope CHECK (resource_scope <> ''),
    CONSTRAINT ck_versions_rounding CHECK (rounding_mode <> '' AND rounding_at <> ''),
    CONSTRAINT ck_versions_status CHECK (version_status <> '')
);

COMMENT ON TABLE task_tariff.versions IS '独立费率库拥有的锁定费率版本；append-only 不覆盖历史、不可回填旧窗口，版本须覆盖调用与对账保留窗口，费率库变更不触发计量库写事务';

-- append-only：禁止原地改版本行或删除历史窗口，纠正以新版本追加表达，不回填旧窗口。
CREATE FUNCTION task_tariff.deny_version_mutation() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'task_tariff.versions 为 append-only 费率版本，不允许覆盖历史或回填旧窗口';
END;
$$;

CREATE TRIGGER trg_versions_no_mutation
    BEFORE UPDATE OR DELETE ON task_tariff.versions
    FOR EACH ROW EXECUTE FUNCTION task_tariff.deny_version_mutation();

CREATE INDEX idx_versions_scope_effective
    ON task_tariff.versions (resource_scope, effective_at, ends_at);
