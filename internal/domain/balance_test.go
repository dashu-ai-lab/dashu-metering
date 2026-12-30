package domain

import (
	"testing"
)

// 定点余额边界：等价写法、任意精度、超额夹零与非法输入各自独立断言。
func TestRemainingFixedDecimal(t *testing.T) {
	for _, tc := range []struct {
		name, limit, settled, reserved, want string
		bad                                  bool
	}{
		{"plain", "100", "30", "20", "50", false},
		{"scale equivalence", "100.00", "0", "0.00", "100", false},
		{"arbitrary precision", "0.484", "0.2024", "0", "0.2816", false},
		{"over quota kept", "100", "80.00", "50", "0", false},
		{"exactly exhausted", "10.00", "3.5", "6.5", "0", false},
		{"fractional remaining", "1", "0.1", "0.2", "0.7", false},
		{"negative input", "100", "-1", "0", "", true},
		{"exponent rejected", "1e3", "0", "0", "", true},
		{"empty input", "", "0", "0", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Remaining(tc.limit, tc.settled, tc.reserved)
			if tc.bad {
				if err == nil {
					t.Fatalf("Remaining(%s,%s,%s)=%s want error", tc.limit, tc.settled, tc.reserved, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("Remaining(%s,%s,%s)=%s err=%v want=%s",
					tc.limit, tc.settled, tc.reserved, got, err, tc.want)
			}
		})
	}
}

// DecimalString 只输出可精确表示的定点字符串，不把 100.00 写成 100.000 或科学计数。
func TestDecimalString(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
		bad               bool
	}{
		{"integer", "100", "100", false},
		{"trailing zeros", "100.00", "100", false},
		{"fraction", "0.2816", "0.2816", false},
		{"zero", "0.000", "0", false},
		{"negative", "-1", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, err := FixedDecimal(tc.input)
			if tc.bad {
				if err == nil {
					t.Fatalf("FixedDecimal(%s) must reject negative value", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, ok := DecimalString(value)
			if ok == tc.bad || (!tc.bad && got != tc.want) {
				t.Fatalf("DecimalString(%s)=%s ok=%v want=%s bad=%v", tc.input, got, ok, tc.want, tc.bad)
			}
		})
	}
}
