package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

const testAdmissionAction = "meter:reserve-and-admit"

// errorMeter 只把应用用例错误透传，用于核对组合根的六位错误码映射。
type errorMeter struct{ err error }

func (m errorMeter) Tx(context.Context, application.Scope, func(application.Tx) error) error {
	return m.err
}

func (m errorMeter) View(context.Context, application.Scope, func(application.View) error) error {
	return nil
}

func admissionBody(t *testing.T, invocation string) []byte {
	t.Helper()
	digest := "sha256:" + strings.Repeat("a", specconst.DigestHexLength)
	req := transport.AdmissionRequest{
		DispatchID: "dispatch-1", RequestDigest: digest,
		Binding: transport.ExecutionBinding{TaskID: "task-1", AttemptID: "attempt-1",
			ClaimID: "claim-1", Epoch: 1},
		RuntimeConfigRef: transport.VersionRef{ID: "cfg-1", VersionID: "v1", Digest: digest},
		ModelRef:         transport.VersionRef{ID: "model-1", VersionID: "v2", Digest: digest},
		ProfileDigest:    digest, PriceVersion: "price-1", InputTokens: 10,
		MaxOutputTokens: 20, AcceptBefore: "2027-01-01T00:00:00Z",
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := canonicalAdmissionBody(body)
	if err != nil {
		t.Fatal(err)
	}
	req.RequestDigest = application.CanonicalDigest(testAdmissionAction, invocation, canonical)
	body, err = json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func admissionHeaders() http.Header {
	headers := http.Header{}
	headers.Set(specconst.HeaderIdempotency, "abcdefghijklmnop")
	return headers
}

func admissionCaller() application.Caller {
	return application.Caller{Service: "gateway", Subject: "employee-1",
		Action: testAdmissionAction, Tenant: "tenant-1", Environment: "prod"}
}

func TestAdmissionServiceErrorCodeMapping(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"dispatch or digest conflict", application.ErrAdmissionConflict, specconst.CodeConflict},
		{"same key different digest", application.ErrReplayClash, specconst.CodeReplayClash},
		{"quota exhausted", application.ErrQuotaExhausted, specconst.CodeSubjectQuota},
		{"incomplete account hits", application.ErrAccountHitsIncomplete, specconst.CodeDependency},
		{"coded internal error", specconst.Fail(specconst.CodeConflict, "状态冲突", nil),
			specconst.CodeConflict},
		{"unknown store error", context.Canceled, specconst.CodeDatabase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := admissionService(errorMeter{err: tc.err})(context.Background(),
				admissionCaller(), "inv-1", admissionBody(t, "inv-1"), admissionHeaders())
			if result.Code != tc.want || result.Status != 0 {
				t.Fatalf("code=%d status=%d want=%d", result.Code, result.Status, tc.want)
			}
		})
	}
}

func TestAdmissionServiceRejectsDigestMismatch(t *testing.T) {
	body := strings.Replace(string(admissionBody(t, "inv-1")), `"request_digest":"sha256:`,
		`"request_digest":"sha256:Z`, 1)
	result := admissionService(errorMeter{})(context.Background(), admissionCaller(), "inv-1",
		[]byte(body), admissionHeaders())
	if result.Code != specconst.CodeConflict {
		t.Fatalf("code=%d want=%d", result.Code, specconst.CodeConflict)
	}
}
