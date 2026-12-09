package engine

import (
	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// 这个文件是保证金的算术：名义价值、分档、IM/MM（规则 6）、uPnL（规则 4）、全仓汇总（规则 7）、
// 可用余额和可提金额（规则 10、11）、破产价格（规则 16 第 3 步）和强平价格（规则 17）。
// 乘除全部用 fixed，舍入方向按设计.md：交易所要收的（手续费、保证金）向上取整，用户拿到的向下取整。

// notional 是名义价值 price × |qty| × Scale（1e-6 USDT）。New 检查过 MaxPrice × MaxQty × Scale 不超出 int64，
// 价格和数量又都有上限，所以这里溢出就是 bug，fixed.Mul 会直接 panic。
func (m *market) notional(price, qty int64) int64 {
	return fixed.Mul(fixed.Mul(price, abs(qty)), m.scale)
}

// tier 返回名义价值所在的档位下标（从 0 开始）：不超过上限的第一档，超过最后一档上限的也算最后一档。
func (m *market) tier(notional int64) int {
	for i, t := range m.cfg.Tiers {
		if notional <= t.MaxNotional {
			return i
		}
	}
	return len(m.cfg.Tiers) - 1
}

// maintMargin 是规则 6 的维持保证金：MulDiv(名义价值, MMR, RateScale, Ceil) − cum，档位按名义价值选。
func (m *market) maintMargin(notional int64) int64 {
	t := m.cfg.Tiers[m.tier(notional)]
	return fixed.MulDiv(notional, t.MMR, RateScale, fixed.Ceil) - t.Cum
}

// initialMargin 是规则 6 的初始保证金 MulDiv(名义价值, 1, 杠杆, Ceil)。挂单保证金（规则 9）、
// 逐仓开仓转进去的保证金（规则 8）也是这个公式，只是名义价值按挂单价、成交价算。
func initialMargin(notional, leverage int64) int64 {
	return fixed.MulDiv(notional, 1, leverage, fixed.Ceil)
}

// leverageCap 是杠杆为 lev 时仓位名义价值的上限（第 2 节）："最大杠杆 ≥ lev 的最高一档"的上限。
// 比如 BTC 用 100 倍时第 1、2 档的最大杠杆都 ≥ 100，最高是第 2 档，上限 25 万 USDT。
func (m *market) leverageCap(lev int64) int64 {
	limit := int64(0)
	for _, t := range m.cfg.Tiers {
		if t.MaxLeverage >= lev {
			limit = t.MaxNotional
		}
	}
	return limit
}

// upnl 是规则 4 的未实现盈亏：多仓 notional(mark) − Cost，空仓 Cost − notional(mark)。
func (m *market) upnl(p *position) int64 {
	if p.size == 0 {
		return 0
	}
	n := m.notional(m.mark, p.size)
	if p.size > 0 {
		return n - p.cost
	}
	return p.cost - n
}

// priceBand 是规则 12.3 的价格带 [标记价格 × (1 − 5%), 标记价格 × (1 + 5%)]，两头都往里取到 tick。
func (m *market) priceBand() (lo, hi int64) {
	lo = fixed.MulDiv(m.mark, RateScale-m.cfg.PriceBand, RateScale, fixed.Ceil)
	hi = fixed.MulDiv(m.mark, RateScale+m.cfg.PriceBand, RateScale, fixed.Floor)
	return lo, hi
}

// protectionPrice 是市价单转成 IOC 限价单用的保护价（规则 12）：买单 = 标记价格 × 1.05 向下取到 tick，
// 卖单 = 标记价格 × 0.95 向上取到 tick，所以一定落在价格带里面。
func (m *market) protectionPrice(side matching.Side) int64 {
	if side == matching.Buy {
		return fixed.MulDiv(m.mark, RateScale+m.cfg.MarketSlippage, RateScale, fixed.Floor)
	}
	return fixed.MulDiv(m.mark, RateScale-m.cfg.MarketSlippage, RateScale, fixed.Ceil)
}

// fee 是规则 5 的手续费：MulDiv(成交的名义价值, 费率, RateScale, Ceil)。
func fee(notional, rate int64) int64 {
	return fixed.MulDiv(notional, rate, RateScale, fixed.Ceil)
}

// crossState 是一个账户所有全仓仓位的汇总（规则 7、10）。
type crossState struct {
	hasPos bool
	upnl   int64 // Σ 全仓仓位的 uPnL
	im     int64 // Σ 全仓仓位的 IM
	mm     int64 // Σ 全仓仓位的 MM，即 MMtotal
}

func (e *Engine) cross(a *account) crossState {
	var s crossState
	for _, sym := range e.names {
		p := a.positions[sym]
		if p == nil || p.size == 0 || p.mode != Cross {
			continue
		}
		m := e.markets[sym]
		n := m.notional(m.mark, p.size)
		s.hasPos = true
		s.upnl += m.upnl(p)
		s.im += initialMargin(n, p.leverage)
		s.mm += m.maintMargin(n)
	}
	return s
}

// crossEquity 是规则 7 的全仓权益 Wallet + Σ 全仓 uPnL。
func (e *Engine) crossEquity(a *account) int64 { return a.wallet + e.cross(a).upnl }

// crossHealthy 判断全仓部分健不健康（规则 7）：没有全仓仓位，或者 Equity > MMtotal。
func (e *Engine) crossHealthy(a *account) bool {
	c := e.cross(a)
	return !c.hasPos || a.wallet+c.upnl > c.mm
}

// isolatedEquity 是规则 8 的逐仓权益 IsolatedMargin + uPnL。
func (e *Engine) isolatedEquity(p *position) int64 {
	return p.isoMargin + e.markets[p.symbol].upnl(p)
}

// isolatedHealthy 判断逐仓仓位健不健康（规则 8）：逐仓权益 > 这个仓位的 MM。
func (e *Engine) isolatedHealthy(p *position) bool {
	m := e.markets[p.symbol]
	return e.isolatedEquity(p) > m.maintMargin(m.notional(m.mark, p.size))
}

// available 是规则 10 的可用余额：Wallet + Σ 全仓 uPnL − Σ 全仓 IM − Σ 挂单保证金。
// 逐仓仓位的保证金已经从钱包转走了，不再扣。a 是 nil 时就是 0。
func (e *Engine) available(a *account) int64 {
	if a == nil {
		return 0
	}
	c := e.cross(a)
	return a.wallet + c.upnl - c.im - a.orderMargin
}

// withdrawable 是规则 11 的可提金额：和可用余额一样，只是浮盈不算（min(0, Σ 全仓 uPnL)）。
func (e *Engine) withdrawable(a *account) int64 {
	c := e.cross(a)
	return a.wallet + min(0, c.upnl) - c.im - a.orderMargin
}

// collateral 是破产价格公式里"这个仓位能用的钱"（规则 16 第 3 步）：
// 逐仓是 IsolatedMargin；全仓是钱包 + 其他全仓仓位按标记价格的 uPnL。
func (e *Engine) collateral(a *account, p *position) int64 {
	if p.mode == Isolated {
		return p.isoMargin
	}
	k := a.wallet
	for _, sym := range e.names {
		q := a.positions[sym]
		if q == nil || q.symbol == p.symbol || q.size == 0 || q.mode != Cross {
			continue
		}
		k += e.markets[sym].upnl(q)
	}
	return k
}

// bankruptcyPrice 是破产价格（规则 16 第 3 步）：整个仓位按这个价格平掉，权益正好为 0。
//
//	多仓 BP = (Cost − K) ÷ (|Size| × Scale)，向上取整到 tick
//	空仓 BP = (Cost + K) ÷ (|Size| × Scale)，向下取整到 tick
//
// K 见 collateral。取整的方向保证按 BP 成交不会穿仓。算出来不是正数时（全仓的其他仓位赚得多，
// 或者亏得太多）夹到 [1, MaxPrice]：订单簿只接受正的价格。对空仓来说往上夹是对用户不利的方向，
// 这种极端情况剩下的窟窿最后按穿仓处理（规则 15）。
func (e *Engine) bankruptcyPrice(a *account, p *position) int64 {
	m := e.markets[p.symbol]
	k := e.collateral(a, p)
	den := fixed.Mul(abs(p.size), m.scale)
	var bp int64
	if p.size > 0 {
		bp = fixed.Div(p.cost-k, den, fixed.Ceil)
	} else {
		bp = fixed.Div(p.cost+k, den, fixed.Floor)
	}
	return min(max(bp, 1), MaxPrice)
}

// liquidationPrice 是规则 17 的强平价格，只用来显示：标记价格到这个价格时，权益正好等于维持保证金。
//
//	多仓 (Cost − K − cum) ÷ (|Size| × Scale × (1 − MMR))
//	空仓 (Cost + K + cum) ÷ (|Size| × Scale × (1 + MMR))
//
// 逐仓 K = IsolatedMargin；全仓 K = 钱包 + 其他全仓仓位的 uPnL − 其他全仓仓位的 MM。档位按当前标记价格选。
// 多仓向下取整、空仓向上取整：结果就是"会被强平的价格里离现在最近的那个 tick"，
// 例子里多仓 40,185.7 被强平、40,185.8 不会。返回 0 表示算出来不是正数（多仓价格跌到 0 也不会被强平）。
func (e *Engine) liquidationPrice(a *account, p *position) int64 {
	if p.size == 0 {
		return 0
	}
	m := e.markets[p.symbol]
	k := p.isoMargin
	if p.mode == Cross {
		k = a.wallet
		for _, sym := range e.names {
			q := a.positions[sym]
			if q == nil || q.symbol == p.symbol || q.size == 0 || q.mode != Cross {
				continue
			}
			qm := e.markets[sym]
			k += qm.upnl(q) - qm.maintMargin(qm.notional(qm.mark, q.size))
		}
	}
	t := m.cfg.Tiers[m.tier(m.notional(m.mark, p.size))]
	den := fixed.Mul(abs(p.size), m.scale)
	// 分两次除：先除以 (1 ∓ MMR)，再除以 |Size| × Scale。正整数的"取整再取整"等于一次取整，不会多出误差
	var price int64
	if p.size > 0 {
		x := fixed.MulDiv(p.cost-k-t.Cum, RateScale, RateScale-t.MMR, fixed.Floor)
		price = fixed.Div(x, den, fixed.Floor)
	} else {
		x := fixed.MulDiv(p.cost+k+t.Cum, RateScale, RateScale+t.MMR, fixed.Ceil)
		price = fixed.Div(x, den, fixed.Ceil)
	}
	return max(price, 0)
}

// worstPosition 是规则 12.5 的最坏情况：所有普通买单都成交、或者所有普通卖单都成交，两种情况下仓位绝对值较大的那个。
// 只减仓单不算：它们只会让仓位变小（规则 13 保证只减仓挂单的数量不超过能减的量）。
func worstPosition(size, buys, sells int64) int64 {
	return max(abs(size+buys), abs(size-sells))
}

func abs(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}
