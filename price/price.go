// Package price 计算永续合约要用的几个价格：指数价格、标记价格、溢价指数和资金费率（设计.md 第 6 节），
// 外加一个给模拟器用的模拟行情源。
//
// 这些价格都在引擎外面算好，再作为命令送进引擎：CmdMarkPrice 带指数价格和标记价格，CmdFunding 带资金费率。
// 这样重放命令时结果完全一样。这个包不依赖引擎：盘口、最新成交价、冲击价格由调用方从引擎查好，当数字传进来。
//
//   - 指数价格：Index。输入各个现货交易所的报价，过滤掉过期的、离谱的，再加权平均。
//   - 标记价格：Mark。P1、P2、P3 三个价格取中位数；P2 要的基差移动平均由 BasisTracker 维护。
//   - 溢价指数：PremiumIndex。输入冲击买价、冲击卖价，每分钟采样一次。
//   - 资金费率：FundingRate。一期（8 小时）里的溢价采样由 FundingTracker 累积；NextFundingTime 算下次结算时间。
//   - 模拟行情源：Feed。随机游走 + 噪声，可以按剧本暴涨暴跌、让某个来源停更或者报离谱的价格。
//
// 单位和设计.md 第 1 节一样：价格是交易对的 tick，比率是 1e-8（fixed.RateScale），时间是毫秒（UTC）。
// 全部整数运算，乘除用 fixed 包，舍入方向写在每个函数的注释里。价格和费率不是钱，没有"对谁有利"的方向，
// 一律四舍五入（正好一半时远离零，正负对称）；钱怎么舍入是引擎的事。
//
// 函数都是纯函数：不读时钟、没有全局状态，同样的输入一定得到同样的输出。
// 两个跟踪器和模拟行情源有状态，但也是确定的；它们都不是并发安全的，由调用方在一个 goroutine 里用。
//
// 怎么和引擎接起来，见 docs/价格与资金费率.md。
package price

import (
	"fmt"
	"math"
	"slices"
)

// median3 返回三个数的中位数。
func median3(a, b, c int64) int64 {
	s := []int64{a, b, c}
	slices.Sort(s)
	return s[1]
}

// clamp 把 x 限制在 [lo, hi] 里。
func clamp(x, lo, hi int64) int64 { return min(max(x, lo), hi) }

// abs 返回 |x|。这里的 x 都是价格差，不会是 math.MinInt64。
func abs(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

// add 返回 a+b，溢出时 panic。和 fixed 包一样：超出 int64 说明参数超出了设计范围，是 bug，不能悄悄回绕。
func add(a, b int64) int64 {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		panic(fmt.Sprintf("price: %d + %d 超出 int64", a, b))
	}
	return a + b
}

// mustPositive 检查价格 > 0。调用方传了 ≤ 0 的价格是 bug（比如还没有指数就去算标记价格），直接 panic。
func mustPositive(name string, v int64) {
	if v <= 0 {
		panic(fmt.Sprintf("price: %s必须大于 0，实际是 %d", name, v))
	}
}
