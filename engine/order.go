package engine

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// ---------- 下单（规则 12）----------

// placeOrder 按规则 12 的顺序检查，任何一项不通过就拒绝、状态不变；通过以后占用挂单保证金（规则 9），
// 交给撮合，逐笔结算成交（规则 3–5、8），最后清理超出仓位的只减仓挂单（规则 13）。
func (e *Engine) placeOrder(cmd Command, res *Result) {
	m := e.markets[cmd.Symbol]
	// 12.1 参数
	if reason := validateOrder(cmd, m); reason != "" {
		e.reject(cmd, res, reason)
		return
	}
	// 12.2 第一次 CmdMarkPrice 之前不能下单：保证金、价格带都要用标记价格
	if m.mark == 0 {
		e.reject(cmd, res, "还没有标记价格")
		return
	}
	// 市价单转成带保护价的 IOC 限价单，保护价本来就在价格带里；12.3 限价单检查价格带
	price, tif := cmd.Price, cmd.TIF
	if cmd.OrderType == matching.Market {
		price, tif = m.protectionPrice(cmd.Side), matching.IOC
	} else if lo, hi := m.priceBand(); price < lo || price > hi {
		e.reject(cmd, res, "价格超出价格带")
		return
	}

	sym := m.cfg.Name
	a := e.accounts[cmd.UserID] // 可能是 nil：还没有这个账户。检查都通过了才建
	p := a.view(sym)
	margin := int64(0)
	if cmd.ReduceOnly {
		// 12.4 只减仓：必须有反方向的仓位，数量不超过还能减的量。
		// 还能减的量 = |Size| − 同方向的普通挂单 − 同方向已有的只减仓挂单（为什么要扣普通挂单，见 trimReduceOnly）
		normal, ro := a.resting(sym, cmd.Side)
		if !reduces(p.size, cmd.Side) {
			e.reject(cmd, res, "只减仓单没有可以减的仓位")
			return
		}
		if cmd.Qty > abs(p.size)-normal-ro {
			e.reject(cmd, res, "只减仓单数量超过可减的数量")
			return
		}
	} else {
		// 12.5 杠杆上限：假设所有买单都成交、或者所有卖单都成交（含这一单），仓位绝对值较大的那个按本单价格算
		buys, _ := a.resting(sym, matching.Buy)
		sells, _ := a.resting(sym, matching.Sell)
		if cmd.Side == matching.Buy {
			buys += cmd.Qty
		} else {
			sells += cmd.Qty
		}
		worst := worstPosition(p.size, buys, sells)
		if worst > MaxQty {
			e.reject(cmd, res, "仓位超过数量上限")
			return
		}
		if m.notional(price, worst) > m.leverageCap(p.leverage) {
			e.reject(cmd, res, "仓位超过杠杆上限")
			return
		}
		// 12.6 下单成本（初始保证金 + 开仓亏损 + 手续费，在订单簿上演一遍算出来）不能超过可用余额
		margin = m.orderCost(cmd.Side, price, cmd.Qty, tif, p.leverage)
		if margin > e.available(a) {
			e.reject(cmd, res, "可用余额不够")
			return
		}
	}
	// Post-only 会立即成交就整单拒绝。撮合层也会拒绝，但要在占用保证金之前判断，状态才不会变
	if tif == matching.PostOnly && wouldTake(m.book, cmd.Side, price) {
		e.reject(cmd, res, "post-only 单会立即成交")
		return
	}

	a = e.account(cmd.UserID)
	o := &OpenOrder{ID: e.newOrderID(), UserID: a.id, Symbol: sym, Side: cmd.Side, Type: cmd.OrderType, TIF: tif,
		Price: price, Qty: cmd.Qty, Remaining: cmd.Qty, ReduceOnly: cmd.ReduceOnly, Time: cmd.Time}
	if !o.ReduceOnly {
		o.OpenLossPrice = lossGap(o.Side, price, m.mark)
	}
	e.setOrderMargin(a, o, margin)
	e.emit(Event{Type: EvOrderAccepted, UserID: a.id, Symbol: sym, OrderID: o.ID, Side: o.Side, OrderType: o.Type,
		TIF: tif, Price: price, Qty: o.Qty, ReduceOnly: o.ReduceOnly})

	r, err := m.book.Place(matching.Order{ID: o.ID, UserID: a.id, Side: o.Side, Type: matching.Limit, TIF: tif,
		Price: price, Qty: o.Qty})
	if err != nil {
		panic(fmt.Sprintf("engine: 下单前已经检查过，撮合却拒绝了订单 %d：%v", o.ID, err))
	}
	touched := []*account{a}
	for _, tr := range r.Trades {
		touched = append(touched, e.settleTrade(m, a, o, tr))
	}

	// 规则 13：GTC、Post-only 没成交完的部分挂在簿上；IOC、FOK、市价单的剩余部分撤掉；
	// 撞上自己的挂单时撮合层已经按自成交保护撤掉了剩余部分
	res.OrderID, res.FilledQty = o.ID, r.FilledQty
	switch r.Status {
	case matching.New, matching.PartiallyFilled:
		e.orders[o.ID] = o
		a.orders[o.ID] = o
		res.Status = StatusNew
		if r.FilledQty > 0 {
			res.Status = StatusPartiallyFilled
		}
	default:
		e.setOrderMargin(a, o, 0) // 剩下的挂单保证金全部释放；全部成交时这里已经是 0
		res.Status = StatusCanceled
		if r.FilledQty == o.Qty {
			res.Status = StatusFilled
		}
		if r.SelfTradePrevented {
			res.CancelReason = CancelSelfTrade
		}
		e.emit(doneEvent(o, res.Status, res.CancelReason))
	}
	e.trimReduceOnly(m, touched...)
}

