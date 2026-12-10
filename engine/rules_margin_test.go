package engine

import (
	"testing"

	"github.com/jinxue-jay/perp-engine/fixed"
)

// ---------- 第 2 节：交易对参数和分档 ----------

func TestSymbols_DefaultsAreValid(t *testing.T) {
	for _, s := range DefaultSymbols() {
		if err := s.validate(); err != nil {
			t.Errorf("%s：%v", s.Name, err)
		}
		want(t, s.Name+" 的 Scale", s.Scale(), 100)
	}
}

// 参数不合法的交易对要被拒绝：速算扣除数不连续、维持保证金率不小于 1/最大杠杆、资金费率上限算出来是 0。
func TestSymbols_ValidateCatchesBadTiers(t *testing.T) {
	bad := DefaultSymbols()[0]
	bad.Tiers = append([]Tier(nil), bad.Tiers...)
	bad.Tiers[2].Cum += 1 // 第 3 档的 cum 差 1e-6 USDT，跨档时 MM 就不连续了
	if bad.validate() == nil {
		t.Error("cum 不连续应该报错")
	}
	bad = DefaultSymbols()[0]
	bad.Tiers = append([]Tier(nil), bad.Tiers...)
	bad.Tiers[0].MaxLeverage = 250 // 1/250 = 0.4% 不大于 MMR 0.4%：刚开的仓位就可能不健康
	if bad.validate() == nil {
		t.Error("MMR ≥ 1/最大杠杆应该报错")
	}
	zeroCap := DefaultSymbols()[0]
	zeroCap.Tiers = []Tier{{50_000 * USDT, 125, 799_999, 0}} // 1/125 − MMR = 1e-8，资金费率上限 0.75e-8 向下取整是 0
	if zeroCap.validate() == nil {
		t.Error("资金费率上限是 0 应该报错")
	}
	defer func() {
		if recover() == nil {
			t.Error("New 应该对不合法的参数 panic")
		}
	}()
	New([]SymbolConfig{bad})
}

// 速算扣除数让跨档时维持保证金连续：在每一档的上限，用这一档和下一档的公式算出来一样。
func TestRule6_CumKeepsMaintMarginContinuous(t *testing.T) {
	for _, s := range DefaultSymbols() {
		for i := 0; i+1 < len(s.Tiers); i++ {
			b, lo, hi := s.Tiers[i].MaxNotional, s.Tiers[i], s.Tiers[i+1]
			mmLo := fixed.MulDiv(b, lo.MMR, RateScale, fixed.Ceil) - lo.Cum
			mmHi := fixed.MulDiv(b, hi.MMR, RateScale, fixed.Ceil) - hi.Cum
			if mmLo != mmHi {
				t.Errorf("%s 第 %d、%d 档交界（名义价值 %d）：MM %d ≠ %d", s.Name, i+1, i+2, b, mmLo, mmHi)
			}
		}
	}
}

// MM = MulDiv(名义价值, MMR, RateScale, Ceil) − cum，档位按名义价值选（不超过上限的第一档）。
func TestRule6_MaintMarginByTier(t *testing.T) {
	e := New(DefaultSymbols())
	btc, eth := e.markets[BTC], e.markets[ETH]
	cases := []struct {
		m        *market
		notional int64
		tier     int // 从 1 开始，和设计.md 的表一致
		mm       int64
	}{
		{btc, 5_000 * USDT, 1, 20 * USDT},                                              // 0.4%
		{btc, 50_000 * USDT, 1, 200 * USDT},                                            // 正好是第 1 档的上限，还算第 1 档
		{btc, 50_000*USDT + 1, 2, 200*USDT + 1},                                        // 刚进第 2 档：250.000000005 向上取整 − 50
		{btc, 200_000 * USDT, 2, 950 * USDT},                                           // 0.5% − 50
		{btc, 1_000_000 * USDT, 3, 8_700 * USDT},                                       // 1% − 1,300
		{btc, 2_000_000 * USDT, 4, 33_700 * USDT},                                      // 2.5% − 16,300
		{btc, 20_000_000 * USDT, 5, 858_700 * USDT},                                    // 5% − 141,300
		{btc, 30_000_000 * USDT, 5, 1_358_700 * USDT},                                  // 超过最后一档的上限也按最后一档算
		{eth, 10_000 * USDT, 1, 50 * USDT},                                             // 0.5%
		{eth, 100_000 * USDT, 2, 635 * USDT},                                           // 0.65% − 15
		{eth, 750_000 * USDT, 4, 9_635 * USDT},                                         // 2% − 5,365
		{eth, 5_000_000 * USDT, 5, 214_635 * USDT},                                     // 5% − 35,365
		{btc, 50_000_001, 1, fixed.MulDiv(50_000_001, 400_000, RateScale, fixed.Ceil)}, // 200,000.004 → 200,001
	}
	for _, c := range cases {
		if got := c.m.tier(c.notional) + 1; got != c.tier {
			t.Errorf("%s 名义价值 %d 在第 %d 档，应该是第 %d 档", c.m.cfg.Name, c.notional, got, c.tier)
		}
		if got := c.m.maintMargin(c.notional); got != c.mm {
			t.Errorf("%s 名义价值 %d 的 MM = %d，应该是 %d", c.m.cfg.Name, c.notional, got, c.mm)
		}
	}
	want(t, "向上取整", btc.maintMargin(50_000_001), 200_001)
}

