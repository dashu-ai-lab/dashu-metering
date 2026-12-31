// Package infrastructure 只放两库仓储与外部适配器；事务边界由 application 划定。
package dbconn

import (
	"crypto/tls"
	"database/sql"
	"path/filepath"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// 两库各自独立连接与最小角色；不共享写账号、不建跨库事务。
const (
	MeterMaxOpenConns = 12
	MeterMaxIdleConns = 4
)

var errUnsafeTarget = specconst.Fail(specconst.CodeMisconfigured, "数据库连接目标不安全", nil)

// OpenDB 禁止明文 TCP 与跳过服务端名称验证的连接，同时检查可回退连接。
// 本机 Unix socket 不经过 TCP，部署仍须用目录权限与数据库角色限制访问。
func OpenDB(dsn string) (*sql.DB, error) {
	if dsn == "" {
		return nil, errUnsafeTarget
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || !trustedDBTarget(cfg.Host, cfg.TLSConfig) {
		return nil, errUnsafeTarget
	}
	for _, f := range cfg.Fallbacks {
		if !trustedDBTarget(f.Host, f.TLSConfig) {
			return nil, errUnsafeTarget
		}
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(MeterMaxOpenConns)
	db.SetMaxIdleConns(MeterMaxIdleConns)
	return db, nil
}

func trustedDBTarget(host string, config *tls.Config) bool {
	return filepath.IsAbs(host) || (config != nil && !config.InsecureSkipVerify && config.ServerName != "")
}

// DistinctTargets 校验两个 DSN 不指向同一连接目标，避免把只读角色升级为写账角色。
func DistinctTargets(firstDSN, secondDSN string) bool {
	if firstDSN == "" || secondDSN == "" || firstDSN == secondDSN {
		return false
	}
	first, err := pgx.ParseConfig(firstDSN)
	if err != nil {
		return false
	}
	second, err := pgx.ParseConfig(secondDSN)
	if err != nil {
		return false
	}
	return first.Host != second.Host || first.Database != second.Database || first.User != second.User
}
