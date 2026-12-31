package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

type fakeIdentity struct {
	caller     application.Caller
	err        error
	delegation *string
}

func (f fakeIdentity) Verify(_ context.Context, _ string, delegation string) (application.Caller, error) {
	if f.delegation != nil {
		*f.delegation = delegation
	}
	return f.caller, f.err
}

type fakeAuthority struct {
	ok  bool
	err error
}

func (f fakeAuthority) Decide(context.Context, application.Caller, application.Scope, string) (bool, error) {
	return f.ok, f.err
}

func testAuthorizer(identity application.IdentityVerifier, authority application.AuthorityVerifier) *Authorizer {
	actions := make(map[string]bool)
	for _, op := range Operations {
		actions[op.Action] = true
	}
	return &Authorizer{Audiences: map[string]bool{specconst.AudienceRuntime: true,
		specconst.AudienceBearer: true, specconst.AudienceRead: true,
		specconst.AudienceQuota: true, specconst.AudienceTask: true},
		Actions: actions, Tenant: "tenant-1", Environment: "prod",
		TaskLeaf: []byte("leaf"), Identity: identity, Authority: authority}
}

func guardedRequest(t *testing.T, a *Authorizer, op Operation, mutate func(*http.Request)) int {
	t.Helper()
	called := false
	h := a.Guard(op, func(http.ResponseWriter, *http.Request) { called = true })
	r := httptest.NewRequest(op.Method, "/internal/v1/usage/invocations/inv-1", nil)
	r.Header.Set("Authorization", "Bearer signed")
	r.Header.Set(specconst.HeaderTaskDelegation, "delegated")
	r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{Raw: []byte("leaf")}}}}
	r.SetPathValue("invocation_id", "inv-1")
	if mutate != nil {
		mutate(r)
	}
	w := httptest.NewRecorder()
	Begin(w, r)
	h(w, r)
	if called && w.Code != specconst.StatusOK {
		t.Fatalf("handler called with status %d", w.Code)
	}
	if w.Code == specconst.StatusOK {
		return specconst.CodeSuccess
	}
	var body Envelope
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	return body.Code
}

func TestThreeStepAuthorization(t *testing.T) {
	op, _ := Lookup("settleInvocation")
	base := application.Caller{Service: "receipt-adapter", Audience: specconst.AudienceBearer,
		Action: op.Action, Mode: specconst.ModeHistorical, Subject: "svc",
		Tenant: "tenant-1", Environment: "prod"}
	for _, tc := range []struct {
		name      string
		identity  application.IdentityVerifier
		authority application.AuthorityVerifier
		mutate    func(*http.Request)
		want      int
	}{
		{"valid historical settle", fakeIdentity{caller: base}, fakeAuthority{ok: true}, nil, specconst.CodeSuccess},
		{"wrong action", fakeIdentity{caller: mutateCaller(base, "action", "meter:admit")},
			fakeAuthority{ok: true}, nil, specconst.CodeForbidden},
		{"wrong audience", fakeIdentity{caller: mutateCaller(base, "audience", specconst.AudienceRead)},
			fakeAuthority{ok: true}, nil, specconst.CodeForbidden},
		{"employee token requests admission", fakeIdentity{caller: mutateCaller(base, "mode", specconst.ModeLiveTask)},
			fakeAuthority{ok: true}, nil, specconst.CodeForbidden},
		{"wrong tenant", fakeIdentity{caller: mutateCaller(base, "tenant", "tenant-2")},
			fakeAuthority{ok: true}, nil, specconst.CodeForbidden},
		{"authority unavailable", fakeIdentity{caller: base},
			fakeAuthority{err: errors.New("down")}, nil, specconst.CodePolicy},
		{"authority denies", fakeIdentity{caller: base}, fakeAuthority{ok: false}, nil, specconst.CodeForbidden},
		{"self reported headers ignored", fakeIdentity{caller: base}, fakeAuthority{ok: true},
			func(r *http.Request) {
				r.Header.Set("allowed_callers", "anyone")
				r.Header.Set("audience_host", specconst.AudienceRuntime)
				r.Header.Set(specconst.HeaderTraceparent, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
			}, specconst.CodeSuccess},
		{"duplicate authorization", fakeIdentity{caller: base}, fakeAuthority{ok: true},
			func(r *http.Request) { r.Header.Add("Authorization", "Bearer second") }, specconst.CodeUnauthorized},
		{"default deny without identity", nil, fakeAuthority{ok: true}, nil, specconst.CodeForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testAuthorizer(tc.identity, tc.authority)
			if got := guardedRequest(t, a, op, tc.mutate); got != tc.want {
				t.Fatalf("authorization code=%d want=%d", got, tc.want)
			}
		})
	}
}

func mutateCaller(in application.Caller, field, value string) application.Caller {
	switch field {
	case "action":
		in.Action = value
	case "audience":
		in.Audience = value
	case "mode":
		in.Mode = value
	case "tenant":
		in.Tenant = value
	}
	return in
}

func TestDelegationIsPassedToVerifier(t *testing.T) {
	op, _ := Lookup("settleInvocation")
	caller := application.Caller{Service: "receipt-adapter", Audience: specconst.AudienceBearer,
		Action: op.Action, Mode: specconst.ModeHistorical, Tenant: "tenant-1", Environment: "prod"}
	seen := ""
	a := testAuthorizer(fakeIdentity{caller: caller, delegation: &seen}, fakeAuthority{ok: true})
	if got := guardedRequest(t, a, op, nil); got != specconst.CodeSuccess || seen != "delegated" {
		t.Fatalf("delegation code=%d value=%q", got, seen)
	}
	seen = ""
	denying := testAuthorizer(fakeIdentity{err: ErrCredentials, delegation: &seen}, fakeAuthority{ok: true})
	got := guardedRequest(t, denying, op, func(r *http.Request) {
		r.Header.Del(specconst.HeaderTaskDelegation)
	})
	if got != specconst.CodeUnauthorized || seen != "" {
		t.Fatalf("missing delegation code=%d value=%q", got, seen)
	}
}

func TestTaskPeerLeafPinning(t *testing.T) {
	op, _ := Lookup("getCurrentTaskTariff")
	caller := application.Caller{Service: "task-host", Audience: specconst.AudienceTask,
		Action: op.Action, Mode: specconst.ModeCurrentFact, Tenant: "tenant-1", Environment: "prod"}
	a := testAuthorizer(fakeIdentity{caller: caller}, fakeAuthority{ok: true})
	for _, tc := range []struct {
		name string
		leaf string
		want int
	}{
		{"matching leaf", "leaf", specconst.CodeSuccess},
		{"other leaf", "other", specconst.CodeForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := guardedRequest(t, a, op, func(r *http.Request) {
				r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{Raw: []byte(tc.leaf)}}}}
			})
			if got != tc.want {
				t.Fatalf("leaf pinning code=%d want=%d", got, tc.want)
			}
		})
	}
}
