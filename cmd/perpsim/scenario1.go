package main

import (
	"fmt"
	"io"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
	"github.com/jinxue-jay/perp-engine/price"
)

// scenario1：正常交易和资金费。
//
// 两个做市商在真实价格上面 0.12% 挂单（合约比现货贵一点），四个用户开多开空，价格小幅波动，
// 跑过 08:00 UTC 的一次结算：资金费率怎么从溢价采样算出来、谁付谁收多少、保险基金收到多少舍入差额。
func scenario1(w io.Writer, seed int64) *Stats {
	start := at(6, 59, 30)
	s := newSim(w, price.FeedConfig{
		Seed: seed, Start: start, Step: 1000, StartPrice: 500_000, Volatility: 1_500,
		Sources: []price.FeedSource{
			{Name: "binance", Weight: 40, Noise: 500},
			{Name: "okx", Weight: 30, Noise: 500},
			{Name: "coinbase", Weight: 30, Noise: 800},
		},
	})
	s.title("场景 1：正常交易和资金费")
	fmt.Fprintln(w, "三个现货交易所报价，价格服务每秒算一次指数和标记价格；两个做市商在现货价格上面 0.12% 挂单，")
	fmt.Fprintln(w, "合约比现货贵，溢价为正，多头要付资金费给空头。模拟从 06:59:30 跑到 08:00:05，经过 08:00 的一次结算。")
	fmt.Fprintln(w)

	const (
		mm1, mm2                uint64 = 1, 2
		alice, bob, carol, dave uint64 = 3, 4, 5, 6
	)
	s.account(mm1, "mm1", 2_000_000*engine.USDT, 20, engine.Cross)
	s.account(mm2, "mm2", 2_000_000*engine.USDT, 20, engine.Cross)
	s.makers = []*maker{
		{id: mm1, levels: 5, size: 300, spread: 10_000, gap: 20_000, premium: 120_000},
		{id: mm2, levels: 5, size: 250, spread: 20_000, gap: 30_000, premium: 120_000},
	}
	s.account(alice, "alice", 5_000*engine.USDT, 10, engine.Cross)
	s.account(bob, "bob", 3_000*engine.USDT, 20, engine.Isolated)
	s.account(carol, "carol", 2_000*engine.USDT, 25, engine.Cross)
	s.account(dave, "dave", 11_000*engine.USDT, 5, engine.Cross)
	s.say("开户：做市商 mm1、mm2 各 2,000,000 USDT；alice 5,000（全仓 10 倍）、bob 3,000（逐仓 20 倍）、" +
		"carol 2,000（全仓 25 倍）、dave 11,000（全仓 5 倍）")

	s.onFunding = func(f price.Funding, samples []int64, res engine.Result) { s.explainFunding(f, samples, res) }
	s.run(at(8, 0, 5), func(now int64) {
		if (now-start)%10_000 == 0 {
			s.requote() // 做市商每 10 秒重新报一次价
		}
		switch now {
		case at(7, 5, 0):
			s.trade(alice, matching.Buy, 500, false, "开多", "全仓 10 倍")
		case at(7, 12, 0):
			s.trade(bob, matching.Sell, 400, false, "开空", "逐仓 20 倍")
		case at(7, 20, 0):
			s.trade(carol, matching.Buy, 300, false, "开多", "全仓 25 倍")
		case at(7, 31, 0):
			s.trade(dave, matching.Sell, 1_000, false, "开空", "全仓 5 倍")
		case at(7, 45, 0):
			s.trade(alice, matching.Sell, 200, true, "平多", "只减仓单，平掉一部分")
		}
	}, func(now int64) {
		if now%(10*minute) == 0 && now < at(8, 0, 0) {
			s.minuteReport()
		}
	})

	fmt.Fprintln(w)
	s.say("结算以后的账户")
	s.accounts(mm1, mm2, alice, bob, carol, dave)
	fmt.Fprintln(w)
	return s.finish()
}

