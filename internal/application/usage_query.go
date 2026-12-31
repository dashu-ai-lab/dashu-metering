package application

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 用量查询具名边界；多字节文本按字符计数，不按字节截断或取样本差值。
const (
	maxUsageUnit        = 256
	usageHoursPerDay    = 24
	usageCursorParts    = 3
	getUsageSummaryOp   = "getUsageSummary"
	listUsageOp         = "listUsage"
	getUsageOp          = "getUsage"
	listEmployeeUsageOp = "listEmployeeUsage"
)

var (
	// ErrUsageQueryInvalid 表示查询参数违反契约，不进入授权或数据源读取。
	ErrUsageQueryInvalid = specconst.Fail(specconst.CodeBadValue, "用量查询参数不合法", nil)
	// ErrUsageCursorRejected 表示游标不属于本次查询身份、修订、筛选或首读水位。
	ErrUsageCursorRejected = specconst.Fail(specconst.CodeBadValue, "用量列表游标不可用", nil)
	// ErrUsageAuthorityDown 表示在线判权依赖不可用，不返回空列表或全零指标。
	ErrUsageAuthorityDown = specconst.Fail(specconst.CodePolicy, "授权权威不可用", nil)
	// ErrUsageProjectionDown 表示获准的用量投影数据源未装配，失败关闭。
	ErrUsageProjectionDown = specconst.Fail(specconst.CodeDependency, "用量投影依赖不可用", nil)
	usageReference         = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	usageChannels          = map[string]bool{"HARNESS": true, "DIFY": true, "WORKER": true,
		"GATEWAY": true, "WORKFLOW": true}
	usageStates = map[string]bool{"RESERVED": true, "SETTLED": true,
		"RELEASED": true, "UNKNOWN": true}
	usageParameters = map[string]map[string]bool{
		getUsageSummaryOp: {"from": true, "to": true, "unit": true,
			"project_ref": true, "subject_ref": true, "model_ref": true,
			"task_id": true, "channel": true},
		listUsageOp: {"from": true, "to": true, "project_ref": true,
			"subject_ref": true, "model_ref": true, "task_id": true,
			"channel": true, "state": true, "cursor": true, "limit": true},
		getUsageOp: {},
		listEmployeeUsageOp: {"from": true, "to": true, "subject_ref": true,
			"project_ref": true, "provider_ref": true, "task_id": true,
			"model_ref": true, "org_ref": true, "employee_query": true,
			"channel": true, "cursor": true, "limit": true},
	}
)

// UsageQuery 是四项用量读取统一收敛的条件与分页边界；不含请求头或凭据。
type UsageQuery struct {
	Operation                             string
	FromUTC, ToUTC                        string
	Unit, ProjectRef, SubjectRef          string
	ModelRef, TaskID, ProviderRef, OrgRef string
	Channel, State, EmployeeQuery, Cursor string
	Limit                                 int
}

// ParseUsageQuery 按操作白名单逐项收敛参数，不接受未知参数、重复值或越界文本。
func ParseUsageQuery(op string, values map[string][]string) (UsageQuery, error) {
	allowed := usageParameters[op]
	out := UsageQuery{Operation: op, Limit: specconst.DefaultEmployeePage}
	if allowed == nil {
		return out, ErrUsageQueryInvalid
	}
	for name, list := range values {
		if !allowed[name] || len(list) != 1 {
			return out, ErrUsageQueryInvalid
		}
		if err := usageParameter(&out, name, list[0]); err != nil {
			return out, err
		}
	}
	if op == getUsageSummaryOp && out.Unit == "" {
		return out, ErrUsageQueryInvalid
	}
	if op != getUsageOp && !usageWindowValid(out) {
		return out, ErrUsageQueryInvalid
	}
	return out, nil
}

// usageParameter 只做单值字段校验；UTC 时窗的左右边界在窗口核验中比较。
func usageParameter(out *UsageQuery, name, text string) error {
	switch name {
	case "from", "to":
		utc, ok := usageUTC(text)
		if !ok {
			return ErrUsageQueryInvalid
		}
		if name == "from" {
			out.FromUTC = utc
		} else {
			out.ToUTC = utc
		}
	case "unit":
		if text == "" || len(text) > maxUsageUnit {
			return ErrUsageQueryInvalid
		}
		out.Unit = text
	case "employee_query":
		if !usageEmployeeQueryValid(text) {
			return ErrUsageQueryInvalid
		}
		out.EmployeeQuery = text
	case "channel":
		if !usageChannels[text] {
			return ErrUsageQueryInvalid
		}
		out.Channel = text
	case "state":
		if !usageStates[text] {
			return ErrUsageQueryInvalid
		}
		out.State = text
	case "limit":
		limit, err := strconv.Atoi(text)
		if err != nil || limit < 1 || limit > specconst.MaxEmployeeLimit {
			return ErrUsageQueryInvalid
		}
		out.Limit = limit
	case "cursor":
		if len(text) < 1 || len(text) > specconst.MaxCursor {
			return ErrUsageQueryInvalid
		}
		out.Cursor = text
	default:
		if !usageReference.MatchString(text) {
			return ErrUsageQueryInvalid
		}
		usageReferenceField(out, name, text)
	}
	return nil
}

