package engine

import (
	"cmp"
	"fmt"
	"maps"
	"math/big"
	"slices"

	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// CheckInvariants 做一次全量对账（设计.md 第 10 节），任何一条不成立都说明有 bug。每条命令之后都可以调用：
//
//  1. 每个交易对多空持仓量相等：Σ Size = 0。
//  2. 资金守恒：Σ Wallet + Σ IsolatedMargin + 保险基金 + 手续费账户 + Σ 空仓 Cost − Σ 多仓 Cost
//     = 累计充值（含保险基金注资）− 累计提现。所有人按同一个价格算的权益之和就是左边，
//     因为 Σ Size = 0，这个和与价格无关。
//  3. 保险基金 ≥ 0，手续费账户 ≥ 0，Cost ≥ 0；Size = 0 时 Cost = 0 并且 IsolatedMargin = 0；
//     另外 Size ≠ 0 时 Cost > 0，全仓仓位的 IsolatedMargin = 0，杠杆在范围内。
//  4. 挂单保证金合计等于按规则 9 从挂单重新算出的值；每个账户的只减仓挂单 ≤ |Size| − 同方向的普通挂单
//     （规则 13，比设计.md 原来的"≤ |Size|"更严）；订单簿和订单表一一对应，订单簿没有交叉。
//  5. 上一条命令是处理成功的 CmdMarkPrice、CmdFunding 时：所有还有仓位的账户都健康——
//     全仓 Equity > MMtotal，逐仓权益 > MM。
//  6. 同样只在这时检查：没有仓位的账户钱包 ≥ 0，除非保险基金已经赔光了；这样的账户没有挂单，
//     并且这个缺口已经发过穿仓事件（上次报出去的缺口正好等于 −钱包）。
func (e *Engine) CheckInvariants() error {
	if e.insurance < 0 || e.fees < 0 {
		return fmt.Errorf("不变量 3：保险基金 %d、手续费账户 %d 不能小于 0", e.insurance, e.fees)
	}
	sizes := make(map[string]int64)
	total := big.NewInt(e.insurance + e.fees) // 不变量 2 的左边，账户多了可能超出 int64，用 big 求和
	for _, id := range e.accountIDs() {
		a := e.accounts[id]
		total.Add(total, big.NewInt(a.wallet))
		for _, sym := range slices.Sorted(maps.Keys(a.positions)) {
			p := a.positions[sym]
			m := e.markets[sym]
			switch {
			case m == nil || p.symbol != sym:
				return fmt.Errorf("账户 %d 有未知交易对 %q 的仓位", id, sym)
			case p.leverage < 1 || p.leverage > m.cfg.Tiers[0].MaxLeverage || (p.mode != Cross && p.mode != Isolated):
				return fmt.Errorf("账户 %d 在 %s 的设置不合法：杠杆 %d，模式 %q", id, sym, p.leverage, p.mode)
			case p.cost < 0 || (p.size == 0 && (p.cost != 0 || p.isoMargin != 0)) || (p.size != 0 && p.cost == 0):
				return fmt.Errorf("不变量 3：账户 %d 在 %s 的仓位不对：Size %d，Cost %d，逐仓保证金 %d", id, sym, p.size, p.cost, p.isoMargin)
			case p.mode == Cross && p.isoMargin != 0:
				return fmt.Errorf("不变量 3：账户 %d 在 %s 是全仓，逐仓保证金却是 %d", id, sym, p.isoMargin)
			case abs(p.size) > MaxQty:
				return fmt.Errorf("账户 %d 在 %s 的仓位 %d 超过上限", id, sym, p.size)
			}
			sizes[sym] += p.size
			total.Add(total, big.NewInt(p.isoMargin))
			if p.size < 0 {
				total.Add(total, big.NewInt(p.cost))
			} else {
				total.Sub(total, big.NewInt(p.cost))
			}
		}
	}
	for _, sym := range e.names {
		if sizes[sym] != 0 {
			return fmt.Errorf("不变量 1：%s 多空持仓量不相等，Σ Size = %d", sym, sizes[sym])
		}
	}
	if want := big.NewInt(e.deposited - e.withdrawn); total.Cmp(want) != 0 {
		return fmt.Errorf("不变量 2：资金不守恒，账上一共 %v，充值 − 提现 = %v", total, want)
	}
	if err := e.checkOrders(); err != nil {
		return err
	}
	if e.riskChecked {
		return e.checkHealth()
	}
	return nil
}

// checkOrders 是不变量 4。
func (e *Engine) checkOrders() error {
	type sideKey struct {
		user   uint64
		symbol string
		side   matching.Side
	}
	margins := make(map[uint64]int64)
	normal := make(map[sideKey]int64)
	reduceOnly := make(map[sideKey]int64)
	perSymbol := make(map[string]int)
	ids := slices.Sorted(maps.Keys(e.orders))
	for _, id := range ids {
		o := e.orders[id]
		a := e.accounts[o.UserID]
		m := e.markets[o.Symbol]
		switch {
		case o.ID != id || a == nil || a.orders[id] != o || m == nil:
			return fmt.Errorf("不变量 4：订单 %d 和账户的订单表对不上", id)
		case o.Remaining <= 0 || o.Remaining > o.Qty || (o.Side != matching.Buy && o.Side != matching.Sell):
			return fmt.Errorf("不变量 4：订单 %d 的数量不对：%+v", id, *o)
		}
		if want := m.orderMargin(o, a.view(o.Symbol).leverage); o.Margin != want {
			return fmt.Errorf("不变量 4：订单 %d 占用保证金 %d，按规则 9 应该是 %d", id, o.Margin, want)
		}
		margins[o.UserID] += o.Margin
		k := sideKey{o.UserID, o.Symbol, o.Side}
		if o.ReduceOnly {
			reduceOnly[k] += o.Remaining
		} else {
			normal[k] += o.Remaining
		}
		perSymbol[o.Symbol]++
	}
	for _, id := range e.accountIDs() {
		a := e.accounts[id]
		if a.orderMargin != margins[id] {
			return fmt.Errorf("不变量 4：账户 %d 的挂单保证金合计是 %d，从挂单重新算是 %d", id, a.orderMargin, margins[id])
		}
		for oid, o := range a.orders {
			if e.orders[oid] != o {
				return fmt.Errorf("不变量 4：账户 %d 的订单 %d 不在订单表里", id, oid)
			}
		}
	}
	keys := slices.SortedFunc(maps.Keys(reduceOnly), func(x, y sideKey) int {
		return cmp.Or(cmp.Compare(x.user, y.user), cmp.Compare(x.symbol, y.symbol), cmp.Compare(x.side, y.side))
	})
	for _, k := range keys {
		size := e.accounts[k.user].view(k.symbol).size
		capacity := int64(0)
		if reduces(size, k.side) {
			capacity = max(0, abs(size)-normal[k])
		}
		if reduceOnly[k] > capacity {
			return fmt.Errorf("不变量 4：账户 %d 在 %s 的只减仓挂单 %d 超过了能减的 %d（仓位 %d，同方向普通挂单 %d）",
				k.user, k.symbol, reduceOnly[k], capacity, size, normal[k])
		}
	}
	for _, sym := range e.names {
		m := e.markets[sym]
		if m.book.Len() != perSymbol[sym] {
			return fmt.Errorf("不变量 4：%s 订单簿有 %d 个挂单，订单表里有 %d 个", sym, m.book.Len(), perSymbol[sym])
		}
		for _, r := range m.book.RestingOrders() {
			o := e.orders[r.ID]
			if o == nil || o.Symbol != sym || o.UserID != r.UserID || o.Side != r.Side || o.Price != r.Price || o.Remaining != r.Qty {
				return fmt.Errorf("不变量 4：%s 订单簿里的挂单 %+v 和订单表对不上", sym, r)
			}
		}
		bid, okBid := m.book.BestBid()
		ask, okAsk := m.book.BestAsk()
		if okBid && okAsk && bid >= ask {
			return fmt.Errorf("不变量 4：%s 订单簿交叉了：买一 %d ≥ 卖一 %d", sym, bid, ask)
		}
	}
	return nil
}

// checkHealth 是不变量 5、6。
func (e *Engine) checkHealth() error {
	for _, id := range e.accountIDs() {
		a := e.accounts[id]
		if c := e.cross(a); c.hasPos && a.wallet+c.upnl <= c.mm {
			return fmt.Errorf("不变量 5：账户 %d 的全仓权益 %d ≤ 维持保证金 %d，强平检查之后还不健康", id, a.wallet+c.upnl, c.mm)
		}
		for _, sym := range e.names {
			if p := a.positions[sym]; p != nil && p.size != 0 && p.mode == Isolated && !e.isolatedHealthy(p) {
				return fmt.Errorf("不变量 5：账户 %d 在 %s 的逐仓仓位强平检查之后还不健康", id, sym)
			}
		}
		if a.wallet < 0 && !a.hasPosition() && (e.insurance > 0 || len(a.orders) > 0 || a.reportedDeficit != -a.wallet) {
			return fmt.Errorf("不变量 6：账户 %d 没有仓位、钱包是 %d，保险基金还有 %d 却没有补"+
				"（或者挂单没撤：%d 个；或者这个缺口没发过穿仓事件：上次报的是 %d）",
				id, a.wallet, e.insurance, len(a.orders), a.reportedDeficit)
		}
	}
	return nil
}
