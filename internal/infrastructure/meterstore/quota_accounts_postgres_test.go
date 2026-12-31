package meterstore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 隔离库只验证只读投影与命令表自洽，不作门禁放行或真实联验证据。
const quotaRequestCountSQL = `SELECT count(*) FROM meter.reservation_commands
    WHERE environment_ref=$1 AND tenant_id=$2 AND operation_kind=$3`

// 账户配置投影只按当前作用域稳定排序；筛选缺省不扩大范围，页尾游标判定不返回额外项。
func TestQuotaAccountReaderIsolatedProjection(t *testing.T) {
	db, store, scope := isoStore(t)
	ctx := context.Background()
	first, second := isoUUID(0x81), isoUUID(0x82)
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		personal := isoAccount(first, "100")
		personal.SubjectRef, personal.RootRef = "employee-1", "root-1"
		if err := tx.InsertAccount(ctx, personal); err != nil {
			return err
		}
		project := isoAccount(second, "200")
		project.SubjectKind, project.SubjectRef, project.RootRef = "project", "employee-1", "root-2"
		return tx.InsertAccount(ctx, project)
	})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := NewQuotaAccountReader(db)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := reader.Summary(ctx, scope, application.QuotaListFilters{Limit: 1})
	if err != nil || strings.HasPrefix(summary, "0:") {
		t.Fatalf("summary=%s err=%v", summary, err)
	}
	pageOne, more, err := reader.Page(ctx, scope, application.QuotaListFilters{Limit: 1}, 0)
	if err != nil || !more || len(pageOne) != 1 {
		t.Fatalf("page=%+v more=%v err=%v", pageOne, more, err)
	}
	pageTwo, more, err := reader.Page(ctx, scope, application.QuotaListFilters{Limit: 1}, 1)
	if err != nil || more || len(pageTwo) != 1 {
		t.Fatalf("page=%+v more=%v err=%v", pageTwo, more, err)
	}
	if pageOne[0].ID >= pageTwo[0].ID || pageOne[0].Scope.ProjectRef != "root-1" ||
		pageOne[0].SubjectRef != "employee-1" || pageOne[0].Unit != "amount" ||
		pageOne[0].Limit == "" || pageOne[0].PeriodStart == "" || pageOne[0].PeriodEnd == "" {
		t.Fatalf("unstable or incomplete projection: %+v / %+v", pageOne[0], pageTwo[0])
	}
	for _, tc := range []struct {
		name    string
		scope   application.Scope
		filters application.QuotaListFilters
		want    int
		more    bool
	}{
		{"project filter", scope, application.QuotaListFilters{Limit: 1, ProjectRef: "root-2"}, 1, false},
		{"subject filter", scope, application.QuotaListFilters{Limit: 1, SubjectRef: "employee-1"},
			1, true},
		{"other tenant", application.Scope{Tenant: isoOtherTenant, Environment: isoEnv},
			application.QuotaListFilters{Limit: 1}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, more, err := reader.Page(ctx, tc.scope, tc.filters, 0)
			if err != nil || len(items) != tc.want || more != tc.more {
				t.Fatalf("items=%+v more=%v err=%v want=%d/%v", items, more, err,
					tc.want, tc.more)
			}
		})
	}
	if _, err := NewQuotaAccountReader(nil); err == nil {
		t.Fatal("nil connection must be rejected")
	}
}

// 同键异参按 409002 拒绝，不覆盖原摘要、不推断前次申请未执行、不新增命令行。
func TestQuotaRequestDigestClashIsolated(t *testing.T) {
	db, _, scope := isoStore(t)
	ctx := context.Background()
	store, err := NewQuotaChangeStore(db)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := application.PrepareQuotaChange(fulfillCaller(),
		[]byte(fulfillDoc("", "", "1200", "root-1")), fulfillRequestKey)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SaveApproval(ctx, scope, facts, fulfillApproval); err != nil {
		t.Fatal(err)
	}
	digest, approvalID, found, err := store.RequestDigest(ctx, scope, facts)
	if err != nil || !found || digest != facts.Digest || approvalID != fulfillApproval {
		t.Fatalf("digest=%s id=%s found=%v err=%v", digest, approvalID, found, err)
	}
	other, err := application.PrepareQuotaChange(fulfillCaller(),
		[]byte(fulfillDoc("", "", "1300", "root-1")), fulfillRequestKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = application.CheckQuotaChangeReplay(ctx, store, other); err == nil {
		t.Fatal("same key with different absolute_limit must be rejected")
	} else {
		code, _ := application.Describe(err)
		if code != specconst.CodeReplayClash {
			t.Fatalf("code=%d want=%d", code, specconst.CodeReplayClash)
		}
	}
	if err = store.SaveApproval(ctx, scope, other, "approval_other_001"); !errors.Is(err,
		application.ErrReplayClash) {
		t.Fatalf("err=%v want replay clash", err)
	}
	if err = store.SaveApproval(ctx, scope, facts, fulfillApproval); err != nil {
		t.Fatalf("same key same digest must stay idempotent: %v", err)
	}
	var rows int
	if err = db.QueryRowContext(ctx, quotaRequestCountSQL, scope.Environment, scope.Tenant,
		application.QuotaRequestKind).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("request rows=%d err=%v want=1", rows, err)
	}
	if _, _, err = application.CheckQuotaChangeReplay(ctx, store, facts); err != nil {
		t.Fatal(err)
	}
	if _, err = application.ReadQuotaChangeApproval(ctx, nil, facts,
		fulfillApproval); err == nil {
		t.Fatal("unassembled approval authority must fail closed")
	} else if code, _ := application.Describe(err); code != specconst.CodeDependency {
		t.Fatalf("code=%d want=%d", code, specconst.CodeDependency)
	}
}
