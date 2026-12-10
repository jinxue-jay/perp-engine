package engine

import (
	"slices"
	"testing"

	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// 强平测试大多从设计.md 的例子出发：充值 1,000 USDT，20 倍全仓，以 50,000.0 买 0.1 BTC，钱包剩 997.5。
// 破产价格 (5,000 − 997.5) ÷ 0.1 = 40,025.0，强平价格 4,002.5 ÷ (0.1 × 0.996) ≈ 40,185.7。
func exampleAccount(t *testing.T) *harness {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.open(alice, BTC, buy, btcPx(50_000), 100)
	return h
}

// ---------- 规则 15：什么时候查 ----------

// 同一次检查里有多个要强平的账户时，按账户 ID 从小到大处理。
func TestRule15_LiquidatesInAccountIDOrder(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.deposit(bob, 1_000*USDT)
	h.open(bob, BTC, buy, btcPx(50_000), 100) // bob 先开仓
	h.open(alice, BTC, buy, btcPx(50_000), 100)

	res := h.mark(BTC, btcPx(40_000))
	liq := eventsOf(res, EvLiquidation)
	if len(liq) != 2 || liq[0].UserID != alice || liq[1].UserID != bob {
		t.Fatalf("应该先强平 alice（ID 1）再强平 bob（ID 2）：%+v", liq)
	}
}

// 每次标记价格更新都检查所有有仓位的账户，不只是这个交易对的：carol 全仓 100 倍多 BTC 和 ETH，
// 用只减仓单在低价把 BTC 平掉，亏掉的钱让 ETH 仓位不健康了；下一条 BTC 的标记价格就会把她的 ETH 仓位强平。
// （以前的写法是用 100 倍在保护价以内高价买进，规则 12.6 算了开仓亏损以后这种单下不进来了。）
func TestRule15_ChecksAllAccountsNotOnlyThisSymbol(t *testing.T) {
	h := newMarket(t)
	h.deposit(carol, 90*USDT)
	h.ok(h.setLeverage(carol, BTC, 100))
	h.ok(h.setLeverage(carol, ETH, 100))
	h.open(carol, BTC, buy, btcPx(50_000), 100) // 0.1 BTC，手续费 2.5
	h.open(carol, ETH, buy, ethPx(3_000), 100)  // 1 ETH，手续费 1.5，ETH 的 MM = 15
	want(t, "钱包", h.wallet(carol), 86*USDT)

	// 用只减仓市价单在 49,200.0 平掉 BTC：亏 80，手续费 2.46，钱包剩 3.54 < ETH 的 MM 15。成交不触发检查
	h.ok(h.limit(mm, BTC, buy, btcPx(49_200), 100))
	h.ok(h.apply(Command{Type: CmdPlaceOrder, UserID: carol, Symbol: BTC, Side: sell, OrderType: matching.Market,
		Qty: 100, ReduceOnly: true}))
	want(t, "权益", h.e.Account(carol).Equity, 3_540_000)

	res := h.mark(BTC, btcPx(50_000))
	if liq := eventsOf(res, EvLiquidation); len(liq) != 1 || liq[0].UserID != carol {
		t.Fatalf("BTC 的标记价格更新也应该强平 carol 的 ETH 仓位：%+v", res.Events)
	}
	want(t, "ETH 仓位", h.pos(carol, ETH).Size, 0)
}

// bankruptAccount 造一个穿仓的账户：alice 50 倍多 0.2 BTC，在只有一个低价买单的盘口里用只减仓市价单自己平仓，
// 亏损超过了权益。返回时 alice 没有仓位、钱包 −169.77，还挂着一个小买单（订单 ID 是第二个返回值），保险基金是 0，
// 还没有经过强平检查（穿仓要等下一次标记价格或资金费）。
func bankruptAccount(t *testing.T) (*harness, uint64) {
	h := newMarket(t)
	h.deposit(alice, 300*USDT)
	h.ok(h.setLeverage(alice, BTC, 50))
	h.open(alice, BTC, buy, btcPx(50_000), 200)                     // 名义价值 1 万，手续费 5，钱包 295
	own := h.ok(h.limit(alice, BTC, buy, btcPx(47_600), 1)).OrderID // 一个小挂单，穿仓时要撤掉
	h.mark(BTC, btcPx(49_000))                                      // 权益 95 > MM 39.2
	h.ok(h.limit(mm, BTC, buy, btcPx(47_700), 200))

	// 可用余额已经是负的，普通卖单要保证金，所以用只减仓单平仓。成交在 47,700：亏 460，手续费 4.77
	h.ok(h.apply(Command{Type: CmdPlaceOrder, UserID: alice, Symbol: BTC, Side: sell, OrderType: matching.Market,
		Qty: 200, ReduceOnly: true}))
	want(t, "仓位", h.pos(alice, BTC).Size, 0)
	want(t, "钱包", h.wallet(alice), 295*USDT-460*USDT-4_770_000)
	return h, own
}

// 穿仓：没有仓位、但钱包小于 0 的账户，先撤掉挂单，再由保险基金补到 0；不够就补一部分，并发出穿仓事件。
func TestRule15_BankruptcyCoveredByInsurance(t *testing.T) {
	h, own := bankruptAccount(t)
	h.fund(100 * USDT)
	res := h.mark(BTC, btcPx(49_000))
	b := eventsOf(res, EvBankruptcy)
	if len(b) != 1 || b[0].UserID != alice {
		t.Fatalf("应该有一个穿仓事件：%+v", res.Events)
	}
	want(t, "保险基金补", b[0].Amount, 100*USDT)
	want(t, "还没补上的", b[0].Deficit, 69_770_000)
	want(t, "钱包", h.wallet(alice), -69_770_000)
	want(t, "保险基金", h.e.InsuranceFund(), 0)
	if done := eventsOf(res, EvOrderDone); len(done) != 1 || done[0].OrderID != own || done[0].Reason != CancelBankruptcy {
		t.Errorf("穿仓的账户的挂单应该撤掉：%+v", done)
	}

	h.fund(500 * USDT) // 保险基金有钱了，下一次检查接着补
	res = h.mark(BTC, btcPx(49_000))
	want(t, "第二次补", eventsOf(res, EvBankruptcy)[0].Amount, 69_770_000)
	want(t, "钱包", h.wallet(alice), 0)
	want(t, "保险基金", h.e.InsuranceFund(), 430_230_000)
}

// 同一个缺口只发一次穿仓事件：保险基金没钱、用户也没充值时，之后的每次检查都不再重复发；
// 缺口变了（用户充值了一部分、保险基金补了一些）才再发，报的是新的缺口。
func TestRule15_BankruptcyEventOncePerDeficit(t *testing.T) {
	h, _ := bankruptAccount(t) // 保险基金是 0
	check := func(name string, res Result, amount, deficit int64) {
		t.Helper()
		b := eventsOf(res, EvBankruptcy)
		if len(b) != 1 || b[0].UserID != alice || b[0].Amount != amount || b[0].Deficit != deficit {
			t.Errorf("%s：穿仓事件应该是补 %d、还差 %d，实际 %+v", name, amount, deficit, b)
		}
	}
	quiet := func(name string, res Result) {
		t.Helper()
		if b := eventsOf(res, EvBankruptcy); len(b) != 0 {
			t.Errorf("%s：缺口没变，不应该再发穿仓事件：%+v", name, b)
		}
	}

	check("第一次发现", h.mark(BTC, btcPx(49_000)), 0, 169_770_000)
	quiet("再查一次", h.mark(BTC, btcPx(49_100)))
	quiet("资金费之后的检查", h.ok(h.funding(BTC, 10_000)))

	// "上次报过的缺口"也是状态：快照恢复以后哈希一样，恢复出来的引擎也不重复发
	r := h.clone()
	want(t, "快照恢复以后的哈希", r.e.StateHash(), h.e.StateHash())
	quiet("快照恢复以后再查", r.mark(BTC, btcPx(49_000)))

	h.deposit(alice, 69_770_000) // 充值一部分，缺口变成 100
	check("充值以后", h.mark(BTC, btcPx(49_000)), 0, 100*USDT)
	quiet("再查一次", h.mark(BTC, btcPx(49_000)))

	h.fund(30 * USDT)
	check("保险基金补了 30", h.mark(BTC, btcPx(49_000)), 30*USDT, 70*USDT)
	quiet("保险基金又没钱了", h.mark(BTC, btcPx(49_000)))

	h.fund(500 * USDT)
	check("补齐", h.mark(BTC, btcPx(49_000)), 70*USDT, 0)
	want(t, "钱包", h.wallet(alice), 0)
	quiet("补齐以后", h.mark(BTC, btcPx(49_000)))
}

// 用户自己充值把缺口补上以后，再穿仓就是新的缺口：哪怕金额和上次一模一样，也要发事件。
// alice 第一次穿仓 169.77、保险基金没钱；她自己充值 169.77 补上；然后照原样再来一遍，又穿仓 169.77。
func TestRule15_NewBankruptcyAfterRecoveryIsReported(t *testing.T) {
	h, _ := bankruptAccount(t)
	if b := eventsOf(h.mark(BTC, btcPx(49_000)), EvBankruptcy); len(b) != 1 || b[0].Deficit != 169_770_000 {
		t.Fatalf("第一次穿仓应该报 169.77：%+v", b)
	}
	h.deposit(alice, 169_770_000)
	h.mark(BTC, btcPx(49_000)) // 不欠钱了
	want(t, "钱包", h.wallet(alice), 0)

	// 照原样再来一遍：充值 300，标记价格回到 50,000 时 50 倍多 0.2 BTC @ 50,000，跌到 49,000，在 47,700 用只减仓单平掉
	// （要先回到 50,000：标记价格 49,000 时按 50,000 买，开仓亏损 200，下单成本 400 > 300，下不进来）
	h.deposit(alice, 300*USDT)
	h.mark(BTC, btcPx(50_000))
	h.open(alice, BTC, buy, btcPx(50_000), 200)
	h.mark(BTC, btcPx(49_000))
	h.ok(h.limit(mm, BTC, buy, btcPx(47_700), 200))
	h.ok(h.apply(Command{Type: CmdPlaceOrder, UserID: alice, Symbol: BTC, Side: sell, OrderType: matching.Market,
		Qty: 200, ReduceOnly: true}))
	want(t, "又穿仓了", h.wallet(alice), -169_770_000)
	if b := eventsOf(h.mark(BTC, btcPx(49_000)), EvBankruptcy); len(b) != 1 || b[0].Deficit != 169_770_000 {
		t.Errorf("新的缺口和上次一样大，也要发穿仓事件：%+v", b)
	}
}

// ---------- 规则 16：强平流程 ----------

// 第 1 步（全仓）：先撤掉这个账户所有的挂单，包括逐仓交易对的。撤单不改变权益和维持保证金，所以救不回来，强平继续。
// 必须撤：强平单以 alice 的名义下，簿上她自己的买单 47,600 比 mm 的 40,100 高，不撤的话强平单先撞上自己的挂单，
// 自成交保护会把强平单撤掉。
func TestRule16_Step1_CrossCancelsAllOrders(t *testing.T) {
	h := exampleAccount(t)
	own := h.ok(h.limit(alice, BTC, buy, btcPx(47_600), 10)).OrderID
	h.ok(h.setMode(alice, ETH, Isolated))
	ethOrder := h.ok(h.limit(alice, ETH, buy, ethPx(2_990), 10)).OrderID
	h.mark(BTC, btcPx(42_000))
	h.ok(h.limit(mm, BTC, buy, btcPx(40_100), 100))

	res := h.mark(BTC, 401_857)
	wantTypes := []EventType{EvMarkPrice, EvLiquidation, EvOrderDone, EvOrderDone, EvFullLiq, EvTrade, EvOrderDone, EvLiquidationDone}
	if got := typesOf(res); !slices.Equal(got, wantTypes) {
		t.Fatalf("事件顺序 = %v，应该是 %v", got, wantTypes)
	}
	done := eventsOf(res, EvOrderDone)
	if done[0].OrderID != own || done[1].OrderID != ethOrder || done[0].Reason != CancelLiquidation || done[1].Reason != CancelLiquidation {
		t.Errorf("应该先撤掉 alice 的两个挂单：%+v", done[:2])
	}
	tr := eventsOf(res, EvTrade)[0]
	want(t, "强平单的对手是 mm", tr.MakerUserID, mm)
	want(t, "成交价", tr.Price, btcPx(40_100))
	want(t, "挂单", len(h.e.OpenOrders(alice)), 0)
	want(t, "挂单保证金", h.e.Account(alice).OrderMargin, 0)
}

// 第 1 步（逐仓）和第 6 步：逐仓强平只撤这个交易对的挂单，只动这个仓位的逐仓保证金，不碰钱包；
// 平完剩下的逐仓保证金进保险基金。
// 逐仓 20 倍多 0.1 BTC：逐仓保证金 250，破产价格 (5,000 − 250) ÷ 0.1 = 47,500.0，强平价格 ≈ 47,690.7。
func TestRule16_IsolatedLiquidationLeavesWalletAlone(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 1_000*USDT)
	h.ok(h.setMode(alice, BTC, Isolated))
	h.open(alice, BTC, buy, btcPx(50_000), 100)
	btcOrder := h.ok(h.limit(alice, BTC, buy, btcPx(47_700), 1)).OrderID
	ethOrder := h.ok(h.limit(alice, ETH, buy, ethPx(2_990), 10)).OrderID // ETH 是全仓
	v := h.pos(alice, BTC)
	want(t, "破产价格", v.BankruptcyPrice, btcPx(47_500))
	want(t, "强平价格", v.LiquidationPrice, 476_907)
	h.mark(BTC, btcPx(48_000))
	h.ok(h.limit(mm, BTC, buy, btcPx(47_600), 100))
	wallet := h.wallet(alice)

	res := h.mark(BTC, 476_907) // 47,690.7
	liq := eventsOf(res, EvLiquidation)
	if len(liq) != 1 || liq[0].Mode != Isolated || liq[0].Symbol != BTC {
		t.Fatalf("应该逐仓强平 BTC：%+v", res.Events)
	}
	if done := eventsOf(res, EvOrderDone); len(done) < 1 || done[0].OrderID != btcOrder || done[0].Reason != CancelLiquidation {
		t.Errorf("应该撤掉 BTC 的挂单：%+v", done)
	}
	if _, ok := h.e.Order(ethOrder); !ok {
		t.Error("ETH 的挂单不应该被撤")
	}
	full := eventsOf(res, EvFullLiq)[0]
	want(t, "强平单价格", full.BankruptcyPrice, btcPx(47_500))
	want(t, "成交", full.FilledQty, 100)
	// 逐仓保证金 250 + 已实现盈亏 (4,760 − 5,000) = 10，进保险基金
	want(t, "清算费", eventsOf(res, EvLiquidationDone)[0].Amount, 10*USDT)
	want(t, "保险基金", h.e.InsuranceFund(), 10*USDT)
	want(t, "钱包不动", h.wallet(alice), wallet)
	v = h.pos(alice, BTC)
	want(t, "仓位", v.Size, 0)
	want(t, "逐仓保证金", v.IsolatedMargin, 0)
}

