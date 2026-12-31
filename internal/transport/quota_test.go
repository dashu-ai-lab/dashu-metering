package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 额度组夹具只作契约与信封断言；生产装配不含 Mock 服务或示例数据。
const (
	quotaKey        = "quota-command-key-000001"
	quotaApprovalID = "approval_quota_001"
	quotaDigest     = "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	quotaAsOf       = "2026-12-20T04:02:00.123456Z"
	quotaRevision   = "quota_config_001"
	quotaAccount    = "account-1"
	quotaRequestDoc = `{"scope":{"project_ref":"project_001"},"subject_ref":"employee_001",` +
		`"unit":"TOKEN","period_start":"2026-12-20T00:00:00Z",` +
		`"period_end":"2026-12-21T00:00:00Z","absolute_limit":"1200","reason":"核准新的绝对额度"}`
	quotaFulfillDoc = `{"input_digest":"` + quotaDigest + `"}`
)

var quotaTestOps = map[string]bool{
	listQuotaAccountsOp: true, getQuotaBalanceOp: true, requestQuotaChangeOp: true,
	fulfillQuotaChangeOp: true, readQuotaChangeReceiptOp: true,
}

type quotaFakeView struct {
	facts application.BalanceFacts
	found bool
	calls int
}

func (f *quotaFakeView) Balance(context.Context, application.Scope,
	string) (application.BalanceFacts, bool, error) {
	f.calls++
	return f.facts, f.found, nil
}

type quotaFakeService struct {
	result QuotaResult
	calls  int
}

func (s *quotaFakeService) call(context.Context, application.Caller, string,
	[]byte, http.Header, url.Values) QuotaResult {
	s.calls++
	return s.result
}

func quotaCaller() application.Caller {
	return application.Caller{Service: "adapter-1", Subject: "employee-1",
		Tenant: "tenant-1", Environment: "prod"}
}

func quotaTestRouter(t *testing.T, h *QuotaHandlers, audience string) *Router {
	t.Helper()
	handlers := make(map[string]http.HandlerFunc, len(Operations))
	for _, op := range Operations {
		if quotaTestOps[op.ID] {
			handlers[op.ID] = h.Handler(op.ID)
		} else {
			handlers[op.ID] = func(http.ResponseWriter, *http.Request) {}
		}
	}
	guard := func(op Operation, next http.HandlerFunc) http.HandlerFunc {
		caller := quotaCaller()
		caller.Audience = op.Audience
		if audience != "" {
			caller.Audience = audience
		}
		caller.Action, caller.Mode = op.Action, op.Mode
		return testAuthorizer(fakeIdentity{caller: caller}, fakeAuthority{ok: true}).Guard(op, next)
	}
	router, err := NewRouter(handlers, guard)
	if err != nil {
		t.Fatal(err)
	}
	return router
}

// quotaDo 统一装配服务身份、mTLS 与必填头，再按操作发出请求。
func quotaDo(router *Router, op, method, target, body string,
	mutate func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer signed")
	r.Header.Set(specconst.HeaderGovernance, "delegated")
	if quotaWriteOps[op] {
		r.Header.Set(specconst.HeaderIdempotency, quotaKey)
	}
	r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{Raw: []byte("leaf")}}}}
	r.SetPathValue("account_id", quotaAccount)
	r.SetPathValue("approval_id", quotaApprovalID)
	if mutate != nil {
		mutate(r)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func quotaBody(t *testing.T, w *httptest.ResponseRecorder) (Envelope, map[string]any) {
	t.Helper()
	var envelope Envelope
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v body=%s", err, w.Body.String())
	}
	data, _ := envelope.Data.(map[string]any)
	return envelope, data
}

func quotaApprovalDoc() Approval {
	return Approval{ID: quotaApprovalID, ObjectID: quotaAccount, ObjectVersion: quotaRevision,
		InputDigest: quotaDigest, Action: "quota.change", Status: "PENDING",
		ExpiresAt: "2026-12-21T00:00:00Z", AllowedActions: []string{"approval.read"}}
}

