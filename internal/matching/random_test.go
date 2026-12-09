package matching_test

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	. "github.com/jinxue-jay/perp-engine/internal/matching"
)

// ---------- 阶段 8：随机测试 ----------
//
// 随机生成两万多步下单和撤单，每一步都拿订单簿的输出和"影子账本"对账。
// 影子账本只记每个挂单还剩多少、哪些止损单还没触发、最新成交价，自己不撮合，只检查你的结果有没有违反规则：
//   - 每笔成交吃的必须是当时对手盘最优价上最早到的订单，成交价等于它的挂单价
//   - 各笔成交数量加起来等于 FilledQty，Status 和订单类型对得上
//   - 订单没成交完时，对手盘上不能还剩能成交的订单——除非下一个要吃的是自己的挂单（自成交保护）
//   - 不能有自成交；报告了自成交保护，对手盘最优的挂单就必须是自己的
//   - FOK 要么全部成交，要么一笔不成交，可成交量只数到自己的挂单为止；Post-only 要么挂单，要么被拒绝
//   - 止损单：还没有成交价、下单就会触发的要拒绝；每一笔成交之后，该触发的止损单一个不漏、顺序正确，
//     触发后的订单按普通 GTC 限价单逐笔检查，它们的成交再触发的止损单（级联）同样检查
//   - 撤单（包括没触发的止损单）返回的剩余数量正确
//   - 每一步之后，Depth、BestBid、BestAsk、LastPrice、没触发的止损单都和影子账本一致，并且买一低于卖一
//
// 订单随机属于 0–3 号用户（0 表示不区分用户），同一个用户的买单和卖单经常相遇。
// 价位的两种实现（有序切片、跳表）各跑一遍。出错时会打印实现、种子和最近的操作，方便复现。

func TestStage8_Randomized(t *testing.T) {
	for _, impl := range LevelImpls {
		for seed := int64(1); seed <= 5; seed++ {
			t.Run(fmt.Sprintf("%s/seed=%d", impl.Name, seed), func(t *testing.T) {
				c := runRandomOps(t, impl, seed, 5000)
				t.Logf("自成交保护 %d 次；止损单触发 %d 个，其中级联触发 %d 个", c.selfTrades, c.triggered, c.cascaded)
				if c.selfTrades == 0 || c.triggered == 0 || c.cascaded == 0 {
					t.Error("这一轮没有覆盖到自成交保护、止损单触发或者级联触发")
				}
			})
		}
	}
}

// FuzzOrderBook 让 Go 不断换种子跑随机测试，每个种子在两种价位实现上各跑一遍：
//
//	go test ./matching/ -fuzz FuzzOrderBook -fuzztime 60s
func FuzzOrderBook(f *testing.F) {
	for seed := int64(100); seed < 105; seed++ {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed int64) {
		for _, impl := range LevelImpls {
			runRandomOps(t, impl, seed, 1000)
		}
	})
}

type shadowOrder struct {
	id    uint64
	user  uint64
	side  Side
	price int64
	qty   int64  // 剩余数量
	seq   uint64 // 挂到簿上的先后。触发的止损单是触发时才挂上去的，所以不能用订单 ID 排时间优先
}

type shadowStop struct {
	order Order  // 下单时的止损单
	seq   uint64 // 下单的先后
}

type checker struct {
	t       *testing.T
	impl    string
	ob      *OrderBook
	rng     *rand.Rand
	seed    int64
	step    int
	nextID  uint64
	seq     uint64
	resting map[uint64]*shadowOrder // 影子账本：簿上每个订单还剩多少
	stops   map[uint64]*shadowStop  // 还没触发的止损单
	last    int64                   // 最新成交价，0 表示还没有成交
	history []string

	// 覆盖率：确认随机订单真的走到了这些规则
	selfTrades int // 触发了几次自成交保护
	triggered  int // 触发了几个止损单
	cascaded   int // 其中有几个是被别的止损单的成交触发的
}

