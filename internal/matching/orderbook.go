package matching

// OrderBook 是单个交易对的订单簿。不是并发安全的，只能在一个 goroutine 里用。
//
// 数据结构：
//   - 每个价位一个 priceLevel，里面的订单按到达顺序串成双向链表。链表指针直接放在
//     订单节点里（侵入式链表），不用 container/list，每个订单少一次内存分配。
//   - 每一边的价位放在一个 levelSet 里，按从优到劣排列，有两种实现（levels.go、skiplist.go）：
//     有序切片——最优价在末尾，取、删最优价 O(1)，新增或删除中间的价位要挪动元素，O(价位数)；
//     跳表——取、删最优价 O(1)，查找、新增、删除任意价位都是 O(log 价位数)。默认用跳表：
//     价位少、变动集中在盘口时两者差不多，价位多又分散时跳表快两倍多（压测见 bench_test.go）。
//   - orders 是订单 ID 到订单节点的索引，撤单时 O(1) 找到节点，不用遍历。
//   - 没触发的止损单不在价位里，单独放在 buyStops、sellStops 里（见 stops.go）。
type OrderBook struct {
	bids   levelSet // 买盘，买一最优
	asks   levelSet // 卖盘，卖一最优
	orders map[uint64]*order

	buyStops  []Order          // 没触发的买入止损单，按触发顺序倒着排，最先触发的在末尾
	sellStops []Order          // 没触发的卖出止损单，同上
	stops     map[uint64]Order // 止损单 ID 索引：查重、撤单用
	lastPrice int64            // 最新成交价，0 表示还没有成交
}

// order 是簿上的一个挂单。
type order struct {
	id         uint64
	user       uint64 // 下单用户，0 表示不区分用户
	side       Side
	price      int64
	qty        int64 // 剩余数量
	level      *priceLevel
	prev, next *order
}

// priceLevel 是一个价位上的订单队列。
type priceLevel struct {
	price      int64
	total      int64 // 这个价位上所有订单的剩余数量之和
	count      int   // 订单数
	head, tail *order
}

func (l *priceLevel) pushBack(o *order) {
	o.level, o.prev, o.next = l, l.tail, nil
	if l.tail != nil {
		l.tail.next = o
	} else {
		l.head = o
	}
	l.tail = o
	l.total += o.qty
	l.count++
}

// remove 把订单从队列里摘掉，并从价位总量里减去它的剩余数量。
func (l *priceLevel) remove(o *order) {
	if o.prev != nil {
		o.prev.next = o.next
	} else {
		l.head = o.next
	}
	if o.next != nil {
		o.next.prev = o.prev
	} else {
		l.tail = o.prev
	}
	o.level, o.prev, o.next = nil, nil, nil
	l.total -= o.qty
	l.count--
}

// NewOrderBook 创建一个空的订单簿，价位用默认的数据结构（defaultLevels）。
func NewOrderBook() *OrderBook {
	return newOrderBook(defaultLevels)
}

func newOrderBook(kind levelsKind) *OrderBook {
	return &OrderBook{
		bids:   newLevels(kind, Buy),
		asks:   newLevels(kind, Sell),
		orders: make(map[uint64]*order),
		stops:  make(map[uint64]Order),
	}
}

// Place 提交一个新订单，按包注释里的规则撮合，返回这次的结果。
//
// 参数非法返回 ErrInvalidOrder；簿上已有同 ID 订单（包括没触发的止损单）返回 ErrDuplicateID；
// PostOnly 订单会立即成交时返回 ErrPostOnlyWouldTake；止损单见 ErrNoLastPrice、ErrStopWouldTrigger。
// 返回错误时订单簿不会有任何变化。
//
// 这个订单的成交可能触发止损单，触发的止损单也在这次调用里撮合完，结果放在 Result.Triggered。
func (ob *OrderBook) Place(o Order) (Result, error) {
	// 先做所有检查，全部通过才动订单簿，这样出错时簿一定保持原样。
	if err := validate(o); err != nil {
		return Result{}, err
	}
	if ob.has(o.ID) {
		return Result{}, ErrDuplicateID
	}
	if o.Type == StopLimit {
		if err := ob.addStop(o); err != nil {
			return Result{}, err
		}
		return Result{Status: Untriggered}, nil
	}
	tif := o.TIF
	if o.Type == Market {
		tif = IOC // 市价单天然是 IOC：吃不完的部分撤掉
	}
	opp := opposite(o.Side)
	if tif == PostOnly && canTake(o, ob.best(opp)) {
		return Result{}, ErrPostOnlyWouldTake
	}
	if tif == FOK {
		if avail, blocked := ob.available(o); avail < o.Qty {
			// 不够全部成交，一笔都不成交。blocked 说明是撞上了自己的挂单才不够的
			return Result{Status: Canceled, SelfTradePrevented: blocked}, nil
		}
	}

	res := ob.match(o, tif)
	if len(res.Trades) > 0 { // 只有成交才会改变最新成交价、触发止损单
		res.Triggered = ob.triggerStops(res.Trades)
	}
	return res, nil
}

