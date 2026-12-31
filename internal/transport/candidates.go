package transport

import (
	"net/http"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 候选隔离路径上限；名称只作登记域标识，不是已签发受众或动作值。
const (
	maxCandidatePath = 256
)

// CandidateBranches 逐项对应 M-06、M-07、H-03、11 项交接与 16 项授权矩阵登记域。
var CandidateBranches = []string{
	"quota-recovery", "enhanced-reporting", "admission-finalization",
	"handoff", "authorization-matrix",
}

var errCandidate = specconst.Fail(specconst.CodeMisconfigured, "候选分支登记不完整", nil)

// CandidateBranch 是待会签能力的显式开关分支；Paths 为空表示具体线规尚未交接。
type CandidateBranch struct {
	Name    string
	Enabled bool
	Paths   []string
}

// RegisterCandidates 只为显式开启的分支注册隔离路径，且只返回本域显式依赖错误。
func (rt *Router) RegisterCandidates(branches []CandidateBranch) error {
	if rt == nil {
		return errCandidate
	}
	seen := make(map[string]bool)
	for _, op := range Operations {
		seen[op.Path] = true
	}
	for _, branch := range branches {
		if !knownBranch(branch.Name) {
			return errCandidate
		}
		for _, path := range branch.Paths {
			if !validCandidatePath(path) || seen[path] {
				return errCandidate
			}
			seen[path] = true
			if !branch.Enabled {
				continue
			}
			rt.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
				Begin(w, r)
				WriteError(w, r, specconst.CodeDependency)
			})
		}
	}
	return nil
}

func knownBranch(name string) bool {
	for _, candidate := range CandidateBranches {
		if candidate == name {
			return true
		}
	}
	return false
}

// validCandidatePath 只接受私有命名空间，禁止公开 /api/v2 与基线路径重复注册。
func validCandidatePath(path string) bool {
	return strings.HasPrefix(path, specconst.PrefixInternalV1+"/") &&
		!strings.HasPrefix(path, "/api/v2") && !strings.Contains(path, "..") &&
		!strings.ContainsAny(path, " \t\r\n") && len(path) <= maxCandidatePath
}
