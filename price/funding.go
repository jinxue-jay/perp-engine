package price

import "github.com/jinxue-jay/perp-engine/fixed"

// 资金费率的参数，来自设计.md 第 6 节。比率的单位都是 1e-8。
const (
	FundingInterval int64 = 8 * 60 * 60 * 1000 // 每 8 小时结算一次（毫秒）：每天 00:00、08:00、16:00 UTC
	InterestRate    int64 = 10_000             // 利率 0.01%（每 8 小时）
	PremiumClamp    int64 = 50_000             // "利率 − 平均溢价"最多算 ±0.05%
)

// PremiumIndex 计算一次溢价指数，单位 1e-8。每分钟采样一次，交给 FundingTracker.Add。
//
//	溢价 = (max(0, 冲击买价 − 指数) − max(0, 指数 − 冲击卖价)) ÷ 指数
//
// 冲击买价是"按冲击名义价值往买盘里卖"的平均成交价，冲击卖价是往卖盘里买的，都由引擎的 ImpactPrices 算，
// 参数顺序也和它一样。某一边深度不够（ok 为 false）时那一项算 0，传进来的价格不看。
// 结果四舍五入（正好一半时远离零，正负对称）。
//
// 有人愿意用高于指数的价格买进一大笔（冲击买价 > 指数），说明合约比现货贵，溢价为正；
// 有人愿意用低于指数的价格卖出一大笔，说明合约比现货便宜，溢价为负；指数夹在两者中间时是 0。
func PremiumIndex(impactBid, impactAsk int64, okBid, okAsk bool, index int64) int64 {
	mustPositive("指数价格", index)
	var above, below int64 // 合约比现货贵出来的、便宜的部分，单位 tick
	if okBid {
		above = max(0, impactBid-index)
	}
	if okAsk {
		below = max(0, index-impactAsk)
	}
	return fixed.MulDiv(above-below, fixed.RateScale, index, fixed.Round)
}

// AveragePremium 把一期里的溢价采样按 1, 2, …, n 加权平均：第 i 个采样（从 1 数，越晚越大）的权重是 i，
// 越近的采样越重要。四舍五入（正好一半时远离零）。没有采样时返回 0。
func AveragePremium(samples []int64) int64 {
	var sum, weights int64
	for i, p := range samples {
		w := int64(i + 1)
		sum = add(sum, fixed.Mul(p, w))
		weights = add(weights, w)
	}
	if weights == 0 {
		return 0
	}
	return fixed.Div(sum, weights, fixed.Round)
}

// FundingRate 由平均溢价算资金费率，单位 1e-8：
//
//	资金费率 = 平均溢价 + clamp(利率 − 平均溢价, −0.05%, +0.05%)，再限制在 ±cap 之内
//
// 平均溢价在 [−0.04%, +0.06%] 里时 clamp 不起作用，资金费率正好是利率 0.01%：合约和现货差不多时，
// 多头每 8 小时付 0.01% 给空头。超出这个范围时，资金费率 = 平均溢价 ∓ 0.05%，跟着溢价走。
//
// cap 是这个交易对的资金费率上限（> 0），由引擎的 SymbolConfig.FundingRateCap 按第 1 档算（BTC 0.30%），
// price 包不依赖引擎，所以由调用方传进来。
func FundingRate(avgPremium, cap int64) int64 {
	mustPositive("资金费率上限", cap)
	rate := avgPremium + clamp(InterestRate-avgPremium, -PremiumClamp, PremiumClamp)
	return clamp(rate, -cap, cap)
}

// Funding 是一期资金费率的计算结果。
type Funding struct {
	Rate       int64 // 资金费率，1e-8
	AvgPremium int64 // 加权平均溢价，1e-8
	Samples    int   // 这一期有几个溢价采样
}

// FundingTracker 累积一期（8 小时）里的溢价采样，结算时算出资金费率。用之前要设好 Cap（资金费率上限）。
//
// 每分钟 Add 一个 PremiumIndex 的结果；到了结算时间调用 Settle，算出这一期的资金费率并清空，开始下一期。
// 一期只有几百个采样（8 小时 × 60 = 480），全部存下来，结算时照着公式算，最好懂。
// （也可以只存 Σ i×溢价 和 n，每来一个采样就知道它的权重是 n+1，O(1) 内存。）
type FundingTracker struct {
	Cap     int64   // 资金费率上限（> 0），按交易对设：tracker := price.FundingTracker{Cap: cfg.FundingRateCap()}
	samples []int64 // 这一期的溢价采样，旧的在前
}

// Add 加一个溢价采样（PremiumIndex 的结果）。
func (f *FundingTracker) Add(premium int64) { f.samples = append(f.samples, premium) }

// Len 返回这一期现在有几个采样。
func (f *FundingTracker) Len() int { return len(f.samples) }

// Estimate 按现有的采样算资金费率，不清空：就是交易所页面上显示的"预测资金费率"。
// 没有采样时按平均溢价 0 算，资金费率就是利率 0.01%。
func (f *FundingTracker) Estimate() Funding {
	avg := AveragePremium(f.samples)
	return Funding{Rate: FundingRate(avg, f.Cap), AvgPremium: avg, Samples: len(f.samples)}
}

// Settle 结算这一期：算出资金费率（和 Estimate 一样），然后清空采样，开始下一期。
func (f *FundingTracker) Settle() Funding {
	r := f.Estimate()
	f.samples = f.samples[:0]
	return r
}

// NextFundingTime 返回 now 之后的下一次结算时间（毫秒）。每天 00:00、08:00、16:00 UTC 结算，
// 也就是从 Unix 纪元（1970-01-01 00:00 UTC）算起 8 小时的整数倍。
//
// 严格在 now 之后：now 正好是结算时刻时，这一次算"现在"（调用方应该正在结算它），返回 8 小时以后那一次。
// 所以距离下次结算的时间 NextFundingTime(now) − now 总在 (0, 8 小时] 里。
func NextFundingTime(now int64) int64 {
	periods := fixed.Div(now, FundingInterval, fixed.Floor) // 向下取整，now 是负数也对
	return fixed.Mul(periods+1, FundingInterval)
}
