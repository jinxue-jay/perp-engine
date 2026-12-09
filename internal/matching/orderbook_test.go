package matching_test

import (
	"errors"
	"fmt"
	"testing"

	. "github.com/jinxue-jay/perp-engine/internal/matching"
)

// ---------- 阶段 1：挂单、买一卖一、深度（还不涉及成交）----------

func TestStage1_EmptyBook(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		if _, ok := ob.BestBid(); ok {
			t.Error("空订单簿的 BestBid 应该返回 ok=false")
		}
		if _, ok := ob.BestAsk(); ok {
			t.Error("空订单簿的 BestAsk 应该返回 ok=false")
		}
		checkDepth(t, ob, Buy)
		checkDepth(t, ob, Sell)
	})
}

func TestStage1_LimitOrdersRest(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		checkResult(t, mustPlace(t, ob, limit(1, Buy, 100, 10)), New, 0)
		checkResult(t, mustPlace(t, ob, limit(2, Sell, 105, 5)), New, 0)
		checkBestBid(t, ob, 100)
		checkBestAsk(t, ob, 105)
		checkDepth(t, ob, Buy, lvl(100, 10, 1))
		checkDepth(t, ob, Sell, lvl(105, 5, 1))
	})
}

func TestStage1_DepthSortedAndAggregated(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Buy, 99, 7))
		mustPlace(t, ob, limit(2, Buy, 100, 10))
		mustPlace(t, ob, limit(3, Buy, 100, 5))
		mustPlace(t, ob, limit(4, Buy, 98, 1))
		mustPlace(t, ob, limit(5, Sell, 103, 2))
		mustPlace(t, ob, limit(6, Sell, 101, 4))
		mustPlace(t, ob, limit(7, Sell, 102, 6))
		mustPlace(t, ob, limit(8, Sell, 101, 1))

		// 买盘从高到低，卖盘从低到高；同一价位的数量合并，并记下订单数
		checkDepth(t, ob, Buy, lvl(100, 15, 2), lvl(99, 7, 1), lvl(98, 1, 1))
		checkDepth(t, ob, Sell, lvl(101, 5, 2), lvl(102, 6, 1), lvl(103, 2, 1))
		checkBestBid(t, ob, 100)
		checkBestAsk(t, ob, 101)
	})
}

func TestStage1_DepthLimit(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		for i, price := range []int64{97, 100, 98, 99} {
			mustPlace(t, ob, limit(uint64(i+1), Buy, price, 1))
		}
		if got, want := ob.Depth(Buy, 2), []Level{lvl(100, 1, 1), lvl(99, 1, 1)}; !equalLevels(got, want) {
			t.Errorf("Depth(Buy, 2) = %+v, want %+v", got, want)
		}
		if got := ob.Depth(Buy, 10); len(got) != 4 {
			t.Errorf("n 大于档位数时应该返回全部 4 档，实际返回 %d 档", len(got))
		}
		if got := ob.Depth(Buy, 0); len(got) != 4 {
			t.Errorf("n = 0 时应该返回全部 4 档，实际返回 %d 档", len(got))
		}
	})
}

// ---------- 阶段 2：基础成交 ----------

func TestStage2_FullMatchAtSamePrice(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 10))
		res := mustPlace(t, ob, limit(2, Buy, 100, 10))
		checkResult(t, res, Filled, 10, trade(2, 1, Buy, 100, 10))
		checkDepth(t, ob, Buy)
		checkDepth(t, ob, Sell)
	})
}

func TestStage2_TradeAtMakerPrice(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 买单出价 105，卖一是 100：按 maker 的价格 100 成交，不是 105
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 10))
		res := mustPlace(t, ob, limit(2, Buy, 105, 10))
		checkResult(t, res, Filled, 10, trade(2, 1, Buy, 100, 10))
	})
}

func TestStage2_SellTakerHitsBid(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Buy, 100, 10))
		res := mustPlace(t, ob, limit(2, Sell, 95, 10))
		checkResult(t, res, Filled, 10, trade(2, 1, Sell, 100, 10))
		checkDepth(t, ob, Buy)
		checkDepth(t, ob, Sell)
	})
}

