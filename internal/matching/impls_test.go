package matching_test

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	. "github.com/jinxue-jay/perp-engine/internal/matching"
)

// TestImplsAgree 让两种价位实现处理同一串随机操作，每一步的返回值都必须一模一样，
// 隔一段再核对整本深度、止损单和最新成交价。
//
// 和阶段 8 的随机测试互补：那边价格只在 90–110 之间（二十来个价位），重在用影子账本核对撮合规则；
// 这边大部分挂单散在离中间价两万档以内，价位有好几千个，跳表会长到好几层，
// 还会频繁在中间插入、删除价位——有序切片和跳表最容易写出差别的地方。
func TestImplsAgree(t *testing.T) {
	for seed := int64(1); seed <= 3; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			agree(t, seed, 30_000)
		})
	}
}

func agree(t *testing.T, seed int64, steps int) {
	const mid = 1_000_000
	rng := rand.New(rand.NewSource(seed))
	books := make([]*OrderBook, len(LevelImpls))
	for i, impl := range LevelImpls {
		books[i] = impl.New()
	}
	last := int64(mid)
	var nextID uint64
	maxLevels := 0
	for step := 1; step <= steps; step++ {
		if rng.Intn(4) == 0 && nextID > 0 { // 撤单：随便挑一个 ID，可能已经不在了
			id := 1 + uint64(rng.Int63n(int64(nextID)))
			q0, e0 := books[0].Cancel(id)
			for i := 1; i < len(books); i++ {
				if q, e := books[i].Cancel(id); q != q0 || e != e0 {
					t.Fatalf("第 %d 步 Cancel(%d)：%s 返回 (%d, %v)，%s 返回 (%d, %v)",
						step, id, LevelImpls[0].Name, q0, e0, LevelImpls[i].Name, q, e)
				}
			}
		} else {
			nextID++
			o := agreeOrder(rng, nextID, mid, last)
			r0, e0 := books[0].Place(o)
			for i := 1; i < len(books); i++ {
				if r, e := books[i].Place(o); e != e0 || !reflect.DeepEqual(r, r0) {
					t.Fatalf("第 %d 步 Place(%s)：\n%s 返回 %+v %v\n%s 返回 %+v %v",
						step, fmtOrder(o), LevelImpls[0].Name, r0, e0, LevelImpls[i].Name, r, e)
				}
			}
			if p, ok := books[0].LastPrice(); ok {
				last = p
			}
		}
		if step%100 == 0 {
			for i := 1; i < len(books); i++ {
				checkSameBook(t, books[0], books[i])
			}
			maxLevels = max(maxLevels, len(books[0].Depth(Buy, 0))+len(books[0].Depth(Sell, 0)))
		}
	}
	if maxLevels < 3000 {
		t.Errorf("最多只有 %d 个价位，没测到价位很多的情况", maxLevels)
	}
}

// agreeOrder 生成一个随机订单：七成是挂在离中间价很远的被动单（价位越来越多），
// 其余是在中间价附近吃单的限价单、市价单、IOC/FOK/Post-only，以及最新成交价附近的止损单。
func agreeOrder(rng *rand.Rand, id uint64, mid, last int64) Order {
	side := Buy
	if rng.Intn(2) == 0 {
		side = Sell
	}
	sign := int64(-1) // 买单在中间价下面，卖单在上面
	if side == Sell {
		sign = 1
	}
	user := uint64(1 + rng.Intn(5))
	qty := 1 + rng.Int63n(50)
	switch r := rng.Intn(100); {
	case r < 70:
		return by(user, limit(id, side, mid+sign*(1+rng.Int63n(20_000)), qty))
	case r < 80:
		tifs := []TimeInForce{GTC, IOC, FOK, PostOnly}
		return by(user, withTIF(limit(id, side, mid-sign*rng.Int63n(50), qty), tifs[rng.Intn(len(tifs))]))
	case r < 90:
		return by(user, market(id, side, qty))
	default:
		stopPrice := last - sign*(1+rng.Int63n(50)) // 买入止损在最新价上面，卖出止损在下面
		return by(user, stop(id, side, stopPrice, stopPrice-sign*rng.Int63n(20), qty))
	}
}
