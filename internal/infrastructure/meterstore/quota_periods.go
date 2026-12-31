package meterstore

import (
	"context"
	"database/sql"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

var errQuotaPeriodDown = specconst.Fail(specconst.CodeDependency, "账户周期只读投影不可用", nil)

// 既有账户周期只按目标列核对；root_ref 承载适用范围／预算依据稳定引用，
// UTC 左闭右开区间由 tstzrange 的原列比较，不新增兼容视图或旧列口径。
const quotaOverlapSQL = `SELECT EXISTS (SELECT 1 FROM meter.accounts a
    WHERE a.environment_ref=$1 AND a.tenant_id=$2 AND a.subject_ref=$3
      AND a.unit=$4 AND a.root_ref=$5 AND a.enabled
      AND tstzrange(a.period_starts_at, a.period_ends_at, '[)') &&
          tstzrange($6::timestamptz, $7::timestamptz, '[)'))`

// QuotaPeriods 是 meter 库只读周期端口，供调额申请拒绝无同时约束策略的重叠配置。
type QuotaPeriods struct{ db *sql.DB }

func NewQuotaPeriods(db *sql.DB) (*QuotaPeriods, error) {
	if db == nil {
		return nil, errQuotaPeriodDown
	}
	return &QuotaPeriods{db: db}, nil
}

// Overlapping 只返回权威账户配置是否存在重叠；不静默合并、不选最宽松账户。
func (p *QuotaPeriods) Overlapping(ctx context.Context, scope application.Scope,
	window application.QuotaWindow) (bool, error) {
	if p == nil || p.db == nil || scope.Tenant == "" || scope.Environment == "" ||
		window.ScopeRef == "" || window.SubjectRef == "" || window.Unit == "" {
		return false, errQuotaPeriodDown
	}
	if _, err := time.Parse(time.RFC3339Nano, window.StartsAtUTC); err != nil {
		return false, errQuotaPeriodDown
	}
	if _, err := time.Parse(time.RFC3339Nano, window.EndsAtUTC); err != nil {
		return false, errQuotaPeriodDown
	}
	var overlap bool
	err := p.db.QueryRowContext(ctx, quotaOverlapSQL, scope.Environment, scope.Tenant,
		window.SubjectRef, window.Unit, window.ScopeRef, window.StartsAtUTC,
		window.EndsAtUTC).Scan(&overlap)
	if err != nil {
		return false, errQuotaPeriodDown
	}
	return overlap, nil
}