// minuteReport 打印整分钟采样：指数、标记价格的三个候选价、盘口、冲击价格、溢价和预测资金费率。
func (s *Sim) minuteReport() {
	m := s.sample
	s.say("指数 %s，标记价格 %s（P1 %s、P2 %s、P3 %s 取中位数）", s.px(s.index), s.px(s.mark.Price),
		s.px(s.mark.P1), s.px(s.mark.P2), s.px(s.mark.P3))
	if !m.okBid || !m.okAsk || !m.okIB || !m.okIA {
		s.note("盘口缺一边，这一分钟的溢价按 0 算")
		return
	}
	est := s.funding.Estimate()
	s.note("买一 %s / 卖一 %s；冲击买价 %s / 冲击卖价 %s（按 25,000 USDT 吃单的均价）→ 溢价 %s，预测资金费率 %s",
		s.px(m.bid), s.px(m.ask), s.px(m.impactBid), s.px(m.impactAsk), pct(m.premium), pct(est.Rate))
}

// explainFunding 讲资金费率怎么来的，以及谁付谁收多少（规则 14）。
func (s *Sim) explainFunding(f price.Funding, samples []int64, res engine.Result) {
	s.say("资金费结算（每天 00:00、08:00、16:00 UTC 各一次，这是 08:00 那次）")
	n := int64(len(samples))
	var sum int64
	for _, p := range samples {
		sum += p
	}
	simple := int64(0)
	if n > 0 {
		simple = fixed.Div(sum, n, fixed.Round)
	}
	s.note("这一期采到 %d 个溢价样本：模拟从 06:59:30 开始，只有 07:00–08:00 每分钟一个（08:00 这个也算这一期）", f.Samples)
	s.note("按 1, 2, …, %d 加权，越近的样本权重越大：平均溢价 %s（简单平均是 %s）", n, pct(f.AvgPremium), pct(simple))
	gap := price.InterestRate - f.AvgPremium
	clamped := min(max(gap, -price.PremiumClamp), price.PremiumClamp)
	op := "+"
	if clamped < 0 {
		op = "-"
	}
	s.note("资金费率 = 平均溢价 + clamp(0.01%% − 平均溢价, −0.05%%, +0.05%%)")
	s.note("         = %s + clamp(%s, -0.05%%, +0.05%%) = %s %s %s = %s",
		pct(f.AvgPremium), pct(gap), pct(f.AvgPremium), op, pct(abs(clamped)), pct(f.Rate))
	switch {
	case clamped == gap:
		s.note("平均溢价在 −0.04%%～+0.06%% 里，clamp 不起作用，资金费率就是利率 0.01%%")
	case clamped < 0:
		s.note("平均溢价超出了 +0.06%%：资金费率跟着溢价走，比平均溢价少 0.05%%")
	default:
		s.note("平均溢价低于 −0.04%%：资金费率跟着溢价走，比平均溢价多 0.05%%")
	}
	if f.Rate > 0 {
		s.note("费率为正：多头付钱给空头，按刚才那条 CmdMarkPrice 的标记价格 %s 算名义价值", s.px(s.mark.Price))
	} else {
		s.note("费率不为正：空头付钱给多头，按标记价格 %s 算名义价值", s.px(s.mark.Price))
	}
	var paid, received int64
	for _, ev := range res.Events {
		if ev.Type != engine.EvFunding {
			continue
		}
		dir := "多"
		if ev.Size < 0 {
			dir = "空"
		}
		notional := fixed.Mul(fixed.Mul(abs(ev.Size), ev.MarkPrice), s.cfg.Scale())
		where := "钱包"
		if ev.Mode == engine.Isolated {
			where = "逐仓保证金"
		}
		if ev.Amount < 0 {
			paid -= ev.Amount
			s.note("    %-6s %s %s BTC，名义价值 %s × %s = 付 %s（向上取整，从%s扣）", s.name(ev.UserID), dir,
				s.qty(abs(ev.Size)), usdt(notional), pct(abs(ev.FundingRate)), usdt(-ev.Amount), where)
		} else {
			received += ev.Amount
			s.note("    %-6s %s %s BTC，名义价值 %s × %s = 收 %s（向下取整，进%s）", s.name(ev.UserID), dir,
				s.qty(abs(ev.Size)), usdt(notional), pct(abs(ev.FundingRate)), usdt(ev.Amount), where)
		}
	}
	s.note("付款合计 %s，收款合计 %s，差额 %s 是舍入差额，进保险基金：钱不会凭空多出来", usdt(paid), usdt(received),
		usdt(paid-received))
}
