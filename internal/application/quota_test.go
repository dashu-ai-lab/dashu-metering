package application

import (
	"context"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 余额读取正／反例只验证应用窄端口与领域不变量，不伪造权威数据源。
const quotaAsOf = "2026-12-20T04:02:00.123456Z"

type quotaFakeView struct {
	facts BalanceFacts
	found bool
	err   error
	calls int
}

func (f *quotaFakeView) Balance(context.Context, Scope, string) (BalanceFacts, bool, error) {
	f.calls++
	return f.facts, f.found, f.err
}

func quotaFacts() BalanceFacts {
	return BalanceFacts{AccountID: "account-1", Unit: "TOKEN", Limit: "100",
		Settled: "30", Reserved: "20", AsOfUTC: quotaAsOf, ConfigRevision: "quota_config_001"}
}

func TestReadQuotaBalance(t *testing.T) {
	for _, tc := range []struct {
		name, account, wantRemaining string
		wantCode                     int
		mutate                       func(*quotaFakeView)
		noView                       bool
	}{
		{"normal", "account-1", "50", specconst.CodeSuccess, nil, false},
		{"scale equivalence", "account-1", "70", specconst.CodeSuccess, func(v *quotaFakeView) {
			v.facts.Limit, v.facts.Settled, v.facts.Reserved = "100.00", "10.00", "20"
		}, false},
		{"over quota preserved", "account-1", "0", specconst.CodeSuccess, func(v *quotaFakeView) {
			v.facts.Settled, v.facts.Reserved = "80.00", "50"
		}, false},
		{"missing account", "account-1", "", specconst.CodeNotFound, func(v *quotaFakeView) {
			v.found = false
		}, false},
		{"invalid water mark", "account-1", "", specconst.CodeDependency, func(v *quotaFakeView) {
			v.facts.AsOfUTC = "unknown"
		}, false},
		{"etag as revision", "account-1", "", specconst.CodeDependency, func(v *quotaFakeView) {
			v.facts.ConfigRevision = `W/"quota_config_001"`
		}, false},
		{"cross domain mirror", "account-1", "", specconst.CodeDependency, func(v *quotaFakeView) {
			v.facts.AccountID = "other-account"
		}, false},
		{"invalid decimal", "account-1", "", specconst.CodeDependency, func(v *quotaFakeView) {
			v.facts.Reserved = "1e3"
		}, false},
		{"bad identifier", "bad/id", "", specconst.CodeBadValue, nil, false},
		{"dot identifier", ".", "", specconst.CodeBadValue, nil, false},
		{"nil view", "account-1", "", specconst.CodeDependency, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := &quotaFakeView{facts: quotaFacts(), found: true}
			if tc.mutate != nil {
				tc.mutate(view)
			}
			var port QuotaBalanceView
			if !tc.noView {
				port = view
			}
			facts, err := ReadQuotaBalance(context.Background(), port,
				Scope{Tenant: "tenant-1", Environment: "prod"}, tc.account)
			if tc.wantCode != specconst.CodeSuccess {
				code, _ := Describe(err)
				if err == nil || code != tc.wantCode {
					t.Fatalf("err=%v code=%d want=%d", err, code, tc.wantCode)
				}
				return
			}
			if err != nil || facts.Remaining != tc.wantRemaining {
				t.Fatalf("facts=%+v err=%v want remaining=%s", facts, err, tc.wantRemaining)
			}
			if facts.AsOfUTC != quotaAsOf || facts.ConfigRevision != view.facts.ConfigRevision {
				t.Fatal("water mark or config revision must not be forged")
			}
			if facts.Settled != view.facts.Settled || facts.Reserved != view.facts.Reserved {
				t.Fatal("settled and reserved must be preserved as authoritative facts")
			}
		})
	}
}
