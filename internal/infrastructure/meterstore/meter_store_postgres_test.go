package meterstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/dbconn"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"

	"github.com/jackc/pgx/v5/pgconn"
)

// 隔离 PostgreSQL 正／反例只作结构与运行时 SQL 自洽证据，不作门禁放行证据。
const (
	isoEnv         = "isolated-env"
	isoTenant      = "isolated-tenant"
	isoOtherTenant = "isolated-other-tenant"
	isoDigest      = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	isoStartsAt    = "2026-01-01T00:00:00Z"
	isoEndsAt      = "2027-01-01T00:00:00Z"
	isoOccurredAt  = "2026-06-01T00:00:00Z"
	isoExpiresAt   = "2026-06-01T00:01:00Z"
	isoPrice       = `{"unit":"amount","currency_code":"CNY"}`
)

const isoTruncate = `TRUNCATE meter.ledger, meter.invocation_resolution,
    meter.invocation_admissions, meter.invocation_scope, meter.invocations,
    meter.reservation_commands, meter.accounts`

const isoFixedPointSQL = `SELECT count(*) FILTER (WHERE delta = 100.00::numeric),
    count(DISTINCT trim_scale(delta)::text),
    (SELECT format_type(atttypid, atttypmod) FROM pg_attribute
      WHERE attrelid='meter.ledger'::regclass AND attname='delta')
    FROM meter.ledger WHERE environment_ref=$1 AND tenant_id=$2`

// 原地改账与删除历史账项都必须由 append-only 触发器拒绝。
const isoMutationSQL = `UPDATE meter.ledger SET delta=1
    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid`

const isoDeleteSQL = `DELETE FROM meter.ledger
    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid`

const isoLedgerCountSQL = `SELECT count(*) FROM meter.ledger
    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid`

// 固定测试标识由单字节重复派生，保证可复验且互不冲突。
func isoUUID(seed byte) string {
	p := strings.Repeat(fmt.Sprintf("%02x", seed), 16)
	return p[:8] + "-" + p[8:12] + "-" + p[12:16] + "-" + p[16:20] + "-" + p[20:]
}

// 打开隔离库并清空 7 张目标表；缺显式 DSN 即跳过，不加载或改写 DDL。
func isoStore(t *testing.T) (*sql.DB, *MeterStore, application.Scope) {
	t.Helper()
	dsn := os.Getenv("METERING_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set METERING_TEST_POSTGRES_DSN for the isolated meter schema test")
	}
	db, err := dbconn.OpenDB(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err = db.Exec(isoTruncate); err != nil {
		t.Fatal(err)
	}
	store, err := NewMeterStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return db, store, application.Scope{Tenant: isoTenant, Environment: isoEnv}
}

// 账户行按目标列构造；作用域组合键由事务上下文固定。
func isoAccount(id, limit string) AccountRow {
	return AccountRow{
		AccountID: id, SubjectKind: "personal", SubjectRef: "employee-1", RootRef: "root-1",
		Unit: "amount", Currency: "CNY", StartsAtUTC: isoStartsAt, EndsAtUTC: isoEndsAt,
		AbsoluteLimit: limit, ConfigRevision: 1, Enabled: true,
	}
}

// 调用行含两条状态轴与锁价快照；摘要满足目标 CHECK 约束。
func isoInvocation(id string) InvocationRow {
	return InvocationRow{
		InvocationID: id, ReservationID: isoUUID(0x40), DispatchID: "dispatch-" + id,
		EmployeeRef: "employee-1", OrganizationRef: "org-1", ProjectRef: "project-1",
		ModelRef: "model-1", ProviderRef: "provider-1", ResourceVersionRef: "resource-1",
		RequestDigest: isoDigest, LockedTariffVersion: "price-v1", PriceSnapshot: isoPrice,
		ReservationState: "RESERVED", AdmissionState: "NOT_ADMITTED",
		GrantExpiresAtUTC: isoExpiresAt, NextCheckAtUTC: isoExpiresAt, ReceiptRef: "",
	}
}

// 账项行只追加不原地修改；差额为定点十进制字符串。
func isoLedger(entry, account, invocation, event, delta, kind string) LedgerRow {
	return LedgerRow{
		LedgerEntryID: entry, AccountID: account, InvocationID: invocation,
		EntryKind: kind, EventKey: event, Delta: delta, Unit: "amount", Currency: "CNY",
		LockedTariffVersion: "price-v1", PriceSnapshotRef: "", EvidenceRef: "",
		OccurredAtUTC: isoOccurredAt,
	}
}

