package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

const (
	fulfillCmdApproval = "approval_quota_001"
	fulfillCmdDigest   = "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	fulfillCmdKey      = "quota-fulfill-key-0001"
)

type cmdFakeConsumption struct{ state string }

func (c cmdFakeConsumption) State(context.Context, application.Scope, string) (string, error) {
	return c.state, nil
}

type cmdFakeStore struct {
	outcome application.FulfillmentOutcome
	receipt application.ReceiptFacts
	found   bool
}

func (s cmdFakeStore) Apply(context.Context, application.Scope,
	application.FulfillmentFacts) (application.FulfillmentOutcome, error) {
	return s.outcome, nil
}

func (s cmdFakeStore) Receipt(context.Context, application.Scope,
	string) (application.ReceiptFacts, bool, error) {
	return s.receipt, s.found, nil
}

func cmdFulfillHeaders() http.Header {
	h := http.Header{}
	h.Set(specconst.HeaderIdempotency, fulfillCmdKey)
	return h
}

func cmdFulfillBody() []byte {
	return []byte(`{"input_digest":"` + fulfillCmdDigest + `"}`)
}

func cmdAppliedOutcome() application.FulfillmentOutcome {
	return application.FulfillmentOutcome{Balance: cmdBalanceFacts(),
		Receipt: application.ReceiptFacts{ConsumptionState: application.ConsumptionConsumed,
			ApplicationState: application.ApplicationApplied}}
}

func cmdBalanceFacts() *application.BalanceFacts {
	return &application.BalanceFacts{AccountID: "account-1", Unit: "TOKEN", Limit: "1200",
		Settled: "30", Reserved: "100", Remaining: "1070",
		AsOfUTC: "2026-12-20T04:02:00Z", ConfigRevision: "2"}
}

// 办理成功返回原办理时余额快照；消费未知、未应用与非法摘要分别按登记码收口。
func TestQuotaFulfillService(t *testing.T) {
	reason := application.ReasonBelowSettled
	for _, tc := range []struct {
		name, state, body string
		outcome           application.FulfillmentOutcome
		nilPort           bool
		want              int
	}{
		{"applied", application.ConsumptionConsumed, string(cmdFulfillBody()),
			cmdAppliedOutcome(), false, specconst.CodeSuccess},
		{"unknown consumption", application.ConsumptionUnknown, string(cmdFulfillBody()),
			application.FulfillmentOutcome{}, false, specconst.CodeDependency},
		{"not consumed", application.ConsumptionNotConsumed, string(cmdFulfillBody()),
			application.FulfillmentOutcome{}, false, specconst.CodeConflict},
		{"not applied", application.ConsumptionConsumed, string(cmdFulfillBody()),
			application.FulfillmentOutcome{Code: specconst.CodeConflict,
				Receipt: application.ReceiptFacts{ConsumptionState: application.ConsumptionConsumed,
					ApplicationState: application.ApplicationNotApplied, ReasonCode: &reason}}, false, specconst.CodeConflict},
		{"bad digest", application.ConsumptionConsumed, `{"input_digest":"W/\"etag\""}`,
			application.FulfillmentOutcome{}, false, specconst.CodeBadValue},
		{"missing consumption port", application.ConsumptionConsumed, string(cmdFulfillBody()),
			application.FulfillmentOutcome{}, true, specconst.CodeDependency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var consumption application.ConsumptionReader = cmdFakeConsumption{state: tc.state}
			if tc.nilPort {
				consumption = nil
			}
			service := quotaFulfillService(consumption, cmdFakeStore{outcome: tc.outcome})
			result := service(context.Background(), cmdQuotaCaller(), fulfillCmdApproval,
				[]byte(tc.body), cmdFulfillHeaders(), nil)
			if result.Code != tc.want && !(tc.want == specconst.CodeSuccess &&
				result.Status == specconst.StatusOK) {
				t.Fatalf("result=%+v want=%d", result, tc.want)
			}
			if tc.want != specconst.CodeSuccess {
				if result.Data != nil {
					t.Fatalf("failure must carry data:null: %+v", result)
				}
				return
			}
			balance, ok := result.Data.(transport.Balance)
			if !ok || balance.Remaining != "1070" || balance.ConfigRevision != "2" {
				t.Fatalf("data=%+v ok=%v", result.Data, ok)
			}
		})
	}
}

