package application_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

const (
	reconcileNow  = "2026-12-29T00:00:00Z"
	reconcileNext = "2026-12-29T00:00:30Z"
)

// fakeEvidence 在事务外给出证据事实；事务内调用由 fakeMeter.probe 单独断言。
type fakeEvidence struct {
	usage string
	found bool
	err   error
	calls int
}

func (e *fakeEvidence) FinalUsage(context.Context, string) (string, bool, error) {
	e.calls++
	return e.usage, e.found, e.err
}

// fakeScanner 只按权威读取时点给出到点调用标识，不产生账务副作用。
type fakeScanner struct {
	ids   []string
	err   error
	calls int
}

func (s *fakeScanner) Due(context.Context, application.Scope, string) ([]string, error) {
	s.calls++
	return s.ids, s.err
}

func reconciliationFacts(digest string) application.ReconciliationFacts {
	return application.ReconciliationFacts{Invocation: "invocation-1", Digest: digest,
		NowUTC: reconcileNow, NextCheckUTC: reconcileNext}
}

func runReconcile(store *fakeMeter, key string, facts application.ReconciliationFacts,
	evidence *fakeEvidence, scanner *fakeScanner) (application.ReconciliationOutcome, error) {
	var reader application.EvidenceReader
	if evidence != nil {
		reader = evidence
	}
	var recovery application.RecoveryScanner
	if scanner != nil {
		recovery = scanner
	}
	return application.ReconcileInvocation(context.Background(), store, testScope,
		commandKey(key), facts, reader, recovery)
}

func dueScanner() *fakeScanner {
	return &fakeScanner{ids: []string{"invocation-1"}}
}

func seenView(state string) *application.ReservationView {
	return &application.ReservationView{InvocationID: "invocation-1",
		State: state, DispatchState: domain.DispatchAdmitted,
		BoundUnits: testBound, HeldUnits: testBound, NextCheckAtUTC: reconcileNow}
}

// 证据未完备只写持久退避时点，返回 200 RECONCILING 且保留全额占额。
func TestReconcileIncompleteEvidence(t *testing.T) {
	store := newFakeMeter(testLimit)
	store.view = seenView(domain.StateReserved)
	evidence, scanner := &fakeEvidence{}, dueScanner()
	out, err := runReconcile(store, testKey, reconciliationFacts(testDigest), evidence, scanner)
	if err != nil || out.StatusCode != specconst.StatusOK || store.postpones != 1 ||
		evidence.calls != 1 || scanner.calls != 1 {
		t.Fatalf("status=%d postpones=%d evidence=%d scanner=%d err=%v",
			out.StatusCode, store.postpones, evidence.calls, scanner.calls, err)
	}
	var record application.ReconciliationRecord
	if err = json.Unmarshal(out.Body, &record); err != nil {
		t.Fatal(err)
	}
	if record.State != domain.StateReconciling || record.NextCheckAt != reconcileNext ||
		record.EvidenceConflict || store.holds != 0 || store.admits != 0 {
		t.Fatalf("record=%+v holds=%d admits=%d", record, store.holds, store.admits)
	}
}

// 未到点、同键重放与已终态都不触发证据调用或写事务，不自动重派。
func TestReconcileBackoffAndReplay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   string
		ids     []string
		command bool
		want    string
	}{
		{"未到点退避", domain.StateReserved, nil, false, domain.StateReconciling},
		{"同键重放回原快照", domain.StateSettled, []string{"invocation-1"},
			true, domain.StateReconciling},
		{"已终态只读回查", domain.StateReleased, []string{"invocation-1"},
			false, domain.StateReleased},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeMeter(testLimit)
			store.view = seenView(tc.state)
			key := commandKey(testKey)
			if tc.command {
				store.commands[store.keyOf(key)] = application.Receipt{
					StatusCode: specconst.StatusOK, Digest: testDigest}
			}
			evidence := &fakeEvidence{}
			out, err := runReconcile(store, testKey, reconciliationFacts(testDigest),
				evidence, &fakeScanner{ids: tc.ids})
			if err != nil || out.StatusCode != specconst.StatusOK || evidence.calls != 0 ||
				store.postpones != 0 {
				t.Fatalf("status=%d evidence=%d postpones=%d err=%v",
					out.StatusCode, evidence.calls, store.postpones, err)
			}
			var record application.ReconciliationRecord
			if err = json.Unmarshal(out.Body, &record); err != nil {
				t.Fatal(err)
			}
			if record.State != tc.want || record.EvidenceConflict {
				t.Fatalf("record=%+v want=%s", record, tc.want)
			}
		})
	}
}

