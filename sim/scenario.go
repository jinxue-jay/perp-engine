package sim

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
	"github.com/jinxue-jay/perp-engine/price"
)

// Scenario 是网页上的一个场景按钮：注入到模拟里，演示一件事。
type Scenario struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	What  string `json:"what"` // 演示什么
}

// Scenarios 是所有场景，按网页上按钮的顺序。
var Scenarios = []Scenario{
	{"crash", "暴跌", "现货几分钟内跌 15%，做市商撤掉大部分报价：连环强平、保险基金赔付、ADL，可能还有穿仓"},
	{"spike", "插针", "大户一笔市价卖单砸穿买盘：最新成交价扎下去，指数和标记价格几乎不动。强平看标记价格，所以不会因为插针被强平"},
	{"distort", "交易所报错价", "coinbase 接下来 5 分钟报出比真实价格高 25% 的价格：指数价格以中位数为基准把它过滤掉"},
	{"squeeze", "拉升（轧空）", "现货几分钟内涨 15%，做市商撤掉大部分报价：空头被连环强平，ADL 减的是赚钱的多头"},
	{"reset", "重置", "从头开始一次新的模拟（同一个种子，同样的操作会得到同样的结果）"},
}

// IsScenario 判断 name 是不是一个场景。
func IsScenario(name string) bool {
	for _, sc := range Scenarios {
		if sc.Name == name {
			return true
		}
	}
	return false
}

// ErrUnknownScenario：不认识的场景名。
var ErrUnknownScenario = errors.New("不认识的场景")

// ErrHalted：模拟因为对账失败停下了，只能重置。
var ErrHalted = errors.New("模拟已经停下，只能重置")

// ErrBadPercent：暴跌、拉升的幅度不合法。
var ErrBadPercent = errors.New("幅度不合法")

// 暴跌、拉升的幅度：默认 15%，最多 30%。
const (
	DefaultMovePercent = 15
	MaxMovePercent     = 30
)

// Inject 注入一个场景，从下一步开始生效（重置马上生效）。percent 是暴跌、拉升的幅度（百分之几），
// 0 表示默认的 15%；别的场景不看它。
func (s *Sim) Inject(name string, percent int) error {
	if !IsScenario(name) {
		return fmt.Errorf("%w：%q，可以是 crash、spike、distort、squeeze、reset", ErrUnknownScenario, name)
	}
	if name == "reset" {
		*s = *New(s.cfg) // 从头开始：同一个种子，同样的开户，同样的第 0 步
		return nil
	}
	if s.err != nil {
		return ErrHalted
	}
	switch name {
	case "crash":
		return s.startMove("暴跌", -1, percent)
	case "squeeze":
		return s.startMove("拉升", 1, percent)
	case "spike":
		s.spikeNext = true
		s.log(Event{Kind: KindScenario, Text: "场景：插针——下一分钟大户一笔市价卖单砸穿买盘", Lines: []string{
			"市价卖单按标记价格 −5% 的保护价转成 IOC 限价单，数量正好是价格带以内的全部买单：最新成交价会一路打到最远的那笔买单",
			"现货没跌，指数不动；标记价格取 P1、P2、P3 的中位数，插针的成交价只影响 P3，会被挡在外面",
			"强平只看标记价格（规则 15），所以成交价越过了谁的强平价格，谁也不会因此被强平",
		}})
	case "distort":
		d := &distort{source: "coinbase", from: s.now + minute, to: s.now + 6*minute, change: 25_000_000}
		s.distorts = append(s.distorts, d)
		s.addMarker("scenario", "报错价", 0)
		s.log(Event{Kind: KindScenario, Text: "场景：交易所报错价——接下来 5 分钟 coinbase 的报价比真实价格高 25%", Lines: []string{
			"指数价格的过滤（设计.md 第 6 节）：先丢掉超过 10 秒没更新的，再以中位数为基准丢掉偏离超过 5% 的，剩下不到 2 个就这次不更新",
			"中位数不看权重：一个来源报错价，基准还是\"多数来源怎么说\"",
		}})
	}
	return nil
}

