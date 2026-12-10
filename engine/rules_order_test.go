package engine

import (
	"testing"

	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// ---------- 规则 12：下单检查 ----------

// 按顺序检查，任何一项不通过就拒绝，状态不变。每个用例只违反一条（最后两个违反多条，看先报哪一条）。
func TestRule12_ChecksInOrder(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	limit := func(mut func(c *Command)) Command {
		c := Command{Type: CmdPlaceOrder, UserID: alice, Symbol: BTC, Side: buy, OrderType: matching.Limit,
			Price: btcPx(50_000), Qty: 10}
		mut(&c)
		return c
	}
	cases := []struct {
		name   string
		cmd    Command
		reason string
	}{
		{"1. 交易对不存在", limit(func(c *Command) { c.Symbol = "DOGE-USDT-PERP" }), "交易对不存在"},
		{"1. 账户 ID 是 0", limit(func(c *Command) { c.UserID = 0 }), "账户 ID 不能是 0"},
		{"1. 方向不合法", limit(func(c *Command) { c.Side = 0 }), "方向不合法"},
		{"1. 不支持止损限价单", limit(func(c *Command) { c.OrderType = matching.StopLimit }), "不支持止损限价单"},
		{"1. 数量是 0", limit(func(c *Command) { c.Qty = 0 }), "数量不合法"},
		{"1. 数量超过上限", limit(func(c *Command) { c.Qty = MaxQty + 1 }), "数量不合法"},
		{"1. 限价单价格是 0", limit(func(c *Command) { c.Price = 0 }), "价格不合法"},
		{"1. TIF 不合法", limit(func(c *Command) { c.TIF = 9 }), "TIF 不合法"},
		{"3. 价格带：高于标记价格 5%", limit(func(c *Command) { c.Price = 525_001 }), "价格超出价格带"},
		{"3. 价格带：低于标记价格 5%", limit(func(c *Command) { c.Side, c.Price = sell, 474_999 }), "价格超出价格带"},
		{"4. 只减仓：没有反方向的仓位", limit(func(c *Command) { c.ReduceOnly = true }), "只减仓单没有可以减的仓位"},
		{"5. 杠杆上限：20 倍最多 500 万 USDT", limit(func(c *Command) { c.Qty = 100_001 }), "仓位超过杠杆上限"},
		{"6. 保证金：0.5 BTC 要 1,250", limit(func(c *Command) { c.Qty = 500 }), "可用余额不够"},
		{"先查价格带再查只减仓", limit(func(c *Command) { c.Price, c.ReduceOnly = 525_001, true }), "价格超出价格带"},
		{"先查杠杆上限再查保证金", limit(func(c *Command) { c.Qty = 200_000 }), "仓位超过杠杆上限"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := h.stateWithoutSeq()
			wantRejected(t, h.apply(c.cmd), c.reason)
			if h.stateWithoutSeq() != before {
				t.Error("被拒绝的订单改变了状态")
			}
		})
	}
}

// 2. 第一次 CmdMarkPrice 之前不能下单。
func TestRule12_NeedsMarkPrice(t *testing.T) {
	h := newHarness(t)
	h.deposit(alice, 1_000*USDT)
	wantRejected(t, h.limit(alice, BTC, buy, btcPx(50_000), 10), "还没有标记价格")
	wantRejected(t, h.market(alice, BTC, buy, 10), "还没有标记价格")
	h.mark(BTC, btcPx(50_000))
	h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 10))
	wantRejected(t, h.limit(alice, ETH, buy, ethPx(3_000), 10), "还没有标记价格") // ETH 还没有
}

// 3. 价格带：标记价格 × (1 ± 5%)，两头往里取到 tick。标记价格 50,000.3 时是 [47,500.3, 52,500.3]：
// 50,000.3 × 0.95 = 47,500.285 向上取整，× 1.05 = 52,500.315 向下取整。
func TestRule12_PriceBandEdges(t *testing.T) {
	h := newHarness(t)
	h.deposit(alice, 10_000*USDT)
	h.mark(BTC, 500_003)
	h.ok(h.limit(alice, BTC, buy, 525_003, 10, matching.IOC))
	wantRejected(t, h.limit(alice, BTC, buy, 525_004, 10, matching.IOC), "价格超出价格带")
	h.ok(h.limit(alice, BTC, sell, 475_003, 10, matching.IOC))
	wantRejected(t, h.limit(alice, BTC, sell, 475_002, 10, matching.IOC), "价格超出价格带")
}

