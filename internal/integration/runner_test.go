package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

type fakeRegistry struct {
	calls   int
	created map[string]bool
	outcome Outcome
}

func (f *fakeRegistry) Register(_ context.Context, plan Plan) Outcome {
	f.calls++
	if f.created == nil {
		f.created = make(map[string]bool)
	}
	// 可重入：同一 ScopeID 只回读已注册对象，不无条件重复创建。
	f.created[plan.ScopeID] = true
	out := f.outcome
	if out.RequestID == "" {
		out.RequestID = "req-register"
	}
	if len(out.Assertions) == 0 {
		out.Assertions = []Assertion{{Name: "registered", Expected: "ok",
			Actual: "ok", Passed: true}}
	}
	return out
}

type fakeFlow struct {
	calls   []string
	outcome map[string]Outcome
}

func (f *fakeFlow) Execute(_ context.Context, _ Plan, step string) Outcome {
	f.calls = append(f.calls, step)
	if out, ok := f.outcome[step]; ok {
		return out
	}
	return defaultOutcome(step)
}

type fakeCandidates struct {
	calls   int
	outcome Outcome
}

func (f *fakeCandidates) Probe(context.Context, Plan) Outcome {
	f.calls++
	return f.outcome
}

func defaultOutcome(step string) Outcome {
	return Outcome{RequestID: "req-" + step, InvocationID: "inv-1", Actual: "ok",
		Assertions: []Assertion{{Name: step, Expected: "ok", Actual: "ok", Passed: true}}}
}

func readyDeps() []Dependency {
	return []Dependency{{Name: "isolated_postgres", Source: "DSN",
		Condition: "隔离两库就绪", Ready: true},
		{Name: "external_authorization", Source: "AUTHZ",
			Condition: "外部授权就绪", Ready: true}}
}

func readyPlan() Plan {
	return Plan{ChangeID: "dashu-metering-dev", Environment: "isolated",
		CandidateVersion: "candidate-1", ScopeID: "isolated-8-3",
		Dependencies: readyDeps(), Steps: DefaultSteps()}
}

func readyPorts() (*fakeRegistry, *fakeFlow, *fakeCandidates) {
	return &fakeRegistry{}, &fakeFlow{}, &fakeCandidates{outcome: Outcome{
		RequestID: "req-candidates", Code: specconst.CodeDependency, Actual: "503003",
		Assertions: []Assertion{{Name: "only_domain_fact_or_dependency",
			Expected: "503003", Actual: "503003", Passed: true}}}}
}

// 依赖或权威入口缺失时精确阻塞，不进入注册与业务链路、不伪造成功。
func TestRunnerBlocksOnMissingDependencies(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutate    func(*Plan)
		ports     bool
		wantGaps  []string
		wantLevel string
		wantCalls int
	}{
		{"missing external deps", func(p *Plan) { p.Dependencies[1].Ready = false },
			true, []string{"external_authorization"}, EvidenceComponent, 0},
		{"missing dsn", func(p *Plan) { p.Dependencies[0].Ready = false },
			true, []string{"isolated_postgres"}, EvidenceComponent, 0},
		{"missing ports", func(*Plan) {}, false,
			[]string{"registry_port", "flow_port", "candidate_port"}, EvidenceComponent, 0},
		{"invalid scope", func(p *Plan) { p.ScopeID = "bad/id" },
			true, []string{"plan"}, EvidenceSimulated, 0},
		{"missing change id", func(p *Plan) { p.ChangeID = "" },
			true, []string{"plan"}, EvidenceSimulated, 0},
		{"empty steps", func(p *Plan) { p.Steps = nil },
			true, []string{"plan"}, EvidenceSimulated, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := readyPlan()
			tc.mutate(&plan)
			registry, flow, candidates := readyPorts()
			runner := &Runner{}
			if tc.ports {
				runner = &Runner{Registry: registry, Flow: flow, Candidates: candidates}
			}
			report := runner.Run(context.Background(), plan)
			if report.Status != StatusBlocked || report.Success ||
				report.EvidenceLevel != tc.wantLevel || registry.calls != tc.wantCalls ||
				len(flow.calls) != 0 || candidates.calls != 0 {
				t.Fatalf("report=%+v registry=%d flow=%v", report, registry.calls, flow.calls)
			}
			for _, name := range tc.wantGaps {
				if !blockedContains(report.Blocked, name) {
					t.Fatalf("missing precise blockage %s: %+v", name, report.Blocked)
				}
			}
			if len(report.Steps) != 0 || report.Cleanup != StepSkipped {
				t.Fatalf("blocked run must not produce steps: %+v", report)
			}
		})
	}
}

func blockedContains(items []Dependency, name string) bool {
	for _, item := range items {
		if item.Name == name && item.Condition != "" {
			return true
		}
	}
	return false
}

