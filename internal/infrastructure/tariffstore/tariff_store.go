package tariffstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/dbconn"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 目标列长度、摘要与定点精度的具名边界，避免业务代码散落魔幻数值。
const (
	maxTariffRefLength = 256
	tariffDigestHex    = 64
	maxPrecisionScale  = 12
)

// ErrTariffUnavailable 不区分缺行、存储异常或记录无效，不向消费者透露存储细节。
var ErrTariffUnavailable = specconst.Fail(specconst.CodeDependency, "费率库不可用", nil)

// TariffVersion 是 task_tariff.versions 的 16 字段目标投影，不使用旧 7 列口径。
type TariffVersion struct {
	VersionID, ResourceScope, ModelRef, ProviderRef        string
	EffectiveAtUTC, EndsAtUTC, CurrencyCode, Unit          string
	RateItems, MinimumBillableUnit                         string
	PrecisionScale                                         int
	RoundingMode, RoundingAt, VersionDigest, VersionStatus string
	CreatedAtUTC                                           string
}

// TariffStore 只连接 task_tariff 单库，且与 meter 仓储不共享连接或写账号。
type TariffStore struct{ db *sql.DB }

// NewTariffStore 在启动前按目标 schema 的表／函数／触发器口径核验最小读角色。
func NewTariffStore(ctx context.Context, db *sql.DB) (*TariffStore, error) {
	if db == nil {
		return nil, ErrTariffUnavailable
	}
	if err := CheckTariffReadRole(ctx, db); err != nil {
		return nil, err
	}
	return &TariffStore{db: db}, nil
}

const tariffColumns = `SELECT version_id, resource_scope, model_ref, provider_ref,
    effective_at::text, ends_at::text, currency_code, unit, rate_items::text,
    minimum_billable_unit::text, precision_scale, rounding_mode, rounding_at,
    version_digest, version_status, created_at::text FROM task_tariff.versions`

const tariffCurrent = tariffColumns + ` WHERE resource_scope=$1
    AND tstzrange(effective_at, ends_at, '[)') @> statement_timestamp() LIMIT 2`

const tariffAtVersion = tariffColumns + ` WHERE version_id=$1 AND resource_scope=$2 LIMIT 2`

// CurrentTariff 用数据库语句时钟与左闭右开窗口选唯一版本，不缓存、不回退。
func (s *TariffStore) CurrentTariff(ctx context.Context, resourceScope string) (TariffVersion, error) {
	if !safeRef(resourceScope) {
		return TariffVersion{}, ErrTariffUnavailable
	}
	return s.read(ctx, tariffCurrent, resourceScope)
}

// TariffAtVersion 只按锁定版本查证历史，不用当前费率替换原锁价快照。
func (s *TariffStore) TariffAtVersion(ctx context.Context, versionID, resourceScope string) (TariffVersion, error) {
	if !safeRef(versionID) || !safeRef(resourceScope) {
		return TariffVersion{}, ErrTariffUnavailable
	}
	return s.read(ctx, tariffAtVersion, versionID, resourceScope)
}

// read 只接受内部常量 SQL；多条命中或围栏重复均判为数据冲突而非挑最新版本。
func (s *TariffStore) read(ctx context.Context, query string, args ...any) (TariffVersion, error) {
	if s == nil || s.db == nil {
		return TariffVersion{}, ErrTariffUnavailable
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return TariffVersion{}, ErrTariffUnavailable
	}
	defer rows.Close()
	if !rows.Next() {
		return TariffVersion{}, ErrTariffUnavailable
	}
	out, err := scanTariff(rows)
	if err != nil || rows.Next() || rows.Err() != nil || !validTariffProjection(out) {
		return TariffVersion{}, ErrTariffUnavailable
	}
	return out, nil
}