// match 让 taker 按价格优先、时间优先吃对手盘，再按 tif 处理没成交完的部分。调用前所有检查都已经做完。
func (ob *OrderBook) match(o Order, tif TimeInForce) Result {
	levels := ob.levels(opposite(o.Side))
	remaining := o.Qty
	var trades []Trade
	selfTrade := false
match:
	for remaining > 0 {
		l := levels.best()
		if !canTake(o, l) {
			break // 对手盘空了，或者最优价已经超出限价
		}
		// 同一价位按先来后到逐个成交
		for remaining > 0 && l.head != nil {
			m := l.head
			if isSelfTrade(o, m) {
				selfTrade = true // 下一个要吃的是自己的挂单：停下，剩余部分在下面撤掉，m 不动
				break match
			}
			q := min(remaining, m.qty)
			trades = append(trades, Trade{
				TakerOrderID: o.ID,
				MakerOrderID: m.id,
				TakerSide:    o.Side,
				Price:        l.price, // 成交价取 maker 的挂单价
				Qty:          q,
			})
			remaining -= q
			m.qty -= q
			l.total -= q
			if m.qty == 0 {
				l.remove(m)
				delete(ob.orders, m.id)
			}
			// m 没有全部成交时留在队首，位置不变
		}
		if l.head == nil {
			levels.remove(l.price) // 这一档吃空了
		}
	}

	res := Result{FilledQty: o.Qty - remaining, Trades: trades}
	switch {
	case remaining == 0:
		res.Status = Filled
	case selfTrade: // 不管什么 TIF 都撤掉剩余部分。GTC 要是挂上去，就会和自己的挂单交叉
		res.Status, res.SelfTradePrevented = Canceled, true
	case tif == GTC || tif == PostOnly:
		ob.rest(o, remaining)
		if res.FilledQty == 0 {
			res.Status = New
		} else {
			res.Status = PartiallyFilled
		}
	default: // IOC、FOK、市价单：剩下的撤掉
		res.Status = Canceled
	}
	return res
}

// Cancel 撤掉簿上的订单或者没触发的止损单，返回它被撤掉的剩余数量（撮合服务解冻资金要用）。
// 订单不在簿上时返回 ErrOrderNotFound。
func (ob *OrderBook) Cancel(id uint64) (int64, error) {
	o, ok := ob.orders[id]
	if !ok {
		if s, ok := ob.stops[id]; ok {
			ob.removeStop(s)
			return s.Qty, nil // 止损单触发前不会有成交，剩余数量就是下单数量
		}
		return 0, ErrOrderNotFound
	}
	remaining, l := o.qty, o.level
	l.remove(o)
	delete(ob.orders, id)
	if l.head == nil {
		ob.levels(o.side).remove(l.price)
	}
	return remaining, nil
}

// BestBid 返回买一价；买盘为空时 ok 为 false。
func (ob *OrderBook) BestBid() (price int64, ok bool) {
	if l := ob.best(Buy); l != nil {
		return l.price, true
	}
	return 0, false
}

// BestAsk 返回卖一价；卖盘为空时 ok 为 false。
func (ob *OrderBook) BestAsk() (price int64, ok bool) {
	if l := ob.best(Sell); l != nil {
		return l.price, true
	}
	return 0, false
}

// Depth 返回某一边从最优价开始的最多 n 档，n <= 0 时返回全部档位。
// 买盘按价格从高到低，卖盘按价格从低到高，不会出现数量为 0 的档位。
func (ob *OrderBook) Depth(side Side, n int) []Level {
	if side != Buy && side != Sell {
		return nil
	}
	levels := ob.levels(side)
	if n <= 0 || n > levels.len() {
		n = levels.len()
	}
	out := make([]Level, 0, n)
	levels.each(func(l *priceLevel) bool {
		out = append(out, Level{Price: l.price, Qty: l.total, Orders: l.count})
		return len(out) < n
	})
	return out
}

