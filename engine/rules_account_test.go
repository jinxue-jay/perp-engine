package engine

import (
	"testing"
)

// ---------- 规则 1：钱包 ----------

func TestRule1_DepositAndWithdraw(t *testing.T) {
	h := newHarness(t)
	h.deposit(alice, 1_000*USDT)
	want(t, "充值后的钱包", h.wallet(alice), 1_000*USDT)

	h.ok(h.withdraw(alice, 300*USDT))
	want(t, "提现后的钱包", h.wallet(alice), 700*USDT)

	wantRejected(t, h.withdraw(alice, 700*USDT+1), "可提金额不够")
	wantRejected(t, h.withdraw(bob, 1), "可提金额不够") // 没有这个账户
	wantRejected(t, h.apply(Command{Type: CmdDeposit, UserID: alice, Amount: 0}), "金额不合法")
	wantRejected(t, h.apply(Command{Type: CmdDeposit, UserID: alice, Amount: MaxAmount + 1}), "金额不合法")
	wantRejected(t, h.apply(Command{Type: CmdDeposit, UserID: 0, Amount: 1}), "账户 ID 不能是 0")

	deposited, withdrawn := h.e.Totals()
	want(t, "累计充值", deposited, 1_000*USDT)
	want(t, "累计提现", withdrawn, 300*USDT)
}

// 已实现盈亏和手续费都记进钱包（全仓的资金费见规则 14 的测试）。
func TestRule1_RealizedPnLAndFeesGoToWallet(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.open(alice, BTC, buy, btcPx(50_000), 100) // 买 0.1 BTC，taker 手续费 2.5
	want(t, "开仓后的钱包", h.wallet(alice), 997_500_000)

	h.ok(h.limit(mm, BTC, buy, btcPx(51_000), 100))
	h.ok(h.limit(alice, BTC, sell, btcPx(51_000), 100)) // 以 51,000 平掉：盈利 100，手续费 2.55
	want(t, "平仓后的钱包", h.wallet(alice), 997_500_000+100*USDT-2_550_000)
	want(t, "仓位", h.pos(alice, BTC).Size, 0)
}

// ---------- 规则 2：交易对设置 ----------

func TestRule2_DefaultsAndRanges(t *testing.T) {
	h := newMarket(t)
	v := h.pos(alice, BTC)
	want(t, "默认杠杆", v.Leverage, 20)
	want(t, "默认模式", v.Mode, Cross)

	wantRejected(t, h.setLeverage(alice, BTC, 0), "杠杆不合法")
	wantRejected(t, h.setLeverage(alice, BTC, 126), "杠杆不合法") // BTC 第 1 档最大 125 倍
	h.ok(h.setLeverage(alice, BTC, 125))
	wantRejected(t, h.setLeverage(alice, ETH, 101), "杠杆不合法") // ETH 第 1 档最大 100 倍
	h.ok(h.setLeverage(alice, ETH, 100))
	wantRejected(t, h.setLeverage(alice, "DOGE-USDT-PERP", 10), "交易对不存在")
	wantRejected(t, h.setMode(alice, BTC, "HALF"), "保证金模式不合法")
	want(t, "BTC 杠杆", h.pos(alice, BTC).Leverage, 125)
	want(t, "ETH 杠杆", h.pos(alice, ETH).Leverage, 100)
}

func TestRule2_ModeLockedByPositionOrOrders(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)

	res := h.ok(h.limit(alice, BTC, buy, btcPx(49_000), 10)) // 挂单
	wantRejected(t, h.setMode(alice, BTC, Isolated), "有仓位或挂单时不能改保证金模式")
	h.ok(h.setMode(alice, ETH, Isolated)) // 别的交易对不受影响
	h.ok(h.cancel(alice, res.OrderID))
	h.ok(h.setMode(alice, BTC, Isolated))

	h.open(alice, BTC, buy, btcPx(50_000), 10) // 有仓位
	wantRejected(t, h.setMode(alice, BTC, Cross), "有仓位或挂单时不能改保证金模式")
	want(t, "模式", h.pos(alice, BTC).Mode, Isolated)
}

