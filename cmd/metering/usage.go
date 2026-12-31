package main

import (
	"context"
	"net/url"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

var usagePaged = map[string]bool{"listUsage": true, "listEmployeeUsage": true}

// usageHandlers 逐项注册四项用量读取；在线判权、逐对象授权与可信目录未装配时失败关闭。
func usageHandlers(reader application.UsageFactReader,
	directory application.EmployeeDirectory) *transport.UsageHandlers {
	services := make(map[string]transport.UsageService, len(usageOperations))
	for _, op := range usageOperations {
		if op == "listEmployeeUsage" {
			services[op] = employeeUsageService(op, nil, nil, reader, directory)
			continue
		}
		services[op] = usageService(op, nil, nil, reader)
	}
	return &transport.UsageHandlers{Services: services}
}

// usageService 先验查询与游标绑定，再由应用用例完成授权交集、去重聚合与状态映射。
// 缺在线判权按 503002、缺投影按 503003 失败关闭，不返回空列表或全零指标。
func usageService(op string, authority application.AuthorityRevisionReader,
	visibility application.UsageVisibility,
	reader application.UsageFactReader) transport.UsageService {
	return func(ctx context.Context, caller application.Caller, invocationID string,
		query url.Values) transport.UsageResult {
		parsed, err := application.ParseUsageQuery(op, query)
		if err != nil {
			return usageFailure(err)
		}
		if op == "getUsage" && !application.ValidInvocationID(invocationID) {
			return usageFailure(application.ErrUsageQueryInvalid)
		}
		revision, err := usageRevision(ctx, authority, caller)
		if err != nil {
			return usageFailure(err)
		}
		offset, waterMark := 0, time.Now().UTC().Format(time.RFC3339Nano)
		if usagePaged[op] && parsed.Cursor != "" {
			binding := application.UsageCursorBinding(caller, parsed, revision)
			offset, waterMark, err = application.VerifyUsageCursor(binding, parsed.Cursor)
			if err != nil {
				return usageFailure(err)
			}
		}
		detail := ""
		if op == "getUsage" {
			detail = invocationID
		}
		facts, err := application.CollectUsage(ctx, authority, visibility, reader,
			caller, parsed, detail, offset)
		if err != nil {
			return usageFailure(err)
		}
		return usageSuccess(op, caller, parsed, revision, waterMark, offset, facts)
	}
}

// usageSuccess 逐操作绑定响应 Schema；员工目录聚合未装配时显式失败关闭。
func usageSuccess(op string, caller application.Caller, query application.UsageQuery,
	revision, waterMark string, offset int,
	facts application.UsageFacts) transport.UsageResult {
	switch op {
	case "getUsageSummary":
		return transport.UsageResult{Status: specconst.StatusOK,
			Data: transport.UsageSummary{Unit: query.Unit,
				Settled: facts.Metrics.SettledTotal, Reserved: facts.Metrics.ReservedTotal,
				UnknownCount: facts.Metrics.UnknownCount, AsOf: facts.AsOfUTC}}
	case "listUsage":
		items := make([]transport.Usage, 0, len(facts.Items))
		for _, fact := range facts.Items {
			items = append(items, usageItem(fact))
		}
		var next *string
		if facts.More {
			binding := application.UsageCursorBinding(caller, query, revision)
			cursor := application.UsageCursorNext(binding, waterMark, offset+len(items))
			next = &cursor
		}
		return transport.UsageResult{Status: specconst.StatusOK,
			Data: transport.UsageList{Items: items, NextCursor: next}}
	case "getUsage":
		if len(facts.Items) != 1 {
			return usageFailure(application.ErrUsageFactInconsistent)
		}
		return transport.UsageResult{Status: specconst.StatusOK,
			Data: transport.UsageDetail{Usage: usageItem(facts.Items[0]),
				Measurement: usageMeasurement(facts.Items[0].Measurement)}}
	default:
		return usageFailure(application.ErrUsageProjectionDown)
	}
}

func usageItem(fact application.UsageFact) transport.Usage {
	state, _ := application.MapUsageState(fact.ReservationState)
	item := transport.Usage{InvocationID: fact.InvocationID,
		ExecutionSubjectRef: fact.ExecutionSubjectRef, ResourceID: fact.ResourceID,
		Channel: fact.Channel, EnvironmentRef: fact.EnvironmentRef, Unit: fact.Unit,
		Reserved: fact.Reserved, Settled: fact.Settled, State: state,
		OccurredAt: fact.OccurredAtUTC}
	if fact.EmployeeRef != "" {
		item.EmployeeID = &fact.EmployeeRef
	}
	if fact.TaskID != "" {
		item.TaskID = &fact.TaskID
	}
	if fact.ProjectRef != "" {
		item.ProjectRef = &fact.ProjectRef
	}
	if fact.ModelRef != "" {
		item.ModelRef = &fact.ModelRef
	}
	return item
}

// usageMeasurement 只披露已验真的分项状态；测量缺失保持 null，不补零值分项。
func usageMeasurement(facts *application.UsageMeasurement) *transport.InvocationMeasurement {
	if facts == nil {
		return nil
	}
	return &transport.InvocationMeasurement{ResultStatus: facts.ResultStatus,
		TokenState: facts.TokenState, Tokens: usageTokens(facts.Tokens),
		CostState: facts.CostState, Costs: usageCosts(facts.Costs)}
}

func usageTokens(facts *application.UsageTokenFacts) *transport.UsageTokens {
	if facts == nil {
		return nil
	}
	return &transport.UsageTokens{InputTokens: facts.InputTokens,
		OutputTokens: facts.OutputTokens, TotalTokens: facts.TotalTokens,
		CachedInputTokens: facts.CachedInputTokens, ReasoningTokens: facts.ReasoningTokens}
}

// usageCosts 无货币证据时保持空数组，不把预算单位推断为币种或填零。
func usageCosts(facts []application.UsageCostFacts) []transport.UsageCost {
	out := make([]transport.UsageCost, 0, len(facts))
	for _, fact := range facts {
		out = append(out, transport.UsageCost{Currency: fact.Currency,
			ConfirmedAmount: fact.ConfirmedAmount, EstimatedAmount: fact.EstimatedAmount})
	}
	return out
}

// usageRevision 把不确定结论与权威错误收敛为 503002，保留可诊断原因链。
func usageRevision(ctx context.Context, authority application.AuthorityRevisionReader,
	caller application.Caller) (string, error) {
	if authority == nil || caller.Tenant == "" || caller.Environment == "" {
		return "", application.ErrUsageAuthorityDown
	}
	scope := application.Scope{Tenant: caller.Tenant, Environment: caller.Environment}
	revision, err := authority.Revision(ctx, caller, scope)
	if err != nil {
		return "", specconst.Fail(specconst.CodePolicy, "授权权威不可用", err)
	}
	if revision == "" {
		return "", application.ErrUsageAuthorityDown
	}
	return revision, nil
}

func usageFailure(err error) transport.UsageResult {
	code, _ := application.Describe(err)
	return transport.UsageResult{Code: code}
}
