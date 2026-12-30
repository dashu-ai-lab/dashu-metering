package transport

// 下列类型逐字段对应 openapi.quota-management-v1-review.yaml 的 components.schemas，
// 字段集合由 scripts/check_admission_contracts.py 静态核对；config_revision 不是 HTTP ETag。

// Scope 是调额请求的精确作用域；租户与环境由受信服务上下文绑定，不从请求体自报身份。
type Scope struct {
	ResourceID     string `json:"resource_id,omitempty"`
	ProjectRef     string `json:"project_ref,omitempty"`
	EnvironmentRef string `json:"environment_ref,omitempty"`
	DataScopeRef   string `json:"data_scope_ref,omitempty"`
}

// Balance 是周期余额的八字段权威投影；超限只把 remaining 夹到零，不截断已结算量。
type Balance struct {
	AccountID      string `json:"account_id"`
	Unit           string `json:"unit"`
	Limit          string `json:"limit"`
	Settled        string `json:"settled"`
	Reserved       string `json:"reserved"`
	Remaining      string `json:"remaining"`
	AsOf           string `json:"as_of"`
	ConfigRevision string `json:"config_revision"`
}

// Approval 是调额申请受理后的八字段回执，不代表账户或账本已写入。
type Approval struct {
	ID             string   `json:"id"`
	ObjectID       string   `json:"object_id"`
	ObjectVersion  string   `json:"object_version"`
	InputDigest    string   `json:"input_digest"`
	Action         string   `json:"action"`
	Status         string   `json:"status"`
	ExpiresAt      string   `json:"expires_at"`
	AllowedActions []string `json:"allowed_actions"`
}

// Quota 是账户配置列表项，只展示已存在且可见账户的配置，不表示余额。
type Quota struct {
	ID          string `json:"id"`
	Scope       Scope  `json:"scope"`
	SubjectRef  string `json:"subject_ref"`
	Unit        string `json:"unit"`
	PeriodStart string `json:"period_start"`
	PeriodEnd   string `json:"period_end"`
	Limit       string `json:"limit"`
}

// QuotaList 是游标分页结果；末页 next_cursor 必须为 null，不返回滞后副本。
type QuotaList struct {
	Items      []Quota `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// QuotaChangeReceipt 是审批消费与计量应用两轴回执，不做业务状态猜测。
type QuotaChangeReceipt struct {
	ApprovalID       string   `json:"approval_id"`
	FulfillmentID    *string  `json:"fulfillment_id"`
	ConsumptionState string   `json:"consumption_state"`
	ApplicationState string   `json:"application_state"`
	ReasonCode       *string  `json:"reason_code"`
	Balance          *Balance `json:"balance"`
}
