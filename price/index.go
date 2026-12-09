package price

import (
	"fmt"
	"slices"

	"github.com/jinxue-jay/perp-engine/fixed"
)

// 指数价格的参数，来自设计.md 第 6 节。
const (
	StaleAfter   int64 = 10_000    // 报价超过 10 秒（10,000 毫秒）没更新，就不用了
	MaxDeviation int64 = 5_000_000 // 偏离中位数超过 5%（单位 1e-8），就不用了
	MinSources         = 2         // 过滤以后剩下的来源少于 2 个，这次不更新指数
)

// Quote 是一个现货交易所的最新报价。
type Quote struct {
	Source string // 来源名，比如 "binance"；只用来显示
	Price  int64  // 价格，单位是这个交易对的 tick（调用方先把现货价格换算好）
	Weight int64  // 权重，只看相对大小，比如 40、30、30。用小整数：Σ 价格×权重 超出 int64 会 panic
	Time   int64  // 报价的时间，毫秒
}

// Verdict 是一个来源在一次指数计算里的结局。
type Verdict int

const (
	Kept    Verdict = iota // 通过了过滤，参与加权平均
	Invalid                // 价格或权重 ≤ 0：数据有问题
	Stale                  // 超过 10 秒没更新
	Outlier                // 偏离中位数超过 5%
)

func (v Verdict) String() string {
	switch v {
	case Kept:
		return "保留"
	case Invalid:
		return "无效"
	case Stale:
		return "过期"
	case Outlier:
		return "偏离"
	}
	return fmt.Sprintf("Verdict(%d)", int(v))
}

// SourceResult 是一个来源的过滤结果。
type SourceResult struct {
	Quote
	Verdict   Verdict
	Deviation int64 // 偏离中位数多少，1e-8，向上取整。无效、过期的来源不参与中位数，这里是 0
}

// IndexResult 是一次指数计算的结果。
type IndexResult struct {
	Price   int64          // 指数价格，tick；OK 为 false 时是 0
	OK      bool           // false：剩下的来源少于 2 个，这次不更新，沿用上一次的指数
	Sources []SourceResult // 每个来源的结局，顺序和输入一样
}

// Index 计算指数价格。now 是现在的时间（毫秒）。
//
//  1. 丢掉无效的（价格或权重 ≤ 0）和过期的（now − Time > 10 秒）。正好 10 秒的留下；
//     时间戳比 now 还晚的（来源的时钟快了一点）算新鲜的。
//  2. 剩下的价格取中位数，不看权重。奇数个取中间那个；偶数个取中间两个的平均，可能是半个 tick，不取整。
//  3. 偏离 = |价格 − 中位数| ÷ 中位数，超过 5% 的丢掉；正好 5% 的留下。
//  4. 剩下少于 2 个：OK = false，这次不更新。只剩 1 个时没法知道它对不对，宁可不更新。
//  5. 剩下的按权重加权平均：Σ(价格×权重) ÷ Σ权重，四舍五入到 tick（正好一半时向上）。
//
// 中位数不看权重：它只用来找出离谱的报价，基准应该是"多数来源怎么说"，不能让一个权重大的来源说了算。
// 先丢过期的再取中位数：停更的来源报的是旧价格，不能拿来当基准。
func Index(quotes []Quote, now int64) IndexResult {
	res := IndexResult{Sources: make([]SourceResult, len(quotes))}
	var fresh []int64 // 新鲜的价格，算中位数用
	for i, q := range quotes {
		r := SourceResult{Quote: q, Verdict: Kept}
		switch {
		case q.Price <= 0 || q.Weight <= 0:
			r.Verdict = Invalid
		case now-q.Time > StaleAfter:
			r.Verdict = Stale
		default:
			fresh = append(fresh, q.Price)
		}
		res.Sources[i] = r
	}
	if len(fresh) == 0 {
		return res
	}

	// 偶数个来源时中位数可能有半个 tick。为了不取整，用中位数的两倍 m2 来算：
	//   偏离 = |价格 − 中位数| ÷ 中位数 = |2×价格 − m2| ÷ m2
	m2 := twiceMedian(fresh)
	var sum, weights int64
	kept := 0
	for i := range res.Sources {
		r := &res.Sources[i]
		if r.Verdict != Kept {
			continue
		}
		// 偏离率向上取整：哪怕只比 5% 多一点点，取整以后也大于 5%，和精确比较的结果一样。
		// 向下取整就不行：价格的 tick 数很大时，5.000000001% 会被取成正好 5%，该丢的没丢。
		r.Deviation = fixed.MulDiv(abs(2*r.Price-m2), fixed.RateScale, m2, fixed.Ceil)
		if r.Deviation > MaxDeviation {
			r.Verdict = Outlier
			continue
		}
		kept++
		sum = add(sum, fixed.Mul(r.Price, r.Weight))
		weights = add(weights, r.Weight)
	}
	if kept < MinSources {
		return res
	}
	res.Price = fixed.Div(sum, weights, fixed.Round)
	res.OK = true
	return res
}

// twiceMedian 返回 prices 的中位数的两倍，prices 不能为空。
// 奇数个时是中间那个的两倍；偶数个时是中间两个之和：中位数是它们的平均，可能有半个 tick，乘 2 就还是整数。
func twiceMedian(prices []int64) int64 {
	s := slices.Clone(prices)
	slices.Sort(s)
	mid := len(s) / 2
	if len(s)%2 == 1 {
		return 2 * s[mid]
	}
	return s[mid-1] + s[mid]
}