// validateOrder 是规则 12.1：交易对存在；方向、类型、TIF 合法；数量 > 0（数量本来就以步长为单位，
// 天然是步长的整数倍）；限价单价格 > 0。不支持迷你交易所的止损限价单。
func validateOrder(cmd Command, m *market) string {
	switch {
	case cmd.UserID == 0:
		return "账户 ID 不能是 0"
	case m == nil:
		return "交易对不存在"
	case cmd.Side != matching.Buy && cmd.Side != matching.Sell:
		return "方向不合法"
	case cmd.OrderType == matching.StopLimit:
		return "不支持止损限价单"
	case cmd.OrderType != matching.Limit && cmd.OrderType != matching.Market:
		return "订单类型不合法"
	case cmd.Qty <= 0 || cmd.Qty > MaxQty:
		return "数量不合法"
	case cmd.OrderType == matching.Market:
		return ""
	case cmd.Price <= 0 || cmd.Price > MaxPrice:
		return "价格不合法"
	case cmd.TIF != matching.GTC && cmd.TIF != matching.IOC && cmd.TIF != matching.FOK && cmd.TIF != matching.PostOnly:
		return "TIF 不合法"
	}
	return ""
}

// ---------- 撤单 ----------

func (e *Engine) cancelOrder(cmd Command, res *Result) {
	o := e.orders[cmd.OrderID]
	if o == nil || o.UserID != cmd.UserID {
		e.reject(cmd, res, "订单不存在") // 别人的订单也回答"不存在"，不泄露订单是否存在
		return
	}
	e.cancel(e.accounts[o.UserID], e.markets[o.Symbol], o, "")
	res.OrderID, res.Status, res.FilledQty = o.ID, StatusCanceled, o.Qty-o.Remaining
	// 撤单只会让只减仓单能减的量变多，不用清理
}

// cancel 从订单簿撤掉一个挂单，释放挂单保证金，发出 order_done。
func (e *Engine) cancel(a *account, m *market, o *OpenOrder, reason string) {
	remaining, err := m.book.Cancel(o.ID)
	if err != nil || remaining != o.Remaining {
		panic(fmt.Sprintf("engine: 订单 %d 在订单表和订单簿里对不上（%v）", o.ID, err))
	}
	e.setOrderMargin(a, o, 0)
	delete(e.orders, o.ID)
	delete(a.orders, o.ID)
	e.emit(doneEvent(o, StatusCanceled, reason))
}

