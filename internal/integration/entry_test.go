package integration

import (
	"context"
	"strings"
	"testing"
)

func envFixture(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func allEnvValues() map[string]string {
	return map[string]string{
		"METERING_TEST_POSTGRES_DSN": "dsn-meter", "TARIFF_TEST_OWNER_DSN": "dsn-owner",
		"TARIFF_TEST_READER_DSN": "dsn-reader", EnvServiceReadiness: "https://service",
		EnvAuthority: "https://authority", EnvGatewayEvidence: "https://gateway",
		EnvApprovedQuota: "quota-ref", EnvExternalAuthz: "authz-ref",
		EnvFormalEnv: "formal-ref",
	}
}

// 环境变量只决定依赖是否就绪，缺项逐项精确登记所需条件。
func TestPlanFromEnvDependencyGaps(t *testing.T) {
	for _, tc := range []struct {
		name      string
		values    map[string]string
		wantGaps  []string
		wantReady []string
	}{
		{"empty environment", map[string]string{},
			[]string{"isolated_postgres", "service_readiness", "authority_endpoints",
				"gateway_evidence", "approved_quota", "external_authorization",
				"formal_environment"}, nil},
		{"isolated postgres only", map[string]string{
			"METERING_TEST_POSTGRES_DSN": "d1", "TARIFF_TEST_OWNER_DSN": "d2",
			"TARIFF_TEST_READER_DSN": "d3"},
			[]string{"service_readiness", "authority_endpoints", "gateway_evidence",
				"approved_quota", "external_authorization", "formal_environment"},
			[]string{"isolated_postgres"}},
		{"all external conditions", allEnvValues(), nil,
			[]string{"isolated_postgres", "service_readiness", "authority_endpoints",
				"gateway_evidence", "approved_quota", "external_authorization",
				"formal_environment"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := PlanFromEnv(envFixture(tc.values), DefaultConfig())
			report := (&Runner{}).Run(context.Background(), plan)
			if report.Status != StatusBlocked || report.Success ||
				report.EvidenceLevel != EvidenceComponent || len(report.Steps) != 0 {
				t.Fatalf("report=%+v", report)
			}
			if len(report.Completed) != len(tc.wantReady) {
				t.Fatalf("completed=%v want=%v", report.Completed, tc.wantReady)
			}
			for _, name := range tc.wantReady {
				if !containsName(report.Completed, name) {
					t.Fatalf("completed=%v missing %s", report.Completed, name)
				}
			}
			for _, name := range tc.wantGaps {
				if !blockedContains(report.Blocked, name) {
					t.Fatalf("blocked=%+v missing %s", report.Blocked, name)
				}
			}
			if len(report.Blocked) != len(tc.wantGaps)+3 {
				t.Fatalf("blocked=%+v want=%d gaps plus 3 ports", report.Blocked,
					len(tc.wantGaps))
			}
		})
	}
}

func containsName(items []string, name string) bool {
	for _, item := range items {
		if item == name {
			return true
		}
	}
	return false
}

// 候选开关默认关闭，只有显式 true 才允许探测；独立范围与候选版本可重入登记。
func TestPlanFromEnvCandidateSwitchAndScope(t *testing.T) {
	plan := PlanFromEnv(envFixture(allEnvValues()), DefaultConfig())
	if plan.CandidatesEnabled || plan.ScopeID != defaultScope ||
		plan.CandidateVersion != defaultVersion || len(plan.Steps) != len(DefaultSteps()) {
		t.Fatalf("plan=%+v", plan)
	}
	values := allEnvValues()
	values[EnvCandidates], values[EnvScopeID] = enabledFlag, "run-42"
	values[EnvCandidateVersion] = "candidate-7"
	enabled := PlanFromEnv(envFixture(values), DefaultConfig())
	if !enabled.CandidatesEnabled || enabled.ScopeID != "run-42" ||
		enabled.CandidateVersion != "candidate-7" {
		t.Fatalf("enabled=%+v", enabled)
	}
	values[EnvCandidates] = "TRUE"
	if PlanFromEnv(envFixture(values), DefaultConfig()).CandidatesEnabled {
		t.Fatal("candidate switch must require the exact registered flag")
	}
}

// 入口只登记来源名称与就绪状态，不把凭据、DSN 或网关正文带入证据报告。
func TestEntryReportCarriesNoSecretValues(t *testing.T) {
	values := allEnvValues()
	values[EnvExternalAuthz] = "sk-secret-authorization"
	values["METERING_TEST_POSTGRES_DSN"] = "postgres://user:password@host/db"
	plan := PlanFromEnv(envFixture(values), DefaultConfig())
	report := (&Runner{}).Run(context.Background(), plan)
	raw, err := EncodeReport(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"sk-secret-authorization", "password", "postgres://",
		"https://authority", "quota-ref"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("report leaked %s: %s", secret, raw)
		}
	}
	for _, dep := range report.Blocked {
		if dep.Source == "" || dep.Condition == "" {
			t.Fatalf("blockage lacks source or condition: %+v", dep)
		}
	}
}