func quotaLocation() http.Header {
	h := http.Header{}
	h.Set("Location", quotaLocationPrefix+quotaApprovalID)
	return h
}

func quotaDefaultBody(op string) string {
	switch op {
	case requestQuotaChangeOp:
		return quotaRequestDoc
	case fulfillQuotaChangeOp:
		return quotaFulfillDoc
	default:
		return ""
	}
}

func quotaDefaultMethod(op string) string {
	if quotaWriteOps[op] {
		return http.MethodPost
	}
	return http.MethodGet
}

func quotaDefaultTarget(op string) string {
	switch op {
	case getQuotaBalanceOp:
		return specconst.PrefixInternalV1 + "/quota-accounts/" + quotaAccount + "/balance"
	case fulfillQuotaChangeOp:
		return quotaLocationPrefix + quotaApprovalID + "/fulfillments"
	case readQuotaChangeReceiptOp:
		return quotaLocationPrefix + quotaApprovalID
	case requestQuotaChangeOp:
		return specconst.PrefixInternalV1 + "/quota-change-requests"
	default:
		return specconst.PrefixInternalV1 + "/quota-accounts"
	}
}

// 必填头、受众分流、ETag 冒充与未知路径逐项按已登记码失败关闭。
func TestQuotaContractRejections(t *testing.T) {
	for _, tc := range []struct {
		name, op, audience, body string
		mutate                   func(*http.Request)
		want                     int
	}{
		{"missing governance", listQuotaAccountsOp, "", "", func(r *http.Request) {
			r.Header.Del(specconst.HeaderGovernance)
		}, specconst.CodeMissingInput},
		{"duplicate governance", listQuotaAccountsOp, "", "", func(r *http.Request) {
			r.Header.Add(specconst.HeaderGovernance, "second")
		}, specconst.CodeBadValue},
		{"missing idempotency", requestQuotaChangeOp, "", quotaRequestDoc, func(r *http.Request) {
			r.Header.Del(specconst.HeaderIdempotency)
		}, specconst.CodeMissingInput},
		{"short idempotency", requestQuotaChangeOp, "", quotaRequestDoc, func(r *http.Request) {
			r.Header.Set(specconst.HeaderIdempotency, "short")
		}, specconst.CodeBadValue},
		{"duplicate idempotency", requestQuotaChangeOp, "", quotaRequestDoc, func(r *http.Request) {
			r.Header.Add(specconst.HeaderIdempotency, quotaKey)
		}, specconst.CodeBadFormat},
		{"if-match on request", requestQuotaChangeOp, "", quotaRequestDoc, func(r *http.Request) {
			r.Header.Set("If-Match", `"quota_config_001"`)
		}, specconst.CodeBadValue},
		{"if-match on fulfillment", fulfillQuotaChangeOp, "", quotaFulfillDoc, func(r *http.Request) {
			r.Header.Set("If-Match", `"quota_config_001"`)
		}, specconst.CodeBadValue},
		{"if-none-match on balance", getQuotaBalanceOp, "", "", func(r *http.Request) {
			r.Header.Set("If-None-Match", "*")
		}, specconst.CodeBadValue},
		{"etag header on receipt", readQuotaChangeReceiptOp, "", "", func(r *http.Request) {
			r.Header.Set("ETag", `"quota_config_001"`)
		}, specconst.CodeBadValue},
		{"balance with pagination", getQuotaBalanceOp, "", "", func(r *http.Request) {
			r.URL.RawQuery = "limit=50"
		}, specconst.CodeBadValue},
		{"read with body", listQuotaAccountsOp, "", `{}`, nil, specconst.CodeBadFormat},
		{"quota audience on balance", getQuotaBalanceOp, specconst.AudienceQuota, "", nil,
			specconst.CodeForbidden},
		{"read audience on quota list", listQuotaAccountsOp, specconst.AudienceRead, "", nil,
			specconst.CodeForbidden},
		{"unknown fields", requestQuotaChangeOp, "", `{"scope":{},"spent":1}`, nil,
			specconst.CodeBadFormat},
		{"missing required field", requestQuotaChangeOp, "", `{"scope":{}}`, nil,
			specconst.CodeMissingInput},
		{"condition fields not paired", requestQuotaChangeOp, "",
			strings.Replace(quotaRequestDoc, `"scope":{`, `"account_id":"account-1","scope":{`, 1), nil,
			specconst.CodeBadValue},
		{"etag as config revision", requestQuotaChangeOp, "",
			strings.Replace(quotaRequestDoc, `"scope":{`,
				`"account_id":"account-1","baseline_config_revision":"W/\"quota_config_001\"","scope":{`, 1),
			nil, specconst.CodeConflict},
		{"fulfillment with extra field", fulfillQuotaChangeOp, "",
			`{"input_digest":"` + quotaDigest + `","approval_material":1}`, nil,
			specconst.CodeBadValue},
		{"unknown list parameter", listQuotaAccountsOp, "", "", func(r *http.Request) {
			r.URL.RawQuery = "extra=1"
		}, specconst.CodeBadValue},
		{"list limit over max", listQuotaAccountsOp, "", "", func(r *http.Request) {
			r.URL.RawQuery = "limit=101"
		}, specconst.CodeBadValue},
		{"duplicate list limit", listQuotaAccountsOp, "", "", func(r *http.Request) {
			r.URL.RawQuery = "limit=1&limit=2"
		}, specconst.CodeBadValue},
		{"long list cursor", listQuotaAccountsOp, "", "", func(r *http.Request) {
			r.URL.RawQuery = "cursor=" + strings.Repeat("x", specconst.MaxCursor+1)
		}, specconst.CodeBadValue},
		{"bad project ref", listQuotaAccountsOp, "", "", func(r *http.Request) {
			r.URL.RawQuery = "project_ref=bad/id"
		}, specconst.CodeBadValue},
		{"balance with cursor", getQuotaBalanceOp, "", "", func(r *http.Request) {
			r.URL.RawQuery = "cursor=abc"
		}, specconst.CodeBadValue},
		{"missing service", listQuotaAccountsOp, "", "", nil, specconst.CodeDependency},
		{"oversized body", requestQuotaChangeOp, "", strings.Repeat("x", specconst.MaxRequestBody+1),
			nil, specconst.CodeBadFormat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &QuotaHandlers{}
			router := quotaTestRouter(t, h, tc.audience)
			w := quotaDo(router, tc.op, quotaDefaultMethod(tc.op), quotaDefaultTarget(tc.op),
				tc.body, tc.mutate)
			envelope, _ := quotaBody(t, w)
			if envelope.Code != tc.want || w.Code != specconst.StatusOf(tc.want) ||
				envelope.Data != nil {
				t.Fatalf("code=%d status=%d data=%v want=%d", envelope.Code, w.Code,
					envelope.Data, tc.want)
			}
		})
	}
}

