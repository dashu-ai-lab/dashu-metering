package main

import (
	"context"
	"net/http"
	"net/url"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

// 申请受理的 201 与 Location 指向新审批对象，不代表计量账户或账本已写入。
const quotaRequestLocation = specconst.PrefixInternalV1 + "/quota-change-requests/"

// quotaRequestService 先核对同键重放，再把已校验报文映射为规范化输入。
// 计量应用端口不在此注入；申请链路 0 次账户／账本写入。
func quotaRequestService(authority application.ApprovalAuthority,
	periods application.QuotaPeriodReader,
	store application.ApprovalCommandStore) transport.QuotaService {
	return func(ctx context.Context, caller application.Caller, _ string,
		body []byte, headers http.Header, _ url.Values) transport.QuotaResult {
		facts, err := application.PrepareQuotaChange(caller, body,
			headers.Get(specconst.HeaderIdempotency))
		if err != nil {
			return quotaChangeFailure(err)
		}
		// 同键同参读回原审批，不创建第二份 Approval；异参不推断前次申请未执行。
		approvalID, replayed, err := application.CheckQuotaChangeReplay(ctx, store, facts)
		if err != nil {
			return quotaChangeFailure(err)
		}
		record := application.ApprovalRecord{}
		if replayed {
			record, err = application.ReadQuotaChangeApproval(ctx, authority, facts, approvalID)
			if err != nil {
				return quotaChangeFailure(err)
			}
		} else {
			record, err = application.RequestQuotaChange(ctx, authority, periods, facts)
			if err != nil {
				return quotaChangeFailure(err)
			}
			// 审批输入摘要引用只写命令表，供办理在计量本地事务内按原摘要重验。
			if err = store.SaveApproval(ctx, facts.Scope, facts, record.ID); err != nil {
				return quotaChangeFailure(err)
			}
		}
		return approvalResult(record)
	}
}

// approvalResult 复用受理回执八字段与 Location，重放与首次受理不做差别响应。
func approvalResult(record application.ApprovalRecord) transport.QuotaResult {
	location := http.Header{}
	location.Set("Location", quotaRequestLocation+record.ID)
	return transport.QuotaResult{Data: transport.Approval{ID: record.ID,
		ObjectID: record.ObjectID, ObjectVersion: record.ObjectVersion,
		InputDigest: record.Digest, Action: record.Action, Status: record.Status,
		ExpiresAt: record.ExpiresAtUTC, AllowedActions: record.AllowedActions},
		Status: specconst.StatusCreated, Headers: location}
}

func quotaChangeFailure(err error) transport.QuotaResult {
	code, _ := application.Describe(err)
	return transport.QuotaResult{Code: code}
}