func runRandomOps(t *testing.T, impl LevelImpl, seed int64, steps int) *checker {
	c := &checker{
		t:       t,
		impl:    impl.Name,
		ob:      impl.New(),
		rng:     rand.New(rand.NewSource(seed)),
		seed:    seed,
		nextID:  1,
		resting: make(map[uint64]*shadowOrder),
		stops:   make(map[uint64]*shadowStop),
	}
	for c.step = 1; c.step <= steps; c.step++ {
		switch r := c.rng.Intn(100); {
		case r < 60:
			c.placeLimit()
		case r < 70:
			c.placeMarket()
		case r < 80:
			c.placeStop()
		default:
			c.cancel()
		}
		c.checkBook()
	}
	return c
}

func (c *checker) placeLimit() {
	tifs := []TimeInForce{GTC, GTC, GTC, GTC, IOC, FOK, PostOnly}
	id := c.newID()
	side := c.randomSide()
	tif := tifs[c.rng.Intn(len(tifs))]
	price := 90 + c.rng.Int63n(21) // 90–110，两边价格有重叠，经常成交
	qty := 1 + c.rng.Int63n(20)
	c.place(Order{ID: id, UserID: c.randomUser(), Side: side, Type: Limit, TIF: tif, Price: price, Qty: qty})
}

func (c *checker) placeMarket() {
	id := c.newID()
	side := c.randomSide()
	qty := 1 + c.rng.Int63n(30)
	c.place(Order{ID: id, UserID: c.randomUser(), Side: side, Type: Market, Qty: qty})
}

// placeStop 下止损单：大多数触发价放在最新成交价"还没到"的那一边、离得很近，五分之一随便放
// （多半会因为"下单就会触发"被拒绝）。限价比触发价让出几档，触发后大多能马上成交、把价格继续往前推，
// 容易引起级联。
func (c *checker) placeStop() {
	id := c.newID()
	side := c.randomSide()
	ref := c.last
	if ref == 0 {
		ref = 100 // 还没有成交价：这一单应该被拒绝
	}
	stopPrice := ref - 3 + c.rng.Int63n(7)
	if c.rng.Intn(5) > 0 {
		stopPrice = ref + 1 + c.rng.Int63n(4) // 买入止损：价格涨上去才触发
		if side == Sell {
			stopPrice = ref - 1 - c.rng.Int63n(4) // 卖出止损：价格跌下来才触发
		}
	}
	price := stopPrice + c.rng.Int63n(7)
	if side == Sell {
		price = stopPrice - c.rng.Int63n(7)
	}
	qty := 1 + c.rng.Int63n(20)
	c.place(Order{ID: id, UserID: c.randomUser(), Side: side, Type: StopLimit, StopPrice: stopPrice, Price: price, Qty: qty})
}

func (c *checker) place(o Order) {
	c.log("Place  %s", fmtOrder(o))
	if o.Type == StopLimit {
		c.placeStopOrder(o)
		return
	}
	isPostOnly := o.Type == Limit && o.TIF == PostOnly
	wouldTake := canTake(o, c.best(opposite(o.Side)))
	available, blocked := c.available(o)

	res, err := c.ob.Place(o)
	if isPostOnly && wouldTake {
		if !errors.Is(err, ErrPostOnlyWouldTake) {
			c.fail("Post-only 订单会立即成交，应该返回 ErrPostOnlyWouldTake，实际 err = %v，result = %+v", err, res)
		}
		return
	}
	if err != nil {
		c.fail("Place 返回了意外的错误：%v", err)
	}
	c.checkTaker(o, res, available, blocked)
	c.checkTriggered(res)
}

// placeStopOrder 下止损单：没有成交价、下单就会触发的要拒绝，其他的接受，不成交、不触发任何东西。
func (c *checker) placeStopOrder(o Order) {
	res, err := c.ob.Place(o)
	switch {
	case c.last == 0:
		if !errors.Is(err, ErrNoLastPrice) {
			c.fail("还没有成交价，止损单应该返回 ErrNoLastPrice，实际 (%+v, %v)", res, err)
		}
	case stopHit(o, c.last):
		if !errors.Is(err, ErrStopWouldTrigger) {
			c.fail("最新成交价 %d 已经满足触发条件，应该返回 ErrStopWouldTrigger，实际 (%+v, %v)", c.last, res, err)
		}
	case err != nil:
		c.fail("止损单应该被接受，实际返回错误：%v", err)
	case res.Status != Untriggered || res.FilledQty != 0 || len(res.Trades) != 0 || len(res.Triggered) != 0:
		c.fail("止损单接受以后应该只是等着：%+v", res)
	default:
		c.stops[o.ID] = &shadowStop{order: o, seq: c.nextSeq()}
	}
}

