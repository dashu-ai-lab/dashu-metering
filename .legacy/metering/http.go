package metering

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const invocations = "/internal/v1/usage/invocations/"
const accounts = "/internal/v1/quota-accounts/"
const quotaRequests = "/internal/v1/quota-change-requests"

var requestID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

type action func(http.ResponseWriter, *http.Request, Principal) error

// Mount registers this module on the host's private HTTP listener only. It
// does not own a listener and must not be exposed as the desktop's public API.
func (s *Service) Mount(mux *http.ServeMux) {
	mux.HandleFunc("POST "+invocations+"{invocation_id}/reservations", s.endpoint(s.reserveHTTP))
	mux.HandleFunc("GET "+invocations+"{invocation_id}", s.endpoint(s.invocationHTTP))
	mux.HandleFunc("POST "+invocations+"{invocation_id}/settlements", s.endpoint(s.settleHTTP))
	mux.HandleFunc("POST "+invocations+"{invocation_id}/releases", s.endpoint(s.releaseHTTP))
	mux.HandleFunc("GET "+accounts+"{account_id}/balance", s.endpoint(s.balanceHTTP))
	mux.HandleFunc("POST "+quotaRequests, s.endpoint(s.changeHTTP))
}
func oneHeader(r *http.Request, k string) (string, bool) {
	v := r.Header.Values(k)
	if len(v) == 0 {
		return "", true
	}
	if len(v) != 1 {
		return "", false
	}
	return v[0], true
}
func (s *Service) endpoint(fn action) http.HandlerFunc {
	return s.authenticatedEndpoint(fn, false)
}