// cancelOrders 撤掉账户在某个交易对（symbol 为空表示所有交易对）的全部挂单，按订单 ID 顺序。
func (e *Engine) cancelOrders(a *account, symbol, reason string) {
	for _, o := range e.ordersOf(a, symbol) {
		e.cancel(a, e.markets[o.Symbol], o, reason)
	}
}

// ---------- 成交结算（规则 3、4、5、8、9）----------

// settleTrade 结算普通订单（taker）的一笔成交：双方按规则 3 更新仓位，各付各的手续费（规则 5），
// 挂单保证金随成交释放（规则 9）。返回 maker 的账户。
func (e *Engine) settleTrade(m *market, ta *account, taker *OpenOrder, tr matching.Trade) *account {
	maker, ma := e.makerOf(tr)
	takerFee := fee(m.notional(tr.Price, tr.Qty), m.cfg.TakerFeeRate)
	e.applyFill(ta, m, taker.Side, tr.Price, tr.Qty, fillNormal)
	e.payFee(ta, takerFee)
	e.fillOrder(ta, m, taker, tr.Qty)
	makerFee := e.fillMaker(m, ma, maker, tr)
	m.lastTrade = tr.Price
	e.emit(Event{Type: EvTrade, Symbol: m.cfg.Name, Price: tr.Price, Qty: tr.Qty,
		TakerOrderID: taker.ID, TakerUserID: ta.id, MakerOrderID: maker.ID, MakerUserID: ma.id,
		TakerSide: taker.Side, TakerFee: takerFee, MakerFee: makerFee})
	e.finishMaker(ma, maker)
	return ma
}

// makerOf 找到成交里 maker 的订单和账户。
func (e *Engine) makerOf(tr matching.Trade) (*OpenOrder, *account) {
	o := e.orders[tr.MakerOrderID]
	if o == nil {
		panic(fmt.Sprintf("engine: 成交的 maker 订单 %d 不在订单表里", tr.MakerOrderID))
	}
	return o, e.accounts[o.UserID]
}

// fillMaker 结算成交里 maker 的一方：更新仓位、付 maker 手续费、按剩余数量重算挂单保证金。返回手续费。
// 强平单的对手方也是这样结算：强平单不收手续费，maker 照常付（规则 5）。
func (e *Engine) fillMaker(m *market, ma *account, maker *OpenOrder, tr matching.Trade) int64 {
	f := fee(m.notional(tr.Price, tr.Qty), m.cfg.MakerFeeRate)
	e.applyFill(ma, m, maker.Side, tr.Price, tr.Qty, fillNormal)
	e.payFee(ma, f)
	e.fillOrder(ma, m, maker, tr.Qty)
	return f
}

// finishMaker 在 maker 全部成交时把它从订单表里删掉，发出 order_done。要在成交事件之后调用。
func (e *Engine) finishMaker(ma *account, maker *OpenOrder) {
	if maker.Remaining > 0 {
		return
	}
	if maker.Margin != 0 {
		panic(fmt.Sprintf("engine: 订单 %d 全部成交后还占着保证金 %d", maker.ID, maker.Margin))
	}
	delete(e.orders, maker.ID)
	delete(ma.orders, maker.ID)
	e.emit(doneEvent(maker, StatusFilled, ""))
}

// fillOrder 记下订单成交了 q，按剩余数量重算挂单保证金，多出来的释放（规则 9）。
func (e *Engine) fillOrder(a *account, m *market, o *OpenOrder, q int64) {
	o.Remaining -= q
	e.setOrderMargin(a, o, m.orderMargin(o, a.view(o.Symbol).leverage))
}

// orderMargin 是一个挂单应该占用的保证金（规则 9），只减仓单是 0：
//
//	初始保证金 MulDiv(notional(挂单价, 剩余量), 1, 杠杆, Ceil)
//	+ 开仓亏损 notional(亏损价差, 剩余量)
//	+ 手续费 MulDiv(notional(挂单价, 剩余量), maker 费率, RateScale, Ceil)：挂在簿上的单以后只会作为 maker 成交
//
// 亏损价差是下单时记在订单上的（OpenLossPrice），所以只看订单本身就能算出来。
// 这是简化：不和反方向的仓位抵消，比币安保守。
func (m *market) orderMargin(o *OpenOrder, leverage int64) int64 {
	if o.ReduceOnly {
		return 0
	}
	n := m.notional(o.Price, o.Remaining)
	return initialMargin(n, leverage) + m.notional(o.OpenLossPrice, o.Remaining) + fee(n, m.cfg.MakerFeeRate)
}