// 201 受理必须带 Location 与八字段 Approval，缺项或错误状态一律失败关闭。
func TestQuotaChangeCreatedWithLocation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  QuotaResult
		want    int
		success bool
	}{
		{"created", QuotaResult{Data: quotaApprovalDoc(), Status: quotaCreated,
			Headers: quotaLocation()}, specconst.CodeSuccess, true},
		{"wrong status", QuotaResult{Data: quotaApprovalDoc(), Status: specconst.StatusOK,
			Headers: quotaLocation()}, specconst.CodeInternal, false},
		{"missing location", QuotaResult{Data: quotaApprovalDoc(), Status: quotaCreated},
			specconst.CodeInternal, false},
		{"wrong location", QuotaResult{Data: quotaApprovalDoc(), Status: quotaCreated,
			Headers: http.Header{"Location": []string{"/api/v2/quota-accounts"}}},
			specconst.CodeInternal, false},
		{"wrong schema", QuotaResult{Data: QuotaList{}, Status: quotaCreated,
			Headers: quotaLocation()}, specconst.CodeInternal, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &quotaFakeService{result: tc.result}
			h := &QuotaHandlers{Services: map[string]QuotaService{
				requestQuotaChangeOp: service.call}}
			router := quotaTestRouter(t, h, "")
			w := quotaDo(router, requestQuotaChangeOp, http.MethodPost,
				quotaDefaultTarget(requestQuotaChangeOp), quotaRequestDoc, nil)
			envelope, data := quotaBody(t, w)
			if !tc.success {
				if envelope.Code != tc.want || w.Code != specconst.StatusOf(tc.want) {
					t.Fatalf("code=%d status=%d want=%d", envelope.Code, w.Code, tc.want)
				}
				return
			}
			if w.Code != quotaCreated || envelope.Code != specconst.CodeSuccess ||
				envelope.Message != specconst.SuccessMessage || len(data) != 8 {
				t.Fatalf("status=%d envelope=%+v data=%v", w.Code, envelope, data)
			}
			for _, field := range []string{"id", "object_id", "object_version", "input_digest",
				"action", "status", "expires_at", "allowed_actions"} {
				if _, ok := data[field]; !ok {
					t.Fatalf("Approval missing field %s", field)
				}
			}
			if w.Header().Get("Location") != quotaLocationPrefix+quotaApprovalID ||
				w.Header().Get(specconst.HeaderCacheControl) != specconst.CacheNoStore ||
				w.Header().Get(specconst.HeaderRequestID) == "" {
				t.Fatalf("headers=%v", w.Header())
			}
			if service.calls != 1 {
				t.Fatalf("service calls=%d want=1", service.calls)
			}
		})
	}
}

