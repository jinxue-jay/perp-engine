package matching_test

import (
	"errors"
	"testing"

	. "github.com/jinxue-jay/perp-engine/internal/matching"
)

// ---------- 止损限价单（Stop-Limit，规则 10）----------
//
// 止损单带触发价 StopPrice 和限价 Price。买单在最新成交价 ≥ 触发价时触发，卖单在 ≤ 触发价时触发；
// 触发后作为 GTC 限价单进入撮合。没触发时不在订单簿上：不参与撮合，深度里也看不到。

func stop(id uint64, side Side, stopPrice, price, qty int64) Order {
	return Order{ID: id, Side: side, Type: StopLimit, StopPrice: stopPrice, Price: price, Qty: qty}
}

// withLastPrice 先让 bob 和 carol 以 price 成交 1 个，确定最新成交价，簿上不留挂单。
// 用到的订单 ID 是 9001、9002。
func withLastPrice(t *testing.T, ob *OrderBook, price int64) {
	t.Helper()
	mustPlace(t, ob, by(bob, limit(9001, Sell, price, 1)))
	mustPlace(t, ob, by(carol, limit(9002, Buy, price, 1)))
	if p, ok := ob.LastPrice(); !ok || p != price {
		t.Fatalf("LastPrice() = (%d, %v), want (%d, true)", p, ok, price)
	}
}

// triggeredIDs 返回这次 Place 依次触发的止损单 ID。
func triggeredIDs(res Result) []uint64 {
	var ids []uint64
	for _, tr := range res.Triggered {
		ids = append(ids, tr.Order.ID)
	}
	return ids
}

func checkTriggered(t *testing.T, res Result, want ...uint64) {
	t.Helper()
	got := triggeredIDs(res)
	if len(got) != len(want) {
		t.Fatalf("触发了止损单 %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("触发顺序 %v, want %v", got, want)
		}
	}
}

func checkStops(t *testing.T, ob *OrderBook, wantIDs ...uint64) {
	t.Helper()
	var got []uint64
	for _, o := range ob.StopOrders() {
		got = append(got, o.ID)
	}
	if len(got) != len(wantIDs) {
		t.Fatalf("没触发的止损单 %v, want %v", got, wantIDs)
	}
	for i := range wantIDs {
		if got[i] != wantIDs[i] {
			t.Fatalf("没触发的止损单（按触发顺序）%v, want %v", got, wantIDs)
		}
	}
}

func TestStop_LastPrice(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		if _, ok := ob.LastPrice(); ok {
			t.Error("还没有成交时 LastPrice 应该返回 ok=false")
		}
		mustPlace(t, ob, limit(1, Sell, 100, 5))
		mustPlace(t, ob, limit(2, Sell, 101, 5))
		mustPlace(t, ob, limit(3, Buy, 101, 7)) // 先成交 100，再成交 101：最新成交价是最后一笔的
		if p, ok := ob.LastPrice(); !ok || p != 101 {
			t.Errorf("LastPrice() = (%d, %v), want (101, true)", p, ok)
		}
	})
}

func TestStop_RejectedWithoutLastPrice(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 还没有任何成交，无从判断"已经涨到 / 跌到触发价了没有"，直接拒绝
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 5))
		if _, err := ob.Place(stop(2, Buy, 105, 106, 5)); !errors.Is(err, ErrNoLastPrice) {
			t.Errorf("err = %v, want ErrNoLastPrice", err)
		}
		checkStops(t, ob)
	})
}

func TestStop_RejectedIfWouldTriggerImmediately(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		cases := []struct {
			name  string
			order Order
		}{
			{"买单触发价低于最新成交价", stop(1, Buy, 99, 101, 5)},
			{"买单触发价等于最新成交价", stop(1, Buy, 100, 101, 5)},
			{"卖单触发价高于最新成交价", stop(1, Sell, 101, 99, 5)},
			{"卖单触发价等于最新成交价", stop(1, Sell, 100, 99, 5)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ob := newBook()
				withLastPrice(t, ob, 100)
				if _, err := ob.Place(tc.order); !errors.Is(err, ErrStopWouldTrigger) {
					t.Errorf("err = %v, want ErrStopWouldTrigger", err)
				}
				checkStops(t, ob)
			})
		}
	})
}

