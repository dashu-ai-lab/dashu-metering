package tariffstore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/dbconn"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// 隔离费率库夹具只加载同一份 database/task_tariff/schema.sql，不改 DDL 正文。
const (
	tariffScopeA = "tenant-a|env-a|model-a"
	tariffScopeB = "tenant-a|env-b|model-a"
	tariffActive = "v-current"
	tariffOld    = "v-archived"
	tariffDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

const tariffTruncate = `TRUNCATE task_tariff.versions`

const tariffInsert = `INSERT INTO task_tariff.versions
    (version_id, resource_scope, model_ref, provider_ref, effective_at, ends_at,
     currency_code, unit, rate_items, minimum_billable_unit, precision_scale,
     rounding_mode, rounding_at, version_digest, version_status)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10,$11,$12,$13,$14,$15)`

const tariffOverlap = tariffInsert

const tariffRewrite = `UPDATE task_tariff.versions SET unit='changed' WHERE version_id=$1`

const tariffReaderTruncate = `TRUNCATE task_tariff.versions`

// 评审稿 DDL 的 deny_version_mutation() 使用默认 P0001；任务 3.3 的 55000 口径与 DDL 冲突，
// 此处只记录目标结构的实际证据，不改 DDL 正文、不伪造 55000 通过输出。
const tariffTriggerState = "P0001"

const tariffInsufficientPrivilege = "42501"

const tariffExclusionViolation = "23P01"

func tariffVersion(id, scope, starts, ends string) TariffVersion {
	return TariffVersion{
		VersionID: id, ResourceScope: scope, ModelRef: "model-1", ProviderRef: "provider-1",
		EffectiveAtUTC: starts, EndsAtUTC: ends, CurrencyCode: "CNY", Unit: "amount",
		RateItems: `{"input":{"units":"1","quantity":1}}`, MinimumBillableUnit: "0.01",
		PrecisionScale: 2, RoundingMode: "HALF_UP", RoundingAt: "SETTLE",
		VersionDigest: tariffDigest, VersionStatus: "ACTIVE",
	}
}

func tariffWrite(ctx context.Context, owner *sql.DB, v TariffVersion) error {
	_, err := owner.ExecContext(ctx, tariffInsert, v.VersionID, v.ResourceScope, v.ModelRef,
		v.ProviderRef, v.EffectiveAtUTC, v.EndsAtUTC, v.CurrencyCode, v.Unit,
		v.RateItems, v.MinimumBillableUnit, v.PrecisionScale, v.RoundingMode,
		v.RoundingAt, v.VersionDigest, v.VersionStatus)
	return err
}

// 隔离入口要求显式 owner／reader DSN；缺项即跳过，不执行正式空库初始化或角色重授。
func tariffFixture(t *testing.T) (*sql.DB, *sql.DB, *TariffStore, context.Context) {
	t.Helper()
	ownerDSN, readerDSN := os.Getenv("TARIFF_TEST_OWNER_DSN"), os.Getenv("TARIFF_TEST_READER_DSN")
	if ownerDSN == "" || readerDSN == "" {
		t.Skip("set TARIFF_TEST_OWNER_DSN and TARIFF_TEST_READER_DSN for the isolated tariff schema")
	}
	owner, err := sql.Open("pgx", ownerDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	reader, err := dbconn.OpenDB(readerDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	if _, err = owner.Exec(tariffTruncate); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err = CheckTariffReadRole(ctx, owner); !errors.Is(err, dbconn.ErrRoleNotMinimal) {
		t.Fatalf("owner role must be rejected: %v", err)
	}
	store, err := NewTariffStore(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []TariffVersion{
		tariffVersion(tariffOld, tariffScopeA, "2025-01-01T00:00:00Z", "2026-01-01T00:00:00Z"),
		tariffVersion(tariffActive, tariffScopeA, "2026-01-01T00:00:00Z", "2027-01-01T00:00:00Z"),
		tariffVersion("v-other-scope", tariffScopeB, "2026-01-01T00:00:00Z", "2027-01-01T00:00:00Z"),
	} {
		if err = tariffWrite(ctx, owner, row); err != nil {
			t.Fatal(err)
		}
	}
	return owner, reader, store, ctx
}

func TestTariffStoreIsolatedPostgres(t *testing.T) {
	owner, reader, store, ctx := tariffFixture(t)
	t.Run("当前／历史／缺版本／错环境", func(t *testing.T) { tariffReadCases(t, ctx, store) })
	t.Run("时段重叠反例", func(t *testing.T) { tariffOverlapCase(t, ctx, owner) })
	t.Run("禁改触发器与最小角色", func(t *testing.T) {
		tariffMutationCases(t, ctx, owner, reader)
	})
}

// 16 字段映射按权威窗口与锁版查证；缺版本、错作用域一律失败关闭。
func tariffReadCases(t *testing.T, ctx context.Context, store *TariffStore) {
	cases := []struct {
		name, version, scope, want string
		wantErr                    bool
	}{
		{"current", "", tariffScopeA, tariffActive, false},
		{"historical", tariffOld, tariffScopeA, tariffOld, false},
		{"missing version", "v-absent", tariffScopeA, "", true},
		{"wrong environment", "", tariffScopeB, "v-other-scope", false},
		{"unknown scope", "", "tenant-a|env-c|model-a", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got TariffVersion
			var err error
			if tc.version == "" {
				got, err = store.CurrentTariff(ctx, tc.scope)
			} else {
				got, err = store.TariffAtVersion(ctx, tc.version, tc.scope)
			}
			if (err != nil) != tc.wantErr || got.VersionID != tc.want {
				t.Fatalf("version=%q err=%v", got.VersionID, err)
			}
			if err == nil && (got.PrecisionScale != 2 || got.RoundingAt != "SETTLE" ||
				got.MinimumBillableUnit == "" || got.CreatedAtUTC == "") {
				t.Fatalf("16 字段投影不完整: %+v", got)
			}
		})
	}
}

// 同一 resource_scope 的左闭右开窗口重叠由 btree_gist 排除约束拒绝。
func tariffOverlapCase(t *testing.T, ctx context.Context, owner *sql.DB) {
	row := tariffVersion("v-overlap", tariffScopeA, "2026-06-01T00:00:00Z", "2026-07-01T00:00:00Z")
	err := tariffWrite(ctx, owner, row)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != tariffExclusionViolation {
		t.Fatalf("want SQLSTATE %s, got %v", tariffExclusionViolation, err)
	}
	_ = tariffOverlap
}

// owner UPDATE 由 append-only 触发器拒绝；reader TRUNCATE 由最小角色拒绝。
func tariffMutationCases(t *testing.T, ctx context.Context, owner, reader *sql.DB) {
	cases := []struct {
		name, query, state string
		db                 *sql.DB
		args               []any
	}{
		{"owner cannot rewrite history", tariffRewrite, tariffTriggerState, owner, []any{tariffActive}},
		{"reader cannot truncate", tariffReaderTruncate, tariffInsufficientPrivilege, reader, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.db.ExecContext(ctx, tc.query, tc.args...)
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != tc.state {
				t.Fatalf("want SQLSTATE %s, got %v", tc.state, err)
			}
		})
	}
}

func TestValidRateItemsFenceDedup(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      bool
	}{
		{"single fence", `{"input":{"units":"1"}}`, true},
		{"duplicate fence", `{"input":{},"input":{}}`, false},
		{"empty fence", `{"":{}}`, false},
		{"empty object", `{}`, false},
		{"array", `[]`, false},
		{"trailing payload", `{"input":{}} {"extra":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validRateItems(tc.raw); got != tc.want {
				t.Fatalf("validRateItems=%v want %v", got, tc.want)
			}
		})
	}
}