// ---------- 叠加在现货价格上的场景 ----------

// move 是一次暴跌或拉升：现货价格在 (start, start+dur] 里线性地涨跌 change（1e-8），之后一直保持。
// 和 price.Feed 的 Move 事件一样，只是 Feed 的剧本在创建时就定死了，场景是运行中途注入的，所以在外面叠加。
type move struct {
	start, dur, change int64
}

// at 返回 now 时刻这次涨跌已经走了多少（1e-8）。
func (m move) at(now int64) int64 {
	switch {
	case now <= m.start:
		return 0
	case now >= m.start+m.dur:
		return m.change
	}
	return fixed.MulDiv(m.change, now-m.start, m.dur, fixed.Round)
}

// distort 是一个来源报错价：[from, to) 里它的报价再乘 (1 + change)。
type distort struct {
	source   string
	from, to int64
	change   int64
	reported bool // 第一次被指数过滤时讲一遍，不每分钟都讲
}

func (d *distort) active(now int64) bool { return now >= d.from && now < d.to }

// overlay 把场景叠加到行情源这一步的输出上：所有涨跌（相乘）作用在真实价格和每个报价上，
// 报错价只作用在那一个来源上。返回新的 FeedTick，不改 Feed 自己的数据。
func (s *Sim) overlay(t price.FeedTick) price.FeedTick {
	moved := func(p int64) int64 {
		for _, m := range s.moves {
			p = scale(p, m.at(t.Time))
		}
		return p
	}
	t.Fair = moved(t.Fair)
	quotes := make([]price.Quote, len(t.Quotes))
	for i, q := range t.Quotes {
		q.Price = moved(q.Price)
		for _, d := range s.distorts {
			if d.source == q.Source && d.active(t.Time) {
				q.Price = scale(q.Price, d.change)
			}
		}
		quotes[i] = q
	}
	t.Quotes = quotes
	return t
}

// ---------- 暴跌、拉升 ----------

// episode 是一次暴跌或拉升，从注入到做市商恢复报价，结束时把这段时间里发生的事汇总成一条事件。
type episode struct {
	title      string
	start, end int64
	insurance  int64 // 开始时的保险基金

	liqs, rescued, adls, bankrupts int
	payouts                        int   // 保险基金真的赔了钱的次数
	paid, adlQty, covered          int64 // 保险基金赔付合计、ADL 减掉的数量合计、穿仓补贴合计
}

// startMove 开始一次暴跌（dir = −1）或拉升（dir = +1）：现货在几分钟里涨跌 percent%。
// 第一分钟做市商反应慢了一拍：按新价格挂单，但只挂平时的一半（恐慌平仓的人能成交，成交价比标记价格差得多）；
// 从第二分钟开始撤掉大部分报价，到涨跌结束以后再过 3 分钟才恢复。
func (s *Sim) startMove(title string, dir int64, percent int) error {
	if percent == 0 {
		percent = DefaultMovePercent
	}
	if percent < 1 || percent > MaxMovePercent {
		return fmt.Errorf("%w：%d%%，要在 1%%–%d%% 之间", ErrBadPercent, percent, MaxMovePercent)
	}
	p := int64(percent)
	minutes := max(5, (p+2)/3) // 每分钟最多 3%：比价格带（±5%）窄，做市商按新价格挂的单不会超出价格带
	s.moves = append(s.moves, move{start: s.now, dur: minutes * minute, change: dir * p * 1_000_000})
	if !s.isThin(s.now + minute) {
		s.cautiousAt = s.now + minute
		s.thinFrom = s.now + 2*minute
	}
	s.thinUntil = max(s.thinUntil, s.now+(minutes+3)*minute)
	s.episodes = append(s.episodes, &episode{title: title, start: s.now, end: s.thinUntil, insurance: s.e.InsuranceFund()})
	s.addMarker("scenario", title, 0)

	verb, victims, winners := "跌", "多头", "空头"
	if dir > 0 {
		verb, victims, winners = "涨", "空头", "多头"
	}
	s.log(Event{Kind: KindScenario, Text: fmt.Sprintf("场景：%s——现货 %d 分钟内%s %d%%，做市商撤掉大部分报价", title, minutes, verb, percent),
		Lines: []string{
			fmt.Sprintf("每分钟%s %s；第一分钟做市商反应慢了一拍，按新价格只挂平时一半的报价；之后撤掉贴身的报价，只在远处各留 %s BTC",
				verb, pct2(p*1_000_000/minutes), qty(thinSize)),
			fmt.Sprintf("高杠杆的%s先被强平；破产价格离市场越来越远，订单簿接不住，保险基金按差价赔付（第 4 步）", victims),
			fmt.Sprintf("保险基金放宽价格还接不住的部分 ADL：从赚钱多、杠杆高的%s那里按破产价格减仓（第 5 步）", winners),
			"有人看到现货跳水恐慌市价平仓，成交价比标记价格差得多，亏损超过保证金就是穿仓（规则 15）",
		}})
	return nil
}

