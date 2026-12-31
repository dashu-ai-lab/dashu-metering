package tariffstore

import (
	"context"
	"database/sql"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
)

// 费率库权威时点的文本格式；读取时点与窗口端点同源，不采用客户端时钟。
const (
	tariffWindowTextTime  = "2006-01-02 15:04:05-07"
	tariffWindowMicroTime = "2006-01-02 15:04:05.999999-07"
)

// 预览投影在 16 字段之后追加同源的权威读取时点，避免另起一次时钟查询。
const tariffPreviewColumns = `SELECT version_id, resource_scope, model_ref, provider_ref,
    effective_at::text, ends_at::text, currency_code, unit, rate_items::text,
    minimum_billable_unit::text, precision_scale, rounding_mode, rounding_at,
    version_digest, version_status, created_at::text,
    to_char(statement_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
    FROM task_tariff.versions`

// 当前费率只按权威读取时点与部署绑定前缀选取；围栏冲突或重复命中不挑最新版本。
const tariffPreviewSQL = tariffPreviewColumns + ` WHERE starts_with(resource_scope, $1 || '|')
    AND tstzrange(effective_at, ends_at, '[)') @> statement_timestamp() LIMIT 2`

// tariffPreview 实现应用的当前费率预览端口，不缓存、不回退到历史版本。
type tariffPreview struct{ store *TariffStore }

// NewTariffPreview 复用最小角色门禁，越权角色不得挂载费率预览。
func NewTariffPreview(ctx context.Context, db *sql.DB) (application.TariffProjection, error) {
	store, err := NewTariffStore(ctx, db)
	if err != nil {
		return nil, err
	}
	return &tariffPreview{store: store}, nil
}

// Current 只返回本域可证的唯一有效版本；多版本命中视为围栏／窗口冲突。
func (p *tariffPreview) Current(
	ctx context.Context, scope application.Scope,
) (application.TariffPreview, error) {
	if p == nil || p.store == nil || scope.Tenant == "" || scope.Environment == "" ||
		!safeRef(scope.Tenant) || !safeRef(scope.Environment) {
		return application.TariffPreview{}, application.ErrTariffUnavailable
	}
	rows, err := p.store.db.QueryContext(ctx, tariffPreviewSQL,
		scope.Tenant+"|"+scope.Environment)
	if err != nil {
		return application.TariffPreview{}, application.ErrTariffUnavailable
	}
	defer rows.Close()
	count := 0
	var version TariffVersion
	var readAt string
	for rows.Next() {
		count++
		if count > 1 {
			return application.TariffPreview{}, application.ErrTariffConflict
		}
		version, readAt, err = scanTariffPreview(rows)
		if err != nil {
			return application.TariffPreview{}, application.ErrTariffUnavailable
		}
	}
	if rows.Err() != nil {
		return application.TariffPreview{}, application.ErrTariffUnavailable
	}
	if count == 0 {
		return application.TariffPreview{}, application.ErrTariffUnavailable
	}
	if !validTariffProjection(version) || !validTariffWindow(version, readAt) {
		return application.TariffPreview{}, application.ErrTariffConflict
	}
	return application.TariffPreview{VersionID: version.VersionID,
		ResourceScope: version.ResourceScope, Unit: version.Unit,
		EffectiveAtUTC: version.EffectiveAtUTC, EndsAtUTC: version.EndsAtUTC,
		ReadAtUTC: readAt, RateItems: version.RateItems}, nil
}

// scanTariffPreview 固定 16 字段顺序后追加权威读取时点，避免另起一次时钟查询。
func scanTariffPreview(rows *sql.Rows) (TariffVersion, string, error) {
	var out TariffVersion
	var readAt string
	err := rows.Scan(&out.VersionID, &out.ResourceScope, &out.ModelRef, &out.ProviderRef,
		&out.EffectiveAtUTC, &out.EndsAtUTC, &out.CurrencyCode, &out.Unit,
		&out.RateItems, &out.MinimumBillableUnit, &out.PrecisionScale, &out.RoundingMode,
		&out.RoundingAt, &out.VersionDigest, &out.VersionStatus, &out.CreatedAtUTC, &readAt)
	return out, readAt, err
}

// validTariffWindow 复核 effective_at ≤ 权威读取时点 < ends_at，过期或未来版本都不回退。
func validTariffWindow(version TariffVersion, readAt string) bool {
	effective, okStart := tariffWindowTime(version.EffectiveAtUTC)
	ends, okEnd := tariffWindowTime(version.EndsAtUTC)
	now, okNow := tariffWindowTime(readAt)
	return okStart && okEnd && okNow && !effective.After(now) && now.Before(ends)
}

func tariffWindowTime(raw string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano,
		tariffWindowTextTime, tariffWindowMicroTime} {
		if at, err := time.Parse(layout, raw); err == nil {
			return at.UTC(), true
		}
	}
	return time.Time{}, false
}