// 第 2 步：仓位在第 2 档或更高时，先减到上一档的上限，强平单价格用破产价格；减完健康了就停，剩下的保证金还是用户的。
// alice 50 倍多 2 BTC（名义价值 10 万，第 2 档），钱包 2,350。标记价格 49,000 时权益 350 ≤ MM 440。
// 减到 5 万 USDT 以内：49,000 × 1.020 = 49,980，所以卖 0.98 BTC。卖在 49,000，权益还是 350，
// 但仓位回到第 1 档，MM 只有 199.92，健康了。
func TestRule16_Step2_PartialLiquidationRestoresHealth(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 2_400*USDT)
	h.ok(h.setLeverage(alice, BTC, 50))
	h.open(alice, BTC, buy, btcPx(50_000), 2_000)
	want(t, "钱包", h.wallet(alice), 2_350*USDT)
	h.mark(BTC, btcPx(49_500)) // 权益 1,350 > MM 445
	h.ok(h.limit(mm, BTC, buy, btcPx(49_000), 1_000))

	res := h.mark(BTC, btcPx(49_000))
	part := eventsOf(res, EvPartialLiq)
	if len(part) != 1 {
		t.Fatalf("应该部分强平一次：%+v", res.Events)
	}
	want(t, "减仓数量", part[0].Qty, 980)
	want(t, "成交", part[0].FilledQty, 980)
	want(t, "破产价格", part[0].BankruptcyPrice, 488_250) // (100,000 − 2,350) ÷ 2 = 48,825.0
	done := eventsOf(res, EvLiquidationDone)[0]
	want(t, "结束原因", done.Reason, LiquidationRescued)
	want(t, "清算费", done.Amount, 0)
	if n := len(eventsOf(res, EvFullLiq)); n != 0 {
		t.Errorf("健康了就不应该全部强平")
	}

	v := h.pos(alice, BTC)
	want(t, "剩下的仓位", v.Size, 1_020)
	want(t, "剩下的成本", v.Cost, 51_000*USDT)
	want(t, "钱包（亏掉的 980 记进去，剩下的还是用户的）", h.wallet(alice), 1_370*USDT)
	a := h.e.Account(alice)
	want(t, "权益", a.Equity, 350*USDT)
	want(t, "MM", a.MaintMargin, 199_920_000)
	want(t, "保险基金", h.e.InsuranceFund(), 0)
}

