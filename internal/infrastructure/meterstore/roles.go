package meterstore

import (
	"context"
	"database/sql"

	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/dbconn"
)

// 计量库最小读角色口径按目标 7 张表、账本触发器与账户／账本 RLS 判定；
// 评审稿 DDL 未启用 RLS 时一律失败关闭，不代责任域重授角色或改写结构。
const meterRoleSQL = `SELECT current_user=session_user AND NOT pg_is_in_recovery()
    AND EXISTS (SELECT 1 FROM pg_roles WHERE rolname=current_user AND NOT rolsuper
        AND NOT rolcreaterole AND NOT rolcreatedb AND NOT rolbypassrls AND NOT rolreplication)
    AND NOT EXISTS (SELECT 1 FROM pg_auth_members m JOIN pg_roles r ON r.oid=m.member
        WHERE r.rolname=current_user)
    AND has_schema_privilege(current_user,'meter','USAGE')
    AND NOT has_schema_privilege(current_user,'meter','CREATE')
    AND COALESCE((SELECT count(*)=7 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
        WHERE n.nspname='meter' AND c.relkind='r'),false)
    AND COALESCE((SELECT count(*)=1 FROM pg_trigger
        WHERE tgrelid='meter.ledger'::regclass
          AND tgname='trg_ledger_no_mutation' AND NOT tgisinternal),false)
    AND COALESCE((SELECT bool_and(COALESCE(c.relrowsecurity AND c.relforcerowsecurity
        AND c.relpersistence='p' AND has_table_privilege(current_user,c.oid,'SELECT'),false))
        FROM unnest(ARRAY['meter.accounts','meter.ledger']) t(name)
        LEFT JOIN pg_class c ON c.oid=to_regclass(t.name)),false)
    AND NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
        WHERE n.nspname='meter' AND c.relkind IN ('r','p','v','m','f') AND (
        c.relowner=current_user::regrole OR
        has_any_column_privilege(current_user,c.oid,'INSERT, UPDATE, REFERENCES') OR
        has_table_privilege(current_user,c.oid,'DELETE, TRUNCATE, TRIGGER')))
    AND NOT EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
        WHERE n.nspname='meter' AND (p.proowner=current_user::regrole OR
        (p.prosecdef AND has_function_privilege(current_user,p.oid,'EXECUTE'))))`

// CheckMeterReadRole 是计量库本域的最小角色门禁，不与费率库共用连接或断言。
func CheckMeterReadRole(ctx context.Context, db *sql.DB) error {
	return dbconn.CheckRole(ctx, db, meterRoleSQL)
}
