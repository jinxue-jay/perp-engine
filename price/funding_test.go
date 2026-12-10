package price_test

import (
	"testing"

	"github.com/jinxue-jay/perp-engine/price"
)

// ---------- 溢价指数（设计.md 第 6 节）----------
//
// 溢价 = (max(0, 冲击买价 − 指数) − max(0, 指数 − 冲击卖价)) ÷ 指数；某一边深度不够，那一项算 0。

// 规格里的例子：指数 50,000、冲击买价 50,020、冲击卖价 50,040 → 溢价 = 20 ÷ 50,000 = 0.04%。
func TestPremiumIndex_SpecExample(t *testing.T) {
	got := price.PremiumIndex(btc("50,020"), btc("50,040"), true, true, btc("50,000"))
	if got != pct("0.04") {
		t.Errorf("溢价 = %s，应该是 0.04%%", fmtPct(got))
	}
}

func TestPremiumIndex(t *testing.T) {
	cases := []struct {
		name                 string
		impactBid, impactAsk string
		okBid, okAsk         bool
		index                string
		want                 string
	}{
		{"合约比现货贵：冲击买价高于指数", "50,020", "50,040", true, true, "50,000", "0.04"},
		{"合约比现货便宜：冲击卖价低于指数", "49,960", "49,980", true, true, "50,000", "-0.04"},
		{"指数夹在冲击买价和冲击卖价中间：没有溢价", "49,990", "50,010", true, true, "50,000", "0"},
		{"买盘深度不够：只算卖这一项", "0", "49,980", false, true, "50,000", "-0.04"},
		{"卖盘深度不够：只算买这一项", "50,020", "0", true, false, "50,000", "0.04"},
		{"两边深度都不够：0", "0", "0", false, false, "50,000", "0"},
		{"深度不够的那一边，传进来的价格再离谱也不看", "99,999", "50,040", false, true, "50,000", "0"},
		{"四舍五入：1 个 tick ÷ 30,000.0 = 0.000333…%", "30,000.1", "30,000.2", true, true, "30,000", "0.000333"},
		{"四舍五入：2 个 tick ÷ 30,000.0 = 0.000666…%", "30,000.2", "30,000.3", true, true, "30,000", "0.000667"},
		{"负数一样四舍五入，和正数对称", "29,999.7", "29,999.8", true, true, "30,000", "-0.000667"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := price.PremiumIndex(btc(c.impactBid), btc(c.impactAsk), c.okBid, c.okAsk, btc(c.index))
			if got != pct(c.want) {
				t.Errorf("溢价 = %s，应该是 %s%%", fmtPct(got), c.want)
			}
		})
	}
}

func TestPremiumIndex_PanicsWithoutIndex(t *testing.T) {
	mustPanic(t, "指数是 0", func() { price.PremiumIndex(1, 1, true, true, 0) })
}

// ---------- 资金费率（设计.md 第 6 节）----------
//
// 资金费率 = 平均溢价 + clamp(0.01% − 平均溢价, −0.05%, +0.05%)，再限制在 ±资金费率上限之内。
// 上限按交易对算（BTC 0.30%），测试里用 btcCap。

// 规格里的三个例子：平均溢价 0.03% → 0.01%；0.10% → 0.05%；−0.02% → 0.01%。
func TestFundingRate_SpecExamples(t *testing.T) {
	for _, c := range []struct{ avg, want string }{
		{"0.03", "0.01"},
		{"0.10", "0.05"},
		{"-0.02", "0.01"},
	} {
		if got := price.FundingRate(pct(c.avg), btcCap); got != pct(c.want) {
			t.Errorf("平均溢价 %s%%：资金费率 = %s，应该是 %s%%", c.avg, fmtPct(got), c.want)
		}
	}
}

