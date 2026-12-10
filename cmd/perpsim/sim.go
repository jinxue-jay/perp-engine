package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
	"github.com/jinxue-jay/perp-engine/price"
)

const minute int64 = 60_000

// Stats 是一个场景跑下来的统计，测试用它检查关键事件有没有出现。
type Stats struct {
	Events       map[engine.EventType]int // 每种事件出现了几次
	Payouts      int                      // 保险基金真的赔了钱的次数（规则 16 第 4 步）
	PartialFills int                      // 部分强平有成交的次数（第 2 步）
	Rescued      int                      // 部分强平以后恢复健康的次数
	Liquidated   []string                 // 被强平的账户（逐仓写成"名字/逐仓"），按发生的先后
	Funding      []price.Funding          // 每次结算的资金费率
	InsuranceIn  int64                    // 保险基金收到的强平清算费（规则 16 第 6 步）
	InsuranceOut int64                    // 保险基金赔出去的钱：第 4 步的差价加上穿仓补贴

	// 场景结束时的状态
	Err       error            // 最后一次 CheckInvariants 的结果
	Insurance int64            // 保险基金余额
	Wallets   map[string]int64 // 每个账户的钱包，按名字
}

// Sim 把引擎、模拟行情源和价格服务接在一起，一秒一秒往前走。只模拟 BTC-USDT-PERP 一个交易对。
//
// 每一秒先执行剧本里这一秒的动作（做市商报价、用户下单），再跑一遍价格服务：
// 算指数；整分钟采样基差和溢价；到了结算时间结算资金费率；指数这次更新了就发 CmdMarkPrice，刚结算的话再发 CmdFunding。
// 价格服务的循环和 docs/价格与资金费率.md 第 5 节一字不差。
type Sim struct {
	w     io.Writer
	e     *engine.Engine
	cfg   engine.SymbolConfig
	names map[uint64]string
	feed  *price.Feed
	start int64
	now   int64
	tick  price.FeedTick // 这一秒的行情：真实价格和各个来源的报价

	// 价格服务的状态（每个交易对一套，这里只有 BTC）
	basis    price.BasisTracker
	funding  price.FundingTracker
	index    int64             // 最近一次算出来的指数；0 表示还没有
	lastRate int64             // 上一期的资金费率
	next     int64             // 下次结算时间
	idx      price.IndexResult // 这一秒的指数计算结果（打印过滤了哪些来源）
	mark     price.MarkResult  // 最近一次算出来的标记价格
	premiums []int64           // 这一期的溢价采样，打印资金费率怎么来的
	sample   minuteSample      // 最近一次整分钟采样

	makers []*maker
	stats  *Stats

	// onFunding 在资金费结算以后调用（场景 1 用它讲资金费率怎么来的、谁付谁收）
	onFunding func(f price.Funding, samples []int64, res engine.Result)
}

// minuteSample 是一次整分钟采样用到的数，打印用。
type minuteSample struct {
	bid, ask, impactBid, impactAsk int64
	okBid, okAsk, okIB, okIA       bool
	premium                        int64
}

func newSim(w io.Writer, feed price.FeedConfig) *Sim {
	s := &Sim{
		w: w, e: engine.New(engine.DefaultSymbols()), names: make(map[uint64]string),
		feed: price.NewFeed(feed), start: feed.Start, now: feed.Start, // 开户这些准备工作也算在开始的那一秒
		next:  price.NextFundingTime(feed.Start),
		stats: &Stats{Events: make(map[engine.EventType]int)},
	}
	for _, c := range engine.DefaultSymbols() {
		if c.Name == engine.BTCUSDT {
			s.cfg = c
		}
	}
	s.funding.Cap = s.cfg.FundingRateCap() // 资金费率上限按交易对算（设计.md 第 6 节）
	return s
}

// run 一秒一秒往前走到 end（含）。before 在价格服务之前执行（剧本动作），after 在之后执行（打印报告），都可以是 nil。
func (s *Sim) run(end int64, before, after func(now int64)) {
	for s.now < end {
		s.tick = s.feed.Next()
		s.now = s.tick.Time
		if before != nil {
			before(s.now)
		}
		s.priceService()
		if after != nil {
			after(s.now)
		}
	}
}