// 第 2 步之后还不健康、已经在第 1 档：进入第 3 步全部强平。订单簿只剩 0.02 BTC，剩下的 1 BTC 由 ADL 减掉。
func TestRule16_Step2_PartialThenFull(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 2_230*USDT)
	h.ok(h.setLeverage(alice, BTC, 50))
	h.open(alice, BTC, buy, btcPx(50_000), 2_000) // 钱包 2,180
	h.mark(BTC, btcPx(49_500))
	h.ok(h.limit(mm, BTC, buy, btcPx(49_000), 1_000))

	res := h.mark(BTC, btcPx(49_000)) // 权益 180 ≤ 440；减到 1.02 BTC 以后权益 180 ≤ 199.92
	wantTypes := []EventType{EvMarkPrice, EvLiquidation, EvPartialLiq, EvTrade, EvFullLiq, EvTrade, EvOrderDone, EvADL, EvLiquidationDone}
	if got := typesOf(res); !slices.Equal(got, wantTypes) {
		t.Fatalf("事件顺序 = %v，应该是 %v", got, wantTypes)
	}
	full := eventsOf(res, EvFullLiq)[0]
	want(t, "全部强平的数量", full.Qty, 1_020)
	want(t, "订单簿接住的", full.FilledQty, 20)
	want(t, "破产价格", full.BankruptcyPrice, 488_236) // (51,000 − 1,200) ÷ 1.02 = 48,823.53，向上取整
	adl := eventsOf(res, EvADL)[0]
	want(t, "ADL 的对手", adl.Counterparty, mm)
	want(t, "ADL 数量", adl.Qty, 1_000)
	want(t, "ADL 价格（重新算的破产价格）", adl.Price, 488_200)
	want(t, "仓位", h.pos(alice, BTC).Size, 0)
	want(t, "钱包", h.wallet(alice), 0)
}

