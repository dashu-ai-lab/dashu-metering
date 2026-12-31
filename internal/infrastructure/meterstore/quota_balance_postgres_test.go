package meterstore

import (
	"context"
	"testing"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 隔离库正／反例只作运行时 SQL 自洽证据，不作门禁放行或真实联验证据。
const quotaLedgerCountSQL = `SELECT count(*) FROM meter.ledger
    WHERE environment_ref=$1 AND tenant_id=$2 AND account_id=$3::uuid`

func TestQuotaBalanceIsolatedProjection(t *testing.T) {
	db, store, scope := isoStore(t)
	ctx := context.Background()
	account, invocation := isoUUID(0x71), isoUUID(0x72)
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		if err := tx.InsertAccount(ctx, isoAccount(account, "100")); err != nil {
			return err
		}
		if err := tx.InsertInvocation(ctx, isoInvocation(invocation)); err != nil {
			return err
		}
		if err := tx.AppendLedger(ctx, isoLedger(isoUUID(0x73), account, invocation,
			"quota-hold", "80", domain.LedgerHold)); err != nil {
			return err
		}
		return tx.AppendLedger(ctx, isoLedger(isoUUID(0x74), account, invocation,
			"quota-settle", "50", domain.LedgerSettle))
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := NewQuotaBalance(db)
	if err != nil {
		t.Fatal(err)
	}
	facts, found, err := view.Balance(ctx, scope, account)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if !domain.EqualDecimal(facts.Limit, "100") || !domain.EqualDecimal(facts.Settled, "50") ||
		!domain.EqualDecimal(facts.Reserved, "80") || facts.Unit != "amount" ||
		facts.AccountID != account || facts.ConfigRevision != "1" {
		t.Fatalf("facts=%+v", facts)
	}
	balance, err := application.ReadQuotaBalance(ctx, view, scope, account)
	if err != nil {
		t.Fatal(err)
	}
	// as_of 只说明本次读取水位，两次读取应各自取权威时点而不被伪造或复用。
	if _, err = time.Parse(time.RFC3339Nano, balance.AsOfUTC); err != nil {
		t.Fatalf("as_of=%s err=%v", balance.AsOfUTC, err)
	}
	if balance.Remaining != "0" || balance.AsOfUTC == "" ||
		!domain.EqualDecimal(balance.Settled, "50") ||
		!domain.EqualDecimal(balance.Reserved, "80") {
		t.Fatalf("balance=%+v facts=%+v", balance, facts)
	}
	var rows int
	if err = db.QueryRowContext(ctx, quotaLedgerCountSQL,
		scope.Environment, scope.Tenant, account).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("ledger rows=%d err=%v want=2 (read must not write)", rows, err)
	}
}

func TestQuotaBalanceIsolationNegativeCases(t *testing.T) {
	db, store, scope := isoStore(t)
	ctx := context.Background()
	account := isoUUID(0x75)
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		return tx.InsertAccount(ctx, isoAccount(account, "100"))
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := NewQuotaBalance(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		scope    application.Scope
		id       string
		wantCode int
	}{
		{"other tenant", application.Scope{Tenant: isoOtherTenant, Environment: isoEnv},
			account, specconst.CodeNotFound},
		{"other environment", application.Scope{Tenant: isoTenant, Environment: "other-env"},
			account, specconst.CodeNotFound},
		{"unknown account", scope, isoUUID(0x76), specconst.CodeNotFound},
		{"non uuid identifier", scope, "bad/id", specconst.CodeBadValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, found, err := view.Balance(ctx, tc.scope, tc.id)
			if err != nil || found {
				t.Fatalf("found=%v err=%v want not found", found, err)
			}
			_, err = application.ReadQuotaBalance(ctx, view, tc.scope, tc.id)
			if err == nil {
				t.Fatal("invisible account must fail closed")
			}
			code, _ := application.Describe(err)
			if code != tc.wantCode {
				t.Fatalf("code=%d want=%d", code, tc.wantCode)
			}
		})
	}
	_, err = NewQuotaBalance(nil)
	if err == nil {
		t.Fatal("nil connection must be rejected")
	}
}
