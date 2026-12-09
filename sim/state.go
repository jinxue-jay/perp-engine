package sim

import (
	"fmt"
	"slices"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/price"
)

// State 是某一步结束时网页要显示的全部东西。
//
// 单位和引擎一样，全部是整数，网页自己换算：价格是 tick（BTC 是 0.1 USDT，PriceDecimals = 1），
// 数量是步长（0.001 BTC，QtyDecimals = 3），金额是 1e-6 USDT，比率（资金费率、保证金率、溢价）是 1e-8。
//
// State 每次新建：里面的切片要么是新分配的，要么是以后不会再改的（事件的 Lines、Tags），
// 所以交出去以后可以在任何 goroutine 里读，不用加锁，也碰不到引擎。
type State struct {
	Seed   int64  `json:"seed"`
	Steps  int64  `json:"steps"`            // 走了几步（模拟分钟）
	Time   int64  `json:"time"`             // 模拟时间，毫秒（UTC）
	Halted string `json:"halted,omitempty"` // 非空：对账失败，模拟停下了，这是原因

	// 运行参数，Live 填写
	Paused     bool  `json:"paused"`
	StepMillis int64 `json:"step_millis"` // 每个模拟分钟用多少真实毫秒

	Symbol         string `json:"symbol"`
	PriceDecimals  int    `json:"price_decimals"`
	QtyDecimals    int    `json:"qty_decimals"`
	AmountDecimals int    `json:"amount_decimals"` // 金额的小数位：6
	RateDecimals   int    `json:"rate_decimals"`   // 比率的小数位：8

	Prices    Prices         `json:"prices"`
	Sources   []Source       `json:"sources"` // 这一分钟每个现货来源的报价和过滤结果
	Funding   FundingInfo    `json:"funding"`
	Insurance int64          `json:"insurance"` // 保险基金余额
	Fees      int64          `json:"fees"`      // 手续费账户
	Recon     Recon          `json:"recon"`     // 对账
	Book      Book           `json:"book"`
	Traders   []TraderCard   `json:"traders"`
	Others    []OtherAccount `json:"others"` // 做市商和大户
	History   []Point        `json:"history"`
	Markers   []Marker       `json:"markers"`
	Events    []Event        `json:"events"` // 从旧到新
	Scenario  string         `json:"scenario,omitempty"`
}

// Prices 是三个价格，以及标记价格的三个候选（P1、P2、P3 取中位数）。
type Prices struct {
	Index        int64 `json:"index"`
	Mark         int64 `json:"mark"`
	Last         int64 `json:"last"` // 最新成交价，0 表示还没有成交
	P1           int64 `json:"p1"`   // 指数 × (1 + 上一期资金费率 × 距离下次结算的时间 ÷ 8 小时)
	P2           int64 `json:"p2"`   // 指数 + 基差的移动平均
	P3           int64 `json:"p3"`   // 最新成交价（还没有成交时用指数）
	Basis        int64 `json:"basis"`
	BasisSamples int   `json:"basis_samples"`
}

// Source 是一个现货来源这一分钟的报价和结局（保留、过期、偏离、无效）。
type Source struct {
	Name      string `json:"name"`
	Price     int64  `json:"price"`
	Weight    int64  `json:"weight"`
	Verdict   string `json:"verdict"`
	Kept      bool   `json:"kept"`
	Deviation int64  `json:"deviation"` // 偏离中位数多少，1e-8
}

// FundingInfo 是资金费率：这一期到现在的预估、上一次结算、下次结算时间。
type FundingInfo struct {
	Estimate   int64              `json:"estimate"`    // 预估资金费率（按这一期到现在的采样算）
	AvgPremium int64              `json:"avg_premium"` // 这一期到现在的加权平均溢价
	Samples    int                `json:"samples"`
	Premium    int64              `json:"premium"` // 最近一次溢价采样
	Next       int64              `json:"next"`    // 下次结算时间（模拟时间）
	Last       *FundingSettlement `json:"last,omitempty"`
}

// Recon 是每一步结束时的对账（设计.md 第 10 节）。模拟每条命令之后都跑 CheckInvariants，
// 对不上就停下，所以正常情况下这三项永远是对的。
type Recon struct {
	Conserved  bool  `json:"conserved"`  // 资金守恒：Left == Right
	Left       int64 `json:"left"`       // Σ 钱包 + Σ 逐仓保证金 + 保险基金 + 手续费 + Σ 空仓成本 − Σ 多仓成本
	Right      int64 `json:"right"`      // 累计充值（含保险基金注资）− 累计提现
	Long       int64 `json:"long"`       // 多仓合计
	Short      int64 `json:"short"`      // 空仓合计
	Invariants bool  `json:"invariants"` // CheckInvariants 通过
}

