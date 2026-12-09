package matching

import (
	"cmp"
	"slices"
)

// levelSet 是订单簿一边的全部价位，按"从优到劣"排列：买盘价格从高到低，卖盘价格从低到高。
// 撮合只用到下面这几个操作，所以价位用什么数据结构可以换。现在有两种实现：
//
//	sortedLevels  有序切片：最优价在末尾，取最优价、删最优价 O(1)；在中间新增、删除价位要挪动元素，
//	              O(价位数)。内存连续，价位不多、变动集中在盘口附近时很快
//	skipList      跳表（skiplist.go）：查找、新增、删除都是 O(log 价位数)，不管价位在哪；
//	              代价是每走一步都要跟一次指针，对缓存不友好
//
// NewOrderBook 用 defaultLevels。两种实现的压测对比见 bench_test.go。
type levelSet interface {
	best() *priceLevel                // 最优价位，没有价位时返回 nil
	get(price int64) *priceLevel      // 找某个价位，没有时返回 nil
	add(price int64) *priceLevel      // 找某个价位，没有就新建一个空的插进去
	remove(price int64)               // 删掉一个价位（它上面的订单都成交或者撤掉了）
	each(fn func(l *priceLevel) bool) // 从最优价开始依次访问每个价位，fn 返回 false 就停下
	len() int                         // 价位数
}

// levelsKind 是价位用的数据结构。
type levelsKind int8

const (
	sliceLevels    levelsKind = iota // 有序切片（sortedLevels）
	skipListLevels                   // 跳表（skipList）
)

// defaultLevels 是 NewOrderBook 用的价位实现：跳表。
//
// 压测（bench_test.go）：价位只有几十、一两百个时两者差不多，有序切片略快（墙钟快 1%–3%）；
// 价位有几万个、变动集中在盘口附近时跳表快 4%–7%；价位有几万个、新挂单和撤单散在整本订单簿里时，
// 有序切片每次新增、删除价位都要挪动上万个元素，跳表快 2.3–2.6 倍，p99 延迟也低好几倍。
// 平时差不多、最坏情况好得多，所以默认用跳表。
const defaultLevels = skipListLevels

func (k levelsKind) String() string {
	if k == skipListLevels {
		return "skiplist"
	}
	return "slice"
}

func newLevels(kind levelsKind, side Side) levelSet {
	if kind == skipListLevels {
		return newSkipList(side)
	}
	return &sortedLevels{side: side}
}

// sortedLevels 用有序切片存价位，最优价放在切片末尾：取最优价、删最优价（撮合吃空一档，最常见）都是 O(1)；
// 新增或删除中间的价位要二分查找、再挪动它后面的元素，是 O(价位数)。
// 真实行情里活跃价位集中在最优价附近，挪动的元素很少，连续内存对 CPU 缓存也友好。
type sortedLevels struct {
	side   Side
	levels []*priceLevel // 从最差到最优：买盘价格从低到高，卖盘价格从高到低
}

func (s *sortedLevels) best() *priceLevel {
	if n := len(s.levels); n > 0 {
		return s.levels[n-1]
	}
	return nil
}

// find 二分查找价位，返回下标和价位是否存在；不存在时下标是应该插入的位置。
func (s *sortedLevels) find(price int64) (int, bool) {
	if s.side == Buy {
		return slices.BinarySearchFunc(s.levels, price, func(l *priceLevel, p int64) int { return cmp.Compare(l.price, p) })
	}
	return slices.BinarySearchFunc(s.levels, price, func(l *priceLevel, p int64) int { return cmp.Compare(p, l.price) })
}

func (s *sortedLevels) get(price int64) *priceLevel {
	if i, ok := s.find(price); ok {
		return s.levels[i]
	}
	return nil
}

func (s *sortedLevels) add(price int64) *priceLevel {
	i, ok := s.find(price)
	if !ok {
		s.levels = slices.Insert(s.levels, i, &priceLevel{price: price})
	}
	return s.levels[i]
}

func (s *sortedLevels) remove(price int64) {
	if n := len(s.levels); n > 0 && s.levels[n-1].price == price { // 删最优价位：不用查找，O(1)
		s.levels[n-1] = nil // 让 GC 能回收
		s.levels = s.levels[:n-1]
		return
	}
	if i, ok := s.find(price); ok {
		s.levels = slices.Delete(s.levels, i, i+1)
	}
}

func (s *sortedLevels) each(fn func(l *priceLevel) bool) {
	for i := len(s.levels) - 1; i >= 0; i-- {
		if !fn(s.levels[i]) {
			return
		}
	}
}

func (s *sortedLevels) len() int { return len(s.levels) }
