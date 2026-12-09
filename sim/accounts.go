package sim

import (
	"fmt"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// 账户 ID。撮合引擎把 0 当成"不区分用户"（不做自成交保护），所以从 1 开始。
const (
	mm1ID         uint64 = 1
	mm2ID         uint64 = 2
	whaleID       uint64 = 3
	firstTraderID uint64 = 11
)

// InitialInsurance 是开始时给保险基金注资的金额：10,000 USDT。
const InitialInsurance = 10_000 * engine.USDT

// ---------- 做市商 ----------

// maker 是一个做市账户：每一步撤掉自己的报价，围着参考价重新挂一个阶梯（和 cmd/perpsim 的做市商一样）。
//
// 参考价 = 现货的真实价格 × (1 + 市场情绪 + 库存偏移)：
//   - 市场情绪（Sim.sentiment）对所有做市商一样，慢慢随机游走：多头情绪高的时候合约比现货贵，
//     冲击买价高过指数，溢价为正，资金费率为正，多头付钱给空头；
//   - 库存偏移：做市商被动接了多少仓位，就把报价往反方向挪（空了就往上挪，引导别人卖给它）。
//     真实的做市商也是这样管库存的，交易员一边倒的时候合约价格会偏离现货，资金费率再把它拉回来。
type maker struct {
	id     uint64
	name   string
	levels int   // 每边挂几档"贴身"的报价
	size   int64 // 每档的数量（步长）
	spread int64 // 第一档离参考价多远，1e-8
	gap    int64 // 档与档之间隔多远，1e-8
}

const (
	skewPerBTC = 100_000 // 库存每 1 BTC 把报价挪 0.1%
	maxSkew    = 400_000 // 最多挪 0.4%
	deepSize   = 50      // 远处的"安全垫"每笔 0.05 BTC
	thinSize   = 40      // 做市商撤退时只留 0.04 BTC
)

// deepOffsets 是贴身报价以外、离参考价 1.5%、3%、4.5% 的几笔小单：真实的盘口远处也有零星的挂单。
// 平时它们让强平单多一点深度；插针时大户一路砸到最远的那一笔；暴跌时做市商只留它们（数量更小）。
var deepOffsets = []int64{1_500_000, 3_000_000, 4_500_000}

// quoteMode 是做市商这一步怎么报价。
type quoteMode int8

const (
	quoteNormal   quoteMode = iota // 平时：贴身的五档，加上远处的三笔小单
	quoteCautious                  // 暴跌、拉升的第一分钟：反应慢了一拍，按新价格挂单，但贴身的报价只挂平时的一半
	quoteThin                      // 之后几分钟：贴身的报价全撤，远处只留三笔 0.04 BTC 的小单（超出价格带的挪到价格带边上）
)

// quoteMode 返回这一步做市商的报价方式。
func (s *Sim) quoteMode() quoteMode {
	switch {
	case s.isThin(s.now):
		return quoteThin
	case s.now == s.cautiousAt:
		return quoteCautious
	}
	return quoteNormal
}

// requote 撤掉所有做市商的报价，再按各自的参数重新挂。先全部撤掉再挂，新报价不会撞上自己的旧报价。
// 超出价格带（规则 12.3，标记价格 ±5%）的跳过。
// 暴跌、拉升的时候做市商撤退（quoteMode）：订单簿在破产价格接不住，强平才会走到保险基金和 ADL。
func (s *Sim) requote() {
	for _, mk := range s.makers {
		for _, o := range s.e.OpenOrders(mk.id) {
			s.apply(engine.Command{Type: engine.CmdCancelOrder, UserID: mk.id, OrderID: o.ID})
		}
	}
	m, _ := s.e.Market(s.sym.Name)
	if m.MarkPrice == 0 {
		return // 还没有标记价格，不能下单（规则 12.2）
	}
	lo, hi := s.band(m.MarkPrice)
	mode := s.quoteMode()
	for _, mk := range s.makers {
		p, _ := s.e.Position(mk.id, s.sym.Name)
		skew := min(max(-fixed.MulDiv(p.Size, skewPerBTC, 1_000, fixed.Round), -maxSkew), maxSkew)
		ref := scale(s.tick.Fair, s.sentiment+skew)
		type quote struct{ off, size int64 }
		var quotes []quote
		if mode != quoteThin {
			size := mk.size
			if mode == quoteCautious {
				size = max(size/2, 1)
			}
			for i := range mk.levels {
				quotes = append(quotes, quote{mk.spread + int64(i)*mk.gap, size})
			}
		}
		for _, off := range deepOffsets {
			size := int64(deepSize)
			if mode == quoteThin {
				size = thinSize
			}
			quotes = append(quotes, quote{off, size})
		}
		for _, q := range quotes {
			bid := fixed.MulDiv(ref, engine.RateScale-q.off, engine.RateScale, fixed.Floor)
			ask := fixed.MulDiv(ref, engine.RateScale+q.off, engine.RateScale, fixed.Ceil)
			if mode == quoteThin {
				// 价格一分钟跳 3%，按新价格算的远处小单可能超出价格带（价格带按上一分钟的标记价格算）：挪到价格带边上，
				// 保证强平的第 4 步（保险基金放宽价格）总有一点东西可以成交
				bid, ask = max(bid, lo), min(ask, hi)
			}
			if bid >= lo {
				s.quote(mk.id, matching.Buy, bid, q.size)
			}
			if ask <= hi {
				s.quote(mk.id, matching.Sell, ask, q.size)
			}
		}
	}
}

// quote 挂一个普通的限价单（GTC）。
//
// 不用 Post-only：价格一分钟走一大步的时候，交易员的止盈单可能已经在新报价的另一边了（比如空头的止盈买单
// 挂在 49,000，现货已经跌到 48,000）。真实市场里这种挂单马上会被吃掉；Post-only 的报价撞上它会被拒绝，
// 它就一直挂在盘口最前面，盘口、基差（P2）、冲击价格（溢价）全都失真。用普通限价单，做市商的报价先和它成交
// （做市商顺手套利，止盈单按自己的价格成交），剩下的再挂到簿上。
func (s *Sim) quote(id uint64, side matching.Side, price, q int64) {
	s.apply(engine.Command{Type: engine.CmdPlaceOrder, UserID: id, Symbol: s.sym.Name, Side: side,
		OrderType: matching.Limit, Price: price, Qty: q})
}

// band 是价格带（规则 12.3）：限价单的价格不能离标记价格超过 ±5%，两头往里取到 tick。
func (s *Sim) band(mark int64) (lo, hi int64) {
	lo = fixed.MulDiv(mark, engine.RateScale-s.sym.PriceBand, engine.RateScale, fixed.Ceil)
	hi = fixed.MulDiv(mark, engine.RateScale+s.sym.PriceBand, engine.RateScale, fixed.Floor)
	return lo, hi
}

// 市场情绪的参数：均值回复的随机游走，平均 +0.05%，标准差大约 0.15%，夹在 [−0.4%, +0.5%]。
// 一期（8 小时）的平均溢价因此有时在死区里（资金费率就是 0.01%），有时超出去（费率跟着溢价走，可正可负）。
const (
	sentimentMean   = 5_000
	sentimentStep   = 23_700 // 每分钟随机走 ±0.0237%
	sentimentRevert = 240    // 每分钟往均值拉回 1/240
	sentimentMin    = -400_000
	sentimentMax    = 500_000
)

// drift 让市场情绪走一步：往均值拉回一点，再加一点随机。每一步都正好抽一次随机数。
func (s *Sim) drift() {
	u := s.rng.Int63n(2*sentimentStep+1) - sentimentStep
	s.sentiment += fixed.Div(sentimentMean-s.sentiment, sentimentRevert, fixed.Round) + u
	s.sentiment = min(max(s.sentiment, sentimentMin), sentimentMax)
}

// ---------- 交易员 ----------

type style int8

const (
	longBias    style = iota // 偏多：只做多
	shortBias                // 偏空：只做空
	trendFollow              // 跟趋势：和半小时前比，涨了做多，跌了做空
)

func (st style) String() string {
	switch st {
	case longBias:
		return "偏多"
	case shortBias:
		return "偏空"
	}
	return "跟趋势"
}

type traderSpec struct {
	name     string
	mode     engine.MarginMode
	leverage int64
	style    style
	funds    int64 // 初始资金，USDT
}

// traderSpecs 是十个交易员：杠杆从 5 倍到 100 倍，全仓逐仓都有，偏多偏空都有。
// 开仓的名义价值是可用资金 × 杠杆 × 50%–80%，全仓账户的实际杠杆（名义价值 ÷ 钱包）大约是标称杠杆的一半到八成。
// alice 和 grace 的仓位能到 5 万 USDT 以上（BTC 第 2 档），被强平时会先走"分档部分强平"；
// bob 逐仓 100 倍，标记价格不利 0.6% 左右就会被强平。
var traderSpecs = []traderSpec{
	{"alice", engine.Cross, 50, longBias, 3_000},
	{"bob", engine.Isolated, 100, longBias, 800},
	{"carol", engine.Cross, 20, shortBias, 5_000},
	{"dave", engine.Isolated, 25, shortBias, 2_000},
	{"erin", engine.Cross, 10, longBias, 10_000},
	{"frank", engine.Isolated, 50, shortBias, 1_500},
	{"grace", engine.Cross, 5, shortBias, 30_000},
	{"henry", engine.Cross, 100, trendFollow, 600},
	{"ivan", engine.Isolated, 75, trendFollow, 1_000},
	{"judy", engine.Cross, 40, longBias, 1_200},
}

// trader 是一个交易员：规格，加上歇着的状态和卡片上要显示的标记。
type trader struct {
	traderSpec
	id        uint64
	deposit   int64 // 初始资金，1e-6 USDT；重新充值时充回到这个数
	cooldown  int64 // 被强平（或者恐慌平仓）以后歇多久再进场，毫秒
	waitUntil int64 // 歇到什么时候；0 表示没在歇

	liqCount     int    // 累计被强平几次
	liqAt        int64  // 最近一次被强平的时间；0 表示没有
	rescuedAt    int64  // 最近一次部分强平以后救回来的时间
	adlAt        int64  // 最近一次被 ADL 的时间
	adlNote      string // 被 ADL 的细节
	bankruptAt   int64  // 最近一次穿仓的时间
	bankruptNote string
	topUps       int // 重新充值了几次
}

// 交易员行为的参数，概率的单位是百万分之一（每一步、每个交易员各抽 5 个 [0, 1,000,000) 的随机数）。
const (
	pOpen         = 100_000   // 没有仓位时，每分钟 10% 的概率开仓
	pAdd          = 20_000    // 有仓位时：2% 加仓
	pReduce       = 10_000    // 1% 平掉一部分
	pClose        = 5_000     // 0.5% 全部平掉
	pTakeProfit   = 40_000    // 4% 挂一个只减仓的止盈单（已经挂着就不挂）
	pPanic        = 200_000   // 现货往不利的方向跳了 panicMove 以上时，20% 的概率恐慌市价平仓
	panicMove     = 1_500_000 // 1.5%
	panicSlippage = 300_000   // 恐慌平仓的 FOK 单比现货价格差 0.3%
	takeSlippage  = 500_000   // 吃单用比标记价格差 0.5% 的 IOC 限价单
)

// tradersAct 让每个交易员做这一步的决定。先把所有人的随机数抽好：每人每步固定 5 个，不管做不做事，
// 这样一个交易员这一步做了什么，不会改变后面任何人拿到的随机数。
func (s *Sim) tradersAct() {
	draws := make([][5]int64, len(s.traders))
	for i := range draws {
		for j := range draws[i] {
			draws[i][j] = s.rng.Int63n(1_000_000)
		}
	}
	for i, t := range s.traders {
		s.act(t, draws[i])
	}
}

// act 是一个交易员这一步的决定。r[0] 决定做什么，r[1] 决定多大，r[2]、r[3] 决定挂不挂止盈单、挂多远，r[4] 决定恐慌不恐慌。
func (s *Sim) act(t *trader, r [5]int64) {
	if t.waitUntil != 0 {
		if s.now < t.waitUntil {
			return
		}
		t.waitUntil = 0
		s.topUp(t)
	}
	m, _ := s.e.Market(s.sym.Name)
	if m.MarkPrice == 0 {
		return
	}
	p, _ := s.e.Position(t.id, s.sym.Name)
	if p.Size == 0 {
		if r[0] < pOpen {
			s.open(t, m.MarkPrice, r[1])
		}
		return
	}
	if s.panicClose(t, p, m.MarkPrice, r[4]) {
		return
	}
	switch {
	case r[0] < pAdd:
		s.add(t, p, m.MarkPrice, r[1])
	case r[0] < pAdd+pReduce:
		s.reduce(t, p, r[1])
	case r[0] < pAdd+pReduce+pClose:
		s.closeOut(t, p)
	}
	if r[2] < pTakeProfit {
		s.takeProfit(t, m.MarkPrice, r[3])
	}
}

// between 把 [0, 1,000,000) 的随机数 r 映射到 [lo, hi)。
func between(lo, hi, r int64) int64 { return lo + fixed.MulDiv(hi-lo, r, 1_000_000, fixed.Floor) }

// budget 是开仓、加仓按多少资金算：可用余额，最多初始资金的两倍（赚多了也不无限放大）。
func (s *Sim) budget(t *trader) int64 {
	return min(max(s.e.Account(t.id).Available, 0), 2*t.deposit)
}

// open 开仓：名义价值 = 资金 × 杠杆 × 50%–80%。
func (s *Sim) open(t *trader, mark, r int64) {
	notional := fixed.MulDiv(fixed.Mul(s.budget(t), t.leverage), between(500_000, 800_000, r), 1_000_000, fixed.Floor)
	if q := fixed.Div(notional, fixed.Mul(mark, s.sym.Scale()), fixed.Floor); q > 0 {
		s.take(t.id, s.direction(t), q, false)
	}
}

// direction 是开仓的方向。
func (s *Sim) direction(t *trader) matching.Side {
	switch t.style {
	case longBias:
		return matching.Buy
	case shortBias:
		return matching.Sell
	}
	n := len(s.history)
	if n > 30 && s.history[n-1].Mark < s.history[n-31].Mark {
		return matching.Sell
	}
	return matching.Buy
}

// add 加仓：再开资金 × 杠杆 × 10%–25%，仓位的名义价值最多到初始资金 × 杠杆 × 90%。
func (s *Sim) add(t *trader, p engine.PositionView, mark, r int64) {
	limit := fixed.MulDiv(fixed.Mul(t.deposit, t.leverage), 900_000, 1_000_000, fixed.Floor)
	extra := fixed.MulDiv(fixed.Mul(s.budget(t), t.leverage), between(100_000, 250_000, r), 1_000_000, fixed.Floor)
	extra = min(extra, limit-p.Notional)
	if q := fixed.Div(max(extra, 0), fixed.Mul(mark, s.sym.Scale()), fixed.Floor); q > 0 {
		s.take(t.id, openSide(p.Size), q, false)
	}
}

// reduce 平掉 30%–70%。先撤掉止盈单：只减仓单的额度要扣掉同方向已有的只减仓挂单（规则 12.4）。
func (s *Sim) reduce(t *trader, p engine.PositionView, r int64) {
	q := max(fixed.MulDiv(abs(p.Size), between(300_000, 700_000, r), 1_000_000, fixed.Floor), 1)
	s.cancelAll(t.id)
	s.take(t.id, closeSide(p.Size), q, true)
}

// closeOut 全部平掉。
func (s *Sim) closeOut(t *trader, p engine.PositionView) {
	s.cancelAll(t.id)
	s.take(t.id, closeSide(p.Size), abs(p.Size), true)
}

// takeProfit 挂一个只减仓的止盈单：平掉一半仓位，价格在开仓均价（或者标记价格，取对自己有利的那个）
// 再往有利方向 0.6%–2.4% 的地方。已经挂着就不挂；超出价格带就不挂。
func (s *Sim) takeProfit(t *trader, mark, r int64) {
	if len(s.e.OpenOrders(t.id)) > 0 {
		return
	}
	p, _ := s.e.Position(t.id, s.sym.Name)
	if p.Size == 0 {
		return
	}
	dist := between(600_000, 2_400_000, r)
	side, price := matching.Sell, fixed.MulDiv(max(p.EntryPrice, mark), engine.RateScale+dist, engine.RateScale, fixed.Ceil)
	if p.Size < 0 {
		side, price = matching.Buy, fixed.MulDiv(min(p.EntryPrice, mark), engine.RateScale-dist, engine.RateScale, fixed.Floor)
	}
	if lo, hi := s.band(mark); price < lo || price > hi {
		return
	}
	s.apply(engine.Command{Type: engine.CmdPlaceOrder, UserID: t.id, Symbol: s.sym.Name, Side: side,
		OrderType: matching.Limit, Price: price, Qty: max(abs(p.Size)/2, 1), ReduceOnly: true})
}

// panicClose：现货往不利的方向跳了 1.5% 以上（暴跌、拉升的头几分钟），有 20% 的概率恐慌平仓。
//
// 这时候引擎里的标记价格还是上一分钟的，做市商却已经按新价格挂单了：恐慌的人按新价格平掉整个仓位，
// 亏损可能超过保证金——仓位没了、钱包变成负数，下一次强平检查时就是"穿仓"（规则 15），由保险基金补。
//
// 用 FOK 限价单（比现货差 0.3%）而不是市价单：要么整个仓位按新价格平掉，要么一笔都不成交、留给强平去处理。
// 市价单会把本来就很薄的盘口一扫而空（强平单就什么都接不到了），而且只成交一部分时剩下一点点仓位，
// 账户已经资不抵债，这点仓位的破产价格会离市场非常远（docs/引擎实现.md 5.4），演示的时候反而看不明白。
func (s *Sim) panicClose(t *trader, p engine.PositionView, mark, r int64) bool {
	adverse := ratio(s.tick.Fair, mark) // 现货相对标记价格涨跌了多少
	if p.Size < 0 {
		adverse = -adverse // 对空仓来说，涨是不利的
	}
	if adverse > -panicMove || r >= pPanic {
		return false
	}
	side := closeSide(p.Size)
	limit := fixed.MulDiv(s.tick.Fair, engine.RateScale-panicSlippage, engine.RateScale, fixed.Ceil)
	if side == matching.Buy {
		limit = fixed.MulDiv(s.tick.Fair, engine.RateScale+panicSlippage, engine.RateScale, fixed.Floor)
	}
	if lo, hi := s.band(mark); limit < lo || limit > hi {
		return false // 现货已经跑出价格带了，挂不进去
	}
	s.cancelAll(t.id)
	res := s.apply(engine.Command{Type: engine.CmdPlaceOrder, UserID: t.id, Symbol: s.sym.Name, Side: side,
		OrderType: matching.Limit, TIF: matching.FOK, Price: limit, Qty: abs(p.Size), ReduceOnly: true})
	filled, avg := fills(res)
	if filled == 0 {
		return false // 盘口不够一次平完：不慌了，接着扛
	}
	t.waitUntil = s.now + t.cooldown
	verb, dir := "卖出", "跳水"
	if p.Size < 0 {
		verb, dir = "买入", "飙升"
	}
	loss := fixed.Mul(fixed.Mul(abs(avg-mark), filled), s.sym.Scale()) // 比按标记价格平仓多亏的
	s.log(Event{Kind: KindInfo, Text: fmt.Sprintf("%s 看到现货%s %s，恐慌平仓：%s %s BTC，均价 %s（引擎里的标记价格还是 %s）",
		t.name, dir, pct2(abs(adverse)), verb, qty(filled), px(avg), px(mark)), Lines: []string{
		fmt.Sprintf("做市商已经按新价格挂单，标记价格还没跟上：成交价比标记价格差 %s，比按标记价格平仓多亏 %s USDT", pct2(abs(ratio(avg, mark))), usdt(loss)),
		"亏损要是超过了保证金，仓位没了钱包变成负数：下一次强平检查时按穿仓处理，由保险基金补（规则 15）",
	}})
	return true
}

// topUp 歇够了：钱包不到初始资金的，充回到初始资金，准备再进场。
func (s *Sim) topUp(t *trader) {
	w := s.e.Account(t.id).Wallet
	if w >= t.deposit {
		return
	}
	s.apply(engine.Command{Type: engine.CmdDeposit, UserID: t.id, Amount: t.deposit - w})
	t.topUps++
	s.log(Event{Kind: KindInfo, Text: fmt.Sprintf("%s 歇够了，重新充值 %s USDT（钱包从 %s 回到 %s），准备再进场",
		t.name, usdt(t.deposit-w), usdt(w), usdt(t.deposit))})
}

// take 吃单：下一个比标记价格差 0.5% 的 IOC 限价单。不用市价单：市价单的挂单保证金按 5% 的保护价算（规则 12），
// 高杠杆的账户会因为保证金不够被拒绝（docs/引擎实现.md 第 7 节）。被拒绝了就算了（比如可用余额不够）。
func (s *Sim) take(id uint64, side matching.Side, q int64, reduceOnly bool) (filled, avg int64) {
	m, _ := s.e.Market(s.sym.Name)
	limit := fixed.MulDiv(m.MarkPrice, engine.RateScale+takeSlippage, engine.RateScale, fixed.Floor)
	if side == matching.Sell {
		limit = fixed.MulDiv(m.MarkPrice, engine.RateScale-takeSlippage, engine.RateScale, fixed.Ceil)
	}
	return fills(s.apply(engine.Command{Type: engine.CmdPlaceOrder, UserID: id, Symbol: s.sym.Name, Side: side,
		OrderType: matching.Limit, TIF: matching.IOC, Price: limit, Qty: q, ReduceOnly: reduceOnly}))
}

// cancelAll 撤掉账户的所有挂单。
func (s *Sim) cancelAll(id uint64) {
	for _, o := range s.e.OpenOrders(id) {
		s.apply(engine.Command{Type: engine.CmdCancelOrder, UserID: id, OrderID: o.ID})
	}
}

// fills 汇总一条下单命令里这个订单（taker）的成交：数量和均价（四舍五入到 tick）。
func fills(res engine.Result) (filled, avg int64) {
	var value int64
	for _, ev := range res.Events {
		if ev.Type == engine.EvTrade && res.OrderID != 0 && ev.TakerOrderID == res.OrderID {
			filled += ev.Qty
			value += fixed.Mul(ev.Price, ev.Qty)
		}
	}
	if filled > 0 {
		avg = fixed.Div(value, filled, fixed.Round)
	}
	return filled, avg
}

func closeSide(size int64) matching.Side {
	if size > 0 {
		return matching.Sell
	}
	return matching.Buy
}

func openSide(size int64) matching.Side {
	if size > 0 {
		return matching.Buy
	}
	return matching.Sell
}

// ---------- 大户 ----------

// whaleAct：插针场景里大户在这一步砸盘（dump）；砸完以后每分钟最多买回 1.5 BTC，直到仓位清零。
// 砸盘放在做市商、交易员之后：这一步最后一笔成交就是针尖，价格服务算标记价格时 P3 正好是它。
func (s *Sim) whaleAct() {
	if s.spikeNext {
		s.spikeNext = false
		s.dump()
		return
	}
	if p, _ := s.e.Position(whaleID, s.sym.Name); p.Size != 0 {
		s.take(whaleID, closeSide(p.Size), min(abs(p.Size), 1_500), true)
	}
}

// ---------- 开户 ----------

func (s *Sim) setupAccounts() {
	s.makers = []*maker{
		{id: mm1ID, name: "mm1", levels: 5, size: 300, spread: 10_000, gap: 20_000}, // 每档 0.3 BTC，离参考价 0.01%、0.03%……
		{id: mm2ID, name: "mm2", levels: 5, size: 250, spread: 20_000, gap: 30_000},
	}
	for _, mk := range s.makers {
		s.openAccount(mk.id, mk.name, 3_000_000*engine.USDT, 20, engine.Cross)
	}
	s.openAccount(whaleID, "大户", 300_000*engine.USDT, 20, engine.Cross)
	for i, spec := range traderSpecs {
		t := &trader{traderSpec: spec, id: firstTraderID + uint64(i), deposit: spec.funds * engine.USDT,
			cooldown: int64(40+5*i) * minute} // 40–85 分钟，每个人不一样，免得一起回来
		s.traders = append(s.traders, t)
		s.openAccount(t.id, t.name, t.deposit, t.leverage, t.mode)
	}
	s.must(s.apply(engine.Command{Type: engine.CmdFundInsurance, Amount: InitialInsurance}))
}

// openAccount 开户：取名、充值、设置杠杆和保证金模式。
func (s *Sim) openAccount(id uint64, name string, deposit, leverage int64, mode engine.MarginMode) {
	s.names[id] = name
	s.must(s.apply(engine.Command{Type: engine.CmdDeposit, UserID: id, Amount: deposit}))
	s.must(s.apply(engine.Command{Type: engine.CmdSetLeverage, UserID: id, Symbol: s.sym.Name, Leverage: leverage}))
	if mode == engine.Isolated {
		s.must(s.apply(engine.Command{Type: engine.CmdSetMarginMode, UserID: id, Symbol: s.sym.Name, MarginMode: mode}))
	}
}
