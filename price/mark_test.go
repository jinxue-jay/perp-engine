package price_test

import (
	"testing"

	"github.com/jinxue-jay/perp-engine/price"
)

// ---------- 标记价格（设计.md 第 6 节）----------
//
// 标记价格取三个价格的中位数：
//   P1 = 指数 × (1 + 上一期资金费率 × 距离下次结算的时间 ÷ 8 小时)
//   P2 = 指数 + 基差的移动平均
//   P3 = 最新成交价，还没有成交时用指数

// 规格里的例子：指数 50,000、上期资金费率 0.01%、距结算 4 小时 → P1 = 50,002.5；
// 基差均值 +3.0 → P2 = 50,003.0；最新成交 50,100.0。标记价格 = 50,003.0。
func TestMark_SpecExample(t *testing.T) {
	got := price.Mark(price.MarkInput{
		Now:             utc("2026-11-08 04:00:00"), // 下次结算是 08:00，还有 4 小时
		Index:           btc("50,000"),
		LastFundingRate: pct("0.01"),
		BasisAverage:    btc("3"),
		LastPrice:       btc("50,100"),
	})
	want := price.MarkResult{Price: btc("50,003"), P1: btc("50,002.5"), P2: btc("50,003"), P3: btc("50,100")}
	if got != want {
		t.Errorf("标记价格 = %s，应该是 %s", fmtMark(got), fmtMark(want))
	}
}

// P1 刚结算完是 指数 × (1 + 费率)，越接近下次结算越接近指数；四舍五入到 tick。
// 正好在结算时刻（08:00:00.000）时，08:00 这一次正在结算，距离"下次"按 16:00 算，是 8 小时。
func TestMark_P1(t *testing.T) {
	cases := []struct {
		name, now, rate, want string
	}{
		{"刚结算完，还有 8 小时", "2026-11-08 08:00:00", "0.01", "50,005"},
		{"还有 6 小时：50,003.75 四舍五入", "2026-11-08 10:00:00", "0.01", "50,003.8"},
		{"还有 4 小时", "2026-11-08 12:00:00", "0.01", "50,002.5"},
		{"还有 2 小时", "2026-11-08 14:00:00", "0.01", "50,001.3"}, // 50,001.25
		{"还有 1 毫秒", "2026-11-08 15:59:59.999", "0.01", "50,000"},
		{"费率为负：P1 低于指数", "2026-11-08 08:00:00", "-0.03", "49,985"},
		{"费率为负：49,998.75 也是整个价格四舍五入，一半向上", "2026-11-08 14:00:00", "-0.01", "49,998.8"},
		{"费率 0.30%（BTC 的上限）", "2026-11-08 08:00:00", "0.30", "50,150"},
		{"还没结算过：费率填 0，P1 就是指数", "2026-11-08 08:00:00", "0", "50,000"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := price.Mark(price.MarkInput{
				Now:             utc(c.now),
				Index:           btc("50,000"),
				LastFundingRate: pct(c.rate),
			})
			if got.P1 != btc(c.want) {
				t.Errorf("P1 = %s，应该是 %s", fmtBTC(got.P1), c.want)
			}
		})
	}
}

// P2 = 指数 + 基差的移动平均，基差可以是负数。
func TestMark_P2(t *testing.T) {
	for _, c := range []struct{ basis, want string }{
		{"3", "50,003"},
		{"0", "50,000"},
		{"-2.4", "49,997.6"},
	} {
		got := price.Mark(price.MarkInput{Now: utc("2026-11-08 04:00:00"), Index: btc("50,000"), BasisAverage: btc(c.basis)})
		if got.P2 != btc(c.want) {
			t.Errorf("基差均值 %s：P2 = %s，应该是 %s", c.basis, fmtBTC(got.P2), c.want)
		}
	}
}

// 还没有成交时（LastPrice 填 0），P3 用指数。
func TestMark_NoTradeYet(t *testing.T) {
	got := price.Mark(price.MarkInput{
		Now:             utc("2026-11-08 04:00:00"),
		Index:           btc("50,000"),
		LastFundingRate: pct("0.01"),
		BasisAverage:    btc("3"),
	})
	want := price.MarkResult{Price: btc("50,002.5"), P1: btc("50,002.5"), P2: btc("50,003"), P3: btc("50,000")}
	if got != want {
		t.Errorf("标记价格 = %s，应该是 %s", fmtMark(got), fmtMark(want))
	}
}

// 防插针：有人一笔大单把最新成交价砸到 45,000（−10%）或者拉到 55,000，标记价格不跟着走——
// P1、P2 跟着现货指数，插针的 P3 被它们夹在外面。强平看的是标记价格，所以这一下不会把人误强平。
// 成交价落在 P1、P2 中间时，它就是标记价格：合约自己的价格在合理范围里时，标记价格跟着它走。
func TestMark_MedianResistsPinBars(t *testing.T) {
	for _, c := range []struct{ name, last, want string }{
		{"砸到 45,000：用 P1", "45,000", "50,002.5"},
		{"拉到 55,000：用 P2", "55,000", "50,003"},
		{"在 P1、P2 中间：用 P3", "50,002.8", "50,002.8"},
	} {
		got := price.Mark(price.MarkInput{
			Now:             utc("2026-11-08 04:00:00"),
			Index:           btc("50,000"),
			LastFundingRate: pct("0.01"),
			BasisAverage:    btc("3"),
			LastPrice:       btc(c.last),
		})
		if got.Price != btc(c.want) {
			t.Errorf("%s：标记价格 = %s，应该是 %s", c.name, fmtBTC(got.Price), c.want)
		}
	}
}

