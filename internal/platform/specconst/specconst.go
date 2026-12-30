// Package specconst 集中声明正式协议中的具名常量，避免业务代码散落魔幻值。
package specconst

// 六位数字错误码；前三位必须等于实际 HTTP 状态码。
const (
	CodeSuccess       = 0
	CodeBadFormat     = 400001
	CodeMissingInput  = 400002
	CodeBadValue      = 400003
	CodeUnauthorized  = 401001
	CodeExpired       = 401002
	CodeForbidden     = 403001
	CodeNotFound      = 404001
	CodeTypeMismatch  = 404002
	CodeConflict      = 409001
	CodeReplayClash   = 409002
	CodePrecondition  = 412001
	CodeRateLimited   = 429001
	CodeBackpressure  = 429002
	CodeProjectQuota  = 429003
	CodeSubjectQuota  = 429004
	CodeInternal      = 500001
	CodeMisconfigured = 500002
	CodeBadUpstream   = 502001
	CodeDatabase      = 503001
	CodePolicy        = 503002
	CodeDependency    = 503003
	CodePoolExhausted = 503004
	CodeUpstreamTime  = 504001
)

// 宿主受众按操作分流，不允许一个受众同时授予准入、恢复与报表动作。
const (
	AudienceRuntime = "meteringRuntime"
	AudienceRead    = "meteringRead"
	AudienceBearer  = "meteringBearer"
	AudienceQuota   = "quotaBff"
	AudienceService = "serviceBearer"
	AudienceTask    = "taskPeer"
)

// 公共头部与响应头；追踪与关联元数据不参与身份、授权或额度判定。
const (
	HeaderRequestID      = "X-Request-ID"
	HeaderTaskDelegation = "X-Task-Delegation"
	HeaderGovernance     = "X-Governance-Delegation"
	HeaderSendGrant      = "X-Send-Grant"
	HeaderIdempotency    = "Idempotency-Key"
	HeaderTraceparent    = "traceparent"
	HeaderTracestate     = "tracestate"
	HeaderAllow          = "Allow"
	HeaderRetryAfter     = "Retry-After"
	HeaderAuthenticate   = "WWW-Authenticate"
	HeaderCacheControl   = "Cache-Control"
	CacheNoStore         = "no-store"
	SuccessMessage       = "success"
	PrefixInternalV1     = "/internal/v1"
)

// 请求与响应边界；值来自正式协议与六份评审 OpenAPI。
const (
	MaxRequestBody      = 64 << 10
	MaxAdmissionBody    = 8 << 10
	MaxTariffBody       = 2 << 20
	MaxUsageQueryDays   = 31
	MaxEmployeeQuery    = 256
	MaxInvocationID     = 128
	MaxCursor           = 2048
	MaxEmployeeLimit    = 100
	DefaultEmployeePage = 50
	MaxReasonLength     = 4096
	RequestDeadlineSec  = 10
)

// Mode 表示授权模式，静态标签本身不是已签发权限。
const (
	ModeLiveTask    = "LIVE_TASK"
	ModeCurrentFact = "CURRENT_FACT"
	ModeHistorical  = "HISTORICAL"
)

// HTTP 状态与错误码换算的具名常量，避免业务代码散落魔幻数值。
const (
	StatusOK            = 200
	StatusCreated       = 201
	StatusUnauthorized  = 401
	StatusTooMany       = 429
	StatusUnavailable   = 503
	StatusInternal      = 500
	CodeScale           = 1000
	StatusClientMin     = 400
	StatusServerMax     = 599
	MinErrorCode        = 400000
	MaxErrorInStatus    = 999
	MaxTracestateBytes  = 512
	MaxRequestID        = 128
	ZeroSpanID          = "0000000000000000"
	TraceIDHexLength    = 32
	SpanIDHexLength     = 16
	DigestHexLength     = 64
	MaxDelegationHeader = 4096
)

// StatusOf 把错误码映射为 HTTP 状态；未登记编号一律映射到 500001。
func StatusOf(code int) int {
	if code == CodeSuccess {
		return StatusOK
	}
	status := code / CodeScale
	if status < StatusClientMin || status > StatusServerMax {
		return StatusInternal
	}
	return status
}
