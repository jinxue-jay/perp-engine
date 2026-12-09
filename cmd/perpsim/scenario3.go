package main

import (
	"fmt"
	"io"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/internal/matching"
	"github.com/jinxue-jay/perp-engine/price"
)

// scenario3：逐仓和全仓。
//
// alice 和 bob 各充 1,000 USDT，都用 20 倍买 0.2 BTC，一模一样的仓位；alice 全仓、bob 逐仓。
// 价格先跌 7%：bob 的逐仓仓位被强平，只亏掉了转进仓位的 500 保证金，钱包里剩下的不受影响；
// alice 的全仓仓位由整个钱包担保，扛住了。价格再跌 6%：alice 也被强平，这次亏掉的是整个钱包。
func scenario3(w io.Writer, seed int64) *Stats {
	start := at(9, 59, 30)
	s := newSim(w, price.FeedConfig{
		Seed: seed, Start: start, Step: 1000, StartPrice: 500_000, Volatility: 1_000,
		Sources: []price.FeedSource{
			{Name: "binance", Weight: 40, Noise: 500},
			{Name: "okx", Weight: 30, Noise: 500},
			{Name: "coinbase", Weight: 30, Noise: 800},
		},
		Script: []price.Event{
			{Kind: price.Move, At: at(10, 1, 0), Duration: minute, Change: -7_000_000},
			{Kind: price.Move, At: at(10, 4, 0), Duration: minute, Change: -6_000_000},
		},
	})
	s.title("场景 3：逐仓和全仓")
	fmt.Fprintln(w, "alice 和 bob 各充 1,000 USDT，都用 20 倍买 0.2 BTC。alice 全仓，bob 逐仓。价格先跌 7%，再跌 6%。")
	fmt.Fprintln(w)

	const (
		mm1, mm2   uint64 = 1, 2
		alice, bob uint64 = 3, 4
	)
	s.account(mm1, "mm1", 2_000_000*engine.USDT, 20, engine.Cross)
	s.account(mm2, "mm2", 2_000_000*engine.USDT, 20, engine.Cross)
	s.makers = []*maker{
		{id: mm1, levels: 5, size: 300, spread: 10_000, gap: 20_000},
		{id: mm2, levels: 5, size: 250, spread: 20_000, gap: 30_000},
	}
	s.account(alice, "alice", 1_000*engine.USDT, 20, engine.Cross)
	s.account(bob, "bob", 1_000*engine.USDT, 20, engine.Isolated)

	s.run(at(10, 6, 0), func(now int64) {
		if (now-start)%10_000 == 0 {
			s.requote()
		}
		switch now {
		case at(10, 0, 21):
			s.trade(alice, matching.Buy, 200, false, "开多", "全仓 20 倍")
		case at(10, 0, 31):
			s.trade(bob, matching.Buy, 200, false, "开多", "逐仓 20 倍")
		}
	}, func(now int64) {
		switch now {
		case at(10, 0, 40):
			s.say("同样的仓位，名义价值约 10,000，初始保证金约 500：")
			s.compare(alice, bob)
			s.note("bob 开仓时 500 保证金从钱包转进了这个仓位，最多亏掉这 500；alice 的整个钱包都在为仓位担保，")
			s.note("所以她的强平价格低得多")
		case at(10, 1, 0):
			s.say("价格开始下跌：一分钟里跌 7%%")
		case at(10, 2, 30):
			s.say("跌了 7%% 以后（标记价格 %s）：", s.px(s.mark.Price))
			s.compare(alice, bob)
			s.note("bob 被强平，亏掉的是仓位里的保证金，钱包里剩下的钱一分没动；alice 还没事，浮亏由整个钱包扛着")
		case at(10, 4, 0):
			s.say("价格再跌 6%%")
		}
	})

	fmt.Fprintln(w)
	s.say("最后：")
	s.compare(alice, bob)
	a, b := s.e.Account(alice), s.e.Account(bob)
	s.note("alice（全仓）亏掉 %s，bob（逐仓）亏掉 %s：全仓扛得更久，但一旦被强平，动用的是整个钱包；",
		usdt(1_000*engine.USDT-a.Wallet), usdt(1_000*engine.USDT-b.Wallet))
	s.note("逐仓最多亏掉转进仓位的保证金，代价是更早被强平")
	fmt.Fprintln(w)
	return s.finish()
}

// compare 把两个账户的钱包、仓位并排打印出来。
func (s *Sim) compare(ids ...uint64) {
	for _, id := range ids {
		a := s.e.Account(id)
		p, _ := s.e.Position(id, s.cfg.Name)
		line := fmt.Sprintf("%-5s（%s）钱包 %s", s.name(id), modeName(p.Mode), usdt(a.Wallet))
		if p.Size == 0 {
			line += "，仓位已经没了"
		} else {
			line += fmt.Sprintf("，仓位 %s BTC，未实现盈亏 %s", s.qty(p.Size), signed(p.UnrealizedPnL))
			if p.Mode == engine.Isolated {
				line += fmt.Sprintf("，逐仓保证金 %s，逐仓权益 %s", usdt(p.IsolatedMargin), usdt(p.IsolatedMargin+p.UnrealizedPnL))
			} else {
				line += fmt.Sprintf("，全仓权益 %s", usdt(a.Equity))
			}
			line += fmt.Sprintf("，维持保证金 %s，强平价格 %s", usdt(p.MaintMargin), s.px(p.LiquidationPrice))
		}
		s.note("%s", line)
	}
}
