package engine

import (
	"testing"
)

// ImpactPrices：按冲击名义价值吃单的平均成交价（给 price 包算溢价指数用）。
// 买盘 50,000.0 × 0.2、49,990.0 × 0.3、49,980.0 × 1，往里卖 25,000 USDT：
// 前两档吃完是 10,000 + 14,997 = 24,997 USDT（0.5 BTC），最后一档再卖 3 USDT（0.0000600 BTC），
// 平均价 = 25,000 ÷ 0.50006002 = 49,993.998…，冲击买价向下取整到 49,993.9。
func TestImpactPrices(t *testing.T) {
	h := newMarket(t)
	h.ok(h.limit(mm, BTC, buy, btcPx(50_000), 200))
	h.ok(h.limit(mm, BTC, buy, btcPx(49_990), 300))
	h.ok(h.limit(mm, BTC, buy, btcPx(49_980), 1_000))
	h.ok(h.limit(mm, BTC, sell, btcPx(50_010), 100))

	bid, ask, okBid, okAsk := h.e.ImpactPrices(BTC, 25_000*USDT)
	want(t, "冲击买价", bid, 499_939)
	want(t, "买盘够深", okBid, true)
	want(t, "卖盘不够深", okAsk, false) // 卖盘只有 5,001 USDT
	_ = ask

	// 正好吃完一档：平均价就是这一档的价格
	bid, _, okBid, _ = h.e.ImpactPrices(BTC, 10_000*USDT)
	want(t, "正好一档", bid, btcPx(50_000))
	want(t, "ok", okBid, true)

	// 卖盘：向上取整。从 50,010 × 0.1 买 1,000 USDT：平均价就是 50,010
	_, ask, _, okAsk = h.e.ImpactPrices(BTC, 1_000*USDT)
	want(t, "冲击卖价", ask, btcPx(50_010))
	want(t, "ok", okAsk, true)

	if _, _, okBid, okAsk = h.e.ImpactPrices("DOGE-USDT-PERP", 1); okBid || okAsk {
		t.Error("不存在的交易对应该返回 false")
	}
}

// 冲击卖价向上取整：卖盘 50,000.0 × 0.1、50,000.1 × 0.1，买 7,500 USDT：
// 5,000 USDT 吃完第一档，第二档再买 2,500 USDT，平均价 = 7,500 ÷ (0.1 + 2,500 ÷ 50,000.1) = 50,000.0333…，向上取整 50,000.1。
func TestImpactPrices_AskRoundsUp(t *testing.T) {
	h := newMarket(t)
	h.ok(h.limit(mm, BTC, sell, btcPx(50_000), 100))
	h.ok(h.limit(mm, BTC, sell, 500_001, 100))
	_, ask, _, okAsk := h.e.ImpactPrices(BTC, 7_500*USDT)
	want(t, "ok", okAsk, true)
	want(t, "冲击卖价", ask, 500_001)
}

func TestMarketQueries(t *testing.T) {
	h := newMarket(t)
	if _, ok := h.e.LastTradePrice(BTC); ok {
		t.Error("还没有成交")
	}
	if _, _, okBid, okAsk := h.e.BestBidAsk(BTC); okBid || okAsk {
		t.Error("盘口应该是空的")
	}
	h.deposit(alice, 1_000*USDT)
	h.ok(h.limit(mm, BTC, buy, btcPx(49_990), 10))
	h.open(alice, BTC, buy, btcPx(50_010), 100)
	h.ok(h.limit(mm, BTC, sell, btcPx(50_020), 10))

	bid, ask, okBid, okAsk := h.e.BestBidAsk(BTC)
	want(t, "买一", bid, btcPx(49_990))
	want(t, "卖一", ask, btcPx(50_020))
	want(t, "两边都有", okBid && okAsk, true)
	last, ok := h.e.LastTradePrice(BTC)
	want(t, "最新成交价", last, btcPx(50_010))
	want(t, "ok", ok, true)

	m, _ := h.e.Market(BTC)
	want(t, "持仓量", m.OpenInterest, 100)
	want(t, "标记价格", m.MarkPrice, btcPx(50_000))
	d, _ := h.e.Depth(BTC, 1)
	if len(d.Bids) != 1 || len(d.Asks) != 1 || d.Bids[0].Price != btcPx(49_990) {
		t.Errorf("深度不对：%+v", d)
	}
	if len(h.e.Symbols()) != 2 || h.e.Symbols()[0].Name != BTC {
		t.Errorf("交易对应该按名字排序：%+v", h.e.Symbols())
	}
	if ids := h.e.AccountIDs(); len(ids) != 2 || ids[0] != alice || ids[1] != mm {
		t.Errorf("账户 ID：%v", ids)
	}
}

// CheckInvariants 自己也要能抓到问题：故意改坏状态，应该报错。
func TestCheckInvariantsCatchesCorruption(t *testing.T) {
	cases := []struct {
		name    string
		corrupt func(e *Engine)
	}{
		{"钱包多出 1", func(e *Engine) { e.accounts[alice].wallet++ }},
		{"多空不相等", func(e *Engine) { e.accounts[alice].positions[BTC].size++ }},
		{"挂单保证金合计不对", func(e *Engine) { e.accounts[alice].orderMargin++ }},
		{"保险基金为负", func(e *Engine) { e.insurance = -1; e.deposited -= 1 }},
		{"全仓仓位有逐仓保证金", func(e *Engine) {
			p := e.accounts[alice].positions[BTC]
			p.isoMargin++
			e.deposited++
		}},
		{"强平检查之后还有不健康的仓位", func(e *Engine) {
			e.markets[BTC].mark = btcPx(30_000)
			e.riskChecked = true
		}},
		{"只减仓单超过仓位", func(e *Engine) {
			for _, o := range e.orders {
				if o.UserID == alice {
					o.ReduceOnly, o.Margin = true, 0
					e.accounts[alice].orderMargin = 0
				}
			}
			e.accounts[alice].positions[BTC].size, e.accounts[mm].positions[BTC].size = 1, -1
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newMarket(t)
			h.deposit(alice, 1_000*USDT)
			h.open(alice, BTC, buy, btcPx(50_000), 100)
			h.ok(h.limit(alice, BTC, sell, btcPx(51_000), 50))
			if err := h.e.CheckInvariants(); err != nil {
				t.Fatal(err)
			}
			c.corrupt(h.e)
			if err := h.e.CheckInvariants(); err == nil {
				t.Error("应该报错")
			} else {
				t.Log(err)
			}
		})
	}
}
