package domain_test

import (
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

func TestValidStatePair(t *testing.T) {
	for _, tc := range []struct {
		name, state, dispatch string
		want                  bool
	}{
		{"reserved not admitted", domain.StateReserved, domain.DispatchNone, true},
		{"reserved admitted", domain.StateReserved, domain.DispatchAdmitted, true},
		{"reconciling admitted", domain.StateReconciling, domain.DispatchAdmitted, true},
		{"settled admitted", domain.StateSettled, domain.DispatchAdmitted, true},
		{"released fenced", domain.StateReleased, domain.DispatchFenced, true},
		{"reserved fenced", domain.StateReserved, domain.DispatchFenced, false},
		{"reconciling fenced", domain.StateReconciling, domain.DispatchFenced, false},
		{"settled not admitted", domain.StateSettled, domain.DispatchNone, false},
		{"released admitted", domain.StateReleased, domain.DispatchAdmitted, false},
		{"unknown state", "UNKNOWN", domain.DispatchAdmitted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := domain.ValidStatePair(tc.state, tc.dispatch); got != tc.want {
				t.Fatalf("pair=(%s,%s) valid=%v want=%v", tc.state, tc.dispatch, got, tc.want)
			}
		})
	}
}

func TestFixedDecimalEquality(t *testing.T) {
	for _, tc := range []struct {
		name, left, right string
		want              bool
	}{
		{"定点等价", "100", "100.00", true},
		{"定点不等价", "100", "99.99", false},
		{"零值不是未知", "0", "0.0", true},
		{"指数形式被拒", "1e2", "100", false},
		{"空串被拒", "", "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := domain.EqualDecimal(tc.left, tc.right); got != tc.want {
				t.Fatalf("equal=(%s,%s)=%v want=%v", tc.left, tc.right, got, tc.want)
			}
		})
	}
}

func TestIsTemporaryStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		want bool
	}{
		{"database", specconst.CodeDatabase, true},
		{"authority", specconst.CodePolicy, true},
		{"dependency", specconst.CodeDependency, true},
		{"upstream timeout", specconst.CodeUpstreamTime, true},
		{"bad upstream", specconst.CodeBadUpstream, true},
		{"conflict", specconst.CodeConflict, false},
		{"replay clash", specconst.CodeReplayClash, false},
		{"success", specconst.CodeSuccess, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := domain.IsTemporaryStatus(tc.code); got != tc.want {
				t.Fatalf("code=%d temporary=%v want=%v", tc.code, got, tc.want)
			}
		})
	}
}
