package engine

import "testing"

// ---------- 规则 14：资金费 ----------

// 设计.md 的例子：多 0.1 BTC、标记价格 50,000、费率 0.01% → 付 0.5 USDT。费率 > 0 时多仓付、空仓收。
func TestRule14_FundingExample(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.deposit(bob, 1_000*USDT)
	h.ok(h.limit(bob, BTC, sell, btcPx(50_000), 100))
	h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 100)) // alice 多 0.1（钱包 997.5），bob 空 0.1（钱包 999）

	res := h.ok(h.funding(BTC, 10_000)) // 0.01%
	fs := eventsOf(res, EvFunding)
	if len(fs) != 2 || fs[0].UserID != alice || fs[1].UserID != bob { // 按账户 ID 顺序
		t.Fatalf("资金费事件不对：%+v", fs)
	}
	want(t, "alice 付", fs[0].Amount, -500_000)
	want(t, "bob 收", fs[1].Amount, 500_000)
	want(t, "alice 钱包", h.wallet(alice), 997_000_000)
	want(t, "bob 钱包", h.wallet(bob), 999_500_000)
	want(t, "保险基金", h.e.InsuranceFund(), 0)
	m, _ := h.e.Market(BTC)
	want(t, "最近一次的资金费率", m.FundingRate, 10_000)

	// 费率 < 0 时反过来：空仓付、多仓收
	res = h.ok(h.funding(BTC, -10_000))
	want(t, "alice 收", eventsOf(res, EvFunding)[0].Amount, 500_000)
	want(t, "bob 付", eventsOf(res, EvFunding)[1].Amount, -500_000)
	want(t, "alice 钱包", h.wallet(alice), 997_500_000)
}

// 付款方向上取整、收款方向下取整，差额进保险基金，钱不会凭空多出来。
// 0.001 BTC、标记价格 50,000.1，名义价值 50.0001，× 0.01% = 0.00500001：多仓付 0.005001，空仓收 0.005。
func TestRule14_RoundingDifferenceGoesToInsurance(t *testing.T) {
	h := newHarness(t)
	h.deposit(alice, 100*USDT)
	h.deposit(bob, 100*USDT)
	h.mark(BTC, 500_001)
	h.ok(h.limit(bob, BTC, sell, 500_001, 1))
	h.ok(h.limit(alice, BTC, buy, 500_001, 1))

	res := h.ok(h.funding(BTC, 10_000))
	fs := eventsOf(res, EvFunding)
	want(t, "多仓付", fs[0].Amount, -5_001)
	want(t, "空仓收", fs[1].Amount, 5_000)
	want(t, "保险基金", h.e.InsuranceFund(), 1)
}

// 逐仓仓位的资金费从 IsolatedMargin 里扣或加，钱包不动。
func TestRule14_IsolatedFundingUsesIsolatedMargin(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.deposit(bob, 1_000*USDT)
	h.ok(h.setMode(alice, BTC, Isolated))
	h.ok(h.limit(bob, BTC, sell, btcPx(50_000), 100))
	h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 100)) // alice 逐仓 250，钱包 747.5

	h.ok(h.funding(BTC, 10_000))
	want(t, "逐仓保证金", h.pos(alice, BTC).IsolatedMargin, 249_500_000)
	want(t, "钱包不动", h.wallet(alice), 747_500_000)
	want(t, "全仓的 bob 从钱包收", h.wallet(bob), 999_500_000)
}

// 结算完立即做一次强平检查：例子里的账户在 40,185.8 时还健康，付了 0.401858 的资金费就不健康了。
func TestRule14_LiquidationCheckAfterFunding(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.open(alice, BTC, buy, btcPx(50_000), 100)
	h.mark(BTC, 401_858) // 权益 16.08 > MM 16.07432

	res := h.ok(h.funding(BTC, 10_000))
	want(t, "资金费", eventsOf(res, EvFunding)[0].Amount, -401_858)
	if liq := eventsOf(res, EvLiquidation); len(liq) != 1 || liq[0].UserID != alice {
		t.Fatalf("付完资金费应该被强平：%+v", res.Events)
	}
	want(t, "仓位", h.pos(alice, BTC).Size, 0)
}

