package price_test

import (
	"fmt"
	"math/big"
	"math/rand"
	"slices"
	"testing"

	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/price"
)

// ---------- 随机测试 ----------
//
// 几万组随机输入，检查从设计.md 第 6 节推出来的性质。种子固定，每次跑的都一样；出错时打印输入，方便复现。

// 指数价格：
//   - 和一个用 math/big 有理数照着规格一步一步算的"标准答案"完全一致：每个来源的结局、偏离率、指数都一样；
//   - 算出来时，指数在留下来的来源价格的最小值和最大值之间。
func TestProperty_IndexMatchesExactMath(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	var updated, skipped, exactly5, halfTick int
	for range 20_000 {
		quotes, now := randomQuotes(rng)
		res := price.Index(quotes, now)
		want := exactIndex(quotes, now)

		if res.OK != want.ok || res.Price != want.index {
			t.Fatalf("指数 = %d（OK=%v），应该是 %d（OK=%v）\n输入：now=%d %+v", res.Price, res.OK, want.index, want.ok, now, quotes)
		}
		for i, s := range res.Sources {
			if s.Verdict != want.verdicts[i] || s.Deviation != want.devs[i] {
				t.Fatalf("第 %d 个来源：结局 %v、偏离 %d，应该是 %v、%d\n输入：now=%d %+v",
					i, s.Verdict, s.Deviation, want.verdicts[i], want.devs[i], now, quotes)
			}
			if s.Verdict == price.Kept && s.Deviation == price.MaxDeviation {
				exactly5++
			}
		}
		if want.median != nil && !want.median.IsInt() {
			halfTick++
		}
		if !res.OK {
			skipped++
			continue
		}
		updated++
		var kept []int64
		for _, s := range res.Sources {
			if s.Verdict == price.Kept {
				kept = append(kept, s.Price)
			}
		}
		if res.Price < slices.Min(kept) || res.Price > slices.Max(kept) {
			t.Fatalf("指数 %d 不在留下来的价格 %v 的范围里", res.Price, kept)
		}
	}
	t.Logf("算出指数 %d 次，不更新 %d 次；正好偏离 5%% 而留下 %d 次，中位数有半个 tick %d 次", updated, skipped, exactly5, halfTick)
	if updated == 0 || skipped == 0 || exactly5 == 0 || halfTick == 0 {
		t.Error("随机输入没有覆盖到所有情况，调一下 randomQuotes")
	}
}

// 所有来源的价格同时乘一个系数 k，指数也差不多乘 k。
//
// k = num ÷ 1000（0.5 到 2），每个价格乘完四舍五入到 tick。报价造得离 5% 的边界很远（正常的在 ±2% 以内，
// 离谱的偏 8% 以上，并且不到一半），取整那一点误差改变不了谁被丢掉，所以每个来源的结局完全一样。
// 指数最多差 2 个 tick：每个价格取整差 ≤ 0.5，所以加权平均差 ≤ 0.5；新指数取整差 ≤ 0.5；
// 原来的指数取整差 ≤ 0.5，乘 k 以后 ≤ 1。
func TestProperty_IndexScales(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for range 5_000 {
		base := 100_000 + rng.Int63n(10_000_000)
		n := 2 + rng.Intn(6)
		outliers := rng.Intn((n + 1) / 2) // 少于一半，中位数一定落在正常的报价里
		quotes := make([]price.Quote, n)
		for j := range quotes {
			off := rng.Int63n(401) - 200 // 偏离 base 多少，单位 0.01%：±2%
			if j < outliers {
				off = 800 + rng.Int63n(2_000) // 8% 到 28%
				if rng.Intn(2) == 0 {
					off = -off
				}
			}
			quotes[j] = price.Quote{Source: fmt.Sprint(j), Price: base + base*off/10_000, Weight: 1 + rng.Int63n(10), Time: t0}
		}
		k := 500 + rng.Int63n(1_501)
		scaled := slices.Clone(quotes)
		for j := range scaled {
			scaled[j].Price = fixed.MulDiv(scaled[j].Price, k, 1000, fixed.Round)
		}

		a, b := price.Index(quotes, t0), price.Index(scaled, t0)
		if !a.OK || !b.OK {
			t.Fatalf("正常的报价过半，指数应该算得出来：OK=%v/%v\n输入：%+v", a.OK, b.OK, quotes)
		}
		for j := range quotes {
			if a.Sources[j].Verdict != b.Sources[j].Verdict {
				t.Fatalf("乘 %d/1000 以后第 %d 个来源的结局变了：%v → %v\n输入：%+v", k, j, a.Sources[j].Verdict, b.Sources[j].Verdict, quotes)
			}
		}
		if diff := 1000*b.Price - k*a.Price; diff < -2000 || diff > 2000 {
			t.Fatalf("指数 %d 乘 %d/1000 应该约等于 %d，误差超过 2 个 tick\n输入：%+v", a.Price, k, b.Price, quotes)
		}
	}
}