// priceService 是 docs/价格与资金费率.md 第 5 节的那一圈循环。
func (s *Sim) priceService() {
	sym := s.cfg.Name
	s.idx = price.Index(s.tick.Quotes, s.now)
	if s.idx.OK {
		s.index = s.idx.Price // 不 OK 就沿用上一次的
	}
	if s.index == 0 {
		return // 一次都没算出过指数：什么都做不了
	}

	// 每到整分钟：采样基差和溢价。结算时刻的这个采样还属于结束的这一期（先采样、再结算）
	if s.now%minute == 0 {
		var m minuteSample
		m.bid, m.ask, m.okBid, m.okAsk = s.e.BestBidAsk(sym)
		s.basis.Sample(m.bid, m.ask, m.okBid, m.okAsk, s.index)
		m.impactBid, m.impactAsk, m.okIB, m.okIA = s.e.ImpactPrices(sym, s.cfg.ImpactNotional) // 名义价值单位 1e-6 USDT
		m.premium = price.PremiumIndex(m.impactBid, m.impactAsk, m.okIB, m.okIA, s.index)
		s.funding.Add(m.premium)
		s.premiums = append(s.premiums, m.premium)
		s.sample = m
	}

	// 到了结算时间：算出这一期的资金费率，它马上成为 P1 用的"上一期资金费率"
	var settled *price.Funding
	var samples []int64
	if s.now >= s.next {
		f := s.funding.Settle()
		settled, samples = &f, s.premiums
		s.premiums = nil
		s.lastRate = f.Rate
		s.next = price.NextFundingTime(s.now)
		s.stats.Funding = append(s.stats.Funding, f)
	}

	// 指数这次更新了：算标记价格，发 CmdMarkPrice。没更新就不发，引擎里的标记价格保持不变
	if s.idx.OK {
		last, _ := s.e.LastTradePrice(sym) // 还没有成交时是 0，Mark 会用指数代替
		s.mark = price.Mark(price.MarkInput{Now: s.now, Index: s.index, LastFundingRate: s.lastRate,
			BasisAverage: s.basis.Average(), LastPrice: last})
		s.narrateRisk(s.apply(engine.Command{Type: engine.CmdMarkPrice, Symbol: sym, IndexPrice: s.index,
			MarkPrice: s.mark.Price}))
	}
	// 刚结算的话，再发 CmdFunding：引擎按刚才那条 CmdMarkPrice 的标记价格收付资金费
	if settled != nil {
		res := s.apply(engine.Command{Type: engine.CmdFunding, Symbol: sym, FundingRate: settled.Rate})
		if s.onFunding != nil {
			s.onFunding(*settled, samples, res)
		}
		s.narrateRisk(res)
	}
}

// apply 给命令编号、盖上当前时间，交给引擎。每条命令之后都做一次全量对账：对不上就是 bug，直接 panic。
func (s *Sim) apply(cmd engine.Command) engine.Result {
	cmd.Seq, cmd.Time = s.e.LastSeq()+1, s.now
	res := s.e.Apply(cmd)
	if err := s.e.CheckInvariants(); err != nil {
		panic(fmt.Sprintf("perpsim：%s 命令 %+v 之后对账失败：%v", clock(s.now), cmd, err))
	}
	for _, ev := range res.Events {
		s.stats.Events[ev.Type]++
	}
	return res
}

// must 要求剧本里的命令不被拒绝：被拒绝说明剧本写错了。
func (s *Sim) must(res engine.Result) engine.Result {
	if res.Rejected != "" {
		panic(fmt.Sprintf("perpsim：%s 剧本里的命令被拒绝了：%s", clock(s.now), res.Rejected))
	}
	return res
}

// ---------- 账户和下单 ----------

// account 建一个账户：取名、充值、设置杠杆和模式。
func (s *Sim) account(id uint64, name string, deposit, leverage int64, mode engine.MarginMode) {
	s.names[id] = name
	s.must(s.apply(engine.Command{Type: engine.CmdDeposit, UserID: id, Amount: deposit}))
	s.must(s.apply(engine.Command{Type: engine.CmdSetLeverage, UserID: id, Symbol: s.cfg.Name, Leverage: leverage}))
	if mode == engine.Isolated {
		s.must(s.apply(engine.Command{Type: engine.CmdSetMarginMode, UserID: id, Symbol: s.cfg.Name, MarginMode: mode}))
	}
}

func (s *Sim) name(id uint64) string {
	if n, ok := s.names[id]; ok {
		return n
	}
	return fmt.Sprintf("账户%d", id)
}

