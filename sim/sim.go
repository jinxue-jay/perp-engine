// Package sim 是永续合约看盘网页背后的实时模拟：一个引擎、一个价格服务、一个模拟行情源，
// 加上两个做市商、一个大户和十个有名字的交易员，用模拟时钟一分钟一分钟往前走。
//
// 每走一步（一个模拟分钟，Step）：
//
//  1. 模拟行情源出一组现货报价；场景（暴跌、拉升、某个交易所报错价）叠加在上面（scenario.go）；
//  2. 做市商撤掉旧报价，围着现货价格重新挂一个阶梯；交易员按各自的习惯开仓、加仓、平仓、挂只减仓止盈单，
//     被强平以后歇一会儿、重新充值再进场；插针场景里大户在这时砸盘（accounts.go）；
//  3. 价格服务：算指数价格，采样基差和溢价，到了结算时间算出资金费率，算标记价格，发 CmdMarkPrice
//     （引擎做强平检查），刚结算的话再发 CmdFunding。接线和 docs/价格与资金费率.md 第 5 节、cmd/perpsim 一样；
//  4. 把引擎吐出来的强平、ADL、穿仓、资金费事件翻译成中文放进事件流（narrate.go），记一个价格点。
//
// 每条命令之后都调用 CheckInvariants，对不上就停下模拟（Halted），网页上醒目地显示。正常情况下不会发生。
//
// Sim 不是并发安全的，只能在一个 goroutine 里用。网页用的 Live（live.go）在一个 goroutine 里跑 Sim，
// 每走一步生成一份不可变的 State 快照（state.go），HTTP 处理函数只读快照，不碰引擎。
//
// 确定性：随机数只来自 Config.Seed（行情源一个序列，交易员和市场情绪一个序列），不读时钟，全部整数运算，
// 不依赖 map 的遍历顺序。同样的种子、同样的操作序列（第几步注入什么场景），结果逐字节一样。
// 每一步每个交易员都抽同样多次随机数，不管它这一步做不做事：场景改变了交易员的处境，也不会打乱后面的随机序列。
package sim

import (
	"fmt"
	"math/rand"
	"slices"
	"time"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/price"
)

const minute int64 = 60_000

// HistoryLen 是价格图保留多少个点：每步一个点，360 个就是最近 6 个模拟小时。
const HistoryLen = 360

// DefaultStart 是默认的开始时间：2026-11-08 06:00 UTC。两个模拟小时以后（08:00）第一次结算资金费，
// 之后每 8 小时一次。
var DefaultStart = time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC).UnixMilli()

// Config 是一次模拟的参数。
type Config struct {
	Seed  int64 // 随机种子：行情的随机游走和噪声、交易员的行为都由它决定
	Start int64 // 开始时间（毫秒，UTC），会对齐到整分钟；0 表示 DefaultStart
}

// Sim 是一次模拟。零值不能用，用 New 创建。
type Sim struct {
	cfg  Config
	e    *engine.Engine
	sym  engine.SymbolConfig
	feed *price.Feed
	rng  *rand.Rand // 交易员的行为和市场情绪；行情源有自己的随机数

	steps int64          // 走了几步（几个模拟分钟）
	now   int64          // 模拟时间，毫秒
	tick  price.FeedTick // 这一步的现货报价，已经叠加了场景

	// 价格服务的状态（每个交易对一套，这里只模拟 BTC-USDT-PERP）
	basis    price.BasisTracker
	funding  price.FundingTracker
	index    int64             // 最近一次算出来的指数；0 表示还没有
	lastRate int64             // 上一期的资金费率
	next     int64             // 下次结算时间
	idx      price.IndexResult // 这一步的指数计算结果：每个来源保留还是被过滤
	mark     price.MarkResult  // 最近一次算出来的标记价格和 P1、P2、P3
	premium  int64             // 最近一次溢价采样
	settled  *FundingSettlement

	sentiment int64 // 市场情绪：做市商报价相对现货的溢价（1e-8），慢慢随机游走，决定资金费率的正负和大小

	makers  []*maker
	traders []*trader
	names   map[uint64]string // 账户名，只按 ID 查，不遍历

	// 场景（scenario.go）
	moves      []move     // 暴跌、拉升：叠加在现货价格上的涨跌
	distorts   []*distort // 某个来源报错价
	cautiousAt int64      // 这一步做市商只挂平时一半的报价（暴跌、拉升的第一分钟）
	thinFrom   int64      // [thinFrom, thinUntil) 里做市商撤掉大部分报价
	thinUntil  int64
	wasThin    bool
	spikeNext  bool         // 下一步大户砸盘
	spike      *spikeReport // 这一步砸了盘，价格服务之后讲结果
	lastSpike  *spikeReport // 最近一次插针（测试用）
	episodes   []*episode   // 进行中的暴跌、拉升，结束时汇总
	liquidated map[uint64]bool
	beforeRisk map[uint64]engine.PositionView // 这条 CmdMarkPrice 之前各账户的仓位，讲强平时用

	// 输出
	events  ring
	history []Point
	markers []Marker

	check func() error // 对账，默认是 e.CheckInvariants；测试可以换成会失败的
	err   error        // 对账失败：模拟停下
}