// IM = MulDiv(名义价值, 1, 杠杆, Ceil)。
func TestRule6_InitialMarginRoundsUp(t *testing.T) {
	want(t, "5,000 USDT 20 倍", initialMargin(5_000*USDT, 20), 250*USDT)
	want(t, "50.0001 USDT 7 倍", initialMargin(50_000_100, 7), 7_142_872) // 7,142,871.43 向上取整
}

// 杠杆上限：杠杆为 L 时，仓位名义价值不能超过"最大杠杆 ≥ L 的最高一档"的上限。
func TestTiers_LeverageCap(t *testing.T) {
	e := New(DefaultSymbols())
	btc, eth := e.markets[BTC], e.markets[ETH]
	cases := []struct {
		m     *market
		lev   int64
		limit int64
	}{
		{btc, 125, 50_000 * USDT},
		{btc, 101, 50_000 * USDT},
		{btc, 100, 250_000 * USDT}, // 设计.md 的例子：100 倍最多 25 万
		{btc, 51, 250_000 * USDT},
		{btc, 50, 1_000_000 * USDT},
		{btc, 20, 5_000_000 * USDT},
		{btc, 10, 20_000_000 * USDT},
		{btc, 1, 20_000_000 * USDT},
		{eth, 100, 10_000 * USDT},
		{eth, 75, 100_000 * USDT},
		{eth, 26, 500_000 * USDT},
		{eth, 25, 1_000_000 * USDT},
		{eth, 3, 5_000_000 * USDT},
	}
	for _, c := range cases {
		if got := c.m.leverageCap(c.lev); got != c.limit {
			t.Errorf("%s %d 倍的上限 = %d，应该是 %d", c.m.cfg.Name, c.lev, got, c.limit)
		}
	}
}

// ---------- 规则 7：全仓 ----------

// 设计.md 的例子：充值 1,000，20 倍，以 50,000.0 买 0.1 BTC。taker 手续费 2.5，钱包剩 997.5；
// 名义价值 5,000，IM = 250，MM = 20，保证金率 = MM ÷ Equity。
func TestRule7_CrossAccountExample(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.open(alice, BTC, buy, btcPx(50_000), 100)

	a := h.e.Account(alice)
	want(t, "钱包", a.Wallet, 997_500_000)
	want(t, "全仓权益", a.Equity, 997_500_000)
	want(t, "维持保证金合计", a.MaintMargin, 20*USDT)
	want(t, "保证金率", a.MarginRatio, 2_005_013) // 20 ÷ 997.5 = 2.0050125%，向上取整
	want(t, "可用余额", a.Available, 747_500_000)
	v := h.pos(alice, BTC)
	want(t, "名义价值", v.Notional, 5_000*USDT)
	want(t, "IM", v.InitialMargin, 250*USDT)
	want(t, "MM", v.MaintMargin, 20*USDT)
}

