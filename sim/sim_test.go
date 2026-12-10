package sim

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/price"
)

// ---------- 小工具 ----------

// since 返回序号大于 from 的事件（环形缓冲里还留着的）。每一步的事件远少于缓冲的容量，一步一收不会漏。
func since(s *Sim, from uint64) []Event {
	var out []Event
	for _, ev := range s.events.list() {
		if ev.Seq > from {
			out = append(out, ev)
		}
	}
	return out
}

// run 走 n 步，返回这期间新增的所有事件。
func run(s *Sim, n int) []Event {
	var out []Event
	for range n {
		from := s.events.seq
		s.Step()
		out = append(out, since(s, from)...)
	}
	return out
}

// tally 是一串事件里各种事情发生的次数。
type tally struct {
	liq, payout, adl, rescued, bankrupt, funding, scenario int
	liqLong, liqShort                                      int
}

func count(evs []Event) tally {
	var t tally
	for _, ev := range evs {
		switch ev.Kind {
		case KindLiquidation:
			t.liq++
			if slices.Contains(ev.Tags, "保险基金赔付") {
				t.payout++
			}
			if slices.Contains(ev.Tags, "ADL") {
				t.adl++
			}
			if slices.Contains(ev.Tags, "救回来了") {
				t.rescued++
			}
			if strings.Contains(ev.Text, "，多 ") {
				t.liqLong++
			} else {
				t.liqShort++
			}
		case KindBankruptcy:
			t.bankrupt++
		case KindFunding:
			t.funding++
		case KindScenario:
			t.scenario++
		}
	}
	return t
}