// usageReferenceField 把已校验引用写入对应条件，不推导缺省为通配范围。
func usageReferenceField(out *UsageQuery, name, text string) {
	switch name {
	case "project_ref":
		out.ProjectRef = text
	case "subject_ref":
		out.SubjectRef = text
	case "model_ref":
		out.ModelRef = text
	case "task_id":
		out.TaskID = text
	case "provider_ref":
		out.ProviderRef = text
	case "org_ref":
		out.OrgRef = text
	}
}

// usageUTC 只接受以 Z 结尾的 UTC 时点，并把定点格式归一化为权威时点。
func usageUTC(text string) (string, bool) {
	if !strings.HasSuffix(text, "Z") {
		return "", false
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return "", false
	}
	return parsed.UTC().Format(time.RFC3339Nano), true
}

// usageWindowValid 要求左闭右开、起点严格早于终点且不压缩最长查询天数。
func usageWindowValid(query UsageQuery) bool {
	if query.FromUTC == "" || query.ToUTC == "" {
		return false
	}
	from, errFrom := time.Parse(time.RFC3339Nano, query.FromUTC)
	to, errTo := time.Parse(time.RFC3339Nano, query.ToUTC)
	if errFrom != nil || errTo != nil || !from.Before(to) {
		return false
	}
	maxWindow := time.Duration(specconst.MaxUsageQueryDays) * usageHoursPerDay * time.Hour
	return to.Sub(from) <= maxWindow
}

// usageEmployeeQueryValid 按有效 UTF-8 字符数校验，不静默截断或按字节取样。
func usageEmployeeQueryValid(text string) bool {
	if !utf8.ValidString(text) || text == "" {
		return false
	}
	count := utf8.RuneCountInString(text)
	if count < 1 || count > specconst.MaxEmployeeQuery {
		return false
	}
	for _, ch := range text {
		if ch < ' ' || ch == '\u007f' {
			return false
		}
	}
	return true
}

// ValidInvocationID 把调用号当作不透明标识，拒绝完整路径段与非法形状。
func ValidInvocationID(id string) bool {
	return len(id) >= 1 && len(id) <= specconst.MaxInvocationID &&
		usageReference.MatchString(id) && id != "." && id != ".."
}

// employeeCursorDomain 把员工报表游标限定为独立签名域，不接受其他端点令牌续页。
const employeeCursorDomain = "metering/employees/v1"

// UsageCursorBinding 绑定查询身份、权限修订、完整筛选与页大小；不含偏移声明。
func UsageCursorBinding(caller Caller, query UsageQuery, revision string) string {
	return CanonicalDigest(query.Operation, caller.Subject,
		usageCursorCanonical(caller, query, revision))
}

// EmployeeUsageCursorBinding 在独立签名域内绑定员工报表查询，不复用列表游标。
func EmployeeUsageCursorBinding(caller Caller, query UsageQuery, revision string) string {
	return CanonicalDigest(employeeCursorDomain+":"+query.Operation, caller.Subject,
		usageCursorCanonical(caller, query, revision))
}

func usageCursorCanonical(caller Caller, query UsageQuery, revision string) []byte {
	return []byte(strings.Join([]string{
		caller.Service, caller.Action, caller.Tenant, caller.Environment, caller.Mode,
		revision, query.FromUTC, query.ToUTC, query.Unit, query.ProjectRef,
		query.SubjectRef, query.ModelRef, query.TaskID, query.ProviderRef, query.OrgRef,
		query.Channel, query.State, query.EmployeeQuery, strconv.Itoa(query.Limit)}, "|"))
}

// VerifyUsageCursor 先验绑定摘要，再解析偏移与首读水位，不信任载荷中的身份声明。
func VerifyUsageCursor(binding, cursor string) (int, string, error) {
	parts := strings.Split(cursor, "|")
	if len(parts) != usageCursorParts || !ValidQuotaDigest(parts[0]) || parts[0] != binding {
		return 0, "", ErrUsageCursorRejected
	}
	offset, err := strconv.Atoi(parts[2])
	if err != nil || offset < 0 || parts[1] == "" {
		return 0, "", ErrUsageCursorRejected
	}
	return offset, parts[1], nil
}

// UsageCursorNext 只在验签后的绑定与首读水位上生成下一页游标。
func UsageCursorNext(binding, waterMark string, offset int) string {
	return binding + "|" + waterMark + "|" + strconv.Itoa(offset)
}
