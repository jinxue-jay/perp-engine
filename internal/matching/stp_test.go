package matching_test

import (
	"errors"
	"testing"

	. "github.com/jinxue-jay/perp-engine/internal/matching"
)

// ---------- 自成交保护（STP，规则 9）----------
//
// taker 将要和同一个用户的挂单成交时，停止撮合，撤掉 taker 的剩余部分：
// 在这之前已经和别人成交的部分保留，簿上那个 maker 原样不动。
// UserID 为 0 表示不区分用户（阶段 1–8 的测试都是这样），不做自成交检查。

const (
	alice uint64 = 1
	bob   uint64 = 2
	carol uint64 = 3
)

// by 把订单标成某个用户下的。
func by(user uint64, o Order) Order {
	o.UserID = user
	return o
}

func checkSelfTrade(t *testing.T, res Result, want bool) {
	t.Helper()
	if res.SelfTradePrevented != want {
		t.Errorf("SelfTradePrevented = %v, want %v", res.SelfTradePrevented, want)
	}
}

// TestSTP_EachOrderType 是 STP 对每种订单的规格。卖盘上 alice 自己的卖单夹在 bob 的两个卖单中间，
// alice 再下一个买单：
//
//	卖盘  102 × 5（bob）
//	      101 × 3（alice）  ← 自己的挂单
//	      100 × 2（bob）
func TestSTP_EachOrderType(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		cases := []struct {
			name       string
			order      Order
			wantErr    error
			wantStatus Status
			wantFilled int64
			wantSTP    bool
			wantTrades []Trade
			wantBids   []Level
		}{
			{
				name:  "限价 GTC：吃完 bob 的 2 个，撞上自己的挂单，剩下的撤掉，不挂单",
				order: by(alice, limit(4, Buy, 102, 10)), wantStatus: Canceled, wantFilled: 2, wantSTP: true,
				wantTrades: []Trade{trade(4, 1, Buy, 100, 2)},
			},
			{
				name:  "IOC：和 GTC 一样",
				order: by(alice, withTIF(limit(4, Buy, 102, 10), IOC)), wantStatus: Canceled, wantFilled: 2, wantSTP: true,
				wantTrades: []Trade{trade(4, 1, Buy, 100, 2)},
			},
			{
				name:  "市价单：和 GTC 一样",
				order: by(alice, market(4, Buy, 10)), wantStatus: Canceled, wantFilled: 2, wantSTP: true,
				wantTrades: []Trade{trade(4, 1, Buy, 100, 2)},
			},
			{
				// 自己的挂单像一堵墙：只数排在它前面的 2 个，不够 10 个，一笔都不成交
				name:  "FOK：自己挂单前面的量不够，整单撤销",
				order: by(alice, withTIF(limit(4, Buy, 102, 10), FOK)), wantStatus: Canceled, wantFilled: 0, wantSTP: true,
			},
			{
				name:  "FOK：自己挂单前面的量够了，全部成交，碰不到自己的挂单",
				order: by(alice, withTIF(limit(4, Buy, 102, 2), FOK)), wantStatus: Filled, wantFilled: 2, wantSTP: false,
				wantTrades: []Trade{trade(4, 1, Buy, 100, 2)},
			},
			{
				name:  "Post-only：会吃单就整单拒绝，不管对手是谁，所以走不到自成交",
				order: by(alice, withTIF(limit(4, Buy, 102, 10), PostOnly)), wantErr: ErrPostOnlyWouldTake,
			},
			{
				name:  "Post-only：不会吃单就照常挂单",
				order: by(alice, withTIF(limit(4, Buy, 99, 10), PostOnly)), wantStatus: New, wantFilled: 0, wantSTP: false,
				wantBids: []Level{lvl(99, 10, 1)},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ob := newBook()
				mustPlace(t, ob, by(bob, limit(1, Sell, 100, 2)))
				mustPlace(t, ob, by(alice, limit(2, Sell, 101, 3)))
				mustPlace(t, ob, by(bob, limit(3, Sell, 102, 5)))

				res, err := ob.Place(tc.order)
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("err = %v, want %v", err, tc.wantErr)
					}
					checkDepth(t, ob, Sell, lvl(100, 2, 1), lvl(101, 3, 1), lvl(102, 5, 1))
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				checkResult(t, res, tc.wantStatus, tc.wantFilled, tc.wantTrades...)
				checkSelfTrade(t, res, tc.wantSTP)

				// 不管哪种订单，alice 自己的卖单和它后面 bob 的卖单都原样不动
				wantAsks := []Level{lvl(101, 3, 1), lvl(102, 5, 1)}
				if tc.wantFilled == 0 {
					wantAsks = append([]Level{lvl(100, 2, 1)}, wantAsks...)
				}
				checkDepth(t, ob, Sell, wantAsks...)
				checkDepth(t, ob, Buy, tc.wantBids...)
			})
		}
	})
}

func TestSTP_TakerOwnOrderFirst(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 对手盘最优价就是自己的挂单：一笔都不成交，整单撤销，自己的挂单不动
		ob := newBook()
		mustPlace(t, ob, by(alice, limit(1, Sell, 100, 5)))
		res := mustPlace(t, ob, by(alice, limit(2, Buy, 100, 5)))
		checkResult(t, res, Canceled, 0)
		checkSelfTrade(t, res, true)
		checkDepth(t, ob, Sell, lvl(100, 5, 1))
		checkDepth(t, ob, Buy)
		if _, err := ob.Cancel(2); !errors.Is(err, ErrOrderNotFound) {
			t.Errorf("被自成交保护撤掉的订单不应该留在簿上：Cancel(2) err = %v", err)
		}
		mustCancel(t, ob, 1, 5) // maker 还是完整的 5 个
	})
}