func TestStage2_NoTradeWhenPricesDoNotCross(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Buy, 99, 10))
		res := mustPlace(t, ob, limit(2, Sell, 100, 10))
		checkResult(t, res, New, 0)
		checkBestBid(t, ob, 99)
		checkBestAsk(t, ob, 100)
	})
}

// ---------- 阶段 3：部分成交、一次吃多档 ----------

func TestStage3_TakerRemainderRests(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 4))
		res := mustPlace(t, ob, limit(2, Buy, 100, 10))
		checkResult(t, res, PartiallyFilled, 4, trade(2, 1, Buy, 100, 4))
		checkDepth(t, ob, Buy, lvl(100, 6, 1)) // 剩下的 6 挂到买盘
		checkDepth(t, ob, Sell)
	})
}

func TestStage3_MakerRemainderStays(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 10))
		res := mustPlace(t, ob, limit(2, Buy, 100, 4))
		checkResult(t, res, Filled, 4, trade(2, 1, Buy, 100, 4))
		checkDepth(t, ob, Sell, lvl(100, 6, 1))
		checkDepth(t, ob, Buy)
	})
}

func TestStage3_BuySweepsLevels(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 3))
		mustPlace(t, ob, limit(2, Sell, 101, 4))
		mustPlace(t, ob, limit(3, Sell, 102, 5))
		// 限价 101：吃掉 100 和 101 两档，102 太贵不吃，剩下的 3 挂在 101
		res := mustPlace(t, ob, limit(4, Buy, 101, 10))
		checkResult(t, res, PartiallyFilled, 7,
			trade(4, 1, Buy, 100, 3),
			trade(4, 2, Buy, 101, 4),
		)
		checkDepth(t, ob, Buy, lvl(101, 3, 1))
		checkDepth(t, ob, Sell, lvl(102, 5, 1))
	})
}

func TestStage3_SellSweepsLevels(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Buy, 100, 5))
		mustPlace(t, ob, limit(2, Buy, 99, 5))
		mustPlace(t, ob, limit(3, Buy, 98, 5))
		res := mustPlace(t, ob, limit(4, Sell, 99, 12))
		checkResult(t, res, PartiallyFilled, 10,
			trade(4, 1, Sell, 100, 5),
			trade(4, 2, Sell, 99, 5),
		)
		checkDepth(t, ob, Sell, lvl(99, 2, 1))
		checkDepth(t, ob, Buy, lvl(98, 5, 1))
	})
}

// ---------- 阶段 4：价格优先、时间优先 ----------

func TestStage4_TimePriorityWithinLevel(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 5))
		mustPlace(t, ob, limit(2, Sell, 100, 5))
		mustPlace(t, ob, limit(3, Sell, 100, 5))

		res := mustPlace(t, ob, limit(4, Buy, 100, 7))
		checkResult(t, res, Filled, 7, trade(4, 1, Buy, 100, 5), trade(4, 2, Buy, 100, 2))

		// 订单 2 部分成交后，仍然排在订单 3 前面
		res = mustPlace(t, ob, limit(5, Buy, 100, 6))
		checkResult(t, res, Filled, 6, trade(5, 2, Buy, 100, 3), trade(5, 3, Buy, 100, 3))
		checkDepth(t, ob, Sell, lvl(100, 2, 1))
	})
}

func TestStage4_PriceBeatsTime(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 101, 5)) // 先到，但价格差
		mustPlace(t, ob, limit(2, Sell, 100, 5)) // 后到，价格好
		res := mustPlace(t, ob, limit(3, Buy, 101, 5))
		checkResult(t, res, Filled, 5, trade(3, 2, Buy, 100, 5))
		checkDepth(t, ob, Sell, lvl(101, 5, 1))
	})
}

func TestStage4_NewOrderJoinsBackOfQueue(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Buy, 100, 10))
		mustPlace(t, ob, limit(2, Sell, 100, 4)) // 订单 1 成交 4，还剩 6
		mustPlace(t, ob, limit(3, Buy, 100, 10)) // 同价位新来的订单排在订单 1 后面
		res := mustPlace(t, ob, limit(4, Sell, 100, 8))
		checkResult(t, res, Filled, 8, trade(4, 1, Sell, 100, 6), trade(4, 3, Sell, 100, 2))
		checkDepth(t, ob, Buy, lvl(100, 8, 1))
	})
}