// 市价单转成 IOC 限价单：买单价格 = 标记价格 × 1.05 向下取到 tick，卖单 = 标记价格 × 0.95 向上取到 tick。
func TestRule12_MarketOrderBecomesProtectedIOC(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 10_000*USDT)
	h.mark(BTC, btcPx(51_000))
	h.ok(h.limit(mm, BTC, sell, btcPx(52_000), 100))
	h.ok(h.limit(mm, BTC, sell, btcPx(52_600), 100)) // 标记价格回到 50,000.3 以后，在保护价 52,500.3 外面
	h.mark(BTC, 500_003)

	res := h.ok(h.market(alice, BTC, buy, 200))
	acc := eventsOf(res, EvOrderAccepted)[0]
	want(t, "保护价", acc.Price, 525_003)
	want(t, "TIF", acc.TIF, matching.IOC)
	want(t, "订单类型", acc.OrderType, matching.Market)
	want(t, "状态", res.Status, StatusCanceled) // 只成交了保护价以内的 0.1，剩下的撤掉
	want(t, "成交数量", res.FilledQty, 100)
	want(t, "挂单保证金", h.e.Account(alice).OrderMargin, 0)

	res = h.ok(h.market(alice, BTC, sell, 10)) // 簿上没有买单：接受，然后整单撤掉
	want(t, "卖单保护价", eventsOf(res, EvOrderAccepted)[0].Price, 475_003)
	want(t, "状态", res.Status, StatusCanceled)
	want(t, "成交数量", res.FilledQty, 0)
}

// 4. 只减仓单：必须有反方向的仓位，数量 ≤ |Size| − 同方向的挂单（只减仓的和普通的，见规则 13 的测试为什么要扣普通的）。
func TestRule12_ReduceOnlyChecks(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.open(alice, BTC, buy, btcPx(50_000), 100) // 多 0.1

	wantRejected(t, h.reduceOnly(alice, BTC, buy, btcPx(49_000), 10), "只减仓单没有可以减的仓位") // 同方向
	h.ok(h.reduceOnly(alice, BTC, sell, btcPx(51_000), 60))
	wantRejected(t, h.reduceOnly(alice, BTC, sell, btcPx(51_000), 41), "只减仓单数量超过可减的数量")
	h.ok(h.reduceOnly(alice, BTC, sell, btcPx(51_000), 30))
	h.ok(h.limit(alice, BTC, sell, btcPx(52_000), 5)) // 普通卖单也会减仓，占掉 0.005 的额度
	wantRejected(t, h.reduceOnly(alice, BTC, sell, btcPx(51_000), 6), "只减仓单数量超过可减的数量")
	h.ok(h.reduceOnly(alice, BTC, sell, btcPx(51_000), 5))
	// 只有普通卖单占保证金：0.005 × 52,000 = 260 USDT，20 倍是 13，maker 手续费 0.052
	want(t, "挂单保证金", h.e.Account(alice).OrderMargin, 13_052_000)
}

// 5. 杠杆上限：假设所有买单都成交、或者所有卖单都成交（含本单），仓位绝对值较大的那个按本单价格算。
// BTC 100 倍时上限 25 万 USDT。
func TestRule12_LeverageCapWorstCase(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 10_000*USDT)
	h.ok(h.setLeverage(alice, BTC, 100))

	h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 5_000, matching.IOC)) // 5 BTC × 50,000 = 25 万，正好
	wantRejected(t, h.limit(alice, BTC, buy, btcPx(50_000), 5_001, matching.IOC), "仓位超过杠杆上限")

	h.ok(h.limit(alice, BTC, buy, btcPx(49_000), 4_000)) // 挂着 4 BTC 的买单
	wantRejected(t, h.limit(alice, BTC, buy, btcPx(50_000), 1_001, matching.IOC), "仓位超过杠杆上限")
	h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 1_000, matching.IOC)) // 4 + 1 = 5 BTC
	// 卖单：所有卖单都成交是 −9 BTC，比所有买单都成交的 4 BTC 大
	wantRejected(t, h.limit(alice, BTC, sell, btcPx(50_000), 9_000, matching.IOC), "仓位超过杠杆上限")
	h.ok(h.limit(alice, BTC, sell, btcPx(50_000), 5_000, matching.IOC))

	h.ok(h.limit(mm, BTC, sell, btcPx(49_000), 4_000)) // 让买单成交：alice 多 4 BTC
	want(t, "仓位", h.pos(alice, BTC).Size, 4_000)
	// 改杠杆也要满足上限：125 倍最多 5 万，放不下按标记价格 20 万的仓位
	wantRejected(t, h.setLeverage(alice, BTC, 125), "杠杆超过仓位允许的上限")
}