// isThin 判断 now 这一步做市商是不是撤退了。
func (s *Sim) isThin(now int64) bool { return now >= s.thinFrom && now < s.thinUntil }

// thinNotices 在做市商撤退、恢复的那一步各说一句。
func (s *Sim) thinNotices() {
	thin := s.isThin(s.now)
	switch {
	case thin && !s.wasThin:
		s.log(Event{Kind: KindScenario, Text: fmt.Sprintf("做市商撤掉大部分报价：贴身的报价全撤了，每边只在离价格 1.5%%、3%%、4.5%% 的地方各留 %s BTC"+
			"（超出价格带的挪到价格带边上）", qty(thinSize)), Lines: []string{"这时候强平单按破产价格基本成交不了：订单簿接不住，轮到保险基金和 ADL"}})
	case !thin && s.wasThin:
		s.log(Event{Kind: KindScenario, Text: "做市商按新的价格恢复报价"})
	}
	s.wasThin = thin
}

// forEpisodes 对每个进行中的暴跌、拉升做 f（统计强平、赔付、ADL……）。
func (s *Sim) forEpisodes(f func(ep *episode)) {
	for _, ep := range s.episodes {
		f(ep)
	}
}

// finishEpisodes 把到时间的暴跌、拉升汇总成一条事件。
func (s *Sim) finishEpisodes() {
	keep := s.episodes[:0]
	for _, ep := range s.episodes {
		if s.now < ep.end {
			keep = append(keep, ep)
			continue
		}
		lines := []string{
			fmt.Sprintf("强平 %d 次（其中部分强平以后救回来 %d 次）", ep.liqs, ep.rescued),
			fmt.Sprintf("保险基金赔付 %d 次，合计 %s USDT；穿仓 %d 次，保险基金补了 %s USDT", ep.payouts, usdt(ep.paid), ep.bankrupts, usdt(ep.covered)),
			fmt.Sprintf("ADL %d 笔，合计减仓 %s BTC", ep.adls, qty(ep.adlQty)),
			fmt.Sprintf("保险基金 %s → %s USDT（中间还收了强平清算费）", usdt(ep.insurance), usdt(s.e.InsuranceFund())),
		}
		s.log(Event{Kind: KindScenario, Text: fmt.Sprintf("%s结束（%s–%s）：汇总", ep.title, clock(ep.start), clock(s.now)), Lines: lines})
	}
	s.episodes = keep
}

// ---------- 插针 ----------

// spikeReport 是一次插针：砸之前的价格、砸了多少、针尖在哪、砸之前每个多仓的强平价格。
type spikeReport struct {
	qty, filled, low                  int64
	lastBefore, markBefore, indexFrom int64
	longs                             []spikeTarget
}

type spikeTarget struct {
	id  uint64
	liq int64 // 砸盘之前的强平价格
}