// ---------- 阶段 5：撤单 ----------

func TestStage5_CancelRestingOrder(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Buy, 100, 10))
		mustCancel(t, ob, 1, 10)
		if _, ok := ob.BestBid(); ok {
			t.Error("撤单后买盘应该为空")
		}
		checkDepth(t, ob, Buy)
	})
}

func TestStage5_CancelUnknownOrder(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		if _, err := ob.Cancel(42); !errors.Is(err, ErrOrderNotFound) {
			t.Errorf("撤一个不存在的订单：err = %v, want ErrOrderNotFound", err)
		}
	})
}

func TestStage5_CancelTwice(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 10))
		mustCancel(t, ob, 1, 10)
		if _, err := ob.Cancel(1); !errors.Is(err, ErrOrderNotFound) {
			t.Errorf("第二次撤同一个订单：err = %v, want ErrOrderNotFound", err)
		}
	})
}

func TestStage5_CancelPartiallyFilledOrder(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 10))
		mustPlace(t, ob, limit(2, Buy, 100, 4))
		mustCancel(t, ob, 1, 6) // 只能撤掉剩下的 6
		checkDepth(t, ob, Sell)
	})
}

func TestStage5_CancelFilledOrder(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 5))
		mustPlace(t, ob, limit(2, Buy, 100, 5))
		for _, id := range []uint64{1, 2} {
			if _, err := ob.Cancel(id); !errors.Is(err, ErrOrderNotFound) {
				t.Errorf("订单 %d 已经全部成交，Cancel 应该返回 ErrOrderNotFound，实际 err = %v", id, err)
			}
		}
	})
}

func TestStage5_CancelMiddleOfQueue(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 5))
		mustPlace(t, ob, limit(2, Sell, 100, 5))
		mustPlace(t, ob, limit(3, Sell, 100, 5))
		mustCancel(t, ob, 2, 5)
		checkDepth(t, ob, Sell, lvl(100, 10, 2))
		res := mustPlace(t, ob, limit(4, Buy, 100, 10))
		checkResult(t, res, Filled, 10, trade(4, 1, Buy, 100, 5), trade(4, 3, Buy, 100, 5))
	})
}

func TestStage5_CancelLastOrderRemovesLevel(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 5))
		mustPlace(t, ob, limit(2, Sell, 101, 5))
		mustCancel(t, ob, 1, 5)
		checkBestAsk(t, ob, 101)
		checkDepth(t, ob, Sell, lvl(101, 5, 1))
		// 撤空的价位不能再参与撮合
		res := mustPlace(t, ob, limit(3, Buy, 100, 5))
		checkResult(t, res, New, 0)
	})
}

// ---------- 阶段 6：IOC、FOK、Post-only、市价单 ----------

func TestStage6_IOC_CancelsRemainder(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 4))
		res := mustPlace(t, ob, withTIF(limit(2, Buy, 100, 10), IOC))
		checkResult(t, res, Canceled, 4, trade(2, 1, Buy, 100, 4))
		checkDepth(t, ob, Buy) // 剩下的 6 不能挂到簿上
		if _, err := ob.Cancel(2); !errors.Is(err, ErrOrderNotFound) {
			t.Errorf("IOC 订单不应该留在簿上：Cancel(2) err = %v, want ErrOrderNotFound", err)
		}
	})
}

func TestStage6_IOC_NoLiquidity(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 101, 5))
		res := mustPlace(t, ob, withTIF(limit(2, Buy, 100, 10), IOC))
		checkResult(t, res, Canceled, 0)
		checkDepth(t, ob, Buy)
		checkDepth(t, ob, Sell, lvl(101, 5, 1))
	})
}

func TestStage6_IOC_FullFill(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 10))
		res := mustPlace(t, ob, withTIF(limit(2, Buy, 100, 10), IOC))
		checkResult(t, res, Filled, 10, trade(2, 1, Buy, 100, 10))
	})
}

