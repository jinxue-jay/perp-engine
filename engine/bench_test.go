package engine

import (
	"fmt"
	"testing"

	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// BenchmarkMarkPrice 测一条 CmdMarkPrice 要多久：处理标记价格以后，强平检查（规则 15）要把所有有仓位的账户都看一遍。
// N 个账户各持有一个 BTC 全仓多仓，做市商是对手方；标记价格在 50,000.0 和 50,000.1 之间来回跳，没有人被强平，
// 测到的就是"全量遍历一遍"本身的开销。看 ns/op 随 N 怎么涨：应该大致是线性的。
//
//	go test ./engine/ -run '^$' -bench BenchmarkMarkPrice -benchmem
//
// 生产上为什么要按强平价格建索引、只看越过的那一段，就是看这里的数字（设计.md 第 14 节）。
func BenchmarkMarkPrice(b *testing.B) {
	for _, n := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("accounts=%d", n), func(b *testing.B) {
			e, seq := benchEngine(n)
			marks := []int64{btcPx(50_000), btcPx(50_000) + 1}
			b.ResetTimer()
			for i := range b.N {
				seq++
				res := e.Apply(Command{Seq: seq, Time: int64(seq), Type: CmdMarkPrice, Symbol: BTC,
					MarkPrice: marks[i%2], IndexPrice: marks[i%2]})
				if res.Rejected != "" || len(eventsOf(res, EvLiquidation)) > 0 {
					b.Fatalf("基准测试里不应该有拒绝或强平：%+v", res)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(n), "ns/account")
		})
	}
}

// benchEngine 建一个有 n 个持仓账户的引擎：每个账户充值 1,000 USDT、20 倍买 0.001 BTC（离强平很远），
// 对手方是做市商挂的一个大卖单（10 万个账户一共 100 BTC，名义价值 500 万，在做市商 1 倍杠杆的上限以内）。
// 直接调 Apply，不在每条命令之后对账：对账本身是 O(账户数)，建 10 万个账户会太慢。
// 返回引擎和最后一条命令的 Seq。
func benchEngine(n int) (*Engine, uint64) {
	e := New(DefaultSymbols())
	var seq uint64
	apply := func(cmd Command) Result {
		seq++
		cmd.Seq, cmd.Time = seq, int64(seq)
		res := e.Apply(cmd)
		if res.Rejected != "" {
			panic(fmt.Sprintf("准备数据时命令被拒绝：%+v → %s", cmd, res.Rejected))
		}
		return res
	}
	apply(Command{Type: CmdDeposit, UserID: mm, Amount: 100_000_000 * USDT})
	apply(Command{Type: CmdMarkPrice, Symbol: BTC, MarkPrice: btcPx(50_000), IndexPrice: btcPx(50_000)})
	apply(Command{Type: CmdSetLeverage, UserID: mm, Symbol: BTC, Leverage: 1})
	apply(Command{Type: CmdPlaceOrder, UserID: mm, Symbol: BTC, Side: matching.Sell, OrderType: matching.Limit,
		Price: btcPx(50_000), Qty: int64(n)})
	for i := range n {
		id := uint64(1_000 + i)
		apply(Command{Type: CmdDeposit, UserID: id, Amount: 1_000 * USDT})
		apply(Command{Type: CmdPlaceOrder, UserID: id, Symbol: BTC, Side: matching.Buy, OrderType: matching.Limit,
			Price: btcPx(50_000), Qty: 1, TIF: matching.IOC})
	}
	if err := e.CheckInvariants(); err != nil {
		panic(err)
	}
	return e, seq
}
