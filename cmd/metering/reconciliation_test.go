package main

import (
	"context"
	"net/http"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

const reconcileBody = `{"reason":"供应端迟到回执核对"}`

// recStore 只提供只读投影；写事务不在组合根映射用例中产生账务事实。
type recStore struct {
	view    application.ReservationView
	command *application.Receipt
}

func (s recStore) Tx(context.Context, application.Scope, func(application.Tx) error) error {
	return nil
}

func (s recStore) View(_ context.Context, _ application.Scope,
	fn func(application.View) error) error {
	return fn(recView{store: s})
}

type recView struct{ store recStore }

func (v recView) Reservation(context.Context, string) (application.ReservationView, bool, error) {
	return v.store.view, true, nil
}

func (v recView) Accounts(context.Context, string) ([]application.AccountHit, error) {
	return nil, nil
}

func (v recView) Command(context.Context, application.CommandKey,
	string) (application.Receipt, bool, error) {
	if v.store.command == nil {
		return application.Receipt{}, false, nil
	}
	return *v.store.command, true, nil
}

// recDueScanner 按权威时点给出到点调用标识，不携带请求体自报时间。
type recDueScanner struct{ ids []string }

func (s recDueScanner) Due(context.Context, application.Scope, string) ([]string, error) {
	return s.ids, nil
}

func recCaller() application.Caller {
	return application.Caller{Service: "adapter-1", Action: "usage.reconcile",
		Tenant: "tenant-1", Environment: "prod"}
}

// 未到点退避、同键重放与证据入口未装配分别落到 200 RECONCILING 与 503003。
func TestReconciliationServiceMapping(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ids     []string
		command *application.Receipt
		want    int
	}{
		{"未到点退避", nil, nil, specconst.CodeSuccess},
		{"同键重放回原快照", []string{"inv-1"}, &application.Receipt{
			StatusCode: specconst.StatusOK,
			Digest: application.CanonicalDigest("usage.reconcile", "inv-1",
				[]byte(reconcileBody))}, specconst.CodeSuccess},
		{"证据入口未装配", []string{"inv-1"}, nil, specconst.CodeDependency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := recStore{view: application.ReservationView{InvocationID: "inv-1",
				State: domain.StateReserved, DispatchState: domain.DispatchAdmitted,
				BoundUnits: "10", HeldUnits: "10", NextCheckAtUTC: "2026-12-30T00:00:00Z"},
				command: tc.command}
			result := reconciliationService(store, recDueScanner{ids: tc.ids})(
				context.Background(), recCaller(), "inv-1", []byte(reconcileBody),
				finalHeaders())
			if tc.want == specconst.CodeDependency {
				if result.Code != tc.want || result.Status != 0 || result.Data != nil {
					t.Fatalf("code=%d status=%d data=%v", result.Code, result.Status, result.Data)
				}
				return
			}
			if result.Code != specconst.CodeSuccess || result.Status != specconst.StatusOK {
				t.Fatalf("code=%d status=%d", result.Code, result.Status)
			}
			data, ok := result.Data.(map[string]any)
			if !ok || data["state"] != domain.StateReconciling ||
				data["evidence_conflict"] != false {
				t.Fatalf("data=%v", result.Data)
			}
		})
	}
}

// 缺少可信作用域或原幂等键时不进入对账用例，也不产生证据调用。
func TestReconciliationServiceRejectsBadContext(t *testing.T) {
	headers := http.Header{}
	result := reconciliationService(recStore{}, recDueScanner{})(context.Background(),
		application.Caller{Action: "usage.reconcile"}, "inv-1", []byte(reconcileBody), headers)
	if result.Code != specconst.CodeBadValue || result.Data != nil {
		t.Fatalf("code=%d data=%v", result.Code, result.Data)
	}
}
