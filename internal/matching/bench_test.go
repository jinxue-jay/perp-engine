package matching_test

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"

	. "github.com/jinxue-jay/perp-engine/internal/matching"
)

// ---------- 压测----------
//
//	go test ./matching/ -run '^$' -bench . -benchmem
//
// 找 CPU 热点：
//
//	go test ./matching/ -run '^$' -bench PlaceMixed -cpuprofile cpu.out
//	go tool pprof -http=:8080 cpu.out
//
// BenchmarkPlaceMixed 和 BenchmarkLatency 用默认的价位实现；BenchmarkLevels 和 BenchmarkLevelsLatency
// 在不同的流量下比较有序切片和跳表，见文件末尾。

const (
	benchPrefill = 10_000  // 开始计时前先铺好的挂单数
	benchOps     = 1 << 16 // 预先生成的操作数，压测时循环回放
	benchMid     = 10_000  // 中间价
)

type benchOp struct {
	order     Order
	cancel    bool // true 表示撤单，撤的是 order.ID
	prevRound bool // 撤单撤的是上一轮回放时下的单（见 newScenario）
}

type workload struct {
	ob     *OrderBook
	ops    []benchOp
	idSpan uint64 // 每回放一轮，订单 ID 加上这个偏移，保证 ID 不重复
}

// newWorkload 模拟比较接近真实的流量：先在中间价两侧铺 1 万个挂单，
// 再生成随机操作：70% GTC 限价单、10% IOC、20% 撤单（撤最近的 1000 个订单之一）。
// 限价单的价格落在中间价上下 50 以内，大约一半会成交。newBook 决定价位用哪种实现。
func newWorkload(b *testing.B, newBook func() *OrderBook) *workload {
	rng := rand.New(rand.NewSource(42))
	w := &workload{ob: newBook(), ops: make([]benchOp, benchOps)}

	var id uint64
	for i := 0; i < benchPrefill; i++ {
		id++
		side, price := Buy, benchMid-1-rng.Int63n(100) // 买单挂在中间价下方
		if i%2 == 1 {
			side, price = Sell, benchMid+1+rng.Int63n(100) // 卖单挂在上方，两边不会成交
		}
		o := Order{ID: id, Side: side, Type: Limit, Price: price, Qty: 1 + rng.Int63n(100)}
		if _, err := w.ob.Place(o); err != nil {
			b.Fatal(err)
		}
	}

	for i := range w.ops {
		r := rng.Intn(100)
		if r < 20 {
			back := id
			if back > 1000 {
				back = 1000
			}
			w.ops[i] = benchOp{cancel: true, order: Order{ID: id - uint64(rng.Int63n(int64(back)))}}
			continue
		}
		id++
		side := Buy
		if rng.Intn(2) == 0 {
			side = Sell
		}
		tif := GTC
		if r < 30 {
			tif = IOC
		}
		price := benchMid - 50 + rng.Int63n(101)
		w.ops[i] = benchOp{order: Order{ID: id, Side: side, Type: Limit, TIF: tif, Price: price, Qty: 1 + rng.Int63n(100)}}
	}
	w.idSpan = id + 1
	return w
}

func (w *workload) run(b *testing.B, i int) {
	op := w.ops[i%benchOps]
	round := uint64(i / benchOps)
	if op.prevRound {
		if round == 0 {
			return // 第一轮没有"上一轮"
		}
		round--
	}
	op.order.ID += round * w.idSpan
	if op.cancel {
		if _, err := w.ob.Cancel(op.order.ID); err != nil && !errors.Is(err, ErrOrderNotFound) {
			b.Fatal(err)
		}
		return
	}
	if _, err := w.ob.Place(op.order); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkPlaceMixed 测平均每次操作的耗时。吞吐约等于 10⁹ ÷ ns/op。
func BenchmarkPlaceMixed(b *testing.B) {
	w := newWorkload(b, NewOrderBook)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w.run(b, i)
	}
}

// BenchmarkLatency 用同样的流量，额外报告 p50、p99、p999 延迟（单位 ns）。
// 每次操作单独计时会多出几十纳秒，适合拿来对比你自己的不同版本。
func BenchmarkLatency(b *testing.B) {
	measureLatency(b, newWorkload(b, NewOrderBook))
}

