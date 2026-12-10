package engine

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"testing"

	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// TestRandomCommandsKeepInvariants 随机生成几万条命令：两个做市商在标记价格附近挂单、十几个交易账户
// 用各种订单类型（限价 GTC/IOC/FOK/Post-only、市价、只减仓）开平仓，全仓逐仓都有、两个交易对都做；
// 撤单、改杠杆、改模式、调整逐仓保证金、充值提现；标记价格随机游走，偶尔暴跌暴涨（有时先让做市商撤掉报价，
// 制造跳空和薄盘口）；资金费结算。
//
// 每条命令之后：
//   - 第 10 节的全部不变量（harness.apply 里调用 CheckInvariants）；
//   - 事件流能还原出每个钱包、每个仓位和保险基金（EvWallet、EvPosition、EvInsurance 一条都没漏）；
//   - 每隔一段做一次快照：JSON 往返、恢复，哈希必须一样。
//
// 最后统计强平各条路径走到的次数，部分强平、全部强平、保险基金赔付、ADL、穿仓都必须走到过。
func TestRandomCommandsKeepInvariants(t *testing.T) {
	steps := 25_000
	if testing.Short() {
		steps = 5_000
	}
	total := make(map[string]int)
	for seed := int64(1); seed <= 4; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			s := newSim(t, seed)
			m := newMirror()
			for i := 0; i < steps; i++ {
				res := s.step()
				m.apply(res)
				if err := m.check(s.h.e); err != nil {
					t.Fatalf("第 %d 条命令之后事件流和状态对不上：%v", i, err)
				}
				if i%1_000 == 999 {
					checkSnapshotRoundTrip(t, s.h.e)
				}
			}
			t.Logf("%v", s.stats)
			for k, v := range s.stats {
				total[k] += v
			}
		})
	}
	t.Logf("合计：%v", total)
	for _, k := range []string{"部分强平", "全部强平", "保险基金赔付", "ADL", "穿仓（保险基金补）", "逐仓强平", "全仓强平", "部分强平后救回来"} {
		if total[k] == 0 {
			t.Errorf("随机命令没有走到：%s", k)
		}
	}
}