// trade 让用户吃单：下一个 IOC 限价单，价格比标记价格差 0.3%（买单高 0.3%、卖单低 0.3%），打印成交均价和手续费。
// 下单成本按吃到的每一档算（规则 12.6），比标记价格差的那部分算开仓亏损，所以开仓要比初始保证金多留一点钱。
// reduceOnly 为真时是只减仓单，不占保证金。
func (s *Sim) trade(id uint64, side matching.Side, qty int64, reduceOnly bool, what, how string) {
	limit := fixed.MulDiv(s.mark.Price, engine.RateScale+300_000, engine.RateScale, fixed.Floor)
	if side == matching.Sell {
		limit = fixed.MulDiv(s.mark.Price, engine.RateScale-300_000, engine.RateScale, fixed.Ceil)
	}
	res := s.must(s.apply(engine.Command{Type: engine.CmdPlaceOrder, UserID: id, Symbol: s.cfg.Name, Side: side,
		OrderType: matching.Limit, TIF: matching.IOC, Price: limit, Qty: qty, ReduceOnly: reduceOnly}))
	var filled, value, fees int64
	for _, ev := range res.Events {
		if ev.Type == engine.EvTrade && ev.TakerOrderID == res.OrderID {
			filled += ev.Qty
			value += ev.Price * ev.Qty
			fees += ev.TakerFee
		}
	}
	if filled == 0 {
		s.say("%s %s %s BTC（%s）：一笔都没成交", s.name(id), what, s.qty(qty), how)
		return
	}
	avg := fixed.Div(value, filled, fixed.Round)
	s.say("%s %s %s BTC（%s）：成交均价 %s，taker 手续费 %s USDT", s.name(id), what, s.qty(filled), how, s.px(avg), usdt(fees))
}

// limit 让用户挂一个 GTC 限价单，返回订单 ID。
func (s *Sim) limit(id uint64, side matching.Side, price, qty int64, reduceOnly bool) uint64 {
	return s.must(s.apply(engine.Command{Type: engine.CmdPlaceOrder, UserID: id, Symbol: s.cfg.Name, Side: side,
		OrderType: matching.Limit, Price: price, Qty: qty, ReduceOnly: reduceOnly})).OrderID
}

// ---------- 做市商 ----------

// maker 是一个做市账户：每隔 every 秒撤掉自己的报价，围着参考价重新挂一个阶梯。
type maker struct {
	id      uint64
	levels  int   // 每边挂几档
	size    int64 // 每档的数量（步长）
	spread  int64 // 第一档离参考价多远，1e-8
	gap     int64 // 档与档之间隔多远，1e-8
	premium int64 // 参考价 = 真实价格 × (1 + premium)。合约比现货贵，溢价和资金费率才是正的
	thin    bool  // 稀薄模式：只在离参考价 3%–5% 的地方挂几笔小单（暴跌时做市商撤退）
}

// requote 撤掉所有做市商的报价，再按各自的参数重新挂。先全部撤掉再挂，新报价不会和别人的旧报价撞上。
// 报价都是 Post-only：做市商只挂单、不吃单；超出价格带的档位跳过。
func (s *Sim) requote() {
	for _, mk := range s.makers {
		for _, o := range s.e.OpenOrders(mk.id) {
			s.apply(engine.Command{Type: engine.CmdCancelOrder, UserID: mk.id, OrderID: o.ID})
		}
	}
	m, _ := s.e.Market(s.cfg.Name)
	if m.MarkPrice == 0 {
		return // 还没有标记价格，不能下单（规则 12.2）
	}
	lo := fixed.MulDiv(m.MarkPrice, engine.RateScale-s.cfg.PriceBand, engine.RateScale, fixed.Ceil)
	hi := fixed.MulDiv(m.MarkPrice, engine.RateScale+s.cfg.PriceBand, engine.RateScale, fixed.Floor)
	for _, mk := range s.makers {
		ref := fixed.MulDiv(s.tick.Fair, engine.RateScale+mk.premium, engine.RateScale, fixed.Round)
		for i := range mk.levels {
			off, size := mk.spread+int64(i)*mk.gap, mk.size
			if mk.thin {
				off, size = 3_000_000+int64(i)*1_000_000, max(mk.size/5, 1) // 3%、4%、5%，数量只有平时的五分之一
			}
			bid := fixed.MulDiv(ref, engine.RateScale-off, engine.RateScale, fixed.Floor)
			ask := fixed.MulDiv(ref, engine.RateScale+off, engine.RateScale, fixed.Ceil)
			for _, q := range []struct {
				side  matching.Side
				price int64
			}{{matching.Buy, bid}, {matching.Sell, ask}} {
				if q.price < lo || q.price > hi {
					continue
				}
				s.apply(engine.Command{Type: engine.CmdPlaceOrder, UserID: mk.id, Symbol: s.cfg.Name, Side: q.side,
					OrderType: matching.Limit, TIF: matching.PostOnly, Price: q.price, Qty: size})
			}
		}
	}
}

