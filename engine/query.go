package engine

import (
	"math"
	"slices"

	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// 下面这些只读方法同样只能在引擎的 goroutine 里调用。返回的都是副本，调用方可以随便改。

// LastSeq 返回最后处理的命令序号。
func (e *Engine) LastSeq() uint64 { return e.lastSeq }

// LastTime 返回最后处理的命令的时间（毫秒）。
func (e *Engine) LastTime() int64 { return e.lastTime }

// Symbols 返回所有交易对的参数，按名字排序。
func (e *Engine) Symbols() []SymbolConfig {
	out := make([]SymbolConfig, 0, len(e.names))
	for _, name := range e.names {
		cfg := e.markets[name].cfg
		cfg.Tiers = slices.Clone(cfg.Tiers)
		out = append(out, cfg)
	}
	return out
}

// AccountIDs 返回所有账户 ID，从小到大。
func (e *Engine) AccountIDs() []uint64 { return e.accountIDs() }

// AccountView 是一个账户的全貌（规则 1、7、10、11）。全仓的数字只算全仓仓位，逐仓仓位各自看 Positions。
type AccountView struct {
	UserID        uint64 `json:"user_id"`
	Wallet        int64  `json:"wallet"`
	Equity        int64  `json:"equity"`         // 全仓权益 = Wallet + Σ 全仓 uPnL
	Available     int64  `json:"available"`      // 可用余额（规则 10），可以是负数
	Withdrawable  int64  `json:"withdrawable"`   // 可提金额（规则 11），可以是负数
	MaintMargin   int64  `json:"maint_margin"`   // 全仓维持保证金合计 MMtotal
	MarginRatio   int64  `json:"margin_ratio"`   // MMtotal ÷ Equity × 1e8，≥ 1e8 就要强平；没有全仓仓位是 0，Equity ≤ 0 是 MaxInt64
	OrderMargin   int64  `json:"order_margin"`   // 挂单保证金合计（规则 9）
	UnrealizedPnL int64  `json:"unrealized_pnl"` // Σ 全仓 uPnL
	// Positions 是有仓位的交易对，按名字排序
	Positions []PositionView `json:"positions"`
}

// PositionView 是一个仓位（规则 3、4、6、8、17）。
type PositionView struct {
	Symbol           string     `json:"symbol"`
	Mode             MarginMode `json:"mode"`
	Leverage         int64      `json:"leverage"`
	Size             int64      `json:"size"`
	Cost             int64      `json:"cost"`
	EntryPrice       int64      `json:"entry_price"` // 开仓均价 Cost ÷ (|Size| × Scale)，四舍五入到 tick，只用来显示
	MarkPrice        int64      `json:"mark_price"`
	Notional         int64      `json:"notional"` // 按标记价格
	UnrealizedPnL    int64      `json:"unrealized_pnl"`
	InitialMargin    int64      `json:"initial_margin"`
	MaintMargin      int64      `json:"maint_margin"`
	IsolatedMargin   int64      `json:"isolated_margin"`
	LiquidationPrice int64      `json:"liquidation_price"` // 规则 17，只用来显示；0 表示价格跌到 0 也不会被强平
	BankruptcyPrice  int64      `json:"bankruptcy_price"`  // 规则 16 第 3 步，只用来显示
}

// Account 返回账户的全貌。没有这个账户时返回零值（UserID 照填）。
func (e *Engine) Account(id uint64) AccountView {
	v := AccountView{UserID: id}
	a := e.accounts[id]
	if a == nil {
		return v
	}
	c := e.cross(a)
	v.Wallet, v.OrderMargin, v.UnrealizedPnL = a.wallet, a.orderMargin, c.upnl
	v.Equity = a.wallet + c.upnl
	v.Available = e.available(a)
	v.Withdrawable = e.withdrawable(a)
	v.MaintMargin = c.mm
	switch {
	case !c.hasPos:
	case v.Equity <= 0:
		v.MarginRatio = math.MaxInt64
	default:
		v.MarginRatio = fixed.MulDiv(c.mm, RateScale, v.Equity, fixed.Ceil)
	}
	for _, sym := range e.names {
		if p := a.positions[sym]; p != nil && p.size != 0 {
			v.Positions = append(v.Positions, e.positionView(a, p))
		}
	}
	return v
}

// Position 返回账户在一个交易对上的仓位和设置，没有仓位时 Size 为 0，杠杆和模式照样有。
// 交易对不存在时 ok 为 false。
func (e *Engine) Position(id uint64, symbol string) (PositionView, bool) {
	if e.markets[symbol] == nil {
		return PositionView{}, false
	}
	a := e.accounts[id]
	p := a.view(symbol)
	return e.positionView(a, &p), true
}

func (e *Engine) positionView(a *account, p *position) PositionView {
	m := e.markets[p.symbol]
	v := PositionView{Symbol: p.symbol, Mode: p.mode, Leverage: p.leverage, Size: p.size, Cost: p.cost,
		MarkPrice: m.mark, IsolatedMargin: p.isoMargin}
	if p.size == 0 {
		return v
	}
	v.EntryPrice = fixed.Div(p.cost, fixed.Mul(abs(p.size), m.scale), fixed.Round)
	v.Notional = m.notional(m.mark, p.size)
	v.UnrealizedPnL = m.upnl(p)
	v.InitialMargin = initialMargin(v.Notional, p.leverage)
	v.MaintMargin = m.maintMargin(v.Notional)
	v.LiquidationPrice = e.liquidationPrice(a, p)
	v.BankruptcyPrice = e.bankruptcyPrice(a, p)
	return v
}

// OpenOrders 返回账户的所有挂单，按订单 ID 排序。
func (e *Engine) OpenOrders(id uint64) []OpenOrder {
	var out []OpenOrder
	for _, o := range e.ordersOf(e.accounts[id], "") {
		out = append(out, *o)
	}
	return out
}

// Order 返回一个挂单；已经结束（全部成交或撤销）的订单查不到。
func (e *Engine) Order(id uint64) (OpenOrder, bool) {
	if o := e.orders[id]; o != nil {
		return *o, true
	}
	return OpenOrder{}, false
}

// MarketView 是一个交易对的行情。
type MarketView struct {
	Symbol         string `json:"symbol"`
	MarkPrice      int64  `json:"mark_price"`       // 0 表示还没有
	IndexPrice     int64  `json:"index_price"`      // 0 表示还没有
	LastTradePrice int64  `json:"last_trade_price"` // 0 表示还没有成交
	FundingRate    int64  `json:"funding_rate"`     // 最近一次结算的资金费率
	FundingTime    int64  `json:"funding_time"`     // 最近一次结算的时间，0 表示还没结算过
	OpenInterest   int64  `json:"open_interest"`    // 持仓量：所有多仓之和（等于所有空仓之和）
}

// Market 返回交易对的行情；交易对不存在时 ok 为 false。
func (e *Engine) Market(symbol string) (MarketView, bool) {
	m := e.markets[symbol]
	if m == nil {
		return MarketView{}, false
	}
	v := MarketView{Symbol: symbol, MarkPrice: m.mark, IndexPrice: m.index, LastTradePrice: m.lastTrade,
		FundingRate: m.fundingRate, FundingTime: m.fundingTime}
	for _, a := range e.accounts { // 只是求和，和遍历顺序无关
		if p := a.positions[symbol]; p != nil && p.size > 0 {
			v.OpenInterest += p.size
		}
	}
	return v, true
}

// LastTradePrice 返回最新成交价（算标记价格的 P3 用）；还没有成交时 ok 为 false。
func (e *Engine) LastTradePrice(symbol string) (int64, bool) {
	m := e.markets[symbol]
	if m == nil || m.lastTrade == 0 {
		return 0, false
	}
	return m.lastTrade, true
}

// BestBidAsk 返回买一价和卖一价（算基差用），没有的那一边 ok 为 false。
func (e *Engine) BestBidAsk(symbol string) (bid, ask int64, okBid, okAsk bool) {
	m := e.markets[symbol]
	if m == nil {
		return 0, 0, false, false
	}
	bid, okBid = m.book.BestBid()
	ask, okAsk = m.book.BestAsk()
	return bid, ask, okBid, okAsk
}

// DepthSnapshot 是某个时刻的深度。
type DepthSnapshot struct {
	Symbol string           `json:"symbol"`
	Seq    uint64           `json:"seq"`
	Bids   []matching.Level `json:"bids"` // 价格从高到低
	Asks   []matching.Level `json:"asks"` // 价格从低到高
}

// Depth 返回交易对两边各 n 档深度，n <= 0 表示全部。
func (e *Engine) Depth(symbol string, n int) (DepthSnapshot, bool) {
	m := e.markets[symbol]
	if m == nil {
		return DepthSnapshot{}, false
	}
	return DepthSnapshot{Symbol: symbol, Seq: e.lastSeq, Bids: m.book.Depth(matching.Buy, n),
		Asks: m.book.Depth(matching.Sell, n)}, true
}

// ImpactPrices 返回按冲击名义价值 notional（1e-6 USDT）吃单的平均成交价（设计.md 第 6 节，算溢价指数用）：
// 冲击买价是往买盘里卖出这么多名义价值的平均价，冲击卖价是从卖盘里买入的平均价。某一边深度不够时那一边 ok 为 false。
//
// 平均价 = 名义价值 ÷ 买卖的数量。最后一档通常只吃一部分，吃掉的数量不是整数个步长，
// 所以不先算数量，而是把公式整理成只有一次除法：已经吃完的档位数量合计 Q（× Scale）、
// 最后一档价格 p、在最后一档吃掉的名义价值 r，平均价 = notional × p ÷ (p × Q × Scale + r)。
// 冲击买价向下取整、冲击卖价向上取整到 tick：两边都往"溢价小"的方向取，偏保守。
func (e *Engine) ImpactPrices(symbol string, notional int64) (bid, ask int64, okBid, okAsk bool) {
	m := e.markets[symbol]
	if m == nil || notional <= 0 {
		return 0, 0, false, false
	}
	bid, okBid = m.impactPrice(matching.Buy, notional, fixed.Floor)
	ask, okAsk = m.impactPrice(matching.Sell, notional, fixed.Ceil)
	return bid, ask, okBid, okAsk
}

func (m *market) impactPrice(side matching.Side, notional int64, r fixed.Rounding) (int64, bool) {
	var done, qtyScaled int64 // 已经吃完的档位的名义价值合计、数量合计 × Scale
	for _, l := range m.book.Depth(side, 0) {
		levelNotional := m.notional(l.Price, l.Qty)
		if rest := notional - done; levelNotional >= rest {
			den := fixed.Mul(l.Price, qtyScaled) + rest
			return fixed.MulDiv(notional, l.Price, den, r), true
		}
		done += levelNotional
		qtyScaled += fixed.Mul(l.Qty, m.scale)
	}
	return 0, false
}

// InsuranceFund 返回保险基金余额（规则 18）。
func (e *Engine) InsuranceFund() int64 { return e.insurance }

// FeeBalance 返回手续费账户余额（规则 5）。
func (e *Engine) FeeBalance() int64 { return e.fees }

// Totals 返回累计充值（含保险基金注资）和累计提现（不变量 2 的右边）。
func (e *Engine) Totals() (deposited, withdrawn int64) { return e.deposited, e.withdrawn }

// ADLRanking 返回一个方向的仓位按 ADL 排名的先后（规则 16 第 5 步）：side 为 Buy 表示多仓（空仓被强平时减它们），
// Sell 表示空仓。交易对不存在或者还没有标记价格时返回 nil。
func (e *Engine) ADLRanking(symbol string, side matching.Side) []ADLEntry {
	m := e.markets[symbol]
	if m == nil || m.mark == 0 {
		return nil
	}
	return e.adlRanking(m, side == matching.Buy, 0)
}
