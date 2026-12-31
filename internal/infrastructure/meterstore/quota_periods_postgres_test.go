package meterstore

import (
	"context"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
)

// 周期重叠只在隔离库核对目标列与 UTC 左闭右开语义，不作门禁放行证据。
func quotaWindow(scope, subject, start, end string) application.QuotaWindow {
	return application.QuotaWindow{ScopeRef: scope, SubjectRef: subject, Unit: "amount",
		StartsAtUTC: start, EndsAtUTC: end}
}

func TestQuotaPeriodsOverlap(t *testing.T) {
	db, store, scope := isoStore(t)
	ctx := context.Background()
	account := isoUUID(0x77)
	if err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		return tx.InsertAccount(ctx, isoAccount(account, "100"))
	}); err != nil {
		t.Fatal(err)
	}
	periods, err := NewQuotaPeriods(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		target application.Scope
		window application.QuotaWindow
		want   bool
	}{
		{"fully inside", scope, quotaWindow("root-1", "employee-1",
			"2026-06-01T00:00:00Z", "2026-07-01T00:00:00Z"), true},
		{"touching start", scope, quotaWindow("root-1", "employee-1",
			"2025-12-01T00:00:00Z", isoStartsAt), false},
		{"touching end", scope, quotaWindow("root-1", "employee-1",
			isoEndsAt, "2027-02-01T00:00:00Z"), false},
		{"partial overlap", scope, quotaWindow("root-1", "employee-1",
			"2026-12-01T00:00:00Z", "2027-02-01T00:00:00Z"), true},
		{"other subject", scope, quotaWindow("root-1", "employee-2",
			"2026-06-01T00:00:00Z", "2026-07-01T00:00:00Z"), false},
		{"other scope", scope, quotaWindow("root-2", "employee-1",
			"2026-06-01T00:00:00Z", "2026-07-01T00:00:00Z"), false},
		{"other tenant", application.Scope{Tenant: isoOtherTenant, Environment: isoEnv},
			quotaWindow("root-1", "employee-1", "2026-06-01T00:00:00Z", "2026-07-01T00:00:00Z"),
			false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := periods.Overlapping(ctx, tc.target, tc.window)
			if err != nil || got != tc.want {
				t.Fatalf("overlap=%v err=%v want=%v", got, err, tc.want)
			}
		})
	}
}

func TestQuotaPeriodsInvalidWindow(t *testing.T) {
	db, _, scope := isoStore(t)
	periods, err := NewQuotaPeriods(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, window := range []application.QuotaWindow{
		quotaWindow("root-1", "employee-1", "unknown", isoEndsAt),
		quotaWindow("root-1", "employee-1", isoStartsAt, "unknown"),
		quotaWindow("", "employee-1", isoStartsAt, isoEndsAt),
	} {
		if _, err = periods.Overlapping(context.Background(), scope, window); err == nil {
			t.Fatalf("invalid window must fail closed: %+v", window)
		}
	}
	if _, err = NewQuotaPeriods(nil); err == nil {
		t.Fatal("nil connection must be rejected")
	}
}
