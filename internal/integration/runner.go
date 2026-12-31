// Package integration 提供 04 §3.1 要求的可重复执行隔离联调编排入口。
// 编排器只通过正式管理接口与业务用例端口驱动链路，不跨域直写业务表、不伪造成功。
package integration

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 证据等级、步骤状态与链路步骤的登记取值；隔离端到端不等于正式环境验收。
const (
	EvidenceSimulated = "SIMULATED"
	EvidenceComponent = "COMPONENT"
	EvidenceIsolated  = "ISOLATED_E2E"
	EvidenceFormal    = "FORMAL_ACCEPTANCE"
	StepPassed        = "PASSED"
	StepBlocked       = "BLOCKED"
	StepFailed        = "FAILED"
	StepSkipped       = "SKIPPED"
	StatusBlocked     = "BLOCKED"
	StatusFailed      = "FAILED"
	StatusCompleted   = "COMPLETED"
	StepRegister      = "register"
	StepPreconditions = "preconditions"
	StepAdmit         = "admit"
	StepRead          = "read"
	StepSettle        = "settle"
	StepRelease       = "release"
	StepRevoke        = "revoke"
	StepRetest        = "retest"
	StepCleanup       = "cleanup"
	StepCandidates    = "candidates"
	maxScopeLength    = 128
)

var scopePattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,` +
	strconv.Itoa(maxScopeLength) + `}$`)

// Dependency 是一项外部依赖的登记；Source 只记来源名称，不记凭据取值。
type Dependency struct {
	Name      string `json:"name"`
	Source    string `json:"source"`
	Condition string `json:"condition"`
	Ready     bool   `json:"ready"`
}

// Assertion 记录预期与实际结果，缺断言不得判为通过。
type Assertion struct {
	Name     string `json:"name"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
	Passed   bool   `json:"passed"`
}

// Outcome 是正式入口的步骤回执；Code 为已登记六位错误码，零值表示成功。
type Outcome struct {
	RequestID    string      `json:"request_id"`
	InvocationID string      `json:"invocation_id"`
	Actual       string      `json:"actual"`
	Code         int         `json:"code"`
	Assertions   []Assertion `json:"assertions"`
}

// Step 记录单步请求号、调用号、断言与状态，供证据台账核验。
type Step struct {
	Name         string      `json:"name"`
	RequestID    string      `json:"request_id"`
	InvocationID string      `json:"invocation_id"`
	Expected     string      `json:"expected"`
	Actual       string      `json:"actual"`
	Code         int         `json:"code"`
	Assertions   []Assertion `json:"assertions"`
	Status       string      `json:"status"`
}

// Plan 是单次联调的独立范围；ScopeID 用于可重入回读已注册对象。
type Plan struct {
	ChangeID, Environment, CandidateVersion, ScopeID string
	CandidatesEnabled                                bool
	Dependencies                                     []Dependency
	Steps                                            []string
}

// Report 是单次运行的证据产出，不含密钥、正文或凭据取值。
type Report struct {
	ChangeID         string       `json:"change_id"`
	Environment      string       `json:"environment"`
	CandidateVersion string       `json:"candidate_version"`
	ScopeID          string       `json:"scope_id"`
	EvidenceLevel    string       `json:"evidence_level"`
	Status           string       `json:"status"`
	Cleanup          string       `json:"cleanup"`
	Steps            []Step       `json:"steps"`
	Completed        []string     `json:"completed"`
	Blocked          []Dependency `json:"blocked"`
	Pending          []Dependency `json:"pending_conditions"`
	Success          bool         `json:"success"`
}

// RegistryPort 是按 ScopeID 幂等注册测试数据的正式管理接口。
type RegistryPort interface {
	Register(context.Context, Plan) Outcome
}

// FlowPort 是自动补齐前置流程与业务链路的正式业务用例入口。
type FlowPort interface {
	Execute(context.Context, Plan, string) Outcome
}