// checkTaker 逐笔核对一个 taker（新订单，或者刚触发的止损单）的撮合结果，同时更新影子账本。
// available、blocked 是撮合前按影子账本数出来的 FOK 可成交量，只对 FOK 有用。
func (c *checker) checkTaker(o Order, res Result, available int64, blocked bool) {
	isPostOnly := o.Type == Limit && o.TIF == PostOnly
	isFOK := o.Type == Limit && o.TIF == FOK

	var filled int64
	for i, tr := range res.Trades {
		n := i + 1
		if tr.TakerOrderID != o.ID || tr.TakerSide != o.Side {
			c.fail("第 %d 笔成交的 taker 信息不对：%+v", n, tr)
		}
		if tr.Qty <= 0 {
			c.fail("第 %d 笔成交的数量必须大于 0：%+v", n, tr)
		}
		maker, ok := c.resting[tr.MakerOrderID]
		if !ok || maker.side == o.Side {
			c.fail("第 %d 笔成交的 maker %d 不是对手盘上的挂单：%+v", n, tr.MakerOrderID, tr)
		}
		if best := c.best(maker.side); maker != best {
			c.fail("第 %d 笔成交吃了订单 %d（价格 %d），但按价格优先、时间优先应该先吃订单 %d（价格 %d）",
				n, maker.id, maker.price, best.id, best.price)
		}
		if tr.Price != maker.price {
			c.fail("第 %d 笔成交价是 %d，应该等于 maker 的挂单价 %d", n, tr.Price, maker.price)
		}
		if !canTake(o, maker) {
			c.fail("第 %d 笔成交价 %d 超出了 taker 的限价 %d", n, tr.Price, o.Price)
		}
		if tr.Qty > maker.qty {
			c.fail("第 %d 笔成交数量 %d 超过了 maker 订单 %d 的剩余数量 %d", n, tr.Qty, maker.id, maker.qty)
		}
		if isSelfTrade(o, maker) {
			c.fail("第 %d 笔成交是自成交：taker 和 maker 订单 %d 都属于用户 %d", n, maker.id, o.UserID)
		}
		maker.qty -= tr.Qty
		if maker.qty == 0 {
			delete(c.resting, maker.id)
		}
		filled += tr.Qty
	}
	if filled != res.FilledQty {
		c.fail("各笔成交数量之和是 %d，但 FilledQty = %d", filled, res.FilledQty)
	}
	if filled > o.Qty {
		c.fail("成交了 %d，超过了下单数量 %d", filled, o.Qty)
	}
	remaining := o.Qty - filled

	var want Status
	switch {
	case remaining == 0:
		want = Filled
	case res.SelfTradePrevented || o.Type == Market || o.TIF == IOC || o.TIF == FOK:
		want = Canceled
	case filled == 0:
		want = New
	default:
		want = PartiallyFilled
	}
	if res.Status != want {
		c.fail("Status = %v, want %v（下单 %d，成交 %d）", res.Status, want, o.Qty, filled)
	}
	if res.SelfTradePrevented {
		c.selfTrades++
	}
	if remaining == 0 {
		if res.SelfTradePrevented {
			c.fail("订单全部成交了，SelfTradePrevented 却是 true")
		}
		if isFOK && available < o.Qty {
			c.fail("FOK 订单撞到自己的挂单之前只有 %d 可以成交，却全部成交了 %d", available, o.Qty)
		}
		return
	}

	switch {
	case isFOK:
		if filled > 0 {
			c.fail("FOK 订单不能部分成交：成交了 %d / %d", filled, o.Qty)
		}
		if available >= o.Qty {
			c.fail("撞到自己的挂单之前、限价范围内的对手盘一共有 %d，够成交 %d，FOK 不应该被撤销", available, o.Qty)
		}
		if res.SelfTradePrevented != blocked {
			c.fail("FOK 被撤销，SelfTradePrevented = %v，但按影子账本应该是 %v（是不是因为撞上了自己的挂单）",
				res.SelfTradePrevented, blocked)
		}
	case isPostOnly:
		if res.SelfTradePrevented {
			c.fail("Post-only 订单不吃单，不应该触发自成交保护")
		}
	default:
		best := c.best(opposite(o.Side))
		switch {
		case res.SelfTradePrevented && !(canTake(o, best) && isSelfTrade(o, best)):
			c.fail("报告了自成交保护，但对手盘上下一个能成交的挂单不是自己的：%+v", best)
		case !res.SelfTradePrevented && canTake(o, best):
			c.fail("订单还剩 %d 没成交，但对手盘上的订单 %d（价格 %d）还能成交", remaining, best.id, best.price)
		}
	}

	if o.Type == Limit && (o.TIF == GTC || o.TIF == PostOnly) && !res.SelfTradePrevented {
		c.resting[o.ID] = &shadowOrder{id: o.ID, user: o.UserID, side: o.Side, price: o.Price, qty: remaining, seq: c.nextSeq()}
	}
}

