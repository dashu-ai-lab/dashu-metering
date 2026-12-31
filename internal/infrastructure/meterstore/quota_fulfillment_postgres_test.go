package meterstore

import (
	"context"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 隔离库办理正／反例只作本地事务与命令表自洽证据，不作门禁放行证据。
const (
	fulfillApproval   = "approval_quota_001"
	fulfillKey        = "quota-fulfill-key-0001"
	fulfillRequestKey = "quota-request-key-00001"
)

func fulfillCaller() application.Caller {
	return application.Caller{Service: "adapter-1", Action: "meter:quota-request",
		Tenant: isoTenant, Environment: isoEnv}
}

func fulfillDoc(account, revision, limit, scope string) string {
	doc := `{"scope":{"project_ref":"` + scope + `"},"subject_ref":"employee-1",` +
		`"unit":"amount","period_start":"2026-12-20T00:00:00Z",` +
		`"period_end":"2026-12-21T00:00:00Z","absolute_limit":"` + limit + `",` +
		`"reason":"核准新的绝对额度"}`
	if account != "" {
		doc = strings.Replace(doc, `"scope":{`, `"account_id":"`+account+`",`+
			`"baseline_config_revision":"`+revision+`","scope":{`, 1)
	}
	return doc
}

func fulfillFacts(t *testing.T, store *QuotaChangeStore, scope application.Scope,
	account, revision, limit, project string) application.FulfillmentFacts {
	t.Helper()
	ctx := context.Background()
	doc := fulfillDoc(account, revision, limit, project)
	facts, err := application.PrepareQuotaChange(fulfillCaller(), []byte(doc), fulfillRequestKey)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SaveApproval(ctx, scope, facts, fulfillApproval); err != nil {
		t.Fatal(err)
	}
	caller := fulfillCaller()
	caller.Action = "meter:quota-fulfill"
	out, err := application.PrepareFulfillment(caller, fulfillApproval, facts.Digest, fulfillKey)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func fulfillSeed(t *testing.T, store *MeterStore, scope application.Scope,
	account, root string, withLedger bool) {
	t.Helper()
	ctx := context.Background()
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		row := isoAccount(account, "100")
		row.RootRef = root
		if err := tx.InsertAccount(ctx, row); err != nil {
			return err
		}
		if !withLedger {
			return nil
		}
		invocation := isoUUID(0x78)
		if err := tx.InsertInvocation(ctx, isoInvocation(invocation)); err != nil {
			return err
		}
		if err := tx.AppendLedger(ctx, isoLedger(isoUUID(0x79), account, invocation,
			"fulfill-hold", "80", domain.LedgerHold)); err != nil {
			return err
		}
		return tx.AppendLedger(ctx, isoLedger(isoUUID(0x7a), account, invocation,
			"fulfill-settle", "50", domain.LedgerSettle))
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestQuotaFulfillmentApplyAndRecovery(t *testing.T) {
	db, meter, scope := isoStore(t)
	account := isoUUID(0x7b)
	fulfillSeed(t, meter, scope, account, "root-1", true)
	store, err := NewQuotaChangeStore(db)
	if err != nil {
		t.Fatal(err)
	}
	facts := fulfillFacts(t, store, scope, account, "1", "200", "project_001")
	outcome, err := store.Apply(context.Background(), scope, facts)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Code != specconst.CodeSuccess || outcome.Balance == nil ||
		outcome.Receipt.ApplicationState != application.ApplicationApplied ||
		outcome.Receipt.ConsumptionState != application.ConsumptionConsumed ||
		!domain.EqualDecimal(outcome.Balance.Limit, "200") ||
		outcome.Balance.ConfigRevision != "2" || outcome.Balance.Remaining != "70" {
		t.Fatalf("outcome=%+v", outcome)
	}
	// 提交应答丢失后以原办理标识重试：只查回原回执，不二次改账户。
	again, err := store.Apply(context.Background(), scope, facts)
	if err != nil {
		t.Fatal(err)
	}
	if again.Code != specconst.CodeSuccess || again.Balance == nil ||
		again.Balance.ConfigRevision != "2" || again.Receipt.FulfillmentID == nil ||
		*again.Receipt.FulfillmentID != facts.FulfillmentID {
		t.Fatalf("recovery=%+v", again)
	}
	var revision, limit string
	err = db.QueryRowContext(context.Background(),
		`SELECT config_revision::text, absolute_limit::text FROM meter.accounts
        WHERE environment_ref=$1 AND tenant_id=$2 AND account_id=$3::uuid`,
		scope.Environment, scope.Tenant, account).Scan(&revision, &limit)
	if err != nil || revision != "2" || !domain.EqualDecimal(limit, "200") {
		t.Fatalf("revision=%s limit=%s err=%v", revision, limit, err)
	}
	receipt, found, err := store.Receipt(context.Background(), scope, fulfillApproval)
	if err != nil || !found || receipt.ApplicationState != application.ApplicationApplied ||
		receipt.FulfillmentID == nil || *receipt.FulfillmentID != facts.FulfillmentID {
		t.Fatalf("receipt=%+v found=%v err=%v", receipt, found, err)
	}
}

func TestQuotaFulfillmentNotAppliedReasons(t *testing.T) {
	for _, tc := range []struct {
		name, account, revision, limit, project, root, want string
	}{
		{"below settled plus held", isoUUID(0x7c), "1", "100", "project_001", "root-1",
			application.ReasonBelowSettled},
		{"baseline changed", isoUUID(0x7c), "2", "200", "project_001", "root-1",
			application.ReasonBaselineChanged},
		{"new key conflict", "", "", "200", "root-1", "|root-1||",
			application.ReasonKeyConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, meter, scope := isoStore(t)
			account := tc.account
			if account == "" {
				account = isoUUID(0x7d)
			}
			fulfillSeed(t, meter, scope, account, tc.root, tc.name == "below settled plus held")
			store, err := NewQuotaChangeStore(db)
			if err != nil {
				t.Fatal(err)
			}
			facts := fulfillFacts(t, store, scope, tc.account, tc.revision, tc.limit, tc.project)
			outcome, err := store.Apply(context.Background(), scope, facts)
			if err != nil {
				t.Fatal(err)
			}
			if outcome.Code != specconst.CodeConflict || outcome.Balance != nil ||
				outcome.Receipt.ApplicationState != application.ApplicationNotApplied ||
				outcome.Receipt.ReasonCode == nil || *outcome.Receipt.ReasonCode != tc.want {
				t.Fatalf("outcome=%+v want=%s", outcome, tc.want)
			}
			receipt, found, err := store.Receipt(context.Background(), scope, fulfillApproval)
			if err != nil || !found || receipt.ReasonCode == nil || *receipt.ReasonCode != tc.want {
				t.Fatalf("persisted receipt=%+v found=%v err=%v", receipt, found, err)
			}
			var rows int
			err = db.QueryRowContext(context.Background(),
				`SELECT count(*) FROM meter.accounts WHERE environment_ref=$1 AND tenant_id=$2`,
				scope.Environment, scope.Tenant).Scan(&rows)
			if err != nil || rows != 1 {
				t.Fatalf("accounts=%d err=%v (not applied must not add accounts)", rows, err)
			}
			// 权威消费结论未知时，持久 NOT_APPLIED 组合判为内部约束违反。
			_, err = application.ReadQuotaChangeReceipt(context.Background(),
				unknownConsumption{}, store, scope, fulfillApproval)
			code, _ := application.Describe(err)
			if code != specconst.CodeInternal {
				t.Fatalf("UNKNOWN+NOT_APPLIED code=%d want=%d", code, specconst.CodeInternal)
			}
		})
	}
}

type unknownConsumption struct{}

func (unknownConsumption) State(context.Context, application.Scope,
	string) (string, error) {
	return application.ConsumptionUnknown, nil
}

func TestQuotaFulfillmentMissingApproval(t *testing.T) {
	db, _, scope := isoStore(t)
	store, err := NewQuotaChangeStore(db)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := application.PrepareFulfillment(fulfillCaller(), fulfillApproval,
		"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", fulfillKey)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Apply(context.Background(), scope, facts)
	code, _ := application.Describe(err)
	if code != specconst.CodeNotFound {
		t.Fatalf("code=%d want=%d err=%v", code, specconst.CodeNotFound, err)
	}
}