// dump 是插针：大户下一个市价卖单，数量正好是价格带以内的全部买单。市价单按标记价格 −5% 的保护价转成 IOC 限价单
// （规则 12），所以这一单会把价格带以内的买单一扫而空，最后一笔成交在最远的那笔买单上，就是针尖。
// 买盘被扫空以后这一分钟盘口缺一边，基差不采样（price.BasisTracker 的规则），P2 不受影响。
func (s *Sim) dump() {
	m, _ := s.e.Market(s.sym.Name)
	floor := fixed.MulDiv(m.MarkPrice, engine.RateScale-s.sym.MarketSlippage, engine.RateScale, fixed.Ceil)
	depth, _ := s.e.Depth(s.sym.Name, 0)
	var q int64
	for _, l := range depth.Bids {
		if l.Price >= floor {
			q += l.Qty
		}
	}
	if q == 0 {
		s.log(Event{Kind: KindScenario, Text: "插针没砸成：价格带以内一笔买单都没有"})
		return
	}
	r := &spikeReport{qty: q, lastBefore: m.LastTradePrice, markBefore: m.MarkPrice, indexFrom: m.IndexPrice}
	for _, t := range s.traders {
		if p, _ := s.e.Position(t.id, s.sym.Name); p.Size > 0 && p.LiquidationPrice > 0 {
			r.longs = append(r.longs, spikeTarget{t.id, p.LiquidationPrice})
		}
	}
	res := s.apply(engine.Command{Type: engine.CmdPlaceOrder, UserID: whaleID, Symbol: s.sym.Name, Side: matching.Sell,
		OrderType: matching.Market, Qty: q})
	for _, ev := range res.Events {
		if ev.Type == engine.EvTrade && ev.TakerOrderID == res.OrderID && (r.low == 0 || ev.Price < r.low) {
			r.low = ev.Price
		}
	}
	r.filled, _ = fills(res)
	if r.filled == 0 {
		s.log(Event{Kind: KindScenario, Text: "插针没砸成：大户的卖单被拒绝了（" + res.Rejected + "）"})
		return
	}
	s.spike, s.lastSpike = r, r
	s.addMarker("scenario", "插针", 0)
}

// reportSpike 在价格服务之后讲插针的结果：针尖在哪、标记价格动了多少、越过了谁的强平价格、谁被强平了。
func (s *Sim) reportSpike() {
	r := s.spike
	s.spike = nil
	m, _ := s.e.Market(s.sym.Name)
	lines := []string{
		fmt.Sprintf("现货没跌：指数 %s → %s；标记价格 %s → %s（%s）", px(r.indexFrom), px(m.IndexPrice), px(r.markBefore),
			px(m.MarkPrice), signedPct2(ratio(m.MarkPrice, r.markBefore))),
		fmt.Sprintf("标记价格 = P1 %s、P2 %s、P3 %s 的中位数：P3 是插针打出来的最新成交价，离得最远，被中位数挡在外面",
			px(s.mark.P1), px(s.mark.P2), px(s.mark.P3)),
	}
	var safe, hit []string
	for _, c := range r.longs {
		if c.liq < r.low {
			continue // 针尖没扎到它的强平价格
		}
		who := fmt.Sprintf("%s（强平价格 %s）", s.name(c.id), px(c.liq))
		if s.liquidated[c.id] {
			hit = append(hit, who)
		} else {
			safe = append(safe, who)
		}
	}
	switch {
	case len(safe) > 0:
		lines = append(lines, fmt.Sprintf("最新成交价越过了 %s 的强平价格；但强平只看标记价格（规则 15），没有人因为这根针被强平",
			strings.Join(safe, "、")))
	case len(hit) == 0:
		lines = append(lines, "这时候没有多仓的强平价格在针的范围里（多头都很安全，或者刚被强平还没回来）")
	}
	if len(hit) > 0 {
		lines = append(lines, fmt.Sprintf("%s 被强平了：标记价格本身也到了它的强平价格，和插针无关", strings.Join(hit, "、")))
	}
	lines = append(lines, "接下来几分钟大户分批把空单买回来，最新成交价回到正常")
	s.log(Event{Kind: KindScenario, Text: fmt.Sprintf("插针：大户一笔市价卖单 %s BTC 砸穿买盘，成交价从 %s 一路打到 %s（比标记价格 %s）",
		qty(r.filled), px(r.lastBefore), px(r.low), signedPct2(ratio(r.low, r.markBefore))), Lines: lines})
}

