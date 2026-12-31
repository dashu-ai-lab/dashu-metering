package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

type usageRevisionFake struct {
	revision string
	err      error
	calls    int
}

func (f *usageRevisionFake) Revision(context.Context, application.Caller,
	application.Scope) (string, error) {
	f.calls++
	return f.revision, f.err
}

func usageCmdCaller() application.Caller {
	return application.Caller{Service: "adapter-1", Action: "meter:usage-list",
		Subject: "employee-1", Tenant: "tenant-1", Environment: "prod",
		Audience: specconst.AudienceRead}
}

func usageCmdQuery() url.Values {
	return url.Values{"from": {"2026-12-01T00:00:00Z"},
		"to": {"2026-12-02T00:00:00Z"}}
}

func usageCmdCall(service transport.UsageService, query url.Values) transport.UsageResult {
	return service(context.Background(), usageCmdCaller(), "inv-1", query)
}

// 4 项用量读取必须由组合根逐项注册，静态受众与正式目录一致。
func TestRegisterReportingBindsFourRoutes(t *testing.T) {
	handlers := make(map[string]http.HandlerFunc)
	registerReporting(handlers, dependencies{usage: usageHandlers(nil, nil)})
	if len(handlers) != len(usageOperations) {
		t.Fatalf("handlers=%d operations=%d", len(handlers), len(usageOperations))
	}
	for _, id := range usageOperations {
		op, ok := transport.Lookup(id)
		if !ok || op.Audience != specconst.AudienceRead || handlers[id] == nil {
			t.Fatalf("op=%+v ok=%v handler=%v", op, ok, handlers[id] != nil)
		}
	}
}

// 授权权威不可用按 503002、投影未装配按 503003，均不返回空列表或全零指标。
func TestUsageServiceFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		authority application.AuthorityRevisionReader
		values    url.Values
		want      int
	}{
		{"missing authority", nil, usageCmdQuery(), specconst.CodePolicy},
		{"authority error", &usageRevisionFake{err: errors.New("down")},
			usageCmdQuery(), specconst.CodePolicy},
		{"uncertain revision", &usageRevisionFake{}, usageCmdQuery(), specconst.CodePolicy},
		{"visibility unassembled", &usageRevisionFake{revision: "rev-1"},
			usageCmdQuery(), specconst.CodePolicy},
		{"invalid query first", &usageRevisionFake{revision: "rev-1"},
			url.Values{"limit": {"101"}}, specconst.CodeBadValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := usageCmdCall(usageService("listUsage", tc.authority, nil, nil), tc.values)
			if result.Code != tc.want || result.Data != nil || result.Status != 0 {
				t.Fatalf("result=%+v want=%d", result, tc.want)
			}
		})
	}
}

// 员工 A 的游标由员工 B、不同修订或不同筛选携带时拒绝，不进入投影读取。
func TestUsageServiceCrossIdentityCursor(t *testing.T) {
	query := usageCmdQuery()
	parsed, err := application.ParseUsageQuery("listUsage", query)
	if err != nil {
		t.Fatal(err)
	}
	binding := application.UsageCursorBinding(usageCmdCaller(), parsed, "rev-1")
	cursor := application.UsageCursorNext(binding, "2026-12-30T00:00:00Z", 50)
	other := usageCmdCaller()
	other.Subject = "employee-2"
	otherBinding := application.UsageCursorBinding(other, parsed, "rev-1")
	changed := parsed
	changed.ProjectRef = "project-2"
	for _, tc := range []struct {
		name   string
		cursor string
		want   int
	}{
		{"own cursor", cursor, specconst.CodePolicy},
		{"other identity cursor", application.UsageCursorNext(otherBinding, "water", 50),
			specconst.CodeBadValue},
		{"forged cursor", "a|b|0", specconst.CodeBadValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := usageCmdQuery()
			values.Set("cursor", tc.cursor)
			result := usageCmdCall(usageService("listUsage",
				&usageRevisionFake{revision: "rev-1"}, nil, nil), values)
			if result.Code != tc.want {
				t.Fatalf("code=%d want=%d result=%+v", result.Code, tc.want, result)
			}
		})
	}
	if application.UsageCursorBinding(usageCmdCaller(), changed, "rev-1") == binding {
		t.Fatal("cursor binding must cover the complete filter set")
	}
}

// 四项服务在缺在线判权时均失败关闭，不因操作不同而返回成功空结果。
func TestUsageHandlersAllOperationsFailClosed(t *testing.T) {
	for _, op := range usageOperations {
		t.Run(op, func(t *testing.T) {
			service := usageService(op, nil, nil, nil)
			query := usageCmdQuery()
			switch op {
			case "getUsageSummary":
				query.Set("unit", "amount")
			case "getUsage":
				query = url.Values{}
			}
			result := usageCmdCall(service, query)
			if result.Code != specconst.CodePolicy || result.Data != nil {
				t.Fatalf("op=%s result=%+v", op, result)
			}
		})
	}
}