// 同一期的资金费只结算一次：价格服务崩溃以后重试，把同一条 CmdFunding（时间一样）又发了一遍，要拒绝，状态不变；
// 时间更早的也拒绝；快照恢复以后照样拒绝（上次结算的时间在快照里）；时间更晚的（下一期）照常结算；交易对之间互不影响。
func TestRule14_DuplicateFundingRejected(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.deposit(bob, 1_000*USDT)
	h.ok(h.limit(bob, BTC, sell, btcPx(50_000), 100))
	h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 100)) // alice 多 0.1，钱包 997.5

	const reason = "这一期的资金费已经结算过：时间不晚于上次结算"
	settle := int64(1_700_035_200_000) // 2023-11-15 08:00:00 UTC，一个结算时刻
	cmd := Command{Type: CmdFunding, Symbol: BTC, FundingRate: 10_000, Time: settle}
	h.ok(h.apply(cmd))
	want(t, "alice 付了 0.5", h.wallet(alice), 997_000_000)

	before := h.stateWithoutSeq()
	wantRejected(t, h.apply(cmd), reason) // 原样重发
	cmd.Time = settle - 1
	wantRejected(t, h.apply(cmd), reason) // 时间更早
	if h.stateWithoutSeq() != before {
		t.Error("被拒绝的资金费改变了状态")
	}
	want(t, "alice 没有付第二次", h.wallet(alice), 997_000_000)
	m, _ := h.e.Market(BTC)
	want(t, "上次结算时间", m.FundingTime, settle)

	r := h.clone()
	wantRejected(t, r.apply(Command{Type: CmdFunding, Symbol: BTC, FundingRate: 10_000, Time: settle}), reason)

	cmd.Time = settle + 8*60*60*1000 // 下一期
	h.ok(h.apply(cmd))
	want(t, "下一期照常付", h.wallet(alice), 996_500_000)
	h.ok(h.apply(Command{Type: CmdFunding, Symbol: ETH, FundingRate: 10_000, Time: settle})) // ETH 各算各的
}

func TestRule14_Rejections(t *testing.T) {
	h := newHarness(t)
	wantRejected(t, h.funding(BTC, 10_000), "还没有标记价格")
	h.mark(BTC, btcPx(50_000))
	wantRejected(t, h.funding("DOGE-USDT-PERP", 10_000), "交易对不存在")
	wantRejected(t, h.funding(BTC, 300_001), "资金费率超出范围") // BTC 的上限是 0.30%
	wantRejected(t, h.funding(BTC, -300_001), "资金费率超出范围")
	h.ok(h.funding(BTC, 300_000)) // 没有仓位：什么都不发生
}

// 资金费率上限 = 0.75 × (1 ÷ 第 1 档最大杠杆 − 第 1 档 MMR)（设计.md 第 6 节）：
// BTC 0.75 × (0.8% − 0.4%) = 0.30%，ETH 0.75 × (1% − 0.5%) = 0.375%。
func TestRule14_FundingRateCapFromFirstTier(t *testing.T) {
	syms := DefaultSymbols()
	want(t, "BTC 的上限", syms[0].FundingRateCap(), 300_000)
	want(t, "ETH 的上限", syms[1].FundingRateCap(), 375_000)

	// 不能整除时向下取整：第 1 档 30 倍、MMR 1%，0.75 × (3.33333333% − 1%) = 1.74999999%
	c := syms[0]
	c.Tiers = []Tier{{50_000 * USDT, 30, 1_000_000, 0}}
	want(t, "向下取整", c.FundingRateCap(), 1_749_999)

	h := newMarket(t)
	h.ok(h.funding(ETH, 375_000))
	wantRejected(t, h.funding(ETH, 375_001), "资金费率超出范围")
}

// 设计.md 规则 14 的例子：充值 212.5、125 倍，以 50,000.0 买 0.5 BTC，手续费 12.5，钱包 200，IM 200，MM 100。
// 按上限 0.30% 付 75，权益 125 > 100，还健康；以前的上限 0.75% 要付 187.5，权益剩 12.5，价格没动就被强平——现在这条命令被拒绝。
func TestRule14_FundingAtCapDoesNotLiquidateFreshMaxLeverage(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 212_500_000)
	h.ok(h.setLeverage(alice, BTC, 125))
	h.open(alice, BTC, buy, btcPx(50_000), 500)
	want(t, "钱包", h.wallet(alice), 200*USDT)

	before := h.stateWithoutSeq()
	wantRejected(t, h.funding(BTC, 750_000), "资金费率超出范围")
	if h.stateWithoutSeq() != before {
		t.Error("被拒绝的资金费改变了状态")
	}

	res := h.ok(h.funding(BTC, 300_000))
	want(t, "付资金费", eventsOf(res, EvFunding)[0].Amount, -75*USDT)
	if liq := eventsOf(res, EvLiquidation); len(liq) != 0 {
		t.Fatalf("按上限付一次资金费，开满杠杆的仓位不应该被强平：%+v", liq)
	}
	a := h.e.Account(alice)
	want(t, "权益", a.Equity, 125*USDT)
	want(t, "维持保证金", a.MaintMargin, 100*USDT)
}