// 有全仓仓位、并且 Equity ≤ MMtotal 时要强平。例子：强平价格 ≈ 40,185.7——
// 标记价格 40,185.8 时权益 16.08 > MM 16.07432，还健康；40,185.7 时权益 16.07 ≤ MM 16.07428，要强平。
func TestRule7_LiquidationThresholdExample(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.open(alice, BTC, buy, btcPx(50_000), 100)

	res := h.mark(BTC, 401_858) // 40,185.8
	if n := len(eventsOf(res, EvLiquidation)); n != 0 {
		t.Fatalf("40,185.8 时还健康，不应该强平：%+v", res.Events)
	}
	a := h.e.Account(alice)
	want(t, "40,185.8 时的权益", a.Equity, 16_080_000)
	want(t, "40,185.8 时的 MM", a.MaintMargin, 16_074_320)

	res = h.mark(BTC, 401_857) // 40,185.7
	liq := eventsOf(res, EvLiquidation)
	if len(liq) != 1 || liq[0].UserID != alice {
		t.Fatalf("40,185.7 时应该强平 alice：%+v", res.Events)
	}
	want(t, "强平时的权益", liq[0].Equity, 16_070_000)
	want(t, "强平时的 MM", liq[0].MaintMargin, 16_074_280)
	want(t, "强平以后的仓位", h.pos(alice, BTC).Size, 0)
}

// 权益正好等于维持保证金也要强平（规则 7 是 Equity ≤ MMtotal，规则 8 是逐仓权益 ≤ MM）。
// 全仓：钱包 1,016、多 0.1 BTC @ 50,000，标记价格 40,000.0 时权益 = 1,016 − 1,000 = 16 = MM 4,000 × 0.4%。
// 逐仓：逐仓保证金 259.04，标记价格 47,600.0 时权益 = 259.04 − 240 = 19.04 = MM 4,760 × 0.4%。
func TestRule7And8_EquityEqualToMaintMarginIsLiquidated(t *testing.T) {
	t.Run("全仓", func(t *testing.T) {
		h := newMarket(t)
		h.deposit(alice, 1_018_500_000)
		h.open(alice, BTC, buy, btcPx(50_000), 100) // 手续费 2.5，钱包 1,016
		if res := h.mark(BTC, 400_001); len(eventsOf(res, EvLiquidation)) != 0 {
			t.Fatal("40,000.1 时权益 16.01 > MM 16.00004，不应该强平")
		}
		probe := h.clone()
		probe.e.markets[BTC].mark = btcPx(40_000)
		a := probe.e.Account(alice)
		want(t, "权益", a.Equity, 16*USDT)
		want(t, "MM", a.MaintMargin, 16*USDT)
		if res := h.mark(BTC, btcPx(40_000)); len(eventsOf(res, EvLiquidation)) != 1 {
			t.Error("权益正好等于 MM 时应该强平")
		}
	})
	t.Run("逐仓", func(t *testing.T) {
		h := newMarket(t)
		h.deposit(alice, 1_000*USDT)
		h.ok(h.setMode(alice, BTC, Isolated))
		h.open(alice, BTC, buy, btcPx(50_000), 100) // 逐仓保证金 250
		h.ok(h.adjust(alice, BTC, 9_040_000))       // 追加到 259.04
		if res := h.mark(BTC, 476_001); len(eventsOf(res, EvLiquidation)) != 0 {
			t.Fatal("47,600.1 时逐仓权益 19.05 > MM 19.04004，不应该强平")
		}
		v := h.pos(alice, BTC)
		want(t, "逐仓保证金", v.IsolatedMargin, 259_040_000)
		if res := h.mark(BTC, btcPx(47_600)); len(eventsOf(res, EvLiquidation)) != 1 {
			t.Error("逐仓权益正好等于 MM 时应该强平")
		}
	})
}

// ---------- 规则 8：逐仓 ----------

// 开仓时成交部分的初始保证金从钱包转进逐仓保证金；减仓按比例退回（向下取整），全部平掉时全退。手续费从钱包扣。
func TestRule8_IsolatedMarginTransfers(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.ok(h.setMode(alice, BTC, Isolated))
	h.open(alice, BTC, buy, btcPx(50_000), 100) // IM 250 转进去，手续费 2.5
	want(t, "逐仓保证金", h.pos(alice, BTC).IsolatedMargin, 250*USDT)
	want(t, "钱包", h.wallet(alice), 747_500_000)

	h.open(alice, BTC, sell, btcPx(50_000), 30) // 平 0.03：退回 250 × 30/100 = 75，手续费 0.75
	want(t, "逐仓保证金", h.pos(alice, BTC).IsolatedMargin, 175*USDT)
	want(t, "钱包", h.wallet(alice), 747_500_000+75*USDT-750_000)

	h.open(alice, BTC, sell, btcPx(51_000), 70) // 全部平掉：退回 175，盈利 0.07 × 1,000 = 70，手续费 1.785
	v := h.pos(alice, BTC)
	want(t, "Size", v.Size, 0)
	want(t, "逐仓保证金", v.IsolatedMargin, 0)
	want(t, "钱包", h.wallet(alice), 747_500_000+75*USDT-750_000+175*USDT+70*USDT-1_785_000)
}

