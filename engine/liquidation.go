package engine

import (
	"cmp"
	"fmt"
	"math"
	"math/big"
	"slices"

	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// ---------- 什么时候查（规则 15）----------

// checkRisk 在每条 CmdMarkPrice、CmdFunding 之后运行：
//
//  1. 按账户 ID 从小到大，检查所有有仓位的账户：全仓看整个账户（规则 7），逐仓看每一个逐仓仓位（规则 8），
//     不健康的按规则 16 强平。查的是所有账户，不只是这个交易对的：两次标记价格之间用户自己的成交、
//     强平过程中别人的强平单吃掉的挂单、ADL，都可能让别的账户变得不健康。
//  2. 一遍查下来只要强平过谁，就再查一遍，直到一遍下来没有要强平的。一定会停：每次强平都会撤掉挂单、
//     或者减少仓位（强平单只会吃掉簿上的挂单，不会新挂单），"仓位 + 挂单"的总量一直在变小。
//  3. 最后处理穿仓：没有仓位、但钱包小于 0 的账户，撤掉它的挂单，由保险基金补到 0；
//     不够就补一部分。穿仓事件同一个缺口只发一次（见 coverBankruptcies）。
//
// 所以处理完以后，所有还有仓位的账户都是健康的（不变量 5），没有仓位的账户不欠钱，
// 除非保险基金已经赔光了（不变量 6）。
func (e *Engine) checkRisk() {
	e.riskChecked = true
	for {
		acted := false
		for _, id := range e.accountIDs() {
			a := e.accounts[id]
			if !e.crossHealthy(a) {
				e.liquidateCross(a)
				acted = true
			}
			for _, sym := range e.names {
				if p := a.positions[sym]; p != nil && p.size != 0 && p.mode == Isolated && !e.isolatedHealthy(p) {
					e.liquidateIsolated(a, p)
					acted = true
				}
			}
		}
		if !acted {
			break
		}
	}
	e.coverBankruptcies()
}

// coverBankruptcies 处理穿仓（规则 15）：没有仓位、钱包小于 0 的账户（比如用户在很薄的盘口里自己平仓，
// 亏损超过了权益），先撤掉它的挂单（它已经没有权益了，挂单保证金无从谈起），再由保险基金补到 0。
//
// 保险基金不够时，没补上的部分留在钱包上，以后每次检查都接着补。穿仓事件只在缺口变了的时候发：
// 保险基金补了一些、或者用户充值让缺口变小了。同一个缺口不重复发（reportedDeficit 记着上次报的是多少）。
func (e *Engine) coverBankruptcies() {
	for _, id := range e.accountIDs() {
		a := e.accounts[id]
		if a.wallet >= 0 || a.hasPosition() {
			a.reportedDeficit = 0 // 不欠钱了（或者还有仓位，不算穿仓）：以后再穿仓就是新的缺口
			continue
		}
		e.cancelOrders(a, "", CancelBankruptcy)
		deficit := -a.wallet
		pay := min(deficit, e.insurance)
		e.insurance -= pay
		e.addWallet(a, pay)
		if rest := deficit - pay; pay > 0 || rest != a.reportedDeficit {
			e.emit(Event{Type: EvBankruptcy, UserID: id, Amount: pay, Deficit: rest, Insurance: e.insurance})
			a.reportedDeficit = rest
		}
	}
}

// ---------- 强平流程（规则 16）----------

// liquidateCross 强平一个全仓账户。每一步之前都按当时的状态重新计算。
func (e *Engine) liquidateCross(a *account) {
	c := e.cross(a)
	e.emit(Event{Type: EvLiquidation, UserID: a.id, Mode: Cross, Equity: a.wallet + c.upnl, MaintMargin: c.mm})

	// 第 1 步：撤掉这个账户所有的挂单，包括逐仓交易对的——全仓权益用的是整个钱包，逐仓挂单占用的保证金也在钱包里，
	// 强平完钱包清零，这些挂单就没有保证金了。撤单不改变权益和维持保证金，所以只撤单救不回来；
	// 必须撤是因为强平单以用户的名义下，簿上还有他自己的挂单就会触发自成交保护，强平单就成交不了。
	e.cancelOrders(a, "", CancelLiquidation)

	// 第 2 步：分档部分强平。每次挑第 2 档或更高的全仓仓位里维持保证金最大的那个，减到上一档的上限；
	// 健康了就停，剩下的仓位和保证金还是用户的。订单簿接不住（一点都没成交）就直接全部强平
	for !e.crossHealthy(a) {
		p := e.pickCross(a, true)
		if p == nil || !e.partialLiquidate(a, p) {
			break
		}
	}
	if e.crossHealthy(a) {
		e.emit(Event{Type: EvLiquidationDone, UserID: a.id, Mode: Cross, Reason: LiquidationRescued})
		return
	}

	// 第 3–5 步：全部强平，维持保证金大的仓位先平。每个仓位都会平干净：订单簿、保险基金接不住的由 ADL 兜底
	for p := e.pickCross(a, false); p != nil; p = e.pickCross(a, false) {
		e.closeAll(a, p)
	}

	// 第 6 步：钱包里剩下的正余额转进保险基金（强平清算费）。按破产价格成交时权益正好是 0，
	// 剩下的就是强平单比破产价格成交得好的那部分
	fee := max(a.wallet, 0)
	e.addWallet(a, -fee)
	e.insurance += fee
	e.emit(Event{Type: EvLiquidationDone, UserID: a.id, Mode: Cross, Reason: LiquidationClosed, Amount: fee})
}

// liquidateIsolated 强平一个逐仓仓位，只动这个仓位和它的逐仓保证金，不碰钱包。
func (e *Engine) liquidateIsolated(a *account, p *position) {
	m := e.markets[p.symbol]
	e.emit(Event{Type: EvLiquidation, UserID: a.id, Symbol: p.symbol, Mode: Isolated, Equity: e.isolatedEquity(p),
		MaintMargin: m.maintMargin(m.notional(m.mark, p.size))})

	// 第 1 步：撤掉这个交易对的挂单（理由同上：强平单不能撞上自己的挂单）
	e.cancelOrders(a, p.symbol, CancelLiquidation)

	// 第 2 步：分档部分强平
	for !e.isolatedHealthy(p) {
		if m.tier(m.notional(m.mark, p.size)) == 0 || !e.partialLiquidate(a, p) {
			break
		}
	}
	if e.isolatedHealthy(p) {
		e.emit(Event{Type: EvLiquidationDone, UserID: a.id, Symbol: p.symbol, Mode: Isolated, Reason: LiquidationRescued})
		return
	}

	// 第 3–5 步
	e.closeAll(a, p)

	// 第 6 步：剩下的逐仓保证金转进保险基金
	e.touchPos(a, p)
	rest := p.isoMargin
	p.isoMargin = 0
	fee := max(rest, 0)
	e.insurance += fee
	if rest < 0 {
		// 只有极端情况才会走到这里：资金费把逐仓保证金扣成了很大的负数，破产价格被夹到了 1 tick。
		// 先由保险基金补，不够的记到钱包上，之后按穿仓处理（规则 15）
		cover := min(-rest, e.insurance)
		e.insurance -= cover
		e.addWallet(a, rest+cover)
	}
	e.emit(Event{Type: EvLiquidationDone, UserID: a.id, Symbol: p.symbol, Mode: Isolated, Reason: LiquidationClosed, Amount: fee})
}

// pickCross 挑全仓账户里维持保证金最大的仓位，一样大时按交易对名排序（e.names 已经排好序，严格大于才替换）。
// highTierOnly 为真时只在第 2 档或更高的仓位里挑（部分强平用）。没有可挑的返回 nil。
func (e *Engine) pickCross(a *account, highTierOnly bool) *position {
	var best *position
	var bestMM int64
	for _, sym := range e.names {
		p := a.positions[sym]
		if p == nil || p.size == 0 || p.mode != Cross {
			continue
		}
		m := e.markets[sym]
		n := m.notional(m.mark, p.size)
		if highTierOnly && m.tier(n) == 0 {
			continue
		}
		if mm := m.maintMargin(n); best == nil || mm > bestMM {
			best, bestMM = p, mm
		}
	}
	return best
}

// partialLiquidate 是第 2 步的一次：把第 2 档或更高的仓位减到上一档的上限（至少减一个步长），
// 强平单价格用破产价格。返回有没有成交——一点都没成交说明订单簿接不住，交给第 3 步。
// 一步就要把整个仓位平掉的（价格高到一个步长就超过上一档的上限）也交给第 3 步。
func (e *Engine) partialLiquidate(a *account, p *position) bool {
	m := e.markets[p.symbol]
	t := m.tier(m.notional(m.mark, p.size))
	if t == 0 {
		return false
	}
	keep := fixed.Div(m.cfg.Tiers[t-1].MaxNotional, fixed.Mul(m.mark, m.scale), fixed.Floor) // 上一档上限能装下的最大数量
	qty := max(abs(p.size)-keep, 1)
	if qty >= abs(p.size) {
		return false
	}
	bp := e.bankruptcyPrice(a, p)
	i := e.emitStep(Event{Type: EvPartialLiq, UserID: a.id, Symbol: p.symbol, Mode: p.mode, Side: closeSide(p.size),
		Price: bp, BankruptcyPrice: bp, Qty: qty, MarkPrice: m.mark})
	id, filled := e.liquidationOrder(a, p, bp, qty, 0)
	e.cur.events[i].OrderID, e.cur.events[i].FilledQty = id, filled
	return filled > 0
}

// closeAll 把一个仓位全部平掉：第 3 步按破产价格下 IOC 单；第 4 步订单簿接不住的部分由保险基金接手；
// 第 5 步还剩的按 ADL 排名从反方向的仓位里减。每一步之前都重新算破产价格。
func (e *Engine) closeAll(a *account, p *position) {
	m := e.markets[p.symbol]
	side := closeSide(p.size)

	// 第 3 步：以用户的名义下 IOC 限价单，价格 = 破产价格。多仓卖出价不低于 BP，空仓买入价不高于 BP，
	// 所以成交以后权益不会小于 0
	bp, qty := e.bankruptcyPrice(a, p), abs(p.size)
	i := e.emitStep(Event{Type: EvFullLiq, UserID: a.id, Symbol: p.symbol, Mode: p.mode, Side: side,
		Price: bp, BankruptcyPrice: bp, Qty: qty, MarkPrice: m.mark})
	id, filled := e.liquidationOrder(a, p, bp, qty, 0)
	e.cur.events[i].OrderID, e.cur.events[i].FilledQty = id, filled

	// 第 4 步：保险基金接手。价格放宽到"保险基金正好赔光"的价格：多仓 BP − floor(保险基金 ÷ (剩余数量 × Scale))，
	// 空仓 BP + floor(…)。比 BP 差的每一笔，差额由保险基金补给这个仓位，所以剩下部分的破产价格不变
	if p.size != 0 && e.insurance > 0 {
		bp, qty = e.bankruptcyPrice(a, p), abs(p.size)
		if off := fixed.Div(e.insurance, fixed.Mul(qty, m.scale), fixed.Floor); off > 0 {
			price := min(bp+off, MaxPrice)
			if side == matching.Sell {
				price = max(bp-off, 1)
			}
			before := e.insurance
			i := e.emitStep(Event{Type: EvInsurancePayout, UserID: a.id, Symbol: p.symbol, Mode: p.mode, Side: side,
				Price: price, BankruptcyPrice: bp, Qty: qty, MarkPrice: m.mark})
			id, filled := e.liquidationOrder(a, p, price, qty, bp)
			ev := &e.cur.events[i]
			ev.OrderID, ev.FilledQty, ev.Amount, ev.Insurance = id, filled, before-e.insurance, e.insurance
		}
	}

	// 第 5 步：自动减仓
	if p.size != 0 {
		e.adl(a, p, e.bankruptcyPrice(a, p))
	}
}

// emitStep 发出一个强平步骤的事件，返回它的下标：强平单撮合完以后再把成交数量填回去，
// 这样事件的顺序是"步骤 → 这一步的成交"，读起来和处理的顺序一致。
func (e *Engine) emitStep(ev Event) int {
	e.emit(ev)
	return len(e.cur.events) - 1
}

// liquidationOrder 以用户的名义下一个 IOC 强平单，逐笔结算：被强平的一方不收手续费、已实现盈亏记到抵押品上
// （fillLiquidation）；maker 照常结算、照常付手续费。subsidyBase > 0 时是第 4 步：比它差的成交由保险基金补差价。
// 返回强平单的订单 ID 和成交数量。
func (e *Engine) liquidationOrder(a *account, p *position, price, qty, subsidyBase int64) (uint64, int64) {
	m := e.markets[p.symbol]
	side := closeSide(p.size)
	id := e.newOrderID()
	r, err := m.book.Place(matching.Order{ID: id, UserID: a.id, Side: side, Type: matching.Limit, TIF: matching.IOC,
		Price: price, Qty: qty})
	if err != nil {
		panic(fmt.Sprintf("engine: 强平单被撮合拒绝了：%v", err))
	}
	if r.SelfTradePrevented {
		panic(fmt.Sprintf("engine: 强平前已经撤掉了账户 %d 在 %s 的挂单，强平单却撞上了自己的挂单", a.id, p.symbol))
	}
	makers := make([]*account, 0, len(r.Trades))
	for _, tr := range r.Trades {
		maker, ma := e.makerOf(tr)
		e.applyFill(a, m, side, tr.Price, tr.Qty, fillLiquidation)
		var payout int64
		if subsidyBase > 0 {
			diff := tr.Price - subsidyBase // 空仓买回来，价格比 BP 高就是差
			if side == matching.Sell {
				diff = subsidyBase - tr.Price // 多仓卖出去，价格比 BP 低就是差
			}
			if diff > 0 {
				payout = fixed.Mul(fixed.Mul(diff, tr.Qty), m.scale) // |BP − 成交价| × 数量 × Scale
				e.insurance -= payout
				e.addCollateral(a, p, payout)
			}
		}
		makerFee := e.fillMaker(m, ma, maker, tr)
		m.lastTrade = tr.Price
		e.emit(Event{Type: EvTrade, Symbol: m.cfg.Name, Price: tr.Price, Qty: tr.Qty,
			TakerOrderID: id, TakerUserID: a.id, MakerOrderID: maker.ID, MakerUserID: ma.id,
			TakerSide: side, MakerFee: makerFee, Liquidation: true, Amount: payout})
		e.finishMaker(ma, maker)
		makers = append(makers, ma)
	}
	// 被吃掉挂单的账户仓位变了，清理它们的只减仓单；被强平的账户已经没有挂单了
	e.trimReduceOnly(m, makers...)
	return id, r.FilledQty
}

// addCollateral 把钱加到仓位的抵押品上：逐仓加到逐仓保证金，全仓加到钱包。
func (e *Engine) addCollateral(a *account, p *position, amount int64) {
	if p.mode == Isolated {
		e.touchPos(a, p)
		p.isoMargin += amount
		return
	}
	e.addWallet(a, amount)
}

// ---------- 自动减仓（ADL，规则 16 第 5 步）----------

// adl 把被强平的仓位剩下的部分按 ADL 排名从反方向的仓位里减掉：成交价 = 破产价格，不经过订单簿，不收手续费。
// 多空持仓量相等（不变量 1），反方向的仓位加起来一定够。被减仓的账户之后清理只减仓挂单（规则 13）。
func (e *Engine) adl(a *account, p *position, bp int64) {
	m := e.markets[p.symbol]
	side := closeSide(p.size)
	for i, c := range e.adlRanking(m, p.size < 0, a.id) {
		if p.size == 0 {
			break
		}
		b := e.accounts[c.UserID]
		q := min(abs(p.size), abs(c.Size))
		e.applyFill(a, m, side, bp, q, fillLiquidation)
		e.applyFill(b, m, closeSide(c.Size), bp, q, fillADL)
		e.emit(Event{Type: EvADL, UserID: a.id, Counterparty: b.id, Symbol: p.symbol, Side: side, Price: bp,
			BankruptcyPrice: bp, Qty: q, MarkPrice: m.mark, Rank: i + 1, Score: c.Score})
		e.trimReduceOnly(m, b)
	}
	if p.size != 0 {
		panic(fmt.Sprintf("engine: %s 反方向的仓位不够 ADL，多空持仓量对不上", p.symbol))
	}
}

// ADLEntry 是 ADL 排名里的一个仓位。
type ADLEntry struct {
	UserID        uint64     `json:"user_id"`
	Mode          MarginMode `json:"mode"`
	Size          int64      `json:"size"`
	UnrealizedPnL int64      `json:"unrealized_pnl"`
	Cost          int64      `json:"cost"`
	Notional      int64      `json:"notional"` // 按标记价格
	Equity        int64      `json:"equity"`   // 全仓用账户权益，逐仓用仓位权益
	// Score 是排名分数 × 1e8，只用来显示：权益 ≤ 0 又在赚钱时是 MaxInt64。排序用的是精确的分数比较（score）
	Score int64 `json:"score"`

	score adlScore
}

// adlRanking 返回 long 方向（true 是多仓、false 是空仓）的所有仓位，按 ADL 排名从先到后，跳过账户 exclude。
//
// 排名分数（规则 16 第 5 步）：uPnL > 0 时 = 盈利率 × 有效杠杆，否则 = 盈利率 ÷ 有效杠杆；
// 盈利率 = uPnL ÷ Cost，有效杠杆 = notional(mark) ÷ 权益。分数高的先减，一样时账户 ID 小的先减。
// 赚得越多、杠杆越高越先被减：他们最有能力、也最应该承担穿仓的损失。
func (e *Engine) adlRanking(m *market, long bool, exclude uint64) []ADLEntry {
	var out []ADLEntry
	for _, id := range e.accountIDs() {
		a := e.accounts[id]
		p := a.positions[m.cfg.Name]
		if id == exclude || p == nil || p.size == 0 || (p.size > 0) != long {
			continue
		}
		equity := e.isolatedEquity(p)
		if p.mode == Cross {
			equity = e.crossEquity(a)
		}
		ent := ADLEntry{UserID: id, Mode: p.mode, Size: p.size, UnrealizedPnL: m.upnl(p), Cost: p.cost,
			Notional: m.notional(m.mark, p.size), Equity: equity}
		ent.score = newADLScore(ent.UnrealizedPnL, ent.Cost, ent.Notional, ent.Equity)
		ent.Score = ent.score.display()
		out = append(out, ent)
	}
	slices.SortFunc(out, func(x, y ADLEntry) int {
		return cmp.Or(y.score.cmp(x.score), cmp.Compare(x.UserID, y.UserID))
	})
	return out
}

// adlScore 是精确的排名分数 num/den（den > 0）。分子分母都是两个 int64 的乘积，可能超过 int64，
// 比较时还要交叉相乘，所以用 math/big：排名只看大小，精确比较才不会因为舍入出现假的并列或者顺序错误。
type adlScore struct {
	num, den *big.Int
	inf      bool // 正无穷：在赚钱，但权益 ≤ 0，有效杠杆是无穷大
}

func newADLScore(upnl, cost, notional, equity int64) adlScore {
	switch {
	case equity <= 0 && upnl > 0:
		return adlScore{inf: true}
	case equity <= 0:
		// 有效杠杆无穷大，盈利率 ÷ 无穷大 = 0
		return adlScore{num: big.NewInt(0), den: big.NewInt(1)}
	case upnl > 0:
		// (uPnL ÷ Cost) × (notional ÷ 权益)
		return adlScore{num: bigMul(upnl, notional), den: bigMul(cost, equity)}
	default:
		// (uPnL ÷ Cost) ÷ (notional ÷ 权益)
		return adlScore{num: bigMul(upnl, equity), den: bigMul(cost, notional)}
	}
}

func (s adlScore) cmp(t adlScore) int {
	switch {
	case s.inf && t.inf:
		return 0
	case s.inf:
		return 1
	case t.inf:
		return -1
	}
	return new(big.Int).Mul(s.num, t.den).Cmp(new(big.Int).Mul(t.num, s.den))
}

// display 把分数换成 × 1e8 的整数（向下取整），超出 int64 的夹到边上。
func (s adlScore) display() int64 {
	if s.inf {
		return math.MaxInt64
	}
	q := new(big.Int).Mul(s.num, big.NewInt(RateScale))
	q.Div(q, s.den) // 欧几里得除法，den > 0 时就是向下取整
	switch {
	case q.IsInt64():
		return q.Int64()
	case q.Sign() > 0:
		return math.MaxInt64
	default:
		return math.MinInt64
	}
}

func bigMul(a, b int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
}