// Balance 八字段由领域定点不变量计算；超额事实、读取水位与配置修订如实保留。
func TestQuotaBalanceEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, settled, reserved, remaining string
	}{
		{"normal", "30", "20", "50"},
		{"scale equivalence", "10.00", "20", "70"},
		{"over quota preserved", "80.00", "50", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := &quotaFakeView{found: true, facts: application.BalanceFacts{
				AccountID: quotaAccount, Unit: "TOKEN", Limit: "100", Settled: tc.settled,
				Reserved: tc.reserved, AsOfUTC: quotaAsOf, ConfigRevision: quotaRevision}}
			h := &QuotaHandlers{Balance: view}
			router := quotaTestRouter(t, h, "")
			w := quotaDo(router, getQuotaBalanceOp, http.MethodGet,
				quotaDefaultTarget(getQuotaBalanceOp), "", nil)
			envelope, data := quotaBody(t, w)
			if envelope.Code != specconst.CodeSuccess || w.Code != specconst.StatusOK || len(data) != 8 {
				t.Fatalf("code=%d status=%d data=%v", envelope.Code, w.Code, data)
			}
			if data["settled"] != tc.settled || data["reserved"] != tc.reserved ||
				data["remaining"] != tc.remaining || data["limit"] != "100" ||
				data["as_of"] != quotaAsOf || data["config_revision"] != quotaRevision ||
				data["account_id"] != quotaAccount || data["unit"] != "TOKEN" {
				t.Fatalf("balance=%v", data)
			}
			if view.calls != 1 || w.Header().Get("Location") != "" {
				t.Fatalf("view calls=%d headers=%v", view.calls, w.Header())
			}
		})
	}
}

