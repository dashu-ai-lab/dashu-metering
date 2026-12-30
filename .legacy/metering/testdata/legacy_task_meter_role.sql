-- 仅用于独立计量库中的任务计量角色。以迁移管理员通过 psql 传入 runtime_role。
BEGIN;
GRANT USAGE ON SCHEMA meter TO :"runtime_role";
GRANT SELECT ON meter.accounts, meter.balances, meter.invocations, meter.invocation_scope,
  meter.ledger, meter.reservation_commands, meter.invocation_admissions, meter.invocation_resolution TO :"runtime_role";

-- 行锁需要至少一个列级 UPDATE 权限；限制性 RLS 禁止该角色实际修改账户行。
-- 原有租户策略仍限制锁的可见范围，原账本触发器继续在锁内校验硬额度。
GRANT UPDATE (id) ON meter.accounts TO :"runtime_role";
CREATE POLICY task_runtime_account_lock_only ON meter.accounts AS RESTRICTIVE
  FOR UPDATE TO :"runtime_role" USING (true) WITH CHECK (false);

GRANT INSERT (tenant_id, id, subject_ref, actor_ref, resource_ref, version_ref, environment_ref,
  provider_ref, trace_id, created_at, reservation_expires_at) ON meter.invocations TO :"runtime_role";
GRANT UPDATE (status, external_call_id, usage, evidence_ref, resolved_at) ON meter.invocations TO :"runtime_role";
GRANT INSERT (tenant_id, invocation_id, context_kind, task_id, attempt_id, claim_id, claim_epoch,
  config_id, config_version_id, config_digest, resource_digest, binding_id, binding_generation,
  execution_subject_ref, employee_ref, project_ref, group_refs, logical_model_ref, tool_key, unit, price_version)
  ON meter.invocation_scope TO :"runtime_role";
CREATE POLICY task_runtime_scope_insert ON meter.invocation_scope AS RESTRICTIVE
  FOR INSERT TO :"runtime_role" WITH CHECK (context_kind = 'TASK');

GRANT INSERT (tenant_id, account_id, invocation_id, kind, event_key, delta_reserved, delta_settled, reason)
  ON meter.ledger TO :"runtime_role";
CREATE POLICY task_runtime_ledger_insert ON meter.ledger AS RESTRICTIVE
  FOR INSERT TO :"runtime_role" WITH CHECK (kind IN ('HOLD', 'SETTLE', 'RELEASE'));

GRANT INSERT (tenant_id, invocation_ref, environment_ref, client_ref, employee_ref, command_key, input_digest)
  ON meter.reservation_commands TO :"runtime_role";
GRANT INSERT (tenant_id, invocation_id, dispatch_ref) ON meter.invocation_admissions TO :"runtime_role";
GRANT INSERT (tenant_id, invocation_id, command_key, input_digest, disposition)
  ON meter.invocation_resolution TO :"runtime_role";
COMMIT;
