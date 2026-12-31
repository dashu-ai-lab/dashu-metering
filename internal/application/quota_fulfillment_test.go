package application

import (
	"context"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 两轴回执与三类未应用原因的边界只作领域组合断言，不猜测业务状态。
const (
	fulfillApprovalID  = "approval_quota_001"
	fulfillDigest      = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fulfillOtherDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	fulfillKey         = "quota-fulfill-key-0001"
)

type fakeConsumption struct {
	state string
	err   error
	calls int
	seen  string
}

func (f *fakeConsumption) State(_ context.Context, _ Scope, id string) (string, error) {
	f.calls++
	f.seen = id
	return f.state, f.err
}

type fakeFulfillmentStore struct {
	outcome FulfillmentOutcome
	receipt ReceiptFacts
	found   bool
	applies int
}

func (f *fakeFulfillmentStore) Apply(context.Context, Scope,
	FulfillmentFacts) (FulfillmentOutcome, error) {
	f.applies++
	return f.outcome, nil
}

func (f *fakeFulfillmentStore) Receipt(context.Context, Scope,
	string) (ReceiptFacts, bool, error) {
	return f.receipt, f.found, nil
}

func appliedOutcome() FulfillmentOutcome {
	return FulfillmentOutcome{Receipt: ReceiptFacts{ConsumptionState: ConsumptionConsumed,
		ApplicationState: ApplicationApplied}}
}

func TestValidReceiptPairAndReason(t *testing.T) {
	for _, tc := range []struct {
		consumption, application string
		want                     bool
	}{
		{ConsumptionNotConsumed, ApplicationNotStarted, true},
		{ConsumptionUnknown, ApplicationUnknown, true},
		{ConsumptionConsumed, ApplicationUnknown, true},
		{ConsumptionConsumed, ApplicationNotApplied, true},
		{ConsumptionConsumed, ApplicationApplied, true},
		{ConsumptionUnknown, ApplicationNotApplied, false},
		{ConsumptionNotConsumed, ApplicationApplied, false},
		{ConsumptionConsumed, ApplicationNotStarted, false},
	} {
		if got := ValidReceiptPair(tc.consumption, tc.application); got != tc.want {
			t.Fatalf("pair=%s+%s got=%v want=%v", tc.consumption, tc.application, got, tc.want)
		}
	}
	for _, tc := range []struct {
		consumption, application, reason string
		want                             bool
	}{
		{ConsumptionConsumed, ApplicationNotApplied, ReasonBaselineChanged, true},
		{ConsumptionConsumed, ApplicationNotApplied, ReasonKeyConflict, true},
		{ConsumptionConsumed, ApplicationNotApplied, ReasonBelowSettled, true},
		{ConsumptionConsumed, ApplicationNotApplied, "OTHER", false},
		{ConsumptionUnknown, ApplicationNotApplied, ReasonBelowSettled, false},
		{ConsumptionUnknown, ApplicationUnknown, ReasonBelowSettled, false},
		{ConsumptionConsumed, ApplicationApplied, "", true},
	} {
		if got := ValidReason(tc.consumption, tc.application, tc.reason); got != tc.want {
			t.Fatalf("reason=%s/%s/%s got=%v", tc.consumption, tc.application, tc.reason, got)
		}
	}
}

// 消费与办理标识由原审批 ID 与摘要稳定派生，不随 HTTP 键变化。
func TestPrepareFulfillmentStableIDs(t *testing.T) {
	caller := quotaChangeCaller()
	caller.Action = "meter:quota-fulfill"
	first, err := PrepareFulfillment(caller, fulfillApprovalID, fulfillDigest, fulfillKey)
	if err != nil {
		t.Fatal(err)
	}
	again, err := PrepareFulfillment(caller, fulfillApprovalID, fulfillDigest, "other-key-0000001")
	if err != nil {
		t.Fatal(err)
	}
	if first.FulfillmentID != again.FulfillmentID || first.ConsumptionID != again.ConsumptionID {
		t.Fatal("handling and consumption identifiers must be stable across HTTP keys")
	}
	other, err := PrepareFulfillment(caller, fulfillApprovalID, fulfillOtherDigest, fulfillKey)
	if err != nil {
		t.Fatal(err)
	}
	if other.FulfillmentID == first.FulfillmentID || other.ConsumptionID != first.ConsumptionID {
		t.Fatal("different digest must change handling id but not consumption id")
	}
	for _, bad := range []struct {
		id, digest, key string
	}{
		{"bad/id", fulfillDigest, fulfillKey},
		{fulfillApprovalID, "W/\"etag\"", fulfillKey},
		{fulfillApprovalID, fulfillDigest, "short"},
	} {
		if _, err = PrepareFulfillment(caller, bad.id, bad.digest, bad.key); err == nil {
			t.Fatalf("invalid input must be rejected: %+v", bad)
		}
	}
}

// 消费未知只查原消费，不重复消费也不进入计量事务。
func TestFulfillQuotaChangeConsumptionBoundaries(t *testing.T) {
	facts := FulfillmentFacts{Scope: Scope{Tenant: "tenant-1", Environment: "prod"},
		ApprovalID: fulfillApprovalID, ConsumptionID: "consumption-1"}
	for _, tc := range []struct {
		name, state string
		err         error
		wantCode    int
		wantApply   int
	}{
		{"consumed", ConsumptionConsumed, nil, specconst.CodeSuccess, 1},
		{"unknown", ConsumptionUnknown, nil, specconst.CodeDependency, 0},
		{"not consumed", ConsumptionNotConsumed, nil, specconst.CodeConflict, 0},
		{"authority down", "", ErrTariffUnavailable, specconst.CodeDependency, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			consumption := &fakeConsumption{state: tc.state, err: tc.err}
			store := &fakeFulfillmentStore{outcome: appliedOutcome()}
			_, err := FulfillQuotaChange(context.Background(), consumption, store, facts)
			code, _ := Describe(err)
			if code != tc.wantCode || consumption.calls != 1 || store.applies != tc.wantApply ||
				consumption.seen != facts.ConsumptionID {
				t.Fatalf("code=%d calls=%d applies=%d seen=%s err=%v", code,
					consumption.calls, store.applies, consumption.seen, err)
			}
		})
	}
	store := &fakeFulfillmentStore{outcome: FulfillmentOutcome{Receipt: ReceiptFacts{
		ConsumptionState: ConsumptionUnknown, ApplicationState: ApplicationNotApplied}}}
	_, err := FulfillQuotaChange(context.Background(),
		&fakeConsumption{state: ConsumptionConsumed}, store, facts)
	code, _ := Describe(err)
	if code != specconst.CodeInternal {
		t.Fatalf("invalid persisted pair code=%d want=%d", code, specconst.CodeInternal)
	}
}