// 改杠杆要满足杠杆上限，并且改完以后可用余额不能小于 0。
func TestRule2_LeverageChangeChecksCapAndAvailable(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 3_000*USDT)
	h.ok(h.setLeverage(alice, BTC, 50))
	h.open(alice, BTC, buy, btcPx(50_000), 2_000) // 2 BTC，名义价值 10 万（第 2 档），手续费 50
	want(t, "钱包", h.wallet(alice), 2_950*USDT)

	// 101 倍只有第 1 档允许，上限 5 万 USDT，放不下 10 万的仓位
	wantRejected(t, h.setLeverage(alice, BTC, 101), "杠杆超过仓位允许的上限")
	h.ok(h.setLeverage(alice, BTC, 100)) // 100 倍：上限 25 万
	want(t, "可用余额", h.e.Account(alice).Available, 1_950*USDT)

	// 杠杆越低，初始保证金越高：30 倍要 3,333.33，钱包只有 2,950
	before := h.stateWithoutSeq()
	wantRejected(t, h.setLeverage(alice, BTC, 30), "可用余额不够")
	if h.stateWithoutSeq() != before {
		t.Error("被拒绝的改杠杆改变了状态")
	}
	h.ok(h.setLeverage(alice, BTC, 40)) // 2,500，剩 450
	want(t, "可用余额", h.e.Account(alice).Available, 450*USDT)
}

// 改杠杆以后挂单保证金按新杠杆重算（规则 9 的公式里有杠杆）。
func TestRule2_LeverageChangeRecomputesOrderMargin(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 100)) // 0.1 BTC，20 倍占 250，加 maker 手续费 1
	want(t, "挂单保证金", h.e.Account(alice).OrderMargin, 251*USDT)
	h.ok(h.setLeverage(alice, BTC, 10))
	want(t, "10 倍的挂单保证金", h.e.Account(alice).OrderMargin, 501*USDT) // 手续费和杠杆无关
	wantRejected(t, h.setLeverage(alice, BTC, 4), "可用余额不够")         // 要 1,251
	want(t, "挂单保证金不变", h.e.Account(alice).OrderMargin, 501*USDT)
}

// ---------- 规则 3：仓位 ----------

// 开仓、加仓累加成本；减仓按比例移除成本（向下取整），全部平掉时移除全部成本，不留零头。
func TestRule3_CostAndRealizedPnL(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 20_000*USDT)

	h.open(alice, BTC, buy, btcPx(50_000), 100) // 0.1 BTC @ 50,000.0：成本 5,000，手续费 2.5
	h.open(alice, BTC, buy, 500_001, 200)       // 0.2 BTC @ 50,000.1：成本 10,000.02，手续费 5.00001
	v := h.pos(alice, BTC)
	want(t, "Size", v.Size, 300)
	want(t, "Cost", v.Cost, 15_000_020_000)
	want(t, "开仓均价（四舍五入到 tick）", v.EntryPrice, 500_001) // 15,000.02 ÷ 0.3 = 50,000.0667

	// 卖 0.1 @ 50,000.0：移除成本 floor(15,000,020,000 × 100 ÷ 300) = 5,000,006,666，已实现盈亏 −0.006666
	h.ok(h.limit(mm, BTC, buy, btcPx(50_000), 100))
	h.ok(h.limit(alice, BTC, sell, btcPx(50_000), 100))
	v = h.pos(alice, BTC)
	want(t, "Size", v.Size, 200)
	want(t, "Cost", v.Cost, 10_000_013_334)

	// 卖 0.2 @ 50,100.0：全部平掉，移除剩下的全部成本，已实现盈亏 10,020 − 10,000.013334
	h.ok(h.limit(mm, BTC, buy, btcPx(50_100), 200))
	h.ok(h.limit(alice, BTC, sell, btcPx(50_100), 200))
	v = h.pos(alice, BTC)
	want(t, "Size", v.Size, 0)
	want(t, "Cost", v.Cost, 0)

	fees := int64(2_500_000 + 5_000_010 + 2_500_000 + 5_010_000)
	realized := int64(-6_666 + 19_986_666) // 合计正好是 5,000 + 10,020 − 15,000.02 = 19.98
	want(t, "钱包", h.wallet(alice), 20_000*USDT-fees+realized)
}

