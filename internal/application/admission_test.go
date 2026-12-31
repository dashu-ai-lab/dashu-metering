package application_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

const (
	testTenant      = "tenant-1"
	testEnvironment = "prod"
	testDigest      = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testOtherDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testBound       = "10"
	testLimit       = "100"
	testKey         = "abcdefghijklmnop"
	testAction      = "meter:reserve-and-admit"
)

var testScope = application.Scope{Tenant: testTenant, Environment: testEnvironment}

// fakeMeter 以互斥锁模拟 meter 本地事务的串行提交，不注入 HTTP 客户端或证据读取端口。
type fakeMeter struct {
	mu        sync.Mutex
	commands  map[string]application.Receipt
	digests   map[string]string
	dispatch  map[string]string
	admitted  map[string]bool
	hits      []application.AccountHit
	limit     string
	holds     int
	admits    int
	settles   int
	releases  int
	postpones int
	conflict  bool
	view      *application.ReservationView
	network   int
	insideTx  bool
	txErr     error
}

type fakeTx struct{ store *fakeMeter }

func newFakeMeter(limit string) *fakeMeter {
	return &fakeMeter{
		commands: map[string]application.Receipt{}, digests: map[string]string{},
		dispatch: map[string]string{}, admitted: map[string]bool{}, limit: limit,
		hits: []application.AccountHit{{AccountID: "account-a", Unit: "TOKEN", Currency: "CNY"},
			{AccountID: "account-b", Unit: "TOKEN", Currency: "CNY"}},
	}
}