// 第 2 步（逐仓）：部分强平的已实现盈亏留在逐仓保证金里，剩下的保证金跟着剩下的仓位，还是用户的。
func TestRule16_Step2_IsolatedPartialKeepsMargin(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 2_100*USDT)
	h.ok(h.setMode(alice, BTC, Isolated))
	h.ok(h.setLeverage(alice, BTC, 50))
	h.open(alice, BTC, buy, btcPx(50_000), 2_000) // 逐仓 2,000，钱包 50
	h.mark(BTC, btcPx(49_500))
	h.ok(h.limit(mm, BTC, buy, btcPx(49_200), 1_000))

	res := h.mark(BTC, btcPx(49_200)) // 逐仓权益 400 ≤ MM 442
	part := eventsOf(res, EvPartialLiq)[0]
	want(t, "减仓数量", part.Qty, 984) // 49,200 × 1.016 = 49,987.2 ≤ 5 万
	want(t, "成交", part.FilledQty, 984)
	want(t, "结束原因", eventsOf(res, EvLiquidationDone)[0].Reason, LiquidationRescued)
	v := h.pos(alice, BTC)
	want(t, "剩下的仓位", v.Size, 1_016)
	want(t, "逐仓保证金（2,000 − 787.2）", v.IsolatedMargin, 1_212_800_000)
	want(t, "钱包不动", h.wallet(alice), 50*USDT)
}

