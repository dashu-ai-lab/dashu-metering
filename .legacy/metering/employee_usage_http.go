package metering

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	employeeUsagePath   = "/internal/v1/usage/employees"
	employeeUsageAction = "usage.employees.list"
	employeeCursorTTL   = 5 * time.Minute
	employeeCursorMax   = 2048
)

// EmployeeUsageAuthority 返回该查询的当前授权修订。修订必须覆盖员工、组织、项目及
// 对象可见性；仅返回登录会话版本不符合契约。每次调用仍需核验查询与对象权限。
type EmployeeUsageAuthority interface {
	UsageReadAuthority
	UsageScopeRevision(context.Context, UsageReadQuery, string) (string, error)
}

// EmployeeUsageReader 只返回完整的已授权汇总，员工 ID 唯一且按升序排列。
// 分页边界不允许将上游截断或未经授权的列表作为输入。
type EmployeeUsageReader interface {
	ReadEmployeeUsage(context.Context, UsageReadQuery, UsageReadAuthority) ([]EmployeeUsage, time.Time, error)
}

type employeeUsageHTTP struct {
	reader    EmployeeUsageReader
	authority EmployeeUsageAuthority
	key       []byte
	now       func() time.Time
}

type employeeUsagePage struct {
	Items []EmployeeUsage `json:"items"`
	Next  *string         `json:"next_cursor"`
	AsOf  time.Time       `json:"as_of"`
}

// MountEmployeeUsage 只在显式注入报表事实、当前授权和专用游标签名密钥后注册。
// 部署者须使用能验证控制面短期凭据及员工委托的 Policy；不得在公共监听器注册。
// 密钥由部署端生成和管理，各实例须使用一致的密钥才可续页。
func (s *Service) MountEmployeeUsage(mux *http.ServeMux, reader EmployeeUsageReader,
	authority EmployeeUsageAuthority, cursorKey []byte) error {
	if !s.hasReportAuthentication() || s.now == nil || mux == nil || reader == nil || authority == nil {
		return DependencyDown
	}
	if len(cursorKey) < 32 {
		return DependencyDown
	}
	h := employeeUsageHTTP{reader: reader, authority: authority, key: append([]byte(nil), cursorKey...), now: s.now}
	mux.HandleFunc("GET "+employeeUsagePath, s.authenticatedEndpoint(h.serve, true))
	return nil
}

// GET 只接受查询参数；不消费请求体、幂等键或任何自报身份头。
func (h employeeUsageHTTP) serve(w http.ResponseWriter, r *http.Request, principal Principal) error {
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		return InvalidFormat
	}
	q, limit, raw, err := parseEmployeeUsage(r.URL.RawQuery, principal)
	if err != nil {
		return err
	}
	page, err := h.page(r.Context(), q, limit, raw)
	if err != nil {
		return err
	}
	send(w, http.StatusOK, 0, "success", page)
	return nil
}

// 拒绝重复、空值和不认识的字段；对尚无可信数据源的合法筛选显式失败，不能忽略后扩大范围。
// 接口 model_ref 指实际模型，不能拿计量库当前能读到的逻辑模型替代。
func parseEmployeeUsage(raw string, p Principal) (UsageReadQuery, int, string, error) {
	q := UsageReadQuery{Principal: p}
	v, err := url.ParseQuery(raw)
	if err != nil {
		return q, 0, "", InvalidFormat
	}
	unsupported := false
	for key, values := range v {
		if len(values) != 1 || values[0] == "" || len(values[0]) > employeeCursorMax {
			return q, 0, "", Invalid
		}
		switch key {
		case "from", "to", "subject_ref", "project_ref", "provider_ref", "task_id", "cursor", "limit":
		case "model_ref", "org_ref", "channel", "employee_query":
			unsupported = true
		default:
			return q, 0, "", Invalid
		}
	}
	if v.Get("from") == "" || v.Get("to") == "" {
		return q, 0, "", Missing
	}
	q.From, err = time.Parse(time.RFC3339Nano, v.Get("from"))
	if err != nil {
		return q, 0, "", Invalid
	}
	q.To, err = time.Parse(time.RFC3339Nano, v.Get("to"))
	if err != nil {
		return q, 0, "", Invalid
	}
	q.From, q.To = q.From.UTC(), q.To.UTC()
	q.Employee, q.ProjectRef = v.Get("subject_ref"), v.Get("project_ref")
	q.Provider, q.Task = v.Get("provider_ref"), v.Get("task_id")
	if err = q.validate(); err != nil {
		return q, 0, "", err
	}
	if q.ProjectRef == "" {
		q.ProjectRef = p.Project
	}
	limit := 50
	if v.Has("limit") {
		limit, err = strconv.Atoi(v.Get("limit"))
		if err != nil || limit < 1 || limit > 100 {
			return q, 0, "", Invalid
		}
	}
	if unsupported {
		return q, 0, "", DependencyDown
	}
	return q, limit, v.Get("cursor"), nil
}

