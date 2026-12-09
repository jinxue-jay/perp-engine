package fixed

import (
	"math"
	"math/big"
	"math/rand"
	"testing"
)

func TestMulDivRounding(t *testing.T) {
	cases := []struct {
		a, b, d            int64
		floor, ceil, round int64
	}{
		{7, 1, 2, 3, 4, 4},        // 3.5
		{-7, 1, 2, -4, -3, -4},    // -3.5：一半时远离零
		{5, 1, 3, 1, 2, 2},        // 1.67
		{-5, 1, 3, -2, -1, -2},    // -1.67
		{4, 1, 3, 1, 2, 1},        // 1.33
		{-4, 1, 3, -2, -1, -1},    // -1.33
		{6, 1, 3, 2, 2, 2},        // 正好整除
		{-6, 1, 3, -2, -2, -2},    // 正好整除
		{0, -5, 3, 0, 0, 0},       // 0 没有符号
		{3, -7, 2, -11, -10, -11}, // -10.5
	}
	for _, c := range cases {
		for _, r := range []struct {
			mode Rounding
			want int64
		}{{Floor, c.floor}, {Ceil, c.ceil}, {Round, c.round}} {
			if got := MulDiv(c.a, c.b, c.d, r.mode); got != r.want {
				t.Errorf("MulDiv(%d, %d, %d, %d) = %d，应该是 %d", c.a, c.b, c.d, r.mode, got, r.want)
			}
		}
	}
}

// 规格里的例子：名义价值 5,000 USDT（单位 1e-6）× 资金费率 0.01%（单位 1e-8）= 0.5 USDT。
func TestMulDivFundingExample(t *testing.T) {
	notional := int64(5_000_000_000)
	rate := int64(10_000)
	if got := MulDiv(notional, rate, RateScale, Ceil); got != 500_000 {
		t.Fatalf("应该付 0.5 USDT（500000），实际 %d", got)
	}
}

// 中间结果超过 int64，但最终结果在范围内：10^15 × 10^8 ÷ 10^8。
func TestMulDivLargeIntermediate(t *testing.T) {
	if got := MulDiv(1e15, 1e8, 1e8, Floor); got != 1e15 {
		t.Fatalf("got %d", got)
	}
	if got := MulDiv(math.MaxInt64, math.MaxInt64, math.MaxInt64, Floor); got != math.MaxInt64 {
		t.Fatalf("got %d", got)
	}
	if got := MulDiv(math.MinInt64, 1, 1, Floor); got != math.MinInt64 {
		t.Fatalf("got %d", got)
	}
}

func TestPanics(t *testing.T) {
	for name, f := range map[string]func(){
		"结果溢出":   func() { MulDiv(math.MaxInt64, 2, 1, Floor) },
		"负数结果溢出": func() { MulDiv(math.MinInt64, -1, 1, Floor) },
		"除数为 0":  func() { MulDiv(1, 1, 0, Floor) },
		"除数为负":   func() { MulDiv(1, 1, -1, Floor) },
		"乘法溢出":   func() { Mul(1<<32, 1<<32) },
		"未知舍入方向": func() { MulDiv(1, 1, 3, Rounding(9)) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s：应该 panic", name)
				}
			}()
			f()
		}()
	}
}

// 随机对拍：结果必须和 math/big 算出来的完全一样。
func TestMulDivMatchesBig(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	gen := func() int64 {
		switch rng.Intn(4) {
		case 0:
			return rng.Int63n(1000) - 500
		case 1:
			return rng.Int63n(1e9) - 5e8
		default:
			return rng.Int63() - math.MaxInt64/2
		}
	}
	for i := 0; i < 200_000; i++ {
		a, b, d := gen(), gen(), rng.Int63n(1e12)+1
		r := Rounding(rng.Intn(3))
		want, ok := bigMulDiv(a, b, d, r)
		got, panicked := tryMulDiv(a, b, d, r)
		if !ok {
			if !panicked {
				t.Fatalf("MulDiv(%d, %d, %d, %d) 应该溢出 panic，却返回了 %d", a, b, d, r, got)
			}
			continue
		}
		if panicked || got != want {
			t.Fatalf("MulDiv(%d, %d, %d, %d) = %d（panic=%v），应该是 %d", a, b, d, r, got, panicked, want)
		}
	}
}

func tryMulDiv(a, b, d int64, r Rounding) (v int64, panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	return MulDiv(a, b, d, r), false
}

// bigMulDiv 用 math/big 算 a×b÷d 的精确舍入结果；结果超出 int64 时 ok 为 false。
func bigMulDiv(a, b, d int64, r Rounding) (int64, bool) {
	num := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	den := big.NewInt(d)
	q, m := new(big.Int).DivMod(num, den, new(big.Int)) // 欧几里得除法：m ≥ 0，所以 q 是向下取整
	if m.Sign() != 0 {
		switch r {
		case Ceil:
			q.Add(q, big.NewInt(1))
		case Round:
			twice := new(big.Int).Mul(m, big.NewInt(2))
			if c := twice.Cmp(den); c > 0 || (c == 0 && num.Sign() > 0) {
				q.Add(q, big.NewInt(1)) // 超过一半，或者正数正好一半：向上
			}
		}
	}
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}