// 第 2 步：全仓账户有多个仓位时，每次处理第 2 档或更高的仓位里维持保证金最大的那个。
// alice 的 BTC 跌了，但 ETH 仓位的维持保证金更大（570 > 232），先减 ETH。
func TestRule16_Step2_PicksLargestMaintMargin(t *testing.T) {
	h := newMarket(t)
	h.deposit(alice, 3_500*USDT)
	h.ok(h.setLeverage(alice, BTC, 50))
	h.ok(h.setLeverage(alice, ETH, 50))
	h.open(alice, BTC, buy, btcPx(50_000), 1_200) // 6 万 USDT，第 2 档
	h.open(alice, ETH, buy, ethPx(3_000), 3_000)  // 30 ETH，9 万 USDT，第 2 档
	h.ok(h.limit(mm, ETH, buy, ethPx(2_990), 100))

	res := h.mark(BTC, btcPx(47_000))
	part := eventsOf(res, EvPartialLiq)
	if len(part) == 0 || part[0].Symbol != ETH {
		t.Fatalf("应该先部分强平维持保证金最大的 ETH：%+v", part)
	}
	want(t, "订单簿接不住", part[0].FilledQty, 0)
	full := eventsOf(res, EvFullLiq)
	if len(full) != 2 || full[0].Symbol != ETH || full[1].Symbol != BTC {
		t.Errorf("全部强平也是维持保证金大的先平：%+v", full)
	}
	a := h.e.Account(alice)
	if len(a.Positions) != 0 || a.Wallet != 0 {
		t.Errorf("全部强平以后应该没有仓位、钱包清零（剩下的进保险基金）：%+v", a)
	}
}

