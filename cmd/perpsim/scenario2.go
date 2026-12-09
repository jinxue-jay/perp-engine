package main

import (
	"fmt"
	"io"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
	"github.com/jinxue-jay/perp-engine/price"
)

// scenario2：暴跌引发连环强平。
//
// 五个多头（大多是高杠杆）、三个空头。行情先出一个插曲：coinbase 报出离谱的价格，被指数过滤掉。
// 然后价格一分钟里慢慢跌 2.5%，盘口还厚，高杠杆的多头一个接一个被强平：撤单、分档部分强平、按破产价格平仓、
// 比破产价格多卖出来的钱进保险基金。接着做市商撤掉报价，价格一下子再跌 8%（跳空），订单簿在破产价格接不住：
// 保险基金按差价赔付；放宽到保险基金赔得起的价格还接不住的部分，由 ADL 按排名从赚钱多、杠杆高的空头那里减掉。
func scenario2(w io.Writer, seed int64) *Stats {
	start := at(8, 59, 30)
	gap := at(9, 6, 0)
	s := newSim(w, price.FeedConfig{
		Seed: seed, Start: start, Step: 1000, StartPrice: 500_000, Volatility: 1_000,
		Sources: []price.FeedSource{
			{Name: "binance", Weight: 40, Noise: 500},
			{Name: "okx", Weight: 30, Noise: 500},
			{Name: "coinbase", Weight: 30, Noise: 800},
		},
		Script: []price.Event{
			{Kind: price.Distort, Source: "coinbase", At: at(9, 2, 0), Duration: minute, Change: 25_000_000}, // 报高 25%
			{Kind: price.Move, At: at(9, 4, 0), Duration: minute, Change: -2_500_000},                        // 一分钟里跌 2.5%
			{Kind: price.Move, At: gap, Change: -8_000_000},                                                  // 跳空再跌 8%
		},
	})
	s.title("场景 2：暴跌引发连环强平")
	fmt.Fprintln(w, "五个多头、三个空头、两个做市商，保险基金开始有 1,000 USDT。先看一个现货来源报出离谱的价格被过滤；")
	fmt.Fprintln(w, "然后价格一分钟里跌 2.5%，高杠杆的多头一个接一个被强平；接着做市商撤掉报价，价格跳空再跌 8%，")
	fmt.Fprintln(w, "订单簿接不住，轮到保险基金和 ADL。")
	fmt.Fprintln(w)

	const (
		mm1, mm2                       uint64 = 1, 2
		alice, bob, carol, dave, henry uint64 = 3, 4, 5, 6, 10
		erin, frank, grace             uint64 = 7, 8, 9
	)
	s.account(mm1, "mm1", 2_000_000*engine.USDT, 20, engine.Cross)
	s.account(mm2, "mm2", 2_000_000*engine.USDT, 20, engine.Cross)
	s.makers = []*maker{
		{id: mm1, levels: 5, size: 300, spread: 10_000, gap: 20_000},
		{id: mm2, levels: 5, size: 250, spread: 20_000, gap: 30_000},
	}
	s.account(alice, "alice", 1_600*engine.USDT, 50, engine.Cross)
	s.account(bob, "bob", 450*engine.USDT, 50, engine.Cross)
	s.account(carol, "carol", 2_000*engine.USDT, 20, engine.Isolated)
	s.account(dave, "dave", 130*engine.USDT, 100, engine.Cross)
	s.account(henry, "henry", 900*engine.USDT, 15, engine.Cross)
	s.account(erin, "erin", 3_500*engine.USDT, 10, engine.Cross)
	s.account(frank, "frank", 20_000*engine.USDT, 3, engine.Cross)
	s.account(grace, "grace", 1_000*engine.USDT, 20, engine.Isolated)
	s.must(s.apply(engine.Command{Type: engine.CmdFundInsurance, Amount: 1_000 * engine.USDT}))
	s.say("开户：多头 alice 1,600（全仓 50 倍）、bob 450（全仓 50 倍）、carol 2,000（逐仓 20 倍）、dave 130（全仓 100 倍）、")
	s.note("henry 900（全仓 15 倍）；空头 erin 3,500（全仓 10 倍）、frank 20,000（全仓 3 倍）、grace 1,000（逐仓 20 倍）；")
	s.note("保险基金注资 1,000")

	longs := []uint64{alice, bob, carol, dave, henry}
	shorts := []uint64{erin, frank, grace}
	thin := false
	s.run(at(9, 7, 0), func(now int64) {
		switch {
		case now == at(9, 5, 30):
			// 跳空之前做市商撤退：撤掉报价，只在离价格 3%–5% 的地方留几笔小单
			for _, mk := range s.makers {
				mk.thin = true
			}
			thin = true
			s.requote()
			bid, _, _, _ := s.e.BestBidAsk(s.cfg.Name)
			s.say("做市商撤掉大部分报价，买盘只剩离价格 3%%–5%% 的几笔小单（买一 %s）", s.px(bid))
		case now == gap:
			s.say("跳空：现货价格一下子又跌了 8%%（真实价格 %s），盘口上只有刚才那几笔小单", s.px(s.tick.Fair))
		case now == at(9, 6, 30):
			for _, mk := range s.makers {
				mk.thin = false
			}
			thin = false
			s.requote()
			s.say("做市商按新的价格恢复报价")
		case !thin && (now-start)%10_000 == 0:
			s.requote()
		}
		switch now {
		case at(9, 0, 31):
			s.trade(alice, matching.Buy, 1_200, false, "开多", "全仓 50 倍，名义价值约 6 万，在第 2 档")
		case at(9, 0, 41):
			s.trade(bob, matching.Buy, 400, false, "开多", "全仓 50 倍")
		case at(9, 0, 51):
			s.trade(carol, matching.Buy, 600, false, "开多", "逐仓 20 倍")
		case at(9, 1, 1):
			s.trade(dave, matching.Buy, 200, false, "开多", "全仓 100 倍")
		case at(9, 1, 11):
			s.trade(henry, matching.Buy, 250, false, "开多", "全仓 15 倍")
		case at(9, 1, 21):
			s.trade(erin, matching.Sell, 300, false, "开空", "全仓 10 倍")
		case at(9, 1, 31):
			s.trade(frank, matching.Sell, 1_000, false, "开空", "全仓 3 倍")
		case at(9, 1, 41):
			s.trade(grace, matching.Sell, 250, false, "开空", "逐仓 20 倍")
		case at(9, 1, 45):
			tp := fixed.MulDiv(s.mark.Price, engine.RateScale+3_000_000, engine.RateScale, fixed.Floor)
			s.limit(alice, matching.Sell, tp, 500, true)
			s.say("alice 挂一个只减仓的止盈单：卖 0.500 @ %s", s.px(tp))
		}
	}, func(now int64) {
		switch now {
		case at(9, 1, 50):
			s.say("开完仓以后（标记价格 %s）：每个人的强平价格（规则 17）就是下面会被强平的位置", s.px(s.mark.Price))
			s.accounts(append(longs, shorts...)...)
		case at(9, 2, 0), at(9, 3, 0):
			s.indexReport()
		case at(9, 4, 0):
			s.say("行情开始下跌：一分钟里跌 2.5%%，标记价格 %s", s.px(s.mark.Price))
		case at(9, 5, 0):
			s.say("一分钟跌完，标记价格 %s", s.px(s.mark.Price))
		case at(9, 5, 40):
			s.adlTable(shorts)
		case gap:
			s.say("跳空以后：指数 %s，标记价格 %s（P1 %s、P2 %s、P3 %s 取中位数；最新成交价 P3 还停在跌之前，被中位数挡在外面）",
				s.px(s.index), s.px(s.mark.Price), s.px(s.mark.P1), s.px(s.mark.P2), s.px(s.mark.P3))
		}
	})

	fmt.Fprintln(w)
	s.say("最后的账户")
	s.accounts(append(longs, shorts...)...)
	s.say("保险基金：开始 1,000.00，收到清算费 %s，赔付 %s，最后 %s", usdt(s.stats.InsuranceIn), usdt(s.stats.InsuranceOut),
		usdt(s.e.InsuranceFund()))
	fmt.Fprintln(w)
	return s.finish()
}