// ---------- 打印 ----------

func (s *Sim) say(format string, args ...any) {
	fmt.Fprintf(s.w, "[%s] %s\n", clock(s.now), fmt.Sprintf(format, args...))
}

func (s *Sim) note(format string, args ...any) {
	fmt.Fprintf(s.w, "           %s\n", fmt.Sprintf(format, args...))
}

func (s *Sim) title(t string) {
	fmt.Fprintf(s.w, "%s\n%s\n", t, strings.Repeat("=", 60))
}

func (s *Sim) px(p int64) string  { return decimal(p, s.cfg.PriceDecimals) }
func (s *Sim) qty(q int64) string { return decimal(q, s.cfg.QtyDecimals) }

// liqPrice 打印强平价格（规则 17）：0 表示价格跌到 0 也不会被强平。
func (s *Sim) liqPrice(p int64) string {
	if p == 0 {
		return "无（跌到 0 也不会被强平）"
	}
	return s.px(p)
}

func sideName(side matching.Side) string {
	if side == matching.Buy {
		return "买"
	}
	return "卖"
}

func modeName(m engine.MarginMode) string {
	if m == engine.Isolated {
		return "逐仓"
	}
	return "全仓"
}

// narrateRisk 把一条 CmdMarkPrice 或 CmdFunding 引发的强平、ADL、穿仓一步一步讲出来（规则 15–18）。
func (s *Sim) narrateRisk(res engine.Result) {
	inADL := false
	for _, ev := range res.Events {
		switch ev.Type {
		case engine.EvLiquidation:
			inADL = false
			who := s.name(ev.UserID)
			if ev.Mode == engine.Isolated {
				who += "/逐仓"
			}
			s.stats.Liquidated = append(s.stats.Liquidated, who)
			s.say("强平 %s（%s）：权益 %s ≤ 维持保证金 %s，标记价格 %s", s.name(ev.UserID), modeName(ev.Mode),
				usdt(ev.Equity), usdt(ev.MaintMargin), s.px(s.mark.Price))
		case engine.EvOrderDone:
			switch ev.Reason {
			case engine.CancelLiquidation:
				ro := ""
				if ev.ReduceOnly {
					ro = "（只减仓）"
				}
				s.note("第 1 步 撤单：撤掉%s单 %s @ %s%s。撤单不改变权益和维持保证金，救不回来，接着往下走",
					sideName(ev.Side), s.qty(ev.Qty-ev.FilledQty), s.px(ev.Price), ro)
			case engine.CancelBankruptcy:
				s.note("撤掉穿仓账户 %s 的挂单 %s @ %s", s.name(ev.UserID), s.qty(ev.Qty-ev.FilledQty), s.px(ev.Price))
			}
		case engine.EvPartialLiq:
			if ev.FilledQty > 0 {
				s.stats.PartialFills++
			}
			s.note("第 2 步 分档部分强平：仓位在第 2 档以上，按破产价格 %s 下 IOC 单%s出 %s BTC（减到上一档的上限），订单簿接住 %s",
				s.px(ev.BankruptcyPrice), sideName(ev.Side), s.qty(ev.Qty), s.qty(ev.FilledQty))
		case engine.EvFullLiq:
			s.note("第 3 步 全部强平：按破产价格 %s 下 IOC 单%s出 %s BTC，订单簿接住 %s",
				s.px(ev.BankruptcyPrice), sideName(ev.Side), s.qty(ev.Qty), s.qty(ev.FilledQty))
		case engine.EvTrade:
			if ev.Liquidation {
				extra := ""
				if ev.Amount > 0 {
					extra = fmt.Sprintf("，比破产价格差，保险基金补 %s", usdt(ev.Amount))
				}
				s.note("    成交 %s @ %s（对手 %s）%s", s.qty(ev.Qty), s.px(ev.Price), s.name(ev.MakerUserID), extra)
			}
		case engine.EvInsurancePayout:
			if ev.Amount > 0 {
				s.stats.Payouts++
			}
			s.stats.InsuranceOut += ev.Amount
			s.note("第 4 步 保险基金接手：价格放宽到 %s（保险基金正好赔光的价格），成交 %s，赔付 %s，保险基金剩 %s",
				s.px(ev.Price), s.qty(ev.FilledQty), usdt(ev.Amount), usdt(ev.Insurance))
		case engine.EvADL:
			if !inADL {
				s.note("第 5 步 ADL：剩下的仓位按破产价格 %s 从反方向的仓位里减，排名 = 盈利率 × 有效杠杆，高的先减", s.px(ev.Price))
				inADL = true
			}
			s.note("    第 %d 名 %s（分数 %s）被减仓 %s BTC", ev.Rank, s.name(ev.Counterparty), score(ev.Score), s.qty(ev.Qty))
		case engine.EvLiquidationDone:
			s.stats.InsuranceIn += ev.Amount
			if ev.Reason == engine.LiquidationRescued {
				s.stats.Rescued++
				s.note("部分强平以后恢复健康，停在第 2 步：剩下的仓位和保证金还是 %s 的", s.name(ev.UserID))
			} else if ev.Amount > 0 {
				s.note("第 6 步 结束：仓位清零，剩下的保证金 %s 作为清算费进保险基金（成交价比精确的破产价格好的那部分）", usdt(ev.Amount))
			} else {
				s.note("第 6 步 结束：仓位清零，没有剩余的保证金")
			}
		case engine.EvBankruptcy:
			s.stats.InsuranceOut += ev.Amount
			s.say("穿仓 %s：保险基金补 %s，还差 %s", s.name(ev.UserID), usdt(ev.Amount), usdt(ev.Deficit))
		case engine.EvInsurance:
			s.note("保险基金 %s → %s（%s）", usdt(ev.Insurance-ev.Amount), usdt(ev.Insurance), signed(ev.Amount))
		}
	}
}

