package metering

import (
	"context"
	"time"
)

// ReportAuthenticator 验证仅用于读报表的服务凭据和员工委托，不决定业务对象权限。
type ReportAuthenticator interface {
	Authenticate(context.Context, Credentials) (Principal, error)
}

// NewReportService 构造独立只读服务，不依赖预算写入、恢复、审批等处理器。
// 即使误挂执行计量 URI，缺执行策略也会失败，不会接受报表凭据执行写入。
func NewReportService(auth ReportAuthenticator) (*Service, error) {
	if auth == nil {
		return nil, PolicyDown
	}
	return &Service{reportAuth: auth, now: time.Now}, nil
}

// 通用入口保留测试及旧部署的显式策略支持；专用报表服务优先使用独立身份权威。
func (s *Service) authenticateRequest(ctx context.Context, c Credentials) (Principal, error) {
	if c.Audience == ReportAudience && s.reportAuth != nil {
		return s.reportAuth.Authenticate(ctx, c)
	}
	if s.policy == nil {
		return Principal{}, PolicyDown
	}
	return s.policy.Authenticate(ctx, c)
}

func (s *Service) hasReportAuthentication() bool {
	return s != nil && (s.reportAuth != nil || s.policy != nil)
}
