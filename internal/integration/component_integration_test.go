//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// runComponentEntry 在隔离两库与组件端口注入条件下复验固定链路；
// 组件级合成数据只登记为隔离证据，缺三 DSN 时精确阻塞，不冒充权威环境。
func runComponentEntry(t *testing.T) {
	fixture := newComponentFixture()
	server := httptest.NewServer(fixture.handler())
	defer server.Close()
	getenv := func(key string) string {
		if key == EnvComponentBaseURL {
			return server.URL
		}
		return os.Getenv(key)
	}
	ports := ComponentPorts{BaseURL: server.URL, Client: server.Client()}
	plan := ComponentPlanFromEnv(getenv, DefaultConfig())
	report := componentRunner(getenv, ports).Run(context.Background(), plan)
	raw, err := EncodeReport(report)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(string(raw))
	assertComponentEntry(t, report, string(raw), plan, fixture)
}

// assertComponentEntry 分阻塞与完成两种口径核验，均不得产出正式验收等级。
func assertComponentEntry(t *testing.T, report Report, raw string, plan Plan,
	fixture *componentFixture) {
	if strings.Contains(raw, EvidenceFormal) || strings.Contains(raw, "password") ||
		strings.Contains(raw, "postgres://") {
		t.Fatalf("report claims formal evidence or leaks credentials: %s", raw)
	}
	if len(report.Pending) != len(FormalConditions(envFixture(allEnvValues()))) {
		t.Fatalf("formal conditions not registered: %+v", report.Pending)
	}
	if !plan.Dependencies[0].Ready {
		if report.Status != StatusBlocked || report.Success || len(report.Steps) != 0 ||
			!blockedContains(report.Blocked, "isolated_postgres") {
			t.Fatalf("missing isolated postgres must block precisely: %+v", report)
		}
		return
	}
	if report.Status != StatusCompleted || !report.Success ||
		report.EvidenceLevel != EvidenceIsolated || report.Cleanup != StepPassed ||
		len(report.Steps) != len(DefaultSteps()) {
		t.Fatalf("component chain failed: %+v", report)
	}
	assertComponentSteps(t, report, plan, fixture)
}

// assertComponentSteps 核验请求号、调用号、断言、撤权复测、候选开关与收尾记录。
func assertComponentSteps(t *testing.T, report Report, plan Plan,
	fixture *componentFixture) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	for _, step := range report.Steps {
		if step.Name == StepCandidates {
			want := StepSkipped
			if plan.CandidatesEnabled {
				want = StepPassed
			}
			if step.Status != want {
				t.Fatalf("candidate step=%+v enabled=%v", step, plan.CandidatesEnabled)
			}
			continue
		}
		if step.RequestID == "" || len(step.Assertions) == 0 || step.Status != StepPassed {
			t.Fatalf("step=%+v", step)
		}
		if step.Name != StepRegister && step.InvocationID != "inv-"+report.ScopeID {
			t.Fatalf("invocation switched: %+v", step)
		}
	}
	probeCalls := 0
	if plan.CandidatesEnabled {
		probeCalls = 1
	}
	if fixture.calls[StepRetest] != 1 || fixture.calls[StepCleanup] != 1 ||
		fixture.calls[StepCandidates] != probeCalls ||
		fixture.revoked[report.ScopeID] {
		t.Fatalf("retest, cleanup or candidate record incomplete: %v", fixture.calls)
	}
}