// New 按配置创建一次模拟：开户、充值、给保险基金注资，算出第一个标记价格，做市商挂好第一批报价。
func New(cfg Config) *Sim {
	if cfg.Start == 0 {
		cfg.Start = DefaultStart
	}
	cfg.Start -= ((cfg.Start % minute) + minute) % minute // 对齐到整分钟：每一步都是整分钟，都要采样
	s := &Sim{
		cfg:        cfg,
		e:          engine.New(engine.DefaultSymbols()),
		rng:        rand.New(rand.NewSource(cfg.Seed + 1_000_000_007)), // 和行情源用不同的序列
		now:        cfg.Start,
		next:       price.NextFundingTime(cfg.Start),
		names:      make(map[uint64]string),
		events:     newRing(EventCapacity),
		liquidated: make(map[uint64]bool),
		beforeRisk: make(map[uint64]engine.PositionView),
	}
	s.check = s.e.CheckInvariants
	for _, c := range s.e.Symbols() {
		if c.Name == engine.BTCUSDT {
			s.sym = c
		}
	}
	s.funding.Cap = s.sym.FundingRateCap() // 资金费率上限按交易对算（设计.md 第 6 节）
	s.feed = price.NewFeed(price.FeedConfig{
		Seed: cfg.Seed, Start: cfg.Start, Step: minute, StartPrice: 500_000, // 50,000.0
		Volatility: 150_000, // 每分钟价格 × (1 + u)，u 在 ±0.15% 里均匀随机：一小时大约波动 0.7%
		Sources: []price.FeedSource{
			{Name: "binance", Weight: 40, Noise: 500}, // 每次报价在真实价格 ±0.005% 里
			{Name: "okx", Weight: 30, Noise: 500},
			{Name: "coinbase", Weight: 30, Noise: 800},
		},
	})
	s.setupAccounts()

	// 第 0 步：开始的这一分钟只算价格（还没有盘口，基差和溢价都按 0 算），然后做市商挂上第一批报价
	s.tick = s.overlay(s.feed.Next())
	s.priceService()
	s.requote()
	s.record()
	s.log(Event{Kind: KindInfo, Text: fmt.Sprintf("模拟开始：种子 %d，%d 个交易员、%d 个做市商、1 个大户，保险基金 %s USDT",
		cfg.Seed, len(s.traders), len(s.makers), usdt(s.e.InsuranceFund())),
		Lines: []string{
			"每一步是 1 个模拟分钟：现货报价 → 指数价格 → 标记价格 → CmdMarkPrice（引擎做强平检查），整分钟采样基差和溢价",
			"资金费每天 00:00、08:00、16:00 UTC 结算，先发 CmdMarkPrice 再发 CmdFunding",
			"每条命令之后都做一次全量对账（CheckInvariants），对不上就停下模拟",
		}})
	return s
}