// 6. 下单成本不能超过可用余额，正好相等可以。
func TestRule12_MarginCheck(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 251*USDT)
	h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 100)) // 挂在簿上：IM 250 + maker 手续费 1，正好 251
	wantRejected(t, h.limit(alice, BTC, buy, btcPx(50_000), 1), "可用余额不够")
	wantRejected(t, h.market(alice, BTC, sell, 1), "可用余额不够") // 卖单也要保证金：不和仓位、反向挂单抵消
}

// 规则 12.6 的例子：下单成本 = 初始保证金 + 开仓亏损 + 手续费。标记价格 50,000.0，alice 充值 400、125 倍，
// 簿上只有 bob 的卖单 0.9 BTC @ 52,500.0：用 52,500.0 买 0.9，初始保证金 378 + 开仓亏损 2,250 + 手续费 23.625 > 400，拒绝。
// 不算开仓亏损的话这单能成交，成交后权益 −1,873，下一次标记价格时保险基金要赔 1,882.62，bob 拿走浮盈。
func TestRule12_OrderCostIncludesOpenLoss(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 400*USDT)
	h.deposit(bob, 10_000*USDT)
	h.ok(h.setLeverage(alice, BTC, 125))
	h.ok(h.limit(bob, BTC, sell, btcPx(52_500), 900))
	before := h.stateWithoutSeq()
	wantRejected(t, h.limit(alice, BTC, buy, btcPx(52_500), 900), "可用余额不够")
	wantRejected(t, h.market(alice, BTC, buy, 900), "可用余额不够") // 保护价 52,500.0，同样吃到 bob 的单
	if h.stateWithoutSeq() != before {
		t.Error("被拒绝的单改变了状态")
	}

	// 簿上换成 1 BTC @ 50,000.0：同一张单只吃这一档，初始保证金 360、开仓亏损 0、手续费 22.5，下单成本 382.5，通过
	h2 := newMarket(t)
	h2.deposit(alice, 400*USDT)
	h2.ok(h2.setLeverage(alice, BTC, 125))
	h2.ok(h2.limit(mm, BTC, sell, btcPx(50_000), 1_000))
	res := h2.ok(h2.limit(alice, BTC, buy, btcPx(52_500), 900))
	want(t, "全部成交", res.Status, StatusFilled)
	res = h2.ok(h2.market(alice, BTC, buy, 1)) // 市价单也只按吃到的那一档算
	want(t, "市价单成交", res.FilledQty, 1)
}

// 卖单也算开仓亏损（标记价格以下卖出），逐档按成交价算：簿上买单 0.1 @ 49,000.0、0.1 @ 48,000.0，
// alice 20 倍用 47,500.0 卖 0.2：第一档 IM 245 + 亏损 100 + 手续费 2.45，第二档 IM 240 + 亏损 200 + 手续费 2.4，合计 789.85。
// 刚好 789.85 能下，少 1e-6 就不行。
func TestRule12_OrderCostWalksTheBook(t *testing.T) {
	setup := func(deposit int64) *harness {
		h := newMarket(t)
		h.deposit(alice, deposit)
		h.ok(h.limit(mm, BTC, buy, btcPx(49_000), 100))
		h.ok(h.limit(mm, BTC, buy, btcPx(48_000), 100))
		return h
	}
	wantRejected(t, setup(789_850_000-1).limit(alice, BTC, sell, btcPx(47_500), 200), "可用余额不够")
	h := setup(789_850_000)
	want(t, "成交", h.ok(h.limit(alice, BTC, sell, btcPx(47_500), 200)).FilledQty, 200)
}