// orderCost 是规则 12.6 的下单成本：把这一单在订单簿上按价格优先"演"一遍，
//   - 能立即成交的部分，按吃到的每一档的价格和数量算 初始保证金 + 开仓亏损 + taker 手续费（开仓亏损按当前标记价格）；
//   - GTC、Post-only 吃不完要挂在簿上的部分，按挂单价算（和规则 9 的挂单保证金一样，手续费按 maker 费率）；
//     IOC、FOK、市价单吃不完的部分会被撤掉，不算。
//
// 引擎是单线程的，检查和撮合之间订单簿不会变，演出来的就是接下来真的会成交的。
// 自成交保护让成交提前停下时，实际只会更少。按成交价算还有一个好处：卖单吃到比挂单价高的买单时，
// 逐仓要转进仓位的保证金（按成交价算，规则 8）和手续费都更多，按挂单价算就会少算，钱包会变成负数。
func (m *market) orderCost(side matching.Side, price, qty int64, tif matching.TimeInForce, leverage int64) int64 {
	other := matching.Sell // 买单吃卖盘
	if side == matching.Sell {
		other = matching.Buy
	}
	cost, rest := int64(0), qty
	for _, l := range m.book.Depth(other, 0) { // 从最好的价格开始
		if rest == 0 || (side == matching.Buy && l.Price > price) || (side == matching.Sell && l.Price < price) {
			break // 吃完了，或者这一档超出了限价
		}
		q := min(rest, l.Qty)
		cost += m.fillCost(side, l.Price, q, leverage, m.cfg.TakerFeeRate)
		rest -= q
	}
	if rest > 0 && (tif == matching.GTC || tif == matching.PostOnly) {
		cost += m.fillCost(side, price, rest, leverage, m.cfg.MakerFeeRate)
	}
	return cost
}

// fillCost 是按价格 p 开 q 要准备的钱：初始保证金 + 开仓亏损 + 手续费（规则 9、12.6），开仓亏损按当前标记价格。
func (m *market) fillCost(side matching.Side, p, q, leverage, feeRate int64) int64 {
	n := m.notional(p, q)
	return initialMargin(n, leverage) + m.notional(lossGap(side, p, m.mark), q) + fee(n, feeRate)
}

// lossGap 是亏损价差：按 p 成交、马上按标记价格一算，每个步长亏多少 tick。
// 买单 max(0, p − 标记价格)，卖单 max(0, 标记价格 − p)；成交价比标记价格好的不算（不拿浮盈抵钱）。
func lossGap(side matching.Side, p, mark int64) int64 {
	if side == matching.Buy {
		return max(0, p-mark)
	}
	return max(0, mark-p)
}

// setOrderMargin 把订单占用的保证金改成 margin，同时更新账户的合计。
func (e *Engine) setOrderMargin(a *account, o *OpenOrder, margin int64) {
	a.orderMargin += margin - o.Margin
	o.Margin = margin
}

func (e *Engine) payFee(a *account, f int64) {
	e.addWallet(a, -f)
	e.fees += f
}

// fillKind 说明一笔成交的某一方怎么结算。
type fillKind int8

const (
	fillNormal      fillKind = iota // 普通成交：可以开仓、加仓、减仓、反手；逐仓开仓转入保证金，减仓按比例退回钱包
	fillLiquidation                 // 被强平的一方（强平单的成交、ADL）：只会减仓，已实现盈亏记到这个仓位的抵押品上
	fillADL                         // ADL 的对手方：只会减仓，其余和普通减仓一样
)