func TestStage6_FOK_FillsAcrossLevels(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 5))
		mustPlace(t, ob, limit(2, Sell, 101, 5))
		res := mustPlace(t, ob, withTIF(limit(3, Buy, 101, 10), FOK))
		checkResult(t, res, Filled, 10, trade(3, 1, Buy, 100, 5), trade(3, 2, Buy, 101, 5))
		checkDepth(t, ob, Sell)
	})
}

func TestStage6_FOK_NotEnoughLiquidity(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 5))
		mustPlace(t, ob, limit(2, Sell, 101, 5))
		res := mustPlace(t, ob, withTIF(limit(3, Buy, 101, 11), FOK))
		checkResult(t, res, Canceled, 0) // 一笔都不能成交
		checkDepth(t, ob, Sell, lvl(100, 5, 1), lvl(101, 5, 1))
		checkDepth(t, ob, Buy)
	})
}

func TestStage6_FOK_OnlyCountsLiquidityWithinLimit(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 卖盘一共 15 个，但价格不高于 101 的只有 5 个，不够 10 个
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 5))
		mustPlace(t, ob, limit(2, Sell, 102, 10))
		res := mustPlace(t, ob, withTIF(limit(3, Buy, 101, 10), FOK))
		checkResult(t, res, Canceled, 0)
		checkDepth(t, ob, Sell, lvl(100, 5, 1), lvl(102, 10, 1))
	})
}

func TestStage6_FOK_SellSide(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Buy, 100, 5))
		mustPlace(t, ob, limit(2, Buy, 99, 5))
		res := mustPlace(t, ob, withTIF(limit(3, Sell, 99, 8), FOK))
		checkResult(t, res, Filled, 8, trade(3, 1, Sell, 100, 5), trade(3, 2, Sell, 99, 3))
		checkDepth(t, ob, Buy, lvl(99, 2, 1))
	})
}

func TestStage6_PostOnly_RestsWhenNotCrossing(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 101, 5))
		res := mustPlace(t, ob, withTIF(limit(2, Buy, 100, 5), PostOnly))
		checkResult(t, res, New, 0)
		checkBestBid(t, ob, 100)
	})
}

func TestStage6_PostOnly_RejectedWhenWouldTake(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		cases := []struct {
			name    string
			resting Order
			order   Order
		}{
			{"买单价格等于卖一", limit(1, Sell, 100, 5), withTIF(limit(2, Buy, 100, 5), PostOnly)},
			{"买单价格高于卖一", limit(1, Sell, 100, 5), withTIF(limit(2, Buy, 101, 5), PostOnly)},
			{"卖单价格等于买一", limit(1, Buy, 100, 5), withTIF(limit(2, Sell, 100, 5), PostOnly)},
			{"卖单价格低于买一", limit(1, Buy, 100, 5), withTIF(limit(2, Sell, 99, 5), PostOnly)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ob := newBook()
				mustPlace(t, ob, tc.resting)
				before := snapshot(ob)
				if _, err := ob.Place(tc.order); !errors.Is(err, ErrPostOnlyWouldTake) {
					t.Errorf("err = %v, want ErrPostOnlyWouldTake", err)
				}
				checkUnchanged(t, ob, before)
			})
		}
	})
}

func TestStage6_Market_BuySweeps(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 3))
		mustPlace(t, ob, limit(2, Sell, 105, 4))
		res := mustPlace(t, ob, market(3, Buy, 5))
		checkResult(t, res, Filled, 5, trade(3, 1, Buy, 100, 3), trade(3, 2, Buy, 105, 2))
		checkDepth(t, ob, Sell, lvl(105, 2, 1))
	})
}

func TestStage6_Market_SellSweeps(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Buy, 100, 5))
		mustPlace(t, ob, limit(2, Buy, 99, 5))
		res := mustPlace(t, ob, market(3, Sell, 7))
		checkResult(t, res, Filled, 7, trade(3, 1, Sell, 100, 5), trade(3, 2, Sell, 99, 2))
		checkDepth(t, ob, Buy, lvl(99, 3, 1))
	})
}