// CandidatePort 是候选探测入口；只在显式开关下调用。
type CandidatePort interface {
	Probe(context.Context, Plan) Outcome
}

// Runner 按依赖顺序编排；端口缺失与依赖缺失一律精确阻塞。
// EvidenceCap 限定最高证据等级，组件级注入不得产出 FORMAL_ACCEPTANCE。
// Pending 只登记未具备的正式验收条件，不影响隔离链路的精确阻塞判定。
type Runner struct {
	Registry    RegistryPort
	Flow        FlowPort
	Candidates  CandidatePort
	EvidenceCap string
	Pending     []Dependency
}

// DefaultSteps 是准入→读回→结算／释放→撤权→复测→收尾的固定顺序。
func DefaultSteps() []string {
	return []string{StepRegister, StepPreconditions, StepAdmit, StepRead,
		StepSettle, StepRelease, StepRevoke, StepRetest, StepCandidates, StepCleanup}
}

// Run 先核验范围与依赖，再逐步执行；任一步失败即停止业务链路并尝试收尾。
func (r *Runner) Run(ctx context.Context, plan Plan) Report {
	out := newReport(plan, r.Pending)
	if !scopePattern.MatchString(plan.ScopeID) || plan.ChangeID == "" ||
		len(plan.Steps) == 0 || len(plan.Dependencies) == 0 {
		out.Blocked = append(out.Blocked, Dependency{Name: "plan", Source: "联调入口",
			Condition: "需要合法 ScopeID、变更 ID、依赖清单与步骤清单"})
		return out
	}
	out.Completed = readyNames(plan.Dependencies)
	gaps := r.dependencyGaps(plan)
	if len(gaps) != 0 {
		out.Blocked = append(out.Blocked, gaps...)
		r.setLevel(&out, EvidenceComponent)
		return out
	}
	r.setLevel(&out, EvidenceIsolated)
	return r.runSteps(ctx, plan, out)
}

func newReport(plan Plan, pending []Dependency) Report {
	if pending == nil {
		pending = []Dependency{}
	}
	return Report{ChangeID: plan.ChangeID, Environment: plan.Environment,
		CandidateVersion: plan.CandidateVersion, ScopeID: plan.ScopeID,
		EvidenceLevel: EvidenceSimulated, Status: StatusBlocked,
		Steps: []Step{}, Completed: []string{}, Blocked: []Dependency{},
		Pending: pending, Cleanup: StepSkipped}
}

// setLevel 统一收敛证据等级；未知上限按最低等级失败关闭，绝不升到正式验收。
func (r *Runner) setLevel(out *Report, level string) {
	out.EvidenceLevel = cappedEvidence(level, r.EvidenceCap)
}

func cappedEvidence(level, capLevel string) string {
	if capLevel == "" {
		return level
	}
	limit := evidenceRank(capLevel)
	if limit < 0 {
		return EvidenceSimulated
	}
	if evidenceRank(level) > limit {
		return evidenceLevel(limit)
	}
	return level
}

func evidenceRank(level string) int {
	switch level {
	case EvidenceSimulated:
		return 0
	case EvidenceComponent:
		return 1
	case EvidenceIsolated:
		return 2
	case EvidenceFormal:
		return 3
	default:
		return -1
	}
}

func evidenceLevel(rank int) string {
	for _, level := range []string{EvidenceSimulated, EvidenceComponent,
		EvidenceIsolated, EvidenceFormal} {
		if evidenceRank(level) == rank {
			return level
		}
	}
	return EvidenceSimulated
}

func readyNames(deps []Dependency) []string {
	out := make([]string, 0, len(deps))
	for _, dep := range deps {
		if dep.Ready {
			out = append(out, dep.Name)
		}
	}
	return out
}