func measureLatency(b *testing.B, w *workload) {
	lat := make([]time.Duration, b.N)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		w.run(b, i)
		lat[i] = time.Since(start)
	}
	b.StopTimer()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	b.ReportMetric(float64(lat[len(lat)*50/100]), "p50-ns")
	b.ReportMetric(float64(lat[len(lat)*99/100]), "p99-ns")
	b.ReportMetric(float64(lat[len(lat)*999/1000]), "p999-ns")
}

// ---------- 价位用有序切片还是跳表----------
//
//	go test ./matching/ -run '^$' -bench 'Levels/' -benchmem
//	go test ./matching/ -run '^$' -bench 'Levels/many-random/slice$' -cpuprofile cpu.out   # 看某个场景的热点
//
// 每个场景在两种价位实现上各跑一遍，名字是"场景/实现"。中间价是 levelMid，被动挂单买单在下、卖单在上：
//
//	mixed          就是 BenchmarkPlaceMixed 的流量：一两百个价位，大约一半的单子会成交
//	few-levels     价位少：开始铺 1 万个挂单，全在中间价上下 25 档以内（最多 50 个价位）；之后七成是限价单，
//	               也在这 50 档里，一半左右会成交；一成吃单，两成撤单
//	many-top       价位多、变动集中在盘口：开始铺 6 万个挂单，散在上下 5 万档里（四万多个价位）；
//	               之后五成是被动挂单，离中间价平均 20 档（指数分布）；一成吃单，四成撤单
//	many-random    价位多、变动随机分布：同上，但被动挂单均匀散在 5 万档里
//	cancel-top     频繁撤单、集中在盘口：铺单同上；九成操作是挂新单、撤老单（各一半），挂单只活 200 个
//	               被动挂单那么久，都在盘口附近；一成吃单
//	cancel-random  频繁撤单、随机分布：同上，但挂单均匀散在 5 万档里
//
// 撤单撤的是"往前数第 life 个被动挂单"，所以压测跑多久，簿上的挂单数都大致不变，测的始终是同一种状态。

const levelMid = 1_000_000

// levelScenario 是一种流量。
type levelScenario struct {
	name    string
	prefill int                    // 开始计时前铺多少挂单，离中间价 1 到 depth 档
	depth   int64                  //
	take    int                    // 百分之几是吃单：IOC，价格越过中间价 reach 档
	reach   int64                  //
	cancel  int                    // 百分之几是撤单：撤往前数第 life 个被动挂单
	life    int                    //
	offset  func(*rand.Rand) int64 // 被动挂单离中间价几档；负数表示越过中间价，会成交
}

func exponential(mean float64) func(*rand.Rand) int64 {
	return func(rng *rand.Rand) int64 { return 1 + int64(rng.ExpFloat64()*mean) }
}

func uniform(lo, hi int64) func(*rand.Rand) int64 {
	return func(rng *rand.Rand) int64 { return lo + rng.Int63n(hi-lo+1) }
}

var levelScenarios = []levelScenario{
	{name: "few-levels", prefill: 10_000, depth: 25, take: 10, reach: 25, cancel: 20, life: 1000, offset: uniform(-25, 25)},
	{name: "many-top", prefill: 60_000, depth: 50_000, take: 10, reach: 50, cancel: 40, life: 2000, offset: exponential(20)},
	{name: "many-random", prefill: 60_000, depth: 50_000, take: 10, reach: 50, cancel: 40, life: 2000, offset: uniform(1, 50_000)},
	{name: "cancel-top", prefill: 60_000, depth: 50_000, take: 10, reach: 50, cancel: 45, life: 200, offset: exponential(20)},
	{name: "cancel-random", prefill: 60_000, depth: 50_000, take: 10, reach: 50, cancel: 45, life: 200, offset: uniform(1, 50_000)},
}

