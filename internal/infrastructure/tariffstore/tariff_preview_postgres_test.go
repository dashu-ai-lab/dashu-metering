package tariffstore

import (
	"errors"
	"os"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
)

func TestTariffPreviewCurrentAndConflict(t *testing.T) {
	ownerDSN, readerDSN := os.Getenv("TARIFF_TEST_OWNER_DSN"), os.Getenv("TARIFF_TEST_READER_DSN")
	if ownerDSN == "" || readerDSN == "" {
		t.Skip("set tariff isolation DSNs for the current tariff preview")
	}
	owner, reader, store, ctx := tariffFixture(t)
	preview, err := NewTariffPreview(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	scope := application.Scope{Tenant: "tenant-a", Environment: "env-a"}
	got, err := preview.Current(ctx, scope)
	if err != nil || got.VersionID != tariffActive || got.Unit != "amount" ||
		got.EffectiveAtUTC == "" || got.EndsAtUTC == "" || got.ReadAtUTC == "" {
		t.Fatalf("preview=%+v err=%v", got, err)
	}
	// 权威读取时点必须落在 effective_at ≤ 读取时点 < ends_at 的左闭右开窗口内。
	version, err := store.CurrentTariff(ctx, tariffScopeA)
	if err != nil || !validTariffWindow(version, got.ReadAtUTC) {
		t.Fatalf("window=%+v readAt=%s err=%v", version, got.ReadAtUTC, err)
	}
	t.Run("unknown scope fails closed", func(t *testing.T) {
		_, err := preview.Current(ctx, application.Scope{Tenant: "tenant-a", Environment: "env-c"})
		if !errors.Is(err, application.ErrTariffUnavailable) {
			t.Fatalf("want unavailable, got %v", err)
		}
	})
	// 同一租户环境下价格不同的两个有效围栏也判冲突，不挑最新、不选最便宜。
	conflict := tariffVersion("v-conflict", "tenant-a|env-a|model-b",
		"2026-01-01T00:00:00Z", "2027-01-01T00:00:00Z")
	conflict.RateItems = `{"input":{"units":"0.01","quantity":1}}`
	if err = tariffWrite(ctx, owner, conflict); err != nil {
		t.Fatal(err)
	}
	t.Run("fence or window conflict", func(t *testing.T) {
		_, err := preview.Current(ctx, scope)
		if !errors.Is(err, application.ErrTariffConflict) {
			t.Fatalf("want conflict, got %v", err)
		}
	})
	if _, err = owner.ExecContext(ctx, tariffTruncate); err != nil {
		t.Fatal(err)
	}
	t.Run("no cached fallback", func(t *testing.T) {
		_, err := preview.Current(ctx, scope)
		if !errors.Is(err, application.ErrTariffUnavailable) {
			t.Fatalf("want unavailable, got %v", err)
		}
	})
}

// 权威读取时点之前生效的费率版本不得回退选用；append-only 版本只由夹具重建。
func TestTariffPreviewFutureWindowExcluded(t *testing.T) {
	ownerDSN, readerDSN := os.Getenv("TARIFF_TEST_OWNER_DSN"), os.Getenv("TARIFF_TEST_READER_DSN")
	if ownerDSN == "" || readerDSN == "" {
		t.Skip("set tariff isolation DSNs for the future-window case")
	}
	owner, reader, _, ctx := tariffFixture(t)
	preview, err := NewTariffPreview(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = owner.ExecContext(ctx, tariffTruncate); err != nil {
		t.Fatal(err)
	}
	future := tariffVersion("v-future", "tenant-a|env-a|model-future",
		"2099-01-01T00:00:00Z", "2100-01-01T00:00:00Z")
	future.RateItems = `{"input":{"units":"9","quantity":9}}`
	if err = tariffWrite(ctx, owner, future); err != nil {
		t.Fatal(err)
	}
	_, err = preview.Current(ctx, application.Scope{Tenant: "tenant-a", Environment: "env-a"})
	if !errors.Is(err, application.ErrTariffUnavailable) {
		t.Fatalf("future version must not be used: %v", err)
	}
}
