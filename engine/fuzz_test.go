package engine

import (
	"maps"
	"slices"
	"testing"

	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// FuzzCommands 把任意字节解码成一串命令：每条命令先读一个字节决定类型，再读几个字节决定参数，
// 价格围着当时的标记价格取（大多落在价格带里），标记价格每次最多变 ±12%。
// 每条命令之后检查第 10 节的全部不变量，最后检查快照恢复以后哈希不变。引擎 panic、对账失败都算失败。
//
//	go test -run '^$' -fuzz FuzzCommands -fuzztime 60s ./engine/
func FuzzCommands(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})
	f.Add([]byte{0, 3, 200, 9, 40, 0, 4, 60, 9, 40, 3, 0, 255, 3, 1, 0, 3, 0, 0, 0})                 // 开仓后暴跌
	f.Add([]byte{1, 2, 128, 50, 1, 3, 128, 50, 4, 7, 9, 3, 0, 10, 3, 0, 10, 3, 0, 10, 6, 1, 0, 200}) // 资金费、调整保证金
	f.Add([]byte{5, 9, 1, 0, 0, 30, 30, 0, 3, 250, 255, 9, 0, 1, 60, 2, 0, 0, 0, 0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		h := newHarness(t)
		h.deposit(mm, 1_000_000*USDT)
		for u := uint64(1); u <= 5; u++ {
			h.deposit(u, (200+int64(u)*700)*USDT)
		}
		h.mark(BTC, btcPx(50_000))
		h.mark(ETH, ethPx(3_000))
		d := &decoder{data: data}
		for i := 0; i < 400 && !d.done(); i++ {
			h.apply(d.command(h.e))
		}
		checkSnapshotRoundTrip(t, h.e)
	})
}

type decoder struct {
	data []byte
	pos  int
}

func (d *decoder) done() bool { return d.pos >= len(d.data) }

// b 读一个字节，读完了就是 0。
func (d *decoder) b() int64 {
	if d.done() {
		return 0
	}
	v := d.data[d.pos]
	d.pos++
	return int64(v)
}

func (d *decoder) command(e *Engine) Command {
	op := d.b() % 11
	user := 1 + uint64(d.b()%6) // 1–5 是普通账户，6 没充过钱
	if user == 6 && d.b()%2 == 0 {
		user = mm
	}
	sym := BTC
	if d.b()%2 == 1 {
		sym = ETH
	}
	m := e.markets[sym]
	side := matching.Buy
	if d.b()%2 == 1 {
		side = matching.Sell
	}
	// 价格：标记价格 ±6%（价格带是 ±5%，所以偶尔会被拒绝）
	price := m.mark + fixed.MulDiv(m.mark, (d.b()-128)*47_000, RateScale, fixed.Floor)
	qty := 1 + d.b()*(1+d.b()%40)
	switch op {
	case 0, 1:
		tifs := []matching.TimeInForce{matching.GTC, matching.IOC, matching.FOK, matching.PostOnly}
		return Command{Type: CmdPlaceOrder, UserID: user, Symbol: sym, Side: side, OrderType: matching.Limit,
			TIF: tifs[d.b()%4], Price: max(price, 1), Qty: qty, ReduceOnly: d.b()%4 == 0}
	case 2:
		return Command{Type: CmdPlaceOrder, UserID: user, Symbol: sym, Side: side, OrderType: matching.Market,
			Qty: qty, ReduceOnly: d.b()%3 == 0}
	case 3:
		// 标记价格变 ±12%，夹在基准价格的 1/5 到 5 倍之间
		base := map[string]int64{BTC: btcPx(50_000), ETH: ethPx(3_000)}[sym]
		next := m.mark + fixed.MulDiv(m.mark, (d.b()-128)*94_000, RateScale, fixed.Floor)
		next = min(max(next, base/5), base*5)
		return Command{Type: CmdMarkPrice, Symbol: sym, MarkPrice: next, IndexPrice: next}
	case 4:
		return Command{Type: CmdFunding, Symbol: sym, FundingRate: (d.b() - 128) * 6_000}
	case 5:
		levs := []int64{1, 3, 10, 20, 50, 75, 100, 125}
		return Command{Type: CmdSetLeverage, UserID: user, Symbol: sym, Leverage: levs[d.b()%8]}
	case 6:
		mode := Cross
		if d.b()%2 == 1 {
			mode = Isolated
		}
		return Command{Type: CmdSetMarginMode, UserID: user, Symbol: sym, MarginMode: mode}
	case 7:
		return Command{Type: CmdAdjustMargin, UserID: user, Symbol: sym, Amount: (d.b() - 100) * USDT}
	case 8:
		ids := slices.Sorted(maps.Keys(e.orders))
		if len(ids) == 0 {
			return Command{Type: CmdCancelOrder, UserID: user, OrderID: 1}
		}
		o := e.orders[ids[int(d.b())%len(ids)]]
		return Command{Type: CmdCancelOrder, UserID: o.UserID, OrderID: o.ID}
	case 9:
		if d.b()%2 == 0 {
			return Command{Type: CmdDeposit, UserID: user, Amount: d.b() * 20 * USDT}
		}
		return Command{Type: CmdWithdraw, UserID: user, Amount: d.b() * 10 * USDT}
	default:
		return Command{Type: CmdFundInsurance, Amount: d.b() * USDT}
	}
}
