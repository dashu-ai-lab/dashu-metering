//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"testing"
)

// TestIsolatedIntegrationEntry 是 04 §3.1 可重复执行的隔离联调入口。
// 当前工作区只装配本域编排器，外部权威入口未装配时输出精确阻塞清单、
// 已完成步骤与所需条件，不跨域直写业务表、不伪造成功、不勾选适用 Case。
func TestIsolatedIntegrationEntry(t *testing.T) {
	if os.Getenv(EnvComponentMode) == enabledFlag {
		runComponentEntry(t)
		return
	}
	plan := PlanFromEnv(os.Getenv, DefaultConfig())
	report := (&Runner{}).Run(context.Background(), plan)
	raw, err := EncodeReport(report)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(string(raw))
	if report.Success || report.Status != StatusBlocked || len(report.Blocked) == 0 ||
		len(report.Steps) != 0 || report.Cleanup != StepSkipped {
		t.Fatalf("外部权威入口缺失时必须精确阻塞: %+v", report)
	}
	for _, dep := range report.Blocked {
		if dep.Name == "" || dep.Source == "" || dep.Condition == "" {
			t.Fatalf("阻塞项缺少承接位置或所需条件: %+v", dep)
		}
	}
}