// indexReport 打印这一秒每个现货来源的过滤结果。
func (s *Sim) indexReport() {
	r := s.idx
	s.say("指数价格：%d 个来源", len(r.Sources))
	for _, src := range r.Sources {
		extra := ""
		if src.Verdict == price.Kept || src.Verdict == price.Outlier {
			extra = "，偏离中位数 " + pct(src.Deviation)
		}
		s.note("    %-8s 报价 %s（权重 %d）%s → %s", src.Source, s.px(src.Price), src.Weight, extra, src.Verdict)
	}
	if r.OK {
		s.note("留下来的按权重平均：指数 %s", s.px(r.Price))
	} else {
		s.note("留下来的不到 2 个，这次不更新指数，也不发 CmdMarkPrice")
	}
}

// adlTable 打印空仓的 ADL 排名（规则 16 第 5 步）：多头穿仓时，排在前面的先被减仓。
func (s *Sim) adlTable(names []uint64) {
	s.say("这时候空仓的 ADL 排名（标记价格 %s）：", s.px(s.mark.Price))
	s.note("分数 = 盈利率 × 有效杠杆；盈利率 = 未实现盈亏 ÷ 开仓成本，有效杠杆 = 名义价值 ÷ 权益（逐仓用仓位自己的权益）")
	show := make(map[uint64]bool)
	for _, id := range names {
		show[id] = true
	}
	rank := 0
	for _, ent := range s.e.ADLRanking(s.cfg.Name, matching.Sell) {
		rank++
		if !show[ent.UserID] {
			s.note("    第 %d 名 %s（做市商）分数 %s", rank, s.name(ent.UserID), score(ent.Score))
			continue
		}
		ratio := fixed.MulDiv(ent.UnrealizedPnL, engine.RateScale, ent.Cost, fixed.Round)
		lev := "无穷大"
		if ent.Equity > 0 {
			lev = decimal(fixed.MulDiv(ent.Notional, 100, ent.Equity, fixed.Round), 2) + " 倍"
		}
		s.note("    第 %d 名 %-5s（%s）盈利率 %s × 有效杠杆 %s = %s", rank, s.name(ent.UserID), modeName(ent.Mode),
			pct(ratio), lev, score(ent.Score))
	}
}
