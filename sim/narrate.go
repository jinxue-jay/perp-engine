package sim

import (
	"fmt"
	"strings"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
	"github.com/jinxue-jay/perp-engine/price"
)

// 把引擎吐出来的事件翻译成中文，放进事件流（和 cmd/perpsim 的 narrateRisk 是同一个思路）。
//
// 一次强平在引擎里是一串事件：liquidation（开始）→ order_done（第 1 步撤单）→ partial_liq（第 2 步）
// → full_liq（第 3 步）→ insurance_payout（第 4 步）→ adl（第 5 步，一个对手方一条）→ liquidation_done（第 6 步）。
// 这里把它们收成一条事件，每一步一行；穿仓（bankruptcy）单独一条。

// liqStory 收集一次强平的每一步，强平结束时变成一条事件。
type liqStory struct {
	ev       Event
	user     uint64
	canceled []engine.Event // 第 1 步撤掉的挂单
	step1    bool           // 第 1 步那一行写了没有
	adl      bool           // 第 5 步的标题行写了没有
}

func (l *liqStory) line(format string, args ...any) {
	l.ev.Lines = append(l.ev.Lines, fmt.Sprintf(format, args...))
}

func (l *liqStory) tag(t string) {
	for _, x := range l.ev.Tags {
		if x == t {
			return
		}
	}
	l.ev.Tags = append(l.ev.Tags, t)
}

// cancelStep 写第 1 步：撤单。撤掉的挂单在第 2、3 步之前已经收集好了。
func (l *liqStory) cancelStep() {
	if l.step1 {
		return
	}
	l.step1 = true
	if len(l.canceled) == 0 {
		l.line("① 撤单：没有挂单。撤单不改变权益和维持保证金，本来也救不回来")
		return
	}
	var parts []string
	for _, o := range l.canceled {
		ro := ""
		if o.ReduceOnly {
			ro = "，只减仓"
		}
		parts = append(parts, fmt.Sprintf("%s %s @ %s%s", sideName(o.Side), qty(o.Qty-o.FilledQty), px(o.Price), ro))
	}
	l.line("① 撤单：撤掉 %d 张挂单（%s）。撤单不改变权益和维持保证金，救不回来；撤是为了强平单不撞上自己的挂单",
		len(parts), strings.Join(parts, "；"))
}

// narrate 讲一条 CmdMarkPrice 或 CmdFunding 引发的强平、ADL、穿仓（规则 15–18）。
func (s *Sim) narrate(res engine.Result) {
	var cur *liqStory
	for _, ev := range res.Events {
		if ev.Type == engine.EvLiquidation {
			s.endLiq(cur)
			cur = s.beginLiq(ev)
			continue
		}
		if ev.Type == engine.EvBankruptcy {
			s.reportBankruptcy(ev)
			continue
		}
		if cur == nil {
			continue
		}
		switch ev.Type {
		case engine.EvOrderDone:
			if ev.Reason == engine.CancelLiquidation && ev.UserID == cur.user {
				cur.canceled = append(cur.canceled, ev)
			}
		case engine.EvPartialLiq:
			cur.cancelStep()
			cur.tag("部分强平")
			cur.line("② 分档部分强平：仓位在第 2 档以上，按破产价格 %s 下 IOC 单%s %s BTC（减到上一档的上限），订单簿接住 %s",
				px(ev.BankruptcyPrice), sideName(ev.Side), qty(ev.Qty), qty(ev.FilledQty))
		case engine.EvFullLiq:
			cur.cancelStep()
			cur.line("③ 全部强平：按破产价格 %s 下 IOC 单%s %s BTC，订单簿接住 %s",
				px(ev.BankruptcyPrice), sideName(ev.Side), qty(ev.Qty), qty(ev.FilledQty))
		case engine.EvInsurancePayout:
			switch {
			case ev.FilledQty == 0:
				cur.line("④ 保险基金接手：价格放宽到 %s（保险基金正好赔光的价格），订单簿还是一笔都接不住，保险基金没动", px(ev.Price))
			case ev.Amount == 0:
				cur.line("④ 保险基金接手：价格放宽到 %s，又成交 %s；破产价格按当时的状态重算是 %s，成交价都不比它差，保险基金不用赔",
					px(ev.Price), qty(ev.FilledQty), px(ev.BankruptcyPrice))
			default:
				cur.tag("保险基金赔付")
				s.forEpisodes(func(ep *episode) { ep.payouts++; ep.paid += ev.Amount })
				cur.line("④ 保险基金接手：价格放宽到 %s（保险基金正好赔光的价格），又成交 %s；比破产价格 %s 差的部分由保险基金赔付 %s，保险基金剩 %s",
					px(ev.Price), qty(ev.FilledQty), px(ev.BankruptcyPrice), usdt(ev.Amount), usdt(ev.Insurance))
			}
		case engine.EvADL:
			if !cur.adl {
				cur.adl = true
				cur.tag("ADL")
				cur.line("⑤ ADL：剩下的仓位按破产价格 %s 从反方向的仓位里减，不经过订单簿；排名 = 盈利率 × 有效杠杆，高的先减", px(ev.Price))
			}
			cur.line("    第 %d 名 %s（分数 %s）被减仓 %s BTC", ev.Rank, s.name(ev.Counterparty), score(ev.Score), qty(ev.Qty))
			s.forEpisodes(func(ep *episode) { ep.adls++; ep.adlQty += ev.Qty })
			if t := s.trader(ev.Counterparty); t != nil {
				t.adlAt = s.now
				t.adlNote = fmt.Sprintf("被 ADL 减仓 %s BTC @ %s（第 %d 名，分数 %s）", qty(ev.Qty), px(ev.Price), ev.Rank, score(ev.Score))
			}
		case engine.EvLiquidationDone:
			cur.cancelStep()
			t := s.trader(ev.UserID)
			switch {
			case ev.Reason == engine.LiquidationRescued:
				cur.tag("救回来了")
				cur.line("部分强平以后恢复健康，停在第 2 步：剩下的仓位和保证金还是 %s 的", s.name(ev.UserID))
				s.forEpisodes(func(ep *episode) { ep.rescued++ })
				if t != nil {
					t.rescuedAt = s.now
				}
			case ev.Amount > 0:
				cur.line("⑥ 结束：仓位清零，剩下的保证金 %s 作为清算费进保险基金（成交价比破产价格好的部分，加上破产价格取整到 tick 留下的零头）", usdt(ev.Amount))
			default:
				cur.line("⑥ 结束：仓位清零，没有剩下的保证金")
			}
			if t != nil && ev.Reason == engine.LiquidationClosed {
				t.waitUntil = s.now + t.cooldown
				cur.line("%s 歇 %d 分钟，%s 重新充值再进场", t.name, t.cooldown/minute, clock(t.waitUntil))
			}
			s.endLiq(cur)
			cur = nil
		}
	}
	s.endLiq(cur)
}