// IOC 和市价单吃不完的部分会被撤掉，不算进下单成本；GTC 吃不完的要挂单，要算。
// 簿上只有卖单 0.1 BTC @ 50,000.0，alice 20 倍买 1 BTC：吃到的 0.1 是 IM 250 + 亏损 0 + taker 手续费 2.5 = 252.5。
// 充值正好 252.5：IOC 和市价单都能下、成交 0.1；GTC 剩下的 0.9 还要 IM 2,250 + maker 手续费 9，拒绝。
func TestRule12_OrderCostIgnoresIOCRemainder(t *testing.T) {
	setup := func() *harness {
		h := newMarket(t)
		h.deposit(alice, 252_500_000)
		h.ok(h.limit(mm, BTC, sell, btcPx(50_000), 100))
		return h
	}
	h := setup()
	want(t, "IOC 成交", h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 1_000, matching.IOC)).FilledQty, 100)
	want(t, "钱包", h.wallet(alice), 250*USDT)
	h = setup()
	want(t, "市价单成交", h.ok(h.market(alice, BTC, buy, 1_000)).FilledQty, 100)
	h = setup()
	wantRejected(t, h.limit(alice, BTC, buy, btcPx(50_000), 1_000), "可用余额不够")
}

// 挂在簿上的单按规则 9 冻结开仓亏损和 maker 手续费：亏损价差按下单时的标记价格记在订单上，之后标记价格变了也不重算。
// 标记价格 50,000.0，挂 0.1 BTC 买单 @ 51,000.0（簿上没有卖单，不会成交）：IM 255 + 亏损 100 + 手续费 1.02 = 356.02。
func TestRule9_RestingOrderReservesOpenLoss(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	res := h.ok(h.limit(alice, BTC, buy, btcPx(51_000), 100))
	o, _ := h.e.Order(res.OrderID)
	want(t, "亏损价差", o.OpenLossPrice, btcPx(1_000))
	want(t, "挂单保证金", o.Margin, 356_020_000)

	h.mark(BTC, btcPx(50_500)) // 标记价格变了，冻结的不变
	want(t, "标记价格变了以后", h.e.Account(alice).OrderMargin, 356_020_000)

	h.ok(h.limit(mm, BTC, sell, btcPx(51_000), 40)) // 成交 0.04，剩 0.06：IM 153 + 亏损 60 + 手续费 0.612
	o, _ = h.e.Order(res.OrderID)
	want(t, "部分成交以后", o.Margin, 213_612_000)
}

// 设计.md 规则 12.6 逐仓卖单的例子：标记价格 50,000.0，alice 逐仓 20 倍，簿上有买单 0.042 BTC @ 50,000.0，
// 她用 47,500.0 卖 0.042。成交价 50,000.0：要转进逐仓仓位 105，手续费 1.05，下单成本 106.05。
// 充值 100 时拒绝（以前按挂单价只算 99.75，能下，钱包变成 −6.05）；充值 106.05 时能下，钱包正好剩 0。
func TestRule12_OrderCostIncludesFeeAndFillPrice(t *testing.T) {
	setup := func(deposit int64) *harness {
		h := newMarket(t)
		h.deposit(alice, deposit)
		h.ok(h.setMode(alice, BTC, Isolated))
		h.ok(h.limit(mm, BTC, buy, btcPx(50_000), 42))
		return h
	}
	wantRejected(t, setup(100*USDT).limit(alice, BTC, sell, btcPx(47_500), 42), "可用余额不够")
	wantRejected(t, setup(106_050_000-1).limit(alice, BTC, sell, btcPx(47_500), 42), "可用余额不够")

	h := setup(106_050_000)
	h.ok(h.limit(alice, BTC, sell, btcPx(47_500), 42))
	want(t, "逐仓保证金", h.pos(alice, BTC).IsolatedMargin, 105*USDT)
	want(t, "钱包", h.wallet(alice), 0)
}