func TestStop_RejectInvalid(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		cases := []struct {
			name  string
			order Order
		}{
			{"触发价为 0", stop(1, Buy, 0, 105, 5)},
			{"触发价为负", stop(1, Sell, -1, 95, 5)},
			{"限价为 0", stop(1, Buy, 105, 0, 5)},
			{"数量为 0", stop(1, Buy, 105, 106, 0)},
			{"只支持 GTC", withTIF(stop(1, Buy, 105, 106, 5), IOC)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ob := newBook()
				withLastPrice(t, ob, 100)
				if _, err := ob.Place(tc.order); !errors.Is(err, ErrInvalidOrder) {
					t.Errorf("err = %v, want ErrInvalidOrder", err)
				}
			})
		}
		t.Run("ID 和没触发的止损单重复", func(t *testing.T) {
			ob := newBook()
			withLastPrice(t, ob, 100)
			mustPlace(t, ob, stop(1, Buy, 105, 106, 5))
			for _, o := range []Order{stop(1, Sell, 95, 94, 5), limit(1, Buy, 90, 5)} {
				if _, err := ob.Place(o); !errors.Is(err, ErrDuplicateID) {
					t.Errorf("Place(%s) err = %v, want ErrDuplicateID", fmtOrder(o), err)
				}
			}
		})
	})
}

func TestStop_WaitsOffTheBook(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		withLastPrice(t, ob, 100)
		res := mustPlace(t, ob, stop(1, Buy, 105, 106, 5))
		checkResult(t, res, Untriggered, 0)
		mustPlace(t, ob, stop(2, Sell, 95, 94, 5))

		// 深度、买一卖一、挂单数里都没有它们，也不参与撮合
		checkDepth(t, ob, Buy)
		checkDepth(t, ob, Sell)
		if ob.Len() != 0 {
			t.Errorf("Len() = %d, want 0：没触发的止损单不算挂单", ob.Len())
		}
		res = mustPlace(t, ob, market(3, Sell, 5))
		checkResult(t, res, Canceled, 0)
		checkStops(t, ob, 1, 2)
	})
}

func TestStop_BuyTriggersAtStopPrice(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		withLastPrice(t, ob, 100)
		mustPlace(t, ob, by(alice, stop(1, Buy, 105, 106, 5)))
		mustPlace(t, ob, by(bob, limit(2, Sell, 104, 1)))
		mustPlace(t, ob, by(bob, limit(3, Sell, 105, 1)))
		mustPlace(t, ob, by(bob, limit(4, Sell, 106, 10)))

		// 104 成交还没到触发价
		res := mustPlace(t, ob, by(carol, limit(5, Buy, 104, 1)))
		checkTriggered(t, res)
		// 105 成交：最新成交价 ≥ 触发价，止损单作为限价 106 的买单进入撮合，吃掉 106 的 5 个
		res = mustPlace(t, ob, by(carol, limit(6, Buy, 105, 1)))
		checkResult(t, res, Filled, 1, trade(6, 3, Buy, 105, 1))
		checkTriggered(t, res, 1)
		tr := res.Triggered[0]
		if tr.Order != by(alice, stop(1, Buy, 105, 106, 5)) {
			t.Errorf("Triggered.Order 应该是下单时的止损单：%+v", tr.Order)
		}
		checkResult(t, tr.Result, Filled, 5, trade(1, 4, Buy, 106, 5))
		checkStops(t, ob)
		checkDepth(t, ob, Sell, lvl(106, 5, 1))
		if p, _ := ob.LastPrice(); p != 106 {
			t.Errorf("触发的订单也会成交，最新成交价应该是 106，实际 %d", p)
		}
	})
}

func TestStop_SellTriggersAtStopPrice(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		withLastPrice(t, ob, 100)
		mustPlace(t, ob, by(alice, stop(1, Sell, 95, 94, 5)))
		mustPlace(t, ob, by(bob, limit(2, Buy, 95, 2)))
		// 卖到 95：最新成交价 ≤ 触发价，止损卖单以限价 94 进入撮合，吃掉 95 剩下的 1 个，剩余 4 个挂在 94
		res := mustPlace(t, ob, by(carol, market(3, Sell, 1)))
		checkTriggered(t, res, 1)
		checkResult(t, res.Triggered[0].Result, PartiallyFilled, 1, trade(1, 2, Sell, 95, 1))
		checkDepth(t, ob, Sell, lvl(94, 4, 1))
		checkDepth(t, ob, Buy)
		mustCancel(t, ob, 1, 4) // 触发以后就是普通挂单，撤单返回剩余数量
	})
}

