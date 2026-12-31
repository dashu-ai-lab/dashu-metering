package main

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/dbconn"
	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/meterstore"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

const cmdQuotaChangeDoc = `{"scope":{"project_ref":"project_001","environment_ref":"test"},` +
	`"subject_ref":"employee_001","unit":"TOKEN",` +
	`"period_start":"2026-12-20T00:00:00Z","period_end":"2026-12-21T00:00:00Z",` +
	`"absolute_limit":"1200","reason":"核准新的绝对额度"}`

type cmdFakeAuthority struct {
	calls        int
	reads        int
	replayDigest string
}

func (a *cmdFakeAuthority) Create(_ context.Context, _ application.Scope,
	input application.ApprovalInput) (application.ApprovalRecord, error) {
	a.calls++
	return cmdFakeApproval("approval_quota_001", input.Digest, input.ObjectID,
		input.ObjectVersion), nil
}

func (a *cmdFakeAuthority) Read(_ context.Context, _ application.Scope,
	id string) (application.ApprovalRecord, error) {
	a.reads++
	return cmdFakeApproval(id, a.replayDigest, "account-1", "1"), nil
}

func cmdFakeApproval(id, digest, objectID, version string) application.ApprovalRecord {
	return application.ApprovalRecord{ID: id, ObjectID: objectID,
		ObjectVersion: version, Digest: digest, Action: "quota.change",
		Status: "PENDING", ExpiresAtUTC: "2026-12-21T00:00:00Z",
		AllowedActions: []string{"approval.read"}}
}

type cmdFakeWriter struct {
	calls  int
	digest string
	found  bool
}

func (w *cmdFakeWriter) RequestDigest(context.Context, application.Scope,
	application.QuotaChangeFacts) (string, string, bool, error) {
	return w.digest, "approval_quota_001", w.found, nil
}

func (w *cmdFakeWriter) SaveApproval(context.Context, application.Scope,
	application.QuotaChangeFacts, string) error {
	w.calls++
	return nil
}

type cmdFakePeriods struct{ overlap bool }

func (p cmdFakePeriods) Overlapping(context.Context, application.Scope,
	application.QuotaWindow) (bool, error) {
	return p.overlap, nil
}

func cmdQuotaCaller() application.Caller {
	return application.Caller{Service: "adapter-1", Action: "meter:quota-request",
		Tenant: "tenant-1", Environment: "prod"}
}

func cmdQuotaHeaders() http.Header {
	h := http.Header{}
	h.Set(specconst.HeaderIdempotency, "quota-request-key-00001")
	return h
}

// 申请服务返回 201 与指向新审批对象的 Location，八字段 Approval 与输入摘要绑定。
func TestQuotaRequestServiceCreated(t *testing.T) {
	authority := &cmdFakeAuthority{}
	service := quotaRequestService(authority, cmdFakePeriods{}, &cmdFakeWriter{})
	result := service(context.Background(), cmdQuotaCaller(), "",
		[]byte(cmdQuotaChangeDoc), cmdQuotaHeaders(), nil)
	if result.Status != specconst.StatusCreated || result.Code != specconst.CodeSuccess {
		t.Fatalf("result=%+v", result)
	}
	approval, ok := result.Data.(transport.Approval)
	if !ok || approval.ID != "approval_quota_001" || approval.Status != "PENDING" ||
		!transport.ValidDigest(approval.InputDigest) || len(approval.AllowedActions) != 1 {
		t.Fatalf("approval=%+v ok=%v", result.Data, ok)
	}
	if result.Headers.Get("Location") != quotaRequestLocation+approval.ID || authority.calls != 1 {
		t.Fatalf("headers=%v calls=%d", result.Headers, authority.calls)
	}
}

// 非法周期、非成对条件、超限 reason 与重叠周期都不创建审批对象。
func TestQuotaRequestServiceRejections(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		overlap    bool
		noPorts    bool
		want       int
	}{
		{"equal period", strings.Replace(cmdQuotaChangeDoc,
			`"period_end":"2026-12-21T00:00:00Z"`, `"period_end":"2026-12-20T00:00:00Z"`, 1),
			false, false, specconst.CodeBadValue},
		{"unpaired condition", strings.Replace(cmdQuotaChangeDoc, `"scope":{`,
			`"account_id":"account-1","scope":{`, 1), false, false, specconst.CodeBadValue},
		{"reason over limit", strings.Replace(cmdQuotaChangeDoc, `"核准新的绝对额度"`,
			`"`+strings.Repeat("x", specconst.MaxReasonLength+1)+`"`, 1),
			false, false, specconst.CodeBadValue},
		{"overlapping period", cmdQuotaChangeDoc, true, false, specconst.CodeConflict},
		{"missing approval authority", cmdQuotaChangeDoc, false, true, specconst.CodeDependency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority := &cmdFakeAuthority{}
			var port application.ApprovalAuthority = authority
			if tc.noPorts {
				port = nil
			}
			service := quotaRequestService(port, cmdFakePeriods{overlap: tc.overlap}, &cmdFakeWriter{})
			result := service(context.Background(), cmdQuotaCaller(), "",
				[]byte(tc.body), cmdQuotaHeaders(), nil)
			if result.Code != tc.want || result.Data != nil || result.Headers != nil {
				t.Fatalf("result=%+v want=%d", result, tc.want)
			}
			if tc.name != "missing approval authority" && authority.calls != 0 {
				t.Fatalf("approval authority calls=%d want=0", authority.calls)
			}
		})
	}
}