// 第 3 步和第 6 步：全部强平的 IOC 单价格 = 破产价格 40,025.0，在 40,100 成交，比破产价格好的 7.5 USDT
// 最后留在钱包里，转进保险基金。强平单不收手续费，maker 照常付。
func TestRule16_Step3_SurplusGoesToInsurance(t *testing.T) {
	h := exampleAccount(t)
	v := h.pos(alice, BTC)
	want(t, "破产价格", v.BankruptcyPrice, 400_250)  // 40,025.0
	want(t, "强平价格", v.LiquidationPrice, 401_857) // 40,185.7
	h.mark(BTC, btcPx(40_500))
	h.ok(h.limit(mm, BTC, buy, btcPx(40_100), 100))
	fees := h.e.FeeBalance()

	res := h.mark(BTC, 401_857)
	full := eventsOf(res, EvFullLiq)[0]
	want(t, "强平单价格", full.Price, 400_250)
	want(t, "数量", full.Qty, 100)
	want(t, "成交", full.FilledQty, 100)
	tr := eventsOf(res, EvTrade)[0]
	want(t, "强平成交", tr.Liquidation, true)
	want(t, "成交价", tr.Price, btcPx(40_100))
	want(t, "强平单不收手续费", tr.TakerFee, 0)
	want(t, "maker 照常付", tr.MakerFee, 802_000) // 4,010 × 0.02%
	want(t, "手续费账户", h.e.FeeBalance()-fees, 802_000)
	done := eventsOf(res, EvLiquidationDone)[0]
	want(t, "结束原因", done.Reason, LiquidationClosed)
	want(t, "清算费 (40,100 − 40,025) × 0.1", done.Amount, 7_500_000)
	want(t, "保险基金", h.e.InsuranceFund(), 7_500_000)
	want(t, "钱包", h.wallet(alice), 0)
	if s, ok := h.e.LastTradePrice(BTC); !ok || s != btcPx(40_100) {
		t.Errorf("强平成交也更新最新成交价：%d", s)
	}
}

// 第 4 步：暴跌跳空到破产价格以下，订单簿在 BP 接不住。保险基金 1,000，价格放宽到
// BP − floor(1,000 ÷ (0.1 × …)) = 40,025.0 − 10,000.0 = 30,025.0，在 39,500 成交，
// 差额 (40,025 − 39,500) × 0.1 = 52.5 由保险基金补给 alice，钱包正好归零。
func TestRule16_Step4_InsuranceCoversGap(t *testing.T) {
	h := exampleAccount(t)
	h.fund(1_000 * USDT)
	h.mark(BTC, btcPx(41_500))
	h.ok(h.limit(mm, BTC, buy, btcPx(39_500), 100))

	res := h.mark(BTC, btcPx(39_000))
	want(t, "第 3 步没有成交", eventsOf(res, EvFullLiq)[0].FilledQty, 0)
	pay := eventsOf(res, EvInsurancePayout)
	if len(pay) != 1 {
		t.Fatalf("应该有保险基金接手：%+v", res.Events)
	}
	want(t, "放宽后的价格", pay[0].Price, 300_250)
	want(t, "破产价格", pay[0].BankruptcyPrice, 400_250)
	want(t, "成交", pay[0].FilledQty, 100)
	want(t, "保险基金赔付", pay[0].Amount, 52_500_000)
	want(t, "成交事件里的赔付", eventsOf(res, EvTrade)[0].Amount, 52_500_000)
	want(t, "保险基金", h.e.InsuranceFund(), 947_500_000)
	want(t, "钱包", h.wallet(alice), 0)
	if n := len(eventsOf(res, EvADL)); n != 0 {
		t.Errorf("保险基金接住了，不应该 ADL")
	}
}

// 第 4、5 步：保险基金只有 10 USDT，价格只能放宽 100 USDT（到 39,925.0）：0.05 在 39,950 成交、补 3.75；
// 剩下的 0.05 按破产价格 ADL。补贴让剩下部分的破产价格不变，还是 40,025.0。
func TestRule16_Step5_ADLWhenInsuranceRunsOut(t *testing.T) {
	h := exampleAccount(t)
	h.fund(10 * USDT)
	h.mark(BTC, btcPx(41_500))
	h.ok(h.limit(mm, BTC, buy, btcPx(39_950), 50))
	h.ok(h.limit(mm, BTC, buy, btcPx(39_500), 50))

	res := h.mark(BTC, btcPx(39_000))
	pay := eventsOf(res, EvInsurancePayout)[0]
	want(t, "放宽后的价格", pay.Price, 399_250)
	want(t, "成交", pay.FilledQty, 50)
	want(t, "赔付", pay.Amount, 3_750_000)
	adl := eventsOf(res, EvADL)
	if len(adl) != 1 {
		t.Fatalf("剩下的应该 ADL：%+v", res.Events)
	}
	want(t, "ADL 对手", adl[0].Counterparty, mm)
	want(t, "ADL 数量", adl[0].Qty, 50)
	want(t, "ADL 价格还是原来的破产价格", adl[0].Price, 400_250)
	want(t, "保险基金", h.e.InsuranceFund(), 6_250_000)
	want(t, "钱包", h.wallet(alice), 0)
}

