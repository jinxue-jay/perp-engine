package matching

// skipList 用跳表存一边的价位。
//
// 最底层（第 0 层）是所有价位按"从优到劣"串起来的有序链表；往上每一层都是下面一层的"快速通道"：
// 每个节点以 1/4 的概率多长一层，所以每层的节点数平均是下一层的 1/4。查找从最高层出发往右走，
// 下一个节点越过目标了就下降一层，平均 O(log 价位数) 步找到；新增、删除先查找，再改每一层的指针。
//
//	第 2 层  head ──────────────────────► 105 ─────────────────────► nil
//	第 1 层  head ────────► 102 ────────► 105 ────────► 107 ───────► nil
//	第 0 层  head ─► 101 ─► 102 ─► 103 ─► 105 ─► 106 ─► 107 ─► 110 ─► nil   （卖盘：价格从低到高）
//
// 最优价位就是第 0 层的第一个节点，取它是 O(1)；删掉它（撮合吃空一档，最常见）也不用查找，
// 因为它在自己的每一层上都是第一个，前驱都是 head。
//
// 每个节点长几层是随机的，但随机数来自固定种子的伪随机数生成器：同样的新增、删除序列一定得到
// 同样的结构，撮合服务的确定性不受影响。再说撮合结果只取决于有哪些价位、谁排前面，不取决于跳表长什么样：
// 从快照恢复出来的跳表结构和原来的不一样（插入的顺序不同），但撮合结果完全一样。
type skipList struct {
	side   Side
	head   skipNode                 // 哨兵节点，不存价位：head.next[i] 是第 i 层的第一个节点
	height int                      // 现在用到了几层，至少 1
	n      int                      // 价位数
	rng    uint64                   // 伪随机数生成器（xorshift64）的状态
	prev   [skipMaxHeight]*skipNode // seek 记下的每一层的前驱，新增、删除时用；放在这里，免得每次都分配
}

type skipNode struct {
	level  priceLevel
	next   []*skipNode  // next[i] 是第 i 层的下一个节点，长度就是这个节点的层数
	inline [2]*skipNode // 15/16 的节点不超过 2 层，next 直接用这块空间，省掉一次内存分配
}

const (
	skipMaxHeight = 12                 // 最多 12 层：每层 1/4，几百万个价位也够用
	skipSeed      = 0x9E3779B97F4A7C15 // 固定的随机数种子
)

func newSkipList(side Side) *skipList {
	s := &skipList{side: side, height: 1, rng: skipSeed}
	s.head.next = make([]*skipNode, skipMaxHeight)
	return s
}

// before 判断价格 a 是否排在 b 前面，也就是更优：买盘价格高的在前，卖盘价格低的在前。
func (s *skipList) before(a, b int64) bool {
	if s.side == Buy {
		return a > b
	}
	return a < b
}

// seek 从最高层往下找，把每一层上"最后一个排在 price 前面的节点"记到 s.prev，
// 返回第 0 层上紧跟在它后面的节点：如果 price 这个价位存在，返回的就是它。
func (s *skipList) seek(price int64) *skipNode {
	x := &s.head
	for i := s.height - 1; i >= 0; i-- {
		for x.next[i] != nil && s.before(x.next[i].level.price, price) {
			x = x.next[i]
		}
		s.prev[i] = x
	}
	return x.next[0]
}

func (s *skipList) best() *priceLevel {
	if n := s.head.next[0]; n != nil {
		return &n.level
	}
	return nil
}

func (s *skipList) get(price int64) *priceLevel {
	if n := s.seek(price); n != nil && n.level.price == price {
		return &n.level
	}
	return nil
}

func (s *skipList) add(price int64) *priceLevel {
	if n := s.seek(price); n != nil && n.level.price == price {
		return &n.level
	}
	h := s.randomHeight()
	for s.height < h { // 新节点比现有的都高：多出来的那几层，前驱是 head
		s.prev[s.height] = &s.head
		s.height++
	}
	n := &skipNode{level: priceLevel{price: price}}
	if h <= len(n.inline) {
		n.next = n.inline[:h]
	} else {
		n.next = make([]*skipNode, h)
	}
	for i := range n.next { // 在每一层上插到前驱后面
		n.next[i] = s.prev[i].next[i]
		s.prev[i].next[i] = n
	}
	s.n++
	return &n.level
}

func (s *skipList) remove(price int64) {
	if n := s.head.next[0]; n != nil && n.level.price == price {
		copy(s.head.next, n.next) // 删最优价位：它在每一层都排第一，把 head 的指针跳过它就行
	} else {
		if n = s.seek(price); n == nil || n.level.price != price {
			return
		}
		for i, next := range n.next {
			s.prev[i].next[i] = next
		}
	}
	for s.height > 1 && s.head.next[s.height-1] == nil { // 最高的几层空了就降下来
		s.height--
	}
	s.n--
}

func (s *skipList) each(fn func(l *priceLevel) bool) {
	for n := s.head.next[0]; n != nil; n = n.next[0] {
		if !fn(&n.level) {
			return
		}
	}
}

func (s *skipList) len() int { return s.n }

// randomHeight 随机决定新节点长几层：从 1 层开始，每多长一层的概率是 1/4。
// 用 xorshift64 生成伪随机数，种子固定，所以同样的操作序列得到同样的层数。
func (s *skipList) randomHeight() int {
	s.rng ^= s.rng << 13
	s.rng ^= s.rng >> 7
	s.rng ^= s.rng << 17
	h, x := 1, s.rng
	for h < skipMaxHeight && x&3 == 0 { // 最低两位都是 0 的概率是 1/4
		h++
		x >>= 2
	}
	return h
}
