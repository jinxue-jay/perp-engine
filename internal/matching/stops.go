package matching

import (
	"slices"
	"sort"
)

// 止损限价单（规则 10）。
//
// 没触发的止损单不在价位里，所以不参与撮合、深度里也看不到。它们按"触发顺序"倒着放在两个切片里，
// 最先触发的在末尾（和价位切片"最优价在末尾"的约定一样）：
//
//	buyStops   触发价从高到低，末尾是触发价最低的——价格往上涨，最先穿过它
//	sellStops  触发价从低到高，末尾是触发价最高的——价格往下跌，最先穿过它
//
// 触发价相同的，先下单的离末尾更近。这样每一笔成交之后只要看两个切片的末尾，就知道有没有止损单被触发，
// 是 O(1)；下单、撤单要二分查找再挪动元素，是 O(止损单数)。
//
// 因为下单时就要求"还没满足触发条件"，并且每笔成交后都会把满足条件的全部触发，所以任何时候
// 没触发的买入止损单的触发价都高于最新成交价，卖出止损单的都低于最新成交价（撮合服务的对账会检查这一点）。

// LastPrice 返回最新成交价；还没有成交过时 ok 为 false。
func (ob *OrderBook) LastPrice() (price int64, ok bool) {
	return ob.lastPrice, ob.lastPrice > 0
}

// SetLastPrice 只用于从快照恢复：先设置最新成交价，再把 StopOrders 导出的止损单按顺序 Place 回去。
func (ob *OrderBook) SetLastPrice(price int64) {
	ob.lastPrice = price
}

// StopOrders 按触发顺序导出所有没触发的止损单：先是买入止损（触发价从低到高），再是卖出止损（触发价从高到低），
// 触发价相同的先下单的在前。SetLastPrice 之后把它们按顺序 Place 进订单簿，就能得到一模一样的止损单。
func (ob *OrderBook) StopOrders() []Order {
	out := make([]Order, 0, len(ob.stops))
	for _, stops := range [][]Order{ob.buyStops, ob.sellStops} {
		for i := len(stops) - 1; i >= 0; i-- {
			out = append(out, stops[i])
		}
	}
	return out
}

func (ob *OrderBook) stopsOf(side Side) *[]Order {
	if side == Buy {
		return &ob.buyStops
	}
	return &ob.sellStops
}

// stopPos 返回触发价为 stop 的止损单在切片里应该插入的位置：排在所有比它晚触发的后面、
// 和它触发价相同的前面（离末尾更远，触发得更晚）。触发价相同的止损单从这个位置开始往后排。
func stopPos(stops []Order, side Side, stop int64) int {
	return sort.Search(len(stops), func(i int) bool {
		if side == Buy {
			return stops[i].StopPrice <= stop // 买入止损切片是降序的
		}
		return stops[i].StopPrice >= stop // 卖出止损切片是升序的
	})
}

// addStop 检查止损单能不能接受，能就放进去。
func (ob *OrderBook) addStop(o Order) error {
	last, ok := ob.LastPrice()
	switch {
	case !ok:
		return ErrNoLastPrice
	case o.StopTriggered(last):
		return ErrStopWouldTrigger
	}
	stops := ob.stopsOf(o.Side)
	*stops = slices.Insert(*stops, stopPos(*stops, o.Side, o.StopPrice), o)
	ob.stops[o.ID] = o
	return nil
}

func (ob *OrderBook) removeStop(o Order) {
	stops := ob.stopsOf(o.Side)
	for i := stopPos(*stops, o.Side, o.StopPrice); i < len(*stops); i++ {
		if (*stops)[i].ID == o.ID {
			*stops = slices.Delete(*stops, i, i+1)
			delete(ob.stops, o.ID)
			return
		}
	}
	panic("matching: 止损单索引和止损单列表对不上")
}

// afterTrades 按成交的先后更新最新成交价。每更新一次，就把因此满足条件的止损单按触发顺序追加到 queue，
// 并从止损单列表里删掉。
func (ob *OrderBook) afterTrades(trades []Trade, queue []Order) []Order {
	if len(ob.stops) == 0 { // 没有止损单（最常见的情况）：记下最后一笔成交价就够了
		if n := len(trades); n > 0 {
			ob.lastPrice = trades[n-1].Price
		}
		return queue
	}
	for _, tr := range trades {
		ob.lastPrice = tr.Price
		for _, stops := range []*[]Order{&ob.buyStops, &ob.sellStops} {
			for n := len(*stops); n > 0 && (*stops)[n-1].StopTriggered(tr.Price); n-- {
				s := (*stops)[n-1]
				*stops = (*stops)[:n-1]
				delete(ob.stops, s.ID)
				queue = append(queue, s)
			}
		}
	}
	return queue
}

// triggerStops 处理一个订单的成交引发的止损单触发：触发的止损单排队，依次作为 GTC 限价单撮合；
// 它们自己的成交又可能触发新的止损单，追加到队尾（级联）。每个止损单被触发时就从列表里删掉了，
// 不会再被触发第二次，所以这个循环最多执行"止损单个数"次，一定会停。
func (ob *OrderBook) triggerStops(trades []Trade) []Triggered {
	queue := ob.afterTrades(trades, nil)
	var out []Triggered
	for i := 0; i < len(queue); i++ {
		s := queue[i]
		o := s
		o.Type, o.TIF, o.StopPrice = Limit, GTC, 0
		r := ob.match(o, GTC)
		queue = ob.afterTrades(r.Trades, queue)
		out = append(out, Triggered{Order: s, Result: r})
	}
	return out
}