// 第 5 步：ADL 按排名减反方向的仓位。分数：uPnL > 0 时 = 盈利率 × 有效杠杆，否则 = 盈利率 ÷ 有效杠杆；
// 分数高的先减，一样时账户 ID 小的先减。ADL 不经过订单簿，不收手续费，被减仓的账户清理只减仓挂单。
//
// 标记价格 47,500 时 victim（多 0.2）破产，破产价格 47,700.0，订单簿空、保险基金是 0，全部 ADL：
//
//	top        空 0.1 @ 50,000，钱包 999：    盈利率 5% × 有效杠杆 4,750 ÷ 1,249 ≈ 0.190
//	tieLow     空 0.05 @ 50,000，钱包 4,999.5：5% × 2,375 ÷ 5,124.5 ≈ 0.0232
//	tieHigh    空 0.1 @ 50,000，钱包 9,999：   5% × 4,750 ÷ 10,249 ≈ 0.0232（和 tieLow 正好相等）
//	shortLoss  空 0.1 @ 47,000：亏 50，分数为负，排最后
//
// 顺序是 top、tieLow（ID 2）、tieHigh（ID 3）、shortLoss：victim 的 0.2 被 top 减 0.1、tieLow 0.05、tieHigh 0.05。
func TestRule16_Step5_ADLRanking(t *testing.T) {
	const (
		shortLoss uint64 = 1
		tieLow    uint64 = 2
		tieHigh   uint64 = 3
		top       uint64 = 4
		victim    uint64 = 5
		buyer     uint64 = 6
	)
	h := newMarket(t)
	h.deposit(top, 1_000*USDT)
	h.deposit(tieHigh, 10_000*USDT)
	h.deposit(tieLow, 5_000*USDT)
	h.deposit(shortLoss, 10_000*USDT)
	h.deposit(victim, 465*USDT)
	h.deposit(buyer, 100_000*USDT)
	h.ok(h.setLeverage(victim, BTC, 25))

	h.ok(h.limit(top, BTC, sell, btcPx(50_000), 100))
	h.ok(h.limit(tieHigh, BTC, sell, btcPx(50_000), 100))
	h.ok(h.limit(victim, BTC, buy, btcPx(50_000), 200)) // victim 多 0.2，钱包 460，破产价格 47,700.0
	h.ok(h.limit(tieLow, BTC, sell, btcPx(50_000), 50))
	h.ok(h.limit(buyer, BTC, buy, btcPx(50_000), 50))
	h.mark(BTC, btcPx(48_000)) // victim 权益 60 > MM 38.4
	h.ok(h.limit(shortLoss, BTC, sell, btcPx(47_000), 100))
	h.ok(h.limit(buyer, BTC, buy, btcPx(47_000), 100))
	ro := h.ok(h.reduceOnly(tieHigh, BTC, buy, btcPx(46_000), 100)).OrderID // 只减仓买单，ADL 以后要减量

	var ranked []uint64
	for _, ent := range h.e.ADLRanking(BTC, sell) {
		ranked = append(ranked, ent.UserID)
	}
	if !slices.Equal(ranked, []uint64{top, tieLow, tieHigh, shortLoss}) {
		t.Errorf("48,000 时空仓的 ADL 排名 = %v", ranked)
	}

	fees := h.e.FeeBalance()
	last, _ := h.e.LastTradePrice(BTC)
	res := h.mark(BTC, btcPx(47_500))
	adl := eventsOf(res, EvADL)
	type hit struct {
		user uint64
		qty  int64
		rank int
	}
	var got []hit
	for _, ev := range adl {
		got = append(got, hit{ev.Counterparty, ev.Qty, ev.Rank})
		want(t, "ADL 价格", ev.Price, 477_000)
	}
	if !slices.Equal(got, []hit{{top, 100, 1}, {tieLow, 50, 2}, {tieHigh, 50, 3}}) {
		t.Fatalf("ADL 顺序 = %+v", got)
	}
	// 事件里带着排名分数（× 1e8）：top 约 0.19，两个平局的正好相等
	if adl[0].Score <= adl[1].Score || adl[1].Score != adl[2].Score || adl[2].Score <= 0 {
		t.Errorf("ADL 分数不对：%d、%d、%d", adl[0].Score, adl[1].Score, adl[2].Score)
	}
	want(t, "top 的分数（250 × 4,750 ÷ (5,000 × 1,249) 向下取整）", adl[0].Score, 19_015_212)
	want(t, "ADL 不收手续费", h.e.FeeBalance(), fees)
	if l, _ := h.e.LastTradePrice(BTC); l != last {
		t.Errorf("ADL 不经过订单簿，不应该改最新成交价")
	}
	want(t, "shortLoss 不动", h.pos(shortLoss, BTC).Size, -100)
	want(t, "tieHigh 剩下", h.pos(tieHigh, BTC).Size, -50)
	want(t, "top 平掉", h.pos(top, BTC).Size, 0)
	want(t, "top 按 47,700 平仓赚 230", h.wallet(top), 999*USDT+230*USDT)
	want(t, "victim 钱包", h.wallet(victim), 0)
	if o, ok := h.e.Order(ro); !ok || o.Remaining != 50 {
		t.Errorf("tieHigh 的只减仓单应该减到 0.05：%+v", o)
	}
}

