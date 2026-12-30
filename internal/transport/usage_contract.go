package transport

// 下列类型逐字段对应六份评审 OpenAPI 的用量投影 Schema；nullable 字段用指针保留
// null 语义，不把证据缺失填成零值或把未知改判为已确认。

// UsageSummary 是同授权范围、筛选与单位下的去重汇总，不含账本或供应商正文。
type UsageSummary struct {
	Unit         string `json:"unit"`
	Settled      string `json:"settled"`
	Reserved     string `json:"reserved"`
	UnknownCount int    `json:"unknown_count"`
	AsOf         string `json:"as_of"`
}

// Usage 是唯一调用的一行用量投影；RESERVED/UNKNOWN 的 settled 必须为 null。
type Usage struct {
	InvocationID        string  `json:"invocation_id"`
	EmployeeID          *string `json:"employee_id"`
	ExecutionSubjectRef string  `json:"execution_subject_ref"`
	TaskID              *string `json:"task_id"`
	ProjectRef          *string `json:"project_ref"`
	ResourceID          string  `json:"resource_id"`
	ModelRef            *string `json:"model_ref"`
	Channel             string  `json:"channel"`
	EnvironmentRef      string  `json:"environment_ref"`
	Unit                string  `json:"unit"`
	Reserved            string  `json:"reserved"`
	Settled             *string `json:"settled"`
	State               string  `json:"state"`
	OccurredAt          string  `json:"occurred_at"`
}

// UsageList 是稳定排序的单页结果；末页 next_cursor 必须为 null。
type UsageList struct {
	Items      []Usage `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// UsageTokens 是已验真 Token 分项；证据缺失保留空值，不重复并入总量。
type UsageTokens struct {
	InputTokens       *string `json:"input_tokens"`
	OutputTokens      *string `json:"output_tokens"`
	TotalTokens       *string `json:"total_tokens"`
	CachedInputTokens *string `json:"cached_input_tokens"`
	ReasoningTokens   *string `json:"reasoning_tokens"`
}

// UsageCost 按原币种分列确认与估算金额，不把预算单位推断为币种。
type UsageCost struct {
	Currency        string  `json:"currency"`
	ConfirmedAmount *string `json:"confirmed_amount"`
	EstimatedAmount *string `json:"estimated_amount"`
}

// InvocationMeasurement 只披露获准的本域关联引用与状态，不返回账本或供应商正文。
type InvocationMeasurement struct {
	ResourceVersionID *string      `json:"resource_version_id"`
	ProviderRef       *string      `json:"provider_ref"`
	PriceVersion      *string      `json:"price_version"`
	OrgRef            *string      `json:"org_ref"`
	SessionID         *string      `json:"session_id"`
	WorkflowRunID     *string      `json:"workflow_run_id"`
	NodeID            *string      `json:"node_id"`
	ReceiptRef        *string      `json:"receipt_ref"`
	LedgerRef         *string      `json:"ledger_ref"`
	LatencyMS         *int         `json:"latency_ms"`
	ResultStatus      string       `json:"result_status"`
	TokenState        string       `json:"token_state"`
	Tokens            *UsageTokens `json:"tokens"`
	CostState         string       `json:"cost_state"`
	Costs             []UsageCost  `json:"costs"`
}

// UsageDetail 在 Usage 投影之上补齐原调用的测量分项，不与恢复读取共用 Schema。
type UsageDetail struct {
	Usage
	Measurement *InvocationMeasurement `json:"measurement"`
}

// UsageMetrics 是唯一调用聚合后的计数与分项；未知分别按唯一调用计一次。
type UsageMetrics struct {
	InvocationCount   int          `json:"invocation_count"`
	PhysicalCallCount int          `json:"physical_call_count"`
	UnknownCount      int          `json:"unknown_count"`
	Tokens            *UsageTokens `json:"tokens"`
	TokenUnknownCount int          `json:"token_unknown_count"`
	Costs             []UsageCost  `json:"costs"`
	CostUnknownCount  int          `json:"cost_unknown_count"`
}

// EmployeeUsage 按已授权目录给出的员工 ID 唯一分组，不构造无 ID 的虚构分组。
type EmployeeUsage struct {
	EmployeeID  string       `json:"employee_id"`
	DisplayName *string      `json:"display_name"`
	Metrics     UsageMetrics `json:"metrics"`
}

// EmployeeUsageList 是员工聚合单页与权威读取水位；末页 next_cursor 必须为 null。
type EmployeeUsageList struct {
	Items      []EmployeeUsage `json:"items"`
	NextCursor *string         `json:"next_cursor"`
	AsOf       string          `json:"as_of"`
}
