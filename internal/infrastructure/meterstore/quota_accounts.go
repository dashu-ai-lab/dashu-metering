package meterstore

import (
	"context"
	"database/sql"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

var errQuotaAccountsDown = specconst.Fail(specconst.CodeDependency, "额度账户只读投影不可用", nil)

// 可见汇总只按目标列统计；筛选缺省不扩大范围，权限仍由在线判权收口。
const quotaSummarySQL = `SELECT count(*)::text || ':' || COALESCE(sum(absolute_limit), 0)::text
    FROM meter.accounts WHERE environment_ref=$1 AND tenant_id=$2 AND enabled
      AND ($3='' OR subject_ref=$3) AND ($4='' OR root_ref=$4)`

// 稳定排序按 account_id；LIMIT+1 只为本页判定是否有下一页，不返回额外项。
const quotaPageSQL = `SELECT account_id::text, subject_ref, unit,
    to_char(period_starts_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
    to_char(period_ends_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
    absolute_limit::text, COALESCE(root_ref, '')
    FROM meter.accounts WHERE environment_ref=$1 AND tenant_id=$2 AND enabled
      AND ($3='' OR subject_ref=$3) AND ($4='' OR root_ref=$4)
    ORDER BY account_id LIMIT $5 OFFSET $6`

// QuotaAccountReader 是 meter 库只读账户配置投影，不读滞后副本或缓存快照。
type QuotaAccountReader struct{ db *sql.DB }

func NewQuotaAccountReader(db *sql.DB) (*QuotaAccountReader, error) {
	if db == nil {
		return nil, errQuotaAccountsDown
	}
	return &QuotaAccountReader{db: db}, nil
}

func (r *QuotaAccountReader) Summary(ctx context.Context, scope application.Scope,
	filters application.QuotaListFilters) (string, error) {
	if r == nil || r.db == nil || scope.Tenant == "" || scope.Environment == "" {
		return "", errQuotaAccountsDown
	}
	var summary string
	err := r.db.QueryRowContext(ctx, quotaSummarySQL, scope.Environment, scope.Tenant,
		filters.SubjectRef, filters.ProjectRef).Scan(&summary)
	if err != nil {
		return "", errQuotaAccountsDown
	}
	return summary, nil
}

func (r *QuotaAccountReader) Page(ctx context.Context, scope application.Scope,
	filters application.QuotaListFilters, offset int) ([]application.QuotaItem, bool, error) {
	if r == nil || r.db == nil || scope.Tenant == "" || scope.Environment == "" || offset < 0 {
		return nil, false, errQuotaAccountsDown
	}
	rows, err := r.db.QueryContext(ctx, quotaPageSQL, scope.Environment, scope.Tenant,
		filters.SubjectRef, filters.ProjectRef, filters.Limit+1, offset)
	if err != nil {
		return nil, false, errQuotaAccountsDown
	}
	defer rows.Close()
	items := make([]application.QuotaItem, 0, filters.Limit+1)
	for rows.Next() {
		var item application.QuotaItem
		if err = rows.Scan(&item.ID, &item.SubjectRef, &item.Unit, &item.PeriodStart,
			&item.PeriodEnd, &item.Limit, &item.Scope.ProjectRef); err != nil {
			return nil, false, errQuotaAccountsDown
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, false, errQuotaAccountsDown
	}
	more := len(items) > filters.Limit
	if more {
		items = items[:filters.Limit]
	}
	return items, more, nil
}
