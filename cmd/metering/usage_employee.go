package main

import (
	"context"
	"net/url"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

// employeeUsageService 把员工报表限定在独立游标签名域；缺可信目录按 503003 失败关闭。
func employeeUsageService(op string, authority application.AuthorityRevisionReader,
	visibility application.UsageVisibility, reader application.UsageFactReader,
	directory application.EmployeeDirectory) transport.UsageService {
	return func(ctx context.Context, caller application.Caller, _ string,
		query url.Values) transport.UsageResult {
		parsed, err := application.ParseUsageQuery(op, query)
		if err != nil {
			return usageFailure(err)
		}
		revision, err := usageRevision(ctx, authority, caller)
		if err != nil {
			return usageFailure(err)
		}
		offset, waterMark := 0, time.Now().UTC().Format(time.RFC3339Nano)
		if parsed.Cursor != "" {
			binding := application.EmployeeUsageCursorBinding(caller, parsed, revision)
			offset, waterMark, err = application.VerifyUsageCursor(binding, parsed.Cursor)
			if err != nil {
				return usageFailure(err)
			}
		}
		groups, err := application.CollectEmployeeUsage(ctx, authority, visibility,
			reader, directory, caller, parsed, offset)
		if err != nil {
			return usageFailure(err)
		}
		return employeeUsageSuccess(caller, parsed, revision, waterMark, offset, groups)
	}
}

// employeeUsageSuccess 只绑定员工聚合 Schema；末页 next_cursor 必须为 null。
func employeeUsageSuccess(caller application.Caller, query application.UsageQuery,
	revision, waterMark string, offset int,
	groups application.EmployeeUsageFacts) transport.UsageResult {
	items := make([]transport.EmployeeUsage, 0, len(groups.Groups))
	for _, group := range groups.Groups {
		items = append(items, transport.EmployeeUsage{EmployeeID: group.EmployeeID,
			DisplayName: group.DisplayName, Metrics: usageMetricsProjection(group.Metrics)})
	}
	var next *string
	if groups.More {
		binding := application.EmployeeUsageCursorBinding(caller, query, revision)
		cursor := application.UsageCursorNext(binding, waterMark, offset+len(items))
		next = &cursor
	}
	return transport.UsageResult{Status: specconst.StatusOK,
		Data: transport.EmployeeUsageList{Items: items, NextCursor: next,
			AsOf: groups.AsOfUTC}}
}

// usageMetricsProjection 逐项绑定指标字段；无证据保持 null 或 []，不输出新枚举。
func usageMetricsProjection(metrics application.UsageMetricsFacts) transport.UsageMetrics {
	return transport.UsageMetrics{InvocationCount: metrics.InvocationCount,
		PhysicalCallCount: metrics.PhysicalCallCount, UnknownCount: metrics.UnknownCount,
		Tokens: usageTokens(metrics.Tokens), TokenUnknownCount: metrics.TokenUnknownCount,
		Costs: usageCosts(metrics.Costs), CostUnknownCount: metrics.CostUnknownCount}
}