func TestStage6_Market_NeverRests(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 3))
		res := mustPlace(t, ob, market(2, Buy, 10))
		checkResult(t, res, Canceled, 3, trade(2, 1, Buy, 100, 3))
		checkDepth(t, ob, Buy)
		checkDepth(t, ob, Sell)
	})
}

func TestStage6_Market_EmptyBook(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		res := mustPlace(t, ob, market(1, Sell, 10))
		checkResult(t, res, Canceled, 0)
		checkDepth(t, ob, Buy)
		checkDepth(t, ob, Sell)
	})
}

func TestStage6_Market_IgnoresPriceAndTIF(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 5))
		o := market(2, Buy, 5)
		o.Price = 1      // 如果被当成限价 1 的买单，就吃不到 100 的卖单
		o.TIF = PostOnly // 如果被当成 Post-only，会挂单而不是成交
		res := mustPlace(t, ob, o)
		checkResult(t, res, Filled, 5, trade(2, 1, Buy, 100, 5))
	})
}

// ---------- 阶段 7：参数校验、重复 ID ----------

func TestStage7_RejectInvalidOrders(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		cases := []struct {
			name  string
			order Order
		}{
			{"数量为 0", limit(10, Buy, 101, 0)},
			{"数量为负", limit(10, Buy, 101, -5)},
			{"限价单价格为 0", limit(10, Buy, 0, 5)},
			{"限价单价格为负", limit(10, Sell, -1, 5)},
			{"市价单数量为 0", market(10, Sell, 0)},
			{"没填方向", Order{ID: 10, Type: Limit, Price: 101, Qty: 5}},
			{"未知方向", Order{ID: 10, Side: Side(9), Type: Limit, Price: 101, Qty: 5}},
			{"没填订单类型", Order{ID: 10, Side: Buy, Price: 101, Qty: 5}},
			{"未知订单类型", Order{ID: 10, Side: Buy, Type: OrderType(9), Price: 101, Qty: 5}},
			{"未知 TIF", withTIF(limit(10, Buy, 101, 5), TimeInForce(9))},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// 簿上有买一 99、卖一 101。不少非法订单的价格能和卖一成交，
				// 如果先撮合后校验，这里就会被抓到。
				ob := newBook()
				mustPlace(t, ob, limit(1, Buy, 99, 5))
				mustPlace(t, ob, limit(2, Sell, 101, 5))
				before := snapshot(ob)
				if _, err := ob.Place(tc.order); !errors.Is(err, ErrInvalidOrder) {
					t.Errorf("err = %v, want ErrInvalidOrder", err)
				}
				checkUnchanged(t, ob, before)
			})
		}
	})
}

func TestStage7_RejectDuplicateID(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Buy, 100, 10))
		before := snapshot(ob)

		if _, err := ob.Place(limit(1, Buy, 99, 5)); !errors.Is(err, ErrDuplicateID) {
			t.Errorf("重复 ID：err = %v, want ErrDuplicateID", err)
		}
		checkUnchanged(t, ob, before)

		// 重复 ID 的订单即使能成交，也要先被拒绝
		if _, err := ob.Place(limit(1, Sell, 100, 5)); !errors.Is(err, ErrDuplicateID) {
			t.Errorf("能成交的重复 ID：err = %v, want ErrDuplicateID", err)
		}
		checkUnchanged(t, ob, before)
	})
}

// ---------- 小工具 ----------

// eachImpl 在每种价位实现（有序切片、跳表）上各跑一遍 f，newBook 创建对应实现的空订单簿。
// 换了数据结构，规格一条都不能变，所以每条规格都在两种实现上检查。
func eachImpl(t *testing.T, f func(t *testing.T, newBook func() *OrderBook)) {
	for _, impl := range LevelImpls {
		t.Run(impl.Name, func(t *testing.T) { f(t, impl.New) })
	}
}

func limit(id uint64, side Side, price, qty int64) Order {
	return Order{ID: id, Side: side, Type: Limit, TIF: GTC, Price: price, Qty: qty}
}

func withTIF(o Order, tif TimeInForce) Order {
	o.TIF = tif
	return o
}

func market(id uint64, side Side, qty int64) Order {
	return Order{ID: id, Side: side, Type: Market, Qty: qty}
}

