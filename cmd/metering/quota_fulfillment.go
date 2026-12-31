package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

// fulfillmentBody 只接受 input_digest，审批材料与自动办理候选字段不变相注入。
type fulfillmentBody struct {
	InputDigest string `json:"input_digest"`
}

// quotaFulfillService 先按原消费标识查证，再由计量本地事务重验并输出办理时余额快照。
func quotaFulfillService(consumption application.ConsumptionReader,
	store application.FulfillmentStore) transport.QuotaService {
	return func(ctx context.Context, caller application.Caller, approvalID string,
		body []byte, headers http.Header, _ url.Values) transport.QuotaResult {
		var req fulfillmentBody
		if err := json.Unmarshal(body, &req); err != nil {
			return quotaChangeFailure(application.ErrQuotaChangeInvalid)
		}
		facts, err := application.PrepareFulfillment(caller, approvalID, req.InputDigest,
			headers.Get(specconst.HeaderIdempotency))
		if err != nil {
			return quotaChangeFailure(err)
		}
		outcome, err := application.FulfillQuotaChange(ctx, consumption, store, facts)
		if err != nil {
			return quotaChangeFailure(err)
		}
		if outcome.Code != specconst.CodeSuccess || outcome.Balance == nil {
			return transport.QuotaResult{Code: outcome.Code}
		}
		return transport.QuotaResult{Data: *balanceData(outcome.Balance), Status: specconst.StatusOK}
	}
}

// quotaReceiptService 汇总审批消费结论与计量持久应用状态，不做业务状态猜测。
func quotaReceiptService(consumption application.ConsumptionReader,
	store application.FulfillmentStore) transport.QuotaService {
	return func(ctx context.Context, caller application.Caller, approvalID string,
		_ []byte, _ http.Header, _ url.Values) transport.QuotaResult {
		scope := application.Scope{Tenant: caller.Tenant, Environment: caller.Environment}
		receipt, err := application.ReadQuotaChangeReceipt(ctx, consumption, store, scope, approvalID)
		if err != nil {
			return quotaChangeFailure(err)
		}
		return transport.QuotaResult{Data: transport.QuotaChangeReceipt{
			ApprovalID: receipt.ApprovalID, FulfillmentID: receipt.FulfillmentID,
			ConsumptionState: receipt.ConsumptionState, ApplicationState: receipt.ApplicationState,
			ReasonCode: receipt.ReasonCode, Balance: balanceData(receipt.Balance)},
			Status: specconst.StatusOK}
	}
}

func balanceData(facts *application.BalanceFacts) *transport.Balance {
	if facts == nil {
		return nil
	}
	return &transport.Balance{AccountID: facts.AccountID, Unit: facts.Unit,
		Limit: facts.Limit, Settled: facts.Settled, Reserved: facts.Reserved,
		Remaining: facts.Remaining, AsOf: facts.AsOfUTC, ConfigRevision: facts.ConfigRevision}
}