// ETag 冒充配置修订不得触发业务端口，也不得推进修订或创建账户。
func TestQuotaETagMasqueradeNeverCallsService(t *testing.T) {
	service := &quotaFakeService{result: QuotaResult{Data: quotaApprovalDoc(),
		Status: quotaCreated, Headers: quotaLocation()}}
	h := &QuotaHandlers{Services: map[string]QuotaService{requestQuotaChangeOp: service.call}}
	router := quotaTestRouter(t, h, "")
	body := strings.Replace(quotaRequestDoc, `"scope":{`,
		`"account_id":"account-1","baseline_config_revision":"W/\"quota_config_001\"","scope":{`, 1)
	for _, mutate := range []func(*http.Request){
		nil,
		func(r *http.Request) { r.Header.Set("If-Match", `"quota_config_001"`) },
	} {
		w := quotaDo(router, requestQuotaChangeOp, http.MethodPost,
			quotaDefaultTarget(requestQuotaChangeOp), body, mutate)
		envelope, _ := quotaBody(t, w)
		if envelope.Code != specconst.CodeConflict && envelope.Code != specconst.CodeBadValue {
			t.Fatalf("code=%d want=409001/400003", envelope.Code)
		}
		if w.Header().Get("Location") != "" {
			t.Fatal("ETag masquerade must not return Location")
		}
	}
	if service.calls != 0 {
		t.Fatalf("service calls=%d want=0", service.calls)
	}
}

// 列表响应只放行登记边界内的当前页；畸形游标或越界项按内部约束违反失败关闭。
func TestQuotaListResponseValidation(t *testing.T) {
	cursor := application.CanonicalDigest("meter:quota-list", "employee-1", nil) +
		"|2026-12-30T00:00:00Z|1"
	long := strings.Repeat("x", specconst.MaxCursor+1)
	for _, tc := range []struct {
		name string
		data QuotaList
		want int
	}{
		{"valid page", QuotaList{Items: []Quota{{ID: "account-1"}},
			NextCursor: &cursor}, specconst.CodeSuccess},
		{"last page", QuotaList{Items: []Quota{}}, specconst.CodeSuccess},
		{"nil items", QuotaList{}, specconst.CodeInternal},
		{"too many items", QuotaList{Items: make([]Quota, application.QuotaMaxLimit+1)},
			specconst.CodeInternal},
		{"forged cursor", QuotaList{Items: []Quota{}, NextCursor: &long}, specconst.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &quotaFakeService{result: QuotaResult{Data: tc.data,
				Status: specconst.StatusOK}}
			h := &QuotaHandlers{Services: map[string]QuotaService{
				listQuotaAccountsOp: service.call}}
			router := quotaTestRouter(t, h, "")
			w := quotaDo(router, listQuotaAccountsOp, http.MethodGet,
				quotaDefaultTarget(listQuotaAccountsOp), "", nil)
			envelope, _ := quotaBody(t, w)
			if envelope.Code != tc.want || w.Code != specconst.StatusOf(tc.want) ||
				service.calls != 1 {
				t.Fatalf("code=%d status=%d calls=%d want=%d", envelope.Code, w.Code,
					service.calls, tc.want)
			}
		})
	}
}

// 五项路由的受众分流与响应 Schema 绑定逐项静态／运行时核对。
func TestQuotaAudienceAndResponseSchemas(t *testing.T) {
	cases := []struct {
		op       string
		audience string
		data     any
		status   int
	}{
		{listQuotaAccountsOp, specconst.AudienceQuota, QuotaList{Items: []Quota{}}, specconst.StatusOK},
		{fulfillQuotaChangeOp, specconst.AudienceQuota, Balance{}, specconst.StatusOK},
		{readQuotaChangeReceiptOp, specconst.AudienceQuota, QuotaChangeReceipt{}, specconst.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			op, ok := Lookup(tc.op)
			if !ok || op.Audience != tc.audience {
				t.Fatalf("op=%+v ok=%v want audience=%s", op, ok, tc.audience)
			}
			service := &quotaFakeService{result: QuotaResult{Data: tc.data, Status: tc.status}}
			h := &QuotaHandlers{Services: map[string]QuotaService{tc.op: service.call}}
			router := quotaTestRouter(t, h, "")
			w := quotaDo(router, tc.op, quotaDefaultMethod(tc.op), quotaDefaultTarget(tc.op),
				quotaDefaultBody(tc.op), nil)
			envelope, _ := quotaBody(t, w)
			if envelope.Code != specconst.CodeSuccess || w.Code != tc.status || service.calls != 1 {
				t.Fatalf("code=%d status=%d calls=%d", envelope.Code, w.Code, service.calls)
			}
		})
	}
}