// checkTriggered 核对这次 Place 触发的止损单：影子账本按规则 10 算出应该触发哪些、按什么顺序，
// 和 res.Triggered 逐个比对；每个触发的订单当作 GTC 限价单逐笔检查，它的成交再触发的止损单排到队尾。
func (c *checker) checkTriggered(res Result) {
	queue := c.trigger(res.Trades)
	for i, tr := range res.Triggered {
		if len(queue) == 0 {
			c.fail("多触发了止损单：%s", fmtOrder(tr.Order))
		}
		want := queue[0]
		queue = queue[1:]
		if tr.Order != want.order {
			c.fail("第 %d 个触发的应该是 %s，实际是 %s", i+1, fmtOrder(want.order), fmtOrder(tr.Order))
		}
		if tr.Result.Triggered != nil {
			c.fail("级联触发的止损单应该平铺在外层，不能嵌套在 Triggered.Result 里")
		}
		c.log("       触发 #%d，作为限价单撮合：%+v", tr.Order.ID, tr.Result.Trades)
		o := tr.Order
		o.Type, o.TIF, o.StopPrice = Limit, GTC, 0
		c.checkTaker(o, tr.Result, 0, false)
		more := c.trigger(tr.Result.Trades)
		c.triggered++
		c.cascaded += len(more)
		queue = append(queue, more...)
	}
	if len(queue) > 0 {
		c.fail("还有 %d 个止损单应该触发、但没有触发，第一个是 %s", len(queue), fmtOrder(queue[0].order))
	}
}

// trigger 按成交的先后更新影子账本的最新成交价，返回每次更新后满足条件的止损单（按规则 10 的顺序），
// 并把它们从影子账本里删掉。
func (c *checker) trigger(trades []Trade) []*shadowStop {
	var out []*shadowStop
	for _, tr := range trades {
		c.last = tr.Price
		var hit []*shadowStop
		for _, s := range c.stops {
			if stopHit(s.order, c.last) {
				hit = append(hit, s)
			}
		}
		sort.Slice(hit, func(i, j int) bool { return triggersFirst(hit[i], hit[j]) })
		for _, s := range hit {
			delete(c.stops, s.order.ID)
		}
		out = append(out, hit...)
	}
	return out
}

