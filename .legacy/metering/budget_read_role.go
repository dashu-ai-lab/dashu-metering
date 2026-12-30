package metering

import (
	"context"
	"database/sql"
)

// CheckBudgetReadRole 验证预检宿主未拿到旧综合宿主的计量写权限。
// 同一会话不能切角色、继承拥有者或通过计量自定义函数写入。
// 账户及账本必须继续由 PostgreSQL 强制执行租户行策略。
func CheckBudgetReadRole(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return DatabaseDown
	}
	var ready bool
	if err := db.QueryRowContext(ctx, budgetRoleSQL).Scan(&ready); err != nil || !ready {
		return DatabaseDown
	}
	return nil
}

// 跨表检查避免运行身份能修改计量的其他对象；当前读取只需 accounts 和 ledger。
// 验证只读授权而不是要求部署赋予所有表的 SELECT。启用复制保护，拒绝延迟副本。
const budgetRoleSQL = `SELECT current_user=session_user AND NOT pg_is_in_recovery()
	AND EXISTS (SELECT 1 FROM pg_roles WHERE rolname=current_user AND NOT rolsuper
		AND NOT rolcreaterole AND NOT rolcreatedb AND NOT rolbypassrls AND NOT rolreplication)
	AND NOT EXISTS (SELECT 1 FROM pg_auth_members m JOIN pg_roles r ON r.oid=m.member WHERE r.rolname=current_user)
	AND has_schema_privilege(current_user,'meter','USAGE') AND NOT has_schema_privilege(current_user,'meter','CREATE')
	AND NOT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname='meter' AND nspowner=current_user::regrole)
	AND COALESCE((SELECT bool_and(COALESCE(c.relrowsecurity AND c.relforcerowsecurity
		AND c.relpersistence='p' AND has_table_privilege(current_user,c.oid,'SELECT'), false))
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
