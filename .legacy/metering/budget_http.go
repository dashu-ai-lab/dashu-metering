package metering

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"regexp"
)

const taskBudgetPath = "/internal/v1/task-budget-checks"
const taskBudgetBodyLimit = 64 << 10

// TaskBudgetReader 只查看当前账户和账本，不分配预算、不产生账本记录。
type TaskBudgetReader interface {
	CheckTaskBudget(context.Context, TaskBudgetQuery) (TaskBudgetStatus, error)
}

// NewTaskBudgetHandler 绑定单一租户及环境；外层监听必须验证客户端证书。
// 只有指定任务宿主才能传入经任务权威确认的员工、项目和组成员信息。
// 不允许将此入口暴露为控制面或网关的发送准入接口。
func NewTaskBudgetHandler(r TaskBudgetReader, cert *x509.Certificate, tenant, env string) (http.Handler, error) {
	if r == nil || cert == nil || len(cert.Raw) == 0 || !budgetWireID(tenant) || !budgetWireID(env) {
		return nil, Invalid
	}
	pin := bytes.Clone(cert.Raw)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if req.URL.Path != taskBudgetPath {
			http.NotFound(w, req)
			return
		}
		if !budgetPeer(req, pin) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		serveTaskBudget(w, req, r, tenant, env)
	}), nil
}

// budgetPeer 使用实际握手验证结果，不能用代理转发的身份头替代。
func budgetPeer(req *http.Request, pin []byte) bool {
	if req.TLS == nil || len(req.TLS.VerifiedChains) == 0 || len(req.TLS.VerifiedChains[0]) == 0 {
		return false
	}
	return bytes.Equal(req.TLS.VerifiedChains[0][0].Raw, pin)
}

func serveTaskBudget(w http.ResponseWriter, req *http.Request, reader TaskBudgetReader, tenant, env string) {
	q, valid := readTaskBudget(w, req)
	if !valid {
		http.Error(w, "invalid budget check", http.StatusBadRequest)
		return
	}
	if q.Tenant != tenant || q.Environment != env {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// UNKNOWN 是权威确认预算覆盖不足或数据不一致，不等价于数据库故障。
	status, err := reader.CheckTaskBudget(req.Context(), q)
	if err != nil || (status != BudgetAvailable && status != BudgetInsufficient && status != BudgetUnknown) {
		http.Error(w, "budget check unavailable", http.StatusServiceUnavailable)
		return
	}
	// 不返回个人或项目余额、内部账户 ID，预检结果也没有授予发送资格。
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Status TaskBudgetStatus `json:"status"`
	}{status})
}

func readTaskBudget(w http.ResponseWriter, req *http.Request) (TaskBudgetQuery, bool) {
	media, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || req.URL.RawQuery != "" {
		return TaskBudgetQuery{}, false
	}
	var q TaskBudgetQuery
	d := json.NewDecoder(http.MaxBytesReader(w, req.Body, taskBudgetBodyLimit))
	d.DisallowUnknownFields()
	// 必须消费到 EOF；不能接受拼接 JSON 或用多余正文绕过长度限制。
	if d.Decode(&q) != nil || d.Decode(new(any)) != io.EOF || !q.valid() || !validBudgetWire(q) {
		return TaskBudgetQuery{}, false
	}
	return q, true
}

var budgetWireIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// 任务协议的标识符窄于通用计量标识符；这里取交集，不改变旧计量调用者。
func budgetWireID(s string) bool {
	return s != "." && s != ".." && budgetWireIDPattern.MatchString(s)
}

func validBudgetWire(q TaskBudgetQuery) bool {
	for _, value := range []string{q.Tenant, q.Environment, q.Employee, q.Unit} {
		if !budgetWireID(value) {
			return false
		}
	}
	if q.Project != "" && !budgetWireID(q.Project) {
		return false
	}
	for _, group := range q.Groups {
		if !budgetWireID(group) {
			return false
		}
	}
	for _, estimate := range q.Estimates {
		if !budgetWireID(estimate.Resource) {
			return false
		}
	}
	return true
}