// 统一异常映射覆盖 503003／504001／502001／503002／409002／404001 与码状态等式。
func TestReconcileExceptionMapping(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		ids     []string
		command bool
		digest  string
		view    *application.ReservationView
		noPort  bool
		txErr   error
		want    int
	}{
		{"证据入口未装配", nil, []string{"invocation-1"}, false, testDigest,
			seenView(domain.StateReserved), true, nil, specconst.CodeDependency},
		{"上游超时", specconst.Fail(specconst.CodeUpstreamTime, "等待上游超时", nil),
			[]string{"invocation-1"}, false, testDigest,
			seenView(domain.StateReserved), false, nil, specconst.CodeUpstreamTime},
		{"坏响应", specconst.Fail(specconst.CodeBadUpstream, "上游响应不符合契约", nil),
			[]string{"invocation-1"}, false, testDigest,
			seenView(domain.StateReserved), false, nil, specconst.CodeBadUpstream},
		{"授权依赖", specconst.Fail(specconst.CodePolicy, "授权依赖不可用", nil),
			[]string{"invocation-1"}, false, testDigest,
			seenView(domain.StateReserved), false, nil, specconst.CodePolicy},
		{"未编码故障", errors.New("raw gateway failure"), []string{"invocation-1"}, false,
			testDigest, seenView(domain.StateReserved), false, nil, specconst.CodeDependency},
		{"同键异参", nil, []string{"invocation-1"}, true, testOtherDigest,
			seenView(domain.StateReserved), false, nil, specconst.CodeReplayClash},
		{"对象不可见", nil, []string{"invocation-1"}, false, testDigest,
			nil, false, nil, specconst.CodeNotFound},
		{"状态冲突", nil, []string{"invocation-1"}, false, testDigest,
			seenView(domain.StateReserved), false, application.ErrAdmissionConflict,
			specconst.CodeConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeMeter(testLimit)
			store.view = tc.view
			store.txErr = tc.txErr
			if tc.command {
				key := commandKey(testKey)
				store.commands[store.keyOf(key)] = application.Receipt{
					StatusCode: specconst.StatusOK, Digest: testDigest}
			}
			var evidence *fakeEvidence
			if !tc.noPort {
				evidence = &fakeEvidence{err: tc.err}
			}
			_, err := runReconcile(store, testKey, reconciliationFacts(tc.digest),
				evidence, &fakeScanner{ids: tc.ids})
			if err == nil {
				t.Fatal("expected a coded error")
			}
			code, message, ok := specconst.CodeOf(err)
			if !ok || code != tc.want || message == "" ||
				specconst.StatusOf(code) != code/specconst.CodeScale {
				t.Fatalf("code=%d message=%s ok=%v want=%d", code, message, ok, tc.want)
			}
			if store.postpones != 0 || store.holds != 0 {
				t.Fatalf("postpones=%d holds=%d", store.postpones, store.holds)
			}
		})
	}
}

// 临时错误不得缓存为永久结论；恢复后按原键继续查证并保留全额占额。
func TestReconcileTemporaryErrorNotCached(t *testing.T) {
	for _, code := range []int{specconst.CodeDatabase, specconst.CodePolicy,
		specconst.CodeDependency, specconst.CodeUpstreamTime, specconst.CodeBadUpstream} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			if !domain.IsTemporaryStatus(code) {
				t.Fatalf("code=%d not temporary", code)
			}
			store := newFakeMeter(testLimit)
			store.view = seenView(domain.StateReserved)
			store.txErr = errors.New("temporary dependency failure")
			_, err := runReconcile(store, testKey, reconciliationFacts(testDigest),
				&fakeEvidence{}, dueScanner())
			if err == nil || store.postpones != 0 || len(store.commands) != 0 {
				t.Fatalf("err=%v postpones=%d commands=%d", err,
					store.postpones, len(store.commands))
			}
			store.txErr = nil
			out, err := runReconcile(store, testKey, reconciliationFacts(testDigest),
				&fakeEvidence{}, dueScanner())
			if err != nil || out.StatusCode != specconst.StatusOK || store.postpones != 1 {
				t.Fatalf("status=%d postpones=%d err=%v", out.StatusCode, store.postpones, err)
			}
		})
	}
}