func TestMark_PanicsWithoutIndex(t *testing.T) {
	mustPanic(t, "指数是 0", func() { price.Mark(price.MarkInput{Now: t0}) })
	mustPanic(t, "指数是负数", func() { price.Mark(price.MarkInput{Now: t0, Index: -1}) })
}

// ---------- 基差的移动平均（P2 用）----------
//
// 每分钟采样一次 基差 = (买一 + 卖一) ÷ 2 − 指数，保留最近 30 个；盘口缺一边就不采。

// 买一 50,002.0、卖一 50,004.0，中间价 50,003.0，指数 50,000.0 → 基差 +3.0。
func TestBasis_Sample(t *testing.T) {
	var b price.BasisTracker
	if !b.Sample(btc("50,002"), btc("50,004"), true, true, btc("50,000")) {
		t.Fatal("盘口两边都有，应该采样")
	}
	if b.Len() != 1 || b.Average() != btc("3") {
		t.Errorf("采样 %d 个，基差均值 %s，应该是 1 个、3.0", b.Len(), fmtBTC(b.Average()))
	}
}

// 盘口缺一边时，中间价没有意义，这次不采。
func TestBasis_SkipsOneSidedBook(t *testing.T) {
	var b price.BasisTracker
	idx := btc("50,000")
	if b.Sample(0, btc("50,004"), false, true, idx) {
		t.Error("没有买一，不应该采样")
	}
	if b.Sample(btc("50,002"), 0, true, false, idx) {
		t.Error("没有卖一，不应该采样")
	}
	if b.Sample(0, 0, false, false, idx) {
		t.Error("两边都没有，不应该采样")
	}
	if b.Len() != 0 || b.Average() != 0 {
		t.Errorf("一次都没采，应该是 0 个、均值 0；实际 %d 个、均值 %s", b.Len(), fmtBTC(b.Average()))
	}
}

// 只保留最近 30 个。第 i 次采样的基差是 i 个 tick，采 35 次以后平均的是第 6 到第 35 次：
// (6 + 35) ÷ 2 = 20.5 个 tick，四舍五入是 21。
func TestBasis_KeepsLast30(t *testing.T) {
	var b price.BasisTracker
	idx := btc("50,000")
	for i := int64(1); i <= 35; i++ {
		b.Sample(idx+i-1, idx+i+1, true, true, idx) // 中间价 = 指数 + i 个 tick
	}
	if b.Len() != price.BasisWindow {
		t.Errorf("应该只留 %d 个采样，实际 %d 个", price.BasisWindow, b.Len())
	}
	if got := b.Average(); got != 21 {
		t.Errorf("基差均值 = %d 个 tick，应该是 21", got)
	}
}

// 不足 30 个时用现有的平均：基差 1、2、4 个 tick，平均 2.33，四舍五入是 2。一个都没有时是 0。
func TestBasis_FewerThan30(t *testing.T) {
	var b price.BasisTracker
	if b.Average() != 0 {
		t.Errorf("没有采样时基差均值应该是 0，实际 %d", b.Average())
	}
	idx := btc("50,000")
	for _, basis := range []int64{1, 2, 4} {
		b.Sample(idx+basis-1, idx+basis+1, true, true, idx)
	}
	if b.Len() != 3 || b.Average() != 2 {
		t.Errorf("采样 %d 个，基差均值 %d 个 tick，应该是 3 个、2", b.Len(), b.Average())
	}
}

// 中间价可能有半个 tick（买一 50,000.0、卖一 50,000.1 → 50,000.05）。每个采样都按精确值存，只在求平均时取一次整：
// 基差 +0.05、+0.05、0、0，平均 0.025，四舍五入是 0。
// 如果每次采样先取整，就成了 0.1、0.1、0、0，平均 0.05，又进位成 0.1，平白多出一个 tick。
func TestBasis_HalfTickMidIsExact(t *testing.T) {
	var b price.BasisTracker
	idx := btc("50,000")
	b.Sample(btc("50,000"), btc("50,000.1"), true, true, idx)
	b.Sample(btc("50,000"), btc("50,000.1"), true, true, idx)
	b.Sample(btc("49,999.9"), btc("50,000.1"), true, true, idx)
	b.Sample(btc("49,999.9"), btc("50,000.1"), true, true, idx)
	if got := b.Average(); got != 0 {
		t.Errorf("基差均值 = %s，应该是 0", fmtBTC(got))
	}
}

// 均值四舍五入时，一半远离零，正负对称：+0.05 → +0.1，−0.05 → −0.1。
func TestBasis_RoundingIsSymmetric(t *testing.T) {
	idx := btc("50,000")
	var up, down price.BasisTracker
	up.Sample(btc("50,000"), btc("50,000.1"), true, true, idx)
	down.Sample(btc("49,999.9"), btc("50,000"), true, true, idx)
	if up.Average() != btc("0.1") || down.Average() != btc("-0.1") {
		t.Errorf("+0.05 → %s，−0.05 → %s；应该是 0.1 和 -0.1", fmtBTC(up.Average()), fmtBTC(down.Average()))
	}
}
