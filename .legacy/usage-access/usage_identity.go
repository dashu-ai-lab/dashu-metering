package usageaccess

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"regexp"

	"github.com/dashu-ai-lab/dashu-metering/internal/metering"
)

const usageVerificationPath = "/internal/v1/identity/usage-report-credential-verifications"

var reportPrincipalID = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,128}$`)

type usageReportIdentity struct {
	url, tenant, environment, bff string
	client                        *http.Client
}

// NewUsageReportIdentity 接入大树 Identity 在线核验，仅接受专用报表受众。
// 配置约束固定租户、环境和报表调用方；HTTP 请求不能自报员工、项目或身份范围。
func NewUsageReportIdentity(cfg UsageAuthorityHTTPS, tenant, env, bff string) (metering.ReportAuthenticator, error) {
	if !reportPrincipalID.MatchString(tenant) || !reportPrincipalID.MatchString(env) ||
		!reportPrincipalID.MatchString(bff) {
		return nil, metering.PolicyDown
	}
	client, err := newUsagePrivateHTTPSClient(cfg)
	if err != nil {
		return nil, err
	}
	return &usageReportIdentity{url: cfg.Origin + usageVerificationPath, tenant: tenant,
		environment: env, bff: bff, client: client}, nil
}

// Authenticate 每次调用都在线核查已签发的员工委托，不能用服务端缓存绕过会话撤销。
func (a *usageReportIdentity) Authenticate(ctx context.Context, c metering.Credentials) (metering.Principal, error) {
	var empty metering.Principal
	if c.Audience != metering.ReportAudience || c.Bearer == "" || c.Delegation == "" ||
		len(c.Bearer) > 128 || len(c.Delegation) > 4096 {
		return empty, metering.Unauthorized
	}
	body, err := json.Marshal(map[string]string{"audience": c.Audience,
		"service_token": c.Bearer, "delegation": c.Delegation})
	if err != nil {
		return empty, metering.PolicyDown
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url, bytes.NewReader(body))
	if err != nil {
		return empty, metering.PolicyDown
	}
	req.Header.Set("Content-Type", "application/json")
	req.GetBody = nil
	res, err := a.client.Do(req)
	if err != nil {
		return empty, metering.PolicyDown
	}
	defer res.Body.Close()
	p, err := decodeUsageIdentity(res)
	if err != nil {
		return empty, err
	}
	if p.Tenant != a.tenant || p.Environment != a.environment {
		return empty, metering.Forbidden
	}
	return metering.Principal{Scope: metering.Scope{Tenant: p.Tenant, Environment: p.Environment},
		Subject: p.Employee, Client: a.bff}, nil
}

// 响应只接收最少四个身份字段；失效、越权、上游故障分别处理，不返回半个主体。
type usageIdentityPrincipal struct {
	Tenant      string `json:"tenant_id"`
	Environment string `json:"environment_ref"`
	Employee    string `json:"employee_id"`
	Audience    string `json:"audience"`
}

func decodeUsageIdentity(res *http.Response) (usageIdentityPrincipal, error) {
	var empty usageIdentityPrincipal
	var out struct {
		Code    *int                    `json:"code"`
		Message string                  `json:"message"`
		Data    *usageIdentityPrincipal `json:"data"`
	}
	const limit = 8192
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return empty, metering.PolicyDown
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(raw) > limit {
		return empty, metering.PolicyDown
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&out) != nil || d.Decode(new(any)) != io.EOF || out.Code == nil || out.Message == "" {
		return empty, metering.PolicyDown
	}
	if out.Data == nil {
		switch {
		case res.StatusCode == 401 && *out.Code == 401001:
			return empty, metering.Unauthorized
		case res.StatusCode == 401 && *out.Code == 401002:
			return empty, metering.Expired
		case res.StatusCode == 403 && *out.Code == 403001:
			return empty, metering.Forbidden
		}
		return empty, metering.PolicyDown
	}
	p := *out.Data
	if res.StatusCode != 200 || *out.Code != 0 || out.Message != "success" ||
		p.Audience != metering.ReportAudience || !reportPrincipalID.MatchString(p.Employee) ||
		!reportPrincipalID.MatchString(p.Tenant) || !reportPrincipalID.MatchString(p.Environment) {
		return empty, metering.PolicyDown
	}
	return p, nil
}

// NewIdentityUsageReportsHandler 显式装配报表身份验证、在线业务授权和独立计量读库。
// 调用方必须把 handler 放在私有服务监听器，证书不能与连接授权权威的证书复用。
func NewIdentityUsageReportsHandler(reader metering.PostgresReservations, identity, authority UsageAuthorityHTTPS,
	tenant, env, bff string, bffPeer *x509.Certificate, cursorKey []byte) (http.Handler, error) {
	if bffPeer == nil || len(bffPeer.Raw) == 0 || len(identity.Peer.Certificate) == 0 ||
		len(authority.Peer.Certificate) == 0 || bytes.Equal(identity.Peer.Certificate[0], authority.Peer.Certificate[0]) ||
		bytes.Equal(bffPeer.Raw, identity.Peer.Certificate[0]) ||
		bytes.Equal(bffPeer.Raw, authority.Peer.Certificate[0]) {
		return nil, metering.PolicyDown
	}
	auth, err := NewUsageReportIdentity(identity, tenant, env, bff)
	if err != nil {
		return nil, err
	}
	service, err := metering.NewReportService(auth)
	if err != nil {
		return nil, err
	}
	h, err := NewUsageReportsHandler(service, reader, authority, bff, cursorKey)
	if err != nil {
		return nil, err
	}
	pin := bytes.Clone(bffPeer.Raw)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 ||
			!bytes.Equal(r.TLS.VerifiedChains[0][0].Raw, pin) {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	}), nil
}