// 不在令牌中存放用户、员工或原始筛选字段。绑定查询身份、权限修订、完整可见
// 汇总快照及首读水位；分页期间任一可见汇总变化即要求从第一页重新查询。
type employeeCursor struct {
	Binding  [32]byte  `json:"b"`
	Snapshot [32]byte  `json:"s"`
	Offset   int       `json:"o"`
	AsOf     time.Time `json:"w"`
	Expires  time.Time `json:"e"`
}

func (h employeeUsageHTTP) page(ctx context.Context, q UsageReadQuery, limit int,
	raw string) (employeeUsagePage, error) {
	var page employeeUsagePage
	rev, err := h.revision(ctx, q)
	if err != nil {
		return page, err
	}
	binding, err := usageDigest(struct {
		Query    UsageReadQuery
		Revision string
		Limit    int
	}{q, rev, limit})
	if err != nil {
		return page, err
	}
	now := h.now().UTC()
	c := employeeCursor{Binding: binding, Expires: now.Add(employeeCursorTTL)}
	if raw != "" {
		c, err = h.decodeCursor(raw)
		if err != nil || c.Binding != binding || c.Offset <= 0 || c.AsOf.IsZero() || !now.Before(c.Expires) {
			return page, Invalid
		}
	}
	items, asOf, err := h.reader.ReadEmployeeUsage(withUsageRevision(ctx, rev), q, h.authority)
	if err != nil {
		return page, err
	}
	// 查询前后均验修订，避免把权限变更期间读取的结果发给调用方。
	current, err := h.revision(ctx, q)
	if err != nil {
		return page, err
	}
	if current != rev {
		return page, Forbidden
	}
	if asOf.IsZero() || items == nil {
		return page, DependencyDown
	}
	snapshot, err := usageDigest(items)
	if err != nil {
		return page, err
	}
	if raw == "" {
		c.Snapshot, c.AsOf = snapshot, asOf.UTC()
	} else if c.Snapshot != snapshot || c.Offset >= len(items) {
		return page, Invalid
	}
	end := min(c.Offset+limit, len(items))
	page.Items, page.AsOf = items[c.Offset:end], c.AsOf
	if end < len(items) {
		c.Offset = end
		next, err := h.encodeCursor(c)
		if err != nil {
			return employeeUsagePage{}, err
		}
		page.Next = &next
	}
	return page, nil
}

func (h employeeUsageHTTP) revision(ctx context.Context, q UsageReadQuery) (string, error) {
	rev, err := h.authority.UsageScopeRevision(ctx, q, employeeUsageAction)
	if err != nil {
		return "", classify(err, PolicyDown)
	}
	if rev == "" {
		return "", PolicyDown
	}
	return rev, nil
}

func usageDigest(value any) ([32]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return [32]byte{}, Internal
	}
	return sha256.Sum256(raw), nil
}

// 签名域只用于员工报表，不能用其他端点的令牌续页。验证通过前不解析载荷。
func (h employeeUsageHTTP) signCursor(body string) []byte {
	mac := hmac.New(sha256.New, h.key)
	_, _ = mac.Write([]byte("governance/employees/v1:" + body))
	return mac.Sum(nil)
}

func (h employeeUsageHTTP) encodeCursor(c employeeCursor) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", Internal
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	return body + "." + base64.RawURLEncoding.EncodeToString(h.signCursor(body)), nil
}

func (h employeeUsageHTTP) decodeCursor(token string) (employeeCursor, error) {
	var c employeeCursor
	body, proof, ok := strings.Cut(token, ".")
	if !ok || len(token) > employeeCursorMax {
		return c, Invalid
	}
	encoding := base64.RawURLEncoding.Strict()
	sig, err := encoding.DecodeString(proof)
	if err != nil || !hmac.Equal(sig, h.signCursor(body)) {
		return c, Invalid
	}
	raw, err := encoding.DecodeString(body)
	if err != nil || json.Unmarshal(raw, &c) != nil {
		return employeeCursor{}, Invalid
	}
	return c, nil
}
