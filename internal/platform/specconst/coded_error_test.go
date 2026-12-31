package specconst_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

func TestCodedErrorCarriesCodeAndMessage(t *testing.T) {
	cause := errors.New("upstream raw detail")
	for _, tc := range []struct {
		name, message string
		code          int
	}{
		{"conflict", "状态冲突", specconst.CodeConflict},
		{"database", "内部依赖不可用", specconst.CodeDatabase},
		{"quota", "额度不足", specconst.CodeSubjectQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := specconst.Fail(tc.code, tc.message, cause)
			code, message, ok := specconst.CodeOf(err)
			if !ok || code != tc.code || message != tc.message {
				t.Fatalf("code=%d message=%s ok=%v", code, message, ok)
			}
			if specconst.StatusOf(code) != code/specconst.CodeScale {
				t.Fatalf("status=%d code=%d", specconst.StatusOf(code), code)
			}
			if !errors.Is(err, cause) || strings.Contains(err.Error(), cause.Error()) {
				t.Fatalf("error=%q", err.Error())
			}
		})
	}
}

func TestCodeOfUncodedErrorConverges(t *testing.T) {
	code, message, ok := specconst.CodeOf(errors.New("raw driver detail"))
	if ok || code != specconst.CodeDatabase || message == "" {
		t.Fatalf("code=%d message=%s ok=%v", code, message, ok)
	}
}
