package price_test

import (
	"testing"

	"github.com/jinxue-jay/perp-engine/price"
)

// ---------- 指数价格（设计.md 第 6 节）----------
//
// 规则：丢掉超过 10 秒没更新的；以中位数为基准，丢掉偏离超过 5% 的；剩下少于 2 个时这次不更新；
// 剩下的按权重加权平均，四舍五入到 tick。

// 规格里的例子：50,010、49,990、53,000，权重相同。53,000 偏离中位数 50,010 达 5.98%，丢掉；
// 剩下两个平均，指数 = 50,000.0。
func TestIndex_SpecExample(t *testing.T) {
	res := price.Index([]price.Quote{
		quote("a", "50,010", 1, 0),
		quote("b", "49,990", 1, 0),
		quote("c", "53,000", 1, 0),
	}, t0)
	wantIndex(t, res, "50,000", price.Kept, price.Kept, price.Outlier)

	// 偏离 = |53,000 − 50,010| ÷ 50,010 = 5.97880…%，向上取整到 1e-8
	if got, want := res.Sources[2].Deviation, pct("5.978805"); got != want {
		t.Errorf("53,000 的偏离 = %s，应该是 %s", fmtPct(got), fmtPct(want))
	}
	if got := res.Sources[0].Deviation; got != 0 {
		t.Errorf("中位数自己的偏离应该是 0，实际 %s", fmtPct(got))
	}
}

func TestIndex_NoSources(t *testing.T) {
	wantNoUpdate(t, price.Index(nil, t0))
}

func TestIndex_AllStale(t *testing.T) {
	res := price.Index([]price.Quote{
		quote("a", "50,000", 1, 10_001),
		quote("b", "50,010", 1, 60_000),
		quote("c", "49,990", 1, 3_600_000),
	}, t0)
	wantNoUpdate(t, res, price.Stale, price.Stale, price.Stale)
}

// "超过 10 秒"才算过期：正好 10 秒的还能用。时间戳比现在还晚的（来源的时钟快了一点）当作新鲜的。
func TestIndex_StaleBoundary(t *testing.T) {
	res := price.Index([]price.Quote{
		quote("正好 10 秒", "50,000", 1, 10_000),
		quote("10 秒零 1 毫秒", "60,000", 1, 10_001),
		quote("时间戳在未来", "50,010", 1, -500),
	}, t0)
	wantIndex(t, res, "50,005", price.Kept, price.Stale, price.Kept)
}

// 只剩 1 个来源：不知道它对不对，宁可不更新，沿用上一次的指数。它自己通过了过滤，结局还是"保留"。
func TestIndex_OnlyOneLeft(t *testing.T) {
	res := price.Index([]price.Quote{
		quote("a", "50,000", 1, 0),
		quote("b", "50,010", 1, 15_000),
		quote("c", "49,990", 1, 15_000),
	}, t0)
	wantNoUpdate(t, res, price.Kept, price.Stale, price.Stale)
}

// 两个来源差得太多：中位数是两者的平均 53,000，两个都偏离 5.66%，都丢掉。分不清谁对，这次不更新。
func TestIndex_TwoSourcesDisagree(t *testing.T) {
	res := price.Index([]price.Quote{
		quote("a", "50,000", 1, 0),
		quote("b", "56,000", 1, 0),
	}, t0)
	wantNoUpdate(t, res, price.Outlier, price.Outlier)
}

// 偶数个来源时，中位数是中间两个的平均。这里中间两个是 50,000 和 51,000，中位数 50,500：
// 47,500 偏离 5.94%、53,250 偏离 5.45%，都丢掉，指数 = (50,000 + 51,000) ÷ 2 = 50,500.0。
//
// 换别的取法结果都不一样：用中间偏下的 50,000 当中位数，47,500 正好偏离 5%，留下来，指数是 49,500.0；
// 用中间偏上的 51,000，留下的是 53,250，指数是 51,416.7。
func TestIndex_EvenCountMedian(t *testing.T) {
	res := price.Index([]price.Quote{
		quote("a", "51,000", 1, 0),
		quote("b", "47,500", 1, 0),
		quote("c", "53,250", 1, 0),
		quote("d", "50,000", 1, 0),
	}, t0)
	wantIndex(t, res, "50,500", price.Kept, price.Outlier, price.Outlier, price.Kept)
}

// 正好偏离 5% 的留下（"超过"才丢），再多一个 tick 就丢。
func TestIndex_DeviationBoundary(t *testing.T) {
	cases := []struct {
		name, third, want string
		verdict           price.Verdict
	}{
		{"高 5%，正好", "52,500", "50,833.3", price.Kept}, // (50,000×2 + 52,500) ÷ 3 = 50,833.33
		{"高 5% 多一个 tick", "52,500.1", "50,000", price.Outlier},
		{"低 5%，正好", "47,500", "49,166.7", price.Kept}, // (50,000×2 + 47,500) ÷ 3 = 49,166.67
		{"低 5% 多一个 tick", "47,499.9", "50,000", price.Outlier},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := price.Index([]price.Quote{
				quote("a", "50,000", 1, 0),
				quote("b", "50,000", 1, 0),
				quote("c", c.third, 1, 0),
			}, t0)
			wantIndex(t, res, c.want, price.Kept, price.Kept, c.verdict)
		})
	}
}

