package transport

// 下列类型逐字段对应 6 份评审 OpenAPI 的 components.schemas，字段集合由脚本静态核对。
// 不新增别名、不把旧 Governance 6 字段 Reservation 混入目标契约。

// VersionRef 是版本围栏的稳定引用，不含模型或配置正文。
type VersionRef struct {
	ID        string `json:"id"`
	VersionID string `json:"version_id"`
	Digest    string `json:"digest"`
}

// ExecutionBinding 是原派发绑定的稳定标识集合。
type ExecutionBinding struct {
	TaskID    string `json:"task_id"`
	AttemptID string `json:"attempt_id"`
	ClaimID   string `json:"claim_id"`
	Epoch     int64  `json:"epoch"`
}

// AdmissionRequest 是合并准入的 10 字段请求契约。
type AdmissionRequest struct {
	DispatchID       string           `json:"dispatch_id"`
	RequestDigest    string           `json:"request_digest"`
	Binding          ExecutionBinding `json:"binding"`
	RuntimeConfigRef VersionRef       `json:"runtime_config_ref"`
	ModelRef         VersionRef       `json:"model_ref"`
	ProfileDigest    string           `json:"profile_digest"`
	PriceVersion     string           `json:"price_version"`
	InputTokens      int64            `json:"input_tokens"`
	MaxOutputTokens  int64            `json:"max_output_tokens"`
	AcceptBefore     string           `json:"accept_before"`
}

// Reservation 是 15 字段权威预占状态，两条状态轴与定点占额各自表达。
type Reservation struct {
	InvocationID     string   `json:"invocation_id"`
	ReservationID    string   `json:"reservation_id"`
	State            string   `json:"state"`
	DispatchState    string   `json:"dispatch_state"`
	DispatchID       *string  `json:"dispatch_id"`
	AccountRefs      []string `json:"account_refs"`
	Unit             string   `json:"unit"`
	PriceVersion     string   `json:"price_version"`
	BoundUnits       string   `json:"bound_units"`
	HeldUnits        string   `json:"held_units"`
	ActualUnits      *string  `json:"actual_units"`
	ExpiresAt        string   `json:"expires_at"`
	ReceiptRef       *string  `json:"receipt_ref"`
	LedgerRefs       []string `json:"ledger_refs"`
	EvidenceConflict bool     `json:"evidence_conflict"`
}

// AdmissionInput 是兼容分步准入的输入契约。
type AdmissionInput struct {
	ReservationID string `json:"reservation_id"`
	DispatchID    string `json:"dispatch_id"`
}

// SettlementInput 是结算声明；权威最终用量仍由网关证据入口核验。
type SettlementInput struct {
	ReceiptRef   string `json:"receipt_ref"`
	ActualUnits  string `json:"actual_units"`
	Unit         string `json:"unit"`
	PriceVersion string `json:"price_version"`
	OccurredAt   string `json:"occurred_at"`
}

// ReleaseInput 允许未准入的本域围栏释放省略 evidence_ref。
type ReleaseInput struct {
	EvidenceRef string `json:"evidence_ref,omitempty"`
}

// ReconciliationInput 只登记查证原因，不携带账务结论。
type ReconciliationInput struct {
	Reason string `json:"reason"`
}