// Book 是盘口：两边各几档。
type Book struct {
	Bids []Level `json:"bids"` // 价格从高到低
	Asks []Level `json:"asks"` // 价格从低到高
}

// Level 是盘口的一档。
type Level struct {
	Price  int64 `json:"price"`
	Qty    int64 `json:"qty"`
	Orders int   `json:"orders"`
}

// BookDepth 是盘口每边显示几档。
const BookDepth = 12

// TraderCard 是网页上一个交易员的卡片。
type TraderCard struct {
	ID       uint64 `json:"id"`
	Name     string `json:"name"`
	Mode     string `json:"mode"` // 全仓、逐仓
	Leverage int64  `json:"leverage"`
	Style    string `json:"style"`   // 偏多、偏空、跟趋势
	Deposit  int64  `json:"deposit"` // 初始资金
	Wallet   int64  `json:"wallet"`

	Size            int64 `json:"size"` // 多为正、空为负
	Entry           int64 `json:"entry"`
	Notional        int64 `json:"notional"`
	UPnL            int64 `json:"upnl"`
	Equity          int64 `json:"equity"` // 保证金率的分母：全仓是账户权益（钱包 + 未实现盈亏），逐仓是仓位权益（逐仓保证金 + 未实现盈亏）
	IsolatedMargin  int64 `json:"isolated_margin"`
	MaintMargin     int64 `json:"maint_margin"`
	MarginRatio     int64 `json:"margin_ratio"` // 维持保证金 ÷ 权益，1e-8：到 100% 就强平
	LiqPrice        int64 `json:"liq_price"`    // 强平价格（规则 17），0 表示跌到 0 也不会被强平
	BankruptcyPrice int64 `json:"bankruptcy_price"`
	LiqDistance     int64 `json:"liq_distance"` // 标记价格离强平价格还有多远（1e-8），没有强平价格时是 0

	TakeProfit   *Order  `json:"take_profit,omitempty"` // 挂着的只减仓止盈单
	Liquidations int     `json:"liquidations"`          // 累计被强平几次
	TopUps       int     `json:"top_ups"`               // 重新充值了几次
	WaitUntil    int64   `json:"wait_until,omitempty"`  // 歇到什么时候再进场；0 表示没在歇
	Badges       []Badge `json:"badges,omitempty"`
}

// Order 是一个挂单。
type Order struct {
	Side  string `json:"side"` // 买、卖
	Price int64  `json:"price"`
	Qty   int64  `json:"qty"`
}

// Badge 是卡片上的标记：被强平、部分强平救回来、被 ADL、穿仓，最近一个模拟小时以内的才显示。
type Badge struct {
	Kind string `json:"kind"` // liq、rescued、adl、bankrupt
	Text string `json:"text"`
}

// OtherAccount 是做市商和大户：只显示钱包和仓位。
type OtherAccount struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	Wallet int64  `json:"wallet"`
	Size   int64  `json:"size"`
	Entry  int64  `json:"entry"`
	UPnL   int64  `json:"upnl"`
}

// badgeWindow：卡片上的标记显示多久（模拟时间）。
const badgeWindow = 60 * minute

// State 生成这一步的快照。
func (s *Sim) State() *State {
	sym := s.sym.Name
	m, _ := s.e.Market(sym)
	st := &State{
		Seed: s.cfg.Seed, Steps: s.steps, Time: s.now,
		Symbol: sym, PriceDecimals: s.sym.PriceDecimals, QtyDecimals: s.sym.QtyDecimals, AmountDecimals: 6, RateDecimals: 8,
		Prices: Prices{Index: m.IndexPrice, Mark: m.MarkPrice, Last: m.LastTradePrice,
			P1: s.mark.P1, P2: s.mark.P2, P3: s.mark.P3, Basis: s.basis.Average(), BasisSamples: s.basis.Len()},
		Insurance: s.e.InsuranceFund(),
		Fees:      s.e.FeeBalance(),
		History:   slices.Clone(s.history),
		Markers:   slices.Clone(s.markers),
		Events:    s.events.list(),
		Scenario:  s.scenarioBanner(),
	}
	if s.err != nil {
		st.Halted = s.err.Error()
	}
	for _, src := range s.idx.Sources {
		st.Sources = append(st.Sources, Source{Name: src.Source, Price: src.Price, Weight: src.Weight,
			Verdict: src.Verdict.String(), Kept: src.Verdict == price.Kept, Deviation: src.Deviation})
	}
	est := s.funding.Estimate()
	st.Funding = FundingInfo{Estimate: est.Rate, AvgPremium: est.AvgPremium, Samples: est.Samples, Premium: s.premium, Next: s.next}
	if s.settled != nil {
		last := *s.settled
		st.Funding.Last = &last
	}
	if d, ok := s.e.Depth(sym, BookDepth); ok {
		for _, l := range d.Bids {
			st.Book.Bids = append(st.Book.Bids, Level{l.Price, l.Qty, l.Orders})
		}
		for _, l := range d.Asks {
			st.Book.Asks = append(st.Book.Asks, Level{l.Price, l.Qty, l.Orders})
		}
	}
	st.Recon = s.reconcile()
	for _, t := range s.traders {
		st.Traders = append(st.Traders, s.card(t, m.MarkPrice))
	}
	for _, mk := range s.makers {
		st.Others = append(st.Others, s.other(mk.id, "做市商"))
	}
	st.Others = append(st.Others, s.other(whaleID, "插针时砸盘"))
	return st
}