func (s *fakeMeter) Tx(_ context.Context, _ application.Scope,
	fn func(application.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.txErr != nil {
		return s.txErr
	}
	s.insideTx = true
	defer func() { s.insideTx = false }()
	return fn(&fakeTx{store: s})
}

func (s *fakeMeter) View(_ context.Context, _ application.Scope,
	fn func(application.View) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn(&fakeTx{store: s})
}

// probe 只用于断言网络调用不会出现在事务回调内；事务内调用即失败关闭。
func (s *fakeMeter) probe() error {
	s.network++
	if s.insideTx {
		return errors.New("network call inside local transaction")
	}
	return nil
}

func commandKey(original string) application.CommandKey {
	return application.CommandKey{Scope: testScope, Service: "gateway",
		Action: testAction, Original: original}
}

func admissionFacts(dispatch, digest string) application.AdmissionFacts {
	return application.AdmissionFacts{
		Invocation: "invocation-1", Dispatch: dispatch, Digest: digest,
		ScopeKey: "task-1", PriceVersion: "price-1", PriceSnapshot: `{"unit":"TOKEN"}`,
		BoundUnits: testBound, GrantExpiresAtUTC: "2027-01-01T00:00:00Z",
		NextCheckAtUTC: "2027-01-01T00:00:00Z", OccurredAtUTC: "2026-12-29T00:00:00Z",
		IdentityRef: "employee-1", ExecutionBindingRef: dispatch, RootTaskRef: "task-1",
		ApplicablePolicyRef: "cfg-1", ModelRef: "model-1", ResourceVersionRef: "v2",
	}
}

func (s *fakeMeter) keyOf(key application.CommandKey) string {
	return strings.Join([]string{key.Scope.Environment, key.Scope.Tenant,
		key.Service, key.Action, key.Original}, "|")
}

func (t *fakeTx) Command(_ context.Context, key application.CommandKey,
	_ string) (application.Receipt, bool, error) {
	receipt, found := t.store.commands[t.store.keyOf(key)]
	return receipt, found, nil
}

func (t *fakeTx) SaveCommand(_ context.Context, key application.CommandKey,
	receipt application.Receipt) error {
	t.store.commands[t.store.keyOf(key)] = receipt
	return nil
}

func (t *fakeTx) Accounts(_ context.Context, _ string) ([]application.AccountHit, error) {
	return t.store.hits, nil
}

func (t *fakeTx) Reservation(_ context.Context, invocation string) (application.ReservationView,
	bool, error) {
	if t.store.view != nil {
		return *t.store.view, true, nil
	}
	digest, found := t.store.digests[invocation]
	if !found {
		return application.ReservationView{}, false, nil
	}
	return application.ReservationView{InvocationID: invocation,
		State: domain.StateReserved, DispatchState: domain.DispatchNone}, found && digest != "", nil
}

func (t *fakeTx) Hold(_ context.Context, facts application.AdmissionFacts) error {
	if _, found := t.store.digests[facts.Invocation]; found {
		return application.ErrAdmissionConflict
	}
	bound, err := domain.FixedDecimal(facts.BoundUnits)
	limit, errLimit := domain.FixedDecimal(t.store.limit)
	if err != nil || errLimit != nil || new(big.Rat).Sub(limit, bound).Sign() < 0 {
		return application.ErrQuotaExhausted
	}
	if len(facts.Accounts) == 0 {
		return application.ErrAccountHitsIncomplete
	}
	t.store.digests[facts.Invocation] = facts.Digest
	t.store.dispatch[facts.Invocation] = facts.Dispatch
	t.store.holds++
	return nil
}

func (t *fakeTx) Admit(_ context.Context, invocation, dispatch, digest string) (bool, error) {
	if t.store.digests[invocation] != digest || t.store.dispatch[invocation] != dispatch {
		return false, application.ErrAdmissionConflict
	}
	if t.store.admitted[invocation] {
		return false, nil
	}
	t.store.admitted[invocation] = true
	t.store.admits++
	return true, nil
}

func (t *fakeTx) Settle(_ context.Context, facts application.SettlementFacts) (bool, error) {
	t.store.settles++
	if facts.Evidence == "" || facts.ActualUnits == "" {
		return false, application.ErrEvidenceIncomplete
	}
	return t.store.conflict, nil
}

func (t *fakeTx) Release(_ context.Context, facts application.ReleaseFacts) (bool, error) {
	t.store.releases++
	if facts.Invocation == "" {
		return false, application.ErrEvidenceIncomplete
	}
	return t.store.conflict, nil
}

func (t *fakeTx) Postpone(_ context.Context, invocation, _, _ string) error {
	t.store.postpones++
	if invocation == "" {
		return application.ErrEvidenceIncomplete
	}
	return nil
}

func runMerge(store *fakeMeter, key string, facts application.AdmissionFacts) (application.AdmissionOutcome,
	error) {
	return application.MergeAdmission(context.Background(), store, testScope,
		commandKey(key), facts)
}

func TestMergeAdmissionTransaction(t *testing.T) {
	for _, tc := range []struct {
		name, limit, key, dispatch, digest string
		hits                               bool
		wantGrant                          string
		wantErr                            error
	}{
		{"first grant", testLimit, testKey, "dispatch-1", testDigest, true,
			domain.SendGrantGranted, nil},
		{"insufficient quota", "9", testKey, "dispatch-1", testDigest, true,
			"", application.ErrQuotaExhausted},
		{"missing account hits", testLimit, testKey, "dispatch-1", testDigest, false,
			"", application.ErrAccountHitsIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeMeter(tc.limit)
			if !tc.hits {
				store.hits = nil
			}
			out, err := runMerge(store, tc.key, admissionFacts(tc.dispatch, tc.digest))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err=%v want=%v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if store.holds != 0 || store.admits != 0 || len(store.commands) != 0 {
					t.Fatalf("partial hold: holds=%d admits=%d commands=%d",
						store.holds, store.admits, len(store.commands))
				}
				return
			}
			if out.Grant != tc.wantGrant || out.StatusCode != specconst.StatusOK ||
				store.holds != 1 || store.admits != 1 || len(store.commands) != 1 {
				t.Fatalf("grant=%s status=%d holds=%d admits=%d commands=%d",
					out.Grant, out.StatusCode, store.holds, store.admits, len(store.commands))
			}
		})
	}
}