// dependencyGaps 把未就绪依赖与未装配权威入口收敛为精确阻塞项。
func (r *Runner) dependencyGaps(plan Plan) []Dependency {
	out := make([]Dependency, 0)
	for _, dep := range plan.Dependencies {
		if !dep.Ready {
			out = append(out, dep)
		}
	}
	if r.Registry == nil {
		out = append(out, Dependency{Name: "registry_port", Source: "正式管理接口",
			Condition: "需身份／目录／项目／授权／额度所属服务的注册入口"})
	}
	if r.Flow == nil {
		out = append(out, Dependency{Name: "flow_port", Source: "业务用例入口",
			Condition: "需准入、读回、结算／释放、撤权与收尾的正式业务用例"})
	}
	if r.Candidates == nil {
		out = append(out, Dependency{Name: "candidate_port", Source: "候选探测入口",
			Condition: "需显式开启后只返回本域可证事实或显式依赖错误的探测入口"})
	}
	return out
}

func (r *Runner) runSteps(ctx context.Context, plan Plan, out Report) Report {
	invocation := ""
	for _, name := range plan.Steps {
		if name == StepCandidates && !plan.CandidatesEnabled {
			out.Steps = append(out.Steps, Step{Name: name, Status: StepSkipped})
			continue
		}
		outcome := r.outcome(ctx, plan, name)
		step := Step{Name: name, RequestID: outcome.RequestID,
			InvocationID: outcome.InvocationID, Actual: outcome.Actual,
			Code: outcome.Code, Assertions: outcome.Assertions, Status: StepPassed,
			Expected: strconv.Itoa(specconst.CodeSuccess)}
		if invocation != "" && outcome.InvocationID != "" &&
			outcome.InvocationID != invocation {
			step.Code, step.Status = specconst.CodeConflict, StepFailed
		}
		if outcome.InvocationID != "" && invocation == "" {
			invocation = outcome.InvocationID
		}
		if !stepAccepted(name, outcome) || step.Status != StepPassed {
			if step.Status == StepPassed {
				step.Status = StepFailed
			}
			out.Steps = append(out.Steps, step)
			out.Status = StatusFailed
			out.Cleanup = r.cleanup(ctx, plan)
			return out
		}
		out.Steps = append(out.Steps, step)
		out.Completed = append(out.Completed, name)
		if name == StepCleanup {
			out.Cleanup = StepPassed
		}
	}
	out.Status, out.Success = StatusCompleted, true
	if out.Cleanup == StepSkipped {
		out.Cleanup = r.cleanup(ctx, plan)
	}
	return out
}

// stepAccepted 允许候选探测按 8.1 口径只报 503003，其余步骤必须零错误码且断言齐备。
func stepAccepted(name string, outcome Outcome) bool {
	if !assertionsPassed(outcome.Assertions) {
		return false
	}
	if outcome.Code == specconst.CodeSuccess {
		return true
	}
	return name == StepCandidates && outcome.Code == specconst.CodeDependency
}

func (r *Runner) outcome(ctx context.Context, plan Plan, name string) Outcome {
	switch name {
	case StepRegister:
		return r.Registry.Register(ctx, plan)
	case StepCandidates:
		return r.Candidates.Probe(ctx, plan)
	default:
		return r.Flow.Execute(ctx, plan, name)
	}
}

func (r *Runner) cleanup(ctx context.Context, plan Plan) string {
	if r.Flow == nil {
		return StepSkipped
	}
	outcome := r.Flow.Execute(ctx, plan, StepCleanup)
	if outcome.Code == specconst.CodeSuccess && assertionsPassed(outcome.Assertions) {
		return StepPassed
	}
	return StepFailed
}

func assertionsPassed(items []Assertion) bool {
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		if !item.Passed {
			return false
		}
	}
	return true
}

// EncodeReport 输出结构化证据；不含密钥、正文或凭据取值。
func EncodeReport(report Report) ([]byte, error) {
	return json.MarshalIndent(report, "", "  ")
}