// Step 往前走一个模拟分钟。模拟因为对账失败停下以后什么都不做。
func (s *Sim) Step() {
	if s.err != nil {
		return
	}
	s.steps++
	s.tick = s.overlay(s.feed.Next())
	s.now = s.tick.Time
	clear(s.liquidated)

	s.drift()        // 市场情绪（抽一次随机数）
	s.thinNotices()  // 做市商撤单、恢复报价的提示
	s.requote()      // 做市商
	s.tradersAct()   // 交易员（每人抽 5 次随机数）
	s.whaleAct()     // 大户：插针场景里砸盘，之后分批买回来
	s.priceService() // 指数、标记价格、强平检查、资金费
	s.afterPrices()  // 插针、报错价、暴跌的结果
	s.record()
}

// Halted 返回让模拟停下的对账错误；nil 表示还在正常运行。
func (s *Sim) Halted() error { return s.err }

// Now 返回模拟时间（毫秒，UTC）；Steps 返回走了几步。
func (s *Sim) Now() int64   { return s.now }
func (s *Sim) Steps() int64 { return s.steps }

// StateHash 返回引擎的状态哈希：同样的种子和操作序列，哈希一样。
func (s *Sim) StateHash() string { return s.e.StateHash() }

// ---------- 价格服务 ----------

// priceService 是 docs/价格与资金费率.md 第 5 节的那一圈循环，和 cmd/perpsim 的 priceService 一样，
// 只是这里每一步都是整分钟，所以每一步都采样基差和溢价。
func (s *Sim) priceService() {
	sym := s.sym.Name
	s.idx = price.Index(s.tick.Quotes, s.now)
	if s.idx.OK {
		s.index = s.idx.Price // 不 OK 就沿用上一次的
	}
	if s.index == 0 {
		return // 一次都没算出过指数：什么都做不了
	}

	// 整分钟：采样基差（P2 用）和溢价（资金费率用）。结算时刻的这个采样还属于结束的这一期（先采样、再结算）
	bid, ask, okBid, okAsk := s.e.BestBidAsk(sym)
	s.basis.Sample(bid, ask, okBid, okAsk, s.index)
	ib, ia, okIB, okIA := s.e.ImpactPrices(sym, s.sym.ImpactNotional) // 名义价值单位 1e-6 USDT
	s.premium = price.PremiumIndex(ib, ia, okIB, okIA, s.index)
	s.funding.Add(s.premium)

	// 到了结算时间：算出这一期的资金费率，它马上成为 P1 用的"上一期资金费率"
	var settled *price.Funding
	if s.now >= s.next {
		f := s.funding.Settle()
		settled = &f
		s.lastRate = f.Rate
		s.next = price.NextFundingTime(s.now)
	}

	// 指数这次更新了：算标记价格，发 CmdMarkPrice（引擎随后做强平检查）。没更新就不发
	if s.idx.OK {
		last, _ := s.e.LastTradePrice(sym) // 还没有成交时是 0，Mark 会用指数代替
		s.mark = price.Mark(price.MarkInput{Now: s.now, Index: s.index, LastFundingRate: s.lastRate,
			BasisAverage: s.basis.Average(), LastPrice: last})
		s.snapshotPositions()
		s.narrate(s.apply(engine.Command{Type: engine.CmdMarkPrice, Symbol: sym, IndexPrice: s.index,
			MarkPrice: s.mark.Price}))
	}
	// 刚结算的话再发 CmdFunding：引擎按刚才那条 CmdMarkPrice 的标记价格收付资金费，付完马上做强平检查
	if settled != nil {
		s.snapshotPositions()
		res := s.apply(engine.Command{Type: engine.CmdFunding, Symbol: sym, FundingRate: settled.Rate})
		s.reportFunding(*settled, res)
		s.narrate(res)
	}
}

// snapshotPositions 记下每个账户现在的仓位，讲强平的时候用（引擎的事件里没有强平之前的仓位）。
func (s *Sim) snapshotPositions() {
	for _, id := range s.accountIDs() {
		p, _ := s.e.Position(id, s.sym.Name)
		s.beforeRisk[id] = p
	}
}

// ---------- 命令 ----------