func stateJSON(t *testing.T, s *Sim) string {
	t.Helper()
	b, err := json.Marshal(s.State())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustInject(t *testing.T, s *Sim, name string) {
	t.Helper()
	if err := s.Inject(name, 0); err != nil {
		t.Fatalf("注入 %s：%v", name, err)
	}
}

func market(s *Sim) engine.MarketView {
	m, _ := s.e.Market(s.sym.Name)
	return m
}

// ---------- 确定性 ----------

// 同一个种子、同样的操作序列（第几步注入什么场景），每一步引擎的状态哈希都一样，最后整个快照（事件流的文字、
// 价格曲线、卡片）逐字节一样；换一个种子，结果就不一样。
func TestSameSeedSameResult(t *testing.T) {
	script := map[int]string{150: "crash", 260: "spike", 330: "distort", 420: "squeeze"}
	a, b := New(Config{Seed: 7}), New(Config{Seed: 7})
	for i := 1; i <= 600; i++ {
		if name, ok := script[i]; ok {
			mustInject(t, a, name)
			mustInject(t, b, name)
		}
		a.Step()
		b.Step()
		if ha, hb := a.StateHash(), b.StateHash(); ha != hb {
			t.Fatalf("第 %d 步状态哈希不一样：%s vs %s", i, ha, hb)
		}
		if i%100 == 0 && stateJSON(t, a) != stateJSON(t, b) {
			t.Fatalf("第 %d 步快照不一样", i)
		}
	}
	c := New(Config{Seed: 8})
	for range 600 {
		c.Step()
	}
	if c.StateHash() == a.StateHash() {
		t.Error("换了种子，状态哈希却一样")
	}
}

// ---------- 不变量 ----------

// 跑 3,000 步（50 个模拟小时），中间每隔一段注入一个场景。模拟每条命令之后都调用 CheckInvariants，
// 对不上就停下，所以跑完没停下就说明每一步都对得上。顺便检查模拟确实"活"着：有强平、有资金费、有人重新进场。
func TestInvariantsHoldForThousandsOfSteps(t *testing.T) {
	steps := 3_000
	if testing.Short() {
		steps = 800
	}
	s := New(Config{Seed: 3})
	scenarios := []string{"crash", "spike", "distort", "squeeze"}
	var evs []Event
	for i := 1; i <= steps; i++ {
		if i%400 == 0 {
			mustInject(t, s, scenarios[(i/400-1)%len(scenarios)])
		}
		evs = append(evs, run(s, 1)...)
		if err := s.Halted(); err != nil {
			t.Fatalf("第 %d 步对账失败：%v", i, err)
		}
	}
	st := s.State()
	if !st.Recon.Conserved || st.Recon.Long != st.Recon.Short || !st.Recon.Invariants {
		t.Fatalf("最后的对账不对：%+v", st.Recon)
	}
	c := count(evs)
	t.Logf("%d 步：强平 %d 次（救回来 %d），保险基金赔付 %d，ADL %d，穿仓 %d，资金费结算 %d 次，命令 %d 条",
		steps, c.liq, c.rescued, c.payout, c.adl, c.bankrupt, c.funding, s.e.LastSeq())
	if c.liq < steps/150 || c.funding < steps/480-1 {
		t.Errorf("模拟太安静了：强平 %d 次、资金费 %d 次", c.liq, c.funding)
	}
	topUps := 0
	for _, tr := range s.traders {
		topUps += tr.topUps
	}
	if topUps == 0 {
		t.Error("被强平的交易员应该重新充值再进场")
	}
}

// ---------- 场景 ----------

// 暴跌：一定有强平和保险基金赔付，也一定有 ADL（做市商撤单，订单簿在破产价格接不住）。
// 换几个种子、在不同的时刻注入，结论都一样；现货确实跌了 15% 左右。
func TestCrashLiquidatesPaysOutAndADL(t *testing.T) {
	for seed := int64(1); seed <= 6; seed++ {
		for _, warm := range []int{120, 300} {
			s := New(Config{Seed: seed})
			run(s, warm)
			index := market(s).IndexPrice
			mustInject(t, s, "crash")
			evs := run(s, 12)
			c := count(evs)
			if c.liq == 0 || c.payout == 0 || c.adl == 0 || c.liqLong == 0 {
				t.Errorf("种子 %d、第 %d 步暴跌：强平 %d（多仓 %d）、保险基金赔付 %d、ADL %d，都应该大于 0",
					seed, warm, c.liq, c.liqLong, c.payout, c.adl)
			}
			if drop := ratio(market(s).IndexPrice, index); drop > -12_000_000 || drop < -18_000_000 {
				t.Errorf("种子 %d：指数应该跌 15%% 左右，实际 %s", seed, pct2(drop))
			}
			if !slices.ContainsFunc(evs, func(e Event) bool { return strings.HasPrefix(e.Text, "暴跌结束") }) {
				t.Errorf("种子 %d：做市商恢复报价时应该有一条暴跌的汇总", seed)
			}
		}
	}
}

// 拉升（轧空）：反过来，空头被强平，ADL 减的是赚钱的多头。
func TestSqueezeLiquidatesShorts(t *testing.T) {
	for seed := int64(1); seed <= 4; seed++ {
		s := New(Config{Seed: seed})
		run(s, 120)
		mustInject(t, s, "squeeze")
		c := count(run(s, 12))
		if c.liqShort == 0 || c.adl == 0 {
			t.Errorf("种子 %d：拉升应该强平空头并且有 ADL：%+v", seed, c)
		}
	}
}

// 插针：最新成交价被砸到某个多头的强平价格以下，但指数和标记价格几乎不动，这个多头没有被强平——
// 强平看的是标记价格（规则 15），不是最新成交价。
func TestSpikeCrossesLiquidationPriceButNoLiquidation(t *testing.T) {
	for seed := int64(1); seed <= 10; seed++ {
		s := New(Config{Seed: seed})
		run(s, 60)
		// 等到有一个多头的强平价格在针够得着的地方（标记价格下面 4% 以内）
		found := false
		for i := 0; i < 300 && !found; i++ {
			m := market(s)
			for _, tr := range s.traders {
				if p, _ := s.e.Position(tr.id, s.sym.Name); p.Size > 0 && p.LiquidationPrice > m.MarkPrice*96/100 {
					found = true
				}
			}
			if !found {
				run(s, 1)
			}
		}
		if !found {
			t.Fatalf("种子 %d：300 步里都没有高杠杆的多头", seed)
		}
		before := market(s)
		mustInject(t, s, "spike")
		evs := run(s, 1)
		after := market(s)
		sp := s.lastSpike
		if sp == nil || after.LastTradePrice != sp.low {
			t.Fatalf("种子 %d：这一步最后一笔成交应该就是针尖：最新成交价 %d，插针 %+v", seed, after.LastTradePrice, sp)
		}
		if ratio(sp.low, before.MarkPrice) > -3_000_000 {
			t.Errorf("种子 %d：针应该扎下去 3%% 以上，实际 %s", seed, pct2(ratio(sp.low, before.MarkPrice)))
		}
		if d := abs(ratio(after.MarkPrice, before.MarkPrice)); d > 300_000 {
			t.Errorf("种子 %d：标记价格应该几乎不动（0.3%% 以内），实际变了 %s", seed, pct2(d))
		}
		if d := abs(ratio(after.IndexPrice, before.IndexPrice)); d > 500_000 {
			t.Errorf("种子 %d：现货没跌，指数应该几乎不动，实际变了 %s", seed, pct2(d))
		}
		// 砸盘之前记下的每个多头的强平价格：被针尖越过、但标记价格没到的，一个都不能被强平
		crossed := 0
		for _, c := range sp.longs {
			if c.liq < sp.low || c.liq >= after.MarkPrice {
				continue
			}
			crossed++
			if s.liquidated[c.id] {
				t.Errorf("种子 %d：%s 的强平价格 %s 只被最新成交价 %s 越过，标记价格 %s 没到，不应该被强平",
					seed, s.name(c.id), px(c.liq), px(sp.low), px(after.MarkPrice))
			}
			if !slices.ContainsFunc(evs, func(e Event) bool {
				return strings.HasPrefix(e.Text, "插针：") && strings.Contains(strings.Join(e.Lines, "\n"), s.name(c.id))
			}) {
				t.Errorf("种子 %d：插针的事件里应该说越过了 %s 的强平价格", seed, s.name(c.id))
			}
		}
		if crossed == 0 {
			t.Fatalf("种子 %d：针尖 %s 没有越过任何多头的强平价格（%+v），这个例子说明不了问题", seed, px(sp.low), sp.longs)
		}
		// 之后大户把空单买回来，最新成交价回到标记价格附近
		run(s, 8)
		if m := market(s); abs(ratio(m.LastTradePrice, m.MarkPrice)) > 1_000_000 {
			t.Errorf("种子 %d：插针过去以后最新成交价应该回到标记价格附近：%s vs %s", seed, px(m.LastTradePrice), px(m.MarkPrice))
		}
	}
}

// 交易所报错价：coinbase 报高 25% 的那几分钟，它每一分钟都被指数过滤掉（偏离中位数超过 5%），
// 指数和没有报错价的同一个模拟（同一个种子）几乎一样；要是不过滤，指数会被拉高 7.5%。
func TestDistortFilteredOutOfIndex(t *testing.T) {
	a, b := New(Config{Seed: 5}), New(Config{Seed: 5})
	run(a, 100)
	run(b, 100)
	mustInject(t, a, "distort")
	filtered := 0
	for i := 1; i <= 6; i++ {
		a.Step()
		b.Step()
		var src price.SourceResult
		for _, x := range a.idx.Sources {
			if x.Source == "coinbase" {
				src = x
			}
		}
		if i == 6 { // 5 分钟过去了：恢复正常，两边的指数又完全一样
			if src.Verdict != price.Kept || a.idx.Price != b.idx.Price {
				t.Errorf("报错价结束以后 coinbase 应该重新参与指数：%v，指数 %d vs %d", src.Verdict, a.idx.Price, b.idx.Price)
			}
			continue
		}
		if src.Verdict != price.Outlier || src.Deviation < 20_000_000 {
			t.Fatalf("第 %d 分钟：coinbase 报高 25%%，应该被当成偏离丢掉：%+v", i, src)
		}
		filtered++
		if !a.idx.OK || abs(ratio(a.idx.Price, b.idx.Price)) > 20_000 {
			t.Errorf("第 %d 分钟：指数应该不受报错价影响（和没报错的模拟差 0.02%% 以内）：%d vs %d", i, a.idx.Price, b.idx.Price)
		}
		var sum, w int64
		for _, x := range a.idx.Sources {
			sum += x.Price * x.Weight
			w += x.Weight
		}
		if naive := sum / w; ratio(naive, a.idx.Price) < 5_000_000 {
			t.Errorf("不过滤的话指数应该被拉高 5%% 以上，实际 %s", pct2(ratio(naive, a.idx.Price)))
		}
	}
	if filtered != 5 {
		t.Errorf("报错价持续 5 分钟，应该被过滤 5 次，实际 %d 次", filtered)
	}
	if !slices.ContainsFunc(a.events.list(), func(e Event) bool { return e.Kind == KindIndex && strings.Contains(e.Text, "过滤掉了 coinbase") }) {
		t.Error("事件流里应该讲指数怎么过滤掉报错价")
	}
}

// 重置：回到和刚创建时一模一样的状态（快照逐字节一样），之后再走，也和新建的模拟走得一样。
func TestResetReturnsToInitialState(t *testing.T) {
	s := New(Config{Seed: 9})
	initial, hash := stateJSON(t, s), s.StateHash()
	run(s, 200)
	mustInject(t, s, "crash")
	run(s, 20)
	mustInject(t, s, "spike")
	if s.StateHash() == hash {
		t.Fatal("走了 220 步，状态应该变了")
	}
	mustInject(t, s, "reset")
	if s.Steps() != 0 || s.Now() != DefaultStart || s.StateHash() != hash || stateJSON(t, s) != initial {
		t.Fatal("重置以后应该和刚创建时一模一样")
	}
	fresh := New(Config{Seed: 9})
	run(s, 150)
	run(fresh, 150)
	if s.StateHash() != fresh.StateHash() || stateJSON(t, s) != stateJSON(t, fresh) {
		t.Error("重置以后再走 150 步，应该和新建的模拟一样")
	}
}

// ---------- 对账失败 ----------

// 对账失败（用一个会失败的 check 假装出来）：模拟马上停下，快照里带着原因，事件流里有一条错误；
// 之后 Step 不再推进，除了重置别的场景都注入不了；重置以后恢复正常。
func TestHaltsWhenInvariantsFail(t *testing.T) {
	s := New(Config{Seed: 1})
	run(s, 10)
	calls := 0
	s.check = func() error {
		calls++
		if calls == 30 {
			return errors.New("测试：假装资金不守恒")
		}
		return s.e.CheckInvariants()
	}
	s.Step()
	if s.Halted() == nil {
		t.Fatal("对账失败以后模拟应该停下")
	}
	st := s.State()
	if !strings.Contains(st.Halted, "假装资金不守恒") || st.Recon.Invariants {
		t.Errorf("快照里应该有停下的原因，对账状态是失败：%q %+v", st.Halted, st.Recon)
	}
	if !slices.ContainsFunc(st.Events, func(e Event) bool { return e.Kind == KindError }) {
		t.Error("事件流里应该有一条对账失败")
	}
	steps, now, seq := s.Steps(), s.Now(), s.e.LastSeq()
	s.Step()
	if s.Steps() != steps || s.Now() != now || s.e.LastSeq() != seq {
		t.Error("停下以后 Step 不应该再推进，也不应该再执行命令")
	}
	if err := s.Inject("crash", 0); !errors.Is(err, ErrHalted) {
		t.Errorf("停下以后注入场景应该返回 ErrHalted，实际 %v", err)
	}
	mustInject(t, s, "reset")
	if s.Halted() != nil || s.Steps() != 0 {
		t.Error("重置以后应该恢复正常")
	}
	run(s, 5)
	if s.Halted() != nil {
		t.Errorf("重置以后用的是真的 CheckInvariants，不应该再失败：%v", s.Halted())
	}
}

// 不认识的场景、不合法的幅度都报错，状态不变。
func TestInjectRejectsBadInput(t *testing.T) {
	s := New(Config{Seed: 1})
	hash := stateJSON(t, s)
	if err := s.Inject("liquidate-everyone", 0); !errors.Is(err, ErrUnknownScenario) {
		t.Errorf("不认识的场景应该返回 ErrUnknownScenario，实际 %v", err)
	}
	for _, p := range []int{-5, MaxMovePercent + 1} {
		if err := s.Inject("crash", p); !errors.Is(err, ErrBadPercent) {
			t.Errorf("幅度 %d%% 应该返回 ErrBadPercent，实际 %v", p, err)
		}
	}
	if stateJSON(t, s) != hash {
		t.Error("被拒绝的注入不应该改变状态")
	}
	if err := s.Inject("crash", 25); err != nil {
		t.Fatal(err)
	}
	run(s, 12)
	if d := ratio(market(s).IndexPrice, s.history[0].Index); d > -20_000_000 {
		t.Errorf("暴跌 25%%：指数应该跌 20%% 以上，实际 %s", pct2(d))
	}
}

// ---------- 资金费 ----------

// 资金费每天 00:00、08:00、16:00 UTC 结算：从 06:00 开始走 1,000 分钟，正好经过 08:00 和 16:00 两次；
// 每次的费率都按公式由这一期的平均溢价算出来，付款合计不小于收款合计（差额进保险基金）。
func TestFundingSettlesEveryEightHours(t *testing.T) {
	s := New(Config{Seed: 2})
	evs := run(s, 600) // 走到 16:00 正好 600 步
	// 接线的顺序（docs/价格与资金费率.md 第 5 节）：同一分钟先发 CmdMarkPrice 再发 CmdFunding，
	// 引擎按刚算出来的标记价格收付资金费，不是上一分钟的
	f := s.settled
	now := s.history[len(s.history)-1]
	prev := s.history[len(s.history)-2]
	if f == nil || f.Time != now.Time || f.Mark != now.Mark || now.Mark == prev.Mark {
		t.Fatalf("16:00 的资金费应该按这一分钟的标记价格 %d 收付（上一分钟是 %d），实际 %+v", now.Mark, prev.Mark, f)
	}
	evs = append(evs, run(s, 400)...)
	var settlements []Event
	for _, ev := range evs {
		if ev.Kind == KindFunding {
			settlements = append(settlements, ev)
		}
	}
	if len(settlements) != 2 {
		t.Fatalf("应该结算 2 次，实际 %d 次", len(settlements))
	}
	for i, want := range []string{"08:00", "16:00"} {
		if clock(settlements[i].Time) != want || !strings.Contains(settlements[i].Text, want+" UTC") {
			t.Errorf("第 %d 次结算应该在 %s：%s", i+1, want, settlements[i].Text)
		}
	}
	if f != s.settled || f.Time != DefaultStart+10*60*minute || f.Rate != price.FundingRate(f.AvgPremium, engine.DefaultSymbols()[0].FundingRateCap()) || f.Samples != 480 {
		t.Errorf("16:00 那一期：480 个采样，费率 = FundingRate(平均溢价)：%+v", s.settled)
	}
	if f.Paid < f.Received || f.Paid-f.Received > 20 {
		t.Errorf("付款合计不小于收款合计，差额只来自舍入（每个仓位最多 1e-6）：付 %d 收 %d", f.Paid, f.Received)
	}
	st := s.State()
	if st.Funding.Last == nil || st.Funding.Last.Rate != f.Rate || st.Funding.Next != DefaultStart+18*60*minute {
		t.Errorf("快照里的资金费信息不对：%+v", st.Funding)
	}
}

// ---------- 环形缓冲 ----------

func TestRingKeepsNewestInOrder(t *testing.T) {
	r := newRing(3)
	if len(r.list()) != 0 {
		t.Fatal("空的缓冲应该没有事件")
	}
	for i := range 5 {
		r.add(Event{Text: string(rune('a' + i))})
	}
	got := r.list()
	if len(got) != 3 || got[0].Text != "c" || got[2].Text != "e" || got[0].Seq != 3 || got[2].Seq != 5 {
		t.Fatalf("应该只留最近 3 条，从旧到新：%+v", got)
	}
	r.add(Event{Text: "f"})
	if got[0].Text != "c" {
		t.Error("list 返回的是复制出来的切片，之后再加事件不应该改到它")
	}
}