// beginLiq 开始讲一次强平：谁、什么仓位、为什么（权益 ≤ 维持保证金）。在图上当时的标记价格处打一个点。
func (s *Sim) beginLiq(ev engine.Event) *liqStory {
	p := s.beforeRisk[ev.UserID]
	m, _ := s.e.Market(s.sym.Name)
	dir, kind := "多", "liq_long"
	if p.Size < 0 {
		dir, kind = "空", "liq_short"
	}
	s.liquidated[ev.UserID] = true
	s.addMarker(kind, s.name(ev.UserID), m.MarkPrice)
	s.forEpisodes(func(ep *episode) { ep.liqs++ })
	if t := s.trader(ev.UserID); t != nil {
		t.liqCount++
		t.liqAt = s.now
	}
	text := fmt.Sprintf("强平 %s（%s %d 倍，%s %s BTC，开仓均价 %s）：权益 %s ≤ 维持保证金 %s，标记价格 %s",
		s.name(ev.UserID), modeName(ev.Mode), p.Leverage, dir, qty(abs(p.Size)), px(p.EntryPrice),
		usdt(ev.Equity), usdt(ev.MaintMargin), px(m.MarkPrice))
	return &liqStory{ev: Event{Kind: KindLiquidation, Text: text}, user: ev.UserID}
}

func (s *Sim) endLiq(l *liqStory) {
	if l != nil {
		s.log(l.ev)
	}
}

// reportBankruptcy 讲穿仓（规则 15）：没有仓位了钱包还是负的，保险基金补；不够补的留在钱包上。
func (s *Sim) reportBankruptcy(ev engine.Event) {
	text := fmt.Sprintf("穿仓 %s：仓位已经没了，钱包还欠 %s USDT，保险基金补 %s，还差 %s",
		s.name(ev.UserID), usdt(ev.Amount+ev.Deficit), usdt(ev.Amount), usdt(ev.Deficit))
	s.forEpisodes(func(ep *episode) { ep.bankrupts++; ep.covered += ev.Amount })
	if t := s.trader(ev.UserID); t != nil {
		t.bankruptAt = s.now
		t.bankruptNote = fmt.Sprintf("穿仓：保险基金补了 %s", usdt(ev.Amount))
		if t.waitUntil == 0 {
			t.waitUntil = s.now + t.cooldown
		}
	}
	s.log(Event{Kind: KindBankruptcy, Text: text, Tags: []string{"穿仓"}, Lines: []string{
		"亏损超过了保证金：通常是自己在很薄的盘口里成交（比如恐慌市价平仓），成交价比标记价格差太多",
		"规则 15：没有仓位、钱包小于 0 的账户，先撤掉挂单，再由保险基金补到 0；保险基金不够，没补上的部分留在钱包上，以后接着补",
	}})
}

