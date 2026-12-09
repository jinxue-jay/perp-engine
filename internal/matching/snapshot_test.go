package matching_test

import (
	"errors"
	"math/rand"
	"reflect"
	"testing"

	. "github.com/jinxue-jay/perp-engine/internal/matching"
)

// ---------- 撮合服务要用的辅助方法：Level、RestingOrders、Len ----------

func TestLevel(t *testing.T) {
	eachImpl(t, func(t *testing.T, newBook func() *OrderBook) {
		ob := newBook()
		mustPlace(t, ob, limit(1, Buy, 100, 10))
		mustPlace(t, ob, limit(2, Buy, 100, 5))
		mustPlace(t, ob, limit(3, Sell, 105, 7))

		if got, want := ob.Level(Buy, 100), lvl(100, 15, 2); got != want {
			t.Errorf("Level(Buy, 100) = %+v, want %+v", got, want)
		}
		if got, want := ob.Level(Sell, 105), lvl(105, 7, 1); got != want {
			t.Errorf("Level(Sell, 105) = %+v, want %+v", got, want)
		}
		// 没有挂单的价位返回数量 0；买盘的价位在卖盘上查不到
		for _, q := range []struct {
			side  Side
			price int64
		}{{Buy, 99}, {Sell, 100}, {Buy, 105}} {
			if got, want := ob.Level(q.side, q.price), lvl(q.price, 0, 0); got != want {
				t.Errorf("Level(%v, %d) = %+v, want %+v", q.side, q.price, got, want)
			}
		}
		if got := ob.Len(); got != 3 {
			t.Errorf("Len() = %d, want 3", got)
		}
	})
}

// TestRestingOrdersRoundTrip 随机操作一段时间后导出挂单、止损单和最新成交价，重建一个新订单簿，
// 再对两个簿执行同样的后续操作，结果必须完全一样（包括触发了哪些止损单），说明价格和时间优先级、
// 挂单的用户（自成交保护要用）、止损单的触发顺序都保住了。
// 两种价位实现两两组合都试一遍：用有序切片导出、用跳表重建也一样，快照的格式和数据结构无关。
func TestRestingOrdersRoundTrip(t *testing.T) {
	for _, from := range LevelImpls {
		for _, to := range LevelImpls {
			t.Run(from.Name+"->"+to.Name, func(t *testing.T) {
				roundTrip(t, from.New, to.New)
			})
		}
	}
}

func roundTrip(t *testing.T, newOriginal, newRestored func() *OrderBook) {
	rng := rand.New(rand.NewSource(7))
	var nextID uint64
	randomOrder := func() Order {
		nextID++
		side := Buy
		if rng.Intn(2) == 0 {
			side = Sell
		}
		user := uint64(1 + rng.Intn(3))
		switch rng.Intn(10) {
		case 0:
			return by(user, market(nextID, side, 1+rng.Int63n(30)))
		case 1, 2:
			p := 90 + rng.Int63n(21)
			return by(user, stop(nextID, side, p, p, 1+rng.Int63n(20)))
		}
		return by(user, limit(nextID, side, 90+rng.Int63n(21), 1+rng.Int63n(20)))
	}
	// 止损单可能因为还没有成交价、或者下单就会触发被拒绝，其他错误都不应该出现
	place := func(ob *OrderBook, o Order) (Result, error) {
		res, err := ob.Place(o)
		if err != nil && !errors.Is(err, ErrNoLastPrice) && !errors.Is(err, ErrStopWouldTrigger) {
			t.Fatalf("Place(%s)：%v", fmtOrder(o), err)
		}
		return res, err
	}

	original := newOriginal()
	for i := 0; i < 3000; i++ {
		if rng.Intn(5) == 0 && nextID > 0 {
			_, _ = original.Cancel(1 + uint64(rng.Int63n(int64(nextID))))
			continue
		}
		place(original, randomOrder())
	}
	if len(original.StopOrders()) == 0 {
		t.Fatal("准备阶段应该留下一些没触发的止损单")
	}

	restored := newRestored()
	for _, o := range original.RestingOrders() {
		if res, err := restored.Place(o); err != nil || res.Status != New {
			t.Fatalf("重建时挂单 %+v 应该原样挂上，实际 status=%v err=%v", o, res.Status, err)
		}
	}
	if p, ok := original.LastPrice(); ok {
		restored.SetLastPrice(p)
	}
	for _, o := range original.StopOrders() {
		if res, err := restored.Place(o); err != nil || res.Status != Untriggered {
			t.Fatalf("重建时止损单 %+v 应该原样放回去，实际 status=%v err=%v", o, res.Status, err)
		}
	}
	if original.Len() != restored.Len() {
		t.Fatalf("挂单数不一致：原来 %d，重建后 %d", original.Len(), restored.Len())
	}
	checkSameBook(t, original, restored)

	// 后续操作在两个簿上的结果必须一模一样
	for i := 0; i < 2000; i++ {
		o := randomOrder()
		r1, err1 := place(original, o)
		r2, err2 := place(restored, o)
		if err1 != err2 || !reflect.DeepEqual(r1, r2) {
			t.Fatalf("第 %d 个后续订单 %s 结果不一致：\n原来 %+v %v\n重建 %+v %v", i, fmtOrder(o), r1, err1, r2, err2)
		}
	}
	checkSameBook(t, original, restored)
}

func checkSameBook(t *testing.T, a, b *OrderBook) {
	t.Helper()
	for _, side := range []Side{Buy, Sell} {
		if da, db := a.Depth(side, 0), b.Depth(side, 0); !equalLevels(da, db) {
			t.Fatalf("%v 盘深度不一致\n原来: %+v\n重建: %+v", side, da, db)
		}
	}
	if sa, sb := a.StopOrders(), b.StopOrders(); !reflect.DeepEqual(sa, sb) {
		t.Fatalf("没触发的止损单不一致\n原来: %+v\n重建: %+v", sa, sb)
	}
	pa, _ := a.LastPrice()
	if pb, _ := b.LastPrice(); pa != pb {
		t.Fatalf("最新成交价不一致：原来 %d，重建 %d", pa, pb)
	}
}
