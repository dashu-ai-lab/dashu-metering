package transport

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 预检契约上限与标识形态来自 openapi.task-budget-v1-review.yaml 与费率评审稿。
const (
	maxPreflightGroups    = 100
	maxPreflightEstimates = 201
	maxPreflightResources = 10000
	tariffTextTime        = "2006-01-02 15:04:05-07"
	tariffMicroTime       = "2006-01-02 15:04:05.999999-07"
)

var (
	preflightIdentifier = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	preflightUnit       = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,32}$`)
	preflightUnits      = regexp.MustCompile(`^(0|[1-9][0-9]{0,15})(\.[0-9]{1,8})?$`)
	preflightZero       = regexp.MustCompile(`^0(\.0+)?$`)
)

type budgetEstimateBody struct {
	Resource string `json:"resource"`
	Units    string `json:"units"`
}

// 请求体字段与正式分册逐项对应；未知字段与拼接 JSON 由严格解码拒绝。
type budgetRequestBody struct {
	TenantID       string               `json:"tenant_id"`
	EnvironmentRef string               `json:"environment_ref"`
	EmployeeID     string               `json:"employee_id"`
	ProjectID      string               `json:"project_id,omitempty"`
	Unit           string               `json:"unit"`
	Groups         []string             `json:"groups"`
	Estimates      []budgetEstimateBody `json:"estimates"`
}

type tariffScopeBody struct {
	TenantID       string `json:"tenant_id"`
	EnvironmentRef string `json:"environment_ref"`
}

// TariffResponse 是当前费率预览，resources 直接取自 16 字段版 rate_items。
type TariffResponse struct {
	Scope        tariffScopeBody   `json:"scope"`
	Unit         string            `json:"unit"`
	PriceVersion string            `json:"price_version"`
	EffectiveAt  string            `json:"effective_at"`
	EndsAt       string            `json:"ends_at"`
	Resources    []json.RawMessage `json:"resources"`
}

// PreflightHandlers 只依赖应用窄端口；不接收数据库连接、不信任代理身份头。
type PreflightHandlers struct {
	Budget application.BudgetProjection
	Tariff application.TariffProjection
}

// CheckTaskBudget 只读返回三态，不预占、不授许可、不返回内部账户 ID 或余额。
func (h *PreflightHandlers) CheckTaskBudget(w http.ResponseWriter, r *http.Request) {
	caller, ok := TrustedCaller(r)
	if !ok {
		WriteError(w, r, specconst.CodeForbidden)
		return
	}
	body, code := readStrictBody(r)
	if code != specconst.CodeSuccess {
		WriteError(w, r, code)
		return
	}
	var raw budgetRequestBody
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		WriteError(w, r, specconst.CodeBadValue)
		return
	}
	req, ok := validateBudgetBody(raw)
	if !ok {
		WriteError(w, r, specconst.CodeBadValue)
		return
	}
	if caller.Tenant != req.Tenant || caller.Environment != req.Environment {
		WriteError(w, r, specconst.CodeForbidden)
		return
	}
	status, err := application.CheckTaskBudget(r.Context(), caller, req, h.Budget)
	if err != nil {
		WriteError(w, r, budgetErrorCode(err))
		return
	}
	WriteData(w, r, specconst.StatusOK, map[string]string{"status": status})
}

// readStrictBody 限长读取且拒绝超 64 KiB 与空正文，不静默截断。
func readStrictBody(r *http.Request) ([]byte, int) {
	if r.Body == nil {
		return nil, specconst.CodeMissingInput
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, specconst.MaxRequestBody+1))
	if err != nil || len(body) > specconst.MaxRequestBody {
		return nil, specconst.CodeBadFormat
	}
	if len(body) == 0 {
		return nil, specconst.CodeMissingInput
	}
	return body, specconst.CodeSuccess
}

// validateBudgetBody 校验标识、单位、组与估算的唯一性及非零定点字符串。
func validateBudgetBody(raw budgetRequestBody) (application.BudgetCheck, bool) {
	out := application.BudgetCheck{Tenant: raw.TenantID, Environment: raw.EnvironmentRef,
		EmployeeID: raw.EmployeeID, ProjectID: raw.ProjectID, Unit: raw.Unit,
		Groups: raw.Groups, Estimates: make([]application.Estimate, 0, len(raw.Estimates))}
	if !preflightIdentifier.MatchString(raw.TenantID) || raw.TenantID == "." ||
		raw.TenantID == ".." || !preflightIdentifier.MatchString(raw.EnvironmentRef) ||
		!preflightIdentifier.MatchString(raw.EmployeeID) || !preflightUnit.MatchString(raw.Unit) ||
		(raw.ProjectID != "" && !preflightIdentifier.MatchString(raw.ProjectID)) ||
		len(raw.Groups) > maxPreflightGroups || len(raw.Estimates) == 0 ||
		len(raw.Estimates) > maxPreflightEstimates || raw.Groups == nil || raw.Estimates == nil {
		return out, false
	}
	groups, resources := make(map[string]bool), make(map[string]bool)
	for _, group := range raw.Groups {
		if !preflightIdentifier.MatchString(group) || groups[group] {
			return out, false
		}
		groups[group] = true
	}
	for _, item := range raw.Estimates {
		if !preflightIdentifier.MatchString(item.Resource) || resources[item.Resource] ||
			!preflightUnits.MatchString(item.Units) || preflightZero.MatchString(item.Units) {
			return out, false
		}
		resources[item.Resource] = true
		out.Estimates = append(out.Estimates,
			application.Estimate{Resource: item.Resource, Units: item.Units})
	}
	return out, true
}

func budgetErrorCode(err error) int {
	if errors.Is(err, application.ErrBindingMismatch) {
		return specconst.CodeForbidden
	}
	return specconst.CodeDatabase
}

// CurrentTariff 只接受两个绑定查询参数、无请求体，按权威读取时点选唯一版本。
func (h *PreflightHandlers) CurrentTariff(w http.ResponseWriter, r *http.Request) {
	caller, ok := TrustedCaller(r)
	if !ok {
		WriteError(w, r, specconst.CodeForbidden)
		return
	}
	if r.ContentLength > 0 || (r.Body != nil && !emptyBody(r)) {
		WriteError(w, r, specconst.CodeBadFormat)
		return
	}
	query := r.URL.Query()
	if len(query["tenant_id"]) == 0 || len(query["environment_ref"]) == 0 {
		WriteError(w, r, specconst.CodeMissingInput)
		return
	}
	if len(query) != 2 || len(query["tenant_id"]) != 1 || len(query["environment_ref"]) != 1 ||
		query.Get("tenant_id") == "" || query.Get("environment_ref") == "" {
		WriteError(w, r, specconst.CodeBadValue)
		return
	}
	tenant, environment := query.Get("tenant_id"), query.Get("environment_ref")
	if !preflightIdentifier.MatchString(tenant) || !preflightIdentifier.MatchString(environment) {
		WriteError(w, r, specconst.CodeBadValue)
		return
	}
	if caller.Tenant != tenant || caller.Environment != environment {
		WriteError(w, r, specconst.CodeForbidden)
		return
	}
	h.writeCurrentTariff(w, r, application.Scope{Tenant: tenant, Environment: environment})
}

func emptyBody(r *http.Request) bool {
	one := make([]byte, 1)
	n, err := r.Body.Read(one)
	return n == 0 && errors.Is(err, io.EOF)
}

// writeCurrentTariff 把 16 字段预览收敛为正式 Tariff，围栏冲突一律失败关闭。
func (h *PreflightHandlers) writeCurrentTariff(
	w http.ResponseWriter, r *http.Request, scope application.Scope,
) {
	if h.Tariff == nil {
		WriteError(w, r, specconst.CodeDependency)
		return
	}
	preview, err := h.Tariff.Current(r.Context(), scope)
	if err != nil {
		WriteError(w, r, tariffErrorCode(err))
		return
	}
	resources, ok := tariffResources(preview.RateItems)
	if !ok {
		WriteError(w, r, specconst.CodeDependency)
		return
	}
	effective, okStart := tariffTime(preview.EffectiveAtUTC)
	ends, okEnd := tariffTime(preview.EndsAtUTC)
	readAt, okRead := tariffTime(preview.ReadAtUTC)
	if !okStart || !okEnd || !okRead || !ends.After(effective) ||
		effective.After(readAt) || !readAt.Before(ends) ||
		!preflightIdentifier.MatchString(preview.VersionID) ||
		!preflightIdentifier.MatchString(preview.Unit) || !preflightUnit.MatchString(preview.Unit) {
		WriteError(w, r, specconst.CodeDependency)
		return
	}
	WriteData(w, r, specconst.StatusOK, TariffResponse{
		Scope: tariffScopeBody{TenantID: scope.Tenant, EnvironmentRef: scope.Environment},
		Unit:  preview.Unit, PriceVersion: preview.VersionID,
		EffectiveAt: effective.Format(time.RFC3339), EndsAt: ends.Format(time.RFC3339),
		Resources: resources})
}

func tariffErrorCode(err error) int {
	if errors.Is(err, application.ErrTariffConflict) {
		return specconst.CodeInternal
	}
	return specconst.CodeDependency
}

// tariffRateItemsUnique 用流式解码拒绝重复围栏键，不用 map 静默去重或挑最便宜项。
func tariffRateItemsUnique(raw string) bool {
	dec := json.NewDecoder(strings.NewReader(raw))
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return false
		}
		name, ok := key.(string)
		if !ok || name == "" || seen[name] {
			return false
		}
		seen[name] = true
		var value json.RawMessage
		if err = dec.Decode(&value); err != nil {
			return false
		}
	}
	if _, err = dec.Token(); err != nil {
		return false
	}
	return errors.Is(dec.Decode(new(any)), io.EOF)
}

// tariffResources 按围栏键稳定排序，缺 fence 或超上限时不返回部分围栏。
func tariffResources(raw string) ([]json.RawMessage, bool) {
	if !tariffRateItemsUnique(raw) {
		return nil, false
	}
	var items map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &items); err != nil ||
		len(items) == 0 || len(items) > maxPreflightResources {
		return nil, false
	}
	keys := make([]string, 0, len(items))
	for key := range items {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]json.RawMessage, 0, len(keys))
	for _, key := range keys {
		var resource struct {
			Fence json.RawMessage `json:"fence"`
		}
		if err := json.Unmarshal(items[key], &resource); err != nil || len(resource.Fence) == 0 {
			return nil, false
		}
		out = append(out, items[key])
	}
	return out, true
}

func tariffTime(raw string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, tariffTextTime, tariffMicroTime} {
		if at, err := time.Parse(layout, raw); err == nil {
			return at.UTC(), true
		}
	}
	return time.Time{}, false
}