// 五种允许组合与 UNKNOWN+NOT_APPLIED 的内部约束违反逐项核对。
func TestQuotaReceiptServiceCombinations(t *testing.T) {
	for _, tc := range []struct {
		name, state, application, reason string
		found                            bool
		want                             int
	}{
		{"not consumed", application.ConsumptionNotConsumed, application.ApplicationNotStarted,
			"", false, specconst.CodeSuccess},
		{"unknown", application.ConsumptionUnknown, application.ApplicationUnknown,
			"", false, specconst.CodeSuccess},
		{"consumed unknown", application.ConsumptionConsumed, application.ApplicationUnknown,
			"", false, specconst.CodeSuccess},
		{"consumed not applied", application.ConsumptionConsumed, application.ApplicationNotApplied,
			application.ReasonBaselineChanged, true, specconst.CodeSuccess},
		{"consumed applied", application.ConsumptionConsumed, application.ApplicationApplied,
			"", true, specconst.CodeSuccess},
		{"unknown not applied", application.ConsumptionUnknown, application.ApplicationNotApplied,
			application.ReasonBelowSettled, true, specconst.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := application.ReceiptFacts{ApplicationState: tc.application}
			if tc.reason != "" {
				value := tc.reason
				receipt.ReasonCode = &value
			}
			service := quotaReceiptService(cmdFakeConsumption{state: tc.state},
				cmdFakeStore{receipt: receipt, found: tc.found})
			result := service(context.Background(), cmdQuotaCaller(), fulfillCmdApproval,
				nil, http.Header{}, nil)
			if result.Code != tc.want && !(tc.want == specconst.CodeSuccess &&
				result.Status == specconst.StatusOK) {
				t.Fatalf("result=%+v want=%d", result, tc.want)
			}
			if tc.want != specconst.CodeSuccess {
				return
			}
			data, ok := result.Data.(transport.QuotaChangeReceipt)
			if !ok || data.ConsumptionState != tc.state || data.ApplicationState != tc.application ||
				data.ApprovalID != fulfillCmdApproval ||
				(data.ReasonCode == nil && tc.reason != "") ||
				(data.ReasonCode != nil && *data.ReasonCode != tc.reason) {
				t.Fatalf("data=%+v ok=%v", result.Data, ok)
			}
		})
	}
}

// HTTP 键不决定业务办理身份；同审批同摘要在不同 HTTP 键下仍按原消费标识查证。
func TestQuotaFulfillStableHandlingIdentity(t *testing.T) {
	var seen []string
	consumption := func(_ context.Context, _ application.Scope, id string) (string, error) {
		seen = append(seen, id)
		return application.ConsumptionConsumed, nil
	}
	service := quotaFulfillService(cmdConsumptionFunc(consumption),
		cmdFakeStore{outcome: cmdAppliedOutcome()})
	for _, key := range []string{fulfillCmdKey, "quota-fulfill-key-0002"} {
		headers := http.Header{}
		headers.Set(specconst.HeaderIdempotency, key)
		if result := service(context.Background(), cmdQuotaCaller(), fulfillCmdApproval,
			cmdFulfillBody(), headers, nil); result.Status != specconst.StatusOK {
			t.Fatalf("key=%s result=%+v", key, result)
		}
	}
	if len(seen) != 2 || seen[0] != seen[1] || !strings.HasPrefix(seen[0], "sha256:") {
		t.Fatalf("consumption identifiers=%v", seen)
	}
}

type cmdConsumptionFunc func(context.Context, application.Scope, string) (string, error)

func (f cmdConsumptionFunc) State(ctx context.Context, scope application.Scope,
	id string) (string, error) {
	return f(ctx, scope, id)
}