// 依赖与端口齐备时按固定顺序贯穿同一调用对象，并记录请求号、调用号与断言。
func TestRunnerExecutesChainOnSameObject(t *testing.T) {
	registry, flow, candidates := readyPorts()
	runner := &Runner{Registry: registry, Flow: flow, Candidates: candidates}
	report := runner.Run(context.Background(), readyPlan())
	if report.Status != StatusCompleted || !report.Success ||
		report.EvidenceLevel != EvidenceIsolated || report.Cleanup != StepPassed {
		t.Fatalf("report=%+v", report)
	}
	if len(report.Steps) != len(DefaultSteps()) || registry.calls != 1 ||
		len(flow.calls) != len(DefaultSteps())-2 {
		t.Fatalf("steps=%d registry=%d flow=%v", len(report.Steps), registry.calls, flow.calls)
	}
	for _, step := range report.Steps {
		if step.Name == StepCandidates || step.Name == StepRegister {
			continue
		}
		if step.InvocationID != "inv-1" || step.RequestID == "" ||
			len(step.Assertions) == 0 || step.Status != StepPassed {
			t.Fatalf("step=%+v", step)
		}
	}
	// 已完成步骤含已就绪依赖名与除跳过候选外的全部链路步骤。
	if len(report.Completed) != len(DefaultSteps())-1+len(readyDeps()) {
		t.Fatalf("completed=%v", report.Completed)
	}
}

// 候选探测只在显式开关下执行，且只返回本域可证事实或 503003。
func TestRunnerCandidateProbeOnlyWhenEnabled(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		calls   int
		status  string
	}{
		{"default closed", false, 0, StepSkipped},
		{"explicitly enabled", true, 1, StepPassed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := readyPlan()
			plan.CandidatesEnabled = tc.enabled
			registry, flow, candidates := readyPorts()
			report := (&Runner{Registry: registry, Flow: flow,
				Candidates: candidates}).Run(context.Background(), plan)
			if candidates.calls != tc.calls || !report.Success {
				t.Fatalf("calls=%d report=%+v", candidates.calls, report)
			}
			for _, step := range report.Steps {
				if step.Name == StepCandidates && step.Status != tc.status {
					t.Fatalf("candidate step=%+v", step)
				}
			}
		})
	}
}

// 入口失败、断言不符或对象被换掉时不伪造成功，停止业务链路并尝试收尾。
func TestRunnerFailuresDoNotFakeSuccess(t *testing.T) {
	for _, tc := range []struct {
		name     string
		step     string
		outcome  Outcome
		wantCode int
	}{
		{"dependency down", StepAdmit, Outcome{RequestID: "req-admit",
			Code: specconst.CodeDependency, Assertions: []Assertion{{Passed: false}}},
			specconst.CodeDependency},
		{"assertion mismatch", StepRead, Outcome{RequestID: "req-read",
			InvocationID: "inv-1", Assertions: []Assertion{{Name: "state",
				Expected: "SETTLED", Actual: "RESERVED", Passed: false}}}, 0},
		{"object switched", StepSettle, Outcome{RequestID: "req-settle",
			InvocationID: "inv-2", Assertions: []Assertion{{Passed: true}}},
			specconst.CodeConflict},
		{"missing assertions", StepRelease, Outcome{RequestID: "req-release",
			InvocationID: "inv-1"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := readyPlan()
			registry, flow, candidates := readyPorts()
			flow.outcome = map[string]Outcome{tc.step: tc.outcome}
			report := (&Runner{Registry: registry, Flow: flow,
				Candidates: candidates}).Run(context.Background(), plan)
			if report.Status != StatusFailed || report.Success ||
				report.EvidenceLevel != EvidenceIsolated {
				t.Fatalf("report=%+v", report)
			}
			last := report.Steps[len(report.Steps)-1]
			if last.Status != StepFailed || last.Code != tc.wantCode {
				t.Fatalf("last=%+v want=%d", last, tc.wantCode)
			}
			if !strings.HasPrefix(flow.calls[len(flow.calls)-1], StepCleanup) {
				t.Fatalf("cleanup not attempted: %v", flow.calls)
			}
			for _, name := range flow.calls[:len(flow.calls)-1] {
				if name == StepRetest {
					t.Fatal("business chain must stop at first failure")
				}
			}
		})
	}
}

// 同一 ScopeID 重跑复用已注册对象，不无条件重复创建或重发结果未知的请求。
func TestRunnerReentrantScope(t *testing.T) {
	registry, flow, candidates := readyPorts()
	runner := &Runner{Registry: registry, Flow: flow, Candidates: candidates}
	plan := readyPlan()
	for range []int{0, 1} {
		report := runner.Run(context.Background(), plan)
		if !report.Success || report.ScopeID != plan.ScopeID {
			t.Fatalf("report=%+v", report)
		}
	}
	if registry.calls != 2 || len(registry.created) != 1 {
		t.Fatalf("calls=%d created=%v", registry.calls, registry.created)
	}
}

// 证据报告结构化且不含凭据、正文或密钥取值。
func TestEncodeReportIsStructuredEvidence(t *testing.T) {
	registry, flow, candidates := readyPorts()
	report := (&Runner{Registry: registry, Flow: flow,
		Candidates: candidates}).Run(context.Background(), readyPlan())
	raw, err := EncodeReport(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"evidence_level", "scope_id", "steps",
		"completed", "blocked", "cleanup", "success"} {
		if !strings.Contains(string(raw), `"`+key+`"`) {
			t.Fatalf("missing key %s in %s", key, raw)
		}
	}
	for _, secret := range []string{"api_key", "API_KEY", "password", "Bearer ",
		"prompt", "vendor_text"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("report leaked %s", secret)
		}
	}
}
