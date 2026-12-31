package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

type quotaFakeBudget struct{}

func (quotaFakeBudget) Coverage(context.Context, application.Scope,
	application.BudgetCheck) (string, error) {
	return application.BudgetUnknown, nil
}

type quotaFakeTariff struct{}

func (quotaFakeTariff) Current(context.Context,
	application.Scope) (application.TariffPreview, error) {
	return application.TariffPreview{}, nil
}

// 5 项额度路由必须由组合根逐项注册，且静态受众分流与评审稿一致。
func TestRegisterQuotaBindsFiveRoutes(t *testing.T) {
	want := map[string]string{
		"listQuotaAccounts":      specconst.AudienceQuota,
		"getQuotaBalance":        specconst.AudienceRead,
		"requestQuotaChange":     specconst.AudienceQuota,
		"fulfillQuotaChange":     specconst.AudienceQuota,
		"readQuotaChangeReceipt": specconst.AudienceQuota,
	}
	handlers := make(map[string]http.HandlerFunc)
	registerQuota(handlers, dependencies{quota: &transport.QuotaHandlers{}})
	if len(handlers) != len(quotaOperations) || len(quotaOperations) != len(want) {
		t.Fatalf("handlers=%d operations=%d", len(handlers), len(quotaOperations))
	}
	for id, audience := range want {
		op, ok := transport.Lookup(id)
		if !ok || op.Audience != audience || handlers[id] == nil {
			t.Fatalf("op=%+v ok=%v handler=%v want audience=%s", op, ok, handlers[id] != nil, audience)
		}
	}
}

// 18 项目录全部落地后组合根可完整装配；缺任一组仍按 fail-closed 精确列出缺项。
func TestAssembleCompletesWithUsageHandlers(t *testing.T) {
	deps := dependencies{budget: quotaFakeBudget{}, tariff: quotaFakeTariff{},
		admission: &transport.AdmissionHandlers{}, quota: &transport.QuotaHandlers{},
		usage: usageHandlers(nil, nil)}
	handlers, err := assemble(deps)
	if err != nil || len(handlers) != 18 {
		t.Fatalf("handlers=%d err=%v want=18", len(handlers), err)
	}
	for _, id := range usageOperations {
		if handlers[id] == nil {
			t.Fatalf("usage operation %s not registered", id)
		}
	}
	deps.usage = nil
	_, err = assemble(deps)
	if err == nil {
		t.Fatal("incomplete assembly must be rejected")
	}
	for _, id := range usageOperations {
		if !strings.Contains(err.Error(), id) {
			t.Fatalf("missing operation %s not reported: %v", id, err)
		}
	}
	for _, id := range quotaOperations {
		if strings.Contains(err.Error(), id) {
			t.Fatalf("quota operation %s must not be reported missing", id)
		}
	}
}
