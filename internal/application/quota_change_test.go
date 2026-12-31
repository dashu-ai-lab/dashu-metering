package application

import (
	"context"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 调额申请夹具只作输入规范化与授权端口边界断言，不写账户或账本。
const (
	quotaChangeKey = "quota-request-key-00001"
	quotaChangeDoc = `{"scope":{"project_ref":"project_001","environment_ref":"test"},` +
		`"subject_ref":"employee_001","unit":"TOKEN",` +
		`"period_start":"2026-12-20T00:00:00Z","period_end":"2026-12-21T00:00:00Z",` +
		`"absolute_limit":"1200","reason":"核准新的绝对额度"}`
	quotaChangeExpiry = "2026-12-21T00:00:00Z"
)

func quotaChangeCaller() Caller {
	return Caller{Service: "adapter-1", Action: "meter:quota-request",
		Tenant: "tenant-1", Environment: "prod"}
}

func withCondition(doc, extra string) string {
	return strings.Replace(doc, `"scope":{`, extra+`"scope":{`, 1)
}

func TestPrepareQuotaChange(t *testing.T) {
	for _, tc := range []struct {
		name, body, key string
		wantCode        int
	}{
		{"new account", quotaChangeDoc, quotaChangeKey, specconst.CodeSuccess},
		{"existing account", withCondition(quotaChangeDoc,
			`"account_id":"account-1","baseline_config_revision":"quota_config_001",`),
			quotaChangeKey, specconst.CodeSuccess},
		{"equal period", strings.Replace(quotaChangeDoc, `"period_end":"2026-12-21T00:00:00Z"`,
			`"period_end":"2026-12-20T00:00:00Z"`, 1), quotaChangeKey, specconst.CodeBadValue},
		{"reversed period", strings.Replace(quotaChangeDoc, `"period_start":"2026-12-20T00:00:00Z"`,
			`"period_start":"2026-12-22T00:00:00Z"`, 1), quotaChangeKey, specconst.CodeBadValue},
		{"only account id", withCondition(quotaChangeDoc, `"account_id":"account-1",`),
			quotaChangeKey, specconst.CodeBadValue},
		{"only revision", withCondition(quotaChangeDoc,
			`"baseline_config_revision":"quota_config_001",`), quotaChangeKey, specconst.CodeBadValue},
		{"etag as revision", withCondition(quotaChangeDoc,
			`"account_id":"account-1","baseline_config_revision":"W/\"quota_config_001\"",`),
			quotaChangeKey, specconst.CodeBadValue},
		{"reason over limit", strings.Replace(quotaChangeDoc, `"核准新的绝对额度"`,
			`"`+strings.Repeat("x", specconst.MaxReasonLength+1)+`"`, 1),
			quotaChangeKey, specconst.CodeBadValue},
		{"empty reason", strings.Replace(quotaChangeDoc, `"核准新的绝对额度"`, `""`, 1),
			quotaChangeKey, specconst.CodeBadValue},
		{"bad absolute limit", strings.Replace(quotaChangeDoc, `"absolute_limit":"1200"`,
			`"absolute_limit":"1e3"`, 1), quotaChangeKey, specconst.CodeBadValue},
		{"negative absolute limit", strings.Replace(quotaChangeDoc, `"absolute_limit":"1200"`,
			`"absolute_limit":"-1"`, 1), quotaChangeKey, specconst.CodeBadValue},
		{"unknown field", withCondition(quotaChangeDoc, `"spent":1,`),
			quotaChangeKey, specconst.CodeBadValue},
		{"short key", quotaChangeDoc, "short", specconst.CodeBadValue},
		{"bad period format", strings.Replace(quotaChangeDoc, `"period_start":"2026-12-20T00:00:00Z"`,
			`"period_start":"2026-12-20"`, 1), quotaChangeKey, specconst.CodeBadValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts, err := PrepareQuotaChange(quotaChangeCaller(), []byte(tc.body), tc.key)
			if tc.wantCode != specconst.CodeSuccess {
				code, _ := Describe(err)
				if err == nil || code != tc.wantCode || facts.Digest != "" {
					t.Fatalf("code=%d err=%v digest=%s want=%d", code, err, facts.Digest, tc.wantCode)
				}
				return
			}
			if err != nil || facts.Digest == "" || facts.ObjectID == "" ||
				facts.Key.Original != tc.key || facts.Scope.Tenant != "tenant-1" {
				t.Fatalf("facts=%+v err=%v", facts, err)
			}
			if !facts.NewAccount && facts.ObjectVersion == "" {
				t.Fatal("existing account must carry baseline config revision")
			}
			if facts.NewAccount && facts.ObjectVersion != "" {
				t.Fatal("new account must not carry baseline config revision")
			}
		})
	}
}

