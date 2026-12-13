package main

// 变异表。编号：
//   - R 舍入方向、P 公式、S 漏了一步、C 条件写错、B 穿仓事件和 ADL 事件、D 资金费只结算一次（引擎，最早的 51 个）
//   - N 下单成本、F 资金费率上限（引擎，2026-12-10 加的 26 个；F7、F8 在价格包里）
//   - X 价格包（28 个）
//
// 引擎实现.md 第 6 节、价格与资金费率.md 第 8 节的表就是这里的说明。
// 改代码以后某条"无法埋入"（要替换的文字找不到了），就照着新代码改这里的 old/new。

const (
	order   = "engine/order.go"
	margin  = "engine/margin.go"
	liq     = "engine/liquidation.go"
	funding = "engine/funding.go"
	engine  = "engine/engine.go"
	snap    = "engine/snapshot.go"
	types   = "engine/types.go"
	pIndex  = "price/index.go"
	pMark   = "price/mark.go"
	pFund   = "price/funding.go"
	pFeed   = "price/feed.go"
	pPrice  = "price/price.go"
)

func one(id, name, file, old, new string) mutant {
	return mutant{id: id, name: name, edits: []edit{{file, old, new}}}
}

const (
	fillCostExpr    = "initialMargin(n, leverage) + m.notional(lossGap(side, p, m.mark), q) + fee(n, feeRate)"
	orderMarginExpr = "initialMargin(n, leverage) + m.notional(o.OpenLossPrice, o.Remaining) + fee(n, m.cfg.MakerFeeRate)"
	lossGapBody     = "if side == matching.Buy {\n\t\treturn max(0, p-mark)\n\t}\n\treturn max(0, mark-p)"
	capExpr         = "fixed.MulDiv(imr-t.MMR, 3, 4, fixed.Floor)"
	capCheck        = "abs(cmd.FundingRate) > m.cfg.FundingRateCap()"
	reportCond      = "if rest := deficit - pay; pay > 0 || rest != a.reportedDeficit {"
)