// ---------- 汇总和核对 ----------

// accounts 打印每个账户的钱包和仓位。
func (s *Sim) accounts(ids ...uint64) {
	for _, id := range ids {
		a := s.e.Account(id)
		p, _ := s.e.Position(id, s.cfg.Name)
		line := fmt.Sprintf("%-6s 钱包 %12s", s.name(id), usdt(a.Wallet))
		if p.Size == 0 {
			line += "，没有仓位"
		} else {
			dir := "多"
			if p.Size < 0 {
				dir = "空"
			}
			line += fmt.Sprintf("，%s%s %s BTC，开仓均价 %s，未实现盈亏 %s", modeName(p.Mode), dir, s.qty(abs(p.Size)),
				s.px(p.EntryPrice), signed(p.UnrealizedPnL))
			if p.Mode == engine.Isolated {
				line += "，逐仓保证金 " + usdt(p.IsolatedMargin)
			}
			line += "，强平价格 " + s.liqPrice(p.LiquidationPrice)
		}
		s.note("%s", line)
	}
}

// reconcile 在场景结束时做一次全量对账，把"资金守恒""多空持仓相等"两条打印出来。
func (s *Sim) reconcile() error {
	err := s.e.CheckInvariants()
	deposited, withdrawn := s.e.Totals()
	var wallets, iso, shortCost, longCost, long, short int64
	for _, id := range s.e.AccountIDs() {
		a := s.e.Account(id)
		wallets += a.Wallet
		for _, p := range a.Positions {
			iso += p.IsolatedMargin
			if p.Size > 0 {
				long, longCost = long+p.Size, longCost+p.Cost
			} else {
				short, shortCost = short-p.Size, shortCost+p.Cost
			}
		}
	}
	ins, fees := s.e.InsuranceFund(), s.e.FeeBalance()
	left := wallets + iso + ins + fees + shortCost - longCost
	s.say("核对（设计.md 第 10 节）")
	s.note("资金守恒：钱包 %s + 逐仓保证金 %s + 保险基金 %s + 手续费 %s + 空仓成本 %s − 多仓成本 %s = %s",
		usdt(wallets), usdt(iso), usdt(ins), usdt(fees), usdt(shortCost), usdt(longCost), usdt(left))
	s.note("          累计充值 %s − 累计提现 %s = %s，%s", usdt(deposited), usdt(withdrawn), usdt(deposited-withdrawn),
		check(left == deposited-withdrawn))
	s.note("多空持仓相等：多仓合计 %s BTC，空仓合计 %s BTC，%s", s.qty(long), s.qty(short), check(long == short))
	if err != nil {
		s.note("CheckInvariants：失败，%v", err)
	} else {
		s.note("CheckInvariants（全部不变量）：通过")
	}
	return err
}

// finish 在场景最后做核对，把结束时的状态记进统计里返回。
func (s *Sim) finish() *Stats {
	s.stats.Err = s.reconcile()
	s.stats.Insurance = s.e.InsuranceFund()
	s.stats.Wallets = make(map[string]int64, len(s.names))
	for id, name := range s.names {
		s.stats.Wallets[name] = s.e.Account(id).Wallet
	}
	return s.stats
}

func check(ok bool) string {
	if ok {
		return "对得上"
	}
	return "对不上！"
}

func abs(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}