func (c *checker) cancel() {
	if c.nextID == 1 {
		return // 还没下过单
	}
	var id uint64
	if ids := c.liveIDs(); len(ids) > 0 && c.rng.Intn(2) == 0 {
		id = ids[c.rng.Intn(len(ids))] // 一半概率撤一个确定还在的订单（挂单或者没触发的止损单）
	} else {
		id = 1 + uint64(c.rng.Int63n(int64(c.nextID-1))) // 另一半随便挑一个 ID，可能已经不在了
	}
	c.log("Cancel #%d", id)

	got, err := c.ob.Cancel(id)
	so, onBook := c.resting[id]
	ss, isStop := c.stops[id]
	switch {
	case onBook && err != nil:
		c.fail("订单 %d 还在簿上（剩余 %d），Cancel 却返回错误：%v", id, so.qty, err)
	case onBook && got != so.qty:
		c.fail("Cancel(%d) 返回剩余数量 %d, want %d", id, got, so.qty)
	case isStop && (err != nil || got != ss.order.Qty):
		c.fail("撤没触发的止损单 %d：Cancel 返回 (%d, %v), want (%d, nil)", id, got, err, ss.order.Qty)
	case !onBook && !isStop && !errors.Is(err, ErrOrderNotFound):
		c.fail("订单 %d 已经不在了，Cancel 应该返回 ErrOrderNotFound，实际返回 (%d, %v)", id, got, err)
	}
	delete(c.resting, id)
	delete(c.stops, id)
}

// checkBook 每一步之后核对整本订单簿。
func (c *checker) checkBook() {
	for _, side := range []Side{Buy, Sell} {
		want := c.levels(side)
		if got := c.ob.Depth(side, 0); !equalLevels(got, want) {
			c.fail("%v 盘深度和影子账本对不上\n got: %+v\nwant: %+v", side, got, want)
		}
		name := "BestBid"
		price, ok := c.ob.BestBid()
		if side == Sell {
			name = "BestAsk"
			price, ok = c.ob.BestAsk()
		}
		switch {
		case len(want) == 0 && ok:
			c.fail("%s() = (%d, true)，但这一边应该是空的", name, price)
		case len(want) > 0 && (!ok || price != want[0].Price):
			c.fail("%s() = (%d, %v), want (%d, true)", name, price, ok, want[0].Price)
		}
	}
	bid, okBid := c.ob.BestBid()
	ask, okAsk := c.ob.BestAsk()
	if okBid && okAsk && bid >= ask {
		c.fail("订单簿交叉了：买一 %d >= 卖一 %d", bid, ask)
	}
	if p, ok := c.ob.LastPrice(); p != c.last || ok != (c.last > 0) {
		c.fail("LastPrice() = (%d, %v)，影子账本的最新成交价是 %d", p, ok, c.last)
	}
	got := c.ob.StopOrders()
	want := c.sortedStops()
	if len(got) != len(want) {
		c.fail("没触发的止损单有 %d 个，影子账本里有 %d 个", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i].order {
			c.fail("StopOrders() 第 %d 个是 %s，按触发顺序应该是 %s", i+1, fmtOrder(got[i]), fmtOrder(want[i].order))
		}
	}
}

func (c *checker) newID() uint64 {
	id := c.nextID
	c.nextID++
	return id
}

func (c *checker) nextSeq() uint64 {
	c.seq++
	return c.seq
}

func (c *checker) randomSide() Side {
	if c.rng.Intn(2) == 0 {
		return Buy
	}
	return Sell
}

// randomUser 返回 0–3 号用户。只有 3 个真实用户，同一个用户的买单和卖单经常相遇。
func (c *checker) randomUser() uint64 {
	return uint64(c.rng.Intn(4))
}

// best 返回影子账本里某一边的最优订单：价格最好，同价位最早挂上去的。
func (c *checker) best(side Side) *shadowOrder {
	var best *shadowOrder
	for _, so := range c.resting {
		if so.side != side {
			continue
		}
		if best == nil || better(side, so.price, best.price) || (so.price == best.price && so.seq < best.seq) {
			best = so
		}
	}
	return best
}

// available 按价格优先、时间优先的顺序数对手盘上订单限价范围内的数量，数到 taker 自己的挂单为止。
// blocked 表示是不是因为撞上了自己的挂单才停下的。
func (c *checker) available(o Order) (sum int64, blocked bool) {
	for _, so := range c.sorted(opposite(o.Side)) {
		if !canTake(o, so) {
			break
		}
		if isSelfTrade(o, so) {
			return sum, true
		}
		if sum += so.qty; sum >= o.Qty {
			break
		}
	}
	return sum, false
}