// 在同一本地事务内写入账户与调用，供后续正／反例共享。
func isoSeed(t *testing.T, store *MeterStore, scope application.Scope, account, invocation string) {
	t.Helper()
	ctx := context.Background()
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		if err := tx.InsertAccount(ctx, isoAccount(account, "100")); err != nil {
			return err
		}
		if err := tx.LockAccounts(ctx, []string{account}); err != nil {
			return err
		}
		return tx.InsertInvocation(ctx, isoInvocation(invocation))
	})
	if err != nil {
		t.Fatal(err)
	}
}

// 断言 SQLSTATE 与统一异常映射一致，避免只靠错误文字匹配。
func isoAssertPG(t *testing.T, err error, state string, code int) {
	t.Helper()
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		t.Fatalf("expected PostgreSQL error, got %v", err)
	}
	if pg.Code != state {
		t.Fatalf("SQLSTATE=%s want %s", pg.Code, state)
	}
	if got := MapDBError(err); got != code {
		t.Fatalf("mapped=%d want %d", got, code)
	}
}

func isoLedgerCount(t *testing.T, db *sql.DB, invocation string) int {
	t.Helper()
	var count int
	if err := db.QueryRow(isoLedgerCountSQL, isoEnv, isoTenant, invocation).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestMeterStoreIsolatedPostgres(t *testing.T) {
	cases := []struct {
		name string
		run  func(*testing.T, *sql.DB, *MeterStore, application.Scope)
	}{
		{"双 HOLD 被唯一索引拒绝", isoDoubleHold},
		{"重复事件键被唯一约束拒绝", isoDuplicateEventKey},
		{"append-only 触发器拒绝原地改账", isoAppendOnly},
		{"定点值按 numeric 等价且类型为 numeric(38,12)", isoFixedPoint},
		{"跨租户组合外键与账户锁被拒绝", isoCrossTenant},
		{"作用域命令与读回门禁", isoScopeGuards},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, store, scope := isoStore(t)
			tc.run(t, db, store, scope)
		})
	}
}

// 同调用每账户只允许一笔 HOLD，第二笔由目标唯一索引拒绝且整事务回滚。
func isoDoubleHold(t *testing.T, db *sql.DB, store *MeterStore, scope application.Scope) {
	ctx := context.Background()
	account, invocation := isoUUID(0x01), isoUUID(0x02)
	isoSeed(t, store, scope, account, invocation)
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		if err := tx.AppendLedger(ctx, isoLedger(isoUUID(0x03), account, invocation,
			"hold-1", "100", "HOLD")); err != nil {
			return err
		}
		return tx.AppendLedger(ctx, isoLedger(isoUUID(0x04), account, invocation,
			"hold-2", "100", "HOLD"))
	})
	isoAssertPG(t, err, pgUniqueViolation, specconst.CodeConflict)
	if count := isoLedgerCount(t, db, invocation); count != 0 {
		t.Fatalf("事务回滚后仍有 %d 笔账项", count)
	}
}

// 账户＋事件键唯一，冲正账项也不能复用既有事件键。
func isoDuplicateEventKey(t *testing.T, db *sql.DB, store *MeterStore, scope application.Scope) {
	ctx := context.Background()
	account, invocation := isoUUID(0x05), isoUUID(0x06)
	isoSeed(t, store, scope, account, invocation)
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		if err := tx.AppendLedger(ctx, isoLedger(isoUUID(0x07), account, invocation,
			"same-key", "100", "HOLD")); err != nil {
			return err
		}
		return tx.AppendLedger(ctx, isoLedger(isoUUID(0x08), account, invocation,
			"same-key", "1", "REVERSAL"))
	})
	isoAssertPG(t, err, pgUniqueViolation, specconst.CodeConflict)
	if count := isoLedgerCount(t, db, invocation); count != 0 {
		t.Fatalf("重复事件键后仍有 %d 笔账项", count)
	}
}

// UPDATE 与 DELETE 均被 deny_ledger_mutation() 拒绝，原账项保持一行。
func isoAppendOnly(t *testing.T, db *sql.DB, store *MeterStore, scope application.Scope) {
	ctx := context.Background()
	account, invocation := isoUUID(0x09), isoUUID(0x0a)
	isoSeed(t, store, scope, account, invocation)
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		return tx.AppendLedger(ctx, isoLedger(isoUUID(0x0b), account, invocation,
			"hold-1", "100", "HOLD"))
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{isoMutationSQL, isoDeleteSQL} {
		if _, err = db.Exec(statement, isoEnv, isoTenant, invocation); err == nil {
			t.Fatalf("append-only 触发器未拒绝 %s", statement)
		}
		var pg *pgconn.PgError
		if !errors.As(err, &pg) {
			t.Fatalf("expected PostgreSQL trigger error, got %v", err)
		}
		if got := MapDBError(err); got != specconst.CodeDatabase {
			t.Fatalf("mapped=%d want %d", got, specconst.CodeDatabase)
		}
	}
	if count := isoLedgerCount(t, db, invocation); count != 1 {
		t.Fatalf("原地改账后账项数=%d want 1", count)
	}
}

