package integration

import (
	"os"
	"strings"
)

// 联调入口所需的环境变量名；只记名称与是否就绪，不读取或输出凭据取值。
const (
	EnvScopeID          = "INTEGRATION_SCOPE_ID"
	EnvCandidateVersion = "INTEGRATION_CANDIDATE_VERSION"
	EnvCandidates       = "INTEGRATION_CANDIDATES_ENABLED"
	EnvServiceReadiness = "INTEGRATION_SERVICE_BASE_URL"
	EnvAuthority        = "INTEGRATION_AUTHORITY_BASE_URL"
	EnvGatewayEvidence  = "INTEGRATION_GATEWAY_EVIDENCE_URL"
	EnvApprovedQuota    = "INTEGRATION_APPROVED_QUOTA_REF"
	EnvExternalAuthz    = "INTEGRATION_EXTERNAL_AUTHZ_REF"
	EnvFormalEnv        = "INTEGRATION_FORMAL_ENV_REF"
)

// 隔离两库的三项 DSN；缺任一即不执行正式空库初始化或回填。
var isolatedDSNKeys = []string{
	"METERING_TEST_POSTGRES_DSN", "TARIFF_TEST_OWNER_DSN", "TARIFF_TEST_READER_DSN",
}

// 入口缺省登记值；ScopeID 固定以保证可重入回读已注册对象。
const (
	defaultChangeID = "dashu-metering-dev"
	defaultEnv      = "isolated"
	defaultVersion  = "candidate-unset"
	defaultScope    = "isolated-8-3"
	enabledFlag     = "true"
	readinessNote   = "需被测服务与依赖服务就绪检查入口，复用已通过的兼容依赖"
	authorityNote   = "需身份／目录／角色／项目／授权／额度所属服务的正式管理接口，不得跨域直写业务表"
	gatewayNote     = "需真实网关证据读取入口与可信调用／预占／结算回执"
	quotaNote       = "需由权威主体或测试专用角色按真实流程办理的获批测试额度"
	authzNote       = "需外部授权与审批记录，不得全局放行、冒用身份或伪造审批回执"
	formalNote      = "需权威环境与 C 级正式验收证据，隔离夹具不得冒充"
	isolatedNote    = "需三 DSN 指向隔离两库并加载同一份 schema.sql"
)

// Config 是入口的显式登记信息，不含凭据取值。
type Config struct {
	ChangeID, Environment, CandidateVersion, ScopeID string
	CandidatesEnabled                                bool
}

// DefaultConfig 提供可重入的缺省登记；候选开关默认关闭。
func DefaultConfig() Config {
	return Config{ChangeID: defaultChangeID, Environment: defaultEnv,
		CandidateVersion: defaultVersion, ScopeID: defaultScope}
}

// PlanFromEnv 只依据环境变量是否设置判定依赖就绪，不解析或保存其值。
func PlanFromEnv(getenv func(string) string, cfg Config) Plan {
	if getenv == nil {
		getenv = os.Getenv
	}
	plan := basePlan(getenv, cfg)
	plan.Dependencies = dependencyList(getenv)
	return plan
}

// basePlan 登记可重入范围、候选版本与固定链路；依赖清单由各模式自行收敛。
func basePlan(getenv func(string) string, cfg Config) Plan {
	if cfg.ScopeID == "" {
		cfg.ScopeID = defaultScope
	}
	plan := Plan{ChangeID: cfg.ChangeID, Environment: cfg.Environment,
		CandidateVersion: cfg.CandidateVersion, ScopeID: cfg.ScopeID,
		CandidatesEnabled: cfg.CandidatesEnabled, Steps: DefaultSteps()}
	if strings.TrimSpace(getenv(EnvScopeID)) != "" {
		plan.ScopeID = strings.TrimSpace(getenv(EnvScopeID))
	}
	if version := strings.TrimSpace(getenv(EnvCandidateVersion)); version != "" {
		plan.CandidateVersion = version
	}
	plan.CandidatesEnabled = strings.TrimSpace(getenv(EnvCandidates)) == enabledFlag
	return plan
}

func dependencyList(getenv func(string) string) []Dependency {
	allDSN := true
	for _, key := range isolatedDSNKeys {
		allDSN = allDSN && strings.TrimSpace(getenv(key)) != ""
	}
	return []Dependency{
		{Name: "isolated_postgres", Source: strings.Join(isolatedDSNKeys, ","),
			Condition: isolatedNote, Ready: allDSN},
		{Name: "service_readiness", Source: EnvServiceReadiness,
			Condition: readinessNote, Ready: set(getenv, EnvServiceReadiness)},
		{Name: "authority_endpoints", Source: EnvAuthority,
			Condition: authorityNote, Ready: set(getenv, EnvAuthority)},
		{Name: "gateway_evidence", Source: EnvGatewayEvidence,
			Condition: gatewayNote, Ready: set(getenv, EnvGatewayEvidence)},
		{Name: "approved_quota", Source: EnvApprovedQuota,
			Condition: quotaNote, Ready: set(getenv, EnvApprovedQuota)},
		{Name: "external_authorization", Source: EnvExternalAuthz,
			Condition: authzNote, Ready: set(getenv, EnvExternalAuthz)},
		{Name: "formal_environment", Source: EnvFormalEnv,
			Condition: formalNote, Ready: set(getenv, EnvFormalEnv)},
	}
}

func set(getenv func(string) string, key string) bool {
	return strings.TrimSpace(getenv(key)) != ""
}