// checkSnapshotRoundTrip 把快照序列化成 JSON 再恢复，状态哈希必须完全一样。
func checkSnapshotRoundTrip(t *testing.T, e *Engine) {
	t.Helper()
	data, err := json.Marshal(e.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var s Snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	r, err := Restore(DefaultSymbols(), &s)
	if err != nil {
		t.Fatalf("恢复快照失败：%v", err)
	}
	if r.StateHash() != e.StateHash() {
		t.Fatal("快照恢复以后状态哈希变了")
	}
}

// ---------- 随机命令生成器 ----------

// sim 根据引擎当前的状态生成命令（比如撤哪个单、平多少仓），同一个种子生成的命令序列完全一样。
type sim struct {
	t      *testing.T
	h      *harness
	rng    *rand.Rand
	makers []uint64
	users  []uint64
	base   map[string]int64 // 每个交易对的基准价格，标记价格围着它游走
	queue  []Command        // 一个动作可能是好几条命令（比如先撤报价再暴跌），排队一条一条执行
	stats  map[string]int
	cmds   []Command // 执行过的命令，确定性测试重放用
}

func newSim(t *testing.T, seed int64) *sim {
	s := &sim{
		t: t, h: newHarness(t), rng: rand.New(rand.NewSource(seed)),
		makers: []uint64{1, 2},
		base:   map[string]int64{BTC: btcPx(50_000), ETH: ethPx(3_000)},
		stats:  make(map[string]int),
	}
	for id := uint64(3); id <= 14; id++ {
		s.users = append(s.users, id)
	}
	for _, mk := range s.makers {
		s.queue = append(s.queue, Command{Type: CmdDeposit, UserID: mk, Amount: 5_000_000 * USDT})
	}
	for _, u := range s.users {
		s.queue = append(s.queue, Command{Type: CmdDeposit, UserID: u, Amount: (500 + s.rng.Int63n(20_000)) * USDT})
		if s.rng.Intn(3) == 0 {
			s.queue = append(s.queue, Command{Type: CmdSetMarginMode, UserID: u, Symbol: s.symbol(), MarginMode: Isolated})
		}
		for _, sym := range []string{BTC, ETH} {
			s.queue = append(s.queue, Command{Type: CmdSetLeverage, UserID: u, Symbol: sym, Leverage: s.leverage()})
		}
	}
	for _, sym := range []string{BTC, ETH} {
		s.queue = append(s.queue, Command{Type: CmdMarkPrice, Symbol: sym, MarkPrice: s.base[sym], IndexPrice: s.base[sym]})
	}
	return s
}

// step 生成并执行一条命令，统计强平各条路径。
func (s *sim) step() Result {
	cmd := s.next()
	res := s.h.apply(cmd)
	cmd.Seq, cmd.Time = s.h.e.LastSeq(), s.h.e.LastTime() // 记下真正执行的命令，重放用
	s.cmds = append(s.cmds, cmd)
	for _, ev := range res.Events {
		switch ev.Type {
		case EvLiquidation:
			if ev.Mode == Isolated {
				s.stats["逐仓强平"]++
			} else {
				s.stats["全仓强平"]++
			}
		case EvPartialLiq:
			if ev.FilledQty > 0 {
				s.stats["部分强平"]++
			}
		case EvFullLiq:
			s.stats["全部强平"]++
		case EvInsurancePayout:
			if ev.Amount > 0 {
				s.stats["保险基金赔付"]++
			}
		case EvADL:
			s.stats["ADL"]++
		case EvBankruptcy:
			if ev.Amount > 0 {
				s.stats["穿仓（保险基金补）"]++
			}
			if ev.Deficit > 0 {
				s.stats["穿仓（保险基金不够）"]++
			}
		case EvLiquidationDone:
			if ev.Reason == LiquidationRescued {
				s.stats["部分强平后救回来"]++
			}
		case EvRejected:
			s.stats["被拒绝的命令"]++
		}
	}
	return res
}

func (s *sim) next() Command {
	for len(s.queue) == 0 {
		s.plan()
	}
	c := s.queue[0]
	s.queue = s.queue[1:]
	if c.Type == crashPlaceholder {
		// 暴跌暴涨的幅度放在 FundingRate 里（1e-8），按执行这一刻的标记价格算
		m, b := s.mark(c.Symbol), s.base[c.Symbol]
		next := m + fixed.MulDiv(m, c.FundingRate, RateScale, fixed.Floor)
		next = min(max(next, b/3), b*3)
		c = Command{Type: CmdMarkPrice, Symbol: c.Symbol, MarkPrice: next, IndexPrice: next}
	}
	return c
}

// plan 随机选一个动作，把它的命令放进队列。
func (s *sim) plan() {
	switch r := s.rng.Intn(1000); {
	case r < 230:
		s.makerQuote()
	case r < 480:
		s.userOrder()
	case r < 570:
		s.cancelRandom()
	case r < 610:
		s.settings()
	case r < 650:
		s.money()
	case r < 840:
		s.walk(0)
	case r < 865:
		s.crash()
	case r < 890:
		s.funding()
	case r < 900:
		s.queue = append(s.queue, Command{Type: CmdFundInsurance, Amount: (10 + s.rng.Int63n(500)) * USDT})
	case r < 925:
		s.pullQuotes(s.makers[s.rng.Intn(2)], "")
	case r < 955:
		s.panicClose()
	case r < 975:
		s.squeeze()
	default:
		s.garbage()
	}
}

// squeeze 制造穿仓：做市商撤掉一个交易对的报价，只在离标记价格 3%–5% 的地方留一个单，
// 然后让这个交易对里最脆弱的账户（权益占名义价值最少的）用只减仓市价单一次平掉。
// 保护价允许成交在离标记价格 5% 以内，权益不到 3% 的账户平完就欠钱了，下一次标记价格更新时按穿仓处理。
func (s *sim) squeeze() {
	sym := s.symbol()
	var victim uint64
	var size int64
	best := int64(-1)
	for _, u := range s.users {
		a := s.h.e.accounts[u]
		p := a.view(sym)
		if p.size == 0 {
			continue
		}
		m := s.h.e.markets[sym]
		equity := s.h.e.isolatedEquity(&p)
		if p.mode == Cross {
			equity = s.h.e.crossEquity(a)
		}
		// 权益 ÷ 名义价值，越小越脆弱；比较 equity × 1e8 ÷ notional
		ratio := fixed.MulDiv(max(equity, 0), RateScale, m.notional(m.mark, p.size), fixed.Floor)
		if best < 0 || ratio < best {
			best, victim, size = ratio, u, p.size
		}
	}
	if victim == 0 {
		return
	}
	for _, mk := range s.makers {
		s.pullQuotes(mk, sym)
	}
	side, price := matching.Buy, s.priceNear(sym, -0.05, -0.03) // 多仓平仓要卖，留一个低价买单
	if size < 0 {
		side, price = matching.Sell, s.priceNear(sym, 0.03, 0.05)
	}
	s.queue = append(s.queue,
		Command{Type: CmdPlaceOrder, UserID: s.makers[0], Symbol: sym, Side: side, OrderType: matching.Limit,
			Price: price, Qty: abs(size) + s.rng.Int63n(200)},
		Command{Type: CmdPlaceOrder, UserID: victim, Symbol: sym, Side: closeSide(size), OrderType: matching.Market,
			Qty: abs(size), ReduceOnly: true})
	s.walk(0)
}

func (s *sim) symbol() string {
	if s.rng.Intn(2) == 0 {
		return BTC
	}
	return ETH
}

func (s *sim) side() matching.Side {
	if s.rng.Intn(2) == 0 {
		return matching.Buy
	}
	return matching.Sell
}

func (s *sim) leverage() int64 {
	levs := []int64{2, 5, 10, 20, 20, 25, 50, 50, 75, 100, 100, 125}
	return levs[s.rng.Intn(len(levs))]
}

func (s *sim) mark(sym string) int64 { return s.h.e.markets[sym].mark }

// priceNear 返回离标记价格 ±frac（1e-8）以内的随机价格，夹在价格带里面。
func (s *sim) priceNear(sym string, lo, hi float64) int64 {
	m := s.mark(sym)
	f := lo + s.rng.Float64()*(hi-lo)
	p := m + int64(float64(m)*f)
	bandLo, bandHi := s.h.e.markets[sym].priceBand()
	return min(max(p, bandLo, 1), bandHi)
}

// qty 是一笔订单的数量：大多是小单，三成是大单（BTC 0.8–3 个、ETH 20–80 个），能把仓位推到第 2 档以上。
func (s *sim) qty(sym string) int64 {
	if s.rng.Intn(10) < 3 {
		if sym == BTC {
			return 800 + s.rng.Int63n(2_200)
		}
		return 2_000 + s.rng.Int63n(6_000)
	}
	return 1 + s.rng.Int63n(300)
}

// makerQuote：做市商在标记价格附近挂单，买单在下面、卖单在上面，偶尔是 Post-only。
func (s *sim) makerQuote() {
	mk, sym, side := s.makers[s.rng.Intn(2)], s.symbol(), s.side()
	price := s.priceNear(sym, -0.025, -0.0005)
	if side == matching.Sell {
		price = s.priceNear(sym, 0.0005, 0.025)
	}
	tif := matching.GTC
	if s.rng.Intn(5) == 0 {
		tif = matching.PostOnly
	}
	q := 50 + s.rng.Int63n(1_500)
	if sym == ETH {
		q = 50 + s.rng.Int63n(4_000)
	}
	s.queue = append(s.queue, Command{Type: CmdPlaceOrder, UserID: mk, Symbol: sym, Side: side,
		OrderType: matching.Limit, TIF: tif, Price: price, Qty: q})
}

// userOrder：交易账户随机下单，15% 是只减仓单。
func (s *sim) userOrder() {
	u, sym, side := s.users[s.rng.Intn(len(s.users))], s.symbol(), s.side()
	cmd := Command{Type: CmdPlaceOrder, UserID: u, Symbol: sym, Side: side, Qty: s.qty(sym)}
	if s.rng.Intn(100) < 15 {
		if size := s.h.e.accounts[u].view(sym).size; size != 0 {
			cmd.Side, cmd.ReduceOnly = closeSide(size), true
			cmd.Qty = 1 + s.rng.Int63n(abs(size))
		}
	}
	if s.rng.Intn(10) < 3 {
		cmd.OrderType = matching.Market
	} else {
		cmd.OrderType = matching.Limit
		tifs := []matching.TimeInForce{matching.GTC, matching.GTC, matching.IOC, matching.IOC, matching.FOK, matching.PostOnly}
		cmd.TIF = tifs[s.rng.Intn(len(tifs))]
		cmd.Price = s.priceNear(sym, -0.03, 0.03)
	}
	s.queue = append(s.queue, cmd)
}

// panicClose：一个有仓位的交易账户用只减仓市价单一次平掉。盘口薄的时候成交价可能离标记价格 5%，
// 高杠杆的账户会因此穿仓。
func (s *sim) panicClose() {
	u, sym := s.users[s.rng.Intn(len(s.users))], s.symbol()
	if size := s.h.e.accounts[u].view(sym).size; size != 0 {
		s.queue = append(s.queue, Command{Type: CmdPlaceOrder, UserID: u, Symbol: sym, Side: closeSide(size),
			OrderType: matching.Market, Qty: abs(size), ReduceOnly: true})
	}
}

func (s *sim) cancelRandom() {
	ids := slices.Sorted(maps.Keys(s.h.e.orders)) // map 的遍历顺序是随机的，排序后种子才能复现
	if len(ids) == 0 {
		return
	}
	o := s.h.e.orders[ids[s.rng.Intn(len(ids))]]
	user := o.UserID
	if s.rng.Intn(20) == 0 {
		user = s.users[s.rng.Intn(len(s.users))] // 偶尔撤别人的单：应该被拒绝
	}
	s.queue = append(s.queue, Command{Type: CmdCancelOrder, UserID: user, OrderID: o.ID})
}

// pullQuotes 撤掉一个做市商在某个交易对（空表示全部）的所有报价。
func (s *sim) pullQuotes(mk uint64, sym string) {
	for _, o := range s.h.e.ordersOf(s.h.e.accounts[mk], sym) {
		s.queue = append(s.queue, Command{Type: CmdCancelOrder, UserID: mk, OrderID: o.ID})
	}
}

func (s *sim) settings() {
	u, sym := s.users[s.rng.Intn(len(s.users))], s.symbol()
	switch s.rng.Intn(3) {
	case 0:
		s.queue = append(s.queue, Command{Type: CmdSetLeverage, UserID: u, Symbol: sym, Leverage: s.leverage()})
	case 1:
		mode := Cross
		if s.rng.Intn(2) == 0 {
			mode = Isolated
		}
		s.queue = append(s.queue, Command{Type: CmdSetMarginMode, UserID: u, Symbol: sym, MarginMode: mode})
	default:
		p := s.h.e.accounts[u].view(sym)
		amount := (1 + s.rng.Int63n(200)) * USDT
		if s.rng.Intn(2) == 0 {
			amount = -max(p.isoMargin/(1+s.rng.Int63n(5)), 1)
		}
		s.queue = append(s.queue, Command{Type: CmdAdjustMargin, UserID: u, Symbol: sym, Amount: amount})
	}
}

func (s *sim) money() {
	u := s.users[s.rng.Intn(len(s.users))]
	if s.rng.Intn(2) == 0 {
		s.queue = append(s.queue, Command{Type: CmdDeposit, UserID: u, Amount: (100 + s.rng.Int63n(5_000)) * USDT})
		return
	}
	w := s.h.e.withdrawable(s.h.e.accounts[u])
	s.queue = append(s.queue, Command{Type: CmdWithdraw, UserID: u, Amount: 1 + s.rng.Int63n(max(w, 1_000_000))})
}

// walk 让标记价格随机走一步（±0.7%，再往基准价格拉回一点）。jump 不为 0 时是暴跌暴涨，单位 1e-8。
func (s *sim) walk(jump int64) {
	sym := s.symbol()
	m, b := s.mark(sym), s.base[sym]
	step := s.rng.Int63n(1_400_001) - 700_000 // ±0.7%
	step += fixed.MulDiv(b-m, 2_000_000, b, fixed.Floor)
	if jump != 0 {
		step = jump
	}
	next := m + fixed.MulDiv(m, step, RateScale, fixed.Floor)
	next = min(max(next, b/3), b*3)
	index := next + s.rng.Int63n(next/500+1) - next/1000
	s.queue = append(s.queue, Command{Type: CmdMarkPrice, Symbol: sym, MarkPrice: next, IndexPrice: max(index, 1)})
}

// crash 是一次暴跌或暴涨（6%–18%）。一半的时候先让做市商撤掉这个交易对的报价，只在价格带边上留几个零星的单，
// 这样强平单在破产价格接不住，保险基金和 ADL 才有机会出场。
func (s *sim) crash() {
	sym := s.symbol()
	jump := 6_000_000 + s.rng.Int63n(12_000_001)
	down := s.rng.Intn(2) == 0
	if down {
		jump = -jump
	}
	if s.rng.Intn(2) == 0 {
		for _, mk := range s.makers {
			s.pullQuotes(mk, sym)
		}
		for range 1 + s.rng.Intn(4) {
			// 零星的单挂在价格带边上：暴跌前挂买单、暴涨前挂卖单
			side, price := matching.Buy, s.priceNear(sym, -0.05, -0.03)
			if !down {
				side, price = matching.Sell, s.priceNear(sym, 0.03, 0.05)
			}
			s.queue = append(s.queue, Command{Type: CmdPlaceOrder, UserID: s.makers[s.rng.Intn(2)], Symbol: sym,
				Side: side, OrderType: matching.Limit, Price: price, Qty: 20 + s.rng.Int63n(400)})
		}
	}
	// 暴跌暴涨要等前面的撤单、挂单执行完以后才知道当时的标记价格，所以先放一个占位，执行到它时再算
	s.queue = append(s.queue, Command{Type: crashPlaceholder, Symbol: sym, FundingRate: jump})
}

// crashPlaceholder 是 crash 放进队列的占位命令：轮到它时按当时的标记价格算出暴跌暴涨以后的价格。
const crashPlaceholder CommandType = "test_crash"

func (s *sim) funding() {
	sym := s.symbol()
	rate := s.rng.Int63n(100_001) - 50_000 // ±0.05%
	if s.rng.Intn(10) < 3 {
		limit := s.h.e.markets[sym].cfg.FundingRateCap()
		rate = s.rng.Int63n(2*limit+1) - limit
	}
	s.queue = append(s.queue, Command{Type: CmdFunding, Symbol: sym, FundingRate: rate})
}

// garbage 是各种不合法的命令，应该全部被拒绝、状态不变。
func (s *sim) garbage() {
	u := s.users[s.rng.Intn(len(s.users))]
	cmds := []Command{
		{Type: CmdPlaceOrder, UserID: u, Symbol: "DOGE-USDT-PERP", Side: matching.Buy, OrderType: matching.Limit, Price: 1, Qty: 1},
		{Type: CmdPlaceOrder, UserID: u, Symbol: BTC, Side: matching.Buy, OrderType: matching.Limit, Price: btcPx(50_000), Qty: 0},
		{Type: CmdPlaceOrder, UserID: u, Symbol: BTC, Side: matching.Sell, OrderType: matching.StopLimit, Price: 1, Qty: 1},
		{Type: CmdPlaceOrder, UserID: 0, Symbol: ETH, Side: matching.Sell, OrderType: matching.Market, Qty: 1},
		{Type: CmdCancelOrder, UserID: u, OrderID: 1 << 40},
		{Type: CmdWithdraw, UserID: u, Amount: MaxAmount},
		{Type: CmdMarkPrice, Symbol: BTC, MarkPrice: 0, IndexPrice: 1},
		{Type: CmdFunding, Symbol: ETH, FundingRate: 375_001}, // ETH 的上限是 0.375%
		{Type: CmdSetLeverage, UserID: u, Symbol: ETH, Leverage: 101},
		{Type: CmdAdjustMargin, UserID: u, Symbol: BTC, Amount: 0},
		{Type: "unknown"},
	}
	s.queue = append(s.queue, cmds[s.rng.Intn(len(cmds))])
}

// ---------- 事件流镜像 ----------

// mirror 只靠事件（EvWallet、EvPosition、EvInsurance）维护每个钱包、仓位和保险基金。
// 和引擎的状态一比，就知道有没有哪个变化漏发了事件。
type mirror struct {
	wallets   map[uint64]int64
	positions map[posKey]posState
	insurance int64
}

func newMirror() *mirror {
	return &mirror{wallets: make(map[uint64]int64), positions: make(map[posKey]posState)}
}

func (m *mirror) apply(res Result) {
	for _, ev := range res.Events {
		switch ev.Type {
		case EvWallet:
			m.wallets[ev.UserID] = ev.Wallet
		case EvPosition:
			m.positions[posKey{ev.UserID, ev.Symbol}] = posState{ev.Size, ev.Cost, ev.IsolatedMargin}
		case EvInsurance:
			m.insurance = ev.Insurance
		}
	}
}

func (m *mirror) check(e *Engine) error {
	if m.insurance != e.insurance {
		return fmt.Errorf("保险基金：事件 %d，引擎 %d", m.insurance, e.insurance)
	}
	for _, id := range e.accountIDs() {
		a := e.accounts[id]
		if m.wallets[id] != a.wallet {
			return fmt.Errorf("账户 %d 的钱包：事件 %d，引擎 %d", id, m.wallets[id], a.wallet)
		}
		for _, sym := range e.names {
			p := a.view(sym)
			if got := m.positions[posKey{id, sym}]; got != (posState{p.size, p.cost, p.isoMargin}) {
				return fmt.Errorf("账户 %d 在 %s 的仓位：事件 %+v，引擎 %+v", id, sym, got, p)
			}
		}
	}
	return nil
}