// 平均溢价在 [−0.04%, +0.06%] 里时，利率差没超过 ±0.05%，资金费率正好是利率 0.01%；
// 超出以后跟着溢价走（平均溢价 ∓ 0.05%）；最后不超过 BTC 的上限 ±0.30%。
func TestFundingRate_ClampAndCap(t *testing.T) {
	cases := []struct{ name, avg, want string }{
		{"没有溢价：就是利率", "0", "0.01"},
		{"利率差正好 +0.05%", "-0.04", "0.01"},
		{"利率差 +0.06%，只算 +0.05%", "-0.05", "0"},
		{"合约比现货便宜：空头付钱给多头", "-0.10", "-0.05"},
		{"利率差正好 −0.05%", "0.06", "0.01"},
		{"利率差 −0.06%，只算 −0.05%", "0.07", "0.02"},
		{"正好碰到上限", "0.35", "0.30"},
		{"超过上限", "0.36", "0.30"},
		{"远远超过上限", "5", "0.30"},
		{"正好碰到下限", "-0.35", "-0.30"},
		{"低于下限", "-0.36", "-0.30"},
		{"远远低于下限", "-5", "-0.30"},
	}
	for _, c := range cases {
		if got := price.FundingRate(pct(c.avg), btcCap); got != pct(c.want) {
			t.Errorf("%s：平均溢价 %s%% → 资金费率 %s，应该是 %s%%", c.name, c.avg, fmtPct(got), c.want)
		}
	}
}

// 平均溢价按 1, 2, …, n 加权：第 i 个采样的权重是 i，越近越重要。
// 同样一个 0.06% 的采样，放在最后是 3×0.06% ÷ 6 = 0.03%，放在最前面只有 1×0.06% ÷ 6 = 0.01%。
func TestAveragePremium_RecentWeighsMore(t *testing.T) {
	if got := price.AveragePremium([]int64{0, 0, pct("0.06")}); got != pct("0.03") {
		t.Errorf("最近的采样是 0.06%%：平均溢价 = %s，应该是 0.03%%", fmtPct(got))
	}
	if got := price.AveragePremium([]int64{pct("0.06"), 0, 0}); got != pct("0.01") {
		t.Errorf("最早的采样是 0.06%%：平均溢价 = %s，应该是 0.01%%", fmtPct(got))
	}
}

// 四舍五入，一半时远离零。没有采样时是 0。
func TestAveragePremium_Rounding(t *testing.T) {
	cases := []struct {
		samples []int64
		want    int64
	}{
		{nil, 0},
		{[]int64{7}, 7},
		{[]int64{1, 0}, 0},       // 1/3
		{[]int64{0, 1}, 1},       // 2/3
		{[]int64{-1, 0}, 0},      // −1/3
		{[]int64{0, -1}, -1},     // −2/3
		{[]int64{1, 1, 0}, 1},    // 3/6 = 0.5：向上
		{[]int64{-1, -1, 0}, -1}, // −0.5：远离零
	}
	for _, c := range cases {
		if got := price.AveragePremium(c.samples); got != c.want {
			t.Errorf("AveragePremium(%v) = %d，应该是 %d", c.samples, got, c.want)
		}
	}
}

// 一期 8 小时，每分钟一个采样，480 个都是 0.03% → 平均溢价 0.03%，资金费率 0.01%。
// 结算以后清空，下一期从头开始；一个采样都没有时按溢价 0 算，资金费率就是利率 0.01%。
func TestFundingTracker_SettleAndReset(t *testing.T) {
	f := price.FundingTracker{Cap: btcCap}
	for range 480 {
		f.Add(pct("0.03"))
	}
	if got, want := f.Settle(), (price.Funding{Rate: pct("0.01"), AvgPremium: pct("0.03"), Samples: 480}); got != want {
		t.Errorf("第一期结算 = %+v，应该是 %+v", got, want)
	}
	if f.Len() != 0 {
		t.Errorf("结算以后应该清空，还剩 %d 个采样", f.Len())
	}
	if got, want := f.Settle(), (price.Funding{Rate: pct("0.01"), AvgPremium: 0, Samples: 0}); got != want {
		t.Errorf("没有采样时结算 = %+v，应该是 %+v", got, want)
	}

	// 清空以后再采样，不会混进上一期的数
	f.Add(pct("0.20"))
	if got, want := f.Settle(), (price.Funding{Rate: pct("0.15"), AvgPremium: pct("0.20"), Samples: 1}); got != want {
		t.Errorf("新一期结算 = %+v，应该是 %+v", got, want)
	}
}