// 挂单以后作为 maker 成交：冻结的是 maker 手续费，成交时扣的也是 maker 手续费，钱包不会变负。
// alice 逐仓 20 倍挂 0.1 BTC 买单 @ 50,000.0：IM 250 + 手续费 1 = 251，正好充值 251；做市商卖给她以后钱包正好是 0。
func TestRule9_RestingOrderReservesMakerFee(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 251*USDT)
	h.ok(h.setMode(alice, BTC, Isolated))
	h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 100))
	want(t, "可用余额", h.e.Account(alice).Available, 0)
	h.ok(h.limit(mm, BTC, sell, btcPx(50_000), 100))
	want(t, "逐仓保证金", h.pos(alice, BTC).IsolatedMargin, 250*USDT)
	want(t, "钱包", h.wallet(alice), 0)
}

// Post-only 会立即成交就拒绝，不会就挂单。
func TestRule12_PostOnly(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.ok(h.limit(mm, BTC, sell, btcPx(50_000), 10))
	before := h.stateWithoutSeq()
	wantRejected(t, h.limit(alice, BTC, buy, btcPx(50_000), 10, matching.PostOnly), "post-only 单会立即成交")
	if h.stateWithoutSeq() != before {
		t.Error("被拒绝的 post-only 单改变了状态")
	}
	res := h.ok(h.limit(alice, BTC, buy, btcPx(49_990), 10, matching.PostOnly))
	want(t, "状态", res.Status, StatusNew)
}

// ---------- 规则 13：成交以后 ----------

// IOC、FOK、市价单的剩余部分撤掉，挂单保证金释放。
func TestRule13_IOCAndFOKRemainderCanceled(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.ok(h.limit(mm, BTC, sell, btcPx(50_000), 100))

	res := h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 300, matching.IOC))
	want(t, "IOC 状态", res.Status, StatusCanceled)
	want(t, "IOC 成交", res.FilledQty, 100)
	want(t, "挂单保证金", h.e.Account(alice).OrderMargin, 0)

	h.ok(h.limit(mm, BTC, sell, btcPx(50_000), 100))
	res = h.ok(h.limit(alice, BTC, buy, btcPx(50_000), 200, matching.FOK))
	want(t, "FOK 状态", res.Status, StatusCanceled)
	want(t, "FOK 成交", res.FilledQty, 0)
	want(t, "仓位", h.pos(alice, BTC).Size, 100)
	if d, _ := h.e.Depth(BTC, 0); len(d.Asks) != 1 || d.Asks[0].Qty != 100 {
		t.Errorf("FOK 不成交时卖盘应该原样不动：%+v", d.Asks)
	}
}

// 仓位变小以后，同方向的只减仓挂单超出的部分从最新的单开始撤掉或减量。
func TestRule13_ReduceOnlyTrimmedNewestFirst(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 5_000*USDT)
	h.open(alice, BTC, buy, btcPx(50_000), 300) // 多 0.3
	a := h.ok(h.reduceOnly(alice, BTC, sell, btcPx(52_000), 100)).OrderID
	b := h.ok(h.reduceOnly(alice, BTC, sell, btcPx(52_500), 100)).OrderID
	c := h.ok(h.reduceOnly(alice, BTC, sell, btcPx(52_400), 100)).OrderID

	h.ok(h.limit(mm, BTC, buy, btcPx(50_000), 150))
	res := h.ok(h.market(alice, BTC, sell, 150)) // 普通市价卖单，仓位减到 0.15
	want(t, "仓位", h.pos(alice, BTC).Size, 150)

	// 只减仓单合计 0.3 > 0.15：最新的 c 整个撤掉，b 减量 0.05，a 不动
	var trimmed []Event
	for _, ev := range eventsOf(res, EvOrderDone) {
		if ev.Reason == CancelReduceOnly {
			trimmed = append(trimmed, ev)
		}
	}
	if len(trimmed) != 1 || trimmed[0].OrderID != c {
		t.Errorf("应该只撤掉最新的只减仓单 %d：%+v", c, trimmed)
	}
	reduced := eventsOf(res, EvOrderReduced)
	if len(reduced) != 1 || reduced[0].OrderID != b || reduced[0].Qty != 50 {
		t.Errorf("应该把只减仓单 %d 减到 0.05：%+v", b, reduced)
	}
	if o, ok := h.e.Order(a); !ok || o.Remaining != 100 {
		t.Errorf("最早的只减仓单 %d 不应该动：%+v", a, o)
	}
	if o, ok := h.e.Order(b); !ok || o.Remaining != 50 || o.Qty != 50 {
		t.Errorf("只减仓单 %d 应该剩 0.05：%+v", b, o)
	}
	if _, ok := h.e.Order(c); ok {
		t.Errorf("只减仓单 %d 应该撤掉了", c)
	}

	// 仓位平掉以后，所有只减仓单都撤掉
	h.ok(h.limit(mm, BTC, buy, btcPx(50_000), 150))
	h.ok(h.market(alice, BTC, sell, 150))
	if n := len(h.e.OpenOrders(alice)); n != 0 {
		t.Errorf("仓位平掉以后还有 %d 个挂单", n)
	}
}

