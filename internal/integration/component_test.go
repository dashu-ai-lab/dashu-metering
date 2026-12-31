package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 组件夹具只模拟本域组件正式 HTTP 入口；断言由组件自身状态计算，不伪造业务结果。
type componentFixture struct {
	mu            sync.Mutex
	scopes        map[string]string
	revoked       map[string]bool
	calls         map[string]int
	failStep      string
	candidateCode int
}

func newComponentFixture() *componentFixture {
	return &componentFixture{scopes: make(map[string]string),
		revoked: make(map[string]bool), calls: make(map[string]int)}
}

func (f *componentFixture) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		step := componentStepName(r.URL.Path)
		var body componentRequest
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		data, code := f.reply(step, body)
		f.mu.Unlock()
		w.Header().Set(specconst.HeaderRequestID, r.Header.Get(specconst.HeaderRequestID))
		w.Header().Set(specconst.HeaderCacheControl, specconst.CacheNoStore)
		w.WriteHeader(specconst.StatusOf(code))
		_ = json.NewEncoder(w).Encode(map[string]any{"code": code,
			"message": "success", "data": data})
	})
}

func (f *componentFixture) reply(step string, body componentRequest) (any, int) {
	f.calls[step]++
	if step == componentStepName(componentCandidate) && f.candidateCode != 0 {
		return nil, f.candidateCode
	}
	if step == f.failStep {
		return nil, specconst.CodeDependency
	}
	if step == StepRegister {
		if f.scopes[body.ScopeID] == "" {
			f.scopes[body.ScopeID] = "inv-" + body.ScopeID
		}
		return componentData{Actual: "ok", Assertions: []Assertion{{Name: "registered",
			Expected: "ok", Actual: "ok", Passed: true}}}, specconst.CodeSuccess
	}
	invocation := f.scopes[body.ScopeID]
	if invocation == "" {
		return nil, specconst.CodeNotFound
	}
	expected, actual := componentFact(f, step, body.ScopeID)
	return componentData{InvocationID: invocation, Actual: actual,
		Assertions: []Assertion{{Name: step, Expected: expected,
			Actual: actual, Passed: expected == actual}}}, specconst.CodeSuccess
}

// componentFact 由组件状态给出预期与实测，撤权复测等事实不来自编排器假设。
func componentFact(f *componentFixture, step, scope string) (string, string) {
	switch step {
	case StepRevoke:
		f.revoked[scope] = true
		return "revoked", "revoked"
	case StepRetest:
		if f.revoked[scope] {
			return "denied", "denied"
		}
		return "denied", "granted"
	case StepCleanup:
		delete(f.revoked, scope)
		return "cleaned", "cleaned"
	case StepRead:
		return f.scopes[scope], f.scopes[scope]
	default:
		return step, step
	}
}

func componentStepName(path string) string {
	if path == componentRegister {
		return StepRegister
	}
	if path == componentCandidate {
		return StepCandidates
	}
	return strings.TrimPrefix(path, componentStep)
}

func componentEnv(server string, values map[string]string) func(string) string {
	return func(key string) string {
		if key == EnvComponentBaseURL {
			return server
		}
		return values[key]
	}
}

func componentRunner(getenv func(string) string, ports ComponentPorts) *Runner {
	return &Runner{Registry: ports, Flow: ports, Candidates: ports,
		EvidenceCap: EvidenceIsolated, Pending: FormalConditions(getenv)}
}

func isolatedDSNValues() map[string]string {
	return map[string]string{"METERING_TEST_POSTGRES_DSN": "d1",
		"TARIFF_TEST_OWNER_DSN": "d2", "TARIFF_TEST_READER_DSN": "d3"}
}

// 组件模式只登记隔离两库与组件入口两项依赖，C 级条件单列为未就绪。
func TestComponentPlanFromEnvLimitsDependencies(t *testing.T) {
	values := isolatedDSNValues()
	values[EnvComponentBaseURL] = "http://component"
	plan := ComponentPlanFromEnv(envFixture(values), DefaultConfig())
	if len(plan.Dependencies) != 2 || !plan.Dependencies[0].Ready ||
		!plan.Dependencies[1].Ready {
		t.Fatalf("plan=%+v", plan)
	}
	conditions := FormalConditions(envFixture(allEnvValues()))
	if len(conditions) != 6 {
		t.Fatalf("conditions=%+v", conditions)
	}
	for _, dep := range conditions {
		if dep.Ready || dep.Source == "" || !strings.Contains(dep.Condition, componentGapNote) {
			t.Fatalf("condition=%+v", dep)
		}
	}
	partialDSN := map[string]string{"METERING_TEST_POSTGRES_DSN": "d1",
		"TARIFF_TEST_OWNER_DSN": "d2", EnvComponentBaseURL: "http://component"}
	for _, tc := range []struct {
		name   string
		values map[string]string
	}{
		{"isolated_postgres", partialDSN},
		{"component_ports", isolatedDSNValues()},
	} {
		getenv := envFixture(tc.values)
		report := (&Runner{}).Run(context.Background(),
			ComponentPlanFromEnv(getenv, DefaultConfig()))
		if !blockedContains(report.Blocked, tc.name) || len(report.Steps) != 0 {
			t.Fatalf("name=%s report=%+v", tc.name, report)
		}
	}
}

