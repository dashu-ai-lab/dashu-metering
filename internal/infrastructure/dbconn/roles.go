package dbconn

import (
	"context"
	"database/sql"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// ErrRoleNotMinimal 是两库共用的最小角色门禁错误，带已登记码与安全描述。
var ErrRoleNotMinimal = specconst.Fail(specconst.CodeMisconfigured, "运行角色越权", nil)

// CheckRole 只执行调用方给出的本库角色断言，不含任何库专属 SQL 或连接目标。
func CheckRole(ctx context.Context, db *sql.DB, query string) error {
	if db == nil {
		return ErrRoleNotMinimal
	}
	var ready bool
	if err := db.QueryRowContext(ctx, query).Scan(&ready); err != nil || !ready {
		return ErrRoleNotMinimal
	}
	return nil
}
