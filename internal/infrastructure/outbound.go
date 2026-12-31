package infrastructure

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 专用出站客户端的超时与响应上限；凭据与上游错误原文不进入结构化日志。
const (
	OutboundHandshakeTimeout = 2 * time.Second
	OutboundHeaderTimeout    = 3 * time.Second
	OutboundTotalTimeout     = 4 * time.Second
	OutboundMaxResponse      = 32 << 10
)

var errOutboundConfig = specconst.Fail(specconst.CodeMisconfigured, "出站客户端配置不完整", nil)

// OutboundConfig 只接受 https 源站、固定 CA 与专用客户端证书，不接受路径或用户info。
type OutboundConfig struct {
	Origin    string
	CA        []byte
	Peer      tls.Certificate
	Handshake time.Duration
	Headers   time.Duration
	Total     time.Duration
}

// OutboundClient 是外部授权／身份／网关证据读取的直接 HTTPS 适配器，禁止重定向。
type OutboundClient struct {
	origin string
	client *http.Client
	log    *slog.Logger
}

// NewDiagnostics 输出结构化诊断字段，绝不记录凭据、供应商原始报文或敏感正文。
func NewDiagnostics(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// NewOutboundClient 在构造时校验源站与信任材料，超时缺省值来自具名常量。
func NewOutboundClient(cfg OutboundConfig, log *slog.Logger) (*OutboundClient, error) {
	u, err := url.Parse(cfg.Origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.String() != cfg.Origin || len(cfg.Peer.Certificate) == 0 || cfg.Peer.PrivateKey == nil {
		return nil, errOutboundConfig
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cfg.CA) {
		return nil, errOutboundConfig
	}
	handshake, headers, total := cfg.Handshake, cfg.Headers, cfg.Total
	if handshake <= 0 {
		handshake = OutboundHandshakeTimeout
	}
	if headers <= 0 {
		headers = OutboundHeaderTimeout
	}
	if total <= 0 {
		total = OutboundTotalTimeout
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13,
		RootCAs: roots, Certificates: []tls.Certificate{cfg.Peer}},
		TLSHandshakeTimeout: handshake, ResponseHeaderTimeout: headers}
	return &OutboundClient{origin: cfg.Origin, log: log,
		client: &http.Client{Transport: transport, Timeout: total,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Call 向专用路径提交最小请求并返回 JSON 对象字节；失败只返回已登记六位错误码。
func (c *OutboundClient) Call(ctx context.Context, path string, payload any) ([]byte, int) {
	body, err := json.Marshal(payload)
	if err != nil || len(body) > OutboundMaxResponse {
		return nil, specconst.CodeBadUpstream
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+path, bytes.NewReader(body))
	if err != nil {
		return nil, specconst.CodeBadUpstream
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.client.Do(req)
	if err != nil {
		c.note(ctx, "outbound_failure", mapCode(err))
		return nil, mapCode(err)
	}
	defer res.Body.Close()
	if res.StatusCode != specconst.StatusOK {
		c.note(ctx, "outbound_status", specconst.CodeBadUpstream)
		return nil, specconst.CodeBadUpstream
	}
	out, err := io.ReadAll(io.LimitReader(res.Body, OutboundMaxResponse+1))
	if err != nil || len(out) > OutboundMaxResponse || !json.Valid(out) ||
		!bytes.HasPrefix(bytes.TrimSpace(out), []byte("{")) {
		c.note(ctx, "outbound_bad_response", specconst.CodeBadUpstream)
		return nil, specconst.CodeBadUpstream
	}
	c.note(ctx, "outbound_success", specconst.CodeSuccess)
	return out, specconst.CodeSuccess
}

func mapCode(err error) int {
	if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
		return specconst.CodeUpstreamTime
	}
	return specconst.CodeDependency
}

func isTimeout(err error) bool {
	var netErr interface{ Timeout() bool }
	return errors.As(err, &netErr) && netErr.Timeout()
}

// note 只记录诊断关联字段与结果码，不写请求正文、令牌或上游错误原文。
func (c *OutboundClient) note(ctx context.Context, event string, code int) {
	if c.log == nil {
		return
	}
	c.log.InfoContext(ctx, event, slog.String("operation", event), slog.Int("code", code))
}

// Timeouts 暴露生效超时用于启动断言，不改动 http.Transport 的私有状态。
func (c *OutboundClient) Timeouts() (time.Duration, time.Duration) {
	tr, ok := c.client.Transport.(*http.Transport)
	if !ok {
		return 0, 0
	}
	return tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout
}
