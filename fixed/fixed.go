// Package fixed 是定点数运算的小工具：a×b÷d 的中间结果用 128 位整数，不会溢出；舍入方向由调用方写明。
//
// 永续合约里到处是"名义价值 × 比率"这样的乘法。名义价值能到 10^15（单位 1e-6 USDT），
// 比率的单位是 1e-8，直接相乘会超出 int64。舍入方向也不能随便选：
// 手续费、保证金向上取整（交易所不少收），用户能拿到的钱向下取整；
// 资金费付款方向上取整、收款方向下取整，差额进保险基金，钱就不会凭空多出来。
package fixed

import (
	"fmt"
	"math"
	"math/bits"
)

// RateScale 是比率的单位：1 表示 1e-8。0.01% = 10_000，100% = RateScale。
const RateScale = 100_000_000

// Rounding 是舍入方向。
type Rounding int

const (
	Floor Rounding = iota // 向负无穷取整
	Ceil                  // 向正无穷取整
	Round                 // 四舍五入，正好一半时远离零
)

// MulDiv 计算 a×b÷d，按 r 取整。d 必须大于 0。
// 结果超出 int64 时 panic：这说明参数超出了设计范围，必须当成 bug 处理，不能悄悄截断。
func MulDiv(a, b, d int64, r Rounding) int64 {
	if d <= 0 {
		panic(fmt.Sprintf("fixed: 除数必须大于 0，实际是 %d", d))
	}
	neg := (a < 0) != (b < 0)
	hi, lo := bits.Mul64(abs(a), abs(b))
	ud := uint64(d)
	if hi >= ud {
		panic(fmt.Sprintf("fixed: %d×%d÷%d 超出 int64", a, b, d))
	}
	q, rem := bits.Div64(hi, lo, ud) // q 是结果的绝对值（截断），rem 是余数
	if rem != 0 {
		switch r {
		case Floor:
			if neg {
				q++
			}
		case Ceil:
			if !neg {
				q++
			}
		case Round:
			if rem >= ud-rem { // 2×rem ≥ d，换个写法避免溢出
				q++
			}
		default:
			panic(fmt.Sprintf("fixed: 未知的舍入方向 %d", r))
		}
	}
	return signed(q, neg, a, b, d)
}

// Div 计算 a÷d，按 r 取整。
func Div(a, d int64, r Rounding) int64 { return MulDiv(a, 1, d, r) }

// Mul 计算 a×b，溢出时 panic。
func Mul(a, b int64) int64 {
	neg := (a < 0) != (b < 0)
	hi, lo := bits.Mul64(abs(a), abs(b))
	if hi != 0 {
		panic(fmt.Sprintf("fixed: %d×%d 超出 int64", a, b))
	}
	return signed(lo, neg, a, b, 1)
}

// abs 返回 |x|。MinInt64 的绝对值超出 int64，所以用 uint64 表示。
func abs(x int64) uint64 {
	if x < 0 {
		return uint64(-(x + 1)) + 1
	}
	return uint64(x)
}

// signed 把绝对值 q 加上符号，超出 int64 时 panic。
func signed(q uint64, neg bool, a, b, d int64) int64 {
	if neg {
		if q > 1<<63 {
			panic(fmt.Sprintf("fixed: %d×%d÷%d 超出 int64", a, b, d))
		}
		if q == 1<<63 {
			return math.MinInt64
		}
		return -int64(q)
	}
	if q > math.MaxInt64 {
		panic(fmt.Sprintf("fixed: %d×%d÷%d 超出 int64", a, b, d))
	}
	return int64(q)
}
