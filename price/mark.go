package price

import (
	"slices"

	"github.com/jinxue-jay/perp-engine/fixed"
)

// BasisWindow 是基差移动平均的窗口：最近 30 个采样。每分钟采一次，就是最近 30 分钟。
const BasisWindow = 30

// BasisTracker 维护基差的移动平均，标记价格的 P2 要用。零值就能用。
//
// 每分钟调用一次 Sample，记一个 基差 = (买一 + 卖一) ÷ 2 − 指数，只保留最近 30 个。
// 不足 30 个时用现有的平均；一个都没有时平均是 0，P2 就等于指数。
type BasisTracker struct {
	// 最近的采样，旧的在前。存的是 2×基差 = 买一 + 卖一 − 2×指数：
	// 中间价可能有半个 tick，乘 2 以后还是整数，每个采样都不用取整，只在求平均时取一次。
	twice []int64
}

// Sample 采一次基差。盘口缺一边（okBid 或 okAsk 为 false）时中间价没有意义，这次不采，返回 false。
// 参数顺序和引擎的 ImpactPrices 一样：先两个价格，再两个 ok。
func (b *BasisTracker) Sample(bestBid, bestAsk int64, okBid, okAsk bool, index int64) bool {
	if !okBid || !okAsk {
		return false
	}
	if len(b.twice) == BasisWindow {
		b.twice = slices.Delete(b.twice, 0, 1) // 满了，挤掉最旧的
	}
	b.twice = append(b.twice, bestBid+bestAsk-2*index)
	return true
}

// Average 返回基差的移动平均，单位 tick，四舍五入（正好一半时远离零，正负对称）。没有采样时返回 0。
func (b *BasisTracker) Average() int64 {
	if len(b.twice) == 0 {
		return 0
	}
	var sum int64
	for _, x := range b.twice {
		sum = add(sum, x)
	}
	// 平均基差 = Σ(2×基差) ÷ (2×采样数)
	return fixed.Div(sum, 2*int64(len(b.twice)), fixed.Round)
}

// Len 返回现在有几个采样，最多 BasisWindow 个。
func (b *BasisTracker) Len() int { return len(b.twice) }

// MarkInput 是计算标记价格要用的数。
type MarkInput struct {
	Now             int64 // 现在的时间，毫秒（UTC），用来算距离下次结算还有多久
	Index           int64 // 指数价格，tick，必须 > 0
	LastFundingRate int64 // 上一期（最近一次结算）的资金费率，1e-8；还没结算过就填 0
	BasisAverage    int64 // 基差的移动平均，tick，就是 BasisTracker.Average()
	LastPrice       int64 // 最新成交价，tick；还没有成交时填 0，用指数代替
}

// MarkResult 是标记价格和它的三个候选价格。
type MarkResult struct {
	Price      int64 // 标记价格：P1、P2、P3 的中位数
	P1, P2, P3 int64 // 三个候选价格，留着给模拟器打印、给测试检查
}

// Mark 计算标记价格：三个价格取中位数（设计.md 第 6 节，币安的做法）。
//
//   - P1 = 指数 × (1 + 上一期资金费率 × 距离下次结算的时间 ÷ 8 小时)，整个价格四舍五入到 tick。
//     距离下次结算的时间在 (0, 8 小时] 里：正好在结算时刻时按 8 小时算，见 NextFundingTime。
//   - P2 = 指数 + 基差的移动平均。
//   - P3 = 最新成交价，还没有成交时用指数。
//
// 为什么取中位数：P3 最灵敏，但一笔大单就能把它砸出去（插针）；P1、P2 跟着现货指数走，很难操纵，
// 但反映不了合约自己的供需。三个取中间，插针的那一个会被另外两个挡在外面。
func Mark(in MarkInput) MarkResult {
	mustPositive("指数价格", in.Index)

	// P1 = 指数 × (1 + 费率 × t ÷ 8h)。费率的单位是 1e-8，通分以后是一次 MulDiv：
	//   P1 = 指数 × (RateScale×8h + 费率×t) ÷ (RateScale×8h)
	t := NextFundingTime(in.Now) - in.Now
	den := fixed.Mul(fixed.RateScale, FundingInterval)
	p1 := fixed.MulDiv(in.Index, den+fixed.Mul(in.LastFundingRate, t), den, fixed.Round)

	p2 := in.Index + in.BasisAverage

	p3 := in.LastPrice
	if p3 <= 0 {
		p3 = in.Index
	}
	return MarkResult{Price: median3(p1, p2, p3), P1: p1, P2: p2, P3: p3}
}