// 五种允许组合与组合外回执逐项映射，UNKNOWN+NOT_APPLIED 判内部约束违反。
func TestReadQuotaChangeReceiptCombinations(t *testing.T) {
	scope := Scope{Tenant: "tenant-1", Environment: "prod"}
	reason := ReasonBelowSettled
	for _, tc := range []struct {
		name, state, application, reason string
		found                            bool
		wantCode                         int
	}{
		{"not consumed", ConsumptionNotConsumed, ApplicationNotStarted, "", false, specconst.CodeSuccess},
		{"unknown", ConsumptionUnknown, ApplicationUnknown, "", false, specconst.CodeSuccess},
		{"consumed unknown", ConsumptionConsumed, ApplicationUnknown, "", false, specconst.CodeSuccess},
		{"consumed not applied", ConsumptionConsumed, ApplicationNotApplied, reason, true,
			specconst.CodeSuccess},
		{"consumed applied", ConsumptionConsumed, ApplicationApplied, "", true,
			specconst.CodeSuccess},
		{"unknown not applied", ConsumptionUnknown, ApplicationNotApplied, reason, true,
			specconst.CodeInternal},
		{"not consumed applied", ConsumptionNotConsumed, ApplicationApplied, "", true,
			specconst.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeFulfillmentStore{found: tc.found, receipt: ReceiptFacts{
				ApplicationState: tc.application}}
			if tc.reason != "" {
				store.receipt.ReasonCode = &tc.reason
			}
			got, err := ReadQuotaChangeReceipt(context.Background(),
				&fakeConsumption{state: tc.state}, store, scope, fulfillApprovalID)
			code, _ := Describe(err)
			if code != tc.wantCode {
				t.Fatalf("code=%d want=%d err=%v", code, tc.wantCode, err)
			}
			if tc.wantCode != specconst.CodeSuccess {
				return
			}
			if got.ConsumptionState != tc.state || got.ApplicationState != tc.application ||
				!ValidReceiptPair(got.ConsumptionState, got.ApplicationState) ||
				reasonTextOf(got.ReasonCode) != tc.reason {
				t.Fatalf("receipt=%+v", got)
			}
		})
	}
}

func reasonTextOf(reason *string) string {
	if reason == nil {
		return ""
	}
	return *reason
}