// 前 4 小时溢价 0，后 4 小时 0.20%：简单平均是 0.10%，但后面的采样权重大，
// 加权平均 = 0.20% × (241 + … + 480) ÷ (1 + … + 480) = 0.20% × 86,520 ÷ 115,440 = 0.149896%，资金费率 0.099896%。
func TestFundingTracker_WeightedAverage(t *testing.T) {
	f := price.FundingTracker{Cap: btcCap}
	for i := range 480 {
		if i < 240 {
			f.Add(0)
		} else {
			f.Add(pct("0.20"))
		}
	}
	if got, want := f.Settle(), (price.Funding{Rate: pct("0.099896"), AvgPremium: pct("0.149896"), Samples: 480}); got != want {
		t.Errorf("结算 = %+v，应该是 %+v", got, want)
	}
}

// Estimate 是"预测资金费率"：按现有的采样算，但不清空。
func TestFundingTracker_EstimateKeepsSamples(t *testing.T) {
	f := price.FundingTracker{Cap: btcCap}
	f.Add(pct("0.10"))
	f.Add(pct("0.10"))
	want := price.Funding{Rate: pct("0.05"), AvgPremium: pct("0.10"), Samples: 2}
	if got := f.Estimate(); got != want {
		t.Errorf("预测 = %+v，应该是 %+v", got, want)
	}
	if f.Len() != 2 {
		t.Errorf("预测不应该清空采样，还剩 %d 个", f.Len())
	}
	if got := f.Settle(); got != want {
		t.Errorf("结算 = %+v，应该和预测一样 %+v", got, want)
	}
}

// 每天 00:00、08:00、16:00 UTC 结算。下次结算时间严格在 now 之后：
// 正好在结算时刻时，这一次算"现在"（调用方正在结算它），下次是 8 小时以后。
func TestNextFundingTime(t *testing.T) {
	cases := []struct{ now, want string }{
		{"2026-11-08 00:00:00", "2026-11-08 08:00:00"},
		{"2026-11-08 00:00:00.001", "2026-11-08 08:00:00"},
		{"2026-11-08 07:59:59.999", "2026-11-08 08:00:00"},
		{"2026-11-08 08:00:00", "2026-11-08 16:00:00"},
		{"2026-11-08 15:30:00", "2026-11-08 16:00:00"},
		{"2026-11-08 16:00:00", "2026-11-09 00:00:00"},
		{"2026-11-08 23:59:59.999", "2026-11-09 00:00:00"},
		{"2026-12-31 20:00:00", "2027-01-01 00:00:00"},
		{"1969-12-31 23:59:59.999", "1970-01-01 00:00:00"}, // 时间是负数也对：除法向下取整
	}
	for _, c := range cases {
		if got := price.NextFundingTime(utc(c.now)); got != utc(c.want) {
			t.Errorf("NextFundingTime(%s) = %d，应该是 %s（%d）", c.now, got, c.want, utc(c.want))
		}
	}
}

// FundingTracker 必须设上限：上限按交易对算，忘了设就是 bug，结算时直接 panic，不会悄悄用一个默认值。
func TestFundingTracker_PanicsWithoutCap(t *testing.T) {
	var f price.FundingTracker
	f.Add(pct("0.01"))
	mustPanic(t, "没有设资金费率上限", func() { f.Settle() })
	mustPanic(t, "上限是 0", func() { price.FundingRate(0, 0) })
}
