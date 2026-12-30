package domain

import (
	"math/big"
	"strings"
)

// 余额定点值来自 numeric(38,12)，小数位上限留足定点精度但不接受无限展开。
const maxDecimalScale = 38

// DecimalString 把定点有理数还原为不含多余零的十进制字符串；非有限十进制一律拒绝。
func DecimalString(r *big.Rat) (string, bool) {
	if r == nil || r.Sign() < 0 {
		return "", false
	}
	scale, ok := decimalScale(r.Denom())
	if !ok || scale > maxDecimalScale {
		return "", false
	}
	text := r.FloatString(scale)
	if strings.Contains(text, ".") {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	if text == "" {
		text = "0"
	}
	return text, true
}

// decimalScale 只接受 2/5 因子构成的分母，保证定点值可精确写成十进制。
func decimalScale(den *big.Int) (int, bool) {
	rest, mod := new(big.Int).Set(den), new(big.Int)
	counts := [2]int{}
	for index, factor := range []int64{2, 5} {
		for {
			mod.Mod(rest, big.NewInt(factor))
			if mod.Sign() != 0 {
				break
			}
			rest.Quo(rest, big.NewInt(factor))
			counts[index]++
		}
	}
	if rest.Cmp(big.NewInt(1)) != 0 {
		return 0, false
	}
	scale := counts[0]
	if counts[1] > scale {
		scale = counts[1]
	}
	return scale, true
}

// Remaining 按定点值计算 max(0, limit - settled - reserved)，不改写超额事实。
func Remaining(limit, settled, reserved string) (string, error) {
	parts := [3]*big.Rat{}
	for index, text := range []string{limit, settled, reserved} {
		value, err := FixedDecimal(text)
		if err != nil {
			return "", err
		}
		parts[index] = value
	}
	out := new(big.Rat).Sub(parts[0], new(big.Rat).Add(parts[1], parts[2]))
	if out.Sign() < 0 {
		out.SetInt64(0)
	}
	text, ok := DecimalString(out)
	if !ok {
		return "", ErrDecimal
	}
	return text, nil
}