// 标记价格：是 P1、P2、P3 中的一个，在它们的最小值和最大值之间；三个候选价格各自和公式一致，
// 其中 P1 和用有理数精确算、最后四舍五入的结果一致。
func TestProperty_MarkBetweenCandidates(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for range 20_000 {
		idx := 1 + rng.Int63n(100_000_000)
		in := price.MarkInput{
			Now:             rng.Int63n(4_000_000_000_000), // 1970 年到 2096 年之间
			Index:           idx,
			LastFundingRate: rng.Int63n(2*price.MaxFundingRate+1) - price.MaxFundingRate,
			BasisAverage:    idx * (rng.Int63n(401) - 200) / 10_000, // ±2%
		}
		if rng.Intn(4) > 0 { // 四分之一的时候还没有成交
			in.LastPrice = idx + idx*(rng.Int63n(4_001)-2_000)/10_000 // ±20%
		}
		m := price.Mark(in)

		lo, hi := min(m.P1, m.P2, m.P3), max(m.P1, m.P2, m.P3)
		if m.Price < lo || m.Price > hi || (m.Price != m.P1 && m.Price != m.P2 && m.Price != m.P3) {
			t.Fatalf("标记价格 %d 应该是 P1、P2、P3（%d、%d、%d）的中位数\n输入：%+v", m.Price, m.P1, m.P2, m.P3, in)
		}

		left := price.NextFundingTime(in.Now) - in.Now
		if left <= 0 || left > price.FundingInterval {
			t.Fatalf("距离下次结算 %d 毫秒，应该在 (0, 8 小时] 里\n输入：%+v", left, in)
		}
		// P1 = 指数 × (1 + 费率 × 剩余时间 ÷ 8 小时)，费率的单位是 1e-8
		exact := new(big.Rat).SetFrac(big.NewInt(in.LastFundingRate*left), big.NewInt(fixed.RateScale*price.FundingInterval))
		exact.Add(exact, rat(1)).Mul(exact, rat(idx))
		if want := roundHalfAway(exact); m.P1 != want {
			t.Fatalf("P1 = %d，应该是 %d\n输入：%+v", m.P1, want, in)
		}
		if m.P2 != idx+in.BasisAverage {
			t.Fatalf("P2 = %d，应该是 指数 + 基差均值 = %d\n输入：%+v", m.P2, idx+in.BasisAverage, in)
		}
		wantP3 := in.LastPrice
		if wantP3 == 0 {
			wantP3 = idx
		}
		if m.P3 != wantP3 {
			t.Fatalf("P3 = %d，应该是 %d\n输入：%+v", m.P3, wantP3, in)
		}
	}
}