// 同一规范化输入生成同一摘要；不同输入、动作或调用方不共用摘要。
func TestQuotaChangeDigestStability(t *testing.T) {
	first, err := PrepareQuotaChange(quotaChangeCaller(), []byte(quotaChangeDoc), quotaChangeKey)
	if err != nil {
		t.Fatal(err)
	}
	again, err := PrepareQuotaChange(quotaChangeCaller(), []byte(quotaChangeDoc), quotaChangeKey)
	if err != nil {
		t.Fatal(err)
	}
	offset := strings.Replace(quotaChangeDoc, `"period_start":"2026-12-20T00:00:00Z"`,
		`"period_start":"2026-12-20T01:00:00+01:00"`, 1)
	equivalent, err := PrepareQuotaChange(quotaChangeCaller(), []byte(offset), quotaChangeKey)
	if err != nil {
		t.Fatal(err)
	}
	other, err := PrepareQuotaChange(quotaChangeCaller(),
		[]byte(strings.Replace(quotaChangeDoc, `"absolute_limit":"1200"`,
			`"absolute_limit":"1300"`, 1)), quotaChangeKey)
	if err != nil {
		t.Fatal(err)
	}
	if first.Digest != again.Digest || first.Digest != equivalent.Digest {
		t.Fatal("canonical input must produce a stable UTC-normalized digest")
	}
	if first.Digest == other.Digest {
		t.Fatal("different absolute limit must change the digest")
	}
}

type fakeApprovalAuthority struct {
	record ApprovalRecord
	err    error
	calls  int
	input  ApprovalInput
}

func (f *fakeApprovalAuthority) Create(_ context.Context, _ Scope,
	input ApprovalInput) (ApprovalRecord, error) {
	f.calls++
	f.input = input
	return f.record, f.err
}

func (f *fakeApprovalAuthority) Read(_ context.Context, _ Scope,
	id string) (ApprovalRecord, error) {
	out := f.record
	out.ID = id
	return out, f.err
}

type fakeQuotaPeriods struct {
	overlap bool
	err     error
	calls   int
}

func (f *fakeQuotaPeriods) Overlapping(context.Context, Scope, QuotaWindow) (bool, error) {
	f.calls++
	return f.overlap, f.err
}

func approvalRecord(digest, objectID, version string) ApprovalRecord {
	return ApprovalRecord{ID: "approval_quota_001", ObjectID: objectID,
		ObjectVersion: version, Digest: digest, Action: "quota.change",
		Status: "PENDING", ExpiresAtUTC: quotaChangeExpiry,
		AllowedActions: []string{"approval.read"}}
}

// 申请只登记审批输入摘要；重叠周期、权威回执不自洽与缺端口一律失败关闭。
func TestRequestQuotaChange(t *testing.T) {
	facts, err := PrepareQuotaChange(quotaChangeCaller(), []byte(quotaChangeDoc), quotaChangeKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		overlap  bool
		bad      func(*ApprovalRecord)
		noPorts  bool
		wantCode int
		wantCall int
	}{
		{"accepted", false, nil, false, specconst.CodeSuccess, 1},
		{"overlapping period", true, nil, false, specconst.CodeConflict, 0},
		{"digest mismatch", false, func(r *ApprovalRecord) { r.Digest = "sha256:" + strings.Repeat("a", 64) },
			false, specconst.CodeDependency, 1},
		{"wrong status", false, func(r *ApprovalRecord) { r.Status = "APPROVED" },
			false, specconst.CodeDependency, 1},
		{"missing ports", false, nil, true, specconst.CodeDependency, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := approvalRecord(facts.Digest, facts.ObjectID, facts.ObjectVersion)
			if tc.bad != nil {
				tc.bad(&record)
			}
			authority := &fakeApprovalAuthority{record: record}
			periods := &fakeQuotaPeriods{overlap: tc.overlap}
			var useAuthority ApprovalAuthority = authority
			var usePeriods QuotaPeriodReader = periods
			if tc.noPorts {
				useAuthority = nil
			}
			got, err := RequestQuotaChange(context.Background(), useAuthority, usePeriods, facts)
			code, _ := Describe(err)
			if code != tc.wantCode || authority.calls != tc.wantCall {
				t.Fatalf("code=%d calls=%d want=%d/%d err=%v", code, authority.calls,
					tc.wantCode, tc.wantCall, err)
			}
			if tc.wantCode != specconst.CodeSuccess {
				return
			}
			if got.ID != record.ID || authority.input.Digest != facts.Digest ||
				authority.input.NewAccount != true || periods.calls != 1 {
				t.Fatalf("record=%+v input=%+v periods=%d", got, authority.input, periods.calls)
			}
		})
	}
}