// Level 返回某一边某个价位的汇总。价位上没有挂单时返回 Qty 为 0 的 Level。
// 撮合服务用它算出每次撮合后变化了的价位，推送增量深度。
func (ob *OrderBook) Level(side Side, price int64) Level {
	if side != Buy && side != Sell {
		return Level{Price: price}
	}
	if l := ob.levels(side).get(price); l != nil {
		return Level{Price: l.price, Qty: l.total, Orders: l.count}
	}
	return Level{Price: price}
}

// RestingOrders 按优先级导出簿上所有挂单：买盘从买一往下，卖盘从卖一往上，
// 同一价位先到的在前，数量是剩余数量。把它们按顺序 Place 进一个空订单簿，
// 就能得到一模一样的订单簿，撮合服务做快照就靠这个。
func (ob *OrderBook) RestingOrders() []Order {
	out := make([]Order, 0, len(ob.orders))
	for _, side := range []Side{Buy, Sell} {
		ob.levels(side).each(func(l *priceLevel) bool {
			for o := l.head; o != nil; o = o.next {
				out = append(out, Order{ID: o.id, UserID: o.user, Side: o.side, Type: Limit, TIF: GTC, Price: o.price, Qty: o.qty})
			}
			return true
		})
	}
	return out
}

// Len 返回簿上挂单的数量，不包括没触发的止损单。
func (ob *OrderBook) Len() int {
	return len(ob.orders)
}

// ---------- 内部实现 ----------

func validate(o Order) error {
	if (o.Side != Buy && o.Side != Sell) || o.Qty <= 0 {
		return ErrInvalidOrder
	}
	switch o.Type {
	case Market:
		return nil // 市价单忽略 Price 和 TIF
	case Limit:
		if o.Price <= 0 {
			return ErrInvalidOrder
		}
		switch o.TIF {
		case GTC, IOC, FOK, PostOnly:
			return nil
		}
	case StopLimit:
		if o.Price > 0 && o.StopPrice > 0 && o.TIF == GTC { // 触发后按 GTC 处理，不支持别的 TIF
			return nil
		}
	}
	return ErrInvalidOrder
}

// has 判断簿上有没有这个 ID 的订单，包括没触发的止损单。
func (ob *OrderBook) has(id uint64) bool {
	if _, ok := ob.orders[id]; ok {
		return true
	}
	if len(ob.stops) == 0 {
		return false // 没有止损单时省掉一次 map 查找：每个新订单都要查重，这里是热路径
	}
	_, ok := ob.stops[id]
	return ok
}

func opposite(s Side) Side {
	if s == Buy {
		return Sell
	}
	return Buy
}

// canTake 判断 taker 能不能和这个价位成交。
func canTake(o Order, l *priceLevel) bool {
	switch {
	case l == nil:
		return false
	case o.Type == Market:
		return true
	case o.Side == Buy:
		return l.price <= o.Price
	default:
		return l.price >= o.Price
	}
}

// isSelfTrade 判断 taker 和这个挂单是不是同一个用户的（规则 9）。
func isSelfTrade(o Order, m *order) bool {
	return o.UserID != 0 && o.UserID == m.user
}

// available 按撮合的顺序数对手盘上 taker 能吃到的数量，FOK 用它判断能不能全部成交。
// 数到 taker 自己的挂单就停下：撮合也会停在那里（自成交保护），后面的量其实吃不到。
// blocked 表示是不是因为撞上了自己的挂单才停下的。数够 o.Qty 就提前返回。
func (ob *OrderBook) available(o Order) (sum int64, blocked bool) {
	ob.levels(opposite(o.Side)).each(func(l *priceLevel) bool {
		if !canTake(o, l) {
			return false // 超出限价了
		}
		for m := l.head; m != nil; m = m.next {
			if isSelfTrade(o, m) {
				blocked = true
				return false
			}
			if sum += m.qty; sum >= o.Qty {
				return false // 已经够了，不用再往下数
			}
		}
		return true
	})
	return sum, blocked
}

func (ob *OrderBook) levels(side Side) levelSet {
	if side == Buy {
		return ob.bids
	}
	return ob.asks
}

func (ob *OrderBook) best(side Side) *priceLevel {
	return ob.levels(side).best()
}

func (ob *OrderBook) rest(o Order, qty int64) {
	n := &order{id: o.ID, user: o.UserID, side: o.Side, price: o.Price, qty: qty}
	ob.levels(o.Side).add(o.Price).pushBack(n)
	ob.orders[o.ID] = n
}