// 逐仓开仓的保证金向上取整，减仓退回的保证金向下取整。
func TestRule8_IsolatedMarginRounding(t *testing.T) {
	h := newHarness(t)
	h.deposit(alice, 100*USDT)
	h.deposit(bob, 100*USDT)
	h.mark(BTC, 500_001)
	h.ok(h.setMode(alice, BTC, Isolated))
	h.ok(h.setLeverage(alice, BTC, 7))
	h.ok(h.limit(bob, BTC, sell, 500_001, 3))
	h.ok(h.limit(alice, BTC, buy, 500_001, 3)) // 0.003 BTC @ 50,000.1：名义价值 150.0003，÷ 7 = 21.4286143 → 21.428615
	want(t, "逐仓保证金", h.pos(alice, BTC).IsolatedMargin, 21_428_615)
	h.ok(h.limit(bob, BTC, buy, 500_001, 1))
	h.ok(h.limit(alice, BTC, sell, 500_001, 1)) // 退回 floor(21,428,615 × 1/3) = 7,142,871
	want(t, "逐仓保证金", h.pos(alice, BTC).IsolatedMargin, 21_428_615-7_142_871)
}

// 可以追加或减少逐仓保证金：追加以后可用余额不能小于 0；减少以后 IsolatedMargin ≥ 0，并且逐仓权益 ≥ IM。
func TestRule8_AdjustIsolatedMargin(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	wantRejected(t, h.adjust(alice, BTC, 10*USDT), "没有逐仓仓位")
	h.ok(h.setMode(alice, BTC, Isolated))
	wantRejected(t, h.adjust(alice, BTC, 10*USDT), "没有逐仓仓位") // 逐仓但没有仓位
	h.open(alice, BTC, buy, btcPx(50_000), 100)              // 逐仓 250，钱包 747.5

	h.ok(h.adjust(alice, BTC, 100*USDT))
	want(t, "逐仓保证金", h.pos(alice, BTC).IsolatedMargin, 350*USDT)
	want(t, "钱包", h.wallet(alice), 647_500_000)
	wantRejected(t, h.adjust(alice, BTC, 647_500_001), "可用余额不够")

	// 标记价格 50,000 时 IM = 250，最多减到 250
	h.ok(h.adjust(alice, BTC, -100*USDT))
	wantRejected(t, h.adjust(alice, BTC, -1), "减少以后逐仓权益低于初始保证金")

	// 浮盈也算逐仓权益：51,000 时 uPnL 100，IM 255，可以减到 155
	h.mark(BTC, btcPx(51_000))
	h.ok(h.adjust(alice, BTC, -95*USDT))
	want(t, "逐仓保证金", h.pos(alice, BTC).IsolatedMargin, 155*USDT)
	wantRejected(t, h.adjust(alice, BTC, -1), "减少以后逐仓权益低于初始保证金")

	// 浮盈再多，逐仓保证金也不能减成负数
	h.mark(BTC, btcPx(60_000))
	wantRejected(t, h.adjust(alice, BTC, -156*USDT), "逐仓保证金不够减")
	h.ok(h.adjust(alice, BTC, -155*USDT))
	want(t, "逐仓保证金", h.pos(alice, BTC).IsolatedMargin, 0)

	// 全仓仓位不能调
	h.deposit(bob, 1_000*USDT)
	h.open(bob, BTC, buy, btcPx(60_000), 10)
	wantRejected(t, h.adjust(bob, BTC, 10*USDT), "没有逐仓仓位")
}

// ---------- 规则 9：挂单保证金 ----------