// FundingSettlement 是一次资金费结算的结果，网页顶栏显示"上次结算的费率"。
type FundingSettlement struct {
	Time       int64 `json:"time"`
	Rate       int64 `json:"rate"`        // 资金费率，1e-8，正数多头付给空头
	AvgPremium int64 `json:"avg_premium"` // 这一期的加权平均溢价，1e-8
	Samples    int   `json:"samples"`     // 这一期的溢价采样数
	Mark       int64 `json:"mark"`        // 引擎按哪个标记价格收付的：同一分钟先发的那条 CmdMarkPrice 的价格
	Paid       int64 `json:"paid"`        // 付款方合计，1e-6 USDT
	Received   int64 `json:"received"`    // 收款方合计
}

// reportFunding 讲一次资金费结算：费率怎么来的，谁付谁收，合计多少，舍入差额进保险基金（规则 14）。
func (s *Sim) reportFunding(f price.Funding, res engine.Result) {
	if res.Rejected != "" {
		s.log(Event{Kind: KindFunding, Text: "资金费结算被引擎拒绝了：" + res.Rejected})
		return
	}
	m, _ := s.e.Market(s.sym.Name)
	var paid, received, mark int64
	var payers, payees []string
	for _, ev := range res.Events {
		if ev.Type != engine.EvFunding {
			continue
		}
		mark = ev.MarkPrice
		dir := "多"
		if ev.Size < 0 {
			dir = "空"
		}
		who := fmt.Sprintf("%s（%s %s）%s", s.name(ev.UserID), dir, qty(abs(ev.Size)), usdt(abs(ev.Amount)))
		if ev.Amount < 0 {
			paid -= ev.Amount
			payers = append(payers, who)
		} else {
			received += ev.Amount
			payees = append(payees, who)
		}
	}
	s.settled = &FundingSettlement{Time: s.now, Rate: f.Rate, AvgPremium: f.AvgPremium, Samples: f.Samples,
		Mark: mark, Paid: paid, Received: received}
	s.addMarker("funding", "资金费 "+pct(f.Rate), 0)

	who := "多头付给空头"
	switch {
	case f.Rate < 0:
		who = "空头付给多头"
	case f.Rate == 0:
		who = "不收不付"
	}
	gap := price.InterestRate - f.AvgPremium
	clamped := min(max(gap, -price.PremiumClamp), price.PremiumClamp)
	why := "平均溢价在 −0.04%～+0.06% 之间，clamp 不起作用，资金费率就是利率 0.01%"
	switch {
	case clamped < gap:
		why = "平均溢价低于 −0.04%：合约比现货便宜，资金费率跟着溢价走（比平均溢价多 0.05%）"
	case clamped > gap:
		why = "平均溢价高于 +0.06%：合约比现货贵，资金费率跟着溢价走（比平均溢价少 0.05%）"
	}
	lines := []string{
		fmt.Sprintf("这一期 %d 个溢价采样（每分钟一个），按 1, 2, …, %d 加权，越近的权重越大：平均溢价 %s", f.Samples, f.Samples, pct(f.AvgPremium)),
		fmt.Sprintf("资金费率 = 平均溢价 + clamp(0.01%% − 平均溢价, −0.05%%, +0.05%%) = %s；%s", pct(f.Rate), why),
		fmt.Sprintf("按标记价格 %s 算名义价值：付款方向上取整、收款方向下取整，差额 %s 进保险基金，钱不会凭空多出来",
			px(m.MarkPrice), usdt(paid-received)),
	}
	if len(payers) > 0 {
		lines = append(lines, "付："+strings.Join(payers, "、"))
	}
	if len(payees) > 0 {
		lines = append(lines, "收："+strings.Join(payees, "、"))
	}
	s.log(Event{Kind: KindFunding, Text: fmt.Sprintf("资金费结算（%s UTC）：费率 %s，%s；付款合计 %s，收款合计 %s USDT",
		clock(s.now), pct(f.Rate), who, usdt(paid), usdt(received)), Lines: lines})
}

// trader 按账户 ID 找交易员；做市商、大户返回 nil。
func (s *Sim) trader(id uint64) *trader {
	i := int(id) - int(firstTraderID)
	if i >= 0 && i < len(s.traders) {
		return s.traders[i]
	}
	return nil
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

// marginRatio 是维持保证金 ÷ 权益（1e-8，向上取整）：到 100% 就强平；权益 ≤ 0 时是 MaxInt64。
func marginRatio(mm, equity int64) int64 {
	if equity <= 0 {
		return 1<<63 - 1
	}
	return fixed.MulDiv(mm, engine.RateScale, equity, fixed.Ceil)
}