// apply 给命令编号、盖上模拟时间，交给引擎。每条命令之后都做一次全量对账：对不上就停下模拟，
// 之后的命令都不再执行（返回一个"被拒绝"的结果）。
func (s *Sim) apply(cmd engine.Command) engine.Result {
	if s.err != nil {
		return engine.Result{Rejected: "模拟已经停下"}
	}
	cmd.Seq, cmd.Time = s.e.LastSeq()+1, s.now
	res := s.e.Apply(cmd)
	if err := s.check(); err != nil {
		s.err = fmt.Errorf("%s 第 %d 条命令（%s）之后对账失败：%w", clock(s.now), cmd.Seq, cmd.Type, err)
		s.log(Event{Kind: KindError, Text: "对账失败，模拟停下：" + s.err.Error(),
			Lines: []string{"这说明引擎或者模拟器有 bug；正常情况下不会出现。点“重置”从头开始"}})
	}
	return res
}

// must 要求开户这类准备工作的命令不被拒绝：被拒绝说明模拟器写错了。
func (s *Sim) must(res engine.Result) {
	if res.Rejected != "" && s.err == nil {
		panic(fmt.Sprintf("sim：准备工作的命令被拒绝了：%s", res.Rejected))
	}
}

// ---------- 记录 ----------

// Point 是价格图上的一个点：每一步一个。
type Point struct {
	Time      int64 `json:"t"`
	Index     int64 `json:"index"`
	Mark      int64 `json:"mark"`
	Last      int64 `json:"last"`      // 最新成交价，0 表示还没有成交
	Insurance int64 `json:"insurance"` // 保险基金余额，1e-6 USDT
}

// Marker 是价格图上的标记：强平（画在当时的标记价格上）、场景注入、资金费结算。
type Marker struct {
	Time  int64  `json:"t"`
	Kind  string `json:"kind"`            // liq_long、liq_short（被强平的是多仓还是空仓）、scenario、funding
	Price int64  `json:"price,omitempty"` // 强平时的标记价格
	Label string `json:"label"`
}

// record 记下这一步的价格点，丢掉价格图窗口以外的点和标记。
func (s *Sim) record() {
	m, _ := s.e.Market(s.sym.Name)
	if len(s.history) == HistoryLen {
		copy(s.history, s.history[1:])
		s.history = s.history[:HistoryLen-1]
	}
	s.history = append(s.history, Point{Time: s.now, Index: m.IndexPrice, Mark: m.MarkPrice, Last: m.LastTradePrice,
		Insurance: s.e.InsuranceFund()})
	oldest := s.history[0].Time
	keep := s.markers[:0]
	for _, mk := range s.markers {
		if mk.Time >= oldest {
			keep = append(keep, mk)
		}
	}
	s.markers = keep
}

func (s *Sim) addMarker(kind, label string, price int64) {
	s.markers = append(s.markers, Marker{Time: s.now, Kind: kind, Price: price, Label: label})
}

// log 往事件流里加一条，盖上现在的模拟时间。
func (s *Sim) log(ev Event) {
	ev.Time = s.now
	s.events.add(ev)
}

// ---------- 小工具 ----------

// scale 返回 p × (1 + r)，r 的单位是 1e-8，四舍五入到 tick，最低 1 个 tick。和 price 包里的 scale 一样。
func scale(p, r int64) int64 {
	return max(1, fixed.MulDiv(p, engine.RateScale+r, engine.RateScale, fixed.Round))
}

// ratio 返回 (a − b) ÷ b，单位 1e-8，四舍五入。
func ratio(a, b int64) int64 {
	if b == 0 {
		return 0
	}
	return fixed.MulDiv(a-b, engine.RateScale, b, fixed.Round)
}

func (s *Sim) name(id uint64) string {
	if n, ok := s.names[id]; ok {
		return n
	}
	return fmt.Sprintf("账户%d", id)
}

// accountIDs 返回模拟里的所有账户，按 ID 排序：做市商、大户、交易员。
func (s *Sim) accountIDs() []uint64 {
	ids := []uint64{whaleID}
	for _, mk := range s.makers {
		ids = append(ids, mk.id)
	}
	for _, t := range s.traders {
		ids = append(ids, t.id)
	}
	slices.Sort(ids)
	return ids
}
