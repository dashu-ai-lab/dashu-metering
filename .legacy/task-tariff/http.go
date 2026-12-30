package tasktariff

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

const currentPath = "/internal/v1/task-tariffs/current"

// CurrentReader 只暴露当前生效版本；历史版本由计量内部按锁定引用读取。
type CurrentReader interface {
	CurrentTariff(context.Context, TariffScope) (TariffVersion, error)
}

// NewCurrentHandler 为单租户和环境绑定一个任务中心证书。
// 外层监听必须开启 RequireAndVerifyClientCert；普通头字段不能代替已验证的证书。
func NewCurrentHandler(reader CurrentReader, peer *x509.Certificate, scope TariffScope) (http.Handler, error) {
	if reader == nil || peer == nil || len(peer.Raw) == 0 || !id(scope.Tenant) || !id(scope.Environment) {
		return nil, ErrUnavailable
	}
	pin := bytes.Clone(peer.Raw)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path != currentPath {
			http.NotFound(w, r)
			return
		}
		if !verifiedPeer(r, pin) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		serveCurrent(w, r, reader, scope)
	}), nil
}

func verifiedPeer(r *http.Request, pin []byte) bool {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		return false
	}
	return bytes.Equal(r.TLS.VerifiedChains[0][0].Raw, pin)
}

// serveCurrent 在读取前拒绝跨范围访问；读取失败不返回空费率或零价。
func serveCurrent(w http.ResponseWriter, r *http.Request, reader CurrentReader, scope TariffScope) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	tenant, environment := query["tenant_id"], query["environment_ref"]
	if err != nil || len(query) != 2 || len(tenant) != 1 || len(environment) != 1 ||
		!id(tenant[0]) || !id(environment[0]) || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		http.Error(w, "invalid tariff scope", http.StatusBadRequest)
		return
	}
	if scope.Tenant != tenant[0] || scope.Environment != environment[0] {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	book, err := reader.CurrentTariff(r.Context(), scope)
	now := time.Now()
	if err != nil || book.Scope != scope || !validTariffVersion(book) ||
		now.Before(book.EffectiveAt) || !now.Before(book.EndsAt) {
		http.Error(w, "task tariff unavailable", http.StatusServiceUnavailable)
		return
	}
	out, err := json.Marshal(book)
	if err != nil || len(out) > 2<<20 {
		http.Error(w, "task tariff unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}