// 只有显式注册的报表路径允许查询串，并要求可信员工委托；原有路径保持原行为。
func (s *Service) authenticatedEndpoint(fn action, report bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, single := oneHeader(r, "X-Request-ID")
		if !single || !requestID.MatchString(id) {
			var err error
			id, err = newID()
			if err != nil {
				sendError(w, err)
				return
			}
		}
		w.Header().Set("X-Request-ID", id)
		raw, single := oneHeader(r, "Authorization")
		parts := strings.Fields(raw)
		if !single || len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			sendError(w, Unauthorized)
			return
		}
		d, single := oneHeader(r, "X-Task-Delegation")
		if !single || (d == "" && (report || len(r.Header.Values("X-Task-Delegation")) > 0)) {
			sendError(w, Unauthorized)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		audience := Audience
		if report {
			audience = ReportAudience
		}
		p, err := s.authenticateRequest(ctx, Credentials{parts[1], d, audience})
		if err != nil {
			sendError(w, classify(err, PolicyDown))
			return
		}
		if ids(p.Tenant, p.Environment, p.Client, p.Subject) != nil || (p.Project != "" && !validID(p.Project)) {
			sendError(w, Unauthorized)
			return
		}
		if !report && r.URL.RawQuery != "" {
			sendError(w, Invalid)
			return
		}
		if err = fn(w, r.WithContext(ctx), p); err != nil {
			sendError(w, err)
		}
	}
}
func send(w http.ResponseWriter, status int, code Fault, message string, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code    Fault  `json:"code"`
		Message string `json:"message"`
		Data    any    `json:"data"`
	}{code, message, data})
}
func sendError(w http.ResponseWriter, err error) {
	f := classify(err, Internal)
	if f == Unauthorized || f == Expired {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	send(w, int(f)/1000, f, messages[f], nil)
}
func idempotency(r *http.Request) (string, error) {
	k, one := oneHeader(r, "Idempotency-Key")
	if !one {
		return "", Invalid
	}
	if k == "" {
		return "", Missing
	}
	if !validID(k) || strings.ContainsAny(k, ", \t") {
		return "", Invalid
	}
	return k, nil
}

// Check JSON tokens before typed decoding so duplicate keys and explicit null
// are not silently collapsed into omitted fields or Go zero values.
func scanObject(d *json.Decoder, depth int) error {
	if depth > 8 {
		return InvalidFormat
	}
	seen := map[string]bool{}
	for d.More() {
		key, e := d.Token()
		k, ok := key.(string)
		if e != nil || !ok || seen[k] || k != strings.ToLower(k) {
			return InvalidFormat
		}
		seen[k] = true
		v, e := d.Token()
		if e != nil || v == nil {
			return InvalidFormat
		}
		switch v {
		case json.Delim('{'):
			if e = scanObject(d, depth+1); e != nil {
				return e
			}
		case json.Delim('['):
			return InvalidFormat
		}
	}
	t, e := d.Token()
	if e != nil || t != json.Delim('}') {
		return InvalidFormat
	}
	return nil
}
func decode(w http.ResponseWriter, r *http.Request, dst any, required ...string) error {
	raw, ok := oneHeader(r, "Content-Type")
	mt, _, err := mime.ParseMediaType(raw)
	if !ok || err != nil || mt != "application/json" {
		return InvalidFormat
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	if err != nil || !utf8.Valid(b) {
		return InvalidFormat
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	t, err := d.Token()
	if err != nil || t != json.Delim('{') || scanObject(d, 0) != nil {
		return InvalidFormat
	}
	if _, err = d.Token(); err != io.EOF {
		return InvalidFormat
	}
	d = json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err = d.Decode(dst); err != nil {
		return InvalidFormat
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(b, &fields) != nil {
		return InvalidFormat
	}
	for _, p := range required {
		first, second, nested := strings.Cut(p, ".")
		v := fields[first]
		if v == nil {
			return Missing
		}
		if nested {
			var child map[string]json.RawMessage
			if json.Unmarshal(v, &child) != nil {
				return InvalidFormat
			}
			if child[second] == nil {
				return Missing
			}
		}
	}
	return nil
}

func (s *Service) reserveHTTP(w http.ResponseWriter, r *http.Request, p Principal) error {
	key, e := idempotency(r)
	if e != nil {
		return e
	}
	var in Reserve
	if e = decode(w, r, &in, "task_id", "resource_id", "bound.units", "bound.unit", "bound.price_version"); e != nil {
		return e
	}
	out, e := s.reserve(r.Context(), p, r.PathValue("invocation_id"), key, in)
	if e != nil {
		return e
	}
	w.Header().Set("Location", invocations+url.PathEscape(out.InvocationID))
	send(w, http.StatusCreated, 0, "success", out)
	return nil
}
func (s *Service) invocationHTTP(w http.ResponseWriter, r *http.Request, p Principal) error {
	out, e := s.invocation(r.Context(), p, r.PathValue("invocation_id"))
	if e != nil {
		return e
	}
	send(w, 200, 0, "success", out)
	return nil
}
func (s *Service) settleHTTP(w http.ResponseWriter, r *http.Request, p Principal) error {
	key, e := idempotency(r)
	if e != nil {
		return e
	}
	var in Settlement
	if e = decode(w, r, &in, "receipt_ref", "actual_units", "unit", "occurred_at"); e != nil {
		return e
	}
	out, e := s.settle(r.Context(), p, r.PathValue("invocation_id"), key, in)
	if e != nil {
		return e
	}
	send(w, 200, 0, "success", out)
	return nil
}
func (s *Service) releaseHTTP(w http.ResponseWriter, r *http.Request, p Principal) error {
	key, e := idempotency(r)
	if e != nil {
		return e
	}
	var in struct {
		EvidenceRef string `json:"evidence_ref"`
	}
	if e = decode(w, r, &in, "evidence_ref"); e != nil {
		return e
	}
	out, e := s.release(r.Context(), p, r.PathValue("invocation_id"), key, in.EvidenceRef)
	if e != nil {
		return e
	}
	send(w, 200, 0, "success", out)
	return nil
}
func (s *Service) balanceHTTP(w http.ResponseWriter, r *http.Request, p Principal) error {
	out, e := s.balance(r.Context(), p, r.PathValue("account_id"))
	if e != nil {
		return e
	}
	send(w, 200, 0, "success", out)
	return nil
}
func (s *Service) changeHTTP(w http.ResponseWriter, r *http.Request, p Principal) error {
	key, e := idempotency(r)
	if e != nil {
		return e
	}
	var in QuotaChange
	if e = decode(w, r, &in, "account_id", "approval_id", "input_digest", "expected_policy_revision", "new_limit"); e != nil {
		return e
	}
	out, e := s.change(r.Context(), p, key, in)
	if e != nil {
		return e
	}
	send(w, 200, 0, "success", out)
	return nil
}