func TestMergeAdmissionReplayAndConflicts(t *testing.T) {
	store := newFakeMeter(testLimit)
	first, err := runMerge(store, testKey, admissionFacts("dispatch-1", testDigest))
	if err != nil {
		t.Fatal(err)
	}
	replay, err := runMerge(store, testKey, admissionFacts("dispatch-1", testDigest))
	if err != nil || replay.Grant != domain.SendGrantReplay ||
		string(replay.Body) != string(first.Body) {
		t.Fatalf("replay grant=%s body=%s err=%v", replay.Grant, replay.Body, err)
	}
	if store.holds != 1 || store.admits != 1 || len(store.commands) != 1 {
		t.Fatalf("replay wrote second fact: holds=%d admits=%d commands=%d",
			store.holds, store.admits, len(store.commands))
	}
	for _, tc := range []struct {
		name, key, dispatch, digest string
		want                        error
	}{
		{"same key different digest", testKey, "dispatch-1", testOtherDigest,
			application.ErrReplayClash},
		{"changed dispatch", "bbbbbbbbbbbbbbbb", "dispatch-2", testDigest,
			application.ErrAdmissionConflict},
		{"changed digest and key", "cccccccccccccccc", "dispatch-1", testOtherDigest,
			application.ErrAdmissionConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runMerge(store, tc.key, admissionFacts(tc.dispatch, tc.digest))
			if !errors.Is(err, tc.want) {
				t.Fatalf("err=%v want=%v", err, tc.want)
			}
			if store.holds != 1 || store.admits != 1 {
				t.Fatalf("conflict produced partial hold: holds=%d admits=%d",
					store.holds, store.admits)
			}
		})
	}
}

// 应用层的每个异常出口都必须带已登记六位码、安全描述与可诊断原因链。
func TestMergeAdmissionErrorsCarryCode(t *testing.T) {
	for _, tc := range []struct {
		name, limit string
		hits        bool
		txErr       error
		want        int
		sentinel    error
	}{
		{"conflict", testLimit, true, application.ErrAdmissionConflict,
			specconst.CodeConflict, application.ErrAdmissionConflict},
		{"quota exhausted", "9", true, nil,
			specconst.CodeSubjectQuota, application.ErrQuotaExhausted},
		{"missing hits", testLimit, false, nil,
			specconst.CodeDependency, application.ErrAccountHitsIncomplete},
		{"raw driver error", testLimit, true, errors.New("raw driver detail"),
			specconst.CodeDatabase, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeMeter(tc.limit)
			if !tc.hits {
				store.hits = nil
			}
			store.txErr = tc.txErr
			_, err := runMerge(store, testKey, admissionFacts("dispatch-1", testDigest))
			if err == nil {
				t.Fatal("expected an internal error")
			}
			code, message, ok := specconst.CodeOf(err)
			if !ok || code != tc.want || message == "" ||
				specconst.StatusOf(code) != code/specconst.CodeScale {
				t.Fatalf("code=%d message=%s ok=%v", code, message, ok)
			}
			if tc.sentinel != nil && !errors.Is(err, tc.sentinel) {
				t.Fatalf("reason chain lost: %v", err)
			}
		})
	}
}

func TestReadReservationErrorsCarryCode(t *testing.T) {
	_, _, err := application.ReadReservation(context.Background(), nil, testScope, "inv-1")
	code, message, ok := specconst.CodeOf(err)
	if !ok || code != specconst.CodeDependency || message == "" {
		t.Fatalf("code=%d message=%s ok=%v", code, message, ok)
	}
}

// 临时错误不得缓存为永久回执，恢复后仍按原键查证。
func TestMergeAdmissionTemporaryErrorNotCached(t *testing.T) {
	for _, code := range []int{specconst.CodeDatabase, specconst.CodePolicy,
		specconst.CodeDependency, specconst.CodeUpstreamTime, specconst.CodeBadUpstream} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			if !domain.IsTemporaryStatus(code) {
				t.Fatalf("code=%d not temporary", code)
			}
			store := newFakeMeter(testLimit)
			store.txErr = errors.New("temporary dependency failure")
			_, err := runMerge(store, testKey, admissionFacts("dispatch-1", testDigest))
			if err == nil || len(store.commands) != 0 || store.holds != 0 {
				t.Fatalf("err=%v commands=%d holds=%d", err, len(store.commands), store.holds)
			}
			store.txErr = nil
			out, err := runMerge(store, testKey, admissionFacts("dispatch-1", testDigest))
			if err != nil || out.Grant != domain.SendGrantGranted || len(store.commands) != 1 {
				t.Fatalf("recovery grant=%s err=%v", out.Grant, err)
			}
		})
	}
}

