package metering

import (
	"context"
	"errors"
	"testing"
	"time"
)

type usageDecisionFunc func(context.Context, UsageDecisionRequest) (UsageDecision, error)

func (f usageDecisionFunc) DecideUsage(ctx context.Context, r UsageDecisionRequest) (UsageDecision, error) {
	return f(ctx, r)
}

func TestLiveUsageAuthority(t *testing.T) {
	for _, tc := range []struct {
		name, pin string
		alter     func(*UsageDecision) error
		want      bool
		err       error
	}{
		{name: "same decision revision", pin: "r1", want: true},
		{name: "not pinned", err: PolicyDown},
		{"object denied", "r1", func(d *UsageDecision) error { d.Allowed = false; return nil }, false, nil},
		{"revision drift", "r1", func(d *UsageDecision) error {
			d.Revision = "r2"
			return nil
		}, false, Forbidden},
		{"different object", "r1", func(d *UsageDecision) error {
			d.Request.InvocationID = "other"
			return nil
		}, false, PolicyDown},
		{"missing revision", "r1", func(d *UsageDecision) error {
			d.Revision = ""
			return nil
		}, false, PolicyDown},
		{"source offline", "r1", func(_ *UsageDecision) error {
			return errors.New("offline")
		}, false, PolicyDown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decide := func(_ context.Context, r UsageDecisionRequest) (UsageDecision, error) {
				if r.Kind != usageObjectDecision || r.ExpectedRevision != "r1" ||
					r.Subject != "operator" ||
					r.Employee != "target" || r.ResourceVersion != "v1" {
					t.Fatalf("unexpected decision request: %+v", r)
				}
				d := UsageDecision{Request: r, Revision: "r1", Allowed: true}
				if tc.alter == nil {
					return d, nil
				}
				err := tc.alter(&d)
				return d, err
			}
			a, err := NewLiveUsageAuthority(usageDecisionFunc(decide), "bff")
			if err != nil {
				t.Fatal(err)
			}
			p := Principal{Client: "bff", Subject: "operator", Scope: Scope{"tenant", "test"}}
			f := UsageFact{InvocationID: "invocation", Resource: "resource", ResourceVersion: "v1",
				Employee: "target"}
			ctx := withUsageRevision(context.Background(), tc.pin)
			got, err := a.AuthorizeUsageFact(ctx, p, usageDetailAction, f)
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("visible=%v error=%v; want %v, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

// 真实数据库、真实计量调用路径，只有外部授权权威通过端口注入。
// 第二个对象返回不同修订时，已判权的第一条也不能进入成功报表。
func TestPostgresUsageAuthorityRejectsMixedRevisions(t *testing.T) {
	ctx, writeDB, readDB := postgresMeteringFixture(t)
	c := pgTaskCommand(t, ctx, writeDB, "revision-tenant")
	c.Request.Bound.Units = 10
	writer := PostgresReservations{DB: writeDB}
	settleReportCall(t, ctx, writer, c)
	c.InvocationRef = "second-object"
	if _, err := writer.ReserveTask(ctx, c); err != nil {
		t.Fatal(err)
	}
	calls := 0
	source := usageDecisionFunc(func(_ context.Context, r UsageDecisionRequest) (UsageDecision, error) {
		d := UsageDecision{Request: r, Revision: "one", Allowed: true}
		if r.Kind == usageObjectDecision {
			calls++
			if r.ExpectedRevision != "one" || r.Employee != c.Principal.Subject {
				t.Fatalf("unexpected object check: %+v", r)
			}
			if calls == 2 {
				d.Revision = "two"
			}
		}
		return d, nil
	})
	a, err := NewLiveUsageAuthority(source, c.Principal.Client)
	if err != nil {
		t.Fatal(err)
	}
	q := UsageReadQuery{Principal: c.Principal, From: time.Now().Add(-time.Hour), To: time.Now().Add(time.Hour)}
	rows, asOf, err := (PostgresReservations{DB: readDB}).ReadEmployeeUsage(ctx, q, a)
	if !errors.Is(err, Forbidden) || rows != nil || !asOf.IsZero() || calls != 2 {
		t.Fatalf("mixed-revision result: rows=%v asOf=%v err=%v calls=%d", rows, asOf, err, calls)
	}
}