// scanTariff 固定 16 字段顺序，供锁版查证与当前费率预览共用。
func scanTariff(rows *sql.Rows) (TariffVersion, error) {
	var out TariffVersion
	err := rows.Scan(&out.VersionID, &out.ResourceScope, &out.ModelRef, &out.ProviderRef,
		&out.EffectiveAtUTC, &out.EndsAtUTC, &out.CurrencyCode, &out.Unit,
		&out.RateItems, &out.MinimumBillableUnit, &out.PrecisionScale, &out.RoundingMode,
		&out.RoundingAt, &out.VersionDigest, &out.VersionStatus, &out.CreatedAtUTC)
	return out, err
}

// validTariffProjection 校验 16 字段映射、摘要形态与围栏去重结果。
func validTariffProjection(v TariffVersion) bool {
	return safeRef(v.VersionID) && safeRef(v.ResourceScope) && safeRef(v.ModelRef) &&
		safeRef(v.ProviderRef) && v.EffectiveAtUTC != "" && v.EndsAtUTC != "" &&
		v.CurrencyCode != "" && v.Unit != "" && v.MinimumBillableUnit != "" &&
		v.PrecisionScale >= 0 && v.PrecisionScale <= maxPrecisionScale && v.RoundingMode != "" &&
		v.RoundingAt != "" && tariffDigestOK(v.VersionDigest) && v.VersionStatus != "" &&
		v.CreatedAtUTC != "" && validRateItems(v.RateItems)
}

// validRateItems 要求围栏键唯一且非空，重复围栏不在投影中静默合并。
func validRateItems(raw string) bool {
	dec := json.NewDecoder(strings.NewReader(raw))
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return false
		}
		name, ok := key.(string)
		if !ok || name == "" || seen[name] {
			return false
		}
		seen[name] = true
		var value json.RawMessage
		if err = dec.Decode(&value); err != nil {
			return false
		}
	}
	if _, err = dec.Token(); err != nil {
		return false
	}
	return len(seen) > 0 && errors.Is(dec.Decode(new(any)), io.EOF)
}

func safeRef(s string) bool {
	return s != "" && len(s) <= maxTariffRefLength && !strings.ContainsAny(s, "\r\n'\"\\")
}

func tariffDigestOK(digest string) bool {
	if !strings.HasPrefix(digest, "sha256:") {
		return false
	}
	body := strings.TrimPrefix(digest, "sha256:")
	if len(body) != tariffDigestHex {
		return false
	}
	for _, c := range body {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// 最小读角色布尔校验只认目标 schema 的表、函数、触发器与 btree_gist 扩展。
const tariffRoleSQL = `SELECT current_user=session_user AND NOT pg_is_in_recovery()
    AND COALESCE((SELECT NOT pg_has_role(current_user,nspowner,'MEMBER')
        FROM pg_namespace WHERE nspname='task_tariff'),false)
    AND COALESCE((SELECT relpersistence='p' AND NOT pg_has_role(current_user,relowner,'MEMBER')
        FROM pg_class WHERE oid=to_regclass('task_tariff.versions')),false)
    AND COALESCE((SELECT NOT pg_has_role(current_user,proowner,'MEMBER') FROM pg_proc
        WHERE oid=to_regprocedure('task_tariff.deny_version_mutation()')),false)
    AND COALESCE((SELECT count(*)=1 FROM pg_trigger
        WHERE tgrelid='task_tariff.versions'::regclass
          AND tgname='trg_versions_no_mutation' AND NOT tgisinternal),false)
    AND COALESCE((SELECT count(*)=1 FROM pg_extension WHERE extname='btree_gist'),false)
    AND has_schema_privilege(current_user,'task_tariff','USAGE')
    AND NOT has_schema_privilege(current_user,'task_tariff','CREATE')
    AND has_table_privilege(current_user,'task_tariff.versions','SELECT')
    AND NOT has_any_column_privilege(current_user,'task_tariff.versions','INSERT, UPDATE')
    AND NOT has_table_privilege(current_user,'task_tariff.versions','DELETE, TRUNCATE, TRIGGER')`

// CheckTariffReadRole 拒绝以所有者或具写权限角色启动费率读取，不降级为缓存回退。
func CheckTariffReadRole(ctx context.Context, db *sql.DB) error {
	return dbconn.CheckRole(ctx, db, tariffRoleSQL)
}
