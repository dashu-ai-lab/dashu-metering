package tasktariff

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"
)

// ErrUnavailable 不区分缺行、存储异常或记录无效，不对消费者透露存储细节。
var ErrUnavailable = errors.New("task tariff unavailable")

type TariffScope struct {
	Tenant      string `json:"tenant_id"`
	Environment string `json:"environment_ref"`
}

type ModelTariff struct {
	Input  Rate `json:"input"`
	Output Rate `json:"output"`
}

type ResourceTariff struct {
	Fence Fence           `json:"fence"`
	Model *ModelTariff    `json:"model,omitempty"`
	Tools map[string]Rate `json:"tools,omitempty"`
	Call  *Rate           `json:"call,omitempty"`
	Free  bool            `json:"free,omitempty"`
}

type TariffVersion struct {
	Scope       TariffScope      `json:"scope"`
	Unit        string           `json:"unit"`
	Version     string           `json:"price_version"`
	EffectiveAt time.Time        `json:"effective_at"`
	EndsAt      time.Time        `json:"ends_at"`
	Resources   []ResourceTariff `json:"resources"`
}

// PostgresTariffs 使用计量库专用只读角色读取不可变费率。
type PostgresTariffs struct{ db *sql.DB }

func NewPostgresTariffs(ctx context.Context, db *sql.DB) (*PostgresTariffs, error) {
	if db == nil {
		return nil, ErrUnavailable
	}
	var ready bool
	// 普通 ACL 被撤回也不能削弱所有者的重授权能力；费率及防改写触发器均须独立所有。
	err := db.QueryRowContext(ctx, `SELECT current_user=session_user
		AND COALESCE((SELECT NOT pg_has_role(current_user,nspowner,'MEMBER')
			FROM pg_namespace WHERE nspname='task_tariff'),false)
		AND COALESCE((SELECT relpersistence='p' AND NOT pg_has_role(current_user,relowner,'MEMBER')
			FROM pg_class WHERE oid=to_regclass('task_tariff.versions')),false)
		AND COALESCE((SELECT NOT pg_has_role(current_user,proowner,'MEMBER') FROM pg_proc
			WHERE oid=to_regprocedure('task_tariff.deny_version_mutation()')),false)
		AND has_schema_privilege(current_user,'task_tariff','USAGE')
		AND NOT has_schema_privilege(current_user,'task_tariff','CREATE')
		AND has_table_privilege(current_user,'task_tariff.versions','SELECT')
		AND NOT has_any_column_privilege(current_user,'task_tariff.versions','INSERT, UPDATE')
		AND NOT has_table_privilege(current_user,'task_tariff.versions',
			'DELETE, TRUNCATE, TRIGGER')`).Scan(&ready)
	if err != nil || !ready {
		return nil, ErrUnavailable
	}
	return &PostgresTariffs{db}, nil
}

const tariffColumns = `SELECT price_version,unit,effective_at,ends_at,resources FROM task_tariff.versions
	WHERE tenant_id=$1 AND environment_ref=$2`

// CurrentTariff 按数据库语句时钟和左闭右开窗口读取，避免应用时钟影响选价。
func (s *PostgresTariffs) CurrentTariff(ctx context.Context, scope TariffScope) (TariffVersion, error) {
	query := tariffColumns + ` AND tstzrange(effective_at,ends_at,'[)') @> statement_timestamp()`
	return s.read(ctx, scope, query, nil)
}

// TariffAtVersion 支持按已锁定版本查证，不回退到当前费率。
func (s *PostgresTariffs) TariffAtVersion(
	ctx context.Context, scope TariffScope, version string,
) (TariffVersion, error) {
	if !id(version) {
		return TariffVersion{}, ErrUnavailable
	}
	return s.read(ctx, scope, tariffColumns+` AND price_version=$3`, []any{version})
}

// read 只接受内部常量 SQL；作用域和值单独绑定，且多条命中视为数据异常。
func (s *PostgresTariffs) read(
	ctx context.Context, scope TariffScope, query string, extra []any,
) (TariffVersion, error) {
	if s == nil || s.db == nil || !id(scope.Tenant) || !id(scope.Environment) {
		return TariffVersion{}, ErrUnavailable
	}
	book := TariffVersion{Scope: scope}
	var raw []byte
	args := append([]any{scope.Tenant, scope.Environment}, extra...)
	rows, err := s.db.QueryContext(ctx, query+` LIMIT 2`, args...)
	if err != nil {
		return TariffVersion{}, ErrUnavailable
	}
	defer rows.Close()
	if !rows.Next() {
		return TariffVersion{}, ErrUnavailable
	}
	if rows.Scan(&book.Version, &book.Unit, &book.EffectiveAt, &book.EndsAt, &raw) != nil ||
		rows.Next() || rows.Err() != nil || len(raw) == 0 || len(raw) > 1<<20 {
		return TariffVersion{}, ErrUnavailable
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&book.Resources) != nil || d.Decode(new(any)) != io.EOF || !validTariffVersion(book) {
		return TariffVersion{}, ErrUnavailable
	}
	return book, nil
}

func validTariffVersion(b TariffVersion) bool {
	if !id(b.Scope.Tenant) || !id(b.Scope.Environment) || !id(b.Version) || !id(b.Unit) || len(b.Unit) > 32 ||
		b.EffectiveAt.IsZero() || !b.EndsAt.After(b.EffectiveAt) || len(b.Resources) == 0 || len(b.Resources) > 10000 {
		return false
	}
	seen := make(map[Fence]bool, len(b.Resources))
	for _, r := range b.Resources {
		if seen[r.Fence] || !r.valid() {
			return false
		}
		seen[r.Fence] = true
	}
	return true
}

// 保留任务域既有费率线规，不引入 Go 跨仓依赖。
var (
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	quoteUnits    = regexp.MustCompile(`^(0|[1-9][0-9]{0,15})(\.[0-9]{1,8})?$`)
)

type Ref struct {
	ID      string `json:"id"`
	Version string `json:"version_id"`
	Digest  string `json:"digest"`
}

type Fence struct {
	Resource   Ref    `json:"resource_ref"`
	Binding    string `json:"binding_id"`
	Generation int64  `json:"generation"`
}

type Rate struct {
	Units    string `json:"units"`
	Quantity int64  `json:"quantity"`
}

func id(s string) bool { return idPattern.MatchString(s) }

func (r Ref) valid() bool {
	return id(r.ID) && id(r.Version) && digestPattern.MatchString(r.Digest)
}

func (r ResourceTariff) valid() bool {
	// 配额关联的是具体发布代次；限制在 JSON 可安全表示的整数范围。
	if !r.Fence.Resource.valid() || !id(r.Fence.Binding) ||
		r.Fence.Generation < 1 || r.Fence.Generation > 9007199254740991 {
		return false
	}
	validRate := func(rate Rate) bool { return rate.Quantity > 0 && quoteUnits.MatchString(rate.Units) }
	switch {
	case r.Model != nil:
		return r.Call == nil && r.Tools == nil && !r.Free && validRate(r.Model.Input) && validRate(r.Model.Output)
	case r.Call != nil:
		return r.Tools == nil && !r.Free && validRate(*r.Call)
	case r.Tools != nil:
		if r.Free || len(r.Tools) == 0 || len(r.Tools) > 1000 {
			return false
		}
		for key, rate := range r.Tools {
			if !id(key) || !validRate(rate) {
				return false
			}
		}
		return true
	default:
		return r.Free
	}
}