// applyFill 按规则 3 把一笔成交记到账户的仓位上：先平掉反方向的仓位，剩下的数量再开仓（单向持仓）。
func (e *Engine) applyFill(a *account, m *market, side matching.Side, price, qty int64, kind fillKind) {
	p := e.position(a, m.cfg.Name)
	if reduces(p.size, side) {
		c := min(qty, abs(p.size))
		e.closePart(a, m, p, price, c, kind)
		qty -= c
	}
	if qty == 0 {
		return
	}
	if kind != fillNormal {
		panic(fmt.Sprintf("engine: 强平和 ADL 只会减仓，账户 %d 却要在 %s 开仓 %d", a.id, p.symbol, qty))
	}
	// 开仓、加仓，或者反手时平完剩下的部分：Cost += notional(成交价, 数量)
	n := m.notional(price, qty)
	p.cost += n
	if side == matching.Buy {
		p.size += qty
	} else {
		p.size -= qty
	}
	if p.mode == Isolated {
		// 规则 8：成交部分的初始保证金从钱包转进这个仓位的逐仓保证金
		im := initialMargin(n, p.leverage)
		p.isoMargin += im
		e.addWallet(a, -im)
	}
}

// closePart 平掉仓位的 c（0 < c ≤ |Size|），按规则 3 算已实现盈亏：
//
//	移除的成本 removed = MulDiv(Cost, c, |Size|, Floor)，全部平掉时 removed = Cost，不留零头
//	多仓 已实现盈亏 = notional(成交价, c) − removed，空仓 = removed − notional(成交价, c)
//
// 已实现盈亏记到哪里：
//   - 普通成交、ADL 的对手方：记进钱包（规则 1）；逐仓仓位再按比例把保证金退回钱包（规则 8）；
//   - 被强平的一方：记到这个仓位的抵押品上——全仓是钱包，逐仓是 IsolatedMargin，而且逐仓不退保证金。
//     这样部分强平以后剩下的保证金还跟着剩下的仓位（第 2 步），全部平掉以后剩下的就是清算费（第 6 步），
//     逐仓强平从头到尾不碰钱包。
func (e *Engine) closePart(a *account, m *market, p *position, price, c int64, kind fillKind) {
	size := abs(p.size)
	whole := c == size
	removed := p.cost
	if !whole {
		removed = fixed.MulDiv(p.cost, c, size, fixed.Floor)
	}
	closed := m.notional(price, c)
	realized := closed - removed
	if p.size < 0 {
		realized = removed - closed
	}
	switch {
	case kind == fillLiquidation && p.mode == Isolated:
		p.isoMargin += realized
	case kind == fillLiquidation:
		e.addWallet(a, realized)
	default:
		if p.mode == Isolated {
			back := p.isoMargin
			if !whole {
				back = fixed.MulDiv(p.isoMargin, c, size, fixed.Floor)
			}
			p.isoMargin -= back
			e.addWallet(a, back)
		}
		e.addWallet(a, realized)
	}
	p.cost -= removed
	if p.size > 0 {
		p.size -= c
	} else {
		p.size += c
	}
}

// ---------- 只减仓单的清理（规则 13）----------

// trimReduceOnly 在仓位或挂单变化以后，把超出"还能减的量"的只减仓挂单从最新的开始撤掉或减量（规则 13）。
//
// 还能减的量 = |Size| − 同方向的普通挂单（方向和仓位相同时是 0）。为什么要扣掉同方向的普通挂单：
// 撮合引擎一次把 taker 撮合完才返回成交列表，引擎没法在中间插手。如果一个多仓账户同时挂着普通卖单和只减仓卖单，
// 别人的一个大买单可能先吃掉普通卖单（仓位已经变小），接着吃只减仓卖单——这时只减仓单就会多减，变成反向开仓。
// 保证"只减仓挂单 ≤ |Size| − 同方向的普通挂单"，不管两种挂单按什么顺序成交，仓位都不会被只减仓单减过头。
func (e *Engine) trimReduceOnly(m *market, accounts ...*account) {
	slices.SortFunc(accounts, func(x, y *account) int { return cmp.Compare(x.id, y.id) })
	accounts = slices.Compact(accounts)
	for _, a := range accounts {
		size := a.view(m.cfg.Name).size
		for _, side := range []matching.Side{matching.Buy, matching.Sell} {
			normal, ro := a.resting(m.cfg.Name, side)
			capacity := int64(0)
			if reduces(size, side) {
				capacity = max(0, abs(size)-normal)
			}
			excess := ro - capacity
			if excess <= 0 {
				continue
			}
			orders := e.ordersOf(a, m.cfg.Name)
			for i := len(orders) - 1; i >= 0 && excess > 0; i-- { // 从最新的单开始
				o := orders[i]
				if !o.ReduceOnly || o.Side != side {
					continue
				}
				if o.Remaining <= excess {
					excess -= o.Remaining
					e.cancel(a, m, o, CancelReduceOnly)
				} else {
					e.reduceOrder(m, o, o.Remaining-excess)
					excess = 0
				}
			}
		}
	}
}