// 成交量大于仓位时，先平掉，再用剩下的数量反向开仓。
func TestRule3_FlipPosition(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 2_000*USDT)
	h.open(alice, BTC, buy, btcPx(50_000), 100)
	h.open(alice, BTC, sell, btcPx(50_000), 300) // 平掉 0.1，再开空 0.2
	v := h.pos(alice, BTC)
	want(t, "Size", v.Size, -200)
	want(t, "Cost", v.Cost, 10_000*USDT)
	want(t, "开仓均价", v.EntryPrice, btcPx(50_000))
}

// 逐仓反手：平掉的部分退回全部逐仓保证金，新开的部分重新转入初始保证金。
func TestRule3_FlipIsolatedPosition(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 2_000*USDT)
	h.ok(h.setMode(alice, BTC, Isolated))
	h.open(alice, BTC, buy, btcPx(50_000), 100) // 逐仓保证金 250
	want(t, "逐仓保证金", h.pos(alice, BTC).IsolatedMargin, 250*USDT)
	h.open(alice, BTC, sell, btcPx(50_000), 300) // 退回 250，再转入空 0.2 的 500
	v := h.pos(alice, BTC)
	want(t, "Size", v.Size, -200)
	want(t, "逐仓保证金", v.IsolatedMargin, 500*USDT)
	// 钱包：2,000 − 两次 taker 手续费（2.5 + 7.5）− 500
	want(t, "钱包", h.wallet(alice), 2_000*USDT-10*USDT-500*USDT)
}

// ---------- 规则 4：未实现盈亏 ----------

func TestRule4_UnrealizedPnL(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.deposit(bob, 1_000*USDT)
	h.ok(h.limit(bob, BTC, sell, btcPx(50_000), 100))
	h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 100)) // alice 多 0.1，bob 空 0.1

	h.mark(BTC, btcPx(51_000))
	want(t, "多仓 uPnL", h.pos(alice, BTC).UnrealizedPnL, 100*USDT)
	want(t, "空仓 uPnL", h.pos(bob, BTC).UnrealizedPnL, -100*USDT)
	want(t, "全仓权益", h.e.Account(alice).Equity, 997_500_000+100*USDT)

	h.mark(BTC, btcPx(49_000))
	want(t, "多仓 uPnL", h.pos(alice, BTC).UnrealizedPnL, -100*USDT)
	want(t, "空仓 uPnL", h.pos(bob, BTC).UnrealizedPnL, 100*USDT)
}

// ---------- 规则 5：手续费 ----------

// 例子：0.1 BTC @ 50,000，名义价值 5,000：taker 0.05% = 2.5，maker 0.02% = 1.0，都进手续费账户。
func TestRule5_MakerAndTakerFees(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.deposit(bob, 1_000*USDT)
	h.ok(h.limit(bob, BTC, sell, btcPx(50_000), 100))
	res := h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 100))

	tr := eventsOf(res, EvTrade)
	if len(tr) != 1 {
		t.Fatalf("应该有一笔成交：%+v", res.Events)
	}
	want(t, "taker 手续费", tr[0].TakerFee, 2_500_000)
	want(t, "maker 手续费", tr[0].MakerFee, 1_000_000)
	want(t, "alice 钱包", h.wallet(alice), 997_500_000)
	want(t, "bob 钱包", h.wallet(bob), 999_000_000)
	want(t, "手续费账户", h.e.FeeBalance(), 3_500_000)
}

// 手续费向上取整：0.001 BTC @ 50,000.1，名义价值 50.0001 USDT，taker 0.025000050 → 0.025001。
func TestRule5_FeesRoundUp(t *testing.T) {
	h := newHarness(t)
	h.deposit(alice, 100*USDT)
	h.deposit(bob, 100*USDT)
	h.mark(BTC, 500_001)
	h.ok(h.limit(bob, BTC, sell, 500_001, 1))
	res := h.ok(h.limit(alice, BTC, buy, 500_001, 1))
	tr := eventsOf(res, EvTrade)[0]
	want(t, "taker 手续费", tr.TakerFee, 25_001) // 50,000,100 × 0.05% = 25,000.05
	want(t, "maker 手续费", tr.MakerFee, 10_001) // 50,000,100 × 0.02% = 10,000.02
	want(t, "手续费账户", h.e.FeeBalance(), 35_002)
}