// 为什么"还能减的量"要扣掉同方向的普通挂单：撮合一次把 taker 撮合完，引擎没法在中间插手。
// bob 多 0.5，挂着普通卖单 0.3 @ 50,100 和只减仓卖单 0.2 @ 50,200；alice 一个市价买单把两个都吃掉。
// 如果只减仓单可以挂 0.5（设计.md 原来的规则），先成交的普通卖单把仓位减到 0.2 以后，
// 只减仓单还会成交 0.5，bob 就被只减仓单变成了空 0.3。
func TestRule13_ReduceOnlyCapacityCountsNormalOrders(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 10_000*USDT)
	h.deposit(bob, 10_000*USDT)
	h.open(bob, BTC, buy, btcPx(50_000), 500)
	h.ok(h.limit(bob, BTC, sell, btcPx(50_100), 300))
	wantRejected(t, h.reduceOnly(bob, BTC, sell, btcPx(50_200), 201), "只减仓单数量超过可减的数量")
	h.ok(h.reduceOnly(bob, BTC, sell, btcPx(50_200), 200))
	h.ok(h.limit(mm, BTC, sell, btcPx(50_300), 100))

	h.ok(h.market(alice, BTC, buy, 600))
	want(t, "bob 的仓位", h.pos(bob, BTC).Size, 0) // 正好平掉，没有被只减仓单反向开仓
	want(t, "alice 的仓位", h.pos(alice, BTC).Size, 600)

	// 反过来：先挂只减仓单，再挂普通的同方向挂单，只减仓单被减量
	h.open(bob, BTC, buy, btcPx(50_000), 500)
	ro := h.ok(h.reduceOnly(bob, BTC, sell, btcPx(50_200), 500)).OrderID
	res := h.ok(h.limit(bob, BTC, sell, btcPx(50_100), 200))
	if r := eventsOf(res, EvOrderReduced); len(r) != 1 || r[0].OrderID != ro || r[0].Qty != 300 {
		t.Errorf("挂了普通卖单 0.2 以后，只减仓单应该减到 0.3：%+v", res.Events)
	}
}

// 同一个账户的买卖单相遇时，撤掉 taker 的剩余部分（迷你交易所撮合的自成交保护），之前和别人的成交保留。
func TestRule13_SelfTradePrevention(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.ok(h.limit(mm, BTC, sell, btcPx(50_050), 10))
	own := h.ok(h.limit(alice, BTC, sell, btcPx(50_100), 10)).OrderID

	res := h.ok(h.limit(alice, BTC, buy, btcPx(50_200), 50))
	want(t, "状态", res.Status, StatusCanceled)
	want(t, "成交", res.FilledQty, 10) // 只和 mm 成交了
	want(t, "撤销原因", res.CancelReason, CancelSelfTrade)
	if o, ok := h.e.Order(own); !ok || o.Remaining != 10 {
		t.Errorf("自己的挂单应该原样不动：%+v", o)
	}
	want(t, "挂单保证金只剩卖单的", h.e.Account(alice).OrderMargin, initialMargin(5_010*USDT/10, 20)+fee(5_010*USDT/10, 20_000))
}

// 撤单：只能撤自己的单，别人的单也回答"订单不存在"。
func TestCancelOrder(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	id := h.ok(h.limit(alice, BTC, buy, btcPx(49_000), 10)).OrderID
	wantRejected(t, h.cancel(bob, id), "订单不存在")
	wantRejected(t, h.cancel(alice, 12345), "订单不存在")
	res := h.ok(h.cancel(alice, id))
	want(t, "状态", res.Status, StatusCanceled)
	wantRejected(t, h.cancel(alice, id), "订单不存在")
}