func TestStop_TriggeredOrderJoinsBackOfQueue(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 触发后的订单按触发的时刻排队，排在同价位已有挂单的后面，不按下单时间
		ob := newBook()
		withLastPrice(t, ob, 100)
		mustPlace(t, ob, by(alice, stop(1, Buy, 101, 99, 5))) // 触发后挂在 99（限价低于触发价是允许的）
		mustPlace(t, ob, by(bob, limit(2, Buy, 99, 5)))       // 比止损单晚下，但先挂在 99
		mustPlace(t, ob, by(bob, limit(3, Sell, 101, 1)))
		res := mustPlace(t, ob, by(carol, limit(4, Buy, 101, 1)))
		checkTriggered(t, res, 1)
		checkResult(t, res.Triggered[0].Result, New, 0)
		checkDepth(t, ob, Buy, lvl(99, 10, 2))
		res = mustPlace(t, ob, by(carol, limit(5, Sell, 99, 6)))
		checkResult(t, res, Filled, 6, trade(5, 2, Sell, 99, 5), trade(5, 1, Sell, 99, 1))
	})
}

func TestStop_Cancel(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		withLastPrice(t, ob, 100)
		mustPlace(t, ob, stop(1, Buy, 105, 106, 5))
		mustCancel(t, ob, 1, 5)
		if _, err := ob.Cancel(1); !errors.Is(err, ErrOrderNotFound) {
			t.Errorf("第二次撤：err = %v, want ErrOrderNotFound", err)
		}
		// 撤掉以后，价格到了也不会再触发
		mustPlace(t, ob, by(bob, limit(2, Sell, 105, 1)))
		res := mustPlace(t, ob, by(carol, limit(3, Buy, 105, 1)))
		checkTriggered(t, res)
	})
}

func TestStop_OrderWithinOneTrade(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 同一笔成交触发多个止损单：买单按触发价从低到高（涨的时候先穿过的先触发），触发价相同按下单先后
		ob := newBook()
		withLastPrice(t, ob, 100)
		mustPlace(t, ob, stop(1, Buy, 103, 200, 1))
		mustPlace(t, ob, stop(2, Buy, 102, 200, 1))
		mustPlace(t, ob, stop(3, Buy, 103, 200, 1))
		mustPlace(t, ob, stop(4, Buy, 101, 200, 1))
		mustPlace(t, ob, stop(5, Buy, 104, 200, 1)) // 成交价只到 103，这个不触发
		checkStops(t, ob, 4, 2, 1, 3, 5)
		mustPlace(t, ob, by(bob, limit(6, Sell, 103, 1)))
		res := mustPlace(t, ob, by(carol, limit(7, Buy, 103, 1)))
		checkTriggered(t, res, 4, 2, 1, 3)
		checkStops(t, ob, 5)

		// 卖单反过来：按触发价从高到低
		ob = newBook()
		withLastPrice(t, ob, 100)
		mustPlace(t, ob, stop(1, Sell, 97, 1, 1))
		mustPlace(t, ob, stop(2, Sell, 98, 1, 1))
		mustPlace(t, ob, stop(3, Sell, 97, 1, 1))
		mustPlace(t, ob, stop(4, Sell, 99, 1, 1))
		checkStops(t, ob, 4, 2, 1, 3)
		mustPlace(t, ob, by(bob, limit(5, Buy, 97, 1)))
		res = mustPlace(t, ob, by(carol, limit(6, Sell, 97, 1)))
		checkTriggered(t, res, 4, 2, 1, 3)
	})
}

func TestStop_OrderAcrossTradesOfOneTaker(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 一个 taker 吃了好几档：每一笔成交都会更新最新成交价、检查止损单，触发顺序就是成交顺序。
		// 最新价 100，卖盘 99、101、103。买单先在 99 成交（跌到 99，触发卖出止损 99），
		// 再在 101、103 成交（触发买入止损 101、102）。只看最后的成交价 103 的话，卖出止损会被漏掉。
		ob := newBook()
		withLastPrice(t, ob, 100)
		mustPlace(t, ob, stop(1, Buy, 102, 1000, 1))
		mustPlace(t, ob, stop(2, Sell, 99, 1, 1))
		mustPlace(t, ob, stop(3, Buy, 101, 1000, 1))
		mustPlace(t, ob, by(bob, limit(4, Sell, 99, 1)))
		mustPlace(t, ob, by(bob, limit(5, Sell, 101, 1)))
		mustPlace(t, ob, by(bob, limit(6, Sell, 103, 1)))
		res := mustPlace(t, ob, by(carol, limit(7, Buy, 103, 3)))
		checkResult(t, res, Filled, 3, trade(7, 4, Buy, 99, 1), trade(7, 5, Buy, 101, 1), trade(7, 6, Buy, 103, 1))
		checkTriggered(t, res, 2, 3, 1)
	})
}

