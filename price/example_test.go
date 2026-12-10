package price_test

import (
	"fmt"
	"time"

	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/price"
)

// 这个例子把各个部分串起来，就是模拟器里"价格服务"的那一圈循环（docs/价格与资金费率.md 有详细说明）：
// 每秒算一次指数价格，算出来了就算标记价格、发 CmdMarkPrice；每到整分钟采样一次基差和溢价；
// 到了 00:00、08:00、16:00 UTC 结算资金费率、发 CmdFunding。
//
// 这里没有引擎，合约的盘口用真实价格假装一下：合约比现货贵 0.1%，买一卖一在它上下 1 个 tick，
// 冲击买价、冲击卖价在它上下 3 个 tick。真正的模拟器从引擎查 BestBid、BestAsk、ImpactPrices、LastPrice。
func Example() {
	start := utc("2026-11-08 06:00:00")
	feed := price.NewFeed(price.FeedConfig{
		Seed:       1,
		Start:      start,
		Step:       1000,    // 每秒一步
		StartPrice: 500_000, // 50,000.0
		Volatility: 1_000,   // 每秒最多 ±0.01%
		Sources: []price.FeedSource{
			{Name: "binance", Weight: 40, Noise: 500},
			{Name: "okx", Weight: 30, Noise: 500},
			{Name: "coinbase", Weight: 30, Noise: 1_000},
		},
	})
	printFrom := utc("2026-11-08 07:59:59") // 只打印结算前后这几秒

	var (
		basis    price.BasisTracker
		funding  = price.FundingTracker{Cap: 300_000} // BTC 的资金费率上限 0.30%
		index    int64                                // 最近一次算出来的指数；0 表示还没有
		lastRate int64                                // 上一期的资金费率；还没结算过是 0
		next     = price.NextFundingTime(start)
	)
	for range 2*60*60 + 2 { // 06:00:00 到 08:00:01
		tick := feed.Next()
		now := tick.Time
		clock := time.UnixMilli(now).UTC().Format("15:04:05")

		// 1. 指数。算不出来（剩下的来源不够）就沿用上一次的；一次都没算出来过，什么都做不了。
		r := price.Index(tick.Quotes, now)
		if r.OK {
			index = r.Price
		}
		if index == 0 {
			continue
		}

		// 假装的合约盘口：比现货贵 0.1%
		perp := fixed.MulDiv(tick.Fair, fixed.RateScale+100_000, fixed.RateScale, fixed.Round)
		bestBid, bestAsk := perp-1, perp+1
		impactBid, impactAsk := perp-3, perp+3
		lastPrice := perp

		// 2. 每到整分钟采样：基差（P2 用）和溢价（资金费率用）。08:00:00 这个采样还属于结束的这一期。
		if now%minute == 0 {
			basis.Sample(bestBid, bestAsk, true, true, index)
			funding.Add(price.PremiumIndex(impactBid, impactAsk, true, true, index))
		}

		// 3. 到了结算时间：算出这一期的资金费率。它马上成为 P1 用的"上一期资金费率"。
		var settled *price.Funding
		if now >= next {
			f := funding.Settle()
			settled = &f
			lastRate = f.Rate
			next = price.NextFundingTime(now)
		}

		// 4. 指数这次更新了：算标记价格，发 CmdMarkPrice{指数, 标记价格}。
		if r.OK {
			m := price.Mark(price.MarkInput{
				Now:             now,
				Index:           index,
				LastFundingRate: lastRate,
				BasisAverage:    basis.Average(),
				LastPrice:       lastPrice,
			})
			if now >= printFrom {
				fmt.Printf("%s CmdMarkPrice 指数 %s，标记价格 %s（P1 %s，P2 %s，P3 %s）\n",
					clock, fmtBTC(index), fmtBTC(m.Price), fmtBTC(m.P1), fmtBTC(m.P2), fmtBTC(m.P3))
			}
		}

		// 5. 刚结算的话，再发 CmdFunding{资金费率}：引擎按刚才那条 CmdMarkPrice 的标记价格收付资金费。
		if settled != nil {
			fmt.Printf("%s CmdFunding 资金费率 %s（%d 个采样，平均溢价 %s）\n",
				clock, fmtPct(settled.Rate), settled.Samples, fmtPct(settled.AvgPremium))
		}
	}
	// 结算前上一期费率是 0，P1 就是指数；结算以后 P1 = 指数 × (1 + 0.049456%)，跳了一下。
	// 合约一直比现货贵 0.1%，P2、P3 都在指数上面，所以标记价格跟着合约走。

	// Output:
	// 07:59:59 CmdMarkPrice 指数 49973.9，标记价格 50023.9（P1 49973.9，P2 50023.9，P3 50023.9）
	// 08:00:00 CmdMarkPrice 指数 49974.2，标记价格 50024.0（P1 49998.9，P2 50024.2，P3 50024.0）
	// 08:00:00 CmdFunding 资金费率 0.049456%（121 个采样，平均溢价 0.099456%）
	// 08:00:01 CmdMarkPrice 指数 49974.4，标记价格 50024.4（P1 49999.1，P2 50024.4，P3 50024.4）
}