// sorted 返回影子账本里某一边的订单，按撮合的先后排好：价格好的在前，同价位先挂上去的在前。
func (c *checker) sorted(side Side) []*shadowOrder {
	var out []*shadowOrder
	for _, so := range c.resting {
		if so.side == side {
			out = append(out, so)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].price != out[j].price {
			return better(side, out[i].price, out[j].price)
		}
		return out[i].seq < out[j].seq
	})
	return out
}

// sortedStops 按触发顺序返回所有没触发的止损单：先买入止损，再卖出止损。
func (c *checker) sortedStops() []*shadowStop {
	out := make([]*shadowStop, 0, len(c.stops))
	for _, s := range c.stops {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return triggersFirst(out[i], out[j]) })
	return out
}

// liveIDs 返回还在簿上的挂单和没触发的止损单的 ID，排好序（map 的遍历顺序是随机的，排序后随机数种子才能复现）。
func (c *checker) liveIDs() []uint64 {
	ids := make([]uint64, 0, len(c.resting)+len(c.stops))
	for id := range c.resting {
		ids = append(ids, id)
	}
	for id := range c.stops {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// levels 把影子账本里某一边的订单按价位汇总，从最优价排起。
func (c *checker) levels(side Side) []Level {
	byPrice := make(map[int64]*Level)
	for _, so := range c.resting {
		if so.side != side {
			continue
		}
		l := byPrice[so.price]
		if l == nil {
			l = &Level{Price: so.price}
			byPrice[so.price] = l
		}
		l.Qty += so.qty
		l.Orders++
	}
	out := make([]Level, 0, len(byPrice))
	for _, l := range byPrice {
		out = append(out, *l)
	}
	sort.Slice(out, func(i, j int) bool { return better(side, out[i].Price, out[j].Price) })
	return out
}

func (c *checker) log(format string, args ...any) {
	c.history = append(c.history, fmt.Sprintf("%5d  %s", c.step, fmt.Sprintf(format, args...)))
}

func (c *checker) fail(format string, args ...any) {
	c.t.Helper()
	recent := c.history
	if len(recent) > 15 {
		recent = recent[len(recent)-15:]
	}
	c.t.Fatalf("价位实现 %s，seed=%d，第 %d 步：%s\n\n最近的操作（最后一行是出错的这一步）：\n%s",
		c.impl, c.seed, c.step, fmt.Sprintf(format, args...), strings.Join(recent, "\n"))
}

// canTake 判断 taker 订单能不能和这个挂单成交。
func canTake(o Order, maker *shadowOrder) bool {
	switch {
	case maker == nil:
		return false
	case o.Type == Market:
		return true
	case o.Side == Buy:
		return maker.price <= o.Price
	default:
		return maker.price >= o.Price
	}
}

// isSelfTrade 判断 taker 和这个挂单是不是同一个用户的（UserID 为 0 不算）。
func isSelfTrade(o Order, maker *shadowOrder) bool {
	return maker != nil && o.UserID != 0 && o.UserID == maker.user
}

// stopHit 判断最新成交价 last 是否满足止损单的触发条件：买单 last ≥ 触发价，卖单 last ≤ 触发价。
func stopHit(o Order, last int64) bool {
	if o.Side == Buy {
		return last >= o.StopPrice
	}
	return last <= o.StopPrice
}

// triggersFirst 判断同时满足触发条件的两个止损单里 a 是否先触发：买入止损触发价低的先触发，
// 卖出止损触发价高的先触发（价格先穿过的先触发），触发价相同先下单的先触发。
// 同一笔成交其实不会让两边同时有止损单触发，这里买入排在卖出前面只是为了顺序确定。
func triggersFirst(a, b *shadowStop) bool {
	switch {
	case a.order.Side != b.order.Side:
		return a.order.Side == Buy
	case a.order.StopPrice != b.order.StopPrice:
		return (a.order.Side == Buy) == (a.order.StopPrice < b.order.StopPrice)
	default:
		return a.seq < b.seq
	}
}

// better 判断在某一边上，价格 a 是否比价格 b 更优。
func better(side Side, a, b int64) bool {
	if side == Buy {
		return a > b
	}
	return a < b
}

func opposite(s Side) Side {
	if s == Buy {
		return Sell
	}
	return Buy
}