// 同键异参按 409002 拒绝且不创建第二份 Approval；同键同参只读回原审批。
func TestQuotaRequestServiceReplaySemantics(t *testing.T) {
	facts, err := application.PrepareQuotaChange(cmdQuotaCaller(),
		[]byte(cmdQuotaChangeDoc), "quota-request-key-00001")
	if err != nil {
		t.Fatal(err)
	}
	other := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name       string
		writer     *cmdFakeWriter
		want       int
		createCall int
		readCall   int
		saveCall   int
	}{
		{"different digest", &cmdFakeWriter{digest: other, found: true},
			specconst.CodeReplayClash, 0, 0, 0},
		{"same digest", &cmdFakeWriter{digest: facts.Digest, found: true},
			specconst.CodeSuccess, 0, 1, 0},
		{"no replay", &cmdFakeWriter{}, specconst.CodeSuccess, 1, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority := &cmdFakeAuthority{replayDigest: facts.Digest}
			service := quotaRequestService(authority, cmdFakePeriods{}, tc.writer)
			result := service(context.Background(), cmdQuotaCaller(), "",
				[]byte(cmdQuotaChangeDoc), cmdQuotaHeaders(), nil)
			if result.Code != tc.want || authority.calls != tc.createCall ||
				authority.reads != tc.readCall || tc.writer.calls != tc.saveCall {
				t.Fatalf("result=%+v creates=%d reads=%d saves=%d want=%d/%d/%d/%d",
					result, authority.calls, authority.reads, tc.writer.calls, tc.want,
					tc.createCall, tc.readCall, tc.saveCall)
			}
			if tc.want != specconst.CodeSuccess {
				if result.Data != nil || result.Headers != nil {
					t.Fatalf("clash must not create a second approval: %+v", result)
				}
				return
			}
			if result.Status != specconst.StatusCreated ||
				result.Headers.Get("Location") != quotaRequestLocation+"approval_quota_001" {
				t.Fatalf("result=%+v", result)
			}
		})
	}
}

// 隔离库断言申请链路 0 次账户／账本写入；缺 DSN 时精确跳过，不作放行证据。
func TestQuotaRequestServiceWritesNoAccountsOrLedger(t *testing.T) {
	dsn := os.Getenv("METERING_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set METERING_TEST_POSTGRES_DSN for the isolated no-write assertion")
	}
	db, err := dbconn.OpenDB(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 按本次调用的可信作用域计数，避免与隔离库其他包的独立夹具相互干扰。
	caller := cmdQuotaCaller()
	counts := func() (int, int) {
		var accounts, ledger int
		if err = db.QueryRow(`SELECT count(*) FROM meter.accounts
            WHERE environment_ref=$1 AND tenant_id=$2`, caller.Environment,
			caller.Tenant).Scan(&accounts); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(`SELECT count(*) FROM meter.ledger
            WHERE environment_ref=$1 AND tenant_id=$2`, caller.Environment,
			caller.Tenant).Scan(&ledger); err != nil {
			t.Fatal(err)
		}
		return accounts, ledger
	}
	beforeAccounts, beforeLedger := counts()
	periods, err := meterstore.NewQuotaPeriods(db)
	if err != nil {
		t.Fatal(err)
	}
	service := quotaRequestService(&cmdFakeAuthority{}, periods, &cmdFakeWriter{})
	result := service(context.Background(), cmdQuotaCaller(), "",
		[]byte(cmdQuotaChangeDoc), cmdQuotaHeaders(), nil)
	afterAccounts, afterLedger := counts()
	if result.Status != specconst.StatusCreated || beforeAccounts != afterAccounts ||
		beforeLedger != afterLedger {
		t.Fatalf("status=%d accounts=%d/%d ledger=%d/%d", result.Status,
			beforeAccounts, afterAccounts, beforeLedger, afterLedger)
	}
}
