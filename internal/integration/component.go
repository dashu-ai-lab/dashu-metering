package integration

// 组件级端口注入只用于隔离环境 B 级复验：经本域组件正式 HTTP 入口驱动链路，
// 不跨域直写业务表，不把合成数据登记为 FORMAL_ACCEPTANCE 证据。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 组件模式开关须为精确登记值；入口基址由隔离夹具注入，不解析或输出凭据取值。
const (
	EnvComponentMode     = "INTEGRATION_COMPONENT_MODE"
	EnvComponentBaseURL  = "INTEGRATION_COMPONENT_BASE_URL"
	componentRegister    = "/_component/register"
	componentStep        = "/_component/step/"
	componentCandidate   = "/_component/candidates"
	componentBodyLimit   = 8 << 10
	componentTimeout     = 5 * time.Second
	componentNote        = "需注入本域组件级正式入口，只做隔离复验、不冒充权威端口"
	componentGapNote     = "；组件级复验不视为正式验收证据"
	componentUnavailable = "组件入口不可用或回执不可解析"
	componentAssertName  = "explicit_dependency_error"
)

// componentEnvelope 是正式三字段信封；失败回执 data 为空，断言只取自响应本身。
type componentEnvelope struct {
	Code int            `json:"code"`
	Data *componentData `json:"data"`
}

// componentData 只承载调用号与组件自证的断言，不含凭据、正文或账本内容。
type componentData struct {
	InvocationID string      `json:"invocation_id"`
	Actual       string      `json:"actual"`
	Assertions   []Assertion `json:"assertions"`
}

type componentRequest struct {
	ScopeID  string `json:"scope_id"`
	ChangeID string `json:"change_id"`
	Step     string `json:"step"`
}

// ComponentPorts 把组件级 HTTP 入口适配为三个正式端口；回执只取信封与公共头。
type ComponentPorts struct {
	BaseURL string
	Client  *http.Client
}

// Register 按 ScopeID 幂等注册隔离对象，不直接写任何业务表。
func (c ComponentPorts) Register(ctx context.Context, plan Plan) Outcome {
	return c.call(ctx, plan, componentRegister, StepRegister)
}

// Execute 按固定链路步骤调用组件业务用例入口，只回传请求号、调用号与断言。
func (c ComponentPorts) Execute(ctx context.Context, plan Plan, step string) Outcome {
	return c.call(ctx, plan, componentStep+step, step)
}

// Probe 只在显式开关下调用候选入口，允许本域可证事实或显式依赖错误。
func (c ComponentPorts) Probe(ctx context.Context, plan Plan) Outcome {
	return c.call(ctx, plan, componentCandidate, StepCandidates)
}

func (c ComponentPorts) call(ctx context.Context, plan Plan, path, step string) Outcome {
	out := Outcome{Code: specconst.CodeDependency, Actual: componentUnavailable}
	body, err := json.Marshal(componentRequest{ScopeID: plan.ScopeID,
		ChangeID: plan.ChangeID, Step: step})
	if err != nil || c.BaseURL == "" {
		return out
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path,
		bytes.NewReader(body))
	if err != nil {
		return out
	}
	req.Header.Set(specconst.HeaderRequestID, "component-"+step+"-"+plan.ScopeID)
	req.Header.Set(specconst.HeaderCacheControl, specconst.CacheNoStore)
	res, err := c.client().Do(req)
	if err != nil {
		return out
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, componentBodyLimit))
	if err != nil {
		return out
	}
	var envelope componentEnvelope
	if json.Unmarshal(raw, &envelope) != nil {
		return out
	}
	out.RequestID = res.Header.Get(specconst.HeaderRequestID)
	out.Code, out.Actual = envelope.Code, ""
	if envelope.Data != nil {
		out.InvocationID, out.Actual = envelope.Data.InvocationID, envelope.Data.Actual
		out.Assertions = envelope.Data.Assertions
	}
	if out.Code == specconst.CodeDependency && len(out.Assertions) == 0 {
		out.Assertions = []Assertion{{Name: componentAssertName,
			Expected: strconv.Itoa(specconst.CodeDependency),
			Actual:   strconv.Itoa(out.Code), Passed: true}}
	}
	return out
}

func (c ComponentPorts) client() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: componentTimeout}
}

// ComponentPlanFromEnv 只登记隔离两库与组件入口两项依赖，避免把环境变量冒充 C 级授权。
func ComponentPlanFromEnv(getenv func(string) string, cfg Config) Plan {
	if getenv == nil {
		getenv = os.Getenv
	}
	plan := basePlan(getenv, cfg)
	plan.Dependencies = componentDependencies(getenv)
	return plan
}

func componentDependencies(getenv func(string) string) []Dependency {
	allDSN := true
	for _, key := range isolatedDSNKeys {
		allDSN = allDSN && set(getenv, key)
	}
	return []Dependency{
		{Name: "isolated_postgres", Source: strings.Join(isolatedDSNKeys, ","),
			Condition: isolatedNote, Ready: allDSN},
		{Name: "component_ports", Source: EnvComponentBaseURL,
			Condition: componentNote, Ready: set(getenv, EnvComponentBaseURL)},
	}
}

// FormalConditions 登记组件复验仍未具备的正式验收条件，一律标为未就绪。
func FormalConditions(getenv func(string) string) []Dependency {
	if getenv == nil {
		getenv = os.Getenv
	}
	out := make([]Dependency, 0)
	for _, dep := range dependencyList(getenv) {
		if dep.Name == "isolated_postgres" {
			continue
		}
		out = append(out, Dependency{Name: dep.Name, Source: dep.Source,
			Condition: dep.Condition + componentGapNote})
	}
	return out
}
