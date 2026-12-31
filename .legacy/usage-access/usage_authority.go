package usageaccess

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/metering"
)

const (
	usageDecisionPath  = "/internal/v1/usage-access/decisions"
	usageDecisionLimit = 32 << 10
)

// UsageAuthorityHTTPS 配置授权权威的专用 HTTPS 源站与双向 TLS 信任。
// 不复用系统 CA、桌面凭据或任务执行凭据，不接受带路径的来源或跟随重定向。
type UsageAuthorityHTTPS struct {
	Origin string
	CA     []byte
	Peer   tls.Certificate
}

type usageHTTPSAuthority struct {
	endpoint string
	client   *http.Client
}

// NewUsageHTTPSAuthority 只建立授权决策客户端，不创建角色或伪造组织范围。
// 服务端须提供当前决策、有效授权修订及精确请求回显，不能仅返回主体已登录。
func NewUsageHTTPSAuthority(cfg UsageAuthorityHTTPS) (metering.UsageDecisionSource, error) {
	client, err := newUsagePrivateHTTPSClient(cfg)
	if err != nil {
		return nil, err
	}
	return &usageHTTPSAuthority{endpoint: cfg.Origin + usageDecisionPath, client: client}, nil
}

// 授权与身份使用相同的传输约束，但部署分别注入专用来源、CA 和客户端证书。
func newUsagePrivateHTTPSClient(cfg UsageAuthorityHTTPS) (*http.Client, error) {
	u, err := url.Parse(cfg.Origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.String() != cfg.Origin ||
		len(cfg.Peer.Certificate) == 0 || cfg.Peer.PrivateKey == nil {
		return nil, metering.PolicyDown
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cfg.CA) {
		return nil, metering.PolicyDown
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{cfg.Peer},
	}, TLSHandshakeTimeout: 2 * time.Second, ResponseHeaderTimeout: 3 * time.Second}
	client := &http.Client{Transport: transport, Timeout: 4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return client, nil
}

// DecideUsage 只发送最小授权投影。协议错误、超时和非 200 均视为权威不可用，
// 不能将服务错误的 HTTP 403 当成权威对某条记录的正常拒绝。
func (a *usageHTTPSAuthority) DecideUsage(ctx context.Context,
	decision metering.UsageDecisionRequest) (metering.UsageDecision, error) {
	body, err := json.Marshal(decision)
	if err != nil || len(body) > usageDecisionLimit {
		return metering.UsageDecision{}, metering.PolicyDown
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, bytes.NewReader(body))
	if err != nil {
		return metering.UsageDecision{}, metering.PolicyDown
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return metering.UsageDecision{}, metering.PolicyDown
	}
	defer res.Body.Close()
	return decodeUsageAuthorityResponse(res)
}

// 正常拒绝也必须返回结构完整的决策，而不是缺字段、空体或隐式零值。
// 严格限制响应读取长度，并拒绝不是单个 JSON 对象的回复。
func decodeUsageAuthorityResponse(res *http.Response) (metering.UsageDecision, error) {
	var empty metering.UsageDecision
	typ, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if res.StatusCode != http.StatusOK || err != nil || typ != "application/json" {
		return empty, metering.PolicyDown
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, usageDecisionLimit+1))
	if err != nil || len(raw) > usageDecisionLimit {
		return empty, metering.PolicyDown
	}
	var out struct {
		Request  *metering.UsageDecisionRequest `json:"request"`
		Revision string                         `json:"revision"`
		Allowed  *bool                          `json:"allowed"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&out) != nil || d.Decode(new(any)) != io.EOF || out.Request == nil ||
		out.Allowed == nil || out.Revision == "" {
		return empty, metering.PolicyDown
	}
	return metering.UsageDecision{Request: *out.Request, Revision: out.Revision, Allowed: *out.Allowed}, nil
}

// MountUsageDecisionEndpoint 由授权服务所有者在专用 mTLS 监听器上显式注册。
// 只有已验证证书且匹配预配叶证书的计量服务才能提交判权请求；不可用于接收桌面自报的主体。
// 底层 owner 负责在线解析成员、项目和资源权限，本入口不提供默认允许规则。
func MountUsageDecisionEndpoint(mux *http.ServeMux, owner metering.UsageDecisionSource,
	peer *x509.Certificate) error {
	if mux == nil || owner == nil || peer == nil || len(peer.Raw) == 0 {
		return metering.PolicyDown
	}
	allowed := bytes.Clone(peer.Raw)
	mux.HandleFunc("POST "+usageDecisionPath, func(w http.ResponseWriter, r *http.Request) {
		serveUsageDecision(w, r, owner, allowed)
	})
	return nil
}

func serveUsageDecision(w http.ResponseWriter, r *http.Request, owner metering.UsageDecisionSource,
	allowed []byte) {
	w.Header().Set("Cache-Control", "no-store")
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 ||
		!bytes.Equal(r.TLS.VerifiedChains[0][0].Raw, allowed) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || r.URL.RawQuery != "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, usageDecisionLimit))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var in metering.UsageDecisionRequest
	if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF || in.Subject == "" ||
		in.Tenant == "" || in.Environment == "" || in.Client == "" || in.Action == "" || in.Kind == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	out, err := owner.DecideUsage(ctx, in)
	if err != nil || out.Request != in || out.Revision == "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// NewUsageReportsHandler 装配真实 PostgreSQL 查询和在线授权，只能接到单独的私有报表监听器。
// 独立创建 mux，避免明细读取覆盖默认监听器上同 URI 的预占恢复处理器。
// Service 的 Policy 仍须验证控制面服务凭据和员工委托；mTLS 仅认证本次服务间调用。
func NewUsageReportsHandler(service *metering.Service, reader metering.PostgresReservations,
	cfg UsageAuthorityHTTPS, bffClient string, cursorKey []byte) (http.Handler, error) {
	if reader.DB == nil {
		return nil, metering.DependencyDown
	}
	source, err := NewUsageHTTPSAuthority(cfg)
	if err != nil {
		return nil, err
	}
	authority, err := metering.NewLiveUsageAuthority(source, bffClient)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	if err := service.MountEmployeeUsage(mux, reader, authority, cursorKey); err != nil {
		return nil, err
	}
	if err := service.MountUsageReportDetail(mux, reader, authority); err != nil {
		return nil, err
	}
	return mux, nil
}