// 100 与 100.00 按 numeric(38,12) 定点等价，不以字符串或浮点比较裁决。
func isoFixedPoint(t *testing.T, db *sql.DB, store *MeterStore, scope application.Scope) {
	ctx := context.Background()
	accountA, accountB, invocation := isoUUID(0x11), isoUUID(0x12), isoUUID(0x13)
	rowB := isoAccount(accountB, "100.00")
	rowB.SubjectRef = "employee-2"
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		if err := tx.InsertAccount(ctx, isoAccount(accountA, "100")); err != nil {
			return err
		}
		if err := tx.InsertAccount(ctx, rowB); err != nil {
			return err
		}
		if err := tx.LockAccounts(ctx, []string{accountA, accountB}); err != nil {
			return err
		}
		if err := tx.InsertInvocation(ctx, isoInvocation(invocation)); err != nil {
			return err
		}
		if err := tx.AppendLedger(ctx, isoLedger(isoUUID(0x14), accountA, invocation,
			"hold-a", "100", "HOLD")); err != nil {
			return err
		}
		return tx.AppendLedger(ctx, isoLedger(isoUUID(0x15), accountB, invocation,
			"hold-b", "100.00", "HOLD"))
	})
	if err != nil {
		t.Fatal(err)
	}
	var equal, distinct int
	var columnType string
	if err = db.QueryRow(isoFixedPointSQL, isoEnv, isoTenant).Scan(&equal, &distinct, &columnType); err != nil {
		t.Fatal(err)
	}
	if equal != 2 || distinct != 1 || columnType != "numeric(38,12)" {
		t.Fatalf("equivalent=%d distinct=%d type=%s", equal, distinct, columnType)
	}
}

// 作用域组合外键与账户锁均拒绝跨租户引用，不产生第二份账务事实。
func isoCrossTenant(t *testing.T, db *sql.DB, store *MeterStore, scope application.Scope) {
	ctx := context.Background()
	account, invocation := isoUUID(0x16), isoUUID(0x17)
	isoSeed(t, store, scope, account, invocation)
	other := application.Scope{Tenant: isoOtherTenant, Environment: isoEnv}
	err := store.Tx(ctx, other, func(tx *MeterTx) error {
		if err := tx.LockAccounts(ctx, []string{account}); err == nil {
			return errors.New("cross-tenant account lock unexpectedly succeeded")
		}
		return tx.AppendLedger(ctx, isoLedger(isoUUID(0x18), account, invocation,
			"hold-1", "100", "HOLD"))
	})
	isoAssertPG(t, err, pgForeignKeyViolation, specconst.CodeNotFound)
	if count := isoLedgerCount(t, db, invocation); count != 0 {
		t.Fatalf("跨租户写入后仍有 %d 笔账项", count)
	}
}

// 空作用域即拒绝启动事务；原键只在租户＋环境＋调用方＋操作域内查回。
func isoScopeGuards(t *testing.T, _ *sql.DB, store *MeterStore, scope application.Scope) {
	ctx := context.Background()
	if err := store.Tx(ctx, application.Scope{}, func(*MeterTx) error { return nil }); err == nil {
		t.Fatal("empty trusted scope unexpectedly accepted")
	}
	cmd := CommandRow{
		CallerRef: "gateway-1", OperationKind: "admit", IdempotencyKey: "key-1",
		RequestDigest: isoDigest, HTTPStatus: 200, ReceiptStatus: "GRANTED",
	}
	cmd.CommandID = CommandID(scope, cmd.CallerRef, cmd.OperationKind, cmd.IdempotencyKey)
	if err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		return tx.SaveCommand(ctx, cmd)
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.View(ctx, scope, func(tx *MeterTx) error {
		_, found, err := tx.Command(ctx, cmd)
		if err != nil || !found {
			return fmt.Errorf("原键未查回: found=%v err=%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	other := application.Scope{Tenant: isoOtherTenant, Environment: isoEnv}
	if err := store.View(ctx, other, func(tx *MeterTx) error {
		_, found, err := tx.Command(ctx, cmd)
		if err != nil || found {
			return fmt.Errorf("跨租户原键被命中: found=%v err=%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