// 资金费率：
//   - 总在 ±0.75% 之内，等于 FundingRate(平均溢价)；
//   - 平均溢价和精确的 1, 2, …, n 加权平均（最后四舍五入）一致，并且在采样的最小值和最大值之间；
//   - 平均溢价越高，资金费率不会越低。
func TestProperty_FundingRate(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	var f price.FundingTracker
	for range 2_000 {
		n := rng.Intn(600) // 有时是 0 个
		scale := []int64{pct("0.01"), pct("0.1"), pct("1"), pct("100")}[rng.Intn(4)]
		samples := make([]int64, n)
		for j := range samples {
			samples[j] = rng.Int63n(2*scale+1) - scale
			f.Add(samples[j])
		}
		got := f.Settle()
		if got.Rate < -price.MaxFundingRate || got.Rate > price.MaxFundingRate {
			t.Fatalf("资金费率 %s 超出了 ±0.75%%\n采样：%v", fmtPct(got.Rate), samples)
		}
		if got.Samples != n || got.Rate != price.FundingRate(got.AvgPremium) {
			t.Fatalf("结算 = %+v，采样数应该是 %d、费率应该是 FundingRate(平均溢价)", got, n)
		}
		if want := exactAverage(samples); got.AvgPremium != want {
			t.Fatalf("平均溢价 = %d，应该是 %d\n采样：%v", got.AvgPremium, want, samples)
		}
		if n > 0 && (got.AvgPremium < slices.Min(samples) || got.AvgPremium > slices.Max(samples)) {
			t.Fatalf("平均溢价 %d 不在采样的范围 [%d, %d] 里", got.AvgPremium, slices.Min(samples), slices.Max(samples))
		}
	}
	for range 100_000 {
		a := rng.Int63n(2*pct("2")+1) - pct("2")
		b := a + rng.Int63n(pct("0.1"))
		if price.FundingRate(a) > price.FundingRate(b) {
			t.Fatalf("平均溢价 %s ≤ %s，资金费率却是 %s > %s", fmtPct(a), fmtPct(b), fmtPct(price.FundingRate(a)), fmtPct(price.FundingRate(b)))
		}
	}
}

// randomQuotes 随机造 0 到 7 个报价，故意经常踩边界：
//   - 价格小（几十到几百个 tick）时，正好偏离 5%、中位数有半个 tick 这种情况很常见；价格大时偏离率要取整；
//   - 报价的时间常常正好早 10 秒、10 秒零 1 毫秒，偶尔在未来；
//   - 偶尔有离谱的价格、无效的价格和权重、很大的权重。
func randomQuotes(rng *rand.Rand) ([]price.Quote, int64) {
	now := int64(1_700_000_000_000) + rng.Int63n(1_000_000_000)
	var base int64
	switch rng.Intn(3) {
	case 0:
		base = 20 + rng.Int63n(200)
	case 1:
		base = 100_000 + rng.Int63n(1_000_000)
	default:
		base = 100_000_000 + rng.Int63n(1_000_000_000)
	}
	quotes := make([]price.Quote, rng.Intn(8))
	for i := range quotes {
		p := base + base*(rng.Int63n(2_001)-1_000)/10_000 // ±10%
		switch rng.Intn(10) {
		case 0:
			p = base + base*(rng.Int63n(81)-40)/100 // ±40%
		case 1:
			p = -rng.Int63n(3) // 0 或负数
		}
		w := 1 + rng.Int63n(5)
		switch rng.Intn(10) {
		case 0:
			w = 1 + rng.Int63n(1_000_000)
		case 1:
			w = -rng.Int63n(2) // 0 或负数
		}
		var age int64
		switch rng.Intn(4) {
		case 0:
			age = []int64{0, 9_999, 10_000, 10_001, -1}[rng.Intn(5)]
		case 1:
			age = rng.Int63n(20_000) - 1_000
		default:
			age = rng.Int63n(3_000)
		}
		quotes[i] = price.Quote{Source: fmt.Sprint(i), Price: p, Weight: w, Time: now - age}
	}
	return quotes, now
}