func trade(taker, maker uint64, takerSide Side, price, qty int64) Trade {
	return Trade{TakerOrderID: taker, MakerOrderID: maker, TakerSide: takerSide, Price: price, Qty: qty}
}

func lvl(price, qty int64, orders int) Level {
	return Level{Price: price, Qty: qty, Orders: orders}
}

func mustPlace(t *testing.T, ob *OrderBook, o Order) Result {
	t.Helper()
	res, err := ob.Place(o)
	if err != nil {
		t.Fatalf("Place(%s) 返回错误：%v", fmtOrder(o), err)
	}
	return res
}

func mustCancel(t *testing.T, ob *OrderBook, id uint64, wantRemaining int64) {
	t.Helper()
	got, err := ob.Cancel(id)
	if err != nil {
		t.Fatalf("Cancel(%d) 返回错误：%v", id, err)
	}
	if got != wantRemaining {
		t.Errorf("Cancel(%d) 返回剩余数量 %d, want %d", id, got, wantRemaining)
	}
}

func checkResult(t *testing.T, got Result, wantStatus Status, wantFilled int64, wantTrades ...Trade) {
	t.Helper()
	if got.Status != wantStatus {
		t.Errorf("Status = %v, want %v", got.Status, wantStatus)
	}
	if got.FilledQty != wantFilled {
		t.Errorf("FilledQty = %d, want %d", got.FilledQty, wantFilled)
	}
	checkTrades(t, got.Trades, wantTrades)
}

func checkTrades(t *testing.T, got, want []Trade) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("成交了 %d 笔, want %d 笔\n got: %+v\nwant: %+v", len(got), len(want), got, want)
		return
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 笔成交不对\n got: %+v\nwant: %+v", i+1, got[i], want[i])
		}
	}
}

// checkDepth 检查某一边的全部档位；不传 want 表示这一边应该是空的。
func checkDepth(t *testing.T, ob *OrderBook, side Side, want ...Level) {
	t.Helper()
	if got := ob.Depth(side, 0); !equalLevels(got, want) {
		t.Errorf("%v 盘深度不对\n got: %+v\nwant: %+v", side, got, want)
	}
}

func equalLevels(a, b []Level) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func checkBestBid(t *testing.T, ob *OrderBook, want int64) {
	t.Helper()
	if got, ok := ob.BestBid(); !ok || got != want {
		t.Errorf("BestBid() = (%d, %v), want (%d, true)", got, ok, want)
	}
}

func checkBestAsk(t *testing.T, ob *OrderBook, want int64) {
	t.Helper()
	if got, ok := ob.BestAsk(); !ok || got != want {
		t.Errorf("BestAsk() = (%d, %v), want (%d, true)", got, ok, want)
	}
}

// bookState 记下两边的全部深度，用来确认某个操作没有改动订单簿。
type bookState struct{ bids, asks []Level }

func snapshot(ob *OrderBook) bookState {
	return bookState{bids: ob.Depth(Buy, 0), asks: ob.Depth(Sell, 0)}
}

func checkUnchanged(t *testing.T, ob *OrderBook, before bookState) {
	t.Helper()
	after := snapshot(ob)
	if !equalLevels(before.bids, after.bids) || !equalLevels(before.asks, after.asks) {
		t.Errorf("订单簿被改动了\nbefore: bids=%+v asks=%+v\n after: bids=%+v asks=%+v",
			before.bids, before.asks, after.bids, after.asks)
	}
}

func fmtOrder(o Order) string {
	user := ""
	if o.UserID != 0 {
		user = fmt.Sprintf(" 用户%d", o.UserID)
	}
	switch o.Type {
	case Market:
		return fmt.Sprintf("#%d%s %v Market x%d", o.ID, user, o.Side, o.Qty)
	case StopLimit:
		return fmt.Sprintf("#%d%s %v StopLimit 触发价 %d 限价 %d x%d", o.ID, user, o.Side, o.StopPrice, o.Price, o.Qty)
	}
	return fmt.Sprintf("#%d%s %v %v %v %d x%d", o.ID, user, o.Side, o.Type, o.TIF, o.Price, o.Qty)
}