// ---------- 交易所报错价 ----------

// reportDistorts 讲报错价被指数过滤的过程（每次报错价只讲第一分钟），到时间的报错价结束。
func (s *Sim) reportDistorts() {
	keep := s.distorts[:0]
	for _, d := range s.distorts {
		if s.now >= d.to {
			s.log(Event{Kind: KindIndex, Text: d.source + " 的报价恢复正常，重新参与指数价格"})
			continue
		}
		keep = append(keep, d)
		if d.active(s.now) && !d.reported {
			d.reported = true
			s.reportIndexFilter(d.source)
		}
	}
	s.distorts = keep
}

// reportIndexFilter 打印这一分钟每个来源的过滤结果，和"要是不过滤会怎样"。
func (s *Sim) reportIndexFilter(source string) {
	var lines []string
	var sum, weights int64
	verdict := "保留"
	for _, src := range s.idx.Sources {
		sum += fixed.Mul(src.Price, src.Weight)
		weights += src.Weight
		lines = append(lines, fmt.Sprintf("%s 报价 %s（权重 %d），偏离中位数 %s → %s", src.Source, px(src.Price), src.Weight,
			pct2(src.Deviation), src.Verdict))
		if src.Source == source {
			verdict = src.Verdict.String()
		}
	}
	naive := fixed.Div(sum, max(weights, 1), fixed.Round)
	if s.idx.OK {
		lines = append(lines, fmt.Sprintf("指数 = 留下来的来源按权重平均 = %s；要是不过滤、三个来源直接按权重平均，指数会是 %s（%s），"+
			"标记价格跟着跳，空头会被冤枉强平", px(s.idx.Price), px(naive), signedPct2(ratio(naive, s.idx.Price))))
	} else {
		lines = append(lines, "留下来的来源不到 2 个：这一分钟不更新指数，也不发 CmdMarkPrice")
	}
	text := fmt.Sprintf("指数价格过滤掉了 %s 的报错价", source)
	if verdict != price.Outlier.String() {
		text = fmt.Sprintf("%s 报错价，但这一分钟它的结局是\"%s\"", source, verdict)
	}
	s.log(Event{Kind: KindIndex, Text: text, Lines: lines})
}

// afterPrices 在价格服务之后讲场景的结果。
func (s *Sim) afterPrices() {
	if s.spike != nil {
		s.reportSpike()
	}
	s.reportDistorts()
	s.finishEpisodes()
}

// scenarioBanner 是网页上"正在发生什么"的一句话，没有进行中的场景时是空的。
func (s *Sim) scenarioBanner() string {
	var parts []string
	for _, m := range s.moves {
		if s.now > m.start && s.now <= m.start+m.dur {
			total := m.dur / minute
			done := (s.now - m.start) / minute
			verb := "暴跌"
			if m.change > 0 {
				verb = "拉升"
			}
			parts = append(parts, fmt.Sprintf("%s进行中：第 %d/%d 分钟，现货已经%s", verb, done, total, signedPct2(m.at(s.now))))
		}
	}
	if s.isThin(s.now) {
		parts = append(parts, "做市商撤掉了大部分报价")
	}
	for _, d := range s.distorts {
		if d.active(s.now) {
			parts = append(parts, fmt.Sprintf("%s 在报错价（还有 %d 分钟）", d.source, (d.to-s.now)/minute))
		}
	}
	if s.spikeNext {
		parts = append(parts, "下一分钟插针")
	}
	if p, _ := s.e.Position(whaleID, s.sym.Name); p.Size != 0 {
		parts = append(parts, fmt.Sprintf("大户在买回砸盘的空单（还剩 %s BTC）", qty(abs(p.Size))))
	}
	return strings.Join(parts, "；")
}
