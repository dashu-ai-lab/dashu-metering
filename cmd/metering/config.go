package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/dbconn"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

// Config 是启动时必须完整给出的部署绑定；缺项即拒绝启动，无演示凭据或默认隔离环境回退。
type Config struct {
	Addr         string
	TLS          *tls.Config
	TaskLeaf     *x509.Certificate
	MeterDSN     string
	TariffDSN    string
	Tenant       string
	Environment  string
	Audiences    map[string]bool
	Actions      map[string]bool
	Candidates   Candidates
	IdentityURL  string
	AuthorityURL string
	EvidenceURL  string
}

// Candidates 是未冻结能力的显式开关，缺省一律 false。
type Candidates struct {
	QuotaRecovery         bool
	EnhancedReporting     bool
	AdmissionFinalization bool
	Handoff               bool
}

var errConfig = specconst.Fail(specconst.CodeMisconfigured, "宿主启动配置不完整", nil)

// requiredAudiences 是六类受众，缺任一项都不得启动宿主。
var requiredAudiences = []string{specconst.AudienceRuntime, specconst.AudienceRead,
	specconst.AudienceBearer, specconst.AudienceQuota, specconst.AudienceService,
	specconst.AudienceTask}

// Load 校验地址、证书、两库连接目标、受众与逐操作动作白名单及外部基址。
func Load(getenv func(string) string) (Config, error) {
	cfg := Config{Addr: getenv("METERING_ADDR"), MeterDSN: getenv("METERING_METER_DSN"),
		TariffDSN: getenv("METERING_TARIFF_DSN"), Tenant: getenv("METERING_TENANT"),
		Environment: getenv("METERING_ENVIRONMENT"), IdentityURL: getenv("METERING_IDENTITY_URL"),
		AuthorityURL: getenv("METERING_AUTHORITY_URL"), EvidenceURL: getenv("METERING_EVIDENCE_URL")}
	if !validHostPort(cfg.Addr) || cfg.Tenant == "" || cfg.Environment == "" ||
		!dbconn.DistinctTargets(cfg.MeterDSN, cfg.TariffDSN) {
		return Config{}, errConfig
	}
	// 先校验纯配置，再读取证书文件；配置错误不触发秘密挂载 I/O。
	var err error
	if cfg.Audiences, err = whitelist(getenv("METERING_AUDIENCES"), requiredAudiences); err != nil {
		return Config{}, err
	}
	actions := make([]string, 0, len(transport.Operations))
	for _, op := range transport.Operations {
		actions = append(actions, op.Action)
	}
	if cfg.Actions, err = whitelist(getenv("METERING_ACTIONS"), actions); err != nil {
		return Config{}, err
	}
	if cfg.IdentityURL == "" || cfg.AuthorityURL == "" || cfg.EvidenceURL == "" {
		return Config{}, errConfig
	}
	if cfg.TLS, cfg.TaskLeaf, err = loadTLS(getenv); err != nil {
		return Config{}, err
	}
	cfg.Candidates = Candidates{QuotaRecovery: flagEnabled(getenv("METERING_ENABLE_QUOTA_RECOVERY")),
		EnhancedReporting:     flagEnabled(getenv("METERING_ENABLE_ENHANCED_REPORTING")),
		AdmissionFinalization: flagEnabled(getenv("METERING_ENABLE_ADMISSION_FINALIZATION")),
		Handoff:               flagEnabled(getenv("METERING_ENABLE_HANDOFF_CANDIDATES"))}
	return cfg, nil
}

// whitelist 只接受恰好覆盖所需条目的显式集合，多余值不改静态登记表。
func whitelist(raw string, required []string) (map[string]bool, error) {
	got := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			if got[part] {
				return nil, errConfig
			}
			got[part] = true
		}
	}
	if len(got) != len(required) {
		return nil, errConfig
	}
	for _, need := range required {
		if !got[need] {
			return nil, errConfig
		}
	}
	return got, nil
}

func flagEnabled(s string) bool { return strings.EqualFold(strings.TrimSpace(s), "true") }

func validHostPort(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	return err == nil && host != "" && port != ""
}

// loadTLS 只信任部署配置的 CA 与任务宿主叶证书，不使用系统通用客户端 CA。
func loadTLS(getenv func(string) string) (*tls.Config, *x509.Certificate, error) {
	cert, err := mount(getenv, "METERING_TLS_CERT_FILE")
	if err != nil {
		return nil, nil, err
	}
	key, err := mount(getenv, "METERING_TLS_KEY_FILE")
	if err != nil {
		return nil, nil, err
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return nil, nil, specconst.Fail(specconst.CodeMisconfigured, "宿主证书密钥无效", err)
	}
	ca, err := mount(getenv, "METERING_CLIENT_CA_FILE")
	if err != nil {
		return nil, nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, nil, specconst.Fail(specconst.CodeMisconfigured, "客户端 CA 无效", nil)
	}
	pin, err := mount(getenv, "METERING_TASK_CERT_FILE")
	if err != nil {
		return nil, nil, err
	}
	block, rest := pem.Decode(pin)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, nil, specconst.Fail(specconst.CodeMisconfigured, "任务叶证书缺失", nil)
	}
	peer, err := x509.ParseCertificate(block.Bytes)
	if err != nil || peer.IsCA {
		return nil, nil, specconst.Fail(specconst.CodeMisconfigured, "任务叶证书无效", err)
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}, peer, nil
}

// mount 允许秘密挂载使用符号链接，但只接受打开后确认的普通文件；
// 非阻塞打开避免错误挂载 FIFO 导致进程在启动时无法返回错误。
func mount(getenv func(string) string, name string) ([]byte, error) {
	path := getenv(name)
	bad := specconst.Fail(specconst.CodeMisconfigured, "挂载文件不可用", nil)
	if !filepath.IsAbs(path) {
		return nil, bad
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, bad
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, bad
	}
	const limit = 1 << 20
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) == 0 || len(b) > limit {
		return nil, bad
	}
	return b, nil
}