type exactResult struct {
	verdicts []price.Verdict
	devs     []int64  // 偏离率，1e-8，向上取整（和 Index 的约定一样）
	median   *big.Rat // 新鲜来源的中位数；没有新鲜来源时是 nil
	index    int64
	ok       bool
}

// exactIndex 用 math/big 的有理数照着规格重新算一遍指数：中位数、偏离、加权平均都是精确值，
// 只在最后四舍五入到 tick。写法尽量和规格的文字一一对应，不追求快。
func exactIndex(quotes []price.Quote, now int64) exactResult {
	r := exactResult{verdicts: make([]price.Verdict, len(quotes)), devs: make([]int64, len(quotes))}
	var fresh []*big.Rat
	for i, q := range quotes {
		switch {
		case q.Price <= 0 || q.Weight <= 0:
			r.verdicts[i] = price.Invalid
		case now-q.Time > 10_000: // 超过 10 秒没更新
			r.verdicts[i] = price.Stale
		default:
			r.verdicts[i] = price.Kept
			fresh = append(fresh, rat(q.Price))
		}
	}
	if len(fresh) == 0 {
		return r
	}

	// 中位数：奇数个取中间那个，偶数个取中间两个的平均
	slices.SortFunc(fresh, (*big.Rat).Cmp)
	n := len(fresh)
	r.median = fresh[n/2]
	if n%2 == 0 {
		r.median = new(big.Rat).Add(fresh[n/2-1], fresh[n/2])
		r.median.Quo(r.median, rat(2))
	}

	sum, weights := new(big.Rat), new(big.Rat)
	kept := 0
	for i, q := range quotes {
		if r.verdicts[i] != price.Kept {
			continue
		}
		// 偏离 = |价格 − 中位数| ÷ 中位数，超过 5% 的丢掉
		dev := new(big.Rat).Sub(rat(q.Price), r.median)
		dev.Abs(dev).Quo(dev, r.median)
		r.devs[i] = ceil(new(big.Rat).Mul(dev, rat(fixed.RateScale)))
		if dev.Cmp(big.NewRat(5, 100)) > 0 {
			r.verdicts[i] = price.Outlier
			continue
		}
		kept++
		sum.Add(sum, new(big.Rat).Mul(rat(q.Price), rat(q.Weight)))
		weights.Add(weights, rat(q.Weight))
	}
	if kept >= 2 {
		r.index = roundHalfAway(sum.Quo(sum, weights))
		r.ok = true
	}
	return r
}

// exactAverage 用有理数精确算 1, 2, …, n 加权平均，最后四舍五入。
func exactAverage(samples []int64) int64 {
	if len(samples) == 0 {
		return 0
	}
	sum, weights := new(big.Rat), new(big.Rat)
	for i, p := range samples {
		w := rat(int64(i + 1))
		sum.Add(sum, new(big.Rat).Mul(rat(p), w))
		weights.Add(weights, w)
	}
	return roundHalfAway(sum.Quo(sum, weights))
}

func rat(x int64) *big.Rat { return new(big.Rat).SetInt64(x) }

// ceil 返回 ≥ x 的最小整数，x ≥ 0。
func ceil(x *big.Rat) int64 {
	q, m := new(big.Int).DivMod(x.Num(), x.Denom(), new(big.Int))
	if m.Sign() != 0 {
		q.Add(q, big.NewInt(1))
	}
	return q.Int64()
}

// roundHalfAway 四舍五入到整数，正好一半时远离零（和 fixed.Round 一样）。
func roundHalfAway(x *big.Rat) int64 {
	a := new(big.Rat).Abs(x)
	a.Add(a, big.NewRat(1, 2))
	q := new(big.Int).Quo(a.Num(), a.Denom()) // 正数，截断就是向下取整
	if x.Sign() < 0 {
		q.Neg(q)
	}
	return q.Int64()
}
