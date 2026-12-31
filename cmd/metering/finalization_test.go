package main

import (
	"context"
	"net/http"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 结算与释放的报文沿用 6 份评审 OpenAPI 的逐字段契约，不在组合根另造别名。
const (
	finalSettleBody = `{"receipt_ref":"receipt-1","actual_units":"10","unit":"TOKEN",` +
		`"price_version":"price-1","occurred_at":"2026-12-20T04:02:00Z"}`
	finalReleaseBody = `{}`
	finalSettleOp    = "usage.settle"
	finalReleaseOp   = "usage.release"
)

// noopMeter 只用于核对组合根的错误码与稳定回执映射，不产生账务事实。
type noopMeter struct{}

func (noopMeter) Tx(context.Context, application.Scope, func(application.Tx) error) error {
	return nil
}

func (noopMeter) View(context.Context, application.Scope, func(application.View) error) error {
	return nil
}

func finalCaller(action string) application.Caller {
	return application.Caller{Service: "adapter-1", Action: action,
		Tenant: "tenant-1", Environment: "prod"}
}

func finalHeaders() http.Header {
	headers := http.Header{}
	headers.Set(specconst.HeaderIdempotency, "abcdefghijklmnop")
	return headers
}

// 层间带码错误在结算与释放都收敛为同一登记码，不出现纯文本或字符串码。
func TestFinalizationServiceErrorCodeMapping(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"证据未完备", application.ErrEvidenceIncomplete, specconst.CodeConflict},
		{"账户冻结", application.ErrAccountFrozen, specconst.CodeConflict},
		{"同键异参", application.ErrReplayClash, specconst.CodeReplayClash},
		{"状态不自洽", application.ErrReservationInconsistent, specconst.CodeDependency},
		{"未知内部错误", context.Canceled, specconst.CodeDatabase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, tcOp := range []struct {
				name, action, body string
				settle             bool
			}{
				{"settle", finalSettleOp, finalSettleBody, true},
				{"release", finalReleaseOp, finalReleaseBody, false},
			} {
				service := releaseService(errorMeter{err: tc.err})
				if tcOp.settle {
					service = settlementService(errorMeter{err: tc.err})
				}
				result := service(context.Background(), finalCaller(tcOp.action),
					"inv-1", []byte(tcOp.body), finalHeaders())
				if result.Code != tc.want || result.Status != 0 || result.Data != nil {
					t.Fatalf("%s code=%d status=%d data=%v want=%d", tcOp.name,
						result.Code, result.Status, result.Data, tc.want)
				}
			}
		})
	}
}

// 成功出口只放行稳定业务回执；本域围栏引用由原调用派生，不来自请求体。
func TestFinalizationServiceStableReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, action, body, state, dispatch string
		settle                              bool
	}{
		{"结算回执", finalSettleOp, finalSettleBody, "SETTLED", "ADMITTED", true},
		{"释放回执", finalReleaseOp, finalReleaseBody, "RELEASED", "FENCED", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := releaseService(noopMeter{})
			if tc.settle {
				service = settlementService(noopMeter{})
			}
			result := service(context.Background(), finalCaller(tc.action),
				"inv-1", []byte(tc.body), finalHeaders())
			if result.Code != specconst.CodeSuccess || result.Status != specconst.StatusOK {
				t.Fatalf("code=%d status=%d", result.Code, result.Status)
			}
			data, ok := result.Data.(map[string]any)
			if !ok || data["state"] != tc.state || data["dispatch_state"] != tc.dispatch ||
				data["invocation_id"] != "inv-1" || data["evidence_conflict"] != false {
				t.Fatalf("data=%v", result.Data)
			}
			if !tc.settle && data["receipt_ref"] != application.LocalFenceRef("inv-1") {
				t.Fatalf("receipt_ref=%v", data["receipt_ref"])
			}
		})
	}
}