var mutants = []mutant{
	// ---------- 引擎：舍入方向（9 个） ----------
	one("R1", "手续费向下取整", margin, "return fixed.MulDiv(notional, rate, RateScale, fixed.Ceil)", "return fixed.MulDiv(notional, rate, RateScale, fixed.Floor)"),
	one("R2", "MM 向下取整", margin, "fixed.MulDiv(notional, t.MMR, RateScale, fixed.Ceil) - t.Cum", "fixed.MulDiv(notional, t.MMR, RateScale, fixed.Floor) - t.Cum"),
	one("R3", "IM 向下取整", margin, "fixed.MulDiv(notional, 1, leverage, fixed.Ceil)", "fixed.MulDiv(notional, 1, leverage, fixed.Floor)"),
	one("R4", "移除成本向上取整", order, "removed = fixed.MulDiv(p.cost, c, size, fixed.Floor)", "removed = fixed.MulDiv(p.cost, c, size, fixed.Ceil)"),
	one("R5", "退回逐仓保证金向上取整", order, "back = fixed.MulDiv(p.isoMargin, c, size, fixed.Floor)", "back = fixed.MulDiv(p.isoMargin, c, size, fixed.Ceil)"),
	one("R6", "资金费付款方向下取整", funding, "amount = -fixed.MulDiv(n, rate, RateScale, fixed.Ceil)", "amount = -fixed.MulDiv(n, rate, RateScale, fixed.Floor)"),
	one("R7", "多仓破产价格向下取整", margin, "bp = fixed.Div(p.cost-k, den, fixed.Ceil)", "bp = fixed.Div(p.cost-k, den, fixed.Floor)"),
	one("R8", "多仓强平价格向上取整", margin, "price = fixed.Div(x, den, fixed.Floor)", "price = fixed.Div(x, den, fixed.Ceil)"),
	one("R9", "价格带下限向下取整", margin, "lo = fixed.MulDiv(m.mark, RateScale-m.cfg.PriceBand, RateScale, fixed.Ceil)", "lo = fixed.MulDiv(m.mark, RateScale-m.cfg.PriceBand, RateScale, fixed.Floor)"),

	// ---------- 引擎：公式（6 个） ----------
	one("P1", "多仓破产价格用 Cost + K", margin, "bp = fixed.Div(p.cost-k, den, fixed.Ceil)", "bp = fixed.Div(p.cost+k, den, fixed.Ceil)"),
	one("P2", "全仓破产价格漏了其他仓位的 uPnL", margin, "\t\tk += e.markets[sym].upnl(q)\n", "\t\t_ = e.markets[sym].upnl(q)\n"),
	one("P3", "ADL 分数里有效杠杆写反", liq, "adlScore{num: bigMul(upnl, notional), den: bigMul(cost, equity)}", "adlScore{num: bigMul(upnl, equity), den: bigMul(cost, notional)}"),
	one("P4", "部分强平减到本档上限", liq, "m.cfg.Tiers[t-1].MaxNotional", "m.cfg.Tiers[t].MaxNotional"),
	one("P5", "保险基金放宽方向反了", liq,
		"price := min(bp+off, MaxPrice)\n\t\t\tif side == matching.Sell {\n\t\t\t\tprice = max(bp-off, 1)",
		"price := max(bp-off, 1)\n\t\t\tif side == matching.Sell {\n\t\t\t\tprice = min(bp+off, MaxPrice)"),
	one("P6", "市价买单保护价方向反了", margin, "RateScale+m.cfg.MarketSlippage, RateScale, fixed.Floor", "RateScale-m.cfg.MarketSlippage, RateScale, fixed.Floor"),

	// ---------- 引擎：漏了一步（12 个） ----------
	one("S1", "保险基金赔付没扣", liq, "\t\t\t\te.insurance -= payout\n", ""),
	one("S2", "全仓清算费没进保险基金", liq, "e.addWallet(a, -fee)\n\te.insurance += fee\n", "e.addWallet(a, -fee)\n"),
	one("S3", "逐仓清算费没进保险基金", liq, "fee := max(rest, 0)\n\te.insurance += fee\n", "fee := max(rest, 0)\n"),
	one("S4", "资金费差额没进保险基金", funding, "e.insurance += paid - received", "_ = paid - received"),
	one("S5", "全仓强平前没撤单", liq, "\te.cancelOrders(a, \"\", CancelLiquidation)\n", ""),
	one("S6", "强平检查只查一遍", liq, "if !acted {\n\t\t\tbreak\n\t\t}", "_ = acted\n\t\tbreak"),
	one("S7", "下单成交后只减仓单没清理", order, "e.trimReduceOnly(m, touched...)\n}", "_ = touched\n}"),
	one("S8", "ADL 对手方的只减仓单没清理", liq, "\t\te.trimReduceOnly(m, b)\n", ""),
	one("S9", "成交后挂单保证金没释放", order, "\te.setOrderMargin(a, o, m.orderMargin(o, a.view(o.Symbol).leverage))\n}", "}"),
	one("S10", "逐仓开仓没转保证金", order, "p.isoMargin += im\n\t\te.addWallet(a, -im)", "_ = im"),
	one("S11", "追加逐仓保证金不查可用余额", engine, "if e.available(a)-cmd.Amount < 0 {", "if false {"),
	one("S12", "下单不查保证金", order, "if margin > e.available(a) {", "if false {"),

	// ---------- 引擎：条件写错（13 个） ----------
	one("C1", "ADL 排序反了", liq, "cmp.Or(y.score.cmp(x.score),", "cmp.Or(x.score.cmp(y.score),"),
	one("C2", "ADL 同分时 ID 反了", liq, "cmp.Compare(x.UserID, y.UserID))", "cmp.Compare(y.UserID, x.UserID))"),
	one("C3", "全仓健康判断用 ≥", margin, "a.wallet+c.upnl > c.mm", "a.wallet+c.upnl >= c.mm"),
	one("C4", "逐仓健康判断用 ≥", margin, "return e.isolatedEquity(p) > m.maintMargin(", "return e.isolatedEquity(p) >= m.maintMargin("),
	one("C5", "杠杆上限选错档", margin, "if t.MaxLeverage >= lev {", "if t.MaxLeverage > lev {"),
	one("C6", "价格带只查下限", order, "lo, hi := m.priceBand(); price < lo || price > hi {", "lo, _ := m.priceBand(); price < lo {"),
	one("C7", "可用余额没扣挂单保证金", margin, "return a.wallet + c.upnl - c.im - a.orderMargin", "return a.wallet + c.upnl - c.im"),
	one("C8", "可提金额算进浮盈", margin, "a.wallet + min(0, c.upnl)", "a.wallet + c.upnl"),
	one("C9", "穿仓补贴不看保险基金余额", liq, "pay := min(deficit, e.insurance)", "pay := deficit"),
	one("C10", "逐仓强平按普通减仓退保证金", order,
		"case kind == fillLiquidation && p.mode == Isolated:\n\t\tp.isoMargin += realized\n\tcase kind == fillLiquidation:",
		"case kind == fillLiquidation && p.mode == Cross:"),
	one("C11", "强平单多收 taker 手续费", liq,
		"e.applyFill(a, m, side, tr.Price, tr.Qty, fillLiquidation)\n",
		"e.applyFill(a, m, side, tr.Price, tr.Qty, fillLiquidation)\n\t\te.payFee(a, fee(m.notional(tr.Price, tr.Qty), m.cfg.TakerFeeRate))\n"),
	one("C12", "只减仓下单检查没扣同方向普通挂单", order, "if cmd.Qty > abs(p.size)-normal-ro {", "if cmd.Qty > abs(p.size)-0*normal-ro {"),
	one("C13", "只减仓清理没扣同方向普通挂单", order, "capacity = max(0, abs(size)-normal)", "capacity = max(0, abs(size)-0*normal)"),

	// ---------- 引擎：穿仓事件去重、ADL 事件（8 个） ----------
	one("B1", "穿仓事件每次都发", liq, reportCond, "if rest := deficit - pay; true {"),
	one("B2", "没赔钱时不发穿仓事件", liq, reportCond, "if rest := deficit - pay; pay > 0 {"),
	one("B3", "缺口变小了不发", liq, reportCond, "if rest := deficit - pay; pay > 0 || rest > a.reportedDeficit {"),
	one("B4", "没记下报过的缺口", liq, "\t\t\ta.reportedDeficit = rest\n", ""),
	one("B5", "不欠钱了没清零", liq, "a.reportedDeficit = 0 //", "_ = 0 //"),
	one("B6", "快照没恢复上次报的缺口", snap,
		"a.wallet, a.orderMargin, a.reportedDeficit = as.Wallet, as.OrderMargin, as.ReportedDeficit",
		"a.wallet, a.orderMargin = as.Wallet, as.OrderMargin"),
	one("B7", "ADL 名次从 0 开始", liq, "Rank: i + 1,", "Rank: i,"),
	one("B8", "ADL 事件没带分数", liq, "Rank: i + 1, Score: c.Score})", "Rank: i + 1})"),

	// ---------- 引擎：同一期的资金费只结算一次（3 个） ----------
	one("D1", "时间相同的结算放过去", funding, "case cmd.Time <= m.fundingTime:", "case cmd.Time < m.fundingTime:"),
	one("D2", "不检查重复结算", funding, "case cmd.Time <= m.fundingTime:", "case false && cmd.Time <= m.fundingTime:"),
	one("D3", "快照没恢复上次结算时间", snap, "m.fundingRate, m.fundingTime = ms.FundingRate, ms.FundingTime", "m.fundingRate = ms.FundingRate"),

	// ---------- 引擎：下单成本（17 个） ----------
	one("N1", "吃单成本漏开仓亏损", order, fillCostExpr, "initialMargin(n, leverage) + fee(n, feeRate)"),
	one("N2", "吃单成本漏手续费", order, fillCostExpr, "initialMargin(n, leverage) + m.notional(lossGap(side, p, m.mark), q)"),
	one("N3", "立即成交部分按 maker 费率", order, "m.fillCost(side, l.Price, q, leverage, m.cfg.TakerFeeRate)", "m.fillCost(side, l.Price, q, leverage, m.cfg.MakerFeeRate)"),
	one("N4", "挂单部分按 taker 费率", order, "m.fillCost(side, price, rest, leverage, m.cfg.MakerFeeRate)", "m.fillCost(side, price, rest, leverage, m.cfg.TakerFeeRate)"),
	one("N5", "吃单按挂单价算、不按档位价", order, "m.fillCost(side, l.Price, q,", "m.fillCost(side, price, q,"),
	one("N6", "IOC/FOK/市价吃不完的也算", order, "rest > 0 && (tif == matching.GTC || tif == matching.PostOnly)", "rest > 0"),
	one("N7", "不看限价一路吃下去", order, "if rest == 0 || (side == matching.Buy && l.Price > price) || (side == matching.Sell && l.Price < price) {", "if rest == 0 {"),
	one("N8", "卖单不看限价", order, " || (side == matching.Sell && l.Price < price) {", " {"),
	one("N9", "每档按整档数量算、不取 min", order, "q := min(rest, l.Qty)", "q := l.Qty"),
	one("N10", "亏损价差买单方向反了", order, lossGapBody, "if side == matching.Buy {\n\t\treturn max(0, mark-p)\n\t}\n\treturn max(0, mark-p)"),
	one("N11", "亏损价差不取 max(0)（拿浮盈抵成本）", order, lossGapBody, "if side == matching.Buy {\n\t\treturn p - mark\n\t}\n\treturn mark - p"),
	one("N12", "挂单保证金漏开仓亏损", order, orderMarginExpr, "initialMargin(n, leverage) + fee(n, m.cfg.MakerFeeRate)"),
	one("N13", "挂单保证金漏 maker 手续费", order, orderMarginExpr, "initialMargin(n, leverage) + m.notional(o.OpenLossPrice, o.Remaining)"),
	one("N14", "下单时没记亏损价差", order, "o.OpenLossPrice = lossGap(o.Side, price, m.mark)", "o.OpenLossPrice = 0"),
	one("N15", "挂单亏损按当前标记价格重算", order, "m.notional(o.OpenLossPrice, o.Remaining)", "m.notional(lossGap(o.Side, o.Price, m.mark), o.Remaining)"),
	one("N16", "快照不保存亏损价差", types, "`json:\"open_loss_price,omitempty\"`", "`json:\"-\"`"),
	one("N17", "下单只按挂单价查 IM", order, "margin = m.orderCost(cmd.Side, price, cmd.Qty, tif, p.leverage)", "margin = initialMargin(m.notional(price, cmd.Qty), p.leverage)"),

	// ---------- 资金费率上限（引擎 9 个 + 价格包 2 个） ----------
	one("F1", "上限取 1/2 不是 3/4", types, capExpr, "fixed.MulDiv(imr-t.MMR, 1, 2, fixed.Floor)"),
	one("F2", "上限没减 MMR", types, capExpr, "fixed.MulDiv(imr, 3, 4, fixed.Floor)"),
	one("F3", "上限用最后一档", types, "t := c.Tiers[0]", "t := c.Tiers[len(c.Tiers)-1]"),
	one("F4", "正好等于上限也拒绝", funding, capCheck, "abs(cmd.FundingRate) >= m.cfg.FundingRateCap()"),
	one("F5", "负费率不查上限", funding, capCheck, "cmd.FundingRate > m.cfg.FundingRateCap()"),
	one("F6", "引擎还用旧的统一 0.75%", funding, capCheck, "abs(cmd.FundingRate) > 750_000"),
	one("F7", "价格包还用旧的统一 0.75%", pFund, "return clamp(rate, -cap, cap)", "return clamp(rate, -750_000, 750_000)"),
	one("F8", "价格包不检查上限 > 0", pFund, "\tmustPositive(\"资金费率上限\", cap)\n", ""),
	one("F9", "配置校验不检查上限 > 0", types, "if c.FundingRateCap() <= 0 {", "if false {"),
	one("F10", "1/最大杠杆向上取整", types, "fixed.Div(RateScale, t.MaxLeverage, fixed.Floor)", "fixed.Div(RateScale, t.MaxLeverage, fixed.Ceil)"),
	one("F11", "乘 3/4 向上取整", types, capExpr, "fixed.MulDiv(imr-t.MMR, 3, 4, fixed.Ceil)"),

	// ---------- 价格包（28 个） ----------
	one("X1", "偶数个时中位数取中间偏下的那个", pIndex, "return s[mid-1] + s[mid]", "return 2 * s[mid-1]"),
	one("X2", "取中位数前忘了排序", pIndex, "\ts := slices.Clone(prices)\n\tslices.Sort(s)\n", "\ts := slices.Clone(prices)\n"),
	mutant{id: "X3", name: "忽略权重，简单平均", edits: []edit{
		{pIndex, "sum = add(sum, fixed.Mul(r.Price, r.Weight))", "sum = add(sum, r.Price)"},
		{pIndex, "weights = add(weights, r.Weight)", "weights = add(weights, 1)"},
	}},
	one("X4", "正好 10 秒也算过期", pIndex, "now-q.Time > StaleAfter", "now-q.Time >= StaleAfter"),
	one("X5", "过期的报价也参与中位数", pIndex, "r.Verdict = Stale\n", "r.Verdict = Stale\n\t\t\tfresh = append(fresh, q.Price)\n"),
	one("X6", "正好偏离 5% 也丢", pIndex, "r.Deviation > MaxDeviation", "r.Deviation >= MaxDeviation"),
	one("X7", "偏离率向下取整", pIndex, "fixed.RateScale, m2, fixed.Ceil)", "fixed.RateScale, m2, fixed.Floor)"),
	one("X8", "偏离按报价算，不按中位数算", pIndex, "fixed.RateScale, m2, fixed.Ceil)", "fixed.RateScale, 2*r.Price, fixed.Ceil)"),
	one("X9", "只剩 1 个来源也更新", pIndex, "if kept < MinSources {", "if kept < 1 {"),
	one("X10", "指数加权平均向下取整", pIndex, "fixed.Div(sum, weights, fixed.Round)", "fixed.Div(sum, weights, fixed.Floor)"),
	one("X11", "标记价格取平均数，不取中位数", pPrice, "return s[1]", "return (a + b + c) / 3"),
	one("X12", "P1 用距离上次结算的时间", pMark, "t := NextFundingTime(in.Now) - in.Now", "t := in.Now - (NextFundingTime(in.Now) - FundingInterval)"),
	one("X13", "P1 里费率的符号反了", pMark, "den+fixed.Mul(in.LastFundingRate, t)", "den-fixed.Mul(in.LastFundingRate, t)"),
	one("X14", "没有成交时 P3 没用指数", pMark, "\t\tp3 = in.Index\n", "\t\tp3 = 0\n"),
	one("X15", "盘口缺一边也采样基差", pMark, "if !okBid || !okAsk {", "if !okBid && !okAsk {"),
	one("X16", "基差窗口多留一个", pMark, "if len(b.twice) == BasisWindow {", "if len(b.twice) == BasisWindow+1 {"),
	one("X17", "基差每个采样先取整", pMark, "bestBid+bestAsk-2*index", "(bestBid+bestAsk)/2*2-2*index"),
	one("X18", "卖盘深度不够那一项没算 0", pFund, "if okAsk {", "if true {"),
	one("X19", "溢价向下取整", pFund, "fixed.MulDiv(above-below, fixed.RateScale, index, fixed.Round)", "fixed.MulDiv(above-below, fixed.RateScale, index, fixed.Floor)"),
	one("X20", "clamp 方向反了（平均溢价 − 利率）", pFund, "clamp(InterestRate-avgPremium,", "clamp(avgPremium-InterestRate,"),
	one("X21", "资金费率没有上下限", pFund, "return clamp(rate, -cap, cap)", "return rate"),
	one("X22", "加权平均的权重顺序反了（越早越重）", pFund, "w := int64(i + 1)", "w := int64(len(samples) - i)"),
	one("X23", "结算以后没清空", pFund, "\tf.samples = f.samples[:0]\n", ""),
	one("X24", "正好在结算时刻，下次结算时间返回自己", pFund, "fixed.Div(now, FundingInterval, fixed.Floor)", "fixed.Div(now-1, FundingInterval, fixed.Floor)"),
	one("X25", "模拟行情源没用种子", pFeed, "rand.NewSource(cfg.Seed)", "rand.NewSource(1)"),
	one("X26", "停更的来源不抽噪声，打乱别的来源", pFeed,
		"noise := f.uniform(s.Noise) // 停更的来源也抽，见 Feed 的注释\n\t\tif f.halted(s.Name, now) {\n\t\t\tcontinue\n\t\t}",
		"if f.halted(s.Name, now) {\n\t\t\tcontinue\n\t\t}\n\t\tnoise := f.uniform(s.Noise)"),
	one("X27", "离谱报价没加上", pFeed, "p = scale(p, e.Change)", "_ = e.Change"),
	one("X28", "暴跌不是线性的，最后一下跳过去", pFeed, "change = fixed.MulDiv(e.Change, now-e.At, e.Duration, fixed.Round)", "change = 0"),
}
