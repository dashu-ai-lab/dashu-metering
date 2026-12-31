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

const testEvidence = "receipt-final-1"

// 结算事实按原锁价版本与单位给出；摘要形状由 validFinalization 复核。
func settlementFacts(digest, evidence string) application.SettlementFacts {
	return application.SettlementFacts{Invocation: "invocation-1", Digest: digest,
		Evidence: evidence, ActualUnits: "12", Unit: "TOKEN",
		PriceVersion: "price-1", OccurredAtUTC: "2026-12-29T00:00:00Z"}
}

func releaseFacts(digest, evidence string) application.ReleaseFacts {
	return application.ReleaseFacts{Invocation: "invocation-1", Digest: digest,
		Evidence: evidence, OccurredAtUTC: "2026-12-29T00:00:00Z"}
}

func runSettle(store *fakeMeter, key string,
	facts application.SettlementFacts) (application.FinalizationOutcome, error) {
	return application.SettleInvocation(context.Background(), store, testScope,
		commandKey(key), facts)
}

func runRelease(store *fakeMeter, key string,
	facts application.ReleaseFacts) (application.FinalizationOutcome, error) {
	return application.ReleaseInvocation(context.Background(), store, testScope,
		commandKey(key), facts)
}

// 首次结算、同键重放与同键异参必须共用原键域与稳定回执，不新增第二笔分录。
func TestSettlementReplayAndDigestClash(t *testing.T) {
	store := newFakeMeter(testLimit)
	first, err := runSettle(store, testKey, settlementFacts(testDigest, testEvidence))
	if err != nil || first.StatusCode != specconst.StatusOK || store.settles != 1 {
		t.Fatalf("first status=%d settles=%d err=%v", first.StatusCode, store.settles, err)
	}
	replay, err := runSettle(store, testKey, settlementFacts(testDigest, testEvidence))
	if err != nil || string(replay.Body) != string(first.Body) || store.settles != 1 ||
		len(store.commands) != 1 {
		t.Fatalf("replay body=%s settles=%d commands=%d err=%v",
			replay.Body, store.settles, len(store.commands), err)
	}
	_, err = runSettle(store, testKey, settlementFacts(testOtherDigest, testEvidence))
	if !errors.Is(err, application.ErrReplayClash) || store.settles != 1 {
		t.Fatalf("clash err=%v settles=%d", err, store.settles)
	}
}

// 证据未完备、冲突升级与临时依赖故障都不得缓存为永久回执或产生终态。
func TestFinalizationFailureKeepsFullHold(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settle   bool
		evidence string
		digest   string
		conflict bool
		txErr    error
		want     error
	}{
		{"缺最终证据", true, "", testDigest, false, nil, application.ErrEvidenceIncomplete},
		{"冲突证据升级", true, testEvidence, testDigest, true, nil, application.ErrAdmissionConflict},
		{"释放冲突升级", false, "", testOtherDigest, true, nil, application.ErrAdmissionConflict},
		{"临时依赖故障", true, testEvidence, testDigest, false,
			errors.New("temporary"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeMeter(testLimit)
			store.conflict = tc.conflict
			store.txErr = tc.txErr
			var err error
			if tc.settle {
				_, err = runSettle(store, testKey,
					settlementFacts(tc.digest, tc.evidence))
			} else {
				_, err = runRelease(store, testKey, releaseFacts(tc.digest, tc.evidence))
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err=%v want=%v", err, tc.want)
			}
			if tc.txErr != nil && err == nil {
				t.Fatal("expected an internal error")
			}
			if len(store.commands) != 0 || store.holds != 0 {
				t.Fatalf("cached permanent result: commands=%d holds=%d",
					len(store.commands), store.holds)
			}
			code, message, ok := specconst.CodeOf(err)
			if !ok || message == "" || specconst.StatusOf(code) != code/specconst.CodeScale {
				t.Fatalf("code=%d message=%s ok=%v", code, message, ok)
			}
		})
	}
}

// 临时错误恢复后仍按原键查证，返回原回执且不补发许可。
func TestFinalizationTemporaryErrorNotCached(t *testing.T) {
	for _, code := range []int{specconst.CodeDatabase, specconst.CodePolicy,
		specconst.CodeDependency, specconst.CodeUpstreamTime, specconst.CodeBadUpstream} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			store := newFakeMeter(testLimit)
			store.txErr = errors.New("temporary dependency failure")
			_, err := runSettle(store, testKey, settlementFacts(testDigest, testEvidence))
			if err == nil || len(store.commands) != 0 {
				t.Fatalf("err=%v commands=%d", err, len(store.commands))
			}
			store.txErr = nil
			out, err := runSettle(store, testKey, settlementFacts(testDigest, testEvidence))
			if err != nil || out.StatusCode != specconst.StatusOK || len(store.commands) != 1 {
				t.Fatalf("recovery status=%d commands=%d err=%v",
					out.StatusCode, len(store.commands), err)
			}
			if !domain.IsTemporaryStatus(code) {
				t.Fatalf("code=%d not temporary", code)
			}
		})
	}
}

// 未准入本域围栏释放的回执必须给出 RELEASED + FENCED 与本域围栏引用。
func TestReleaseLocalFenceReceipt(t *testing.T) {
	store := newFakeMeter(testLimit)
	out, err := runRelease(store, testKey, releaseFacts(testDigest, ""))
	if err != nil || store.releases != 1 {
		t.Fatalf("releases=%d err=%v", store.releases, err)
	}
	var record application.FinalizationRecord
	if err = json.Unmarshal(out.Body, &record); err != nil {
		t.Fatal(err)
	}
	if !domain.ValidStatePair(record.State, record.DispatchState) ||
		record.State != domain.StateReleased || record.DispatchState != domain.DispatchFenced ||
		record.ReceiptRef != application.LocalFenceRef(record.InvocationID) ||
		record.EvidenceConflict {
		t.Fatalf("record=%+v", record)
	}
}

func TestFinalizationRejectsBadKeyDomain(t *testing.T) {
	_, err := application.SettleInvocation(context.Background(), nil, testScope,
		commandKey(testKey), settlementFacts(testDigest, testEvidence))
	code, message, ok := specconst.CodeOf(err)
	if !ok || code != specconst.CodeDependency || message == "" {
		t.Fatalf("code=%d message=%s ok=%v", code, message, ok)
	}
}
