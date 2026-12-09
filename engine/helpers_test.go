package engine

import (
	"encoding/json"
	"testing"

	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// 单位提醒（DefaultSymbols）：
//
//	BTC：价格 tick 0.1，数量步长 0.001，Scale 100。价格 500_000 = 50,000.0 USDT，数量 100 = 0.1 BTC，
//	     名义价值 = 500_000 × 100 × 100 = 5_000_000_000，也就是 5,000 USDT（金额单位 1e-6 USDT，写成 5_000 * USDT）
//	ETH：价格 tick 0.01，数量步长 0.01，Scale 100。价格 300_000 = 3,000.00 USDT，数量 100 = 1 ETH
//
// 测试里的价格写成 btcPx(50_000) 或者直接写 tick（带注释），数量直接写步长（带注释）。

const (
	alice uint64 = 1
	bob   uint64 = 2
	carol uint64 = 3
	dave  uint64 = 4
	erin  uint64 = 5
	frank uint64 = 6
	mm    uint64 = 99 // 做市商：钱很多，负责挂单、当对手方
)

const (
	BTC  = BTCUSDT
	ETH  = ETHUSDT
	buy  = matching.Buy
	sell = matching.Sell
)

// btcPx 把整数 USDT 价格换成 BTC 的 tick：btcPx(50_000) = 500_000。
func btcPx(usdt int64) int64 { return usdt * 10 }

// ethPx 把整数 USDT 价格换成 ETH 的 tick：ethPx(3_000) = 300_000。
func ethPx(usdt int64) int64 { return usdt * 100 }

type harness struct {
	t *testing.T
	e *Engine
}

func newHarness(t *testing.T) *harness {
	return &harness{t: t, e: New(DefaultSymbols())}
}

// newMarket 是大多数测试的起点：做市商 mm 有 1000 万 USDT，BTC 标记价格 50,000.0，ETH 3,000.00。
func newMarket(t *testing.T) *harness {
	h := newHarness(t)
	h.deposit(mm, 10_000_000*USDT)
	h.mark(BTC, btcPx(50_000))
	h.mark(ETH, ethPx(3_000))
	return h
}

// apply 处理一条命令，并且每条命令之后都做一次全量对账（第 10 节的不变量）。
func (h *harness) apply(cmd Command) Result {
	h.t.Helper()
	cmd.Seq = h.e.LastSeq() + 1
	if cmd.Time == 0 {
		cmd.Time = 1_700_000_000_000 + int64(cmd.Seq)*1_000
	}
	res := h.e.Apply(cmd)
	if err := h.e.CheckInvariants(); err != nil {
		h.t.Fatalf("命令 %+v 之后对账失败：%v", cmd, err)
	}
	return res
}

// ok 要求命令没有被拒绝。
func (h *harness) ok(res Result) Result {
	h.t.Helper()
	if res.Rejected != "" {
		h.t.Fatalf("命令被拒绝：%s", res.Rejected)
	}
	return res
}

func (h *harness) deposit(user uint64, amount int64) {
	h.t.Helper()
	h.ok(h.apply(Command{Type: CmdDeposit, UserID: user, Amount: amount}))
}

func (h *harness) withdraw(user uint64, amount int64) Result {
	h.t.Helper()
	return h.apply(Command{Type: CmdWithdraw, UserID: user, Amount: amount})
}

func (h *harness) fund(amount int64) {
	h.t.Helper()
	h.ok(h.apply(Command{Type: CmdFundInsurance, Amount: amount}))
}

// mark 送一个新的标记价格（指数价格取一样的），引擎随即做强平检查。
func (h *harness) mark(symbol string, price int64) Result {
	h.t.Helper()
	return h.ok(h.apply(Command{Type: CmdMarkPrice, Symbol: symbol, MarkPrice: price, IndexPrice: price}))
}

func (h *harness) funding(symbol string, rate int64) Result {
	h.t.Helper()
	return h.apply(Command{Type: CmdFunding, Symbol: symbol, FundingRate: rate})
}

func (h *harness) setLeverage(user uint64, symbol string, lev int64) Result {
	h.t.Helper()
	return h.apply(Command{Type: CmdSetLeverage, UserID: user, Symbol: symbol, Leverage: lev})
}

func (h *harness) setMode(user uint64, symbol string, mode MarginMode) Result {
	h.t.Helper()
	return h.apply(Command{Type: CmdSetMarginMode, UserID: user, Symbol: symbol, MarginMode: mode})
}

func (h *harness) adjust(user uint64, symbol string, amount int64) Result {
	h.t.Helper()
	return h.apply(Command{Type: CmdAdjustMargin, UserID: user, Symbol: symbol, Amount: amount})
}

// limit 下一个限价单，tif 不写就是 GTC。
func (h *harness) limit(user uint64, symbol string, side matching.Side, price, qty int64, tif ...matching.TimeInForce) Result {
	h.t.Helper()
	cmd := Command{Type: CmdPlaceOrder, UserID: user, Symbol: symbol, Side: side, OrderType: matching.Limit, Price: price, Qty: qty}
	if len(tif) > 0 {
		cmd.TIF = tif[0]
	}
	return h.apply(cmd)
}

func (h *harness) market(user uint64, symbol string, side matching.Side, qty int64) Result {
	h.t.Helper()
	return h.apply(Command{Type: CmdPlaceOrder, UserID: user, Symbol: symbol, Side: side, OrderType: matching.Market, Qty: qty})
}

// reduceOnly 下一个只减仓的 GTC 限价单。
func (h *harness) reduceOnly(user uint64, symbol string, side matching.Side, price, qty int64) Result {
	h.t.Helper()
	return h.apply(Command{Type: CmdPlaceOrder, UserID: user, Symbol: symbol, Side: side, OrderType: matching.Limit,
		Price: price, Qty: qty, ReduceOnly: true})
}

func (h *harness) cancel(user, orderID uint64) Result {
	h.t.Helper()
	return h.apply(Command{Type: CmdCancelOrder, UserID: user, OrderID: orderID})
}

// open 让 user 吃掉做市商按 price 挂的单，开一个 qty 的仓位：user 是 taker（手续费 0.05%），做市商是 maker（0.02%）。
func (h *harness) open(user uint64, symbol string, side matching.Side, price, qty int64) {
	h.t.Helper()
	other := matching.Sell
	if side == matching.Sell {
		other = matching.Buy
	}
	h.ok(h.limit(mm, symbol, other, price, qty))
	if res := h.ok(h.limit(user, symbol, side, price, qty)); res.Status != StatusFilled {
		h.t.Fatalf("开仓没有全部成交：%+v", res)
	}
}

func (h *harness) wallet(user uint64) int64 { return h.e.Account(user).Wallet }

func (h *harness) pos(user uint64, symbol string) PositionView {
	h.t.Helper()
	v, ok := h.e.Position(user, symbol)
	if !ok {
		h.t.Fatalf("交易对 %s 不存在", symbol)
	}
	return v
}

// stateWithoutSeq 是去掉命令序号和时间以后的状态，用来断言"被拒绝的命令不改变状态"。
func (h *harness) stateWithoutSeq() string {
	s := h.e.Snapshot()
	s.Seq, s.Time, s.RiskChecked = 0, 0, false
	b, err := json.Marshal(s)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

// clone 通过快照复制一份引擎，用来试探"如果标记价格变成 x 会怎样"，不影响原来的引擎。
func (h *harness) clone() *harness {
	h.t.Helper()
	e, err := Restore(DefaultSymbols(), h.e.Snapshot())
	if err != nil {
		h.t.Fatal(err)
	}
	return &harness{t: h.t, e: e}
}

func wantRejected(t *testing.T, res Result, reason string) {
	t.Helper()
	if res.Rejected != reason {
		t.Errorf("Rejected = %q，应该是 %q", res.Rejected, reason)
	}
	if res.Rejected != "" && (len(res.Events) != 1 || res.Events[0].Type != EvRejected) {
		t.Errorf("被拒绝的命令应该只产生一个 rejected 事件，实际：%+v", res.Events)
	}
}

func want[T comparable](t *testing.T, name string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %v，应该是 %v", name, got, want)
	}
}

// eventsOf 返回结果里某种类型的事件。
func eventsOf(res Result, typ EventType) []Event {
	var out []Event
	for _, ev := range res.Events {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

// typesOf 返回结果里的事件类型序列，跳过命令最后统一发的仓位、钱包、保险基金变化。
func typesOf(res Result) []EventType {
	var out []EventType
	for _, ev := range res.Events {
		switch ev.Type {
		case EvPosition, EvWallet, EvInsurance:
		default:
			out = append(out, ev.Type)
		}
	}
	return out
}