// 组件端口齐备时贯穿同一调用对象，证据上限为隔离端到端且登记 C 级待决条件。
func TestComponentPortsChainAndEvidenceCap(t *testing.T) {
	fixture := newComponentFixture()
	server := httptest.NewServer(fixture.handler())
	defer server.Close()
	getenv := componentEnv(server.URL, isolatedDSNValues())
	ports := ComponentPorts{BaseURL: server.URL, Client: server.Client()}
	report := componentRunner(getenv, ports).Run(context.Background(),
		ComponentPlanFromEnv(getenv, DefaultConfig()))
	if report.Status != StatusCompleted || !report.Success ||
		report.EvidenceLevel != EvidenceIsolated || report.Cleanup != StepPassed ||
		len(report.Steps) != len(DefaultSteps()) || len(report.Pending) != 6 {
		t.Fatalf("report=%+v", report)
	}
	for _, step := range report.Steps {
		if step.Name == StepCandidates {
			if step.Status != StepSkipped {
				t.Fatalf("candidate must be skipped: %+v", step)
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
	raw, err := EncodeReport(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), EvidenceFormal) {
		t.Fatalf("component evidence must not claim formal acceptance: %s", raw)
	}
}

// 候选探测只在显式开关下调用，允许本域可证事实或显式依赖错误 503003。
func TestComponentCandidateOnlyWhenEnabled(t *testing.T) {
	for _, tc := range []struct {
		name     string
		enabled  bool
		code     int
		wantCall int
	}{
		{"default closed", false, specconst.CodeSuccess, 0},
		{"explicitly enabled", true, specconst.CodeSuccess, 1},
		{"explicit dependency", true, specconst.CodeDependency, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newComponentFixture()
			fixture.candidateCode = tc.code
			server := httptest.NewServer(fixture.handler())
			defer server.Close()
			values := isolatedDSNValues()
			if tc.enabled {
				values[EnvCandidates] = enabledFlag
			}
			getenv := componentEnv(server.URL, values)
			ports := ComponentPorts{BaseURL: server.URL, Client: server.Client()}
			report := componentRunner(getenv, ports).Run(context.Background(),
				ComponentPlanFromEnv(getenv, DefaultConfig()))
			if !report.Success || fixture.calls[StepCandidates] != tc.wantCall {
				t.Fatalf("calls=%v report=%+v", fixture.calls, report)
			}
		})
	}
}

// 组件失败时精确失败、停止业务链路并尝试收尾，不伪造成功或升格证据。
func TestComponentFailureStopsChainAndCleansUp(t *testing.T) {
	fixture := newComponentFixture()
	fixture.failStep = StepRead
	server := httptest.NewServer(fixture.handler())
	defer server.Close()
	getenv := componentEnv(server.URL, isolatedDSNValues())
	ports := ComponentPorts{BaseURL: server.URL, Client: server.Client()}
	report := componentRunner(getenv, ports).Run(context.Background(),
		ComponentPlanFromEnv(getenv, DefaultConfig()))
	if report.Status != StatusFailed || report.Success ||
		report.EvidenceLevel == EvidenceFormal || report.Cleanup != StepPassed {
		t.Fatalf("report=%+v", report)
	}
	last := report.Steps[len(report.Steps)-1]
	if last.Name != StepRead || last.Status != StepFailed ||
		last.Code != specconst.CodeDependency {
		t.Fatalf("last=%+v", last)
	}
	if fixture.calls[StepRetest] != 0 || fixture.calls[StepCleanup] != 1 ||
		fixture.calls[StepCandidates] != 0 {
		t.Fatalf("calls=%v", fixture.calls)
	}
}

// 组件入口不可用或回执不可解析时失败关闭，带已登记错误码与安全描述。
func TestComponentAdapterFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		server *httptest.Server
		ports  ComponentPorts
	}{
		{"missing base url", nil, ComponentPorts{}},
		{"unparseable reply", httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("not-json"))
			})), ComponentPorts{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.server != nil {
				defer tc.server.Close()
				tc.ports.BaseURL, tc.ports.Client = tc.server.URL, tc.server.Client()
			}
			out := tc.ports.Execute(context.Background(), ComponentPlanFromEnv(
				envFixture(isolatedDSNValues()), DefaultConfig()), StepAdmit)
			if out.Code != specconst.CodeDependency || out.Actual == "" ||
				len(out.Assertions) != 0 {
				t.Fatalf("outcome=%+v", out)
			}
		})
	}
}

// 证据上限未知时按最低等级失败关闭，绝不产出正式验收等级。
func TestCappedEvidenceNeverFormal(t *testing.T) {
	for _, capLevel := range []string{EvidenceIsolated, EvidenceComponent,
		EvidenceSimulated, "UNKNOWN"} {
		if cappedEvidence(EvidenceFormal, capLevel) == EvidenceFormal {
			t.Fatalf("cap=%s must not allow formal acceptance", capLevel)
		}
	}
	if cappedEvidence(EvidenceFormal, "") != EvidenceFormal ||
		cappedEvidence(EvidenceIsolated, EvidenceIsolated) != EvidenceIsolated {
		t.Fatal("cap must preserve unrestricted or equal levels")
	}
}