// ---------- 规则 17：强平价格 ----------

// 例子：标记价格 40,185.8 时还健康，40,185.7 时要强平（规则 7 的测试真的走了一遍），显示的强平价格是 40,185.7。
// 这里用快照复制引擎，试探强平价格两边的标记价格，验证显示的值正好是边界。
func TestRule17_LiquidationPriceIsTheBoundary(t *testing.T) {
	type side struct {
		name   string
		build  func(t *testing.T) *harness
		liq    int64
		safety int64 // 离强平价格一个 tick、还健康的价格
	}
	cases := []side{
		{"全仓多仓（设计.md 的例子）", exampleAccount, 401_857, 401_858},
		{"逐仓多仓", func(t *testing.T) *harness {
			h := newMarket(t)
			h.deposit(alice, 1_000*USDT)
			h.ok(h.setMode(alice, BTC, Isolated))
			h.open(alice, BTC, buy, btcPx(50_000), 100)
			return h
		}, 476_907, 476_908}, // (5,000 − 250) ÷ (0.1 × 0.996) = 47,690.76
		{"逐仓空仓", func(t *testing.T) *harness {
			h := newMarket(t)
			h.deposit(alice, 1_000*USDT)
			h.ok(h.setMode(alice, BTC, Isolated))
			h.open(alice, BTC, sell, btcPx(50_000), 100)
			return h
		}, 522_909, 522_908}, // (5,000 + 250) ÷ (0.1 × 1.004) = 52,290.84，空仓向上取整
		{"全仓多仓，还有一个 ETH 空仓", func(t *testing.T) *harness {
			h := newMarket(t)
			h.deposit(alice, 2_000*USDT)
			h.open(alice, BTC, buy, btcPx(50_000), 100)
			h.open(alice, ETH, sell, ethPx(3_000), 100)
			return h
		}, 303_112, 303_113}, // K = 1,996 + 0 − 15，(5,000 − 1,981) ÷ (0.1 × 0.996) = 30,311.24
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := c.build(t)
			want(t, "显示的强平价格", h.pos(alice, BTC).LiquidationPrice, c.liq)
			if res := h.clone().mark(BTC, c.safety); len(eventsOf(res, EvLiquidation)) != 0 {
				t.Errorf("标记价格 %d 时不应该强平", c.safety)
			}
			if res := h.clone().mark(BTC, c.liq); len(eventsOf(res, EvLiquidation)) != 1 {
				t.Errorf("标记价格 %d 时应该强平", c.liq)
			}
		})
	}
}

// ---------- 规则 18：保险基金 ----------

// 注资计入充值总额；收入是清算费和资金费的舍入差额，支出是第 4 步的赔付和穿仓补贴（见上面的测试）；不能小于 0。
func TestRule18_FundInsurance(t *testing.T) {
	h := newHarness(t)
	h.fund(1_000 * USDT)
	want(t, "保险基金", h.e.InsuranceFund(), 1_000*USDT)
	deposited, _ := h.e.Totals()
	want(t, "计入充值总额", deposited, 1_000*USDT)
	wantRejected(t, h.apply(Command{Type: CmdFundInsurance, Amount: 0}), "金额不合法")
	res := h.apply(Command{Type: CmdFundInsurance, Amount: 5 * USDT})
	if ev := eventsOf(res, EvInsurance); len(ev) != 1 || ev[0].Insurance != 1_005*USDT || ev[0].Amount != 5*USDT {
		t.Errorf("保险基金余额变化事件不对：%+v", res.Events)
	}
}