// 非只减仓的挂单按剩余数量占用 MulDiv(notional(挂单价, 剩余量), 1, 杠杆, Ceil)：下单时占用，成交或撤单时释放。
func TestRule9_OrderMarginReservedAndReleased(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.deposit(bob, 1_000*USDT)

	res := h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 100))
	a := h.e.Account(alice)
	want(t, "挂单保证金", a.OrderMargin, 251*USDT) // IM 250 + maker 手续费 5,000 × 0.02% = 1
	want(t, "可用余额", a.Available, 749*USDT)

	h.ok(h.limit(bob, BTC, sell, btcPx(50_000), 40)) // 吃掉 0.04，alice 的挂单剩 0.06
	o, _ := h.e.Order(res.OrderID)
	want(t, "剩余数量", o.Remaining, 60)
	want(t, "订单的挂单保证金", o.Margin, 150_600_000) // IM 150 + 手续费 0.6
	want(t, "账户的挂单保证金", h.e.Account(alice).OrderMargin, 150_600_000)

	h.ok(h.cancel(alice, res.OrderID))
	want(t, "撤单以后", h.e.Account(alice).OrderMargin, 0)

	// 向上取整：0.001 BTC @ 50,000.1，7 倍，50.0001 ÷ 7 = 7.14287143 → 7.142872；
	// 再加开仓亏损 (50,000.1 − 50,000) × 0.001 = 0.0001，maker 手续费 50.0001 × 0.02% = 0.01000002 → 0.010001，合计 7.152973
	h.ok(h.setLeverage(alice, BTC, 7))
	h.ok(h.limit(alice, BTC, buy, 500_001, 1))
	want(t, "向上取整的挂单保证金", h.e.Account(alice).OrderMargin, 7_152_973)
}

// 只减仓单不占保证金。
func TestRule9_ReduceOnlyOrdersTakeNoMargin(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.open(alice, BTC, buy, btcPx(50_000), 100)
	h.ok(h.reduceOnly(alice, BTC, sell, btcPx(52_000), 100))
	want(t, "挂单保证金", h.e.Account(alice).OrderMargin, 0)
}

// ---------- 规则 10、11：可用余额和可提金额 ----------

// Available = Wallet + Σ 全仓 uPnL − Σ 全仓 IM − Σ 挂单保证金：可以用浮盈开仓。
// 可提金额 = Wallet + min(0, Σ 全仓 uPnL) − Σ 全仓 IM − Σ 挂单保证金：不能提走浮盈。
func TestRule10And11_AvailableAndWithdrawable(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 300*USDT)
	h.open(alice, BTC, buy, btcPx(50_000), 100) // 钱包 297.5，IM 250
	a := h.e.Account(alice)
	want(t, "可用余额", a.Available, 47_500_000)
	want(t, "可提金额", a.Withdrawable, 47_500_000)

	h.mark(BTC, btcPx(55_000)) // 浮盈 500，IM 变成 275
	a = h.e.Account(alice)
	want(t, "有浮盈时的可用余额", a.Available, 297_500_000+500*USDT-275*USDT)
	want(t, "有浮盈时的可提金额", a.Withdrawable, 297_500_000-275*USDT) // 浮盈不能提

	wantRejected(t, h.withdraw(alice, 22_500_001), "可提金额不够")
	h.ok(h.withdraw(alice, 22_500_000))
	want(t, "钱包", h.wallet(alice), 275*USDT)

	// 用浮盈开仓：再买 0.1 @ 55,000 要占 275 + maker 手续费 1.1，可用余额 500
	h.ok(h.limit(alice, BTC, buy, btcPx(55_000), 100))
	a = h.e.Account(alice)
	want(t, "可用余额", a.Available, 225*USDT-1_100_000)
	want(t, "可提金额", a.Withdrawable, -275*USDT-1_100_000)

	// 浮亏要算进可提金额：49,000 时 uPnL −100，IM 245
	h.mark(BTC, btcPx(49_000))
	a = h.e.Account(alice)
	want(t, "有浮亏时的可提金额", a.Withdrawable, 275*USDT-100*USDT-245*USDT-275*USDT-1_100_000)
	want(t, "有浮亏时的可用余额", a.Available, 275*USDT-100*USDT-245*USDT-275*USDT-1_100_000)
}

// 逐仓仓位的保证金已经从钱包转走，可用余额里不再扣它的 IM，也不算它的 uPnL。
func TestRule10_IsolatedPositionNotCounted(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.ok(h.setMode(alice, BTC, Isolated))
	h.open(alice, BTC, buy, btcPx(50_000), 100) // 钱包 747.5
	h.mark(BTC, btcPx(51_000))                  // 逐仓浮盈 100，不影响可用余额
	a := h.e.Account(alice)
	want(t, "可用余额", a.Available, 747_500_000)
	want(t, "全仓权益", a.Equity, 747_500_000)
	want(t, "没有全仓仓位时的保证金率", a.MarginRatio, 0)
}