func TestSTP_SellTaker(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 卖单吃买盘时同样适用：买一 100 是 bob 的，买二 99 是 alice 自己的
		ob := newBook()
		mustPlace(t, ob, by(bob, limit(1, Buy, 100, 4)))
		mustPlace(t, ob, by(alice, limit(2, Buy, 99, 4)))
		mustPlace(t, ob, by(bob, limit(3, Buy, 98, 4)))
		res := mustPlace(t, ob, by(alice, market(4, Sell, 10)))
		checkResult(t, res, Canceled, 4, trade(4, 1, Sell, 100, 4))
		checkSelfTrade(t, res, true)
		checkDepth(t, ob, Buy, lvl(99, 4, 1), lvl(98, 4, 1))
	})
}

func TestSTP_OwnOrderInMiddleOfLevel(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 同一价位上 bob、alice、carol 依次排队：alice 的买单吃完 bob 就停下，排在自己后面的 carol 也吃不到
		ob := newBook()
		mustPlace(t, ob, by(bob, limit(1, Sell, 100, 3)))
		mustPlace(t, ob, by(alice, limit(2, Sell, 100, 3)))
		mustPlace(t, ob, by(carol, limit(3, Sell, 100, 3)))
		res := mustPlace(t, ob, by(alice, limit(4, Buy, 100, 9)))
		checkResult(t, res, Canceled, 3, trade(4, 1, Buy, 100, 3))
		checkSelfTrade(t, res, true)
		checkDepth(t, ob, Sell, lvl(100, 6, 2))
		checkDepth(t, ob, Buy)
	})
}

func TestSTP_OwnOrderBeyondLimitIsNotSelfTrade(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 自己的卖单在 102，超出了买单的限价 101，本来就吃不到，不算自成交：剩余部分照常挂单
		ob := newBook()
		mustPlace(t, ob, by(bob, limit(1, Sell, 100, 5)))
		mustPlace(t, ob, by(alice, limit(2, Sell, 102, 5)))
		res := mustPlace(t, ob, by(alice, limit(3, Buy, 101, 8)))
		checkResult(t, res, PartiallyFilled, 5, trade(3, 1, Buy, 100, 5))
		checkSelfTrade(t, res, false)
		checkDepth(t, ob, Buy, lvl(101, 3, 1))
		checkDepth(t, ob, Sell, lvl(102, 5, 1))
	})
}

func TestSTP_FOK(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		t.Run("同一价位上自己的挂单后面还有量，也只数到自己的挂单为止", func(t *testing.T) {
			ob := newBook()
			mustPlace(t, ob, by(bob, limit(1, Sell, 100, 5)))
			mustPlace(t, ob, by(alice, limit(2, Sell, 100, 5)))
			mustPlace(t, ob, by(carol, limit(3, Sell, 100, 5)))
			// 别人的量一共 10 个，但撮合吃完 bob 的 5 个就会撞上自己的挂单，所以只能算 5 个
			res := mustPlace(t, ob, by(alice, withTIF(limit(4, Buy, 100, 10), FOK)))
			checkResult(t, res, Canceled, 0)
			checkSelfTrade(t, res, true)
			checkDepth(t, ob, Sell, lvl(100, 15, 3))
		})
		t.Run("量不够、但不是因为自己的挂单：普通的 FOK 撤销", func(t *testing.T) {
			ob := newBook()
			mustPlace(t, ob, by(bob, limit(1, Sell, 100, 3)))
			mustPlace(t, ob, by(alice, limit(2, Sell, 102, 5))) // 超出限价，数不到这里
			res := mustPlace(t, ob, by(alice, withTIF(limit(3, Buy, 101, 5), FOK)))
			checkResult(t, res, Canceled, 0)
			checkSelfTrade(t, res, false)
		})
		t.Run("卖单 FOK", func(t *testing.T) {
			ob := newBook()
			mustPlace(t, ob, by(bob, limit(1, Buy, 100, 5)))
			mustPlace(t, ob, by(alice, limit(2, Buy, 99, 5)))
			res := mustPlace(t, ob, by(alice, withTIF(limit(3, Sell, 99, 5), FOK)))
			checkResult(t, res, Filled, 5, trade(3, 1, Sell, 100, 5))
			checkSelfTrade(t, res, false)
			checkDepth(t, ob, Buy, lvl(99, 5, 1))
		})
	})
}

func TestSTP_AnonymousOrdersAlwaysTrade(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// UserID 为 0 的订单之间不做自成交检查；有用户的订单和匿名订单之间也照常成交
		ob := newBook()
		mustPlace(t, ob, limit(1, Sell, 100, 5))
		res := mustPlace(t, ob, limit(2, Buy, 100, 3))
		checkResult(t, res, Filled, 3, trade(2, 1, Buy, 100, 3))
		res = mustPlace(t, ob, by(alice, limit(3, Buy, 100, 2)))
		checkResult(t, res, Filled, 2, trade(3, 1, Buy, 100, 2))
		checkSelfTrade(t, res, false)
	})
}

func TestSTP_RestingOrdersKeepUserID(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		// 快照靠 RestingOrders 重建订单簿，用户 ID 丢了自成交保护就失效了
		ob := newBook()
		mustPlace(t, ob, by(alice, limit(1, Buy, 99, 5)))
		mustPlace(t, ob, by(bob, limit(2, Sell, 101, 5)))
		got := ob.RestingOrders()
		if len(got) != 2 || got[0].UserID != alice || got[1].UserID != bob {
			t.Fatalf("RestingOrders 没有带上用户 ID：%+v", got)
		}
	})
}