// reduceOrder 把只减仓挂单的剩余数量减到 remaining。撮合引擎没有改数量的接口，所以是撤单再按原价重新挂：
// 排队位置会排到这个价位的最后。订单簿没有交叉，原来挂着的价格重新挂上去也不会成交。
func (e *Engine) reduceOrder(m *market, o *OpenOrder, remaining int64) {
	if _, err := m.book.Cancel(o.ID); err != nil {
		panic(fmt.Sprintf("engine: 只减仓单 %d 不在订单簿上：%v", o.ID, err))
	}
	o.Qty -= o.Remaining - remaining
	o.Remaining = remaining
	r, err := m.book.Place(matching.Order{ID: o.ID, UserID: o.UserID, Side: o.Side, Type: matching.Limit,
		TIF: matching.GTC, Price: o.Price, Qty: o.Remaining})
	if err != nil || r.Status != matching.New {
		panic(fmt.Sprintf("engine: 只减仓单 %d 减量后重新挂单失败（%v，%v）", o.ID, r.Status, err))
	}
	e.emit(Event{Type: EvOrderReduced, UserID: o.UserID, Symbol: o.Symbol, OrderID: o.ID, Side: o.Side,
		Price: o.Price, Qty: o.Remaining, FilledQty: o.Qty - o.Remaining, ReduceOnly: true, Reason: CancelReduceOnly})
}

// ---------- 小工具 ----------

// resting 返回账户在这个交易对、这个方向上挂着的普通单和只减仓单的剩余数量合计。a 可以是 nil。
func (a *account) resting(symbol string, side matching.Side) (normal, reduceOnly int64) {
	if a == nil {
		return 0, 0
	}
	for _, o := range a.orders { // 只是求和，和遍历顺序无关
		if o.Symbol != symbol || o.Side != side {
			continue
		}
		if o.ReduceOnly {
			reduceOnly += o.Remaining
		} else {
			normal += o.Remaining
		}
	}
	return normal, reduceOnly
}

// ordersOf 返回账户在某个交易对（symbol 为空表示所有交易对）的挂单，按订单 ID 排序，也就是下单的先后。
func (e *Engine) ordersOf(a *account, symbol string) []*OpenOrder {
	if a == nil {
		return nil
	}
	var out []*OpenOrder
	for _, o := range a.orders {
		if symbol == "" || o.Symbol == symbol {
			out = append(out, o)
		}
	}
	slices.SortFunc(out, func(x, y *OpenOrder) int { return cmp.Compare(x.ID, y.ID) })
	return out
}

// reduces 判断 side 方向的成交会不会减少这个仓位：多仓卖出、空仓买入。
func reduces(size int64, side matching.Side) bool {
	return (size > 0 && side == matching.Sell) || (size < 0 && side == matching.Buy)
}

// closeSide 是平掉这个仓位要用的方向。
func closeSide(size int64) matching.Side {
	if size > 0 {
		return matching.Sell
	}
	return matching.Buy
}

// wouldTake 判断这个价格的限价单下进去会不会立即成交。
func wouldTake(book *matching.OrderBook, side matching.Side, price int64) bool {
	if side == matching.Buy {
		ask, ok := book.BestAsk()
		return ok && ask <= price
	}
	bid, ok := book.BestBid()
	return ok && bid >= price
}

func doneEvent(o *OpenOrder, status OrderStatus, reason string) Event {
	return Event{Type: EvOrderDone, UserID: o.UserID, Symbol: o.Symbol, OrderID: o.ID, Side: o.Side, OrderType: o.Type,
		TIF: o.TIF, Price: o.Price, Qty: o.Qty, FilledQty: o.Qty - o.Remaining, ReduceOnly: o.ReduceOnly,
		Status: status, Reason: reason}
}