// 价格的 tick 数很大时（比如 tick 很小的币），偏离可能只比 5% 多不到 1e-8。
// 偏离率向上取整，才能和精确比较的结果一致；向下取整会把它算成正好 5%，该丢的没丢。
func TestIndex_DeviationJustOver5Percent(t *testing.T) {
	m := int64(300_000_001)
	res := price.Index([]price.Quote{
		{Source: "a", Price: m, Weight: 1, Time: t0},
		{Source: "b", Price: m, Weight: 1, Time: t0},
		{Source: "c", Price: m + 15_000_001, Weight: 1, Time: t0}, // 正好 5% 是多 15,000,000.05 个 tick
	}, t0)
	if !res.OK || res.Price != m {
		t.Errorf("指数 = %d（OK=%v），应该是 %d", res.Price, res.OK, m)
	}
	wantVerdicts(t, res, price.Kept, price.Kept, price.Outlier)
}

// 加权平均：Σ(价格×权重) ÷ Σ权重，四舍五入到 tick，正好一半时向上。
func TestIndex_Weights(t *testing.T) {
	cases := []struct {
		name string
		p1   string
		w1   int64
		p2   string
		w2   int64
		want string
	}{
		{"权重 3 : 1", "50,000", 3, "50,100", 1, "50,025"},
		{"权重 1 : 3", "50,000", 1, "50,100", 3, "50,075"},
		{"权重只看比例", "50,000", 30, "50,100", 10, "50,025"},
		{"正好半个 tick：向上", "50,000", 1, "50,000.1", 1, "50,000.1"},  // 精确值 50,000.05
		{"三分之一个 tick：舍掉", "50,000", 2, "50,000.1", 1, "50,000"},   // 精确值 50,000.033…
		{"三分之二个 tick：进位", "50,000", 1, "50,000.1", 2, "50,000.1"}, // 精确值 50,000.066…
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := price.Index([]price.Quote{
				quote("a", c.p1, c.w1, 0),
				quote("b", c.p2, c.w2, 0),
			}, t0)
			wantIndex(t, res, c.want, price.Kept, price.Kept)
		})
	}
}

// 中位数只看来源个数，不看权重：权重很大的来源报了离谱的价格，照样被丢掉。
// （按权重取中位数的话，基准就是 60,000，另外两个反而成了"偏离"。）
func TestIndex_MedianIgnoresWeights(t *testing.T) {
	res := price.Index([]price.Quote{
		quote("a", "50,000", 1, 0),
		quote("b", "50,010", 1, 0),
		quote("大权重", "60,000", 100, 0),
	}, t0)
	wantIndex(t, res, "50,005", price.Kept, price.Kept, price.Outlier)
}

// 先丢过期的，再算中位数：过期的报价不能影响基准。
// 如果三个过期的 40,000 也参与中位数，中位数就是 40,000，两个新鲜的报价反而成了"偏离"。
func TestIndex_StaleExcludedFromMedian(t *testing.T) {
	res := price.Index([]price.Quote{
		quote("a", "50,000", 1, 0),
		quote("b", "50,010", 1, 0),
		quote("c", "40,000", 1, 11_000),
		quote("d", "40,000", 1, 11_000),
		quote("e", "40,000", 1, 11_000),
	}, t0)
	wantIndex(t, res, "50,005", price.Kept, price.Kept, price.Stale, price.Stale, price.Stale)
}

// 价格或权重 ≤ 0 是数据有问题，直接丢掉，也不参与中位数。
// （两个坏价格如果参与中位数，中位数会被拉到 25,000 左右，两个好报价反而被丢掉。）
func TestIndex_InvalidQuotes(t *testing.T) {
	res := price.Index([]price.Quote{
		quote("价格是 0", "0", 1, 0),
		quote("价格是负数", "-1", 1, 0),
		quote("a", "50,000", 1, 0),
		quote("权重是 0", "50,000", 0, 0),
		quote("权重是负数", "50,000", -5, 0),
		quote("b", "50,010", 1, 0),
	}, t0)
	wantIndex(t, res, "50,005",
		price.Invalid, price.Invalid, price.Kept, price.Invalid, price.Invalid, price.Kept)
}

// 权重用小整数（比如百分比）。Σ 价格×权重 超出 int64 说明参数超出了设计范围，panic，不能悄悄回绕出一个错的指数。
func TestIndex_PanicsOnOverflow(t *testing.T) {
	mustPanic(t, "Σ 价格×权重 超出 int64", func() {
		price.Index([]price.Quote{
			{Source: "a", Price: 1_000_000_000, Weight: 5_000_000_000, Time: t0},
			{Source: "b", Price: 1_000_000_000, Weight: 5_000_000_000, Time: t0},
		}, t0)
	})
}

// 结果里的来源顺序和输入一样，报价原样带回来，方便调用方打印。
func TestIndex_SourcesKeepInputOrder(t *testing.T) {
	in := []price.Quote{
		quote("c", "53,000", 1, 0),
		quote("a", "50,010", 2, 0),
		quote("b", "49,990", 3, 20_000),
	}
	res := price.Index(in, t0)
	for i, s := range res.Sources {
		if s.Quote != in[i] {
			t.Errorf("第 %d 个来源 = %+v，应该是原样的 %+v", i, s.Quote, in[i])
		}
	}
}

func TestVerdictString(t *testing.T) {
	for v, want := range map[price.Verdict]string{
		price.Kept: "保留", price.Invalid: "无效", price.Stale: "过期", price.Outlier: "偏离", price.Verdict(9): "Verdict(9)",
	} {
		if got := v.String(); got != want {
			t.Errorf("Verdict(%d).String() = %q，应该是 %q", int(v), got, want)
		}
	}
}