// card 生成一个交易员的卡片。
func (s *Sim) card(t *trader, mark int64) TraderCard {
	a := s.e.Account(t.id)
	p, _ := s.e.Position(t.id, s.sym.Name)
	c := TraderCard{ID: t.id, Name: t.name, Mode: modeName(t.mode), Leverage: p.Leverage, Style: t.style.String(),
		Deposit: t.deposit, Wallet: a.Wallet, Size: p.Size, Entry: p.EntryPrice, Notional: p.Notional, UPnL: p.UnrealizedPnL,
		IsolatedMargin: p.IsolatedMargin, MaintMargin: p.MaintMargin, LiqPrice: p.LiquidationPrice, BankruptcyPrice: p.BankruptcyPrice,
		Liquidations: t.liqCount, TopUps: t.topUps, WaitUntil: t.waitUntil}
	if p.Size != 0 {
		c.Equity = a.Equity // 全仓：钱包 + Σ 全仓未实现盈亏
		if p.Mode == engine.Isolated {
			c.Equity = p.IsolatedMargin + p.UnrealizedPnL
		}
		c.MarginRatio = marginRatio(p.MaintMargin, c.Equity)
		if p.LiquidationPrice > 0 && mark > 0 {
			c.LiqDistance = fixed.MulDiv(abs(mark-p.LiquidationPrice), engine.RateScale, mark, fixed.Floor)
		}
	} else {
		c.Equity = a.Wallet
	}
	for _, o := range s.e.OpenOrders(t.id) {
		if o.ReduceOnly {
			c.TakeProfit = &Order{Side: sideName(o.Side), Price: o.Price, Qty: o.Remaining}
		}
	}
	recent := func(at int64) bool { return at != 0 && s.now-at <= badgeWindow }
	if recent(t.liqAt) {
		c.Badges = append(c.Badges, Badge{"liq", fmt.Sprintf("%s 被强平（累计 %d 次）", clock(t.liqAt), t.liqCount)})
	}
	if recent(t.rescuedAt) {
		c.Badges = append(c.Badges, Badge{"rescued", clock(t.rescuedAt) + " 部分强平以后救回来了"})
	}
	if recent(t.adlAt) {
		c.Badges = append(c.Badges, Badge{"adl", clock(t.adlAt) + " " + t.adlNote})
	}
	if recent(t.bankruptAt) {
		c.Badges = append(c.Badges, Badge{"bankrupt", clock(t.bankruptAt) + " " + t.bankruptNote})
	}
	return c
}

func (s *Sim) other(id uint64, role string) OtherAccount {
	a := s.e.Account(id)
	p, _ := s.e.Position(id, s.sym.Name)
	return OtherAccount{Name: s.name(id), Role: role, Wallet: a.Wallet, Size: p.Size, Entry: p.EntryPrice, UPnL: p.UnrealizedPnL}
}

// reconcile 做一次资金守恒、多空持仓的核对（和 cmd/perpsim 的 reconcile 一样），再跑一次 CheckInvariants。
func (s *Sim) reconcile() Recon {
	var r Recon
	var wallets, iso, shortCost, longCost int64
	for _, id := range s.e.AccountIDs() {
		a := s.e.Account(id)
		wallets += a.Wallet
		for _, p := range a.Positions {
			iso += p.IsolatedMargin
			if p.Size > 0 {
				r.Long, longCost = r.Long+p.Size, longCost+p.Cost
			} else {
				r.Short, shortCost = r.Short-p.Size, shortCost+p.Cost
			}
		}
	}
	deposited, withdrawn := s.e.Totals()
	r.Left = wallets + iso + s.e.InsuranceFund() + s.e.FeeBalance() + shortCost - longCost
	r.Right = deposited - withdrawn
	r.Conserved = r.Left == r.Right
	r.Invariants = s.err == nil && s.check() == nil
	return r
}