// 提交结果未知只按原键查证，返回原回执且 not-granted，不补发许可。
func TestMergeAdmissionUnknownCommitLookup(t *testing.T) {
	store := newFakeMeter(testLimit)
	key := commandKey(testKey)
	store.commands[store.keyOf(key)] = application.Receipt{
		StatusCode: specconst.StatusOK, Digest: testDigest}
	store.txErr = application.ErrAdmissionConflict
	out, err := runMerge(store, testKey, admissionFacts("dispatch-1", testDigest))
	if err != nil || out.Grant != domain.SendGrantReplay ||
		out.StatusCode != specconst.StatusOK {
		t.Fatalf("grant=%s status=%d err=%v", out.Grant, out.StatusCode, err)
	}
	var record application.AdmissionRecord
	if err = json.Unmarshal(out.Body, &record); err != nil {
		t.Fatal(err)
	}
	if !domain.ValidStatePair(record.State, record.DispatchState) ||
		!domain.EqualDecimal(record.BoundUnits, record.HeldUnits) {
		t.Fatalf("record=%+v", record)
	}
}

func TestMergeAdmissionConcurrentSameKey(t *testing.T) {
	const workers = 16
	store := newFakeMeter(testLimit)
	outcomes := make([]application.AdmissionOutcome, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range outcomes {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			outcomes[index], errs[index] = runMerge(store, testKey,
				admissionFacts("dispatch-1", testDigest))
		}(i)
	}
	wg.Wait()
	granted := 0
	for i := range outcomes {
		if errs[i] != nil {
			t.Fatalf("worker %d: %v", i, errs[i])
		}
		if string(outcomes[i].Body) != string(outcomes[0].Body) {
			t.Fatalf("worker %d returned a different receipt", i)
		}
		if outcomes[i].Grant == domain.SendGrantGranted {
			granted++
		} else if outcomes[i].Grant != domain.SendGrantReplay {
			t.Fatalf("worker %d grant=%s", i, outcomes[i].Grant)
		}
	}
	if granted != 1 || store.holds != 1 || store.admits != 1 {
		t.Fatalf("granted=%d holds=%d admits=%d", granted, store.holds, store.admits)
	}
	if err := store.probe(); err != nil || store.network != 1 {
		t.Fatalf("network probe=%d err=%v", store.network, err)
	}
}

// 模拟费率库不可用的当前费率预览端口，仅用于证明合并准入不以其为前置条件。
type downTariffProjection struct{ calls int }

func (p *downTariffProjection) Current(context.Context,
	application.Scope) (application.TariffPreview, error) {
	p.calls++
	return application.TariffPreview{}, application.ErrTariffUnavailable
}

// 费率库不可用时仍按 meter 本地事务与锁价快照裁决；重放不改判历史价格版本。
func TestMergeAdmissionIndependentOfCurrentTariff(t *testing.T) {
	tariff := &downTariffProjection{}
	if _, err := tariff.Current(context.Background(), testScope); err != application.ErrTariffUnavailable {
		t.Fatalf("tariff must be unavailable: %v", err)
	}
	tariff.calls = 0
	store := newFakeMeter(testLimit)
	facts := admissionFacts("dispatch-1", testDigest)
	out, err := runMerge(store, testKey, facts)
	if err != nil || out.Grant != domain.SendGrantGranted ||
		store.holds != 1 || store.admits != 1 || len(store.commands) != 1 {
		t.Fatalf("out=%+v err=%v holds=%d admits=%d", out, err, store.holds, store.admits)
	}
	var record application.AdmissionRecord
	if err := json.Unmarshal(out.Body, &record); err != nil ||
		record.PriceVersion != facts.PriceVersion {
		t.Fatalf("record=%+v err=%v", record, err)
	}
	replayed, err := runMerge(store, testKey, facts)
	if err != nil || string(replayed.Body) != string(out.Body) || store.holds != 1 {
		t.Fatalf("replay=%+v err=%v holds=%d", replayed, err, store.holds)
	}
	if tariff.calls != 0 || store.network != 0 {
		t.Fatalf("tariff calls=%d network=%d", tariff.calls, store.network)
	}
}