func TestStop_Cascade(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 触发的止损单自己的成交又触发别的止损单（级联）：新触发的排到队尾，等前面触发的撮合完再撮合。
		//
		// 最新价 100。卖盘 101 × 1、102 × 1、103 × 1。
		// 订单 5 在 101 成交 → 触发止损 1（触发价 101），排队；
		// 止损 1 在 102 成交 → 触发止损 2（触发价 102）；
		// 止损 2 在 103 成交 → 触发止损 3（触发价 103）；
		// 止损 3 没有对手盘了，挂在自己的限价 104 上。
		ob := newBook()
		withLastPrice(t, ob, 100)
		mustPlace(t, ob, by(alice, stop(1, Buy, 101, 104, 1)))
		mustPlace(t, ob, by(alice, stop(2, Buy, 102, 104, 1)))
		mustPlace(t, ob, by(alice, stop(3, Buy, 103, 104, 1)))
		for i, p := range []int64{101, 102, 103} {
			mustPlace(t, ob, by(bob, limit(uint64(10+i), Sell, p, 1)))
		}
		res := mustPlace(t, ob, by(carol, limit(5, Buy, 101, 1)))
		checkResult(t, res, Filled, 1, trade(5, 10, Buy, 101, 1))
		checkTriggered(t, res, 1, 2, 3)
		checkResult(t, res.Triggered[0].Result, Filled, 1, trade(1, 11, Buy, 102, 1))
		checkResult(t, res.Triggered[1].Result, Filled, 1, trade(2, 12, Buy, 103, 1))
		checkResult(t, res.Triggered[2].Result, New, 0)
		for _, tr := range res.Triggered {
			if tr.Result.Triggered != nil {
				t.Errorf("级联触发的止损单应该平铺在外层，不嵌套：%+v", tr.Result.Triggered)
			}
		}
		checkDepth(t, ob, Buy, lvl(104, 1, 1))
		checkDepth(t, ob, Sell)
		checkStops(t, ob)
	})
}

func TestStop_CascadeIsFinite(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 两边都铺满止损单，让一次成交引发一长串级联：每个止损单只会触发一次（触发时就从止损单里删掉），
		// 所以循环一定会停，触发次数不会超过止损单的个数
		ob := newBook()
		withLastPrice(t, ob, 1000)
		id := uint64(1)
		for p := int64(1001); p <= 1100; p++ {
			mustPlace(t, ob, by(alice, stop(id, Buy, p, p+1, 1)))       // 触发后正好吃掉下面 bob 在 p+1 的卖单
			mustPlace(t, ob, by(bob, limit(id+1, Sell, p+1, 1)))        // 卖盘 1002..1101
			mustPlace(t, ob, by(carol, stop(id+2, Sell, 2000-p, 1, 1))) // 卖出止损，价格涨上去不会触发
			id += 3
		}
		mustPlace(t, ob, by(bob, limit(id, Sell, 1001, 1)))
		res := mustPlace(t, ob, by(carol, limit(id+1, Buy, 1001, 1)))
		if n := len(res.Triggered); n != 100 {
			t.Fatalf("应该依次触发 100 个买入止损单，实际 %d 个", n)
		}
		if p, _ := ob.LastPrice(); p != 1101 {
			t.Errorf("最新成交价应该一路涨到 1101，实际 %d", p)
		}
		if n := len(ob.StopOrders()); n != 100 {
			t.Errorf("卖出止损单都不该触发，应该还剩 100 个，实际 %d", n)
		}
	})
}

func TestStop_TriggeredOrderSelfTrade(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 触发后就是普通的 GTC 限价单：要和自己的挂单成交时，同样按自成交保护撤掉
		ob := newBook()
		withLastPrice(t, ob, 100)
		mustPlace(t, ob, by(alice, stop(1, Buy, 101, 102, 5)))
		mustPlace(t, ob, by(bob, limit(2, Sell, 101, 1)))
		mustPlace(t, ob, by(alice, limit(3, Sell, 102, 5)))
		res := mustPlace(t, ob, by(carol, limit(4, Buy, 101, 1)))
		checkTriggered(t, res, 1)
		checkResult(t, res.Triggered[0].Result, Canceled, 0)
		checkSelfTrade(t, res.Triggered[0].Result, true)
		checkDepth(t, ob, Sell, lvl(102, 5, 1))
		checkDepth(t, ob, Buy)
	})
}

func TestStop_NoTradeNoTrigger(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 只有成交才会触发：挂单、撤单、被拒绝的订单都不会
		ob := newBook()
		withLastPrice(t, ob, 100)
		mustPlace(t, ob, stop(1, Buy, 101, 102, 5))
		res := mustPlace(t, ob, limit(2, Buy, 101, 5)) // 买一 101，但没有成交
		checkTriggered(t, res)
		mustCancel(t, ob, 2, 5)
		checkStops(t, ob, 1)
	})
}
