package matching

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
)

// 价位集合的规格：两种实现（有序切片、跳表）都拿一个"笨办法"的参照实现对拍——
// 参照实现是一个 map（价格 → 价位对象）加一个排好序的价格列表。几万步随机的新增、删除、删最优价位，每一步之后核对：
// 价位数、最优价位、每个价位能不能查到、从优到劣的遍历顺序，以及返回的 *priceLevel 指针不能变
// （挂单节点记着它所在价位的指针，价位要是被悄悄换成了新对象，撤单就会改错地方）。

func TestLevelSetImplementations(t *testing.T) {
	for _, kind := range []levelsKind{sliceLevels, skipListLevels} {
		for _, side := range []Side{Buy, Sell} {
			t.Run(fmt.Sprintf("%v/%v", kind, side), func(t *testing.T) {
				for seed := int64(1); seed <= 3; seed++ {
					checkLevelSet(t, kind, side, seed)
				}
			})
		}
	}
}

func checkLevelSet(t *testing.T, kind levelsKind, side Side, seed int64) {
	t.Helper()
	s := newLevels(kind, side)
	ref := make(map[int64]*priceLevel)
	var want []int64 // ref 里的价格，从优到劣
	rng := rand.New(rand.NewSource(seed))
	// 前一半步数以新增为主，价位越来越多；后一半以删除为主，最后几乎删空
	const steps = 20_000
	for step := 0; step < steps; step++ {
		price := 1 + rng.Int63n(1000)
		addPct := 70
		if step > steps/2 {
			addPct = 30
		}
		switch r := rng.Intn(100); {
		case r < addPct:
			l := s.add(price)
			if want, ok := ref[price]; ok && l != want {
				t.Fatalf("seed=%d 第 %d 步：add(%d) 应该返回已有的价位，却返回了新对象", seed, step, price)
			}
			if l == nil || l.price != price {
				t.Fatalf("seed=%d 第 %d 步：add(%d) 返回了 %+v", seed, step, price, l)
			}
			if ref[price] == nil {
				want = slices.Insert(want, refPos(want, side, price), price)
			}
			ref[price] = l
		case r < addPct+15:
			if b := s.best(); b != nil {
				price = b.price
			}
			fallthrough // 删最优价位，或者价位为空时随便删一个不存在的
		default:
			s.remove(price) // 价位可能不存在，那就什么也不做
			if ref[price] != nil {
				want = slices.Delete(want, refPos(want, side, price), refPos(want, side, price)+1)
				delete(ref, price)
			}
		}

		if s.len() != len(want) {
			t.Fatalf("seed=%d 第 %d 步：len() = %d, want %d", seed, step, s.len(), len(want))
		}
		if b := s.best(); (b == nil) != (len(want) == 0) || (b != nil && b != ref[want[0]]) {
			t.Fatalf("seed=%d 第 %d 步：best() = %+v，最优价应该是 %v", seed, step, b, want[:min(1, len(want))])
		}
		if got := s.get(price); got != ref[price] {
			t.Fatalf("seed=%d 第 %d 步：get(%d) = %p, want %p", seed, step, price, got, ref[price])
		}
		if step%100 == 0 { // 完整遍历是 O(价位数)，隔一段核对一次
			var got []int64
			s.each(func(l *priceLevel) bool {
				if l != ref[l.price] {
					t.Fatalf("seed=%d 第 %d 步：遍历到的价位 %d 不是原来的对象", seed, step, l.price)
				}
				got = append(got, l.price)
				return true
			})
			if !slices.Equal(got, want) {
				t.Fatalf("seed=%d 第 %d 步：遍历顺序不对\n got: %v\nwant: %v", seed, step, got, want)
			}
		}
	}
	// each 返回 false 就停下
	n := 0
	s.each(func(*priceLevel) bool { n++; return n < 3 })
	if want := min(3, s.len()); n != want {
		t.Errorf("each 在第 3 个价位返回 false，却访问了 %d 个", n)
	}
	if sl, ok := s.(*skipList); ok {
		if err := sl.check(); err != nil {
			t.Fatal(err)
		}
	}
}

// refPos 返回价格 p 在从优到劣排列的价格列表里的位置（不存在时是应该插入的位置）。
func refPos(prices []int64, side Side, p int64) int {
	i, _ := slices.BinarySearchFunc(prices, p, func(a, b int64) int {
		if side == Buy {
			return int(b - a) // 买盘从高到低
		}
		return int(a - b)
	})
	return i
}

// check 核对跳表的结构：每一层都严格按从优到劣排列，第 i 层的节点都在第 i-1 层上，
// 节点数和 n 一致，height 正好是最高的非空层。
func (s *skipList) check() error {
	count := 0
	for n := s.head.next[0]; n != nil; n = n.next[0] {
		count++
	}
	if count != s.n {
		return fmt.Errorf("跳表第 0 层有 %d 个节点，n = %d", count, s.n)
	}
	for i := 0; i < skipMaxHeight; i++ {
		if (i < s.height) != (s.head.next[i] != nil || i == 0) {
			return fmt.Errorf("height = %d，但第 %d 层的空/非空不对", s.height, i)
		}
		below := s.head.next[0]
		for n := s.head.next[i]; n != nil; n = n.next[i] {
			if len(n.next) <= i {
				return fmt.Errorf("价位 %d 只有 %d 层，却出现在第 %d 层", n.level.price, len(n.next), i)
			}
			if next := n.next[i]; next != nil && !s.before(n.level.price, next.level.price) {
				return fmt.Errorf("第 %d 层没有按顺序排：%d 后面是 %d", i, n.level.price, next.level.price)
			}
			for below != nil && below != n { // n 必须也在第 0 层上，并且出现的顺序一致
				below = below.next[0]
			}
			if below == nil {
				return fmt.Errorf("第 %d 层的价位 %d 不在第 0 层上", i, n.level.price)
			}
		}
	}
	return nil
}

// TestSkipListIsDeterministic：层数是随机的，但种子固定，同样的新增、删除序列必须得到一模一样的结构。
// 撮合服务靠确定性做重放恢复和主备切换，数据结构里不能藏着真正的随机。
func TestSkipListIsDeterministic(t *testing.T) {
	build := func() *skipList {
		s := newSkipList(Sell)
		rng := rand.New(rand.NewSource(9))
		for i := 0; i < 5000; i++ {
			if p := rng.Int63n(2000); rng.Intn(3) == 0 {
				s.remove(p)
			} else {
				s.add(p)
			}
		}
		return s
	}
	a, b := build(), build()
	if a.height != b.height || a.n != b.n {
		t.Fatalf("两个跳表高度或大小不同：%d/%d vs %d/%d", a.height, a.n, b.height, b.n)
	}
	for x, y := a.head.next[0], b.head.next[0]; x != nil || y != nil; x, y = x.next[0], y.next[0] {
		if x == nil || y == nil || x.level.price != y.level.price || len(x.next) != len(y.next) {
			t.Fatal("同样的操作序列得到了不同的跳表结构")
		}
	}
	// 顺便看看层数的分布：每往上一层，节点数大约是下一层的 1/4
	perLevel := make([]int, skipMaxHeight)
	for n := a.head.next[0]; n != nil; n = n.next[0] {
		for i := range n.next {
			perLevel[i]++
		}
	}
	if perLevel[1] < perLevel[0]/8 || perLevel[1] > perLevel[0]/2 {
		t.Errorf("第 1 层的节点数应该是第 0 层的 1/4 左右：%v", perLevel[:a.height])
	}
}