// newScenario 按场景生成流量。和 newWorkload 一样预先生成 benchOps 个操作，压测时循环回放。
func newScenario(b *testing.B, sc levelScenario, newBook func() *OrderBook) *workload {
	rng := rand.New(rand.NewSource(42))
	w := &workload{ob: newBook(), ops: make([]benchOp, benchOps)}
	var id uint64
	for i := 0; i < sc.prefill; i++ {
		id++
		side, price := Buy, levelMid-1-rng.Int63n(sc.depth)
		if i%2 == 1 {
			side, price = Sell, levelMid+1+rng.Int63n(sc.depth)
		}
		if _, err := w.ob.Place(Order{ID: id, Side: side, Type: Limit, Price: price, Qty: 1 + rng.Int63n(100)}); err != nil {
			b.Fatal(err)
		}
	}

	var passive []uint64 // 计时阶段下的被动挂单，按顺序
	for i := range w.ops {
		r := rng.Intn(100)
		if r < sc.cancel {
			w.ops[i].cancel = true // 目标在下面统一填
			continue
		}
		id++
		o := Order{ID: id, Side: Buy, Type: Limit, Qty: 1 + rng.Int63n(100)}
		if rng.Intn(2) == 0 {
			o.Side = Sell
		}
		dist := sc.offset(rng)
		if r < sc.cancel+sc.take {
			o.TIF, dist = IOC, -sc.reach
		} else {
			passive = append(passive, id)
		}
		o.Price = levelMid - dist // 买单：中间价往下 dist 档
		if o.Side == Sell {
			o.Price = levelMid + dist
		}
		w.ops[i].order = o
	}
	if len(passive) <= sc.life {
		b.Fatalf("场景 %s：被动挂单只有 %d 个，不够 life=%d", sc.name, len(passive), sc.life)
	}
	// 第 k 个撤单撤"它前面往前数第 life 个被动挂单"；往前数不够时数到上一轮回放的末尾，
	// 这样每一轮结束时剩下的那些挂单，下一轮开头会被撤掉，挂单数不会一轮比一轮多
	seen := 0
	for i := range w.ops {
		op := &w.ops[i]
		if !op.cancel {
			if op.order.TIF == GTC {
				seen++
			}
			continue
		}
		if k := seen - sc.life; k >= 0 {
			op.order.ID = passive[k]
		} else {
			op.order.ID, op.prevRound = passive[len(passive)+k], true
		}
	}
	w.idSpan = id + 1
	return w
}

// BenchmarkLevels 比较两种价位实现在各种流量下每次操作的平均耗时。levels 是压测结束时两边的价位总数。
func BenchmarkLevels(b *testing.B) {
	for _, sc := range append([]levelScenario{{name: "mixed"}}, levelScenarios...) {
		for _, impl := range LevelImpls {
			b.Run(sc.name+"/"+impl.Name, func(b *testing.B) {
				w := scenarioWorkload(b, sc, impl.New)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					w.run(b, i)
				}
				b.StopTimer()
				b.ReportMetric(float64(len(w.ob.Depth(Buy, 0))+len(w.ob.Depth(Sell, 0))), "levels")
			})
		}
	}
}

// BenchmarkLevelsLatency 同样的流量，报告每次操作的 p50、p99、p999 延迟（单位 ns）。
func BenchmarkLevelsLatency(b *testing.B) {
	for _, sc := range append([]levelScenario{{name: "mixed"}}, levelScenarios...) {
		for _, impl := range LevelImpls {
			b.Run(sc.name+"/"+impl.Name, func(b *testing.B) {
				measureLatency(b, scenarioWorkload(b, sc, impl.New))
			})
		}
	}
}

func scenarioWorkload(b *testing.B, sc levelScenario, newBook func() *OrderBook) *workload {
	if sc.name == "mixed" {
		return newWorkload(b, newBook)
	}
	return newScenario(b, sc, newBook)
}

// BenchmarkDepth 测导出深度：n=20 是行情接口常见的档数；n=0 是全部档位（四万多个），
// 撮合服务算市价买单要冻结多少钱时会导出整个卖盘。遍历全部档位时跳表要一个节点一个节点地跟指针，比切片慢。
func BenchmarkDepth(b *testing.B) {
	for _, n := range []int{20, 0} {
		for _, impl := range LevelImpls {
			b.Run(fmt.Sprintf("n=%d/%s", n, impl.Name), func(b *testing.B) {
				w := newScenario(b, levelScenarios[1], impl.New) // many-top：四万多个价位
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					_ = w.ob.Depth(Sell, n)
				}
			})
		}
	}
}
